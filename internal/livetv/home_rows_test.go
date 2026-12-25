package livetv

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv/livetvtest"
	"github.com/braedonsaunders/ether/internal/store"
)

type liveHomeTestCatalog struct {
	core.Catalog
	calls [][]core.RatingKey
}

func (c *liveHomeTestCatalog) CachedGetMany(_ context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	c.calls = append(c.calls, slices.Clone(keys))
	out := make(map[core.RatingKey]core.Title, len(keys))
	for _, key := range keys {
		out[key] = core.Title{IDs: core.IDs{TMDB: int64(key)}, Popularity: float64(key)}
	}
	return out, nil
}

func TestLiveHomeRankingBatchesGuideAndTitles(t *testing.T) {
	migrationDialects(t, func(t *testing.T, db *sql.DB) {
		ctx := t.Context()
		now := time.Date(2026, time.December, 20, 12, 20, 0, 0, time.UTC)
		catalog := &liveHomeTestCatalog{}
		s := &Service{o: Options{DB: db, Catalog: catalog, Now: func() time.Time { return now }}}
		channels := make([]Channel, 200)
		for i := range channels {
			id := fmt.Sprintf("station-%03d", i)
			channels[i] = Channel{ID: id, Kind: "iptv", Enabled: true, SourceID: "source", GuideID: id}
		}
		// The same guide key can supply multiple output channels, while the
		// same guide ID from another source is a different programme.
		channels[96].GuideID = channels[0].GuideID
		channels[199].GuideID = channels[0].GuideID
		channels[199].GuideSourceID = "alternate"
		airing := func(c Channel, start time.Time, duration time.Duration, item Item) {
			t.Helper()
			end := start.Add(duration)
			raw, err := json.Marshal(Programme{Start: start, End: end, Item: item})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := livetvtest.InsertAiring(ctx, db, guideSource(c), c.GuideID, start.UnixMilli(), end.UnixMilli(), string(raw)); err != nil {
				t.Fatal(err)
			}
		}
		airing(channels[0], now.Add(-48*time.Hour), 72*time.Hour, Item{Key: 1, ShowKey: 5, Live: true})
		airing(channels[199], now, time.Hour, Item{Key: 9, Premiere: true})
		airing(channels[1], now.Add(-time.Hour), time.Hour, Item{Key: 10, Live: true})
		airing(channels[2], now.Add(time.Hour), time.Hour, Item{Key: 11, Live: true})
		airing(channels[3], now, time.Hour, Item{Key: 12, Live: true, Slate: "offline"})

		measured, stats := store.WithQueryStats(ctx)
		stats.TrackAllStatements()
		rows, _, err := s.rankLiveHome(measured, &core.User{ID: 7}, channels, now, func(string) {})
		if err != nil {
			t.Fatal(err)
		}
		var guideReads int64
		for _, stmt := range stats.Statements() {
			if strings.Contains(stmt.SQL, "FROM ch") && strings.Contains(stmt.SQL, "livetv_airings") {
				guideReads += stmt.Count
			}
		}
		if guideReads != 1 || len(catalog.calls) != 1 || !slices.Equal(catalog.calls[0], []core.RatingKey{5, 9}) {
			t.Fatalf("ranking read the guide %d times and requested title batches %v", guideReads, catalog.calls)
		}
		for kind, want := range map[string][]string{
			"live-new":     {"station-000", "station-096", "station-199"},
			"live-popular": {"station-199", "station-000", "station-096"},
		} {
			var got []string
			for _, p := range rows[kind] {
				got = append(got, p.channel)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("%s channels = %v, want %v", kind, got, want)
			}
		}
	})
}

