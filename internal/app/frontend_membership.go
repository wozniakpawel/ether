package app

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/favorites"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func (a *App) favoriteMembership(ctx context.Context, viewer *core.User, key core.RatingKey) (frontend.Membership, error) {
	if a.favorites == nil {
		return frontend.Membership{}, core.ErrNotAvailable
	}
	present, at, err := a.favorites.Membership(ctx, viewer, favorites.Subject{Kind: favorites.KindTitle, ID: key.String()})
	return frontend.Membership{Present: present, AddedAt: at}, err
}

func (a *App) watchlistMembership(ctx context.Context, viewer *core.User, key core.RatingKey) (frontend.Membership, error) {
	if a.watchlist == nil {
		return frontend.Membership{}, core.ErrNotAvailable
	}
	present, at, err := a.watchlist.Membership(ctx, viewer.ID, key)
	return frontend.Membership{Present: present, AddedAt: at}, err
}

func (a *App) watchlistPage(visibility experience.Visibility) func(context.Context, *core.User, int, int, string) (frontend.PersonalListPage, error) {
	return func(ctx context.Context, viewer *core.User, offset, limit int, language string) (frontend.PersonalListPage, error) {
		if a.watchlist == nil {
			return frontend.PersonalListPage{}, core.ErrNotAvailable
		}
		page, err := a.watchlist.MembershipPage(ctx, viewer, offset, limit, language)
		if err != nil {
			return frontend.PersonalListPage{}, err
		}
		if err := a.playableMembership(ctx, viewer, visibility, &page); err != nil {
			return frontend.PersonalListPage{}, err
		}
		return page, nil
	}
}

func (a *App) playableMembership(ctx context.Context, viewer *core.User, visibility experience.Visibility, page *frontend.PersonalListPage) error {
	// Match the policy applied to the old Home-derived watchlist for
	// restricted viewers, without using its row scopes or availability gate.
	if !viewer.IsOwner && (viewer.MaxContentRating != "" || len(viewer.AllowedLibraries) > 0 || a.safety.Restricted(viewer)) {
		keys := page.Keys[:0]
		for _, key := range page.Keys {
			title := page.Titles[key]
			allowed, err := visibility.PlayableResult(ctx, viewer, &title)
			if err != nil {
				return err
			}
			if allowed {
				keys = append(keys, key)
			} else {
				delete(page.Titles, key)
				delete(page.Badges, key)
			}
		}
		page.Keys = keys
	}
	return nil
}

// watchlistCount counts the titles watchlistPage lists. It returns the few SQL
// cannot judge as titles that passed the same checks, for the caller to add.
func (a *App) watchlistCount(visibility experience.Visibility) func(context.Context, *core.User, bool) (map[core.MediaType]int, []core.Title, error) {
	return func(ctx context.Context, viewer *core.User, unwatched bool) (map[core.MediaType]int, []core.Title, error) {
		if a.watchlist == nil || a.catalog == nil {
			return nil, nil, core.ErrNotAvailable
		}
		const checked = 200
		counts, keys, err := a.catalog.CountWatchlist(ctx, viewer, a.titlePolicyFilters(viewer, "", core.TypeMovie, core.TypeShow), unwatched, checked+1)
		if err != nil {
			return nil, nil, err
		}
		if len(keys) > checked {
			return nil, nil, core.ErrNotAvailable
		}
		page, err := a.watchlist.MembershipTitles(ctx, viewer, keys)
		if err != nil {
			return nil, nil, err
		}
		if err := a.playableMembership(ctx, viewer, visibility, &page); err != nil {
			return nil, nil, err
		}
		titles := make([]core.Title, 0, len(page.Keys))
		for _, key := range page.Keys {
			titles = append(titles, page.Titles[key])
		}
		return counts, titles, nil
	}
}

func (a *App) notInterestedKeysPage(ctx context.Context, viewer *core.User, offset, limit int) ([]core.RatingKey, bool, error) {
	entries, more, err := a.notInterested.EntriesPage(ctx, viewer, offset, limit)
	if err != nil {
		return nil, false, err
	}
	keys := make([]core.RatingKey, 0, len(entries))
	for _, entry := range entries {
		keys = append(keys, entry.Key)
	}
	return keys, more, nil
}

func (a *App) notInterestedEntry(ctx context.Context, viewer *core.User, key core.RatingKey) (frontend.NotInterestedEntry, error) {
	entry, err := a.notInterested.Entry(ctx, viewer, key)
	return frontend.NotInterestedEntry{Key: entry.Key, AddedAt: entry.AddedAt}, err
}
