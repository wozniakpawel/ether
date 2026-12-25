package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

const digitalMovieYearVersion = 88

func init() {
	store.Register("catalog", digitalMovieYearVersion, digitalMovieYearMigration(store.SQLite))
	store.RegisterDialect("catalog", digitalMovieYearVersion, store.Postgres, digitalMovieYearMigration(store.Postgres))
	store.RegisterRestore("catalog_digital_movie_year", func(ctx context.Context, _ *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		if !store.BackupRestore(ctx) || store.RestoreSourceVersion(ctx, "catalog") >= digitalMovieYearVersion {
			return nil, nil
		}
		return func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, digitalMovieYearMigration(store.RestoreDialect(ctx))); err != nil {
				return fmt.Errorf("restore digital movie years: %w", err)
			}
			return nil
		}, nil
	})
}

func movieYearSQL(d store.Dialect, column string) string {
	if d == store.Postgres {
		return `CAST(EXTRACT(YEAR FROM (to_timestamp(` + column + `) AT TIME ZONE 'UTC')) AS INTEGER)`
	}
	return `CAST(strftime('%Y', ` + column + `, 'unixepoch') AS INTEGER)`
}

// Detailed titles already hold their digital dates. Repair those years on
// upgrade, including settled titles that would not refetch their details.
func digitalMovieYearMigration(d store.Dialect) string {
	return `WITH debut AS (
 SELECT key, MIN(released_ts) AS ts FROM catalog_home_release_dates WHERE kind=4 GROUP BY key
)
UPDATE catalog_titles SET year=` + movieYearSQL(d, "debut.ts") + `, year_source='digital'
FROM debut
WHERE catalog_titles.key=debut.key AND type='movie' AND tmdb_id>0 AND detail=1 AND manual_type=''
 AND (catalog_titles.release_known=0 OR debut.ts<catalog_titles.released_ts)
 AND (year=0 OR year>` + movieYearSQL(d, "debut.ts") + `)
 AND NOT EXISTS (SELECT 1 FROM catalog_title_overrides WHERE key=catalog_titles.key AND field='year');`
}

const (
	yearRetryAfter = 6 * time.Hour
	// yearFetchRate is how many candidate movies the sweep starts per second.
	// TMDB allows about 40–50 requests a second per IP; this leaves most of
	// that budget for viewers. The shared client still applies its own limit
	// and breaker.
	yearFetchRate  = 10
	yearFetchSlots = 10
)

// MovieYearProgress is the upgrade correction shown on Catalog health.
// Stored counts movies whose year was taken from a date already in the
// catalogue. Refreshed counts movies whose detail was fetched because that
// date was not stored. Pending is how many movies are still unmarked.
type MovieYearProgress struct {
	Running   bool   `json:"running"`
	Finished  bool   `json:"finished"`
	Pending   int    `json:"pending"`
	Stored    int    `json:"stored"`
	Refreshed int    `json:"refreshed"`
	LastError string `json:"lastError,omitempty"`
}

// correctMovieYears rewrites movie years that were taken from a regional
// theatrical date. It runs beside catalogue sync and never on a request.
// A summary row already stores the primary release_date in released_ts, so
// that year is fixed with no TMDB call. A detailed row is fetched only when
// its stored date is in January–March: that is when a primary date or a
// type-1 premiere in the previous year can fall in a different calendar
// year. Everything else keeps the stored year. The worker waits for viewed
// titles once the local migration is done.
func (c *Catalog) correctMovieYears(ctx context.Context) {
	if c == nil || !c.yearRunning.CompareAndSwap(false, true) {
		return
	}
	defer c.yearRunning.Store(false)
	c.setYearProgress(func(p *MovieYearProgress) {
		p.Running = true
		p.Finished = false
		p.LastError = ""
	})
	n, err := c.rederiveStoredMovieYears(ctx)
	c.setYearProgress(func(p *MovieYearProgress) { p.Stored = n })
	if err != nil {
		c.noteYearError(ctx, err)
	}
	if err := c.settleUnchangedMovieYears(ctx); err != nil {
		c.noteYearError(ctx, err)
	}
	c.setYearProgress(func(p *MovieYearProgress) {
		p.Running = false
		p.Finished = true
	})
	// Old rows with ambiguous premiere dates are corrected as viewers open
	// them, or when the title changes at TMDB. The rest of the migration is
	// local and has already run above.
	for ctx.Err() == nil {
		if c.yearPaused() || c.yearInflightN.Load() >= yearFetchSlots {
			if !waitGap(ctx, time.Second) {
				return
			}
			continue
		}
		select {
		case <-ctx.Done():
			return
		case key := <-c.yearAhead:
			c.startYearFetch(ctx, key)
		}
	}
}

