package experience

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

const maxIndexedExclusions = 2000

// maxIndexedExclusionSet bounds the hidden keys one SQL page may exclude.
// The catalogue binds a large set as one array (catalog keyMembership), so
// step aside's tens of thousands of held titles stay on the indexed path.
const maxIndexedExclusionSet = 1_000_000

// indexedLibraryPage asks the catalogue for the requested offset and limit.
// It is used only when the SQL predicate already includes this viewer's
// exclusions. A page that still fails the in-process checks is refused so the
// caller scans, which is the path for filters SQL cannot see.
func (s *Service) indexedLibraryPage(ctx context.Context, v *core.User, library *Library, q frontend.ItemQuery) (core.Page, bool, error) {
	if s == nil || s.d.PageExclusions == nil || s.d.Browse == nil || library == nil || v == nil {
		return core.Page{}, false, nil
	}
	if !indexedBrowseQuery(library, q) {
		return core.Page{}, false, nil
	}
	filter := q.Filter
	if library.Type != "" {
		filter.Type = library.Type
	} else if len(q.Types) == 1 {
		filter.Type = q.Types[0]
	}
	effType := filter.Type
	ex := s.d.PageExclusions(ctx, v, effType)
	if ex.Err != nil {
		return core.Page{}, false, ex.Err
	}
	filter, fits, none := viewerBrowseFilter(filter, v, ex, effType)
	if !fits {
		return core.Page{}, false, nil
	}
	if none {
		return core.Page{Items: []core.Title{}, Total: 0, TotalExact: true}, true, nil
	}
	filter, fits, none, err := s.userStateFilter(ctx, v, filter, q)
	if err != nil || !fits {
		return core.Page{}, false, err
	} else if none {
		return core.Page{Items: []core.Title{}, Total: 0, TotalExact: true}, true, nil
	}
	bq := core.BrowseQuery{Filter: filter, Sort: q.Sort, Desc: q.Desc, Offset: max(q.Offset, 0), Limit: q.Limit, NoTotal: q.NoTotal, CheapTotal: q.CheapTotal}
	if bq.Sort == "" && q.MediaBrowserTypes {
		bq.Sort, bq.Desc = core.SortPopularity, true
	}
	// Stremio catalogue cards without extra filters use title fields and
	// artwork. Hydrate only what the active visibility policies need.
	bq.ListPolicyFacts = s.d.Protocol == "stremio" && plainItemFilter(q.Filter)
	if q.Sort.IsLastViewed() {
		bq.Sort = core.SortTitle
		bq.SortLastViewed = true
		bq.SortViewerID = v.ID
	}
	countWatched := !core.BoundedItemTotals(ctx) && !q.SeekOnly && !q.Resumable && q.Watched != nil && (!q.NoTotal || q.CheapTotal) && s.d.CountWatched != nil
	if countWatched {
		// A state predicate is not a cacheable count: counting it scanned
		// the whole type on every page. The total comes from the viewer's
		// watch rows instead (and the type's cached/tallied count for unplayed).
		bq.NoTotal = true
		bq.CheapTotal = false
	}
	if q.SeekOnly && core.TallyOnlyFacetReads(ctx) {
		return core.Page{}, false, core.ErrLibraryPageUnavailable
	}
	if q.IndexedOnly && q.After != 0 && (!core.BrowseSeekable(bq) || core.TallyOnlyFacetReads(ctx)) {
		return core.Page{}, false, core.ErrSeekUnavailable
	}
	var page core.Page
	var checkpoint string
	if core.TallyOnlyFacetReads(ctx) {
		page, err = s.d.Browse(ctx, bq)
	} else if q.After != 0 && core.BrowseSeekable(bq) {
		bq.AfterKey, bq.Offset = q.After, 0
		page, err = s.d.Browse(ctx, bq)
		if !page.TotalExact {
			page.Total += q.Offset
		}
	} else {
		checkpoint = s.libraryPageCheckpoint(v, bq)
		page, err = s.browsePageEnd(ctx, bq, checkpoint, q.SeekOnly)
		if q.SeekOnly && q.MediaBrowserTypes && errors.Is(err, core.ErrLibraryPageUnavailable) {
			// Clients can open a cold StartIndex directly. Let SQL find the
			// ordinal without hydrating any of the preceding titles.
			page, err = s.d.Browse(ctx, bq)
		}
	}
	if err != nil {
		return core.Page{}, false, err
	}
	if countWatched {
		total, exact, werr := s.watchedTotal(ctx, v, filter, *q.Watched, q.NoTotal && q.CheapTotal)
		if werr != nil {
			return core.Page{}, false, werr
		}
		if exact {
			page.Total, page.TotalExact = total, true
		} else {
			page.TotalExact = false
		}
	}
	if !s.indexedPageHolds(ctx, v, page.Items, q, ex.AvailabilityInSQL) {
		return core.Page{}, false, nil
	}
	if checkpoint != "" {
		if q.SeekOnly && checkpoint != s.libraryPageCheckpoint(v, bq) {
			return core.Page{}, false, core.ErrLibraryPageUnavailable
		}
		s.rememberPageEnd(checkpoint, bq.Offset, page)
	}
	if ex.AvailabilityInSQL && (filter.Type == core.TypeMovie || filter.Type == core.TypeShow) && !core.TallyOnlyFacetReads(ctx) {
		responseexpiry.ReportAvailabilityScope(ctx)
	}
	return page, true, nil
}

