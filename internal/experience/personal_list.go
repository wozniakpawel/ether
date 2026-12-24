package experience

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func (s *Service) PersonalList(ctx context.Context, viewer *core.Viewer, device core.Device, kind frontend.PersonalList, q frontend.PageQuery) (frontend.PersonalListPage, error) {
	ctx = s.NoProviderWait(core.WithCatalogViewer(ctx, viewer))
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return frontend.PersonalListPage{}, err
	}
	if q.Limit < 1 || q.Limit > 200 || q.Offset < 0 || q.Offset > int(^uint(0)>>1)-q.Limit {
		return frontend.PersonalListPage{}, core.ErrNotAvailable
	}
	switch kind {
	case frontend.FavoritesList:
		if s.d.FavoriteKeysPage != nil {
			keys, all, err := s.d.FavoriteKeysPage(ctx, v, q.Offset, q.Limit)
			return membershipKeyPage(q, keys, !all, err)
		}
	case frontend.WatchlistList:
		if s.d.WatchlistPage != nil {
			return s.d.WatchlistPage(ctx, v, q.Offset, q.Limit, device.Language)
		}
	case frontend.NotInterestedList:
		if s.d.NotInterestedKeysPage != nil {
			keys, more, err := s.d.NotInterestedKeysPage(ctx, v, q.Offset, q.Limit)
			return membershipKeyPage(q, keys, more, err)
		}
	}
	return frontend.PersonalListPage{}, core.ErrNotAvailable
}

// WatchlistCount is how many titles paging the whole watchlist returns.
func (s *Service) WatchlistCount(ctx context.Context, viewer *core.Viewer, unwatched bool) (frontend.WatchlistTotals, error) {
	ctx = s.NoProviderWait(core.WithCatalogViewer(ctx, viewer))
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return frontend.WatchlistTotals{}, err
	}
	if s.d.WatchlistCount == nil || unwatched && s.watchWritesPending(v) {
		return frontend.WatchlistTotals{}, core.ErrNotAvailable
	}
	counts, rest, err := s.d.WatchlistCount(ctx, v, unwatched)
	if err != nil {
		return frontend.WatchlistTotals{}, err
	}
	total := frontend.WatchlistTotals{Movies: counts[core.TypeMovie], Shows: counts[core.TypeShow]}
	var seen map[core.RatingKey]bool
	if unwatched && len(rest) > 0 {
		if seen, err = s.titlesWatched(ctx, v, rest); err != nil {
			return frontend.WatchlistTotals{}, err
		}
	}
	for _, title := range rest {
		switch {
		case seen[title.Key]:
		case title.Type == core.TypeShow || title.Type == core.TypeSeason || title.Type == core.TypeEpisode:
			total.Shows++
		default:
			total.Movies++
		}
	}
	return total, nil
}

func membershipKeyPage(q frontend.PageQuery, keys []core.RatingKey, more bool, err error) (frontend.PersonalListPage, error) {
	if err != nil {
		return frontend.PersonalListPage{}, err
	}
	page := frontend.PersonalListPage{Keys: keys}
	if more {
		if len(keys) == 0 || len(keys) > q.Limit {
			return frontend.PersonalListPage{}, core.ErrNotAvailable
		}
		page.NextOffset = q.Offset + len(keys)
	}
	return page, nil
}

var (
	_ frontend.PersonalListReader  = (*Service)(nil)
	_ frontend.TitlesWatchedReader = (*Service)(nil)
	_ frontend.WatchlistCounter    = (*Service)(nil)
)