func (c *Catalog) setYearProgress(fn func(*MovieYearProgress)) {
	c.yearMu.Lock()
	prev := c.yearState
	fn(&c.yearState)
	cur := c.yearState
	c.yearMu.Unlock()
	if cur.Running != prev.Running || cur.Finished != prev.Finished || cur.LastError != prev.LastError {
		c.notifyStatus(false)
	} else if cur != prev {
		c.notifyStatus(true)
	}
}

func (c *Catalog) noteYearError(ctx context.Context, err error) {
	if err == nil || ctx.Err() != nil {
		return
	}
	c.log.Error("catalog: movie year correction", "err", err)
	c.setYearProgress(func(p *MovieYearProgress) { p.LastError = err.Error() })
}

// movieYearProgressFrom is the correction's progress with pending, the
// movies still unmarked as read with the dashboard's counts.
func (c *Catalog) movieYearProgressFrom(pending int) MovieYearProgress {
	c.yearMu.RLock()
	p := c.yearState
	c.yearMu.RUnlock()
	if !p.Running && p.Finished && p.Pending == 0 {
		return p
	}
	p.Pending = pending
	return p
}

// countPendingMovieYears counts movies whose year is still to correct, from
// catalog_stats_tally rather than the movies themselves.
func (c *Catalog) countPendingMovieYears(ctx context.Context) (int, error) {
	var n int
	err := store.WorkDB(ctx, c.db).QueryRowContext(ctx, `SELECT CAST(COALESCE(SUM(n),0) AS BIGINT) FROM (SELECT n FROM catalog_stats_tally WHERE kind='movie' AND year_pending=1
 UNION ALL SELECT d FROM catalog_stats_tally_delta WHERE kind='movie' AND year_pending=1) s`).Scan(&n)
	return n, err
}

// The correction rewrites every movie of an old catalogue, on a slow disk over
// a page that is read first. It does so in windows of pending movies whose size
// follows what the last one took, one short turn of the writer each. Between two
// of them it rests as long as the window took, and while a client waits for a
// page.
const (
	yearWindowFirst  = 100
	yearWindowMost   = 5000
	yearWindowTarget = 50 * time.Millisecond
	yearGiveWay      = 30 * time.Second // longest wait for clients before one window
)

// nextYearWindow is the size of the window after one of rows that took took.
func nextYearWindow(rows int, took time.Duration) int {
	next := yearWindowMost
	if took > 0 {
		next = int(min(int64(yearWindowMost), int64(rows)*int64(yearWindowTarget)/int64(took)))
	}
	return max(yearWindowFirst/10, min(next, rows*2))
}

// updateMovieYearsChunked runs one UPDATE of the pending movies
// (year_source=”), which takes the window as `AND key>? AND key<=?` appended
// here. The predicates it is used with only shrink as rows are written
// (year_source leaves ”), so no window needs a second pass.
func (c *Catalog) updateMovieYearsChunked(ctx context.Context, update string, args ...any) (int64, error) {
	titles := "catalog_titles"
	if store.DialectOf(c.db) == store.SQLite {
		// By the primary key. Without statistics, or with those from before the
		// films were pending, SQLite reads all of them for each window.
		titles += " NOT INDEXED"
		update = strings.Replace(update, "UPDATE catalog_titles SET", "UPDATE "+titles+" SET", 1)
	}
	var total int64
	last, rows := int64(-1<<62), yearWindowFirst
	for {
		if err := store.GiveWay(ctx, c.db, yearGiveWay); err != nil {
			return total, err
		}
		var next sql.NullInt64
		var window int
		if err := store.WorkDB(ctx, c.db).QueryRowContext(ctx, `SELECT MAX(key), COUNT(*) FROM (SELECT key FROM `+titles+` WHERE type='movie' AND year_source='' AND key>? ORDER BY key LIMIT ?) s`, last, rows).Scan(&next, &window); err != nil {
			return total, err
		}
		if !next.Valid {
			return total, nil
		}
		var took time.Duration
		var n int64
		if err := store.GiveWayToSaves(ctx, c.db, func(ctx context.Context) error {
			return store.RunChunkTx(ctx, c.db, func(tx *sql.Tx) error {
				began := time.Now()
				defer func() { took += time.Since(began) }() // a run that gave way counts too
				res, err := tx.ExecContext(ctx, update+` AND key>? AND key<=?`, append(append([]any{}, args...), last, next.Int64)...)
				if err != nil {
					return err
				}
				n, err = res.RowsAffected()
				return err
			})
		}); err != nil {
			return total, err
		}
		total += n
		if window < rows {
			return total, nil
		}
		last, rows = next.Int64, nextYearWindow(rows, took)
		if !waitGap(ctx, took) {
			return total, ctx.Err()
		}
	}
}