// libraryPageCheckpoint scopes an ordinal boundary to the same viewer,
// filter, order and catalogue generation.
func (s *Service) libraryPageCheckpoint(v *core.User, q core.BrowseQuery) string {
	if s.cursors == nil || q.Limit <= 0 || !core.BrowseSeekable(q) {
		return ""
	}
	var generation uint64
	if s.d.BrowseGeneration != nil {
		generation = s.d.BrowseGeneration()
	}
	cf := q.Filter
	cf.MovieGateCutoff, cf.ShowGateCutoff, cf.EpisodeGateCutoff, cf.GateNow = cf.MovieGateCutoff/60, cf.ShowGateCutoff/60, cf.EpisodeGateCutoff/60, cf.GateNow/60
	cf.GateRev = 0
	cf.SharedGateRevision = ""
	cf.GateSeedCutoff /= 60
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d|%d|%+v|%s|%v", v.ID, generation, cf, q.Sort, q.Desc)))
	return "page|" + hex.EncodeToString(sum[:16]) + "|"
}

// Jellyfin and Emby page by StartIndex. Use the preceding page's last
// title to seek to that ordinal without walking the earlier rows again.
func (s *Service) browsePageEnd(ctx context.Context, q core.BrowseQuery, key string, seekOnly bool) (core.Page, error) {
	if key != "" && q.Offset > 0 {
		if after, ok := s.cursors.get(key + strconv.Itoa(q.Offset)); ok {
			seek := q
			seek.AfterKey, seek.Offset = after, 0
			if seekOnly && !q.NoTotal && !core.BoundedItemTotals(ctx) {
				seek.NoTotal, seek.CheapTotal, seek.TalliedTotalOnly = true, true, true
			}
			page, err := s.d.Browse(ctx, seek)
			if err == nil {
				if seekOnly && !q.NoTotal && !page.TotalExact && !core.BoundedItemTotals(ctx) {
					return core.Page{}, core.ErrLibraryPageUnavailable
				}
				if (q.NoTotal || core.BoundedItemTotals(ctx)) && !page.TotalExact {
					page.Total += q.Offset
				}
				return page, nil
			}
			if !errors.Is(err, core.ErrSeekUnavailable) {
				return core.Page{}, err
			}
		}
	}
	if seekOnly {
		return core.Page{}, core.ErrLibraryPageUnavailable
	}
	return s.d.Browse(ctx, q)
}

