package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

// airAddedSQL is the owner date-added timestamp. Movies and episodes use
// their own release or air date. A series uses its latest episode aired at
// or before the bound time, then its first-air date. A season uses the
// latest episode aired in that season, then the season premiere. Episodes
// with no air date or a future air date do not count. Catalogue insertion
// (added_at), metadata refresh (fetched_at), publication and observation
// times are not date added. All five placeholders bind the same Unix time.
var airAddedSQL = airAddedProjection("", "")

func airAddedProjection(showHint, seasonHint string) string {
	return `CASE WHEN t.type='show' THEN COALESCE((SELECT e.released_ts FROM catalog_titles e` + showHint +
		` WHERE e.type='episode' AND e.show_key=t.key AND e.release_known=1 AND e.released_ts<=? ORDER BY e.released_ts DESC LIMIT 1),` +
		` CASE WHEN t.release_known=1 AND t.released_ts<=? THEN t.released_ts END) WHEN t.type='season' THEN ` +
		nullableSeasonAddedDateFrom("t", "?", seasonEpisodeRows("t", seasonHint)) +
		` WHEN t.type IN ('movie','episode') AND t.release_known=1 AND t.released_ts<=? THEN t.released_ts END`
}

func (c *Catalog) airAddedProjection() string {
	return airAddedProjection(c.indexedBy("catalog_titles_episode_aired"), c.indexedBy("catalog_titles_season_episode_aired"))
}

func airAddedArgs(now time.Time) []any {
	unix := now.Unix()
	return []any{unix, unix, unix, unix, unix}
}

// CachedAddedTimes reads date added without fetching or resolving metadata.
// Missing, unknown and future dates are omitted. A later aired episode
// replaces a series or season premiere; an unaired episode does not.
func (c *Catalog) CachedAddedTimes(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]time.Time, error) {
	return c.airAddedTimes(ctx, keys, c.now(), c.WriteGeneration())
}

type airAddedMemo struct {
	mu     sync.Mutex
	loaded map[core.RatingKey]bool
	times  map[core.RatingKey]time.Time
}

func cachedAirAddedTimes(ctx context.Context, db *sql.DB, keys []core.RatingKey, now time.Time, generation ...uint64) (map[core.RatingKey]time.Time, error) {
	if len(keys) == 0 {
		return map[core.RatingKey]time.Time{}, nil
	}
	return readAirAddedTimesBy(ctx, db, airAddedProjectionOf(ctx, db), keys, now, generation...)
}

// readAirAddedTimesBy asks once more without a hint when the index cannot be
// used: a table swap or a repair can take it from the table after the look.
func readAirAddedTimesBy(ctx context.Context, db *sql.DB, projection string, keys []core.RatingKey, now time.Time, generation ...uint64) (map[core.RatingKey]time.Time, error) {
	times, err := readAirAddedTimes(ctx, db, projection, keys, now, generation...)
	if projection != airAddedSQL && hintUnusable(err) {
		return readAirAddedTimes(ctx, db, airAddedSQL, keys, now, generation...)
	}
	return times, err
}

// hintUnusable reports whether SQLite refused a query for the index it names.
func hintUnusable(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "no such index") || strings.Contains(err.Error(), "no query solution"))
}

// airAddedProjectionOf is airAddedProjection for a reader that has no Catalog.
// It names the index too: in a new database, before its first statistics,
// SQLite takes the one on type and date and walks every episode for each show.
// Without that index an upgrade is still to build it, and the previous
// release's serve the query. One of that name can be on the copy that a table
// swap fills (sqlite_table_swap.go); it is not the table's yet.
func airAddedProjectionOf(ctx context.Context, db *sql.DB) string {
	if store.DialectOf(db) != store.SQLite {
		return airAddedSQL
	}
	var there bool
	if err := db.QueryRowContext(ctx, store.SQLiteOnly+`SELECT EXISTS(SELECT 1 FROM main.sqlite_schema WHERE type='index' AND name=? AND tbl_name='catalog_titles')`, titleChildrenIndex).Scan(&there); err != nil || !there {
		return airAddedSQL
	}
	hint := " INDEXED BY " + titleChildrenIndex + " "
	return airAddedProjection(hint, hint)
}