// rederiveStoredMovieYears applies a primary date that is already stored.
// A movie that has never had a detail fetch keeps that date in released_ts.
// A row that already recorded primary_released_ts uses that, including a
// date before 1970. Detailed rows are left queued: their released_ts may
// be a later theatrical date, and the primary date was not kept.
func (c *Catalog) rederiveStoredMovieYears(ctx context.Context) (int, error) {
	pending, perr := c.countPendingMovieYears(ctx)
	if perr == nil && pending == 0 {
		return 0, nil
	}
	dialect := store.DialectOf(c.db)
	total := 0
	n, err := c.updateMovieYearsChunked(ctx, `UPDATE catalog_titles SET primary_released_ts=released_ts, year=`+movieYearSQL(dialect, "released_ts")+`, year_source=? WHERE type='movie' AND year_source='' AND detail=0 AND release_known=1 AND NOT EXISTS (SELECT 1 FROM catalog_title_overrides WHERE key=catalog_titles.key AND field='year')`, yearSourcePrimary)
	if err != nil {
		return 0, err
	}
	total += int(n)
	n, err = c.updateMovieYearsChunked(ctx, `UPDATE catalog_titles SET year=`+movieYearSQL(dialect, "primary_released_ts")+`, year_source=? WHERE type='movie' AND year_source='' AND primary_released_ts<>0 AND NOT EXISTS (SELECT 1 FROM catalog_title_overrides WHERE key=catalog_titles.key AND field='year')`, yearSourcePrimary)
	if err != nil {
		return total, err
	}
	total += int(n)
	if total > 0 {
		c.writeGen.Add(1)
	}
	return total, nil
}

// settleUnchangedMovieYears marks movies whose stored year cannot differ
// from the primary year. A detailed January–March date stays queued: the
// primary release, or a type-1 premiere late the previous year, can fall in
// the other calendar year. No type-1 date is stored on its own.
func (c *Catalog) settleUnchangedMovieYears(ctx context.Context) error {
	pending, perr := c.countPendingMovieYears(ctx)
	if perr == nil && pending == 0 {
		return nil
	}
	month := movieReleaseMonthSQL(store.DialectOf(c.db))
	if _, err := c.updateMovieYearsChunked(ctx, `UPDATE catalog_titles SET year_source=? WHERE type='movie' AND year_source='' AND release_known=0`, yearSourceNone); err != nil {
		return err
	}
	_, err := c.updateMovieYearsChunked(ctx, `UPDATE catalog_titles SET year_source=? WHERE type='movie' AND year_source='' AND NOT (detail=1 AND release_known=1 AND `+month+` BETWEEN 1 AND 3)`, yearSourceReleased)
	return err
}

func movieReleaseMonthSQL(d store.Dialect) string {
	if d == store.Postgres {
		return `CAST(EXTRACT(MONTH FROM (to_timestamp(released_ts) AT TIME ZONE 'UTC')) AS INTEGER)`
	}
	return `CAST(strftime('%m', released_ts, 'unixepoch') AS INTEGER)`
}

// movieYearMightDiffer reports whether a stored theatrical date can sit in
// a different calendar year from TMDB's primary release_date.
func movieYearMightDiffer(t core.Title) bool {
	if t.Type != core.TypeMovie || t.Released.IsZero() {
		return false
	}
	m := t.Released.UTC().Month()
	return m >= time.January && m <= time.March
}

// kickMovieYears coalesces detail reads before checking which legacy
// movie rows can benefit from a provider refresh.
func (c *Catalog) kickMovieYears(items []core.Title) {
	if c == nil {
		return
	}
	var keys []any
	for _, t := range items {
		if movieYearMightDiffer(t) {
			keys = append(keys, int64(t.Key))
		}
	}
	if len(keys) == 0 || c.yearPaused() {
		// TMDB is unavailable or has no key: a fetch would fail at once.
		// The correction loop resumes the backlog after the pause.
		return
	}
	c.yearKickMu.Lock()
	if len(c.yearKickKeys) < yearKickBacklog {
		c.yearKickKeys = append(c.yearKickKeys, keys...)
	}
	if c.yearKickBusy || !c.beginBackground() {
		c.yearKickMu.Unlock()
		return
	}
	c.yearKickBusy = true
	c.yearKickMu.Unlock()
	go func() {
		defer c.background.Done()
		for {
			c.yearKickMu.Lock()
			batch := c.yearKickKeys
			c.yearKickKeys = nil
			if len(batch) == 0 {
				c.yearKickBusy = false
				c.yearKickMu.Unlock()
				return
			}
			c.yearKickMu.Unlock()
			for start := 0; start < len(batch); start += 500 {
				c.checkMovieYears(batch[start:min(start+500, len(batch))])
			}
		}
	}()
}

