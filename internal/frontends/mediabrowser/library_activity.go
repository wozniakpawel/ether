package mediabrowser

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/paging"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/perftrace"
)

func latestPlayedQuery(r *http.Request) (bool, bool, error) {
	values := route.Query(r.URL.Query(), "IsPlayed")
	if len(values) == 0 || (len(values) == 1 && values[0] == "") {
		return false, false, nil
	}
	if len(values) != 1 {
		return false, false, errors.New("ambiguous IsPlayed")
	}
	played, err := strconv.ParseBool(values[0])
	if err != nil {
		return false, false, err
	}
	return played, true, nil
}

// activityView reads ParentId as a library view. parentId naming an item
// (a series or season) is not a view and reports exists=false so the resume
// path can scope to that item instead of 404ing: Jellyfin for Roku asks
// /UserItems/Resume?parentId=<series> to show a resume button (#421).
func activityView(r *http.Request) (string, bool, error) {
	values := libraryParents(r)
	if len(values) > 1 {
		return "", false, errors.New("ambiguous parent")
	}
	if len(values) == 0 {
		return "", true, nil
	}
	raw := strings.TrimSpace(values[0])
	if raw == "" || strings.EqualFold(raw, jellyfinRootID()) {
		return "", true, nil
	}
	n, err := ids.ParseGUID(ids.View, raw)
	if err != nil {
		if _, keyErr := ids.ParseRatingKeyGUID(raw); keyErr == nil {
			return "", false, nil
		}
		return "", false, err
	}
	return ids.Decimal(n), true, nil
}

// activityParentKey is the series or season a resume query is scoped to, or 0
// when ParentId is absent or names a library view.
func activityParentKey(r *http.Request) frontend.RatingKey {
	values := libraryParents(r)
	if len(values) != 1 || values[0] == "" {
		return 0
	}
	if _, err := ids.ParseGUID(ids.View, values[0]); err == nil {
		return 0
	}
	key, err := ids.ParseRatingKeyGUID(values[0])
	if err != nil {
		return 0
	}
	return key
}

