package frontend

import (
	"context"
	"maps"
	"reflect"
	"slices"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
)

// VisibilityEvidencePreparer is a policy that can read visibility evidence
// for a batch of titles once, before they are checked one by one.
type VisibilityEvidencePreparer interface {
	PrepareVisibilityEvidence(context.Context, *core.User, []core.Title) context.Context
}

// CollectionShareLabels is a policy that knows the published collections a
// viewer's share labels keep from them.
type CollectionShareLabels interface {
	CollectionsExcludedByShareLabels(ctx context.Context, viewer *core.User, typ core.MediaType, ids []int64) (map[int64]bool, error)
}

// LocalMovieReader resolves titles admitted through current local-library membership.
type LocalMovieReader interface {
	ReadLocalMovieTitles(context.Context, *core.Viewer, []core.RatingKey) (map[core.RatingKey]core.Title, error)
}

type localMovieAdmissionKey struct{}

// localMovieAdmissionMemo names the request memo entry that holds a GET's
// local movie admission.
const localMovieAdmissionMemo = "frontend:local-movie-admission"

// LocalMovieTitlesReader reads local movie admission for a batch of keys
// under the library scope on ctx.
type LocalMovieTitlesReader func(context.Context, *core.User, []core.RatingKey) (map[core.RatingKey]core.Title, error)

// localMovieAdmissions is a request's local movie admission: every movie
// key the request has prepared or checked, and, per viewer and library
// scope, which of them that scope admits. Every context of the request
// shares it, so a check under a scope the request has not read yet reads
// every movie the request knows under that scope at once. A request reads
// admission once per library scope, never once per title.
type localMovieAdmissions struct {
	mu      sync.Mutex
	known   map[int64][]core.RatingKey
	entries []localMovieAdmission
}

type localMovieAdmission struct {
	viewer  int64
	scope   core.Filter
	scoped  bool
	checked map[core.RatingKey]bool
	titles  map[core.RatingKey]core.Title
}

func (a localMovieAdmission) covers(viewer int64, scope core.Filter, scoped bool) bool {
	return a.viewer == viewer && scoped == a.scoped && (!scoped || reflect.DeepEqual(scope, a.scope))
}

// requestLocalMovieAdmissions returns the request's admission. A request
// memo (every GET has one) holds it for the whole request; otherwise it
// lives on ctx from the first prepare.
func requestLocalMovieAdmissions(ctx context.Context) *localMovieAdmissions {
	if cache, ok := ctx.Value(localMovieAdmissionKey{}).(*localMovieAdmissions); ok {
		return cache
	}
	if !reqmemo.Active(ctx) {
		return nil
	}
	cache, _ := reqmemo.Do(ctx, localMovieAdmissionMemo, func() (*localMovieAdmissions, error) {
		return &localMovieAdmissions{}, nil
	})
	return cache
}

// entry returns the admission read under scope, adding an empty one.
func (a *localMovieAdmissions) entry(viewer int64, scope core.Filter, scoped bool) *localMovieAdmission {
	for i := range a.entries {
		if a.entries[i].covers(viewer, scope, scoped) {
			return &a.entries[i]
		}
	}
	a.entries = append(a.entries, localMovieAdmission{viewer: viewer, scope: scope, scoped: scoped,
		checked: map[core.RatingKey]bool{}, titles: map[core.RatingKey]core.Title{}})
	return &a.entries[len(a.entries)-1]
}

// remember adds keys to the request's movies, and returns every movie the
// request knows that scope has not read yet.
func (a *localMovieAdmissions) remember(viewer int64, scope core.Filter, scoped bool, keys []core.RatingKey) []core.RatingKey {
	if a.known == nil {
		a.known = map[int64][]core.RatingKey{}
	}
	known := a.known[viewer]
	seen := make(map[core.RatingKey]bool, len(known)+len(keys))
	for _, key := range known {
		seen[key] = true
	}
	for _, key := range keys {
		if key.Kind() == core.KindMovie && !seen[key] {
			seen[key] = true
			known = append(known, key)
		}
	}
	a.known[viewer] = known
	entry := a.entry(viewer, scope, scoped)
	var unread []core.RatingKey
	for _, key := range known {
		if !entry.checked[key] {
			unread = append(unread, key)
		}
	}
	return unread
}

func (a *localMovieAdmissions) store(viewer int64, scope core.Filter, scoped bool, keys []core.RatingKey, local map[core.RatingKey]core.Title) {
	entry := a.entry(viewer, scope, scoped)
	for _, key := range keys {
		entry.checked[key] = true
	}
	maps.Copy(entry.titles, local)
}

