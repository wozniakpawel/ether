package catalog

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

func TestMovieYearCorrectionUsesStoredDatesThenRefreshesTheRest(t *testing.T) {
	c := newChunkTestCatalog(t)
	now := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
	c.SetNow(func() time.Time { return now })
	c.yearGap = time.Hour
	ctx := context.Background()
	primary := time.Date(1942, 11, 26, 0, 0, 0, 0, time.UTC)
	theatrical := time.Date(1943, 1, 15, 0, 0, 0, 0, time.UTC)
	casablanca := core.MovieKey(289)
	summary := core.MovieKey(10)
	remembered := core.MovieKey(11)
	other := core.MovieKey(12)
	show := core.ShowKey(99)
	insert := func(key core.RatingKey, typ string, tmdbID int64, title string, year int, released, primaryTS int64, detail int, popularity int) {
		t.Helper()
		if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,tmdb_id,title,year,released_ts,primary_released_ts,detail,detail_at,browsable,popularity) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
			int64(key), typ, tmdbID, title, year, released, primaryTS, detail, now.Unix(), 1, popularity); err != nil {
			t.Fatal(err)
		}
	}
	insert(summary, "movie", 10, "Summary", 1943, primary.Unix(), 0, 0, 1)
	insert(remembered, "movie", 11, "Remembered", 1955, time.Date(1956, 11, 19, 0, 0, 0, 0, time.UTC).Unix(), time.Date(1954, 4, 26, 0, 0, 0, 0, time.UTC).Unix(), 1, 2)
	insert(casablanca, "movie", 289, "Casablanca", 1943, theatrical.Unix(), 0, 1, 100)
	insert(other, "movie", 12, "Other", 2001, time.Date(2001, 7, 4, 0, 0, 0, 0, time.UTC).Unix(), 0, 1, 1)
	insert(show, "show", 99, "Show", 1960, time.Date(1960, 12, 9, 0, 0, 0, 0, time.UTC).Unix(), 0, 1, 50)
	if err := c.UpsertTitle(ctx, core.Title{Key: casablanca, Type: core.TypeMovie, IDs: core.IDs{TMDB: 289}, Title: "Casablanca", Year: 1942, Released: primary, Popularity: 100}, true); err != nil {
		t.Fatal(err)
	}
	var source string
	var year int
	if err := c.db.QueryRowContext(ctx, `SELECT year, year_source FROM catalog_titles WHERE key=?`, int64(casablanca)).Scan(&year, &source); err != nil {
		t.Fatal(err)
	}
	if year != 1943 || source != "" {
		t.Fatalf("summary closed a detailed movie: year %d source %q", year, source)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	var calls atomicCalls
	c.SetTMDB(&yearTMDB{details: func(id int64) (*tmdb.MovieDetails, error) {
		calls.add()
		if id != 289 {
			t.Errorf("refreshed movie %d", id)
			return nil, tmdb.ErrUnavailable
		}
		once.Do(func() { close(entered) })
		<-release
		var d tmdb.MovieDetails
		if err := json.Unmarshal([]byte(`{"id":289,"title":"Casablanca","release_date":"1942-11-26","release_dates":{"results":[{"iso_3166_1":"SE","release_dates":[{"type":2,"release_date":"1943-01-15T00:00:00Z"}]}]}}`), &d); err != nil {
			return nil, err
		}
		return &d, nil
	}})
	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.correctMovieYears(runCtx)
	}()
	defer func() {
		unblock()
		cancel()
		<-done
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		c.yearMu.RLock()
		finished := c.yearState.Finished
		c.yearMu.RUnlock()
		if finished {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("stored year correction did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
	var summaryYear, rememberedYear, showYear int
	var summarySource, rememberedSource string
	if err := c.db.QueryRowContext(ctx, `SELECT year, year_source FROM catalog_titles WHERE key=?`, int64(summary)).Scan(&summaryYear, &summarySource); err != nil {
		t.Fatal(err)
	}
	if summaryYear != 1942 || summarySource != yearSourcePrimary {
		t.Fatalf("stored summary year %d source %q", summaryYear, summarySource)
	}
	if err := c.db.QueryRowContext(ctx, `SELECT year, year_source FROM catalog_titles WHERE key=?`, int64(remembered)).Scan(&rememberedYear, &rememberedSource); err != nil {
		t.Fatal(err)
	}
	if rememberedYear != 1954 || rememberedSource != yearSourcePrimary {
		t.Fatalf("stored primary year %d source %q", rememberedYear, rememberedSource)
	}
	if err := c.db.QueryRowContext(ctx, `SELECT year FROM catalog_titles WHERE key=?`, int64(show)).Scan(&showYear); err != nil || showYear != 1960 {
		t.Fatalf("show year %d err %v", showYear, err)
	}
	if calls.n() != 0 {
		t.Fatalf("local correction made %d TMDB calls", calls.n())
	}
	getCtx, getCancel := context.WithTimeout(ctx, 5*time.Second)
	got, err := c.CachedGet(getCtx, casablanca)
	getCancel()
	if err != nil || got == nil || got.Year != 1943 {
		t.Fatalf("open waited on the year refresh: %v %+v", err, got)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("opening the remaining movie did not refresh its year")
	}
	getCtx, getCancel = context.WithTimeout(ctx, 5*time.Second)
	got, err = c.Get(getCtx, other)
	getCancel()
	if err != nil || got.Title != "Other" {
		t.Fatalf("other title read waited on the year refresh: %v %+v", err, got)
	}
	unblock()
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var gotYear int
		var gotSource string
		var gotPrimary, gotReleased int64
		if err := c.db.QueryRowContext(ctx, `SELECT year, year_source, primary_released_ts, released_ts FROM catalog_titles WHERE key=?`, int64(casablanca)).Scan(&gotYear, &gotSource, &gotPrimary, &gotReleased); err != nil {
			t.Fatal(err)
		}
		if gotSource == yearSourcePrimary {
			if gotYear != 1942 || gotPrimary != primary.Unix() || gotReleased != theatrical.Unix() {
				t.Fatalf("refreshed year %d primary %d released %d", gotYear, gotPrimary, gotReleased)
			}
			stats, err := c.Stats(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if stats.YearCorrection.Pending != 0 || stats.YearCorrection.Stored < 2 || stats.YearCorrection.Refreshed < 1 {
				continue
			}
			var otherSource string
			if err := c.db.QueryRowContext(ctx, `SELECT year_source FROM catalog_titles WHERE key=?`, int64(other)).Scan(&otherSource); err != nil {
				t.Fatal(err)
			}
			if otherSource != yearSourceReleased {
				t.Fatalf("summer movie source %q", otherSource)
			}
			if calls.n() != 1 {
				t.Fatalf("TMDB calls %d", calls.n())
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("Casablanca year was not refreshed")
}

func TestMovieYearRefreshLeavesTheQueueWhenTMDBIsDown(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := context.Background()
	key := core.MovieKey(289)
	if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,tmdb_id,title,year,released_ts,detail,browsable,popularity) VALUES(?,'movie',289,'Casablanca',1943,?,1,1,10)`, int64(key), time.Date(1943, 1, 15, 0, 0, 0, 0, time.UTC).Unix()); err != nil {
		t.Fatal(err)
	}
	c.SetTMDB(&yearTMDB{details: func(int64) (*tmdb.MovieDetails, error) { return nil, tmdb.ErrUnavailable }})
	ok, err := c.refreshOneMovieYear(ctx)
	if ok || err != tmdb.ErrUnavailable {
		t.Fatalf("refresh = %v, %v", ok, err)
	}
	var year int
	var source string
	if err := c.db.QueryRowContext(ctx, `SELECT year, year_source FROM catalog_titles WHERE key=?`, int64(key)).Scan(&year, &source); err != nil {
		t.Fatal(err)
	}
	if year != 1943 || source != "" {
		t.Fatalf("down TMDB stored year %d source %q", year, source)
	}
}

func TestViewedEarlyYearMovieRefreshesWithoutBlocking(t *testing.T) {
	c := newChunkTestCatalog(t)
	now := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
	c.SetNow(func() time.Time { return now })
	ctx := context.Background()
	january := core.MovieKey(289)
	july := core.MovieKey(12)
	for _, row := range []struct {
		key     core.RatingKey
		id      int64
		title   string
		year    int
		release time.Time
	}{
		{january, 289, "Casablanca", 1943, time.Date(1943, 1, 15, 0, 0, 0, 0, time.UTC)},
		{july, 12, "Other", 2001, time.Date(2001, 7, 4, 0, 0, 0, 0, time.UTC)},
	} {
		if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,tmdb_id,title,year,released_ts,detail,detail_at,browsable) VALUES(?,'movie',?,?,?,?,1,?,1)`, int64(row.key), row.id, row.title, row.year, row.release.Unix(), now.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	c.SetTMDB(&yearTMDB{details: func(id int64) (*tmdb.MovieDetails, error) {
		if id != 289 {
			t.Errorf("fetched movie %d", id)
			return nil, tmdb.ErrUnavailable
		}
		close(entered)
		<-release
		var d tmdb.MovieDetails
		if err := json.Unmarshal([]byte(`{"id":289,"title":"Casablanca","release_date":"1942-11-26","release_dates":{"results":[{"iso_3166_1":"SE","release_dates":[{"type":2,"release_date":"1943-01-15T00:00:00Z"}]}]}}`), &d); err != nil {
			return nil, err
		}
		return &d, nil
	}})
	getCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	got, err := c.CachedGet(getCtx, january)
	cancel()
	if err != nil || got == nil || got.Year != 1943 {
		t.Fatalf("open waited on the year refresh: %v %+v", err, got)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("opening the movie did not refresh its year")
	}
	summer, err := c.CachedGet(ctx, july)
	if err != nil || summer.Title != "Other" {
		t.Fatalf("summer movie %v %+v", err, summer)
	}
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var year int
		var source string
		if err := c.db.QueryRowContext(ctx, `SELECT year, year_source FROM catalog_titles WHERE key=?`, int64(january)).Scan(&year, &source); err != nil {
			t.Fatal(err)
		}
		if source == yearSourcePrimary {
			if year != 1942 {
				t.Fatalf("viewed year %d", year)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("viewed movie year was not refreshed")
}

// A sweep with more pending movies than one window still updates every
// pending movie, across windows, and reports the full count.
func TestUpdateMovieYearsChunkedAcrossWindows(t *testing.T) {
	const pending = 3*yearWindowFirst + 2
	c := newChunkTestCatalog(t)
	ctx := context.Background()
	released := time.Date(1942, 11, 26, 0, 0, 0, 0, time.UTC).Unix()
	if _, err := c.db.ExecContext(ctx, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?)
		INSERT INTO catalog_titles(key,type,tmdb_id,title,year,released_ts,detail,browsable)
		SELECT i,'movie',i,'M',1943,?,0,1 FROM n`, pending, released); err != nil {
		t.Fatal(err)
	}
	n, err := c.updateMovieYearsChunked(ctx,
		`UPDATE catalog_titles SET year_source=? WHERE type='movie' AND year_source='' AND detail=0 AND released_ts<>0`, yearSourcePrimary)
	if err != nil {
		t.Fatal(err)
	}
	if n != pending {
		t.Fatalf("updated %d movies, want %d", n, pending)
	}
	var left int
	if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_titles WHERE type='movie' AND year_source=''`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("%d pending movies left after chunked sweep", left)
	}
}

type yearTMDB struct {
	TMDB
	details func(int64) (*tmdb.MovieDetails, error)
}

func (y *yearTMDB) MovieDetails(_ context.Context, id int64) (*tmdb.MovieDetails, error) {
	return y.details(id)
}

type atomicCalls struct {
	mu sync.Mutex
	v  int
}

func (a *atomicCalls) add() {
	a.mu.Lock()
	a.v++
	a.mu.Unlock()
}

func (a *atomicCalls) n() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.v
}

func TestMovieYearRefreshSettlesRowsAddedAfterSweep(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	if err := c.settleUnchangedMovieYears(ctx); err != nil {
		t.Fatal(err)
	}
	for i, row := range []struct {
		released int64
		detail   int
		want     string
	}{
		{0, 1, yearSourceNone},
		{time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC).Unix(), 0, yearSourceReleased},
		{time.Date(2001, 4, 1, 0, 0, 0, 0, time.UTC).Unix(), 1, yearSourceReleased},
	} {
		id := int64(i + 1)
		key := core.MovieKey(id)
		if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,tmdb_id,released_ts,detail) VALUES(?,'movie',?,?,?)`, key, id, row.released, row.detail); err != nil {
			t.Fatal(err)
		}
		got, ok, err := c.nextMovieYearKey(ctx)
		if err != nil || !ok || got != key {
			t.Fatalf("next key = %v, %v, %v, want %v", got, ok, err, key)
		}
		if fetched, err := c.refreshMovieYearKey(ctx, key); err != nil || fetched {
			t.Fatalf("refresh ineligible row = %v, %v", fetched, err)
		}
		var source string
		if err := c.db.QueryRowContext(ctx, `SELECT year_source FROM catalog_titles WHERE key=?`, key).Scan(&source); err != nil || source != row.want {
			t.Fatalf("year source = %q, %v, want %q", source, err, row.want)
		}
	}
	if _, ok, err := c.nextMovieYearKey(ctx); err != nil || ok {
		t.Fatalf("expected settled queue, got pending=%v err=%v", ok, err)
	}
}

// On a slow disk the windows shrink until one is a short turn of the writer.
func TestMovieYearWindowsFollowTheDisk(t *testing.T) {
	settle := func(perRow time.Duration) int {
		rows := yearWindowFirst
		for range 20 {
			rows = nextYearWindow(rows, time.Duration(rows)*perRow)
		}
		return rows
	}
	for perRow, want := range map[time.Duration]int{6 * time.Millisecond: yearWindowFirst / 10, 100 * time.Microsecond: 500, time.Microsecond: yearWindowMost, 0: yearWindowMost} {
		if got := settle(perRow); got != want {
			t.Errorf("%s a row: %d rows, want %d", perRow, got, want)
		}
	}
}

// Each window goes by the primary key, also in a database without statistics.
func TestMovieYearWindowsReadOnlyTheirFilms(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.SQLite {
		t.Skip("SQLite's planner")
	}
	ctx, stats := store.WithQueryStats(t.Context())
	stats.TrackAllStatements()
	if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,tmdb_id,title,year,released_ts,browsable) VALUES(1,'movie',1,'M',1943,-854668800,1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := c.rederiveStoredMovieYears(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.settleUnchangedMovieYears(ctx); err != nil {
		t.Fatal(err)
	}
	var checked int
	for _, s := range stats.Statements() {
		if !strings.Contains(s.SQL, "year_source") || strings.HasPrefix(s.SQL, "INSERT") {
			continue
		}
		checked++
		rows, err := c.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+s.SQL, make([]any, strings.Count(s.SQL, "?"))...)
		if err != nil {
			t.Fatal(err)
		}
		plan := ""
		for rows.Next() {
			var id, parent, unused int
			var step string
			if err := rows.Scan(&id, &parent, &unused, &step); err != nil {
				t.Fatal(err)
			}
			plan += step + "\n"
		}
		rows.Close()
		if !strings.Contains(plan, "SEARCH catalog_titles USING INTEGER PRIMARY KEY") || strings.Contains(plan, "SCAN catalog_titles") {
			t.Errorf("%s\n%s", s.SQL, plan)
		}
	}
	if checked < 2 {
		t.Errorf("%d statements", checked)
	}
}
