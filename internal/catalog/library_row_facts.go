package catalog

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

type libraryRowFactsKey struct{}
type libraryRowFacts map[*core.Title]time.Time

type libraryFactEpochKey struct{}
type libraryFactEpoch struct {
	generation uint64
	minute     int64
}

type libraryFactRows struct {
	mu   sync.Mutex
	rows map[core.RatingKey][]titleFactRow
}

// DeferLibraryRowFacts batches the full metadata for SQL-gated movie and
// series windows. The caller supplies the completed browse windows before
// ranking them. Their individual membership, order and added dates come
// from Browse, and remain attached to each window.
func (c *Catalog) DeferLibraryRowFacts(ctx context.Context) (context.Context, func([][]core.Title) error) {
	// The recency caller already postpones series counts. That also keeps
	// its unfinished windows out of the shared browse cache.
	if ctx.Value(searchShowCountsKey{}) == nil {
		return ctx, nil
	}
	pending := make(libraryRowFacts)
	gen, minute := c.WriteGeneration(), c.minuteBucket()
	return context.WithValue(ctx, libraryRowFactsKey{}, pending), func(pages [][]core.Title) error {
		var titles []core.Title
		for _, page := range pages {
			if _, ok := pending.addedTime(page); ok {
				titles = append(titles, page...)
			}
		}
		if len(titles) == 0 {
			return nil
		}
		if gen != c.WriteGeneration() || minute != c.minuteBucket() {
			return core.ErrNotAvailable
		}
		// Hydrate copies so a failed batch leaves the caller free to retry
		// the original browses. The normal hydrator deduplicates the keys.
		factCtx := context.WithValue(ctx, libraryFactEpochKey{}, libraryFactEpoch{gen, minute})
		full, err := c.hydrateTitleRows(factCtx, titles, gen, minute, true, false)
		if err != nil {
			return err
		}
		if err := c.ProjectEpisodeTitles(ctx, full); err != nil {
			return err
		}
		// Each browse supplies its own cutoff. Read the union of shows
		// sharing a cutoff once, including titles present in several rules.
		var cutoffs []int64
		showKeys := make(map[int64][]core.RatingKey)
		times := make(map[int64]map[core.RatingKey]time.Time)
		for _, page := range pages {
			asOf, ok := pending.addedTime(page)
			if !ok {
				continue
			}
			if asOf.IsZero() {
				return core.ErrNotAvailable
			}
			unix := asOf.Unix()
			if _, seen := showKeys[unix]; !seen {
				cutoffs = append(cutoffs, unix)
				showKeys[unix] = nil
			}
			for _, title := range page {
				if title.Type == core.TypeShow {
					showKeys[unix] = append(showKeys[unix], title.Key)
				}
			}
		}
		for _, unix := range cutoffs {
			added, err := c.airAddedTimes(ctx, showKeys[unix], time.Unix(unix, 0), gen)
			if err != nil {
				return err
			}
			times[unix] = added
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if gen != c.WriteGeneration() || minute != c.minuteBucket() {
			return core.ErrNotAvailable
		}
		for _, page := range pages {
			asOf, ok := pending.addedTime(page)
			if !ok {
				continue
			}
			window := full[:len(page)]
			// The date read above succeeded before publishing any window.
			if err := projectAirAddedTimes(window, asOf, func([]core.RatingKey) (map[core.RatingKey]time.Time, error) {
				return times[asOf.Unix()], nil
			}); err != nil {
				return err
			}
			for i := range page {
				page[i] = cloneTitle(window[i])
			}
			full = full[len(page):]
		}
		return nil
	}
}

func deferLibraryRowFacts(ctx context.Context, titles []core.Title) bool {
	pending, _ := ctx.Value(libraryRowFactsKey{}).(libraryRowFacts)
	if pending == nil || len(titles) == 0 || slices.ContainsFunc(titles, func(title core.Title) bool {
		return title.Type != core.TypeMovie && title.Type != core.TypeShow
	}) {
		return false
	}
	pending[&titles[0]] = time.Time{}
	return true
}

func deferredLibraryRowFacts(ctx context.Context, titles []core.Title) bool {
	pending, _ := ctx.Value(libraryRowFactsKey{}).(libraryRowFacts)
	_, ok := pending.addedTime(titles)
	return ok
}

func (pending libraryRowFacts) addedTime(titles []core.Title) (time.Time, bool) {
	if len(titles) == 0 {
		return time.Time{}, false
	}
	now, ok := pending[&titles[0]]
	return now, ok
}

func (c *Catalog) applyBrowseAddedTimes(ctx context.Context, titles []core.Title, now time.Time) error {
	pending, _ := ctx.Value(libraryRowFactsKey{}).(libraryRowFacts)
	if _, ok := pending.addedTime(titles); ok {
		pending[&titles[0]] = now
		return nil
	}
	return c.applyAirAddedTimes(ctx, titles, now)
}

// Recent windows can recur in separate assemblies of the same response, for
// example Home cards and a library's Home-overlap check. Share their stored
// facts, while each browse still controls membership, counts and added time.
func (c *Catalog) readPageLibraryFacts(ctx context.Context, items []core.Title, idx map[core.RatingKey][]int, keys []any, set factSet, visit func(titleFactRow) error) error {
	epoch, batched := ctx.Value(libraryFactEpochKey{}).(libraryFactEpoch)
	if !batched || !pageTitleSnapshotsEnabled(ctx) || set != factsFull|factAirAdded {
		return c.readTitleFactRows(ctx, items, idx, keys, set, visit)
	}
	now, _ := c.snapshotTimeAndGeneration(ctx)
	key := fmt.Sprintf("catalog:library-page-facts:%p:%p:%d:%d:%d", c, c.metadataReader(ctx), epoch.generation, epoch.minute, now.Unix())
	memo, err := reqmemo.Snapshot(ctx, key, func() (*libraryFactRows, error) {
		return &libraryFactRows{rows: make(map[core.RatingKey][]titleFactRow)}, nil
	})
	if err != nil {
		return err
	}
	var missing []any
	for _, arg := range keys {
		key := core.RatingKey(arg.(int64))
		memo.mu.Lock()
		rows, found := memo.rows[key]
		memo.mu.Unlock()
		if !found {
			missing = append(missing, arg)
			continue
		}
		for _, row := range rows {
			if err := visit(row); err != nil {
				return err
			}
		}
	}
	if len(missing) == 0 {
		return ctx.Err()
	}
	loaded := make(map[core.RatingKey][]titleFactRow, len(missing))
	if err := c.readTitleFactRowsAt(ctx, now, items, idx, missing, set, func(row titleFactRow) error {
		loaded[row.key] = append(loaded[row.key], row)
		return visit(row)
	}); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.WriteGeneration() == epoch.generation && c.minuteBucket() == epoch.minute {
		memo.mu.Lock()
		for _, arg := range missing {
			key := core.RatingKey(arg.(int64))
			memo.rows[key] = loaded[key]
		}
		memo.mu.Unlock()
	}
	return nil
}
