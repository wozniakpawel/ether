package app

import (
	"context"
	"fmt"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/watchlist"
)

// heartWatchlist answers a Jellyfin or Emby client's favourite calls from the
// viewer's watchlist while the viewer has "My heart is my watchlist" on. Only
// films and series follow it: the heart on a season or episode means its
// series, and every other item (people, music, plugin items, collections)
// keeps real favourites. Neither set is changed by the choice itself.
type heartWatchlist struct {
	a        *App
	protocol core.Protocol
}

func heartWatchlistSurface(protocol core.Protocol) bool {
	return protocol == "jellyfin" || protocol == "emby"
}

// active reports whether the viewer's heart means the watchlist on this
// surface. A failed read keeps favourites.
func (h heartWatchlist) active(ctx context.Context, u *core.User) bool {
	if !heartWatchlistSurface(h.protocol) || h.a.watchlist == nil || h.a.favorites == nil || u == nil || u.ID <= 0 {
		return false
	}
	on, err := reqmemo.Do(ctx, fmt.Sprintf("favorites:heart:%d", u.ID), func() (bool, error) {
		return h.a.favorites.HeartIsWatchlist(ctx, u)
	})
	if err != nil {
		if h.a.log != nil {
			h.a.log.Debug("heart watchlist choice unavailable", "viewer", u.ID, "err", err)
		}
		return false
	}
	return on
}

// eligible reports whether the heart on key can mean the watchlist: a
// catalogue film, series, season or episode.
func eligible(key core.RatingKey) bool {
	if key.IsPluginKey() || !key.Valid() {
		return false
	}
	switch key.Kind() {
	case core.KindMovie, core.KindShow, core.KindSeason, core.KindEpisode:
		return true
	}
	return false
}

// targets maps each eligible key to the film or series that carries its
// watchlist state. A season or episode whose series is unknown has none.
func (h heartWatchlist) targets(ctx context.Context, keys []core.RatingKey) map[core.RatingKey]core.RatingKey {
	out := make(map[core.RatingKey]core.RatingKey, len(keys))
	var lookup []core.RatingKey
	for _, key := range keys {
		if !eligible(key) {
			continue
		}
		switch {
		case key.Kind() == core.KindMovie || key.Kind() == core.KindShow:
			out[key] = key
		case !key.Allocated() && key.TMDB() > 0:
			out[key] = core.ShowKey(key.TMDB())
		default:
			lookup = append(lookup, key)
		}
	}
	if len(lookup) > 0 && h.a.catalog != nil {
		titles, err := h.a.catalog.CachedGetMany(ctx, lookup)
		if err != nil && h.a.log != nil {
			h.a.log.Debug("heart watchlist series lookup", "err", err)
		}
		for _, key := range lookup {
			if title, ok := titles[key]; ok && title.ShowKey != 0 {
				out[key] = title.ShowKey
			}
		}
	}
	return out
}

func (h heartWatchlist) target(ctx context.Context, key core.RatingKey) (core.RatingKey, bool) {
	target, ok := h.targets(ctx, []core.RatingKey{key})[key]
	return target, ok
}

// set adds or removes the item's film or series on the watchlist. A Trakt
// write that fails stays queued and never fails the heart press. handled is
// false when the call belongs to favourites.
func (h heartWatchlist) set(ctx context.Context, u *core.User, key core.RatingKey, on bool) (handled bool, err error) {
	if !h.active(ctx, u) {
		return false, nil
	}
	target, ok := h.target(ctx, key)
	if !ok {
		return false, nil
	}
	result, err := h.a.watchlist.Mutate(ctx, u, target, on, watchlist.MembershipWrite)
	if err != nil {
		return true, err
	}
	if result.TraktPending && h.a.log != nil {
		h.a.log.Info("heart saved to the watchlist; Trakt write pending", "viewer", u.ID, "item", target)
	}
	h.a.publishSurfaceWatchlistChange(ctx, h.protocol, u, target)
	if target != key {
		h.a.publishSurfaceWatchlistChange(ctx, h.protocol, u, key)
	}
	return true, nil
}

func (h heartWatchlist) has(ctx context.Context, u *core.User, key core.RatingKey) (handled, yes bool, err error) {
	if !h.active(ctx, u) {
		return false, false, nil
	}
	target, ok := h.target(ctx, key)
	if !ok {
		return false, false, nil
	}
	yes, err = h.a.watchlist.Contains(ctx, u.ID, target)
	return true, yes, err
}

