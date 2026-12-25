package safety

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/sharefilter"
	"github.com/braedonsaunders/ether/internal/store"
)

// PlexShare is the cached plex.tv grant for one viewer. Ether owner policy
// for that viewer overrides every field here.
type PlexShare struct {
	FilterMovies     string
	FilterTelevision string
	AllowSync        *bool
}

// LabelMapNote records what a Plex share label can match on Ether.
const LabelMapNote = "Label filters match collection names and tags."

type shareClause struct {
	negate bool
	lte    bool
	gte    bool
	values []string
}

type compiledFilter struct {
	allowRatings, denyRatings []string
	maxRating, minRating      string
	allowLabels, denyLabels   []string
}

type compiledShare struct {
	movies, tv compiledFilter
	allowSync  *bool
}

type cachedShare struct {
	src PlexShare
	out compiledShare
}

func (s *Service) SetPlexShare(fn func(*core.User) PlexShare) {
	s.mu.Lock()
	s.plexShare = fn
	s.shareCache = nil
	s.mu.Unlock()
}

func (s *Service) SetFriendsDownloads(fn func() bool) {
	s.mu.Lock()
	s.friendsDownloads = fn
	s.mu.Unlock()
}

func (s *Service) shareFor(u *core.User) PlexShare {
	if s == nil || u == nil {
		return PlexShare{}
	}
	s.mu.RLock()
	fn := s.plexShare
	s.mu.RUnlock()
	if fn == nil {
		return PlexShare{}
	}
	return fn(u)
}

func (s *Service) compiledFor(u *core.User) compiledShare {
	if s == nil || u == nil {
		return compiledShare{}
	}
	raw := s.shareFor(u)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.shareCache == nil {
		s.shareCache = map[int64]cachedShare{}
	}
	if have, ok := s.shareCache[u.ID]; ok && shareSame(have.src, raw) {
		return have.out
	}
	out := compileShare(raw)
	if have, ok := s.shareCache[u.ID]; !ok || !compiledSame(have.out, out) {
		if ok {
			s.gen.Add(1)
		}
	}
	s.shareCache[u.ID] = cachedShare{src: raw, out: out}
	return out
}

func shareSame(a, b PlexShare) bool {
	if a.FilterMovies != b.FilterMovies || a.FilterTelevision != b.FilterTelevision {
		return false
	}
	if a.AllowSync == nil && b.AllowSync == nil {
		return true
	}
	return a.AllowSync != nil && b.AllowSync != nil && *a.AllowSync == *b.AllowSync
}

func compiledSame(a, b compiledShare) bool {
	return filterSame(a.movies, b.movies) && filterSame(a.tv, b.tv) && shareSame(PlexShare{AllowSync: a.allowSync}, PlexShare{AllowSync: b.allowSync})
}

func filterSame(a, b compiledFilter) bool {
	return strings.Join(a.allowRatings, "\x00") == strings.Join(b.allowRatings, "\x00") &&
		strings.Join(a.denyRatings, "\x00") == strings.Join(b.denyRatings, "\x00") &&
		a.maxRating == b.maxRating && a.minRating == b.minRating &&
		strings.Join(a.allowLabels, "\x00") == strings.Join(b.allowLabels, "\x00") &&
		strings.Join(a.denyLabels, "\x00") == strings.Join(b.denyLabels, "\x00")
}

func compileShare(s PlexShare) compiledShare {
	return compiledShare{
		movies:    compileFilter(s.FilterMovies),
		tv:        compileFilter(s.FilterTelevision),
		allowSync: s.AllowSync,
	}
}

func compileFilter(spec string) compiledFilter {
	var out compiledFilter
	for _, c := range sharefilter.Parse(spec) {
		switch c.Field {
		case "contentRating":
			switch {
			case c.LTE && len(c.Values) > 0:
				out.maxRating = c.Values[0]
			case c.GTE && len(c.Values) > 0:
				out.minRating = c.Values[0]
			case c.Negate:
				out.denyRatings = append(out.denyRatings, c.Values...)
			default:
				out.allowRatings = append(out.allowRatings, c.Values...)
			}
		case "label":
			if c.Negate {
				out.denyLabels = append(out.denyLabels, c.Values...)
			} else {
				out.allowLabels = append(out.allowLabels, c.Values...)
			}
		}
	}
	return out
}

