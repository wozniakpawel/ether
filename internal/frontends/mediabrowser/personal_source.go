package mediabrowser

import (
	"context"
	"errors"
	"net/http"
	"slices"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// personalCollection names the collection a Home row previews. A ranked row
// and a row limited to some libraries hold only what they show.
func personalCollection(shelf personalShelf) (frontend.RatingKey, bool) {
	row := shelf.row
	if shelf.placement != frontend.PlacementHome || row.Purpose != frontend.RowCollection || row.RankedTop10 ||
		row.Collection.Kind() != frontend.KindSmart || personalLibraryRow(row) {
		return 0, false
	}
	return row.Collection, true
}

// personalWatchlist reports a row that previews the viewer's whole watchlist.
// The available and coming halves hold only part of it.
func personalWatchlist(shelf personalShelf) bool {
	id := shelf.row.Key
	if id == "" {
		id = shelf.row.ID
	}
	return shelf.placement == frontend.PlacementHome && frontend.IsWatchlistHub(id) &&
		!frontend.WatchlistHubAvailable(id) && !frontend.WatchlistHubComing(id) && !personalLibraryRow(shelf.row)
}

func personalLibraryRow(row frontend.Row) bool {
	return row.Layout.Present.Library != 0 || row.Layout.Present.ExplicitLibrary
}

// personalTitlePage pages everything behind a folder: the whole collection or
// watchlist when the row previews one, otherwise the row.
func (i *instance) personalTitlePage(r *http.Request, v *frontend.Viewer, shelf personalShelf, q frontend.ItemQuery) ([]frontend.Title, int, error) {
	if key, ok := personalCollection(shelf); ok && !personalSetFilter(q.Filter) {
		page, err := i.personalCollectionPage(r.Context(), v, device(r), shelf, key, q)
		if err == nil {
			return page.Items, page.Total, nil
		}
		if !errors.Is(err, frontend.ErrNotFound) {
			return nil, 0, err
		}
		// The collection was removed after the row was built.
		return i.personalRowPage(r, v, shelf, q)
	}
	titles, ok, err := i.personalSourceTitles(r.Context(), v, device(r), shelf)
	if err != nil {
		return nil, 0, err
	}
	if ok {
		shelf.titles = titles
	}
	return i.personalRowPage(r, v, shelf, q)
}

// personalCollectionPage reads a page of a row's collection in the
// collection's own order, without watched titles when the row hides them.
func (i *instance) personalCollectionPage(ctx context.Context, v *frontend.Viewer, dev frontend.Device, shelf personalShelf, key frontend.RatingKey, q frontend.ItemQuery) (frontend.Page, error) {
	q.Sort, q.Desc, q.CollectionSortTerms = "", false, nil
	if shelf.only != "" {
		if !q.MatchesItemTypes(frontend.Title{Type: shelf.only}) {
			return frontend.Page{}, nil
		}
		q.Types, q.UnservedTypes = []frontend.MediaType{shelf.only}, nil
	}
	if shelf.row.Layout.HideWatched {
		if q.Watched != nil && *q.Watched {
			return frontend.Page{}, nil
		}
		unwatched := false
		q.Watched = &unwatched
	}
	return i.host.Experience.Children(ctx, v, dev, key, q)
}

// personalSourceTitles reads every title behind a row. ok is false when the
// row is all there is.
func (i *instance) personalSourceTitles(ctx context.Context, v *frontend.Viewer, dev frontend.Device, shelf personalShelf) (titles []frontend.Title, ok bool, err error) {
	if key, collection := personalCollection(shelf); collection {
		// Most of these titles are not on the page being answered, so their
		// artwork is not prepared.
		page, err := i.personalCollectionPage(frontend.WithExportTitlesOnly(ctx), v, dev, shelf, key, frontend.ItemQuery{MediaBrowserTypes: true})
		if errors.Is(err, frontend.ErrNotFound) {
			return nil, false, nil
		}
		return page.Items, err == nil, err
	}
	reader, ok := i.host.Experience.(frontend.PersonalListReader)
	if !ok || !personalWatchlist(shelf) {
		return nil, false, nil
	}
	const pageSize = 200
	for offset := 0; ; {
		page, err := reader.PersonalList(ctx, v, dev, frontend.WatchlistList, frontend.PageQuery{Offset: offset, Limit: pageSize})
		if errors.Is(err, frontend.ErrNotAvailable) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		for _, key := range page.Keys {
			if title, ok := page.Titles[key]; ok && (shelf.only == "" || personalMediaType(title) == shelf.only) {
				titles = append(titles, title)
			}
		}
		if page.NextOffset <= offset {
			break
		}
		offset = page.NextOffset
	}
	if shelf.row.Layout.HideWatched {
		watched, ok := i.host.Experience.(frontend.TitlesWatchedReader)
		if !ok {
			return nil, false, nil
		}
		seen, err := watched.TitlesWatched(ctx, v, titles)
		if err != nil {
			return nil, false, err
		}
		titles = slices.DeleteFunc(titles, func(title frontend.Title) bool { return seen[title.Key] })
	}
	return titles, true, nil
}

// measurePersonalShelf counts a folder by what opening it pages.
func (i *instance) measurePersonalShelf(ctx context.Context, v *frontend.Viewer, dev frontend.Device, shelf *personalShelf) {
	if len(shelf.titles) == 0 {
		return
	}
	if key, ok := personalCollection(*shelf); ok {
		page, err := i.personalCollectionPage(ctx, v, dev, *shelf, key, frontend.ItemQuery{MediaBrowserTypes: true, Limit: 1})
		if err == nil && page.Total > 0 {
			shelf.count = page.Total
		}
		if len(shelf.parts) == 0 {
			return
		}
		counts := map[frontend.MediaType]int{}
		for _, part := range shelf.parts {
			half := *shelf
			half.only = part.Type
			page, err := i.personalCollectionPage(ctx, v, dev, half, key, frontend.ItemQuery{MediaBrowserTypes: true, Limit: 1})
			if err != nil {
				return
			}
			counts[part.Type] = page.Total
		}
		setPersonalKinds(v, shelf, counts)
		return
	}
	if !personalWatchlist(*shelf) {
		return
	}
	if counter, ok := i.host.Experience.(frontend.WatchlistCounter); ok {
		total, err := counter.WatchlistCount(ctx, v, shelf.row.Layout.HideWatched)
		if err == nil && total.Movies+total.Shows > 0 {
			setPersonalKinds(v, shelf, map[frontend.MediaType]int{frontend.TypeMovie: total.Movies, frontend.TypeShow: total.Shows})
		}
		if !errors.Is(err, frontend.ErrNotAvailable) {
			return
		}
	}
	titles, ok, err := i.personalSourceTitles(ctx, v, dev, *shelf)
	if err == nil && ok && len(titles) > 0 {
		setPersonalKinds(v, shelf, personalKindCounts(titles))
	}
}

// setPersonalKinds sizes a Home folder and its parts by what it holds of each
// kind.
func setPersonalKinds(v *frontend.Viewer, shelf *personalShelf, counts map[frontend.MediaType]int) {
	films, series := counts[frontend.TypeMovie], counts[frontend.TypeShow]
	if films+series == 0 {
		return
	}
	shelf.count, shelf.kind = films+series, "movies"
	if films == 0 {
		shelf.kind = "tvshows"
	}
	splitPersonalRow(v.ID, shelf.row.ID, shelf, counts)
}
