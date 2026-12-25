package plex

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/discovery"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/braedonsaunders/ether/internal/overlays"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/personalize"
	"github.com/braedonsaunders/ether/internal/watchlist"
)

func TestRestrictedPlexWebSectionHubsTraceStages(t *testing.T) {
	const privateText = "private-dependency-detail"
	const token = "restricted-section-token"
	viewer := core.User{ID: 3, Username: "restricted", AllowedLibraries: []core.LibraryID{core.LibraryMovies}}
	for _, tt := range []struct {
		name     string
		readErr  error
		status   int
		phase    string
		previous []string
	}{
		{
			name: "cold response", status: http.StatusOK, phase: "section_hubs_response",
			previous: []string{"section_hubs_revision", "section_hubs_cache_validation", "section_hubs_scope",
				"section_hubs_continue_watching", "section_hubs_recently_added", "section_hubs_playlists",
				"section_recommendations", "section_hubs_discovery", "section_hubs_candidate_facts",
				"section_hubs_shelf_preparation", "section_hubs_shelf_render", "section_hubs_layout", "section_hubs_finalize"},
		},
		{
			name: "revision read failed", readErr: fmt.Errorf("%s: %w", privateText, context.DeadlineExceeded),
			status: http.StatusServiceUnavailable, phase: "section_hubs_revision_failed",
			previous: []string{"section_hubs_revision"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(func(d *testServerDeps) {
				setDepsAuth(d, &fakeAuth{users: map[string]core.User{token: viewer}})
				d.HomeCache = &testHomeCache{Revision: func(context.Context, *frontend.User) (frontend.HomeRevision, error) {
					return frontend.HomeRevision{Viewer: "stable"}, tt.readErr
				}}
			})
			defer f.srv.Close()
			ctx, timing := perftrace.WithCatalogueTiming(t.Context())
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/hubs/sections/1?count=12&includeMeta=1&excludeFields=summary&includeLibraryPlaylists=1", nil)
			req.RemoteAddr = "192.168.1.50:51000"
			req.Header.Set("X-Plex-Token", token)
			req.Header.Set("X-Plex-Client-Identifier", "client-1")
			req.Header.Set("X-Plex-Product", "Plex Web")
			req.Header.Set("X-Plex-Platform", "Chrome")
			req.Header.Set("Accept", "application/json")
			rec := httptest.NewRecorder()
			f.srv.ServeHTTP(rec, req)

			if rec.Code != tt.status {
				t.Fatalf("status = %d, want %d", rec.Code, tt.status)
			}
			if tt.readErr != nil && (rec.Header().Get("Retry-After") != notAvailableRetryAfter || rec.Header().Get("X-Ether-Home-Partial") != "") {
				t.Errorf("failure response headers = %v", rec.Header())
			}
			phase, phases := timing.Snapshot()
			if phase != tt.phase {
				t.Errorf("final phase = %q, want %q", phase, tt.phase)
			}
			for _, want := range tt.previous {
				if _, ok := phases[want]; !ok {
					t.Errorf("phase timings are missing %q: %v", want, phases)
				}
			}
			for name := range phases {
				if strings.Contains(name, privateText) || strings.Contains(name, token) {
					t.Errorf("phase contains dependency or request data: %q", name)
				}
			}
			if strings.Contains(rec.Body.String(), privateText) {
				t.Error("response contains dependency error text")
			}
		})
	}
}

type pendingMovieSectionRecommender struct {
	*fakeRecommender
	builds atomic.Int64
}

func (r *pendingMovieSectionRecommender) SectionHubs(ctx context.Context, viewer *core.User, media core.MediaType, count int) ([]core.Hub, error) {
	if r.builds.Add(1) == 1 {
		frontend.ReportHomeWorkPending(ctx)
		return nil, nil
	}
	return r.fakeRecommender.SectionHubs(ctx, viewer, media, count)
}