func (s *Service) rememberPageEnd(key string, offset int, page core.Page) {
	if n := len(page.Items); n > 0 {
		s.cursors.put(key+strconv.Itoa(offset+n), page.Items[n-1].Key)
	}
}

// userStateFilter folds a played or favorite filter into the SQL filter:
// played is a watch-state predicate, favorites the viewer's favorite keys
// (included, or excluded for "not a favorite"). fits is false when the
// favorites are too many for one predicate.
func (s *Service) userStateFilter(ctx context.Context, v *core.User, filter core.Filter, q frontend.ItemQuery) (out core.Filter, fits, none bool, err error) {
	if q.Favorite != nil {
		if s.d.FavoriteTitleKeys == nil || filter.IncludeKeys != nil {
			return filter, false, false, nil
		}
		type favoriteKeys struct {
			keys []core.RatingKey
			all  bool
		}
		key := fmt.Sprintf("experience:favorite-browse-keys:%p:%d", s, v.ID)
		candidates, err := reqmemo.Do(ctx, key, func() (favoriteKeys, error) {
			keys, all, err := s.d.FavoriteTitleKeys(ctx, v, maxIndexedExclusions)
			return favoriteKeys{keys: keys, all: all}, err
		})
		keys := candidates.keys
		if err != nil || !candidates.all || len(keys) > maxIndexedExclusions {
			return filter, false, false, err
		}
		if *q.Favorite {
			if len(keys) == 0 {
				return filter, true, true, nil
			}
			filter.IncludeKeys = slices.Clone(keys)
		} else {
			filter.ExcludeKeys = append(filter.ExcludeKeys, keys...)
		}
	}
	filter = withWatched(filter, v, q.Watched)
	if q.Resumable {
		state := core.FilterGroup{UserID: v.ID, InProgress: boolPtr(true)}
		if filter.Group == nil {
			filter.Group = &state
		} else {
			filter.Group = &core.FilterGroup{Operator: "and", Children: []core.FilterGroup{*filter.Group, state}}
		}
	}
	return filter, true, false, nil
}

// withWatched adds the played (or unplayed) predicate for v.
func withWatched(filter core.Filter, v *core.User, watched *bool) core.Filter {
	if watched == nil {
		return filter
	}
	state := core.FilterGroup{UserID: v.ID, Unwatched: boolPtr(!*watched)}
	if filter.Group == nil {
		filter.Group = &state
	} else {
		filter.Group = &core.FilterGroup{Operator: "and", Children: []core.FilterGroup{*filter.Group, state}}
	}
	return filter
}

func boolPtr(b bool) *bool { return &b }

// watchedTotal is a played or unplayed listing's total: the viewer's played
// titles matching the filter, read from their watch rows, or the type's
// (cached) count less those. filter carries the state predicate, which is
// removed for both counts.
func (s *Service) watchedTotal(ctx context.Context, v *core.User, filter core.Filter, watched, cheapOnly bool) (int, bool, error) {
	plain := filter
	if g := plain.Group; g != nil {
		if g.Unwatched != nil && g.UserID == v.ID && g.Operator == "" {
			plain.Group = nil
		} else if g.Operator == "and" && len(g.Children) == 2 {
			first := g.Children[0]
			plain.Group = &first
		}
	}
	played, err := s.d.CountWatched(ctx, plain, v.ID)
	if err != nil {
		return 0, false, err
	}
	if watched {
		return played, true, nil
	}
	bq := core.BrowseQuery{Filter: plain, Limit: 1}
	if cheapOnly {
		bq.NoTotal = true
		bq.CheapTotal = true
	}
	all, err := s.d.Browse(ctx, bq)
	if err != nil {
		return 0, false, err
	}
	if cheapOnly && !all.TotalExact {
		return 0, false, nil
	}
	return max(all.Total-played, 0), true, nil
}