func (c compiledFilter) forType(typ core.MediaType, ownerRating bool) core.Filter {
	var f core.Filter
	if !ownerRating {
		f.ContentRatings = append([]string(nil), c.allowRatings...)
		f.ExcludeContentRatings = append([]string(nil), c.denyRatings...)
		f.MaxContentRating = c.maxRating
		f.MinContentRating = c.minRating
	}
	f.IncludeCollectionNames = append([]string(nil), c.allowLabels...)
	f.ExcludeCollectionNames = append([]string(nil), c.denyLabels...)
	_ = typ
	return f
}

func shareFilterFor(t *core.Title, share compiledShare) compiledFilter {
	if t == nil {
		return compiledFilter{}
	}
	switch t.Type {
	case core.TypeShow, core.TypeSeason, core.TypeEpisode:
		return share.tv
	default:
		return share.movies
	}
}

func (s *Service) sharePassesCompiled(ctx context.Context, t *core.Title, f compiledFilter) bool {
	if t == nil {
		return true
	}
	enf := contentrating.EffectiveEnforcement(t.EnforcementRating, t.ContentRating, t.Adult, t.Keywords)
	if !ratingCompiledPasses(t.ContentRating, enf, f) {
		return false
	}
	return s.labelCompiledPasses(ctx, t, f)
}

func (f compiledFilter) hasRatingRestriction() bool {
	return f.maxRating != "" || f.minRating != "" || len(f.allowRatings) > 0 || len(f.denyRatings) > 0
}

func ratingCompiledPasses(rating, enf string, f compiledFilter) bool {
	if f.hasRatingRestriction() && enf == contentrating.UncertifiedAdult {
		return false
	}
	if f.maxRating != "" {
		if !ratingClausePasses(rating, enf, shareClause{lte: true, values: []string{f.maxRating}}) {
			return false
		}
	}
	if f.minRating != "" {
		if !ratingClausePasses(rating, enf, shareClause{gte: true, values: []string{f.minRating}}) {
			return false
		}
	}
	if len(f.allowRatings) > 0 && !ratingClausePasses(rating, enf, shareClause{values: f.allowRatings}) {
		return false
	}
	if len(f.denyRatings) > 0 && !ratingClausePasses(rating, enf, shareClause{negate: true, values: f.denyRatings}) {
		return false
	}
	return true
}

func (s *Service) labelCompiledPasses(ctx context.Context, t *core.Title, f compiledFilter) bool {
	if len(f.allowLabels)+len(f.denyLabels) == 0 {
		return true
	}
	if s.ownerTags != nil {
		return s.taggedLabelPasses(ctx, t, f)
	}
	if len(f.denyLabels) > 0 && !labelClausePasses(t, shareClause{negate: true, values: f.denyLabels}) {
		return false
	}
	allow := len(f.allowLabels) == 0 || labelClausePasses(t, shareClause{values: f.allowLabels})
	key := t.Key
	if t.Type == core.TypeSeason || t.Type == core.TypeEpisode {
		key = t.ShowKey
	}
	if !s.ownerCollectionLabels || !key.IsTitleKey() || (allow && len(f.denyLabels) == 0) {
		return allow
	}
	var predicates []string
	var args []any
	for _, part := range []struct {
		labels []string
		deny   bool
	}{{f.allowLabels, false}, {f.denyLabels, true}} {
		if (allow && !part.deny) || len(part.labels) == 0 {
			continue
		}
		pred, bind := sharefilter.OwnerCollectionProbeSQL(store.DialectOf(s.db), "CAST(? AS BIGINT)", part.labels)
		if part.deny {
			pred = "NOT " + pred
		}
		predicates = append(predicates, pred)
		args = append(args, key)
		args = append(args, bind...)
	}
	matches, err := sharefilter.RetryLabelProbe("SELECT "+strings.Join(predicates, " AND "), func(query string) (bool, error) {
		var matches bool
		err := s.db.QueryRowContext(ctx, query, args...).Scan(&matches)
		return matches, err
	})
	return err == nil && matches
}

