package personalize

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

// refillHomeCollections reads viewer-specific windows from the published
// pools only when a placed row enables Hide watched. Keep the ordinary
// window alongside it because a collection can be placed both ways.
func (e *Engine) refillHomeCollections(ctx context.Context, user *core.User, hc core.HubContext, section core.MediaType, pl *pagePlan, model *userModel, owner []*candRow, wait bool) bool {
	reader, ok := e.opts.Collections.(interface {
		LayoutUnwatchedHomeRow(context.Context, *core.User, string, core.TitleWatchLookup) (*core.CollectionRow, bool, error)
	})
	if !ok || e.opts.CollectionTitlesWatched == nil || pl.key != core.PageHome || len(owner) == 0 {
		return false
	}
	ids := make(map[string]bool)
	for _, rule := range pl.rules {
		if rule.row != nil && rule.Source == SourceCollection && rule.Look.HideWatched && rule.active(user.ID, hc) {
			ids[rule.row.Source.Param("collection", "")] = true
		}
	}
	if len(ids) == 0 {
		return false
	}
	windows := make(map[string][]core.Title)
	var candidates []core.Title
	for _, c := range owner {
		id, collection := strings.CutPrefix(c.kind, KindCollectionPrefix)
		if !collection || !ids[id] {
			continue
		}
		window := c.hub.Items
		if c.scoped != nil {
			window = append(slices.Clone(window), c.scoped.Titles...)
		}
		windows[id] = window
		candidates = append(candidates, window...)
	}
	if len(candidates) == 0 {
		return false
	}
	watched, err := e.opts.CollectionTitlesWatched(ctx, user, candidates)
	if err != nil || len(watched) == 0 {
		return false
	}
	scopes, _ := e.ownerRowScopes(pl, user)
	var taste *Taste
	if model != nil {
		taste = model.taste
	}
	var seen []string
	for _, c := range owner {
		id := strings.TrimPrefix(c.kind, KindCollectionPrefix)
		if !slices.Contains(seen, id) && slices.ContainsFunc(windows[id], func(title core.Title) bool { return watched[title.Key] }) {
			seen = append(seen, id)
		}
	}
	type refill struct {
		row    *core.CollectionRow
		served bool
	}
	var mu sync.Mutex
	refills := make(map[string]refill, len(seen))
	_, previewing := previewKey(ctx)
	_, unread := readPageRows(ctx, !wait && !previewing, seen, func(ctx context.Context, id string) (*core.CollectionRow, error) {
		scope := scopes[id]
		if scope.Select != nil {
			ctx = core.WithCollectionRowScopes(ctx, scope)
		}
		ctx = core.WithoutLibraryVisibilityScope(ctx)
		// Another library of the same page may have read it.
		got, err := reqmemo.Do(ctx, fmt.Sprintf("personalize:unwatched-row:%p:%d:%s:%s", e, user.ID, id, scope.CacheKey), func() (refill, error) {
			row, served, err := reader.LayoutUnwatchedHomeRow(ctx, user, id, e.opts.CollectionTitlesWatched)
			return refill{row, served}, err
		})
		if err == nil {
			mu.Lock()
			refills[id] = got
			mu.Unlock()
		}
		return got.row, err
	})
	if unread {
		reportRecommendationPending(ctx)
	}
	refilled := false
	for _, c := range owner {
		got := refills[strings.TrimPrefix(c.kind, KindCollectionPrefix)]
		row := got.row
		if !got.served {
			continue
		}
		if row != nil {
			c.unwatched = e.ownerCandidate(*row, section, taste)
		}
		if c.unwatched == nil {
			empty := *c
			empty.items, empty.scoped = nil, nil
			hub := *c.hub
			hub.Items, hub.More = nil, false
			empty.hub = &hub
			c.unwatched = &empty
		}
		refilled = true
	}
	return refilled
}

func useUnwatchedHomeCollections(pl *pagePlan, owner []*candRow) {
	for i, c := range owner {
		if c.unwatched != nil {
			if rule := pl.match(core.HomeRow{HubID: c.id, Kind: c.kind}); rule != nil && rule.Look.HideWatched {
				owner[i] = c.unwatched
			}
		}
	}
}