// NewCollectionCardFilter builds the indexed viewer policy for collection
// cards, including custom visibility rules for a single granted library.
func NewCollectionCardFilter(
	libraries func(context.Context) []core.Library,
	exclusions func(context.Context, *core.User, core.MediaType) LibraryPageExclusions,
) func(context.Context, *core.User, core.MediaType) (core.Filter, bool, error) {
	return func(ctx context.Context, u *core.User, typ core.MediaType) (core.Filter, bool, error) {
		base := core.Filter{Type: typ, LocalOnly: true}
		if !u.IsOwner && len(u.AllowedLibraries) != 0 {
			allowed := false
			for _, lib := range libraries(ctx) {
				kind := lib.ContentKind()
				if !u.AllowsLibrary(lib.ID) || (kind == "" && !lib.FolderOnly()) || (kind != "" && kind != typ) {
					continue
				}
				allowed = true
				if len(u.AllowedLibraries) == 1 && !core.IsBuiltinLibrary(lib.ID) && !lib.IsPluginBacked() {
					base.ExtraRules = lib.Rules
					base.ExtraFallback = lib.VisibilityDefault
				}
				break
			}
			if !allowed {
				return core.Filter{}, false, nil
			}
		}
		ex := exclusions(ctx, u, typ)
		if ex.Err != nil {
			return core.Filter{}, false, ex.Err
		}
		f, fits, none := viewerBrowseFilter(base, u, ex, typ)
		return f, fits && !none, nil
	}
}

// viewerBrowseFilter folds what the viewer may not see into filter for a
// library of typ, so SQL pages and totals match the in-process checks:
// hidden keys, blocked genres and keywords, the tightest rating cap and the
// plex.tv share predicate. fits is false when the exclusions are too large
// for one predicate; none reports that no title can match.
func viewerBrowseFilter(filter core.Filter, v *core.User, ex LibraryPageExclusions, typ core.MediaType) (out core.Filter, fits, none bool) {
	if len(ex.Keys) > maxIndexedExclusionSet || len(ex.ExcludeGenres) > 64 || len(ex.ExcludeKeywords) > 64 {
		return filter, false, false
	}
	if typ == "" && !reflect.DeepEqual(ex.Movie, ex.Television) {
		return filter, false, false
	}
	out, none = applyViewerBrowseFilter(filter, v, ex, typ)
	return out, true, none
}

// Typed counts and activity queries bind exclusions through the catalogue's
// membership predicates, including when the viewer has a large exclusion set.
func applyViewerBrowseFilter(filter core.Filter, v *core.User, ex LibraryPageExclusions, typ core.MediaType) (core.Filter, bool) {
	filter.ExcludeKeys = append(append([]core.RatingKey{}, filter.ExcludeKeys...), ex.Keys...)
	filter.StepAsideProtocol = ex.Availability.StepAsideProtocol
	filter.StepAsideRevision = ex.Availability.StepAsideRevision
	filter.StepAsideSessionKeys = ex.Availability.StepAsideSessionKeys
	filter.GatePolicy = ex.Availability.GatePolicy
	filter.MovieGateCutoff = ex.Availability.MovieGateCutoff
	filter.ShowGateCutoff = ex.Availability.ShowGateCutoff
	filter.GateShowAired = ex.Availability.GateShowAired
	filter.EpisodeGateCutoff = ex.Availability.EpisodeGateCutoff
	filter.GateNow = ex.Availability.GateNow
	filter.GateUpcomingMovies = ex.Availability.GateUpcomingMovies
	filter.GateRev = ex.Availability.GateRev
	filter.SharedGateRevision = ex.Availability.SharedGateRevision
	filter.GateSeedCutoff = ex.Availability.GateSeedCutoff
	filter.HiddenMovieSeq = ex.Availability.HiddenMovieSeq
	filter.HiddenShowSeq = ex.Availability.HiddenShowSeq
	filter.HiddenEpisodeSeq = ex.Availability.HiddenEpisodeSeq
	filter.DigitalDiscovery = ex.Availability.DigitalDiscovery
	filter.DigitalDateEvidence = ex.Availability.DigitalDateEvidence
	filter.HomeReleaseOffsetDays = ex.Availability.HomeReleaseOffsetDays
	filter.AvailabilityKeepKeys = append(filter.AvailabilityKeepKeys, ex.Availability.AvailabilityKeepKeys...)
	filter.ExcludeGenres = append(append([]string{}, ex.ExcludeGenres...), filter.ExcludeGenres...)
	filter.ExcludeKeywords = append(append([]string{}, ex.ExcludeKeywords...), filter.ExcludeKeywords...)
	if v != nil {
		filter.CatalogViewerID = v.ID
		filter.MaxContentRating = tightenRating(filter.MaxContentRating, v.MaxContentRating)
	}
	share := ex.Movie
	if typ == core.TypeShow || typ == core.TypeSeason || typ == core.TypeEpisode {
		share = ex.Television
	}
	return MergeShareFilter(filter, share)
}