func (i *instance) libraryActivity(w http.ResponseWriter, r *http.Request, latest bool) {
	if latest {
		frontend.SetHomeBuildStage(r.Context(), "Latest added")
	}
	r = withJellyfinListFiles(withBrowseMemo(withListMediaEstimate(withSeriesStudioCache(r))))
	viewer, _, err := i.viewer(r)
	if err != nil || viewer == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	view, isView, err := activityView(r)
	jellyfinLatest := latest && i.protocol == "jellyfin"
	if err != nil && jellyfinLatest {
		parents := libraryParents(r)
		if len(parents) == 1 {
			if parent, parseErr := uuid.Parse(strings.TrimSpace(parents[0])); parseErr == nil {
				// Jellyfin uses the zero GUID for an unscoped request.
				// An unfamiliar ID identifies a shelf we cannot serve.
				view, isView, err = "", parent == uuid.Nil, nil
			}
		}
	}
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if !isView {
		// Resume can scope to a series or season. Jellyfin Home can
		// render a shelf whose parent has no Latest feed as an empty list.
		if jellyfinLatest {
			i.replyItems(w, r, []any{})
			return
		}
		if latest {
			http.NotFound(w, r)
			return
		}
		i.resumeUnderParent(w, r, viewer)
		return
	}
	defaultLimit := 50
	if latest {
		// Jellyfin's and Emby's Latest answer 20 rows when no Limit is sent
		// (Jellyfin's GetLatestMedia "int limit = 20", its OpenAPI default;
		// Emby's GetLatestMedia sets Limit = 20).
		defaultLimit = 20
	}
	offset, limit := queryInt(r, "StartIndex", 0), queryInt(r, "Limit", defaultLimit)
	if limit == 0 {
		if latest {
			i.replyItems(w, r, []any{})
		} else {
			i.replyItems(w, r, i.queryResult([]any{}, 0, offset))
		}
		return
	}
	if offset > 500 || limit > 500 || offset > 500-limit {
		http.Error(w, "Unsupported page", http.StatusBadRequest)
		return
	}
	if latest {
		played, set, err := latestPlayedQuery(r)
		if err != nil {
			http.Error(w, "Invalid IsPlayed", http.StatusBadRequest)
			return
		}
		if !set {
			// Both servers default HidePlayedInLatest to true, so an omitted
			// IsPlayed hides played items. An explicit query value wins.
			played = false
		}
		ctx := frontend.WithLatestPlayed(r.Context(), played)
		if i.host.Experience != nil {
			// Keep Latest on stored titles. A stale parent can refresh in the
			// background while the entire page uses its mirrored facts.
			ctx = i.host.Experience.NoProviderWait(ctx)
		}
		query := frontend.ItemQuery{MediaBrowserTypes: true}
		parseIncludedItemTypes(r, &query)
		r = r.WithContext(frontend.WithLatestTypes(ctx, query))
	}
	if view != "" {
		if n, e := strconv.ParseInt(view, 10, 64); e == nil && ids.PersonalView(n) {
			i.writePersonalActivity(w, r, viewer, n, latest, offset, limit)
			return
		}
		if n, e := strconv.ParseInt(view, 10, 64); e == nil && (n == collectionsViewNumber || n == liveTVViewNumber || n == catchUpViewNumber) {
			// The Collections, Live TV and Catch-up folders are this frontend's own
			// views, not libraries: nothing in them is recently added or
			// resumable (Jellyfin answers an empty list). Findroid asks
			// Latest for every movies/tvshows/boxsets view on Home and shows
			// "Invalid HTTP status in response: 404" for the whole page when
			// one of them fails.
			if latest {
				i.replyItems(w, r, []any{})
			} else {
				i.replyItems(w, r, i.queryResult([]any{}, 0, offset))
			}
			return
		}
	}
	// Infuse Direct requests a Latest shelf for each UserViews folder.
	// Keep its library navigation intact and use the Designer folders for
	// shelf content. The unscoped Latest endpoint still serves recent media.
	if latest && view != "" && i.hasDesignerHome() && strings.EqualFold(device(r).Client, "Infuse-Direct") && len(i.configurationShelves(r, viewer)) > 0 {
		i.replyItems(w, r, []any{})
		return
	}
	service, ok := i.host.Experience.(frontend.LibraryActivity)
	if !ok {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	if jellyfinLatest {
		r = r.WithContext(frontend.WithPublishedAvailability(i.host.Experience.NoProviderWait(r.Context())))
	}
	count := offset + limit
	var titles []frontend.Title
	total := 0
	totalExact := true
	added := map[frontend.RatingKey]any{}
	if latest {
		groups := route.Query(r.URL.Query(), "GroupItems")
		if len(groups) > 1 {
			http.Error(w, "Invalid grouping", http.StatusBadRequest)
			return
		}
		group := true
		if len(groups) == 1 {
			group, err = strconv.ParseBool(groups[0])
			if err != nil {
				http.Error(w, "Invalid grouping", http.StatusBadRequest)
				return
			}
		}
		perftrace.CataloguePhase(r.Context(), "latest_candidates")
		ctx := r.Context()
		if i.protocol == "emby" && r.PathValue("userId") != "" {
			ctx = frontend.WithEmbyUserLatest(ctx)
		}
		var rows []frontend.LatestItem
		if grouped, ok := i.host.Experience.(frontend.LibraryActivityGrouping); ok {
			rows, err = grouped.LatestAddedGrouped(ctx, viewer, device(r), view, count, group)
		} else if group {
			rows, err = service.LatestAdded(ctx, viewer, device(r), view, count)
		} else {
			http.Error(w, "Unavailable", http.StatusServiceUnavailable)
			return
		}
		for _, row := range rows {
			titles = append(titles, row.Title)
			if row.AddedAt != nil {
				added[row.Title.Key] = wireTime(*row.AddedAt)
			}
		}
		total = len(titles)
		titles = paging.Slice(titles, offset, limit)
	} else {
		var types []frontend.MediaType
		asked := false
		for _, value := range route.Query(r.URL.Query(), "MediaTypes") {
			for _, typ := range strings.Split(value, ",") {
				if strings.TrimSpace(typ) == "" {
					continue
				}
				asked = true
				if strings.EqualFold(strings.TrimSpace(typ), "Video") {
					types = []frontend.MediaType{"movie", "episode"}
				}
			}
		}
		if asked && len(types) == 0 {
			// Jellyfin Web asks for resumable Book and Audio rows on its home
			// screen. Ether resumes only video; other media types have no
			// resume items, which Jellyfin answers as an empty result.
			i.replyItems(w, r, i.queryResult([]any{}, 0, offset))
			return
		}
		requireExact := true
		values := route.Query(r.URL.Query(), "EnableTotalRecordCount")
		if len(values) > 1 {
			http.Error(w, "Invalid total option", http.StatusBadRequest)
			return
		}
		if len(values) == 1 {
			requireExact, err = strconv.ParseBool(values[0])
			if err != nil {
				http.Error(w, "Invalid total option", http.StatusBadRequest)
				return
			}
		}
		if len(types) == 0 {
			// Jellyfin and Emby resume rows are playable movies and episodes.
			// A season or series progress row is not a resume item.
			types = []frontend.MediaType{"movie", "episode"}
		}
		page, e := service.Resume(r.Context(), viewer, device(r), view, types, offset, limit, requireExact)
		err, titles, total, totalExact = e, page.Items, page.Total, page.TotalExact
		if err == nil && requireExact && !totalExact {
			http.Error(w, "Unavailable", http.StatusServiceUnavailable)
			return
		}
	}
	if err != nil {
		if latest && errors.Is(err, frontend.ErrNotFound) && view != "" && (jellyfinLatest || i.viewerHasView(r, viewer, view)) {
			// Jellyfin Home can request a view that disappeared since it
			// fetched the library list. Keep the empty result scoped to
			// that view, including views the viewer cannot access.
			i.replyItems(w, r, []any{})
			return
		}
		if errors.Is(err, frontend.ErrNotFound) {
			http.NotFound(w, r)
		} else {
			http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		}
		return
	}
	i.writeListedTitles(w, r, viewer, titles, added, total, totalExact, offset, latest)
}

// viewerHasView reports whether view (a decimal view id) is one of the
// viewer's library views.
func (i *instance) viewerHasView(r *http.Request, viewer *frontend.Viewer, view string) bool {
	views, err := i.host.Experience.Views(r.Context(), viewer)
	if err != nil {
		return false
	}
	for _, v := range views {
		if v.ID == view {
			return true
		}
	}
	return false
}

// resumeUnderParent answers /UserItems/Resume?parentId=<series or season>:
// the resumable descendants of that item. Jellyfin for Roku asks this for the
// resume button on a series or season page (#421). A parent that is not an
// item, or an item with no resumable child, is an empty result, never an
// error: some clients treat any error here as fatal.
func (i *instance) resumeUnderParent(w http.ResponseWriter, r *http.Request, viewer *frontend.Viewer) {
	parent := activityParentKey(r)
	if parent == 0 {
		http.NotFound(w, r)
		return
	}
	offset, limit := queryInt(r, "StartIndex", 0), queryInt(r, "Limit", 50)
	if limit == 0 {
		i.replyItems(w, r, i.queryResult([]any{}, 0, offset))
		return
	}
	if i.host.Experience == nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	requireExact := true
	if values := route.Query(r.URL.Query(), "EnableTotalRecordCount"); len(values) == 1 {
		requireExact, _ = strconv.ParseBool(values[0])
	}
	q := frontend.ItemQuery{Types: resumeUnderParentTypes(r), Recursive: true, Limit: showChildPageMax}
	page, err := i.host.Experience.Children(frontend.WithNoContainerExpand(r.Context()), viewer, device(r), parent, q)
	if err != nil {
		if errors.Is(err, frontend.ErrNotFound) {
			i.replyItems(w, r, i.queryResult([]any{}, 0, offset))
			return
		}
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	keys := make([]frontend.RatingKey, 0, len(page.Items))
	for _, title := range page.Items {
		keys = append(keys, title.Key)
	}
	perftrace.CataloguePhase(r.Context(), "activity_user_data")
	states, err := i.host.Experience.UserData(r.Context(), viewer, keys)
	if err != nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	var resumable []frontend.Title
	for _, title := range page.Items {
		if states[title.Key].ViewOffset > 0 {
			resumable = append(resumable, title)
		}
	}
	total := len(resumable)
	i.writeListedTitles(w, r, viewer, paging.Slice(resumable, offset, limit), nil, total, requireExact, offset, false)
}

// resumeUnderParentTypes mirrors the resume row: playable movies and episodes.
func resumeUnderParentTypes(r *http.Request) []frontend.MediaType {
	for _, value := range route.Query(r.URL.Query(), "MediaTypes") {
		for _, typ := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(typ), "Video") {
				return []frontend.MediaType{"movie", "episode"}
			}
		}
	}
	return []frontend.MediaType{"movie", "episode"}
}

