package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/perfharness"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
)

// homeUpgradeFixture is a beta 7 library opened as a server opens it: the
// upgrade work that follows the size of the data is still pending. It has
// Radarr and Sonarr libraries, Local folders libraries for movies and shows,
// watch history, and Plex, Jellyfin and Vela signed in as the owner.
type homeUpgradeFixture struct {
	a      *App
	path   string
	routes []homeUpgradeRoute
}

type homeUpgradeFixtureOptions struct {
	now          func() time.Time
	buildModels  bool
	accountPages bool
	counts       beta7LibraryCounts
}

// Each catalogue source has at least 90 candidates at 1×, including the
// watch and resume fixtures. Home sees the same tenfold growth as the
// upgrade work guardrails with fewer unrelated rows to migrate in race CI.
var homeUpgradeCounts = beta7LibraryCounts{movies: 300, shows: 180, pluginItems: 300, programmes: 80}

type homeUpgradeRoute struct {
	name, path string
	h          http.Handler
	header     http.Header
}

const jellyfinLegacyViews = "jellyfin-legacy-views"

type homeUpgradeRead struct {
	code       int
	partial    bool
	cacheHit   bool
	body       []byte
	stmts      int64
	rows       int64
	pages      int64
	statements []store.StatementStat
	pageCosts  map[string]int64
	took       time.Duration
}