// MergeShareFilter narrows filter by a plex.tv share predicate. Allow lists
// intersect, so a client's own contentRating filter can only narrow a share;
// deny lists and collection names add; rating bounds tighten. none reports
// that the two allow lists have no rating in common.
func MergeShareFilter(filter, share core.Filter) (out core.Filter, none bool) {
	filter.ContentRatings, none = intersectRatingAllow(filter.ContentRatings, share.ContentRatings)
	filter.ExcludeContentRatings = append(append([]string{}, share.ExcludeContentRatings...), filter.ExcludeContentRatings...)
	filter.MinContentRating = cmp.Or(filter.MinContentRating, share.MinContentRating)
	filter.MaxContentRating = tightenRating(filter.MaxContentRating, share.MaxContentRating)
	filter.IncludeCollectionNames = append(append([]string{}, share.IncludeCollectionNames...), filter.IncludeCollectionNames...)
	filter.ExcludeCollectionNames = append(append([]string{}, share.ExcludeCollectionNames...), filter.ExcludeCollectionNames...)
	if len(share.RequireViewerTags) > 0 {
		filter.RequireViewerTags = share.RequireViewerTags
	}
	filter.ExcludeTags = append(append([]string(nil), filter.ExcludeTags...), share.ExcludeTags...)
	return filter, none
}

// intersectRatingAllow is the intersection of a client rating allow list with
// a plex.tv share allow list, where an empty list allows everything. Foreign
// labels in the client filter match the US band that governs them in the share.
func intersectRatingAllow(a, b []string) ([]string, bool) {
	switch {
	case len(b) == 0:
		return a, false
	case len(a) == 0:
		return append([]string(nil), b...), false
	}
	var out []string
	for _, x := range a {
		enf := contentrating.EnforceRating(x)
		if matchesFilterRatings(x, enf, b) {
			out = append(out, x)
		}
	}
	return out, len(out) == 0
}

func tightenRating(current, extra string) string {
	if extra != "" && (current == "" || int(contentrating.EnforceLevelOf(extra)) < int(contentrating.EnforceLevelOf(current))) {
		return extra
	}
	return current
}

// visibleBrowseTitles joins library membership and availability once per
// catalogue chunk, before the caller expands series or applies pagination.
func (s *Service) visibleBrowseTitles(ctx context.Context, v *core.User, vis Visibility, titles []core.Title) []core.Title {
	sections := s.sectionOrFilterAllowedBatch(ctx, v, titles, s.d.Visibility.SectionFor)
	ctx = vis.PrepareLocalMovies(ctx, v, titles)
	allowed := make([]core.Title, 0, len(titles))
	for _, title := range titles {
		if sections[title.Key] && vis.Playable(ctx, v, &title) {
			allowed = append(allowed, title)
		}
	}
	if len(allowed) == 0 {
		return allowed
	}
	available := make(map[core.RatingKey]bool, len(allowed))
	for _, title := range vis.Available(ctx, v, allowed) {
		available[title.Key] = true
	}
	visible := allowed[:0]
	for _, title := range allowed {
		if available[title.Key] {
			visible = append(visible, title)
		}
	}
	return visible
}