func (i *instance) writeListedTitles(w http.ResponseWriter, r *http.Request, viewer *frontend.Viewer, titles []frontend.Title, added map[frontend.RatingKey]any, total int, totalExact bool, offset int, latest bool) {
	if latest {
		r = i.noteUnplayedCounts(r, viewer, titles)
	}
	r = r.WithContext(i.host.WithReleaseSummaryPage(r.Context(), titles, i.host.BrowseClock()))
	keys := make([]frontend.RatingKey, 0, len(titles))
	for _, title := range titles {
		keys = append(keys, title.Key)
	}
	states, err := i.host.Experience.UserData(r.Context(), viewer, keys)
	if err != nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	perftrace.CataloguePhase(r.Context(), "activity_page_facts")
	r = i.withLibraryCardArtwork(r, viewer, "")
	paths := i.virtualPaths(r, viewer, keys)
	ratingFacts := i.pageRatingFacts(r, viewer, titles)
	i.fillSeriesTitles(r, viewer, titles)
	if latest && i.protocol == "jellyfin" {
		i.prefetchSeriesFacts(r, viewer, titles)
		i.prefetchGenreItems(r, viewer, titles)
	}
	r = i.pageEditions(r, viewer, keys)
	r = i.withListedVersionPage(r, viewer, titles)
	r = i.primeTitleLibraries(r, viewer, titles)
	frontend.FinishCatalogueReads(r.Context())
	perftrace.CataloguePhase(r.Context(), "activity_artwork")
	images := i.gridListImages(r, titles)
	if listImageKinds(r) != nil {
		// Restricted image kinds skip gridImagesWithParents. Batch the
		// separate series tags before shaping episodes and seasons.
		i.prefetchParentArtwork(r, titles)
	}
	perftrace.CataloguePhase(r.Context(), "activity_render_items")
	items := make([]any, 0, len(titles))
	for _, title := range i.viewerTitles(r, viewer, titles) {
		item, completed := readMediaHomeRow(r, title.Title, func(r *http.Request) map[string]any {
			item := i.itemDTO(r, title, states[title.Key])
			if at, ok := added[title.Key]; ok {
				item["DateCreated"] = at
			}
			path := paths[title.Key]
			if path != "" {
				item["Path"] = path
			}
			if fieldSet(r)["mediasources"] {
				editions := i.jellyfinEditions(r, viewer, title, path)
				if len(editions) == 1 {
					item["MediaSources"] = []any{editions[0].source}
					applyJellyfinEditionFacts(item, editions[0].media)
				}
			}
			for key, value := range images[title.Key] {
				item[key] = value
			}
			applyCardArtwork(r, item)
			i.shapeJellyfinItem(r, viewer, item, title)
			i.jellyfinListFacts(r, item, title)
			i.jellyfinSeasonListFields(r, item, title)
			if !latest {
				i.jellyfinResumeFields(r, item, title)
			}
			i.applyListedRatings(item, ratingFacts, title.Key)
			applyRowCounts(r, item, title)
			return item
		})
		if !completed {
			continue
		}
		items = append(items, item)
		if latest {
			publishMediaHomeRow(r, items)
		}
	}
	if latest {
		i.replyItems(w, r, items)
	} else {
		result := i.queryResult(items, total, offset)
		if !totalExact {
			delete(result, "TotalRecordCount")
		}
		i.replyItems(w, r, result)
	}
}