func TestRestrictedPlexWebMovieSectionRebuildsAfterPendingWork(t *testing.T) {
	const token = "restricted-movies-token"
	const path = "/hubs/sections/1?count=12&includeMeta=1&excludeFields=summary&includeLibraryPlaylists=1"
	viewer := core.User{ID: 3, Username: "restricted", AllowedLibraries: []core.LibraryID{core.LibraryMovies}}
	blocked := alien
	blocked.Adult = true
	recommender := &pendingMovieSectionRecommender{fakeRecommender: &fakeRecommender{
		section: map[core.MediaType][]core.Hub{
			core.TypeMovie: {{ID: "movie.toprated", Title: "Top Rated", Type: core.TypeMovie, Items: []core.Title{blocked, fightClub}}},
		},
	}}
	f := newFixture(func(d *testServerDeps) {
		setDepsAuth(d, &fakeAuth{users: map[string]core.User{token: viewer}})
		d.Recommender = recommender
		d.HomeCache = &testHomeCache{Revision: func(context.Context, *frontend.User) (frontend.HomeRevision, error) {
			return frontend.HomeRevision{Viewer: "stable", ScopedSectionHubs: true}, nil
		}}
	})
	defer f.srv.Close()
	f.catalog.titles[blocked.Key] = blocked
	if _, err := f.pls.Create(t.Context(), viewer.ID, "Movie night", []core.RatingKey{fightClub.Key}); err != nil {
		t.Fatal(err)
	}

	read := func(wantPartial string, wantBuilds int64, wantIDs []string) string {
		t.Helper()
		res := f.get(t, path, "Accept", "application/json", "X-Plex-Token", token, "X-Plex-Product", "Plex Web", "X-Plex-Platform", "Chrome")
		if res.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", res.Code, http.StatusOK)
		}
		if got := res.Header().Get("X-Ether-Home-Partial"); got != wantPartial || wantPartial == "1" && res.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("partial = %q, cache control = %q, want partial %q", got, res.Header().Get("Cache-Control"), wantPartial)
		}
		if got := recommender.builds.Load(); got != wantBuilds {
			t.Fatalf("section builds = %d, want %d", got, wantBuilds)
		}
		var body struct{ MediaContainer model.MediaContainer }
		if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		mc := body.MediaContainer
		if len(mc.Hub) != len(wantIDs) || mc.Size != len(wantIDs) {
			t.Fatalf("section has %d hubs and size %d, want %v", len(mc.Hub), mc.Size, wantIDs)
		}
		for i, hub := range mc.Hub {
			if hub.HubIdentifier != wantIDs[i] || len(hub.Metadata) != 1 {
				t.Fatalf("hub %d = %q with %d cards, want %q with one card", i, hub.HubIdentifier, len(hub.Metadata), wantIDs[i])
			}
			if item := hub.Metadata[0]; hub.Type == "movie" && (item.RatingKey != fightClub.Key.String() || item.Summary != "") {
				t.Errorf("movie card in %s has key %q and summary %q", hub.HubIdentifier, item.RatingKey, item.Summary)
			}
		}
		return res.Body.String()
	}

	partial := []string{"movie.recentlyadded.1", "recent.library.playlists.1"}
	read("1", 1, partial)
	read("1", 1, partial)
	frontend.HomeWorkSettled()
	complete := append(partial, "movie.toprated")
	first := read("", 2, complete)
	if warm := read("", 2, complete); warm != first {
		t.Fatal("warm Movies response differs from the completed response")
	}
}

func saveAutomaticMoviesPage(t *testing.T, engine *personalize.Engine, extra ...string) {
	t.Helper()
	page, _ := engine.Page(t.Context(), core.LibraryPage(1, "recommended"))
	for _, kind := range extra {
		page.Rows = append(page.Rows, core.Row{Source: core.RowSource{Kind: kind}, Placement: core.RowPlacement{Mode: core.PlacementAuto}})
	}
	if _, err := engine.SavePage(t.Context(), page); err != nil {
		t.Fatal(err)
	}
}