func (s *Service) indexedPageHolds(ctx context.Context, v *core.User, items []core.Title, q frontend.ItemQuery, availabilityInSQL bool) bool {
	if len(items) == 0 {
		return true
	}
	// Check the supplied catalogue projections before reading their state.
	// The state reader can then use the page's authorization instead of
	// loading the same titles again to authorize the favorites lookup.
	check := q
	check.Watched, check.Favorite, check.Resumable = nil, nil, false
	vis := withoutSectionCheck(s.d.Visibility)
	kept := items
	if !availabilityInSQL {
		kept = vis.Available(ctx, v, items)
	}
	have := make(map[core.RatingKey]bool, len(kept))
	for _, title := range kept {
		have[title.Key] = true
	}
	ctx = vis.PrepareLocalMovies(ctx, v, items)
	for i := range items {
		title := items[i]
		if !have[title.Key] || !vis.Playable(ctx, v, &title) {
			return false
		}
		ok, err := s.matchesUserQuery(ctx, v, title, check)
		if err != nil || !ok {
			return false
		}
	}
	return s.pageStateHolds(ctx, v, items, q)
}

func (s *Service) browseWatchStates(ctx context.Context, v *core.User, titles []core.Title) (map[core.RatingKey]core.WatchStatus, error) {
	keys := make([]core.RatingKey, len(titles))
	for i := range titles {
		keys[i] = titles[i].Key
	}
	return s.d.State.GetMany(ctx, v.ID, keys)
}

// pageStateHolds checks the played, resumable and favorite filters in one
// read each (the watch state includes writes not yet stored, so a page the SQL
// predicate admitted can still fail and fall back to the scan).
func (s *Service) pageStateHolds(ctx context.Context, v *core.User, items []core.Title, q frontend.ItemQuery) bool {
	if q.Watched != nil {
		watched, err := s.titlesWatched(ctx, v, items)
		if err != nil {
			return false
		}
		for _, item := range items {
			if watched[item.Key] != *q.Watched {
				return false
			}
		}
	}
	if q.Resumable {
		states, err := s.browseWatchStates(ctx, v, items)
		if err != nil {
			return false
		}
		for _, item := range items {
			if states[item.Key].ViewOffset <= 0 {
				return false
			}
		}
	}
	if q.Favorite != nil {
		if s.d.IsFavoriteMany == nil {
			return false
		}
		keys := make([]core.RatingKey, len(items))
		for i := range items {
			keys[i] = items[i].Key
		}
		// The batched read takes favourites from the stored set; a viewer
		// whose favourites are answered elsewhere reads them through
		// IsFavoriteMany.
		if facts, ok := s.d.State.(pageUserData); ok && (s.d.FavoritesElsewhere == nil || !s.d.FavoritesElsewhere(ctx, v)) {
			data, err := facts.PageUserData(ctx, v.ID, keys)
			if err != nil {
				return false
			}
			for _, key := range keys {
				if data[key].IsFavorite != *q.Favorite {
					return false
				}
			}
			return true
		}
		favorites, err := s.d.IsFavoriteMany(ctx, v, keys)
		if err != nil {
			return false
		}
		for _, k := range keys {
			if favorites[k] != *q.Favorite {
				return false
			}
		}
	}
	return true
}

