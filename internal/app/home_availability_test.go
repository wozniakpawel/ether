package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontends/mediabrowser"
	"github.com/braedonsaunders/ether/internal/frontends/silo"
	"github.com/braedonsaunders/ether/internal/frontends/vela"
	"github.com/braedonsaunders/ether/internal/personalize"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/testutil/perfbudget"
)

func TestNewlyAvailableHomeRowsAcrossProtocols(t *testing.T) {
	a := setupTestAppOwner(t)
	ctx := t.Context()
	viewer, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	released := now.AddDate(-2, 0, 0)
	show := core.ShowKey(80701)
	movie := core.Title{Key: core.MovieKey(80702), Type: core.TypeMovie, Title: "Verified movie", Released: released}
	episode := core.Title{Key: core.EpisodeKey(80701, 1, 1), Type: core.TypeEpisode, ShowKey: show, Season: 1, Episode: 1, Title: "Verified episode", Released: released}
	excluded := core.Title{Key: core.MovieKey(80703), Type: core.TypeMovie, Title: "Excluded verified movie", Released: released}
	olderMovie := core.Title{Key: core.MovieKey(80705), Type: core.TypeMovie, Title: "Previously verified movie", Released: released}
	newMovie := core.Title{Key: core.MovieKey(80704), Type: core.TypeMovie, Title: "More recently verified movie", Released: released}
	for _, title := range []core.Title{{Key: show, Type: core.TypeShow, Title: "Verified show", Released: released}, movie, episode, excluded, newMovie, olderMovie} {
		if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	// Read-only Home must reuse current verification evidence. Seed the same
	// policy stamp the availability monitor records, without probing a source.
	cfg := a.cfg.Read()
	policy, err := json.Marshal([]any{"source-suitability-v2", cfg.Quality, cfg.Resolver, cfg.Usenet.WithoutStreamParallelism(), cfg.Debrid, cfg.Indexers})
	if err != nil {
		t.Fatal(err)
	}
	stamp := fmt.Sprintf("%x", sha256.Sum256(policy))
	verify := func(t *testing.T, title core.Title, at int64) {
		t.Helper()
		if _, err := a.db.ExecContext(ctx, `INSERT INTO availability_releases
			(id,rating_key,source_id,generation,payload,title,name,protocol,first_seen,last_seen,first_verified,verified_at,policy,state)
			VALUES(?,?,'fixture','','{}',?,?,'usenet',?,?,?,?,?,'verified')`,
			title.Key.String(), title.Key, title.Title, title.Title, at, at, at, at, stamp); err != nil {
			t.Fatal(err)
		}
	}
	verify(t, movie, now.Add(-20*24*time.Hour).Unix())
	verify(t, episode, now.Add(-35*24*time.Hour).Unix())
	verify(t, excluded, now.Add(-2*24*time.Hour).Unix())
	verify(t, olderMovie, now.Add(-35*24*time.Hour).Unix())
	if _, err := a.notInterested.Set(ctx, viewer, excluded.Key, true); err != nil {
		t.Fatal(err)
	}
	want := []string{"Ready to watch on TV", "Ready to watch in Movies"}
	page, err := a.personalize.SavePage(ctx, core.RowPage{Key: core.PageHome, Rows: []core.Row{
		{Name: want[0], Source: core.RowSource{Kind: personalize.KindNewlyAvailEpisodes}, Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 1}},
		{Name: want[1], Source: core.RowSource{Kind: personalize.KindNewlyAvailMovies, Params: map[string]string{"window": "1-month"}}, Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 2}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	type wireItem struct {
		Name  string
		Title string
		ID    string
	}
	type wireRow struct {
		wireItem
		Items    []struct{ Title wireItem }
		Metadata []wireItem
	}
	read := func(handler http.Handler, path string, out any, etags ...string) string {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx)
		r.Header.Set("Accept", "application/json")
		r.Header.Set("X-Plex-Token", "test-owner")
		r.Header.Set("Authorization", "Bearer fixture")
		r.Header.Set("X-Emby-Token", "fixture")
		r.Header.Set("X-Emby-Device-Id", "newly-available-fixture")
		r.Header.Set("X-Vela-Device-Id", "newly-available-fixture")
		r.Header.Set("X-Silo-Device-Id", "newly-available-fixture")
		if len(etags) > 0 {
			r.Header.Set("If-None-Match", etags[0])
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
		if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
			t.Fatal(err)
		}
		return w.Header().Get("ETag")
	}
	check := func(names, items []string) {
		t.Helper()
		if !slices.Equal(names, want) || !slices.Equal(items, []string{episode.Title, movie.Title}) {
			t.Fatalf("rows=%v items=%v", names, items)
		}
	}
	identity := frontendtest.Identity{
		ResolveFunc: func(context.Context, string) (*core.User, error) { return viewer, nil },
		ResolveDeviceFunc: func(context.Context, string, core.Device) (*core.User, time.Time, error) {
			return viewer, time.Time{}, nil
		},
	}
	mount := func(protocol core.Protocol, adapter frontend.Frontend) http.Handler {
		t.Helper()
		exp, err := a.newSurfaceExperience(protocol)
		if err != nil {
			t.Fatal(err)
		}
		inst, err := adapter.Mount(ctx, frontend.Host{Identity: identity, Sessions: frontendtest.Sessions{}, Experience: exp})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = inst.Close(context.Background()) })
		return inst.Handler()
	}

	t.Run("Designer", func(t *testing.T) {
		w := doAdminAPI(t, a, http.MethodPost, "/api/pages/home/preview", fmt.Sprintf(`{"viewer":%d}`, viewer.ID))
		var body struct {
			Rows []struct {
				Title string
				Items []wireItem
			}
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil {
			t.Fatalf("preview: %d %s", w.Code, w.Body.String())
		}
		var names, items []string
		for _, row := range body.Rows {
			names = append(names, row.Title)
			for _, item := range row.Items {
				items = append(items, item.Title)
			}
		}
		check(names, items)

		page.Rows[1].Source.Params = map[string]string{"window": "2-months"}
		draft, err := json.Marshal(core.PagePreviewRequest{Page: &page, Viewer: viewer.ID})
		if err != nil {
			t.Fatal(err)
		}
		w = doAdminAPI(t, a, http.MethodPost, "/api/pages/home/preview", string(draft))
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil {
			t.Fatalf("draft preview: %d %s", w.Code, w.Body.String())
		}
		if len(body.Rows) != 2 || len(body.Rows[1].Items) != 2 ||
			body.Rows[1].Items[0].Title != movie.Title || body.Rows[1].Items[1].Title != olderMovie.Title {
			t.Fatalf("draft lookback did not include the older movie in order: %+v", body.Rows)
		}
	})
	renewKnown := func(t *testing.T) {
		t.Helper()
		for i := 0; i < 8; i++ {
			if _, err := a.db.ExecContext(ctx, "UPDATE availability_releases SET verified_at=? WHERE rating_key=?", now.Unix()+int64(i), movie.Key); err != nil {
				t.Fatal(err)
			}
			if err := a.catalog.RecordConsoleReleaseEvidence(ctx, movie.Key, core.Release{ID: movie.Key.String()}, "fixture", stamp, now.Add(time.Hour).Unix()+int64(i), 0, -1); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Run("Vela", func(t *testing.T) {
		renewKnown(t)
		handler := mount("vela", vela.Frontend{DB: a.db, ReplayKey: make([]byte, 32)})
		var body struct{ Rows []wireRow }
		etag := read(handler, "/vela/v0/bootstrap", &body)
		var names, items []string
		for _, row := range body.Rows {
			names = append(names, row.Name)
			for _, item := range row.Items {
				items = append(items, item.Title.Name)
			}
		}
		check(names, items)

		renewKnown(t)
		if renewed := read(handler, "/vela/v0/bootstrap", &body); renewed == "" || renewed != etag {
			t.Fatalf("unchanged evidence changed the bootstrap ETag: %q -> %q", etag, renewed)
		}

		verify(t, newMovie, now.Unix())
		t.Cleanup(func() {
			if _, err := a.db.ExecContext(ctx, "DELETE FROM availability_releases WHERE rating_key=?", newMovie.Key); err != nil {
				t.Error(err)
			}
		})
		body.Rows = nil
		if freshETag := read(handler, "/vela/v0/bootstrap", &body, etag); etag == "" || freshETag == "" || etag == freshETag {
			t.Fatalf("bootstrap ETag did not refresh: %q -> %q", etag, freshETag)
		}
		if len(body.Rows) != 2 || body.Rows[1].Name != want[1] || len(body.Rows[1].Items) != 2 || body.Rows[1].Items[0].Title.Name != newMovie.Title {
			t.Fatalf("bootstrap kept stale availability rows: %+v", body.Rows)
		}
	})
	for _, tc := range []struct {
		protocol core.Protocol
		adapter  frontend.Frontend
	}{
		{"jellyfin", mediabrowser.Jellyfin{MachineID: "availability-test"}},
		{"emby", mediabrowser.Emby{MachineID: "availability-test"}},
	} {
		t.Run(string(tc.protocol), func(t *testing.T) {
			handler := mount(tc.protocol, tc.adapter)
			var body struct{ Items []wireItem }
			read(handler, "/UserViews", &body)
			if len(body.Items) < len(want) {
				t.Fatalf("views: %+v", body.Items)
			}
			var names, latestItems, browsedItems []string
			for _, row := range body.Items[:len(want)] {
				names = append(names, row.Name)
				var latest []wireItem
				read(handler, "/Items/Latest?ParentId="+row.ID, &latest)
				for _, item := range latest {
					latestItems = append(latestItems, item.Name)
				}
				var browse struct{ Items []wireItem }
				read(handler, "/Items?ParentId="+row.ID, &browse)
				for _, item := range browse.Items {
					browsedItems = append(browsedItems, item.Name)
				}
			}
			check(names, latestItems)
			check(names, browsedItems)
		})
	}
	t.Run("Silo", func(t *testing.T) {
		handler := mount("silo", silo.Frontend{MachineID: "availability-test"})
		var body struct {
			Included []struct {
				Title string
				Items []wireItem
			} `json:"included_sections"`
		}
		read(handler, "/api/v2/home/layout?include_items=2", &body)
		var names, items []string
		for _, row := range body.Included {
			names = append(names, row.Title)
			for _, item := range row.Items {
				items = append(items, item.Title)
			}
		}
		check(names, items)
	})
	t.Run("Plex folder without a prior visit", func(t *testing.T) {
		var body struct{ MediaContainer struct{ Metadata []wireItem } }
		read(a.Handler(), "/hubs/items?identifier=availability.episodes&contentDirectoryID=2", &body)
		if got := body.MediaContainer.Metadata; len(got) != 1 || got[0].Title != episode.Title {
			t.Fatalf("episode shelf items: %+v", got)
		}
	})
	for _, path := range []string{"/hubs", "/hubs/promoted", "/hubs/promoted?contentDirectoryID=1,2"} {
		t.Run("Plex"+path, func(t *testing.T) {
			var body struct{ MediaContainer struct{ Hub []wireRow } }
			read(a.Handler(), path, &body)
			var names, items []string
			for _, row := range body.MediaContainer.Hub {
				if slices.Contains(want, row.Title) {
					names = append(names, row.Title)
					for _, item := range row.Metadata {
						items = append(items, item.Title)
					}
				}
			}
			check(names, items)
		})
	}
	t.Run("Plex has a newly ready movie on the next Home it builds", func(t *testing.T) {
		builds := 0
		readMovieShelf := func() []string {
			var body struct{ MediaContainer struct{ Hub []wireRow } }
			builds++ // each is another request
			read(a.Handler(), fmt.Sprint("/hubs?build=", builds), &body)
			for _, row := range body.MediaContainer.Hub {
				if row.Title == want[1] {
					var titles []string
					for _, item := range row.Metadata {
						titles = append(titles, item.Title)
					}
					return titles
				}
			}
			return nil
		}
		if titles := readMovieShelf(); !slices.Equal(titles, []string{movie.Title}) {
			t.Fatalf("initial shelf: %v", titles)
		}
		renewKnown(t)
		if titles := readMovieShelf(); !slices.Equal(titles, []string{movie.Title}) {
			t.Fatalf("renewed shelf: %v", titles)
		}
		verify(t, newMovie, now.Unix())
		t.Cleanup(func() {
			if _, err := a.db.ExecContext(ctx, "DELETE FROM availability_releases WHERE rating_key=?", newMovie.Key); err != nil {
				t.Error(err)
			}
		})
		if titles := readMovieShelf(); !slices.Equal(titles, []string{newMovie.Title, movie.Title}) {
			t.Fatalf("shelf after admission: %v", titles)
		}
	})

	t.Run("Edited collection changes Plex membership", func(t *testing.T) {
		id := page.Rows[1].Source.CollectionID
		if id == "" {
			t.Fatal("a row with a custom window needs its own collection")
		}
		sp, err := a.collections.GetSpec(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		sp.Sources[0].Params["window"] = "2-months"
		sp.Sort, sp.SortDesc, sp.Limit = "title", false, 1
		raw, err := json.Marshal(sp)
		if err != nil {
			t.Fatal(err)
		}
		if w := doAdminAPI(t, a, http.MethodPut, "/api/collections/"+id, string(raw)); w.Code != http.StatusOK {
			t.Fatalf("save collection: %d %s", w.Code, w.Body.String())
		}
		var body struct{ MediaContainer struct{ Hub []wireRow } }
		read(a.Handler(), "/hubs/promoted?contentDirectoryID=1,2", &body)
		for _, row := range body.MediaContainer.Hub {
			if row.Title == want[1] {
				if len(row.Metadata) != 1 || row.Metadata[0].Title != olderMovie.Title {
					t.Fatalf("edited shelf: %+v", row.Metadata)
				}
				return
			}
		}
		t.Fatal("edited collection row is missing")
	})
}

func TestPlexMovieSectionRefreshesAfterRelevantWrites(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()
	clock := func() time.Time { return now }
	a := setupTestAppConfigured(t, true, Options{CatalogNow: clock, fixtureNow: clock}, func(cfg *config.Config) {
		cfg.Availability.Monitor = false
		cfg.Availability.Verify = false
		cfg.Availability.NewlyAvailable = false
		cfg.Availability.PreferVerified = false
		cfg.Indexers = []config.Indexer{{ID: "fixture-feed", Name: "Fixture", URL: "https://fixture.invalid", Enabled: true}}
	})
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	viewer, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	gate, err := a.availability.PagingFilter(ctx, core.Filter{Type: core.TypeMovie})
	if err != nil || gate.MovieGateCutoff == 0 || gate.GatePolicy == "" {
		t.Fatalf("movie feed did not enable the gate: %+v, %v", gate, err)
	}
	skipHome := false
	if _, err := a.personalize.SavePage(ctx, core.RowPage{
		Key: core.LibraryPage(core.LibraryMovies, a.libraryRowsTab(ctx, core.LibraryMovies)), ListOrder: true, SkipHome: &skipHome,
		Rows: []core.Row{{Source: core.RowSource{Kind: personalize.KindNewReleases}, Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 1}}},
	}); err != nil {
		t.Fatal(err)
	}
	movie := func(id int64) core.Title {
		return core.Title{
			Key: core.MovieKey(id), Type: core.TypeMovie, Title: fmt.Sprintf("Fixture Film %d", id), Language: "en",
			Released: now.Add(-24 * time.Hour), Rating: 8.8, VoteCount: 2000, Popularity: 250, Genres: []string{"Comedy"},
		}
	}
	publish := func(title core.Title) core.RatingKey {
		t.Helper()
		if _, err := a.db.ExecContext(ctx, `INSERT INTO availability_gate(policy,rating_key,first_playable_at,updated_at)
			VALUES(?,?,?,?)`, gate.GatePolicy, title.Key, now.Unix(), now.Unix()); err != nil {
			t.Fatal(err)
		}
		if err := a.catalog.RecordConsoleReleaseEvidence(ctx, title.Key, core.Release{ID: title.Key.String()}, "fixture-feed", gate.GatePolicy, now.Add(time.Hour).Unix(), 0, -1); err != nil {
			t.Fatal(err)
		}
		a.availability.InvalidateTitleMatches()
		return title.Key
	}
	for i := int64(1); i <= 5; i++ {
		title := movie(i)
		if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
		if i < 5 {
			publish(title)
		}
	}
	// The viewer model records the catalogue and availability generations
	// it was built from; let the fixture's own writes land first so the
	// first section read is not a cold rebuild.
	if !a.quiesce(ctx, 5*time.Second) {
		t.Fatal("fixture writes did not finish")
	}
	if err := a.personalize.Rebuild(ctx, viewer); err != nil {
		t.Fatal(err)
	}
	if !a.quiesce(ctx, 5*time.Second) {
		t.Fatal("initial background work did not finish")
	}
	var lastStatements []store.StatementStat
	var lastPartial string
	read := func(extra string) ([]string, int64) {
		t.Helper()
		requestCtx, stats := store.WithQueryStats(ctx)
		req := httptest.NewRequest(http.MethodGet, "/hubs/sections/1?count=20"+extra, nil).WithContext(requestCtx)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("X-Plex-Token", "test-owner")
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, req)
		lastStatements = stats.Statements()
		lastPartial = w.Header().Get("X-Ether-Home-Partial")
		// Initial token acceptance and the receipt recheck before serving
		// both consult the shared authentication epoch. Keep a fixed one-row budget for
		// each lookup and preserve the original budget for section work.
		var epochReads, epochRows int64
		for _, statement := range lastStatements {
			if statement.SQL == "SELECT epoch FROM auth_plex_epoch WHERE id=1" {
				epochReads += statement.Count
				epochRows += statement.Rows
			}
		}
		if epochReads != 2 || epochRows != 2 {
			t.Fatalf("Plex epoch lookups = %d statements, %d rows, want 2 of each", epochReads, epochRows)
		}
		if stats.Writes() != 0 || stats.WriteTransactions() != 0 {
			t.Fatalf("Plex section GET wrote: %d statements, %d transactions", stats.Writes(), stats.WriteTransactions())
		}
		sectionQueries := stats.Queries() - epochReads
		var body struct {
			MediaContainer struct {
				Hub []struct {
					HubIdentifier string
					Metadata      []struct{ RatingKey string }
				}
			}
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil {
			t.Fatalf("section response: %d %s", w.Code, w.Body.String())
		}
		for _, row := range body.MediaContainer.Hub {
			if row.HubIdentifier == "movie.newreleases" {
				var keys []string
				for _, item := range row.Metadata {
					keys = append(keys, item.RatingKey)
				}
				return keys, sectionQueries
			}
		}
		return nil, sectionQueries
	}
	initial, _ := read("")
	if len(initial) != 4 {
		t.Fatalf("initial section New & Noteworthy = %v", initial)
	}
	warm, warmQueries := read("")
	if !slices.Equal(initial, warm) {
		t.Fatalf("warm section = %v, want %v, partial = %q", warm, initial, lastPartial)
	}
	if warmQueries > 2 {
		for _, statement := range lastStatements {
			t.Logf("warm section query (%d calls, %d rows): %s", statement.Count, statement.Rows, statement.SQL)
		}
		perfbudget.Exceeded(t, "warm section used %d queries, want at most 2, partial = %q", warmQueries, lastPartial)
	}
	if !a.quiesce(ctx, 5*time.Second) {
		t.Fatal("initial section work did not finish")
	}
	metadata := movie(1)
	metadata.Summary, metadata.PosterPath = "A refreshed overview", "/refreshed.jpg"
	if err := a.catalog.UpsertTitle(ctx, metadata, true); err != nil {
		t.Fatal(err)
	}
	unchanged, queries := read("")
	if !slices.Equal(warm, unchanged) || a.frontends.backgroundBusy() != 0 {
		t.Fatalf("metadata refresh changed warm result: %v", unchanged)
	}
	if queries > 2 {
		perfbudget.Exceeded(t, "section after a metadata refresh used %d queries, want at most 2", queries)
	}

	// The finished page is shown on, and the next one built has the new film.
	newKey := publish(movie(5))
	shown, queries := read("")
	if queries > 2 {
		perfbudget.Exceeded(t, "admission rebuilt on the request: %d queries, want at most 2", queries)
	}
	if !slices.Equal(shown, warm) {
		t.Fatalf("section after an admission = %v, want %v", shown, warm)
	}
	admitted, _ := read("&fixtureCold=1")
	if !slices.Contains(admitted, newKey.String()) || len(admitted) != 5 {
		t.Fatalf("new section = %v, expected title %s", admitted, newKey)
	}
	if _, err := a.db.ExecContext(ctx, "UPDATE availability_gate SET closed=1 WHERE policy=? AND rating_key=?", gate.GatePolicy, newKey); err != nil {
		t.Fatal(err)
	}
	revoked, _ := read("&fixtureCold=1")
	if slices.Contains(revoked, newKey.String()) || len(revoked) != 4 {
		t.Fatalf("first section response after revocation = %v, revoked title %s", revoked, newKey)
	}
}