func TestSectionHubsMatchPlannedDrawableRows(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	engine, err := personalize.New(personalize.Options{
		DB: discoveryDB(t), Catalog: f.catalog, RefreshEvery: -1, Ready: make(chan struct{}),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	saveAutomaticMoviesPage(t, engine)

	future := fightClub
	future.Key = core.MovieKey(5000)
	future.Released = fixedNow.AddDate(1, 0, 0)
	var hubs []core.Hub
	for n := range 6 {
		hubs = append(hubs, core.Hub{ID: fmt.Sprintf("movie.era.unavailable.%d", n), Type: core.TypeMovie, Items: []core.Title{future}})
	}
	drawable := []core.NeutralHomeRow{{ID: "movie.recentlyadded.1", Type: core.TypeMovie, ItemCount: 2}}
	for n := range 16 {
		id := fmt.Sprintf("movie.era.%d", 1900+n)
		hubs = append(hubs, core.Hub{ID: id, Type: core.TypeMovie, Items: []core.Title{fightClub}})
		drawable = append(drawable, core.NeutralHomeRow{ID: id, Type: core.TypeMovie, ItemCount: 1})
	}
	f.srv.setRecommender(struct {
		*fakeRecommender
		core.NeutralHomeLayoutSource
	}{&fakeRecommender{section: map[core.MediaType][]core.Hub{core.TypeMovie: hubs}}, engine})

	situation := core.HomeSituation{Now: fixedNow, Device: "web", LibraryID: 1}
	planned, err := engine.FinalizeNeutralHome(context.Background(), &ownerUser, situation, "library:1", drawable)
	if err != nil {
		t.Fatal(err)
	}
	want := make([]string, 0, len(planned))
	for _, row := range planned {
		want = append(want, row.ID)
	}
	if len(want) != len(drawable) {
		t.Fatalf("fixture's library plan returned %d rows, want all %d drawable rows", len(want), len(drawable))
	}
	for _, count := range []int{12, 20} {
		path := fmt.Sprintf("/hubs/sections/1?count=%d&excludeContinueWatching=1", count)
		rec := f.get(t, path, "Accept", "application/json", "X-Plex-Product", "Plex Web", "X-Plex-Platform", "Chrome")
		if got := hubIDs(t, rec.Body.Bytes()); rec.Code != 200 || !slices.Equal(got, want) {
			t.Fatalf("count=%d: status %d, section hubs %v, want %v", count, rec.Code, got, want)
		}
	}
}

type cardWindowSectionRecommender struct {
	*fakeRecommender
	counts []int
}

func (r *cardWindowSectionRecommender) SectionCandidatesFor(_ context.Context, _ *core.User, typ core.MediaType, _ core.HubContext, count int) ([]core.Hub, error) {
	r.counts = append(r.counts, count)
	rows := []core.Hub{
		{ID: "movie.trending", Title: "Trending Now", Type: core.TypeMovie, Items: []core.Title{fightClub}},
		{ID: "movie.top10", Title: "Top 10 for You", Type: core.TypeMovie, Items: []core.Title{alien}},
		{ID: "movie.newthisweek", Title: "New & Noteworthy", Type: core.TypeMovie, Items: []core.Title{fightClub}},
	}
	if typ != core.TypeMovie {
		return nil, nil
	}
	if count > 12 {
		return []core.Hub{{ID: "movie.world", Title: "World Cinema for You", Type: core.TypeMovie, Items: []core.Title{fightClub}}}, nil
	}
	return rows, nil
}

func TestSectionHubsUseTheVisibleCardWindow(t *testing.T) {
	rec := &cardWindowSectionRecommender{fakeRecommender: &fakeRecommender{}}
	f := newFixture()
	defer f.srv.Close()
	f.srv.setRecommender(rec)

	read := func(path string) []string {
		t.Helper()
		res := f.get(t, path, "Accept", "application/json", "X-Plex-Product", "Plex Web", "X-Plex-Platform", "Chrome")
		if res.Code != 200 {
			t.Fatalf("%s: status %d: %s", path, res.Code, res.Body.String())
		}
		var body struct {
			MediaContainer struct {
				Hub []model.Hub
			}
		}
		if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		var titles []string
		for _, hub := range body.MediaContainer.Hub {
			switch hub.Title {
			case "Trending Now", "Top 10 for You", "New & Noteworthy":
				titles = append(titles, hub.Title)
			}
		}
		return titles
	}

	want := []string{"Trending Now", "Top 10 for You", "New & Noteworthy"}
	for _, path := range []string{
		"/hubs/sections/1?count=12&excludeContinueWatching=1",
		"/hubs/sections/1?count=12&excludeContinueWatching=1",
		"/hubs/promoted?contentDirectoryID=1&pinnedContentDirectoryID=1&count=12&excludeContinueWatching=1",
		"/hubs/promoted?contentDirectoryID=1&pinnedContentDirectoryID=1&count=12&excludeContinueWatching=1",
	} {
		if got := read(path); !slices.Equal(got, want) {
			t.Errorf("%s rows = %v, want %v", path, got, want)
		}
	}
	for _, count := range rec.counts {
		if count != 12 {
			t.Errorf("section recommender count = %d, want visible card window 12", count)
		}
	}
}

// A warm response for the reporter's exact Plex Web URL must be retired
// when the installed recommendation model changes, even if the viewer and
// Designer layout have not changed. It is shown once more while the new one
// is built.
func TestPlexWebSectionHubsFollowRecommendationRevision(t *testing.T) {
	var revision atomic.Uint64
	revision.Store(1)
	oldIDs := []string{"movie.hiddengems", "movie.world.all", "movie.occasion.family-night", "movie.occasion.under-100",
		"movie.era.2010", "movie.toprated.genre.comedy", "movie.toprated.genre.fantasy", "discovery.rediscover"}
	oldRows := make([]core.Hub, 0, len(oldIDs))
	for _, id := range oldIDs {
		oldRows = append(oldRows, core.Hub{ID: id, Title: id, Type: core.TypeMovie, Items: []core.Title{fightClub}})
	}
	db := discoveryDB(t)
	f := newFixture(func(d *testServerDeps) {
		engine, err := personalize.New(personalize.Options{DB: db, Catalog: d.Catalog, RefreshEvery: -1, Ready: make(chan struct{})})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(engine.Close)
		saveAutomaticMoviesPage(t, engine, personalize.KindWorld, personalize.KindStudio, personalize.KindDifferent)
		d.Recommender = &versionedSectionRecommender{
			fakeRecommender: &fakeRecommender{}, NeutralHomeLayoutSource: engine, revision: &revision, oldRows: oldRows,
		}
		d.HomeCache = &testHomeCache{Revision: func(context.Context, *core.User) (frontend.HomeRevision, error) {
			return frontend.HomeRevision{Viewer: "stable"}, nil
		}}
	})
	defer f.srv.Close()
	recommender := f.srv.recommender().(*versionedSectionRecommender)
	const exact = "/hubs/sections/1?count=12&excludeContinueWatching=1&excludeFields=summary&includeLibraryPlaylists=1&includeMeta=1&includeRecentChannels=1&includeStations=1&contentDirectoryID=1&pinnedContentDirectoryID=1,2"
	read := func(path string) []string {
		t.Helper()
		rec := f.get(t, path, "Accept", "application/json", "X-Plex-Product", "Plex Web", "X-Plex-Platform", "Chrome")
		if rec.Code != 200 {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		return hubIDs(t, rec.Body.Bytes())
	}
	old := read(exact)
	if len(old) != 8 || !slices.Contains(old, "movie.hiddengems") || slices.Contains(old, "movie.top10") {
		t.Fatalf("initial rows %v", old)
	}
	if got := read(exact); !slices.Equal(got, old) || recommender.builds.Load() != 1 {
		t.Fatalf("exact request missed the warm cache: %v", got)
	}
	revision.Store(2)
	ageHome(f.srv, homeRefreshAfter)
	// The finished rows are shown at once, and the new ones are built behind them.
	if got := read(exact); !slices.Equal(got, old) {
		t.Fatalf("the finished rows were not shown: %v", got)
	}
	homeQuiet(f.srv)
	refreshed := read(exact)
	if len(refreshed) != 14 || refreshed[0] != "movie.trending" || !slices.Contains(refreshed, "movie.top10") {
		t.Fatalf("same URL kept the old rows: %v", refreshed)
	}
	for _, path := range []string{exact, exact + "&sort=x", strings.Replace(exact, "count=12&", "", 1)} {
		if got := read(path); !slices.Equal(got, refreshed) {
			t.Errorf("%s rows = %v, want %v", path, got, refreshed)
		}
	}
	if got := read(strings.Replace(exact, "count=12", "count=20", 1)); !slices.Equal(got, refreshed) {
		t.Errorf("wider request rows = %v, want the same rows %v", got, refreshed)
	}
}

type versionedSectionRecommender struct {
	*fakeRecommender
	core.NeutralHomeLayoutSource
	revision *atomic.Uint64
	builds   atomic.Int64
	oldRows  []core.Hub
}

func (r *versionedSectionRecommender) RecommendationRevision(int64) uint64 {
	return r.revision.Load()
}

func (r *versionedSectionRecommender) SectionCandidatesFor(context.Context, *core.User, core.MediaType, core.HubContext, int) ([]core.Hub, error) {
	r.builds.Add(1)
	if r.revision.Load() == 1 {
		return r.oldRows, nil
	}
	return append([]core.Hub{
		{ID: "movie.trending", Title: "Trending Now", Type: core.TypeMovie, Items: []core.Title{fightClub}},
		{ID: "movie.crowd", Title: "Popular With Fans", Type: core.TypeMovie, Items: []core.Title{alien}},
		{ID: "movie.top10", Title: "Top 10 for You", Type: core.TypeMovie, Items: []core.Title{alien}},
		{ID: "movie.person.4500", Title: "John Debney", Type: core.TypeMovie, Items: []core.Title{fightClub}},
		{ID: "movie.studio.pixar", Title: "Pixar", Type: core.TypeMovie, Items: []core.Title{alien}},
		{ID: "movie.different", Title: "Try Something Different", Type: core.TypeMovie, Items: []core.Title{fightClub}},
	}, r.oldRows...), nil
}

// A library section keeps Plex's conventions (Continue Watching, then
// Recently Added) above the section's own recommended rows, whose hub ids
// keep the movie.<kind> / tv.<kind> scheme, and mixed discovery rows show
// there with only that section's titles.
func TestSectionHubsOrderAndMixedRows(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	ctx := context.Background()
	db := discoveryDB(t)
	wl := watchlist.New(db, watchlist.Options{Catalog: f.catalog, Rows: func(context.Context, *core.User) []core.Row {
		return []core.Row{{ID: "rfamilypicks", Name: "Family picks"}}
	}})
	if err := wl.SaveSettings(ctx, watchlist.Settings{Enabled: true, CheckHours: 6}); err != nil {
		t.Fatal(err)
	}
	owner := &core.User{ID: 1, IsOwner: true}
	for _, k := range []core.RatingKey{fightClub.Key, bbE1.Key} { // released titles only
		if err := wl.Remind(ctx, owner, k); err != nil {
			t.Fatal(err)
		}
	}
	f.state.set(ownerUser.ID, core.WatchStatus{Key: fightClub.Key, ViewOffset: time.Minute, LastViewedAt: fixedNow})
	f.state.set(ownerUser.ID, core.WatchStatus{Key: bbE1.Key, ViewOffset: time.Minute, LastViewedAt: fixedNow})
	f.srv.setDiscovery((&discovery.Features{Watchlist: wl, Overlays: overlays.New(db, overlays.Options{})}).Frontend())
	f.srv.setRecommender(&fakeRecommender{section: map[core.MediaType][]core.Hub{
		core.TypeMovie: {
			{ID: "movie.cluster.thriller.heist", Title: "Heist Thrillers", Type: core.TypeMovie, Context: "hub.movie.cluster", Items: []core.Title{fightClub}},
			{ID: "movie.era.1970", Title: "Best of the '70s for You", Type: core.TypeMovie, Context: "hub.movie.era", Items: []core.Title{alien}},
		},
		core.TypeShow: {
			{ID: "tv.newseasons", Title: "New Seasons of Your Shows", Type: core.TypeShow, Context: "hub.tv.newseasons", Items: []core.Title{breakingBad}},
		},
	}})
	hubsOf := func(path string) []model.Hub {
		t.Helper()
		rec := f.request(t, "GET", path, map[string]string{"Accept": "application/json"})
		var body struct{ MediaContainer model.MediaContainer }
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: %v %s", path, err, rec.Body.String())
		}
		return body.MediaContainer.Hub
	}
	ids := func(hs []model.Hub) []string {
		var out []string
		for _, h := range hs {
			out = append(out, h.HubIdentifier)
		}
		return out
	}

	movies := hubsOf("/hubs/sections/1")
	want := []string{"movie.inprogress.1", "movie.recentlyadded.1", "movie.cluster.thriller.heist", "movie.era.1970", "watchlist.rfamilypicks"}
	if got := ids(movies); len(got) != len(want) {
		t.Fatalf("movies hubs = %v, want %v", got, want)
	} else {
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("movies hubs = %v, want %v", got, want)
			}
		}
	}
	wlRow := movies[4]
	if wlRow.Type != "movie" || len(wlRow.Metadata) != 1 || wlRow.Metadata[0].RatingKey != fightClub.Key.String() {
		t.Fatalf("watchlist row on Movies should hold only films: type %q, %d items", wlRow.Type, len(wlRow.Metadata))
	}
	if movies[2].Context != "hub.movie.cluster" {
		t.Fatalf("lens context = %q", movies[2].Context)
	}
	// The row's "More" fetch is the section's copy too.
	rec := f.request(t, "GET", wlRow.Key, map[string]string{"Accept": "application/json"})
	var more struct{ MediaContainer model.MediaContainer }
	if err := json.Unmarshal(rec.Body.Bytes(), &more); err != nil || len(more.MediaContainer.Metadata) != 1 || more.MediaContainer.Metadata[0].RatingKey != fightClub.Key.String() {
		t.Fatalf("section watchlist fetch %s: %s", wlRow.Key, rec.Body.String())
	}

	shows := hubsOf("/hubs/sections/2")
	got := ids(shows)
	if len(got) < 4 || got[0] != "tv.inprogress.2" || got[1] != "tv.recentlyadded.2" || got[2] != "tv.newseasons" || got[3] != "watchlist.rfamilypicks" {
		t.Fatalf("shows hubs = %v", got)
	}
	if len(shows[3].Metadata) != 1 || shows[3].Metadata[0].RatingKey != bbE1.Key.String() {
		t.Fatalf("watchlist row on TV Shows should hold only series: %d items", len(shows[3].Metadata))
	}
	// The Home keeps the mixed row whole.
	for _, h := range hubsOf("/hubs") {
		if h.HubIdentifier == "watchlist.rfamilypicks" && (h.Title != "Family picks" || len(h.Metadata) != 2) {
			t.Fatalf("Home watchlist row has %d items", len(h.Metadata))
		}
	}
}

func TestSectionViewKeepsRecapsOnHome(t *testing.T) {
	recap := core.Hub{ID: "discovery.review.2025", Context: "hub.home.yearinreview", Items: []core.Title{fightClub, breakingBad}}
	if _, ok := core.SectionView(recap, core.TypeMovie); ok {
		t.Fatal("Year in Review on a section")
	}
	mixed := core.Hub{ID: "discovery.rediscover", Items: []core.Title{fightClub, bbE1, breakingBad}}
	v, ok := core.SectionView(mixed, core.TypeShow)
	if !ok || v.Type != core.TypeShow || len(v.Items) != 2 {
		t.Fatalf("show view = %+v %v", v, ok)
	}
	if _, ok := core.SectionView(core.Hub{Items: []core.Title{breakingBad}}, core.TypeMovie); ok {
		t.Fatal("empty section view kept")
	}
	if _, ok := core.SectionView(core.Hub{Type: core.TypeMovie, Items: []core.Title{fightClub}}, core.TypeMovie); !ok {
		t.Fatal("typed hub dropped")
	}
}