// yearKickBacklog bounds the keys waiting for kickMovieYears' reader. Keys
// past it can be checked when the title is opened again.
const yearKickBacklog = 4000

// checkMovieYears starts or queues a year fetch for keys whose stored
// movie year may be a premiere-date year.
func (c *Catalog) checkMovieYears(keys []any) {
	// Only the key is a predicate: with type or year_source in the
	// WHERE clause SQLite's planner may walk a type index (every movie)
	// instead of seeking the page's keys. The rest is decided here.
	ctx := perftrace.WithOrigin(context.Background(), "catalogue year correction")
	rows, err := c.db.QueryContext(ctx, `SELECT key, type, year_source, detail, released_ts FROM catalog_titles WHERE key IN (`+placeholders(len(keys))+`)`, keys...)
	if err != nil {
		return
	}
	var pending []core.RatingKey
	for rows.Next() {
		var key, released int64
		var typ, source string
		var detail int
		if rows.Scan(&key, &typ, &source, &detail, &released) == nil && typ == string(core.TypeMovie) && source == "" && detail == 1 && released != 0 {
			pending = append(pending, core.RatingKey(key))
		}
	}
	rows.Close()
	for _, key := range pending {
		if c.yearAhead == nil || c.yearInflightN.Load() >= yearFetchSlots || !c.startYearFetch(ctx, key) {
			c.enqueueMovieYear(key)
		}
	}
}

func (c *Catalog) yearPaused() bool {
	return c.yearPauseUntil.Load() > c.now().UnixNano()
}

func (c *Catalog) enqueueMovieYear(key core.RatingKey) {
	if c.yearAhead == nil {
		return
	}
	select {
	case c.yearAhead <- key:
	default:
	}
}

func (c *Catalog) startYearFetch(ctx context.Context, key core.RatingKey) bool {
	ctx = store.WithBackgroundDB(ctx)
	if c.yearInflightN.Load() >= yearFetchSlots {
		return false
	}
	if _, loaded := c.yearInflight.LoadOrStore(key, struct{}{}); loaded {
		return false
	}
	if c.yearInflightN.Add(1) > yearFetchSlots {
		c.yearInflightN.Add(-1)
		c.yearInflight.Delete(key)
		return false
	}
	if !c.beginBackground() {
		c.yearInflightN.Add(-1)
		c.yearInflight.Delete(key)
		return false
	}
	go func() {
		defer c.background.Done()
		defer c.yearInflightN.Add(-1)
		defer c.yearInflight.Delete(key)
		advanced, err := c.refreshMovieYearKey(ctx, key)
		if advanced {
			c.setYearProgress(func(p *MovieYearProgress) { p.Refreshed++; p.LastError = "" })
		}
		if err != nil {
			c.noteYearError(ctx, err)
		}
		if errors.Is(err, tmdb.ErrUnavailable) || errors.Is(err, tmdb.ErrNoKey) {
			c.yearPauseUntil.Store(c.now().Add(30 * time.Second).UnixNano())
		}
	}()
	return true
}

func (c *Catalog) nextMovieYearKey(ctx context.Context) (core.RatingKey, bool, error) {
	var key int64
	err := store.WorkDB(ctx, c.db).QueryRowContext(ctx, `SELECT key FROM catalog_titles WHERE type='movie' AND year_source='' AND tmdb_id<>0 AND year_checked_at<=? ORDER BY browsable DESC, popularity DESC, key LIMIT 1`, c.now().Add(-yearRetryAfter).Unix()).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return core.RatingKey(key), true, nil
}