func readAirAddedTimes(ctx context.Context, db *sql.DB, projection string, keys []core.RatingKey, now time.Time, generation ...uint64) (map[core.RatingKey]time.Time, error) {
	result := make(map[core.RatingKey]time.Time)
	if len(keys) == 0 {
		return result, nil
	}
	unique := make([]core.RatingKey, 0, len(keys))
	seen := make(map[core.RatingKey]bool, len(keys))
	for _, key := range keys {
		if !seen[key] {
			seen[key] = true
			unique = append(unique, key)
		}
	}
	if reqmemo.Active(ctx) {
		memo, err := reqmemo.Do(ctx, fmt.Sprintf("catalog:air-added-memo:%p:%v:%d", db, generation, now.Unix()), func() (*airAddedMemo, error) {
			return &airAddedMemo{
				loaded: map[core.RatingKey]bool{},
				times:  map[core.RatingKey]time.Time{},
			}, nil
		})
		if err != nil {
			return nil, err
		}
		var missing []core.RatingKey
		memo.mu.Lock()
		for _, k := range unique {
			if !memo.loaded[k] {
				missing = append(missing, k)
			}
		}
		memo.mu.Unlock()
		if len(missing) > 0 {
			sort.Slice(missing, func(i, j int) bool { return missing[i] < missing[j] })
			fetched, err := queryAirAddedTimes(ctx, db, projection, missing, now)
			if err != nil {
				return nil, err
			}
			memo.mu.Lock()
			for _, k := range missing {
				memo.loaded[k] = true
				if ts, ok := fetched[k]; ok {
					memo.times[k] = ts
				}
			}
			memo.mu.Unlock()
		}
		memo.mu.Lock()
		for _, k := range unique {
			if ts, ok := memo.times[k]; ok {
				result[k] = ts
			}
		}
		memo.mu.Unlock()
		return result, nil
	}
	return queryAirAddedTimes(ctx, db, projection, unique, now)
}

func queryAirAddedTimes(ctx context.Context, db *sql.DB, projection string, keys []core.RatingKey, now time.Time) (map[core.RatingKey]time.Time, error) {
	result := make(map[core.RatingKey]time.Time)
	filter := "t.key IN (" + jsonIntegerRows(db) + ")"
	rows, err := store.QueryRead(ctx, db, `SELECT t.key,`+projection+` FROM catalog_titles t WHERE `+filter, append(airAddedArgs(now), ratingKeyJSON(keys))...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		var added sql.NullInt64
		if err := rows.Scan(&key, &added); err != nil {
			return nil, err
		}
		if added.Valid {
			result[key] = time.Unix(added.Int64, 0).UTC()
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

func applyAirAddedTimes(ctx context.Context, db *sql.DB, items []core.Title, now time.Time, generation ...uint64) error {
	return projectAirAddedTimes(items, now, func(keys []core.RatingKey) (map[core.RatingKey]time.Time, error) {
		return cachedAirAddedTimes(ctx, db, keys, now, generation...)
	})
}

func (c *Catalog) applyAirAddedTimes(ctx context.Context, items []core.Title, now time.Time, generation ...uint64) error {
	return projectAirAddedTimes(items, now, func(keys []core.RatingKey) (map[core.RatingKey]time.Time, error) {
		return c.airAddedTimes(ctx, keys, now, generation...)
	})
}

func projectAirAddedTimes(items []core.Title, now time.Time, read func([]core.RatingKey) (map[core.RatingKey]time.Time, error)) error {
	// Movies and episodes already carry the exact date used by airAddedSQL.
	// Only containers need another query to find their latest aired child.
	keys := make([]core.RatingKey, 0, len(items))
	for i := range items {
		if items[i].Type == core.TypeMovie || items[i].Type == core.TypeEpisode {
			items[i].AddedAt = time.Time{}
			if released := items[i].Released; !released.IsZero() && released.Unix() <= now.Unix() {
				items[i].AddedAt = time.Unix(released.Unix(), 0).UTC()
			}
		} else {
			keys = append(keys, items[i].Key)
		}
	}
	times, err := read(keys)
	if err != nil {
		return err
	}
	for i := range items {
		if items[i].Type != core.TypeMovie && items[i].Type != core.TypeEpisode {
			items[i].AddedAt = times[items[i].Key]
		}
	}
	return nil
}

// airAddedTimes reads the dates of keys. That of a show with an aired episode is
// known from what pages share about its episodes.
func (c *Catalog) airAddedTimes(ctx context.Context, keys []core.RatingKey, now time.Time, generation ...uint64) (map[core.RatingKey]time.Time, error) {
	aired, rest, err := c.showAddedTimes(ctx, keys, now)
	if err != nil {
		return nil, err
	}
	times, err := readAirAddedTimes(ctx, c.metadataReader(ctx), c.airAddedProjection(), rest, now, generation...)
	if err != nil {
		return nil, err
	}
	maps.Copy(aired, times)
	return aired, nil
}

// showAddedTimes is the part of airAddedTimes that reads no dates, and the keys
// it does not know.
func (c *Catalog) showAddedTimes(ctx context.Context, keys []core.RatingKey, now time.Time) (aired map[core.RatingKey]time.Time, rest []core.RatingKey, err error) {
	var shows []core.RatingKey
	for _, key := range keys {
		if key.Kind() == core.KindShow {
			shows = append(shows, key)
		}
	}
	facts, err := c.showEpisodeFacts(ctx, now, shows)
	if err != nil {
		return nil, nil, err
	}
	aired = make(map[core.RatingKey]time.Time, len(shows))
	for show, e := range facts {
		if e.latest != 0 {
			aired[show] = time.Unix(e.latest, 0).UTC()
		}
	}
	return aired, slices.DeleteFunc(slices.Clone(keys), func(key core.RatingKey) bool { _, ok := aired[key]; return ok }), nil
}