func TestHomeChannelLookupUsesPostgresPrimaryKey(t *testing.T) {
	migrationDialects(t, func(t *testing.T, db *sql.DB) {
		if store.DialectOf(db) != store.Postgres {
			t.Skip("PostgreSQL channel lookup plan")
		}
		ctx := t.Context()
		if _, err := db.ExecContext(ctx, `INSERT INTO livetv_channels(id,data)
			SELECT 'station-'||n, json_build_object('id','station-'||n,'name','Station '||n)::text
			FROM generate_series(1, 3000) n`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `ANALYZE livetv_channels`); err != nil {
			t.Fatal(err)
		}
		s := &Service{o: Options{DB: db}}
		ids := []string{"station-3000", "station-1500", "station-3000", "missing"}
		measured, stats := store.WithQueryStats(ctx)
		selected, _, err := s.guideWindowChannels(measured, ids)
		if err != nil || len(selected) != 2 || selected["station-3000"].Name != "Station 3000" || selected["station-1500"].Name != "Station 1500" {
			t.Fatalf("selected channels = %v, err = %v", selected, err)
		}
		body, err := json.Marshal(ids)
		if err != nil {
			t.Fatal(err)
		}
		for _, stmt := range stats.Statements() {
			if !strings.Contains(stmt.SQL, "FROM livetv_channels") {
				continue
			}
			var plan string
			if err := db.QueryRowContext(ctx, `EXPLAIN (FORMAT JSON) `+stmt.SQL, string(body)).Scan(&plan); err != nil {
				t.Fatal(err)
			}
			if stmt.Count != 1 || !strings.Contains(plan, `"Index Name": "livetv_channels_pkey"`) {
				t.Fatalf("channel lookup did not use a batched primary-key plan: %s", plan)
			}
			return
		}
		t.Fatal("missing channel lookup statement")
	})
}

func TestLiveHomeTrendingBoundary(t *testing.T) {
	migrationDialects(t, func(t *testing.T, db *sql.DB) {
		ctx := t.Context()
		s := &Service{o: Options{DB: db}}
		now := time.Date(2026, time.December, 20, 12, 20, 0, 0, time.UTC)
		cutoff := now.Add(-7 * 24 * time.Hour).Unix()
		firstFullHour := (cutoff/3600 + 1) * 3600
		exec := func(query string, args ...any) {
			t.Helper()
			if _, err := db.ExecContext(ctx, query, args...); err != nil {
				t.Fatalf("%s: %v", query, err)
			}
		}
		play := func(id, channel string, viewer, start, watched int64, attempt any) {
			t.Helper()
			exec(`INSERT INTO stats_plays(id,user_id,rating_key,username,title,platform,device,decision,
				started,updated,channel_id,watched_ms,attempt_ms) VALUES(?,?,1,'','','','','',?,0,?,?,?)`,
				id, viewer, start, channel, watched, attempt)
		}
		check := func(at time.Time, want map[string]float64) {
			t.Helper()
			_, _, got := s.liveHomeScores(ctx, 1, at)
			if !maps.Equal(got, want) {
				t.Fatalf("trending at %s = %v, want %v", at, got, want)
			}
		}

		play("too-old", "news", 1, cutoff-1, 70_000, nil)
		play("cutoff", "news", 1, cutoff, 30_000, nil)
		play("last-partial", "news", 2, firstFullHour-1, 45_000, nil)
		play("first-full", "news", 2, firstFullHour, 50_000, nil)
		play("current-hour", "sports", 1, now.Unix(), 75_000, nil)
		play("next-hour", "news", 2, now.Truncate(time.Hour).Add(time.Hour).Unix(), 110_000, nil)
		play("attempt", "news", 1, cutoff, 60_000, int64(0))
		play("short", "short", 1, cutoff, 29_999, nil)
		play("vod", "", 1, cutoff, 80_000, nil)
		play("removed", "removed", 1, cutoff, 85_000, nil)

		// Recreate the state after the rollup schema is installed and before
		// the backfill has reached these older plays.
		exec(`DELETE FROM schema_migrations WHERE component='stats_live_home_backfill' AND version=1`)
		exec(`INSERT INTO schema_migration_progress(component,version,cursor) VALUES('stats_live_home_backfill',1,'pending')`)
		exec(`DELETE FROM stats_live_home`)
		check(now, map[string]float64{"news": 125_000, "sports": 75_000, "removed": 85_000})
		// Deleting an old play while its cell is missing makes a negative delta.
		exec(`DELETE FROM stats_plays WHERE id='removed'`)
		check(now, map[string]float64{"news": 125_000, "sports": 75_000})
		check(now.Truncate(time.Hour), map[string]float64{"news": 195_000, "sports": 75_000})

		if err := store.Migrate(ctx, db); err != nil {
			t.Fatal(err)
		}
		if ready, err := store.Applied(ctx, db, "stats_live_home_backfill", 1); err != nil || !ready {
			t.Fatalf("live Home backfill ready = %v, err = %v", ready, err)
		}
		check(now, map[string]float64{"news": 125_000, "sports": 75_000})
		check(now.Truncate(time.Hour), map[string]float64{"news": 195_000, "sports": 75_000})

		exec(`UPDATE stats_plays SET user_id=2, live_genres='news', watched_ms=35000 WHERE id='cutoff'`)
		exec(`UPDATE stats_plays SET attempt_ms=NULL WHERE id='attempt'`)
		exec(`DELETE FROM stats_plays WHERE id='last-partial'`)
		check(now, map[string]float64{"news": 145_000, "sports": 75_000})

		exec(`UPDATE stats_plays SET started=? WHERE id='cutoff'`, cutoff-1)
		exec(`UPDATE stats_plays SET watched_ms=29999 WHERE id='attempt'`)
		check(now, map[string]float64{"news": 50_000, "sports": 75_000})

		// With only ineligible plays in the leading hour, the complete rollup
		// can skip the raw range while keeping the scores from later hours.
		exec(`DELETE FROM stats_plays WHERE id IN ('cutoff','too-old')`)
		check(now, map[string]float64{"news": 50_000, "sports": 75_000})
	})
}