// refreshMovieYearKey fetches one movie when its year is still unknown and
// its stored date can differ from the primary year. ErrUnavailable and
// ErrNoKey leave the row queued.
func (c *Catalog) refreshMovieYearKey(ctx context.Context, key core.RatingKey) (bool, error) {
	var source string
	var released int64
	var detail int
	err := store.WorkDB(ctx, c.db).QueryRowContext(ctx, `SELECT year_source, released_ts, detail FROM catalog_titles WHERE key=? AND type='movie' AND year_checked_at<=?`, int64(key), c.now().Add(-yearRetryAfter).Unix()).Scan(&source, &released, &detail)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if source != "" {
		return false, nil
	}
	if detail != 1 || released == 0 || time.Unix(released, 0).UTC().Month() > time.March {
		settled := yearSourceReleased
		if released == 0 {
			settled = yearSourceNone
		}
		_, err := store.WorkDB(ctx, c.db).ExecContext(ctx, `UPDATE catalog_titles SET year_source=? WHERE key=? AND type='movie' AND year_source='' AND detail=? AND released_ts=?`,
			settled, int64(key), detail, released)
		return false, err
	}
	return c.fetchMovieYear(ctx, key)
}

func (c *Catalog) fetchMovieYear(ctx context.Context, rating core.RatingKey) (bool, error) {
	if !c.TMDBConfigured() {
		return false, errors.New("catalog: movie year refresh waiting for TMDB")
	}
	d, err := c.tmdb().MovieDetails(ctx, rating.TMDB())
	if err != nil {
		if errors.Is(err, tmdb.ErrUnavailable) || errors.Is(err, tmdb.ErrNoKey) {
			return false, err
		}
		if errors.Is(err, core.ErrNotFound) {
			return true, c.markMovieYear(ctx, rating, yearSourceMissing)
		}
		if markErr := c.touchMovieYear(ctx, rating); markErr != nil {
			return false, markErr
		}
		return false, err
	}
	if d == nil || d.ID != rating.TMDB() {
		if markErr := c.touchMovieYear(ctx, rating); markErr != nil {
			return false, markErr
		}
		return false, fmt.Errorf("catalog: movie year refresh %d returned no details", rating.TMDB())
	}
	t := c.movieDetailsToTitle(ctx, d)
	if err := c.upsert(ctx, t, upsertOpts{browsable: c.meetsThreshold(t), detail: true, releaseDates: d.ReleaseDates}); err != nil {
		return false, err
	}
	return true, nil
}

func (c *Catalog) markMovieYear(ctx context.Context, key core.RatingKey, source string) error {
	_, err := store.WorkDB(ctx, c.db).ExecContext(ctx, `UPDATE catalog_titles SET year_source=?, year_checked_at=? WHERE key=? AND type='movie' AND year_source=''`, source, c.now().Unix(), int64(key))
	return err
}

func (c *Catalog) touchMovieYear(ctx context.Context, key core.RatingKey) error {
	_, err := store.WorkDB(ctx, c.db).ExecContext(ctx, `UPDATE catalog_titles SET year_checked_at=? WHERE key=? AND type='movie' AND year_source=''`, c.now().Unix(), int64(key))
	return err
}

func waitGap(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// saveMovieYearSource records the date the year came from. A summary does
// not overwrite a detailed movie: that row's released_ts may be theatrical,
// and its year is corrected by the background refresh instead.
func saveMovieYearSource(ctx context.Context, tx *sql.Tx, t core.Title, detail int) error {
	if t.Type != core.TypeMovie || t.YearSource == "" {
		return nil
	}
	var primary int64
	if !t.PrimaryReleased.IsZero() {
		primary = t.PrimaryReleased.Unix()
	}
	_, err := tx.ExecContext(ctx, `UPDATE catalog_titles SET
 year_source=CASE WHEN ?=0 AND (year_source<>'' OR detail=1) THEN year_source ELSE ? END,
 primary_released_ts=CASE WHEN ?=0 AND (year_source<>'' OR detail=1) THEN primary_released_ts WHEN ?=1 THEN ? WHEN ?<>0 THEN ? ELSE primary_released_ts END
 WHERE key=? AND type='movie' AND (
 year_source<>CASE WHEN ?=0 AND (year_source<>'' OR detail=1) THEN year_source ELSE ? END OR
 primary_released_ts<>CASE WHEN ?=0 AND (year_source<>'' OR detail=1) THEN primary_released_ts WHEN ?=1 THEN ? WHEN ?<>0 THEN ? ELSE primary_released_ts END)`,
		detail, t.YearSource,
		detail, detail, primary, primary, primary,
		int64(t.Key), detail, t.YearSource, detail, detail, primary, primary, primary)
	if err != nil {
		return fmt.Errorf("catalog: movie year source %d: %w", t.Key, err)
	}
	return nil
}