type unplayedCountKey struct{}

// unplayedCounts are a list's UnplayedItemCount badges, worked out for the
// whole page before its items are shaped. absent names the series whose
// badge stays off (a capped or unreadable episode list).
type unplayedCounts struct {
	n      map[frontend.RatingKey]int
	absent map[frontend.RatingKey]bool
	late   map[frontend.RatingKey]bool                 // of those, the ones that are still being counted
	states map[frontend.RatingKey]frontend.WatchStatus // of the episodes that wait for a copy
}

// countBegunWaiting puts the waiting episodes that the viewer has begun into a series'
// or season's total, as they are in the badge.
func (i *instance) countBegunWaiting(r *http.Request, viewer *frontend.Viewer, item map[string]any, title frontend.Title) {
	if _, counted := item["RecursiveItemCount"]; !counted || len(title.Waiting) == 0 {
		return
	}
	counts, _ := unplayedCountsFrom(r)
	if counts.states == nil {
		var err error
		if counts.states, err = i.host.Experience.UserData(r.Context(), viewer, title.Waiting); err != nil {
			return
		}
	}
	begun := 0
	for _, key := range title.Waiting {
		if counts.states[key].WasPlayed() {
			begun++
		}
	}
	item["RecursiveItemCount"] = title.LeafCount + begun
	if _, counted := item["ChildCount"]; counted && title.Type == "season" {
		item["ChildCount"] = title.ChildCount + begun
	}
}