func (s *Service) taggedLabelPredicate(f compiledFilter) (string, []any) {
	return s.shareLabelPredicate(f, "facts.name", "facts.title_key", "facts.show_key")
}

func (s *Service) shareLabelPredicate(f compiledFilter, name, titleKey, showKey string) (string, []any) {
	var predicates []string
	var args []any
	keySQL := ""
	if s.ownerCollectionLabels {
		keySQL = "COALESCE(NULLIF(" + showKey + ",0)," + titleKey + ")"
	}
	for _, part := range []struct {
		labels []string
		deny   bool
	}{{f.allowLabels, false}, {f.denyLabels, true}} {
		if len(part.labels) == 0 {
			continue
		}
		pred, bind := sharefilter.CollectionLabelProbeSQL(store.DialectOf(s.db), name, keySQL, part.labels, part.deny, titleKey, showKey)
		predicates = append(predicates, pred)
		args = append(args, bind...)
	}
	return strings.Join(predicates, " AND "), args
}

// CollectionsExcludedByShareLabels proves that a published collection
// cannot serve a title of typ under this viewer's share labels. This
// considers all stored members regardless of whether they appear in Browse.
func (s *Service) CollectionsExcludedByShareLabels(ctx context.Context, viewer *core.User, typ core.MediaType, ids []int64) (map[int64]bool, error) {
	if len(ids) == 0 || s.ownerTags == nil || (typ != core.TypeMovie && typ != core.TypeShow) {
		return nil, nil
	}
	filter := shareFilterFor(&core.Title{Type: typ}, s.compiledFor(viewer))
	predicate, args := s.shareLabelPredicate(filter, "t.collection_name", "t.key", "t.show_key")
	if predicate == "" {
		return nil, nil
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	source := "SELECT value FROM json_each(?)"
	if store.DialectOf(s.db) == store.Postgres {
		source = "SELECT CAST(value AS BIGINT) FROM json_array_elements_text(CAST(? AS JSON))"
	}
	args = append([]any{string(typ)}, args...)
	query := `WITH requested(id) AS (` + source + `)
		SELECT cs.id FROM requested r CROSS JOIN collections_specs cs
		WHERE cs.id=r.id AND cs.members_plain=1 AND NOT EXISTS (
			SELECT 1 FROM collections_members m CROSS JOIN catalog_titles t
			WHERE m.spec_id=cs.id AND m.shared=1 AND t.key=m.key AND t.type=? AND ` + predicate + `
			LIMIT 1 OFFSET 0
		)`
	if store.DialectOf(s.db) == store.SQLite && len(ids) > 1 && len(filter.allowLabels) > 0 &&
		len(args) <= sharefilter.SQLiteCollectionMemberVisibilityMaxArgs {
		// A sparse allow list can reject every member of many collections.
		// Reuse the full label verdict for titles those collections share.
		requested := `SELECT cs.id FROM json_each(?) r CROSS JOIN collections_specs cs
			WHERE cs.id=r.value AND cs.members_plain=1`
		query, args = sharefilter.SQLiteCollectionMemberVisibilityCTEs(requested, "t.type=? AND "+predicate, []any{string(encoded)}, args)
		query += ` SELECT spec_id FROM collection_visibility WHERE NOT present`
	} else {
		args = append([]any{string(encoded)}, args...)
	}
	rows, err := sharefilter.RetryLabelProbe(query, func(query string) (*sql.Rows, error) {
		return s.db.QueryContext(ctx, query, args...)
	})
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	excluded := make(map[int64]bool)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		excluded[id] = true
	}
	return excluded, rows.Err()
}

