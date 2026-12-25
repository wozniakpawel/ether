package plex

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/braedonsaunders/ether/internal/store"
)

func waitShelfWrites(t *testing.T, s *Server) {
	t.Helper()
	w := s.shelfWriter
	w.mu.Lock()
	if len(w.pending) == 0 && len(w.active) == 0 {
		w.mu.Unlock()
		return
	}
	if w.idle == nil {
		w.idle = make(chan struct{})
	}
	done := w.idle
	w.mu.Unlock()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatalf("shelf writer did not become idle: %v", ctx.Err())
	}
}

func persistenceFixture(t *testing.T, opts ...func(*testServerDeps)) (*fixture, *sql.DB, *atomic.Int64) {
	t.Helper()
	ctx := context.Background()
	db, err := store.OpenPath(ctx, filepath.Join(t.TempDir(), "shelves.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	clock := &atomic.Int64{}
	clock.Store(fixedNow.Unix())
	c, err := catalog.New(db, nil, config.Catalog{}, nil, catalog.WithNow(func() time.Time { return time.Unix(clock.Load(), 0) }))
	if err != nil {
		t.Fatal(err)
	}
	titleCount := 2000
	if os.Getenv("ETHER_285_MEASURE") != "" {
		titleCount = 300000
	}
	base := int64(core.MovieKey(1)) - 1
	_, err = db.Exec(`WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM seq WHERE n<?) INSERT INTO catalog_titles(key,type,title,sort_title,released_ts,browsable,popularity,rating,year) SELECT ?+n,'movie',printf('Movie %06d',n),printf('Movie %06d',n),?,1,2001-n,8,2000 FROM seq`, titleCount, base, fixedNow.Add(-365*24*time.Hour).Unix())
	if err != nil {
		t.Fatal(err)
	}
	rec := &fakeRecommender{section: map[core.MediaType][]core.Hub{}}
	for row := 0; row < 10; row++ {
		keys := []core.RatingKey{}
		for i := 0; i < 200; i++ {
			keys = append(keys, core.MovieKey(int64(row*200+i+1)))
		}
		titles, err := c.CachedTitles(ctx, keys)
		if err != nil {
			t.Fatal(err)
		}
		rec.section[core.TypeMovie] = append(rec.section[core.TypeMovie], core.Hub{ID: fmt.Sprintf("collection.persistence.%d", row), Title: "Owner list", Type: core.TypeMovie, Items: titles})
	}
	configure := func(d *testServerDeps) {
		d.DB = db
		d.Catalog = c
		d.Recommender = rec
		d.DisableEnrichment = true
		setDepsNow(d, func() time.Time { return time.Unix(clock.Load(), 0) })
	}
	f := newFixture(append([]func(*testServerDeps){configure}, opts...)...)
	t.Cleanup(func() { f.srv.Close() })
	return f, db, clock
}

func measuredShelfRequest(t *testing.T, f *fixture, client string) (time.Duration, *store.QueryStats) {
	t.Helper()
	ctx, stats := store.WithQueryStats(context.Background())
	r := httptest.NewRequest("GET", "/hubs/sections/1", nil).WithContext(ctx)
	r.Header.Set("Accept", "application/json")
	r.Header.Set("X-Plex-Token", ownerToken)
	r.Header.Set("X-Plex-Client-Identifier", client)
	w := httptest.NewRecorder()
	start := time.Now()
	f.srv.ServeHTTP(w, r)
	elapsed := time.Since(start)
	if w.Code != 200 {
		t.Fatalf("section: %d %s", w.Code, w.Body.String())
	}
	return elapsed, stats
}

// Persistence is a bounded, lossy acceleration of shared continuity: screen
// batching, coalescing and overload must never stall a request.
func TestShelfPersistenceBatching(t *testing.T) {
	f, db, clock := persistenceFixture(t, func(d *testServerDeps) {
		d.HomeCache = &testHomeCache{}
	})
	w := f.srv.shelfWriter
	_, stats := measuredShelfRequest(t, f, "one")
	if stats.Writes() != 0 {
		t.Fatal("request synchronously wrote shelves")
	}
	waitShelfWrites(t, f.srv)
	if w.commits.Load() != 1 || w.rows.Load() != 10 {
		t.Fatalf("cold screen: commits=%d rows=%d", w.commits.Load(), w.rows.Load())
	}
	checkUnchanged := func(stage string) {
		t.Helper()
		_, stats := measuredShelfRequest(t, f, "one")
		waitShelfWrites(t, f.srv)
		if stats.Writes() != 0 || w.commits.Load() != 1 || w.rows.Load() != 10 {
			t.Fatalf("%s: request writes=%d, total shelf commits=%d rows=%d", stage, stats.Writes(), w.commits.Load(), w.rows.Load())
		}
	}
	checkUnchanged("warm repeat")
	clock.Add(int64((6 * time.Minute) / time.Second))
	checkUnchanged("expired five-minute cut")

	// Rebuild in the last day of retention, when GET used to extend expiry.
	clock.Store(fixedNow.Add(shelfRetention - 12*time.Hour).Unix())
	checkUnchanged("near expiry")

	// Without the local cache, the writer must still leave the shared rows alone.
	f.srv.shelfMu.Lock()
	f.srv.shelfCuts = nil
	f.srv.shelfGenerations = nil
	f.srv.shelfBytes = 0
	f.srv.shelfMu.Unlock()
	checkUnchanged("existing shared generations")
	var unchanged int
	if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM plex_shelf_generations WHERE expires_at=?`, fixedNow.Add(shelfRetention).Unix()).Scan(&unchanged); err != nil {
		t.Fatal(err)
	}
	if unchanged != 10 {
		t.Fatalf("generations with original expiry = %d, want 10", unchanged)
	}
	// Oversized admission drops the whole offered batch without waiting or SQL.
	records := map[string]shelfWrite{}
	for i := 0; i <= shelfPendingLimit; i++ {
		key := fmt.Sprint(i)
		records[key] = shelfWrite{generation: key}
	}
	if f.srv.enqueueShelves(records) || w.dropped.Load() != shelfPendingLimit+1 {
		t.Fatal("unbounded persistence queue")
	}
	// During the publication window, another node falls back successfully
	// while the single writer is held; the producing node retains its own cut.
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE plex_shelf_generations SET expires_at=expires_at`); err != nil {
		t.Fatal(err)
	}
	headers := map[string]string{
		"Accept":                   "application/json",
		"X-Plex-Client-Identifier": "unpublished",
		"X-Plex-Product":           "Shelf publication fixture",
	}
	response := f.request(t, "GET", "/hubs/sections/1", headers)
	if response.Code != http.StatusOK {
		t.Fatalf("unpublished screen: %d %s", response.Code, response.Body.String())
	}
	screen := decodeShelfContainer(t, response.Body.Bytes())
	var continuation string
	for _, h := range screen.Hub {
		if h.HubIdentifier == "collection.persistence.0" {
			continuation = h.Key
		}
	}
	if continuation == "" {
		t.Fatal("missing unpublished row")
	}
	link, err := url.Parse(continuation)
	if err != nil {
		t.Fatal(err)
	}
	generation := shelfToken(link.RawQuery)
	if generation == "" {
		t.Fatalf("unpublished row has no generation: %s", continuation)
	}
	checkPublication := func(want int) {
		t.Helper()
		var published int
		if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM plex_shelf_generations WHERE generation=?`, generation).Scan(&published); err != nil {
			t.Fatal(err)
		}
		if published != want {
			t.Fatalf("published copies of shelf generation = %d, want %d", published, want)
		}
	}
	checkPublication(0)
	b := newFixture(func(d *testServerDeps) {
		d.DB = db
		d.Catalog = f.srv.catalog()
		d.Recommender = f.srv.recommender()
		d.DisableEnrichment = true
		setDepsNow(d, f.srv.now)
	})
	t.Cleanup(func() { b.srv.Close() })
	if got := b.request(t, "GET", continuation, headers); got.Code != 200 {
		t.Fatalf("publication-gap fallback: %d", got.Code)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	waitShelfWrites(t, f.srv)
	waitShelfWrites(t, b.srv)
	checkPublication(1)
}

func TestHomeShelfRetention(t *testing.T) {
	var configRevision atomic.Uint64
	f, db, clock := persistenceFixture(t, func(d *testServerDeps) {
		rec := d.Recommender.(*fakeRecommender)
		row := rec.section[core.TypeMovie][0]
		row.ID = "trending.week.movie"
		row.Key = core.CollectionKey(8092)
		row.Promoted = true
		rec.home = []core.Hub{row}
		d.HomeCache = &testHomeCache{
			Config: configRevision.Load,
		}
	})
	getHomeGeneration := func(version string) string {
		t.Helper()
		ctx, stats := store.WithQueryStats(t.Context())
		r := httptest.NewRequest(http.MethodGet, "/hubs/promoted", nil).WithContext(ctx)
		r.Header.Set("Accept", "application/json")
		r.Header.Set("X-Plex-Token", ownerToken)
		r.Header.Set("X-Plex-Client-Identifier", "retention")
		r.Header.Set("X-Plex-Product", "Plex for Apple TV")
		r.Header.Set("X-Plex-Platform", "tvOS")
		r.Header.Set("X-Plex-Version", version)
		w := httptest.NewRecorder()
		f.srv.ServeHTTP(w, r)
		if w.Code != http.StatusOK || stats.Writes() != 0 {
			t.Fatalf("Home: status=%d writes=%d", w.Code, stats.Writes())
		}
		for _, h := range decodeShelfContainer(t, w.Body.Bytes()).Hub {
			if h.HubIdentifier != "trending.week.movie" {
				continue
			}
			link, err := url.Parse(h.Key)
			if err != nil {
				t.Fatal(err)
			}
			if generation := shelfToken(link.RawQuery); generation != "" {
				return generation
			}
		}
		t.Fatal("Home response had no persisted shelf link")
		return ""
	}

	old := getHomeGeneration("1.0.0")
	waitShelfWrites(t, f.srv)
	before := f.srv.shelfWriter.commits.Load()
	clock.Store(fixedNow.Add(shelfRetention - 12*time.Hour).Unix())
	configRevision.Add(1) // Rebuild the screen without changing the shelf identity.
	if again := getHomeGeneration("1.0.0"); again != old {
		t.Fatalf("unchanged Home generation = %q, want %q", again, old)
	}
	waitShelfWrites(t, f.srv)
	if commits := f.srv.shelfWriter.commits.Load(); commits != before {
		t.Fatalf("rebuilding Home changed shelf commits from %d to %d", before, commits)
	}

	// A different client version has its own scope and a later expiry.
	live := getHomeGeneration("2.0.0")
	if live == old {
		t.Fatal("client versions shared a shelf generation")
	}
	waitShelfWrites(t, f.srv)
	checkGeneration := func(key string, want bool) {
		t.Helper()
		var stored bool
		if err := db.QueryRowContext(t.Context(), `SELECT EXISTS (SELECT 1 FROM plex_shelf_generations WHERE generation=?)`, key).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		f.srv.shelfMu.Lock()
		_, cached := f.srv.shelfGenerations[key]
		f.srv.shelfMu.Unlock()
		if stored != want || cached != want {
			t.Fatalf("generation %q: stored=%t cached=%t, want both %t", key, stored, cached, want)
		}
	}
	checkGeneration(old, true)
	checkGeneration(live, true)

	clock.Store(fixedNow.Add(shelfRetention).Unix())
	f.srv.sweepShelves() // Run the timer's sweep at the exact retention boundary.
	checkGeneration(old, true)
	checkGeneration(live, true)
	clock.Add(1)
	f.srv.sweepShelves()
	checkGeneration(old, false)
	checkGeneration(live, true)
}

// Opt-in measurement with ten 200-item shelves and a real WAL catalogue.
// The competing transaction remains locked for the entire contended sample.
func TestShelfPersistenceWriteContention(t *testing.T) {
	if os.Getenv("ETHER_285_MEASURE") == "" {
		t.Skip("set ETHER_285_MEASURE=1")
	}
	f, db, _ := persistenceFixture(t)
	measure := func(name string, unique bool) {
		t.Helper()
		times := make([]time.Duration, 20)
		before := f.srv.shelfWriter.commits.Load()
		for i := range times {
			client := "warm"
			if unique {
				client = fmt.Sprintf("%s-%d", name, i)
			}
			elapsed, stats := measuredShelfRequest(t, f, client)
			if stats.Writes() != 0 {
				t.Fatalf("%s request wrote", name)
			}
			times[i] = elapsed
		}
		sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })
		t.Logf("%s: p50=%s p95=%s request_writes=0 background_commits_during_sample=%d", name, times[10], times[18], f.srv.shelfWriter.commits.Load()-before)
	}
	start := time.Now()
	measuredShelfRequest(t, f, "warm")
	waitShelfWrites(t, f.srv)
	t.Logf("ten-shelf cold build: background_commits=%d generation_rows=%d response-plus-publication=%s", f.srv.shelfWriter.commits.Load(), f.srv.shelfWriter.rows.Load(), time.Since(start))
	measure("warm/uncontended", false)
	measure("cold/uncontended", true)
	waitShelfWrites(t, f.srv)
	measuredShelfRequest(t, f, "warm")
	waitShelfWrites(t, f.srv)
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE plex_shelf_generations SET expires_at=expires_at`); err != nil {
		t.Fatal(err)
	}
	measure("warm/writer-locked", false)
	measure("cold/writer-locked", true)
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	waitShelfWrites(t, f.srv)
	t.Logf("queue dropped=%d (bounded at %d pending plus one active batch)", f.srv.shelfWriter.dropped.Load(), shelfPendingLimit)
}

// An app has a row open when Ether starts anew. The next page comes from the list it
// began with, and only as long as the viewer may see the library of the row.
func TestStoredShelfKeepsItsRowAndLibraryAfterRestart(t *testing.T) {
	f, db, _ := persistenceFixture(t)
	f.srv.testAuth().users["kid"] = core.User{ID: 3, Username: "kid", AllowedLibraries: []core.LibraryID{1}}
	get := func(path string) (int, model.MediaContainer) {
		t.Helper()
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("Accept", "application/json")
		r.Header.Set("X-Plex-Token", "kid")
		r.Header.Set("X-Plex-Client-Identifier", "app")
		w := httptest.NewRecorder()
		f.srv.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			return w.Code, model.MediaContainer{}
		}
		return w.Code, decodeShelfContainer(t, w.Body.Bytes())
	}
	const id = "collection.persistence.0"
	_, page := get("/hubs/sections/1")
	waitShelfWrites(t, f.srv)
	var hub model.Hub
	for _, h := range page.Hub {
		if h.HubIdentifier == id {
			hub = h
		}
	}
	shelf := regexp.MustCompile(`etherShelf=[0-9a-f]+`).FindString(hub.Key)
	if shelf == "" || !strings.Contains(hub.HubKey, shelf) {
		t.Fatalf("the row has no stored list: %q, %q", hub.Key, hub.HubKey)
	}
	const window = "&X-Plex-Container-Start=100&X-Plex-Container-Size=5"
	asks := map[string]string{
		"row":        hub.Key + window,
		"identifier": "/hubs/items?identifier=" + id + "&" + shelf + window,
		"titles":     hub.HubKey,
	}
	keys := func(c model.MediaContainer) (out []string) {
		for _, m := range c.Metadata {
			out = append(out, m.RatingKey)
		}
		return out
	}
	before := map[string][]string{}
	for name, ask := range asks {
		code, c := get(ask)
		if code != http.StatusOK || len(c.Metadata) == 0 {
			t.Fatalf("%s: %d, %d titles", name, code, len(c.Metadata))
		}
		before[name] = keys(c)
	}
	restart := func() {
		f.srv.shelfMu.Lock()
		clear(f.srv.shelfGenerations)
		f.srv.shelfMu.Unlock()
	}

	// What the row holds now is not what the app began with.
	f.srv.setRecommender(&fakeRecommender{section: map[core.MediaType][]core.Hub{}})
	restart()
	for name, ask := range asks {
		code, c := get(ask)
		if code != http.StatusOK || !slices.Equal(keys(c), before[name]) {
			t.Errorf("%s after the restart: %d %v, want %v", name, code, keys(c), before[name])
		}
	}

	// The row belongs to a library that this viewer does not see.
	if _, err := db.Exec(`UPDATE plex_shelf_generations SET hub_section=2`); err != nil {
		t.Fatal(err)
	}
	restart()
	for name, ask := range asks {
		if code, c := get(ask); code != http.StatusNotFound {
			t.Errorf("%s of a library out of reach: %d, %d titles", name, code, len(c.Metadata))
		}
	}
	if _, err := db.Exec(`UPDATE plex_shelf_generations SET hub_section=1`); err != nil {
		t.Fatal(err)
	}
	f.srv.testAuth().users["kid"] = core.User{ID: 3, Username: "kid", AllowedLibraries: []core.LibraryID{2}}
	restart()
	for name, ask := range asks {
		if code, c := get(ask); code != http.StatusNotFound {
			t.Errorf("%s after the library was taken away: %d, %d titles", name, code, len(c.Metadata))
		}
	}
}