// hasMany answers the eligible keys from the watchlist and the rest from
// favourites.
func (h heartWatchlist) hasMany(ctx context.Context, u *core.User, keys []core.RatingKey, favourites func([]core.RatingKey) (map[core.RatingKey]bool, error)) (map[core.RatingKey]bool, error) {
	if !h.active(ctx, u) {
		return favourites(keys)
	}
	targets := h.targets(ctx, keys)
	rest := make([]core.RatingKey, 0, len(keys)-len(targets))
	unique := make([]core.RatingKey, 0, len(targets))
	seen := make(map[core.RatingKey]bool, len(targets))
	for _, key := range keys {
		target, ok := targets[key]
		if !ok {
			rest = append(rest, key)
			continue
		}
		if !seen[target] {
			seen[target] = true
			unique = append(unique, target)
		}
	}
	out := make(map[core.RatingKey]bool, len(keys))
	if len(rest) > 0 {
		found, err := favourites(rest)
		if err != nil {
			return nil, err
		}
		for key, yes := range found {
			out[key] = yes
		}
	}
	if len(unique) > 0 {
		listed, err := h.a.watchlist.ContainsMany(ctx, u.ID, unique)
		if err != nil {
			return nil, err
		}
		for key, target := range targets {
			out[key] = listed[target]
		}
	}
	return out, nil
}

// titleKeys lists the watchlisted films and series, then the favourites the
// heart still means (music, plugin items and the like). Favourite films,
// series, seasons and episodes are left out while the watchlist stands in.
func (h heartWatchlist) titleKeys(ctx context.Context, u *core.User, n int, favourites func(int) ([]core.RatingKey, bool, error)) ([]core.RatingKey, bool, error) {
	if !h.active(ctx, u) {
		return favourites(n)
	}
	listed, all, err := h.a.watchlist.TitleKeys(ctx, u.ID, n)
	if err != nil {
		return nil, false, err
	}
	kept, keptAll, err := favourites(n)
	if err != nil {
		return nil, false, err
	}
	out := listed
	for _, key := range kept {
		if eligible(key) {
			continue
		}
		if len(out) == n {
			return out, false, nil
		}
		out = append(out, key)
	}
	return out, all && keptAll, nil
}

func (h heartWatchlist) membership(ctx context.Context, u *core.User, key core.RatingKey) (frontend.Membership, bool, error) {
	if !h.active(ctx, u) {
		return frontend.Membership{}, false, nil
	}
	target, ok := h.target(ctx, key)
	if !ok {
		return frontend.Membership{}, false, nil
	}
	m, err := h.a.watchlistMembership(ctx, u, target)
	return m, true, err
}

// showsFor reports which of the given series Continue Watching ranks first:
// the viewer's favourites, or with the heart on the watchlist the watchlisted
// ones.
func (h heartWatchlist) showsFor(ctx context.Context, u *core.User, shows []core.RatingKey, favourites func(context.Context, *core.User, []core.RatingKey) (map[core.RatingKey]bool, error)) (map[core.RatingKey]bool, error) {
	if !h.active(ctx, u) {
		return favourites(ctx, u, shows)
	}
	return h.a.watchlist.ContainsMany(ctx, u.ID, shows)
}

// episodes leaves favourite episodes out of an episodes-only favourites
// listing while the heart means the watchlist: the series stands for them.
func (h heartWatchlist) episodes(d experience.FavoriteEpisodeDeps) experience.FavoriteEpisodeDeps {
	if !heartWatchlistSurface(h.protocol) || d.Page == nil || d.Count == nil {
		return d
	}
	page, count := d.Page, d.Count
	return experience.FavoriteEpisodeDeps{
		Page: func(ctx context.Context, filter core.Filter, userID int64, show core.RatingKey, offset, limit int) ([]core.Title, error) {
			if h.active(ctx, &core.User{ID: userID}) {
				return nil, nil
			}
			return page(ctx, filter, userID, show, offset, limit)
		},
		Count: func(ctx context.Context, filter core.Filter, userID int64, show core.RatingKey) (int, error) {
			if h.active(ctx, &core.User{ID: userID}) {
				return 0, nil
			}
			return count(ctx, filter, userID, show)
		},
	}
}

// publishSurfaceWatchlistChange tells the viewer's other clients that an item's
// watchlist state changed.
func (a *App) publishSurfaceWatchlistChange(ctx context.Context, protocol core.Protocol, u *core.User, key core.RatingKey) {
	if a.sessionEvents == nil {
		return
	}
	event := frontend.Event{Type: "UserDataChanged", Cause: frontend.EventCauseWatchlist, ViewerID: u.ID, Item: key, OriginProtocol: protocol}
	if origin := frontend.WatchOriginFrom(ctx); origin.Surface == protocol {
		event.OriginClientID = origin.ClientID
	}
	if err := a.sessionEvents.Publish(ctx, event); err != nil && a.log != nil {
		a.log.Warn("watchlist event publication failed", "err", err)
	}
}
