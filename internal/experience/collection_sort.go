package experience

import (
	"cmp"
	"context"
	"reflect"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type sortedCollectionSource interface {
	SortedCollectionPage(context.Context, *core.User, core.RatingKey, core.BrowseQuery) (core.Collection, core.Page, bool, error)
}

func (s *Service) indexedCollectionSort(ctx context.Context, v *core.User, key core.RatingKey, q frontend.ItemQuery, scope core.Filter) (core.Collection, core.Page, bool, error) {
	source, ok := s.d.Collections.(sortedCollectionSource)
	if !ok || q.Sort == "" && !q.Desc && !q.MediaBrowserTypes || q.StartAt != 0 || q.AdjacentTo != 0 || q.Limit <= 0 ||
		q.FilterByProviderIDs || q.Favorite != nil || q.Resumable || q.Level != "" || q.Role != "" || q.Season != nil ||
		len(q.ExcludedTypes) != 0 || len(q.UnservedTypes) != 0 || q.RegularEpisodesOnly || !reflect.ValueOf(q.Filter).IsZero() {
		return core.Collection{}, core.Page{}, false, nil
	}
	if q.Watched != nil && (key.Kind() != core.KindSmart || s.watchWritesPending(v)) {
		return core.Collection{}, core.Page{}, false, nil
	}
	if q.MediaBrowserTypes && key.Kind() == core.KindCollection && q.Sort == "" && !q.Desc {
		return s.indexedFranchiseMembers(ctx, v, key, q)
	}
	var typ core.MediaType
	switch len(q.Types) {
	case 0:
	case 1:
		typ = q.Types[0]
	default:
		if len(q.Types) != 2 || !slices.Contains(q.Types, core.TypeMovie) || !slices.Contains(q.Types, core.TypeShow) {
			return core.Collection{}, core.Page{}, false, nil
		}
	}
	terms := q.CollectionSortTerms
	if len(terms) == 0 && q.Sort != "" {
		terms = []core.BrowseSortTerm{{Sort: q.Sort, Desc: q.Desc, MissingLast: q.Sort.IsLastViewed() || q.Sort == core.SortReleased}}
	}
	if typ != "" {
		if scope.Type != "" && scope.Type != typ {
			return core.Collection{}, core.Page{TotalExact: true}, true, nil
		}
		scope.Type = typ
	}
	scope.CatalogViewerID = v.ID
	scope = withWatched(scope, v, q.Watched)
	col, page, handled, err := source.SortedCollectionPage(ctx, v, key, core.BrowseQuery{
		Filter: scope, SortViewerID: v.ID, SortTerms: terms, Desc: q.Desc, Offset: max(q.Offset, 0), Limit: q.Limit,
	})
	if !handled || err != nil {
		return col, page, handled, err
	}
	if !s.d.Visibility.CollectionAllowed(v, &col) {
		return col, core.Page{}, true, core.ErrNotFound
	}
	before := len(page.Items)
	if col.Upcoming {
		page.Items = s.d.Visibility.UpcomingItems(ctx, v, page.Items, s.d.Now)
	} else {
		page.Items, err = s.allowTitles(ctx, v, page.Items)
	}
	if err == nil && len(page.Items) != before && q.MediaBrowserTypes && q.Sort == "" && !q.Desc {
		return core.Collection{}, core.Page{}, false, nil
	}
	if err == nil && q.Watched != nil && !s.pageStateHolds(ctx, v, page.Items, frontend.ItemQuery{Watched: q.Watched}) {
		return core.Collection{}, core.Page{}, false, nil
	}
	return col, page, true, err
}

// watchWritesPending reports watch changes the database does not hold yet,
// which a page or count selected in SQL would miss.
func (s *Service) watchWritesPending(v *core.User) bool {
	pending, ok := s.d.State.(pendingWatchKeys)
	return ok && len(pending.PendingKeys(v.ID)) != 0
}

func (s *Service) indexedFranchiseMembers(ctx context.Context, v *core.User, key core.RatingKey, q frontend.ItemQuery) (core.Collection, core.Page, bool, error) {
	source, ok := s.d.Franchises.(interface {
		FranchiseItemPage(context.Context, int64, []core.Filter, int, int) (core.Page, error)
	})
	if !ok || len(q.Types) > 1 || len(q.Types) == 1 && q.Types[0] != core.TypeMovie {
		return core.Collection{}, core.Page{}, false, nil
	}
	filter, extra, allowed, fits, err := s.franchiseScope(ctx, v, nil)
	if err != nil || !allowed || !fits {
		return core.Collection{}, core.Page{}, false, err
	}
	filters := []core.Filter{filter}
	if len(extra) != 0 {
		filters = filters[:0]
		for _, lib := range extra {
			filters = append(filters, s.libraryBrowseFilter(ctx, v, lib, filter))
		}
	}
	col, err := s.readCollection(ctx, v, key, false, false)
	if err != nil {
		// Some clients open a provider collection outside the published
		// franchise list. Its existing lookup carries the provider fallback.
		return core.Collection{}, core.Page{}, false, nil
	}
	page, err := source.FranchiseItemPage(ctx, key.TMDB(), filters, max(q.Offset, 0), q.Limit)
	if err != nil {
		return col, core.Page{}, true, err
	}
	items, err := s.allowTitles(ctx, v, page.Items)
	if err != nil || len(items) != len(page.Items) {
		return core.Collection{}, core.Page{}, false, err
	}
	page.Items = items
	return col, page, true, nil
}

// SortedCollectionItems is used by Plex, which also needs the collection
// header to render the response container.
func (s *Service) SortedCollectionItems(ctx context.Context, viewer *core.Viewer, key core.RatingKey, q frontend.ItemQuery) (core.Collection, core.Page, error) {
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return core.Collection{}, core.Page{}, err
	}
	ctx = core.WithCatalogViewer(s.NoProviderWait(ctx), v)
	if col, page, handled, err := s.indexedCollectionSort(ctx, v, key, q, core.Filter{}); handled {
		return col, page, err
	}
	col, err := s.visibleCollection(ctx, v, key)
	if err != nil {
		return core.Collection{}, core.Page{}, err
	}
	page, err := s.Children(ctx, v, core.Device{}, key, q)
	return *col, page, err
}

