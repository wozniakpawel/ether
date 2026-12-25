package catalog

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"sort"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// refreshShowAdded advances the durable air-date cursor. Each transaction
// reads at most 16 entries from either range and applies at most 16 changes.
func (c *Catalog) refreshShowAdded(ctx context.Context) (bool, error) {
	const batchSize = 16
	// Read before write: with nothing aired since the cursor, the cursor
	// is left where it is and no write is opened. The ranges below still
	// start from it, so nothing is skipped.
	if aired, err := c.showAddedPending(ctx); err != nil || !aired {
		return false, err
	}
	tx, err := store.WorkDB(ctx, c.db).BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var ts, key int64
	cursor := `SELECT ts,episode_key FROM catalog_show_added_cursor WHERE id=1`
	if store.DialectOf(c.db) == store.Postgres {
		cursor += " FOR UPDATE"
	}
	if err = tx.QueryRowContext(ctx, cursor).Scan(&ts, &key); err != nil {
		return false, err
	}
	now := c.now().Unix()
	previousTS, previousKey := ts, key
	datesAt := c.showAddedDates(strconv.FormatInt(now, 10))
	type airDate struct {
		ts, key, show int64
		season        int
		typ           string
	}
	var batch []airDate
	// Each arm reads a bounded ordered range. Merge the two ranges before
	// advancing the existing cursor so it also visits season premieres.
	for _, source := range showAddedSources {
		var dates []airDate
		read := func(window showAddedRange) error {
			args := append(window.args, batchSize-len(dates))
			rows, err := tx.QueryContext(ctx, window.prefix+`SELECT released_ts,key,show_key,season`+c.showAddedRangeSQL(source, window.predicate)+` ORDER BY released_ts ASC,key DESC LIMIT ?`, args...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				date := airDate{typ: source.typ}
				if err := rows.Scan(&date.ts, &date.key, &date.show, &date.season); err != nil {
					return err
				}
				dates = append(dates, date)
			}
			return rows.Err()
		}
		if ts <= now {
			for _, window := range c.showAddedRanges(source.typ, ts, key, now) {
				if len(dates) == batchSize {
					break
				}
				if err = read(window); err != nil {
					return false, err
				}
			}
		}
		batch = append(batch, dates...)
	}
	if len(batch) == 0 && ts <= now {
		// The read-only probe can go stale before the cursor is locked.
		return false, nil
	}
	sort.Slice(batch, func(i, j int) bool {
		if batch[i].ts == batch[j].ts {
			return batch[i].key > batch[j].key
		}
		return batch[i].ts < batch[j].ts
	})
	batch = batch[:min(len(batch), batchSize)]
	if store.DialectOf(c.db) == store.Postgres {
		shows := make([]int64, 0, len(batch))
		for _, date := range batch {
			shows = append(shows, date.show)
		}
		if _, err := store.LockCatalogueShows(ctx, tx, shows, nil); err != nil {
			return false, err
		}
	}
	shows := make(map[int64]bool)
	type seasonRef struct {
		show   int64
		season int
	}
	seasons := make(map[seasonRef]bool)
	for _, date := range batch {
		if date.typ == "episode" && !shows[date.show] {
			if err = refreshAiredTitleDates(ctx, tx, "show_added_ts="+datesAt.show, `type='show' AND key=? AND `+datesAt.showChanged(), date.show); err != nil {
				return false, err
			}
			shows[date.show] = true
		}
		ref := seasonRef{date.show, date.season}
		if !seasons[ref] {
			values := "season_added_ts=" + datesAt.seasonAdded + ",season_premiere_ts=" + datesAt.seasonPremiere
			if err = refreshAiredTitleDates(ctx, tx, values, `type='season' AND show_key=? AND season=? AND `+datesAt.seasonChanged(), date.show, date.season); err != nil {
				return false, err
			}
			seasons[ref] = true
		}
		ts, key = date.ts, date.key
	}
	if len(batch) < batchSize {
		ts = now
		key = math.MaxInt64
	}
	if ts != previousTS || key != previousKey {
		if _, err = tx.ExecContext(ctx, `UPDATE catalog_show_added_cursor SET ts=?,episode_key=? WHERE id=1`, ts, key); err != nil {
			return false, err
		}
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	if len(batch) > 0 {
		c.writeGen.Add(1)
	}
	return len(batch) == batchSize, nil
}

func (c *Catalog) refreshShowAddedLoop(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		for ctx.Err() == nil {
			var more bool
			err := store.GiveWayToSaves(ctx, c.db, func(ctx context.Context) (err error) {
				more, err = c.refreshShowAdded(ctx)
				return err
			})
			if err != nil {
				if ctx.Err() == nil {
					c.log.Warn("catalog: refresh show date added", "err", err)
				}
				break
			}
			if !more {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

type showAddedSource struct{ typ, index string }

var showAddedSources = [...]showAddedSource{
	{"episode", "catalog_titles_episode_recent"},
	{"season", "catalog_season_air_cursor"},
}

func (c *Catalog) showAddedRangeSQL(source showAddedSource, predicate string) string {
	return ` FROM catalog_titles AS air` + c.indexedBy(source.index) + ` WHERE type='` + source.typ + `' AND release_known=1 AND ` + predicate
}

type showAddedDates struct{ show, seasonAdded, seasonPremiere string }

func (c *Catalog) showAddedDates(asOf string) showAddedDates {
	dates := showAddedDates{
		show: `COALESCE((SELECT e.released_ts FROM catalog_titles e` + c.indexedBy("catalog_titles_episode_aired") +
			` WHERE e.type='episode' AND e.show_key=catalog_titles.key AND e.release_known=1 AND e.released_ts<=` + asOf +
			` ORDER BY e.released_ts DESC LIMIT 1),released_ts)`,
	}
	if store.DialectOf(c.db) == store.Postgres {
		dates.seasonAdded, dates.seasonPremiere = seasonSortDates(asOf)
	} else {
		dates.seasonAdded, dates.seasonPremiere = sqliteSeasonSortDates(asOf)
	}
	return dates
}

func (d showAddedDates) showChanged() string {
	return "show_added_ts<>" + d.show
}

func (d showAddedDates) seasonChanged() string {
	return "(season_added_ts<>" + d.seasonAdded + " OR season_premiere_ts<>" + d.seasonPremiere + ")"
}

type showAddedRange struct {
	prefix, predicate string
	args              []any
}

func (c *Catalog) showAddedRanges(typ string, ts, key, now int64) [2]showAddedRange {
	boundary := showAddedRange{predicate: `released_ts=? AND key<?`, args: []any{ts, key}}
	if key == math.MaxInt64 {
		// An exhausted range reopens at now to admit any key arriving in that
		// second. Revisit its rows only if they can still change a projection.
		boundary.prefix = `WITH air_clock AS (SELECT CAST(? AS BIGINT) AS as_of) `
		boundary.args = []any{now, ts, key}
		dates := c.showAddedDates("(SELECT as_of FROM air_clock)")
		needsSeason := `EXISTS (SELECT 1 FROM catalog_titles WHERE type='season' AND show_key=air.show_key AND season=air.season AND ` + dates.seasonChanged() + ")"
		if typ == "episode" {
			needsShow := `EXISTS (SELECT 1 FROM catalog_titles WHERE type='show' AND key=air.show_key AND ` + dates.showChanged() + ")"
			boundary.predicate += " AND (" + needsShow + " OR " + needsSeason + ")"
		} else {
			boundary.predicate += " AND " + needsSeason
		}
	}
	return [2]showAddedRange{
		boundary,
		{predicate: `released_ts>? AND released_ts<=?`, args: []any{ts, now}},
	}
}

func refreshAiredTitleDates(ctx context.Context, tx *sql.Tx, values, where string, args ...any) error {
	// A PostgreSQL statement trigger queues a commit marker even if an
	// UPDATE matches zero rows. Check after acquiring the parent locks.
	var one int
	err := tx.QueryRowContext(ctx, "SELECT 1 FROM catalog_titles WHERE "+where+" LIMIT 1", args...).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE catalog_titles SET "+values+" WHERE "+where, args...)
	return err
}

// showAddedPending reports whether an episode or season aired after the
// cursor and by now, the rows refreshShowAdded would read.
func (c *Catalog) showAddedPending(ctx context.Context) (bool, error) {
	db := store.WorkDB(ctx, c.db)
	var ts, key int64
	if err := db.QueryRowContext(ctx, `SELECT ts,episode_key FROM catalog_show_added_cursor WHERE id=1`).Scan(&ts, &key); err != nil {
		return false, err
	}
	now := c.now().Unix()
	if ts > now {
		// The clock went back: the pass moves the cursor to now.
		return true, nil
	}
	for _, source := range showAddedSources {
		for _, probe := range c.showAddedRanges(source.typ, ts, key, now) {
			var one int
			err := db.QueryRowContext(ctx, probe.prefix+`SELECT 1`+c.showAddedRangeSQL(source, probe.predicate)+` LIMIT 1`, probe.args...).Scan(&one)
			if err == nil {
				return true, nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return false, err
			}
		}
	}
	return false, nil
}