func newHomeUpgradeFixture(t *testing.T, scale int, opts homeUpgradeFixtureOptions) *homeUpgradeFixture {
	t.Helper()
	ctx := context.Background()
	started := time.Now()
	var dir string
	if opts.counts == (beta7LibraryCounts{}) {
		dir = beta7Library(t, scale)
	} else {
		dir = beta7HomeLibrary(t, scale, opts.counts)
	}
	t.Logf("size %d: seeded beta 7 library in %s", scale, time.Since(started))
	f := &homeUpgradeFixture{path: filepath.Join(dir, "ether.db")}
	// Page accounting disables memory mapping and adds schema probes to
	// statement preparation. Only the manual page-cost probe needs it.
	if opts.accountPages {
		t.Cleanup(store.AccountSQLiteWork(f.path))
	}
	started = time.Now()
	a := setupTestAppIn(t, dir, true, Options{fixtureNow: opts.now, CatalogNow: opts.now}, nil)
	t.Logf("size %d: opened beta 7 library for online upgrade in %s", scale, time.Since(started))
	f.a = a
	// This fixture leaves the online upgrade pending during Home reads. On
	// filesystems without cloning, the pending snapshot owns a separate SQLite
	// connection. Finish the snapshot after the reads, before App.Close and
	// TempDir cleanup.
	t.Cleanup(func() {
		if err := store.FinishUpgradeSnapshot(ctx, a.db); err != nil {
			t.Errorf("size %d: finish the upgrade snapshot during cleanup: %v", scale, err)
		}
	})
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	presentation := func(movie bool) core.Presentations {
		if movie {
			return core.Presentations{Plex: &core.PlexPresentation{Base: "movie"}, MediaBrowser: &core.MediaBrowserPresentation{CollectionType: "movies"}, Vela: &core.VelaPresentation{Type: "movies"}}
		}
		return core.Presentations{Plex: &core.PlexPresentation{Base: "show"}, MediaBrowser: &core.MediaBrowserPresentation{CollectionType: "tvshows"}, Vela: &core.VelaPresentation{Type: "shows"}}
	}
	for n, lib := range []struct {
		source string
		typ    core.MediaType
	}{{"arr:radarr", core.TypeMovie}, {"arr:sonarr", core.TypeShow}, {"local", core.TypeMovie}, {"local", core.TypeShow}} {
		sources := []string{lib.source}
		if lib.source == "local" {
			sources = []string{core.FolderSource(int64(n))}
		}
		created, err := a.libraries.Create(ctx, lib.source+string(lib.typ), lib.typ, nil, "show", presentation(lib.typ == core.TypeMovie), libraries.WithCatalogueSources(sources))
		if err != nil {
			t.Fatal(err)
		}
		source := lib.source
		if source == "local" {
			source = core.LocalCatalogueSource(created.ID)
		} else if _, err := a.db.ExecContext(ctx, `INSERT INTO arr_titles(source_id,arr_id,key,arr_url,data) SELECT ?,key,key,'','{"statistics":{"episodeFileCount":1}}' FROM catalog_titles WHERE type=?`, source, string(lib.typ)); err != nil {
			t.Fatal(err)
		}
		// Half of each type is in each library.
		if _, err := a.db.ExecContext(ctx, `INSERT INTO libraries_catalogue_members(source_id,key) SELECT ?,key FROM catalog_titles WHERE type=? AND key%2=0`, source, string(lib.typ)); err != nil {
			t.Fatal(err)
		}
		if err := a.catalog.RefreshLibraryMembership(ctx, source); err != nil {
			t.Fatal(err)
		}
	}
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	started = time.Now()
	watchCtx, watchStats := store.WithQueryStats(ctx)
	watchStats.TrackLongestStatement()
	var watched, paused []core.RatingKey
	for i := int64(1); i <= 40; i++ {
		watched = append(watched, core.MovieKey(i), core.EpisodeKey(i, 1, 1))
	}
	// Seed the watched items in one transaction. The fixture measures Home
	// reads over committed watch history, not the cost of submitting it.
	if err := a.state.ScrobbleMany(watchCtx, owner.ID, watched); err != nil {
		t.Fatal(err)
	}
	const resume, duration = 10 * time.Minute, time.Hour
	for i := int64(41); i <= 60; i++ {
		paused = append(paused, core.MovieKey(i), core.EpisodeKey(i, 1, 2))
	}
	// Commit each pause through the synchronous timeline path. This keeps
	// its started-history row and notifications without leaving 40 writes
	// competing with the event drain on a race-instrumented upgrade.
	for _, key := range paused {
		publish, err := a.state.AcceptProgress(watchCtx, owner.ID, key, resume, duration, "paused")
		if err != nil {
			t.Fatalf("size %d: commit pause for %s: %v", scale, key, err)
		}
		publish()
	}
	// Drain outstanding work before Home takes its watch revision.
	drain, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for idle := a.state.WatchWritesIdle(); idle != nil; idle = a.state.WatchWritesIdle() {
		select {
		case <-drain.Done():
			longest, elapsed := watchStats.LongestStatement()
			t.Fatalf("size %d: watch writes did not commit: %d pending after %s, %d transactions started, waits %+v, longest statement %s (%s)",
				scale, a.state.PendingWatchWrites(), time.Since(started), watchStats.WriteTransactions(), watchStats.WaitTimes(), longest, elapsed)
		case <-idle:
		}
	}
	if err := a.state.Flush(drain); err != nil {
		t.Fatalf("size %d: flush committed watch events: %v", scale, err)
	}
	t.Logf("size %d: watch writes committed and events flushed in %s", scale, time.Since(started))
	statuses, err := a.state.GetMany(ctx, owner.ID, append(watched, paused...))
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range watched {
		if got := statuses[key]; got.ViewCount != 1 || got.ViewOffset != 0 {
			t.Fatalf("size %d: scrobble for %s persisted count %d and offset %s", scale, key, got.ViewCount, got.ViewOffset)
		}
	}
	for _, key := range paused {
		if got := statuses[key]; got.ViewCount != 0 || got.ViewOffset != resume || got.Duration != duration {
			t.Fatalf("size %d: progress for %s persisted count %d, offset %s and duration %s", scale, key, got.ViewCount, got.ViewOffset, got.Duration)
		}
	}
	if opts.buildModels {
		if err := a.personalize.Rebuild(ctx, &core.User{ID: -1}); err != nil {
			t.Logf("generic rebuild: %v", err)
		}
		if err := a.personalize.Rebuild(ctx, owner); err != nil {
			t.Logf("owner rebuild: %v", err)
		}
	}
	if err := a.cfg.Update(func(c *config.Config) error {
		c.Frontends = map[string]config.Frontend{"plex": {Enabled: true}, "jellyfin": {Enabled: true}, "vela": {Enabled: true}}
		c.Server.BindAddress = "127.0.0.1"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	creds, err := perfharness.MintCredentials(ctx, a.db, 1)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(a.Handler())
	t.Cleanup(server.Close)
	a.frontends.start(ctx, server.Listener.Addr())
	jf, ok := a.frontends.registry.Instance("jellyfin")
	if !ok {
		t.Fatal("jellyfin is not mounted")
	}
	login := httptest.NewRecorder()
	loginReq := httptest.NewRequest(http.MethodPost, "/Users/AuthenticateByName", strings.NewReader(fmt.Sprintf(`{"Username":%q,"Pw":%q}`, creds[0].Username, perfharness.Password)))
	loginReq.Header.Set("Authorization", `MediaBrowser Client="Web", DeviceId="probe-device"`)
	jf.Handler().ServeHTTP(login, loginReq)
	var jfAuth struct {
		AccessToken string
		User        struct{ Id string }
	}
	if err := json.Unmarshal(login.Body.Bytes(), &jfAuth); err != nil || jfAuth.AccessToken == "" {
		t.Fatalf("jellyfin sign-in: %d %s", login.Code, login.Body.String())
	}
	signIn := httptest.NewRecorder()
	signInReq := httptest.NewRequest(http.MethodPost, "/vela/v0/auth/sign-in", strings.NewReader(fmt.Sprintf(
		`{"idempotencyKey":"probe","username":%q,"password":%q,"device":{"id":"probe-device","name":"probe","platform":"web"}}`, creds[0].Username, perfharness.Password)))
	signInReq.Header.Set("Content-Type", "application/json")
	a.Handler().ServeHTTP(signIn, signInReq)
	var velaAuth struct {
		AccessToken string `json:"accessToken"`
	}
	if err := json.Unmarshal(signIn.Body.Bytes(), &velaAuth); err != nil || velaAuth.AccessToken == "" {
		t.Fatalf("vela sign-in: %d %s", signIn.Code, signIn.Body.String())
	}
	plex := http.Header{"Accept": {"application/json"}, "X-Plex-Token": {creds[0].PlexToken}, "X-Plex-Client-Identifier": {"probe-client"}, "X-Plex-Product": {"Plex Web"}}
	appleTV := plex.Clone()
	appleTV.Set("X-Plex-Product", "Plex for Apple TV")
	appleTV.Set("X-Plex-Platform", "tvOS")
	appleTV.Set("X-Plex-Device", "Apple TV")
	vela := http.Header{"Authorization": {"Bearer " + velaAuth.AccessToken}, "X-Vela-Device-Id": {"probe-device"}}
	emby := http.Header{"Accept": {"application/json"}, "X-Emby-Token": {jfAuth.AccessToken}, "X-Emby-Device-Id": {"probe-device"}}
	uid := jfAuth.User.Id
	f.routes = []homeUpgradeRoute{
		{"plex", "/hubs/promoted", a.Handler(), plex},
		{"plex", "/hubs", a.Handler(), plex},
		{"plex-appletv", "/hubs/promoted?contentDirectoryID=1,2&pinnedContentDirectoryID=1,2&includeMeta=1&excludeFields=summary&count=12&includeExternalMetadata=1&includeRecentChannels=1", a.Handler(), appleTV},
		{"plex", "/hubs/sections/1?count=12&includeMeta=1&excludeFields=summary&includeLibraryPlaylists=1", a.Handler(), plex},
		{"plex", "/hubs/sections/2?count=12&includeMeta=1&excludeFields=summary", a.Handler(), plex},
		{"vela", "/vela/v0/bootstrap", a.Handler(), vela},
		{jellyfinLegacyViews, "/Users/" + uid + "/Views", jf.Handler(), emby},
		{"jellyfin", "/Users/" + uid + "/Items/Latest?Limit=16", jf.Handler(), emby},
		{"jellyfin", "/Shows/NextUp?UserId=" + uid + "&Limit=24", jf.Handler(), emby},
	}
	return f
}

// Prepare the released schema and catalogue without booting an Ether pool
// merely to create the seeding database. The Home fixture opens this closed,
// file-backed database through the usual app path with online work pending.
func beta7HomeLibrary(t *testing.T, scale int, counts beta7LibraryCounts) string {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	db := openSQLiteRW(t, filepath.Join(dir, "ether.db"))
	defer db.Close()
	if _, err := db.ExecContext(ctx, `PRAGMA auto_vacuum=INCREMENTAL; PRAGMA journal_mode=WAL; PRAGMA synchronous=OFF;`); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(store.WithMigrationCeiling(ctx, beta7Ceiling(t)), db); err != nil {
		t.Fatalf("create the beta 7 schema: %v", err)
	}
	seedBeta7LibraryRows(t, db, scale, beta7SeedBatch, counts)
	if _, err := db.ExecContext(ctx, `PRAGMA analysis_limit=0; ANALYZE;`); err != nil {
		t.Fatal(err)
	}
	if err := store.CheckpointFull(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return dir
}

// read requests route once and returns what that request read. Pages
// count every reader of the database file, background work included.
func (f *homeUpgradeFixture) read(t *testing.T, route homeUpgradeRoute) homeUpgradeRead {
	t.Helper()
	before := store.SQLiteWork(f.path)
	ctx, qs := store.WithQueryStats(context.Background())
	qs.TrackAllStatements()
	ctx, cacheHit := perftrace.WithCacheHitTracking(ctx)
	r := httptest.NewRequest(http.MethodGet, route.path, nil).WithContext(ctx)
	for name, values := range route.header {
		r.Header[name] = values
	}
	w := httptest.NewRecorder()
	started := time.Now()
	route.h.ServeHTTP(w, r)
	took := time.Since(started)
	partial := w.Header().Get("X-Ether-Home-Partial") != ""
	out := homeUpgradeRead{code: w.Code, partial: partial, stmts: qs.Queries(), rows: qs.Rows(),
		cacheHit: cacheHit.Load(), body: w.Body.Bytes(), statements: qs.Statements(), pageCosts: map[string]int64{}, took: took}
	for q, c := range store.SQLiteWork(f.path) {
		if d := c.Pages - before[q].Pages; d > 0 {
			out.pages += d
			out.pageCosts[strings.Join(strings.Fields(q), " ")] += d
		}
	}
	if w.Code != http.StatusOK {
		t.Fatalf("%s %s: %d %.300s", route.name, route.path, w.Code, w.Body.String())
	}
	if !json.Valid(out.body) {
		t.Fatalf("%s %s returned invalid JSON", route.name, route.path)
	}
	return out
}

// localAdmissionReads counts the statements that read whether titles are
// in a Local folders library (catalog.matchTitleKeys over library members).
func localAdmissionReads(statements []store.StatementStat) int64 {
	var n int64
	for _, s := range statements {
		q := strings.Join(strings.Fields(s.SQL), " ")
		if strings.Contains(q, "FROM catalog_titles t NOT INDEXED WHERE") && strings.Contains(q, "libraries_catalogue_members") {
			n += s.Count
		}
	}
	return n
}

// TestHomeUpgradeProbe prints what each Home route reads while the upgrade
// is pending and after it finishes. It is a measuring tool:
// ETHER_HOME_UPGRADE_PROBE=1 [PROBE_WORKERS=1] [PROBE_ROUTE=hubs]
// [PROBE_STMTS=1] [PROBE_PAGES=1] [PROBE_SITE=file.go:line].
func TestHomeUpgradeProbe(t *testing.T) {
	if os.Getenv("ETHER_HOME_UPGRADE_PROBE") == "" {
		t.Skip("manual")
	}
	for _, scale := range []int{1, 10} {
		t.Run(fmt.Sprint(scale), func(t *testing.T) {
			store.CaptureCallSites(true)
			defer store.CaptureCallSites(false)
			if depth, _ := strconv.Atoi(os.Getenv("PROBE_DEPTH")); depth > 0 {
				store.SetCallSiteDepth(depth)
				defer store.SetCallSiteDepth(1)
			}
			f := newHomeUpgradeFixture(t, scale, homeUpgradeFixtureOptions{
				buildModels: os.Getenv("PROBE_WORKERS") != "", accountPages: true,
			})
			ctx := context.Background()
			t.Logf("scale %d upgrade: %+v", scale, store.OnlineUpgrade(ctx, f.a.db))
			probe := func(phase string) {
				for _, route := range f.routes {
					if only := os.Getenv("PROBE_ROUTE"); only != "" && !strings.Contains(route.path, only) {
						continue
					}
					for i := range 6 {
						m := f.read(t, route)
						t.Logf("%s scale=%d %s %s #%d: partial=%t stmts=%d rows=%d pages=%d admission=%d took=%s",
							phase, scale, route.name, route.path, i, m.partial, m.stmts, m.rows, m.pages, localAdmissionReads(m.statements), m.took.Round(time.Millisecond))
						if i != 0 {
							continue
						}
						sites := map[string]string{}
						for _, x := range m.statements {
							sites[strings.Join(strings.Fields(x.SQL), " ")] += fmt.Sprintf(" %s x%d", x.Site, x.Count)
						}
						if want := os.Getenv("PROBE_GREP"); want != "" {
							for _, x := range m.statements {
								for _, w := range strings.Split(want, ",") {
									if strings.HasPrefix(x.Site, w) {
										t.Logf("     GREP x%d rows=%d %s", x.Count, x.Rows, x.Site)
									}
								}
							}
						}
						if os.Getenv("PROBE_ADMISSION") != "" {
							for _, x := range m.statements {
								q := strings.Join(strings.Fields(x.SQL), " ")
								if strings.Contains(q, "FROM catalog_titles t NOT INDEXED WHERE") && strings.Contains(q, "libraries_catalogue_members") {
									t.Logf("     ADMISSION x%d rows=%d %s :: %.160s", x.Count, x.Rows, x.Site, q)
								}
							}
						}
						if os.Getenv("PROBE_STMTS") != "" {
							st := m.statements
							sort.Slice(st, func(a, b int) bool { return st[a].Count > st[b].Count })
							for _, x := range st[:min(len(st), 12)] {
								t.Logf("     x%-5d rows=%-5d %s :: %.200s", x.Count, x.Rows, x.Site, strings.Join(strings.Fields(x.SQL), " "))
							}
						}
						type cost struct {
							q     string
							pages int64
						}
						var costs []cost
						for q, p := range m.pageCosts {
							costs = append(costs, cost{q, p})
						}
						sort.Slice(costs, func(i, j int) bool { return costs[i].pages > costs[j].pages })
						if want := os.Getenv("PROBE_SITE"); want != "" {
							for _, c := range costs {
								if strings.Contains(sites[c.q], want) {
									t.Logf("     SITE%s %d pages", sites[c.q], c.pages)
								}
							}
						}
						if os.Getenv("PROBE_PAGES") != "" {
							for _, c := range costs[:min(len(costs), 6)] {
								t.Logf("     %6d pages%s :: %.300s", c.pages, sites[c.q], c.q)
							}
						}
					}
				}
			}
			probe("mid")
			if err := store.FinishOnlineUpgrade(ctx, f.a.db); err != nil {
				t.Fatal(err)
			}
			t.Logf("after: %+v", store.OnlineUpgrade(ctx, f.a.db))
			probe("after")
		})
	}
}