func (s *Service) sortCollectionTitles(ctx context.Context, v *core.User, items []core.Title, q frontend.ItemQuery) error {
	if q.Sort == "" && q.Desc {
		slices.Reverse(items)
		return nil
	}
	if q.Sort == core.SortRandom {
		if err := s.sortTitles(ctx, items, q); err != nil {
			return err
		}
		if q.Desc {
			slices.Reverse(items)
		}
		return nil
	}
	if !q.Sort.IsLastViewed() && q.Sort != core.SortPlayCount {
		return s.sortTitles(ctx, items, q)
	}
	if len(items) == 0 || s.d.State == nil {
		return nil
	}
	// Persistent collections sort against indexed watch rows in SQL. For
	// bounded sources, fetch only the watch rows of the selected candidates.
	states := make(map[core.RatingKey]core.WatchStatus, len(items))
	for start := 0; start < len(items); start += 200 {
		end := min(start+200, len(items))
		keys := make([]core.RatingKey, 0, end-start)
		for _, item := range items[start:end] {
			keys = append(keys, item.Key)
		}
		batch, err := s.d.State.GetMany(ctx, v.ID, keys)
		if err != nil {
			return err
		}
		for key, state := range batch {
			states[key] = state
		}
	}
	if q.Sort == core.SortPlayCount {
		slices.SortStableFunc(items, func(a, b core.Title) int {
			order := cmp.Compare(states[a.Key].ViewCount, states[b.Key].ViewCount)
			if q.Desc {
				return -order
			}
			return order
		})
	} else {
		for i := range items {
			items[i].LastViewedSortAt = 0
			if viewed := states[items[i].Key].LastViewedAt; !viewed.IsZero() {
				items[i].LastViewedSortAt = viewed.UnixNano()
			}
		}
		SortBrowseTimes(items, q)
	}
	return nil
}

func (s *Service) OpenSortedCollectionCard(ctx context.Context, viewer *core.Viewer, key core.RatingKey, q frontend.ItemQuery) (frontend.CollectionCardPage, error) {
	var page frontend.CollectionCardPage
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return page, err
	}
	ctx = core.WithCatalogViewer(s.NoProviderWait(ctx), v)
	cards, err := s.PageArtworkSmartCollections(frontend.WithCollectionCardArtwork(ctx), v, []core.RatingKey{key})
	if err != nil {
		return page, err
	}
	card, found := cards[key]
	if !found {
		return page, core.ErrNotFound
	}
	sortedCard, items, err := s.SortedCollectionItems(ctx, v, key, q)
	if err != nil {
		return page, err
	}
	revision := sortedCard.MembershipRevision
	if revision == "" {
		source, ok := s.d.Collections.(core.CollectionCardMembers)
		if !ok {
			return page, core.ErrNotAvailable
		}
		_, revision, err = source.CollectionCardPage(ctx, v, key, -1, 0, 1)
		if err != nil {
			return page, err
		}
	}
	consumed := min(q.Limit, max(0, items.Total-q.Offset))
	return frontend.CollectionCardPage{
		Collection: card, Titles: items.Items, Revision: revision, Consumed: consumed, More: q.Offset+consumed < items.Total,
	}, nil
}