// taggedLabelPasses reads one title's label decision on the caller's
// context when no matching verdict from PrepareTitlePolicy is available.
func (s *Service) taggedLabelPasses(ctx context.Context, t *core.Title, f compiledFilter) bool {
	predicate, args := s.taggedLabelPredicate(f)
	args = append(args, t.CollectionName, int64(t.Key), int64(t.ShowKey))
	query := "SELECT " + predicate +
		" FROM (SELECT CAST(? AS TEXT) AS name, CAST(? AS BIGINT) AS title_key, CAST(? AS BIGINT) AS show_key) facts"
	matches, err := sharefilter.RetryLabelProbe(query, func(query string) (bool, error) {
		var matches bool
		err := s.db.QueryRowContext(ctx, query, args...).Scan(&matches)
		return matches, err
	})
	return err == nil && matches
}

func ratingClausePasses(rating, enf string, c shareClause) bool {
	if c.lte || c.gte {
		if len(c.values) == 0 {
			return true
		}
		limit := contentrating.EnforceLevelOf(c.values[0])
		have := contentrating.EnforceLevelOf(enf)
		if have == contentrating.Unrated {
			have = contentrating.EnforceLevelOf(rating)
		}
		if limit == contentrating.Unrated || have == contentrating.Unrated {
			return false
		}
		if c.lte {
			return have <= limit
		}
		return have >= limit
	}
	match := ratingValueMatch(rating, enf, c.values)
	if c.negate {
		return !match
	}
	return match
}

func ratingValueMatch(rating, enf string, values []string) bool {
	have := strings.TrimSpace(rating)
	haveLevel := contentrating.EnforceLevelOf(enf)
	if haveLevel == contentrating.Unrated {
		haveLevel = contentrating.EnforceLevelOf(have)
	}
	nonUSOrUnratedDisplay := have == "" || contentrating.IsNotRated(have) || contentrating.Parse(have).Country != "US"
	for _, want := range values {
		w := strings.TrimSpace(want)
		if isNoneRating(w) {
			if enf == "" && haveLevel == contentrating.Unrated && (have == "" || contentrating.IsNotRated(have)) {
				return true
			}
			continue
		}
		if strings.EqualFold(have, w) {
			return true
		}
		if nonUSOrUnratedDisplay && contentrating.Parse(w).Country == "US" {
			wantLevel := contentrating.EnforceLevelOf(w)
			if wantLevel == contentrating.Unrated {
				continue
			}
			if haveLevel == wantLevel {
				return true
			}
			if strings.EqualFold(w, "TV-MA") && haveLevel == contentrating.Adult {
				return true
			}
		}
	}
	return false
}

func isNoneRating(v string) bool {
	return strings.EqualFold(v, "None") || strings.EqualFold(v, "NR")
}

func labelClausePasses(t *core.Title, c shareClause) bool {
	have := strings.TrimSpace(t.CollectionName)
	if have == "" {
		return c.negate // it can't be shown to carry the label
	}
	match := false
	for _, want := range c.values {
		if want != "" && strings.EqualFold(have, want) {
			match = true
			break
		}
	}
	if c.negate {
		return !match
	}
	return match
}

func ownerSetsRating(u *core.User) bool {
	return u != nil && strings.TrimSpace(u.MaxContentRating) != ""
}

// AllowDownloads implements core.DownloadAccessPolicy. An owner-set Ether
// flag wins; otherwise plex.tv allowSync=0 refuses the queue. Friends then
// follow the owner's AllowFriends setting.
func (s *Service) AllowDownloads(u *core.User) bool {
	if u == nil {
		return false
	}
	if u.IsOwner {
		return true
	}
	p := s.Get(u.ID)
	if p.AllowDownloads != nil {
		return *p.AllowDownloads
	}
	share := s.compiledFor(u)
	if share.allowSync != nil && !*share.allowSync {
		return false
	}
	s.mu.RLock()
	fn := s.friendsDownloads
	s.mu.RUnlock()
	if fn != nil {
		return fn()
	}
	return true
}

// ShareFilterPart is one owner-readable clause of a plex.tv share filter.
type ShareFilterPart = sharefilter.Part