// admitted returns which of keys scope admits, when it has read them all.
func (a *localMovieAdmissions) admitted(viewer int64, scope core.Filter, scoped bool, keys []core.RatingKey) (map[core.RatingKey]core.Title, bool) {
	entry := a.entry(viewer, scope, scoped)
	out := make(map[core.RatingKey]core.Title)
	for _, key := range keys {
		if key.Kind() != core.KindMovie {
			continue
		}
		if !entry.checked[key] {
			return nil, false
		}
		if title, ok := entry.titles[key]; ok {
			out[key] = title
		}
	}
	return out, true
}

// LocalMovieAllowed checks the same file-backed admission as local detail.
func (v Visibility) LocalMovieAllowed(ctx context.Context, viewer *core.User, key core.RatingKey) bool {
	if v.LocalMovies == nil || key.Kind() != core.KindMovie {
		return false
	}
	local, _ := ReadLocalMovieAdmission(ctx, viewer, []core.RatingKey{key}, v.LocalMovies)
	_, ok := local[key]
	return ok
}

// ReadLocalMovieAdmission returns which of keys the library scope on ctx
// admits, through the request's admission. A scope's first read covers
// every movie the request knows, so later checks under it read nothing.
// Without a request memo or prepared admission it reads keys directly.
func ReadLocalMovieAdmission(ctx context.Context, viewer *core.User, keys []core.RatingKey, read LocalMovieTitlesReader) (map[core.RatingKey]core.Title, error) {
	if read == nil || viewer == nil || !slices.ContainsFunc(keys, func(key core.RatingKey) bool { return key.Kind() == core.KindMovie }) {
		return nil, nil
	}
	cache := requestLocalMovieAdmissions(ctx)
	if cache == nil {
		return read(ctx, viewer, keys)
	}
	scope, scoped := core.LibraryVisibilityScope(ctx)
	cache.mu.Lock()
	if out, ok := cache.admitted(viewer.ID, scope, scoped, keys); ok {
		cache.mu.Unlock()
		return out, nil
	}
	unread := cache.remember(viewer.ID, scope, scoped, keys)
	cache.mu.Unlock()
	local, err := read(ctx, viewer, unread)
	if err != nil {
		// A failed read admits none of these keys, and the next check
		// reads them again.
		return nil, err
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	cache.store(viewer.ID, scope, scoped, unread, local)
	out, _ := cache.admitted(viewer.ID, scope, scoped, keys)
	return out, nil
}

// PrepareLocalMovies reads local admission for titles once, under the
// library scope on ctx, and keeps the request's admission on the returned
// context. Admission already read under other scopes stays on it.
func (v Visibility) PrepareLocalMovies(ctx context.Context, viewer *core.User, titles []core.Title) context.Context {
	if v.LocalMovies == nil || viewer == nil {
		return ctx
	}
	if requestLocalMovieAdmissions(ctx) == nil {
		ctx = context.WithValue(ctx, localMovieAdmissionKey{}, &localMovieAdmissions{})
	}
	keys := make([]core.RatingKey, 0, len(titles))
	for _, title := range titles {
		keys = append(keys, title.Key)
	}
	// A failed read admits none of these keys, as a failed point check does.
	_, _ = ReadLocalMovieAdmission(ctx, viewer, keys, v.LocalMovies)
	return ctx
}

// PrepareScopedLocalMovies reads local admission for titles a page shows
// under scope (one local library's rows) and keeps it on ctx without
// changing ctx's own scope.
func (v Visibility) PrepareScopedLocalMovies(ctx context.Context, viewer *core.User, scope core.Filter, titles []core.Title) context.Context {
	scoped := v.PrepareLocalMovies(core.WithLibraryVisibilityScope(ctx, scope), viewer, titles)
	if cache, ok := scoped.Value(localMovieAdmissionKey{}).(*localMovieAdmissions); ok {
		return context.WithValue(ctx, localMovieAdmissionKey{}, cache)
	}
	return ctx
}

// PrepareTitles batches visibility evidence for point checks under one policy.
func (v Visibility) PrepareTitles(ctx context.Context, viewer *core.User, titles []core.Title) context.Context {
	if len(titles) == 0 {
		return ctx
	}
	ctx = v.PrepareLocalMovies(ctx, viewer, titles)
	if v.PrepareTitleScope != nil {
		ctx = v.PrepareTitleScope(ctx, viewer, titles)
	}
	if v.PrepareTitleChecks != nil {
		ctx = v.PrepareTitleChecks(ctx, viewer, titles)
	}
	if policy, ok := v.Policy.(VisibilityEvidencePreparer); ok {
		ctx = policy.PrepareVisibilityEvidence(ctx, viewer, titles)
	}
	return ctx
}

// VisibleTitles applies the same access rules as Visible, with discovery
// availability read once per distinct library scope in the candidate batch.
func (v Visibility) VisibleTitles(ctx context.Context, viewer *core.User, titles []core.Title) []core.Title {
	visible := v.VisibleTitleMask(ctx, viewer, titles)
	out := make([]core.Title, 0, len(titles))
	for i, title := range titles {
		if visible[i] {
			out = append(out, title)
		}
	}
	return out
}

// VisibleTitleMask keeps visibility aligned with the input, including repeated
// keys that have different title projections.
func (v Visibility) VisibleTitleMask(ctx context.Context, viewer *core.User, titles []core.Title) []bool {
	ctx = v.PrepareTitles(core.WithCatalogViewer(ctx, viewer), viewer, titles)
	return v.PreparedVisibleTitleMask(ctx, viewer, titles)
}

// PreparedVisibleTitleMask applies visibility to titles whose evidence was
// prepared for this pass, including any per-title library scopes.
func (v Visibility) PreparedVisibleTitleMask(ctx context.Context, viewer *core.User, titles []core.Title) []bool {
	ctx = core.WithCatalogViewer(ctx, viewer)
	type group struct {
		ctx    context.Context
		scope  core.Filter
		scoped bool
		titles []core.Title
		keys   map[core.RatingKey]int
		rows   []int
	}
	var groups []group
	visible := make([]bool, len(titles))
	rowContexts := make([]context.Context, len(titles))
	for i := range titles {
		title := &titles[i]
		if v.LocalMovieAllowed(ctx, viewer, title.Key) {
			visible[i] = true
			continue
		}
		rowCtx, ok := v.titleScope(ctx, viewer, title)
		if !ok || !TitleAllowedContext(rowCtx, v.Policy, viewer, title) {
			continue
		}
		scope, scoped := core.LibraryVisibilityScope(rowCtx)
		j := 0
		for ; j < len(groups); j++ {
			g := &groups[j]
			if g.scoped != scoped || scoped && !reflect.DeepEqual(g.scope, scope) {
				continue
			}
			// Availability results are keyed by title identity. Keep distinct
			// projections of that identity in separate batches, and reuse an
			// exact match without passing a duplicate to the availability source.
			if at, exists := g.keys[title.Key]; !exists || reflect.DeepEqual(g.titles[at], *title) {
				break
			}
		}
		if j == len(groups) {
			groups = append(groups, group{ctx: rowCtx, scope: scope, scoped: scoped, keys: make(map[core.RatingKey]int)})
		}
		g := &groups[j]
		if _, exists := g.keys[title.Key]; !exists {
			g.keys[title.Key] = len(g.titles)
			g.titles = append(g.titles, *title)
		}
		g.rows = append(g.rows, i)
		rowContexts[i] = rowCtx
	}
	for _, g := range groups {
		allowed := make(map[core.RatingKey]bool, len(g.titles))
		for _, title := range v.Available(g.ctx, viewer, g.titles) {
			allowed[title.Key] = true
		}
		for _, i := range g.rows {
			title := &titles[i]
			if allowed[title.Key] {
				visible[i], _ = v.parentAllowed(rowContexts[i], viewer, title)
			}
		}
	}
	return visible
}

// VisibilityDecisions holds a request's discovery decisions: every context
// of one GET or HEAD shares one (it lives in the request memo), so a title a
// page already decided costs no read when a card, grant or row validation
// checks it again. Work outside a request (the artwork metadata queue's
// batches) attaches one explicitly with WithVisibilityDecisions. A cached
// response revalidates with the current request's decisions.
//
// The policy owns the contents: Set returns the policy's own decision set
// for a key that must name everything the decisions depend on (the policy
// and its revision).
type VisibilityDecisions struct {
	mu   sync.Mutex
	sets map[any]any
}

type visibilityDecisionsKey struct{}

// visibilityDecisionsMemo names the request memo entry that holds a
// request's decisions.
const visibilityDecisionsMemo = "frontend:visibility-decisions"

// WithVisibilityDecisions lets checks under ctx record and reuse decisions
// in d instead of the request's own.
func WithVisibilityDecisions(ctx context.Context, d *VisibilityDecisions) context.Context {
	if d == nil {
		return ctx
	}
	return context.WithValue(ctx, visibilityDecisionsKey{}, d)
}

// VisibilityDecisionsFrom returns the decisions attached to ctx, else the
// request's (every GET and HEAD has a request memo), else nil.
func VisibilityDecisionsFrom(ctx context.Context) *VisibilityDecisions {
	if d, ok := ctx.Value(visibilityDecisionsKey{}).(*VisibilityDecisions); ok {
		return d
	}
	if !reqmemo.Active(ctx) {
		return nil
	}
	d, _ := reqmemo.Do(ctx, visibilityDecisionsMemo, func() (*VisibilityDecisions, error) {
		return &VisibilityDecisions{}, nil
	})
	return d
}

// Set returns the decision set stored under key, adding the one init makes.
func (d *VisibilityDecisions) Set(key any, init func() any) any {
	d.mu.Lock()
	defer d.mu.Unlock()
	if set, ok := d.sets[key]; ok {
		return set
	}
	if d.sets == nil {
		d.sets = make(map[any]any)
	}
	set := init()
	d.sets[key] = set
	return set
}