// indexedBrowseQuery is a single catalogue page. A recursive movie library is
// still that page: movies have no children. A recursive show or mixed library
// is not, once the request can include seasons or episodes.
func indexedBrowseQuery(library *Library, q frontend.ItemQuery) bool {
	if library == nil || q.Season != nil || q.AdjacentTo != 0 || q.StartAt != 0 || q.Limit <= 0 {
		return false
	}
	if library.Type == "" {
		for _, typ := range q.Types {
			if typ != core.TypeMovie && typ != core.TypeShow {
				return false
			}
		}
	} else {
		// A Movie+Series ask within one library still names only its root rows.
		mixedRoots := containsMediaType(q.Types, library.Type) && (library.Type == core.TypeMovie || library.Type == core.TypeShow)
		for _, typ := range q.Types {
			if typ != library.Type && !(mixedRoots && (typ == core.TypeMovie || typ == core.TypeShow)) {
				return false
			}
		}
	}
	if (library.Type == core.TypeShow || library.Type == "") && q.Recursive && (len(q.Types) == 0 || containsMediaType(q.Types, core.TypeSeason) || containsMediaType(q.Types, core.TypeEpisode)) {
		return false
	}
	return true
}

// IndexedLibraryCount returns the indexed size of one library without ever
// falling back to a full-library scan.
func (s *Service) IndexedLibraryCount(ctx context.Context, viewer *core.Viewer, viewID string) (int, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	if s == nil {
		return 0, errors.New("experience: library count unavailable")
	}
	if s.d.PluginLibraries != nil {
		v, err := s.viewer(ctx, viewer)
		if err != nil {
			return 0, err
		}
		id, err := strconv.Atoi(viewID)
		if err != nil {
			return 0, core.ErrNotFound
		}
		lib, err := s.d.PluginLibraries.Library(ctx, core.LibraryID(id))
		if err != nil {
			return 0, core.ErrNotFound
		}
		mt, _, ok := s.publishedLibrary(ctx, lib)
		if !ok {
			return 0, core.ErrNotFound
		}
		if !v.AllowsLibrary(lib.ID) {
			return 0, nil
		}
		switch lib.Source {
		case core.LibraryPlugin:
			return s.d.PluginLibraries.Count(ctx, lib)
		case core.LibraryBuiltin, core.LibraryCatalog, core.LibraryCollection:
			filter := s.libraryBrowseFilter(ctx, v, lib, core.Filter{})
			if lib.FolderOnly() {
				ctx = core.WithLibraryVisibilityScope(ctx, filter)
			}
			var total int
			types := []core.MediaType{mt}
			if mt == "" {
				types = []core.MediaType{core.TypeMovie, core.TypeShow}
			}
			for _, typ := range types {
				count, err := s.countLibraryType(ctx, v, filter, typ)
				if err != nil {
					return 0, err
				}
				total += count
			}
			if lib.FolderOnly() && s.d.LocalPersonal != nil {
				personalTotal, err := s.d.LocalPersonal.Count(ctx, v, lib)
				if err != nil {
					return 0, err
				}
				total += personalTotal
			}
			return total, nil
		default:
			if s.d.CountBrowsable == nil {
				return 0, errors.New("experience: library count unavailable")
			}
			return s.d.CountBrowsable(ctx, mt)
		}
	}
	return s.LibraryCount(ctx, viewer, viewID)
}

func (s *Service) countLibraryType(ctx context.Context, v *core.User, filter core.Filter, typ core.MediaType) (int, error) {
	filter.Type = typ
	if s.d.PageExclusions == nil || s.d.CountLibraryBrowse == nil {
		return 0, errors.New("experience: indexed library count unavailable")
	}
	ex := s.d.PageExclusions(ctx, v, typ)
	if ex.Err != nil {
		return 0, ex.Err
	}
	filter, none := applyViewerBrowseFilter(filter, v, ex, typ)
	if none {
		return 0, nil
	}
	total, err := s.d.CountLibraryBrowse(ctx, filter)
	if err == nil && ex.AvailabilityInSQL && (typ == core.TypeMovie || typ == core.TypeShow) {
		responseexpiry.ReportAvailabilityScope(ctx)
	}
	return total, err
}