func withUnplayedCounts(r *http.Request, counts map[frontend.RatingKey]int) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), unplayedCountKey{}, unplayedCounts{n: counts}))
}

func unplayedCountsFrom(r *http.Request) (unplayedCounts, bool) {
	if r == nil {
		return unplayedCounts{}, false
	}
	counts, ok := r.Context().Value(unplayedCountKey{}).(unplayedCounts)
	return counts, ok && counts.n != nil
}

// noteLocalUnplayedCounts is attachUnplayedCount for every series and
// season of a page at once: the experience counts every badge of the page
// in a few statements instead of listing each series' episodes. The badge
// counts are those attachUnplayedCount works out for one series.
func (i *instance) noteLocalUnplayedCounts(r *http.Request, viewer *frontend.Viewer, titles []frontend.Title) *http.Request {
	if i == nil || i.protocol != "jellyfin" && i.protocol != "emby" || r == nil || viewer == nil || i.host.Experience == nil {
		return r
	}
	local, ok := i.host.Experience.(interface {
		LocalUnplayedCounts(context.Context, *frontend.Viewer, []frontend.RatingKey) (map[frontend.RatingKey]int, error)
	})
	if !ok {
		return r
	}
	var keys, waiting []frontend.RatingKey
	counts := unplayedCounts{absent: map[frontend.RatingKey]bool{}, late: map[frontend.RatingKey]bool{}}
	for _, title := range titles {
		if title.CountsLate {
			// Its episodes are still being counted, and the badge needs them, too.
			counts.absent[title.Key], counts.late[title.Key] = true, true
		} else if title.Type == "show" || title.Type == "season" {
			keys, waiting = append(keys, title.Key), append(waiting, title.Waiting...)
		}
	}
	if len(keys) == 0 && len(counts.absent) == 0 {
		return r
	}
	n := map[frontend.RatingKey]int{}
	if len(keys) > 0 {
		ctx, cancel := r.Context(), context.CancelFunc(func() {})
		if until, ok := frontend.UnwatchedCountsUntil(ctx); ok {
			ctx, cancel = context.WithDeadline(ctx, until)
		}
		found, err := local.LocalUnplayedCounts(ctx, viewer, keys)
		late := ctx.Err() != nil && r.Context().Err() == nil
		cancel()
		switch {
		case err == nil:
			n = found
		case late:
			// The list goes out without the badges and is not kept so.
			for _, key := range keys {
				counts.late[key] = true
			}
			if e := responseexpiry.From(r.Context()); e != nil {
				e.Limit(responseexpiry.Never)
			}
		case len(counts.absent) == 0:
			return r
		}
	}
	counts.n = n
	for _, key := range keys {
		if _, ok := n[key]; !ok {
			counts.absent[key] = true
		}
	}
	if len(waiting) > 0 {
		if states, err := i.host.Experience.UserData(r.Context(), viewer, waiting); err == nil {
			counts.states = states
		}
	}
	return r.WithContext(context.WithValue(r.Context(), unplayedCountKey{}, counts))
}

func (i *instance) noteUnplayedCounts(r *http.Request, viewer *frontend.Viewer, titles []frontend.Title) *http.Request {
	counter, ok := i.host.Experience.(interface {
		UnplayedEpisodeCounts(context.Context, *frontend.Viewer, []frontend.RatingKey) (map[frontend.RatingKey]int, error)
	})
	if !ok {
		return r
	}
	keys := make([]frontend.RatingKey, 0, len(titles))
	for _, title := range titles {
		if title.Type == "show" || title.Type == "season" {
			keys = append(keys, title.Key)
		}
	}
	if len(keys) == 0 {
		return r
	}
	counts, err := counter.UnplayedEpisodeCounts(r.Context(), viewer, keys)
	if err != nil {
		return r
	}
	// This count is also zero for a series with no stored episodes. Leave
	// zeros to attachUnplayedCount, which tells that apart from all watched.
	for key, n := range counts {
		if n == 0 {
			delete(counts, key)
		}
	}
	return withUnplayedCounts(r, counts)
}