func TestLiveHomeTrendingEmptyBoundaryReadSteps(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "live-home.db")
	db, err := store.OpenPath(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if ready, err := store.Applied(ctx, db, "stats_live_home_backfill", 1); err != nil || !ready {
		t.Fatalf("live Home backfill ready = %v, err = %v", ready, err)
	}
	store.CaptureStatementArgs(true)
	t.Cleanup(func() { store.CaptureStatementArgs(false) })

	now := time.Date(2026, time.December, 20, 12, 20, 0, 0, time.UTC)
	cutoff := now.Add(-7 * 24 * time.Hour).Unix()
	s := &Service{o: Options{DB: db}}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	measure := func() int64 {
		t.Helper()
		exec(`ANALYZE stats_plays`)
		measured, trace := store.WithQueryStats(ctx)
		if _, _, trending := s.liveHomeScores(measured, 1, now); len(trending) != 0 {
			t.Fatalf("trending with only on-demand plays = %v", trending)
		}
		for _, stmt := range trace.Statements() {
			if !strings.Contains(stmt.SQL, "GROUP BY channel_id HAVING SUM(watched_ms)>0") {
				continue
			}
			if stmt.Count != 1 || len(stmt.Args) != 1 {
				t.Fatalf("expected one trending query with captured arguments, got %+v", stmt)
			}
			reader, err := store.OpenSQLitePlanReader(path, 1)
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			steps, err := store.SQLiteStatementSteps(ctx, reader, stmt.SQL, stmt.Args[0])
			if err != nil {
				t.Fatal(err)
			}
			return steps
		}
		t.Fatal("missing trending query")
		return 0
	}

	exec(`INSERT INTO stats_plays(id,user_id,rating_key,username,title,platform,device,decision,started,updated,watched_ms)
		VALUES('recent-vod',1,1,'','','','','',?,0,60000)`, now.Unix())
	small := measure()
	// Grow history both outside the window and inside the partial hour.
	// Neither can create a Live TV rollup cell or change the trending scores.
	exec(`WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<512)
		INSERT INTO stats_plays(id,user_id,rating_key,username,title,platform,device,decision,started,updated,watched_ms)
		SELECT 'vod-' || i,1,1,'','','','','', CASE WHEN i%2=0 THEN ?+i ELSE ?-i END,0,60000 FROM n`,
		cutoff, cutoff-45*24*3600)
	if large := measure(); small <= 0 || large != small {
		t.Fatalf("empty Live TV trending boundary cost changed with on-demand history: %d vs %d SQLite steps", small, large)
	}
}
