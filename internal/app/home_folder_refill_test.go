package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/plextv"
)

func folderFilm(id int64) core.Title {
	return core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, IDs: core.IDs{TMDB: id}, Title: fmt.Sprintf("Film %d", id),
		Year: 2000, Released: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), PosterPath: "/poster.jpg"}
}

// storeFolderShow stores a show with one aired episode and returns both.
func storeFolderShow(t *testing.T, a *App, id int64) (core.Title, core.RatingKey) {
	t.Helper()
	show := folderFilm(id)
	show.Key, show.Type, show.Title, show.ChildCount, show.LeafCount = core.ShowKey(id), core.TypeShow, fmt.Sprintf("Show %d", id), 1, 1
	season := core.Title{Key: core.SeasonKey(id, 1), ShowKey: show.Key, Type: core.TypeSeason, Season: 1, ChildCount: 1, Released: show.Released}
	episode := core.Title{Key: core.EpisodeKey(id, 1, 1), ShowKey: show.Key, Type: core.TypeEpisode, Season: 1, Episode: 1, Released: show.Released}
	if err := a.catalog.UpsertDetailedTitles(t.Context(), []core.Title{show}); err != nil {
		t.Fatal(err)
	}
	for _, child := range []core.Title{season, episode} {
		if err := a.catalog.UpsertTitle(t.Context(), child, false); err != nil {
			t.Fatal(err)
		}
	}
	return show, episode.Key
}

func watchFolderTitles(t *testing.T, a *App, viewer int64, keys ...core.RatingKey) {
	t.Helper()
	for _, key := range keys {
		if err := a.state.Scrobble(t.Context(), viewer, key); err != nil {
			t.Fatal(err)
		}
	}
	for deadline := time.Now().Add(10 * time.Second); len(a.state.PendingKeys(viewer)) != 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("watch writes were not stored")
		}
	}
}

// A placed collection that is not one of the Home quality templates keeps its
// folder in a Jellyfin client while unwatched titles remain, whichever titles
// the viewer has finished.
func TestMountedHideWatchedFolderRefillsPastItsPreview(t *testing.T) {
	a := setupTestAppConfigured(t, true, Options{}, func(cfg *config.Config) { cfg.Catalog.TMDBDisabled = true })
	ctx := t.Context()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var films, mixed []core.Title
	for id := int64(1); id <= 100; id++ {
		films = append(films, folderFilm(id))
	}
	if err := a.catalog.UpsertDetailedTitles(ctx, films); err != nil {
		t.Fatal(err)
	}
	mixed = slices.Clone(films[:60])
	for id := int64(201); id <= 230; id++ {
		show, _ := storeFolderShow(t, a, id)
		mixed = append(mixed, show)
	}
	page := core.RowPage{Key: core.PageHome, ListOrder: true}
	for n, spec := range []core.CollectionSpec{{Name: "Films", MediaType: "movie"}, {Name: "Both", MediaType: "mixed"}} {
		var keys []string
		for _, title := range [][]core.Title{films, mixed}[n] {
			keys = append(keys, title.Key.String())
		}
		spec.Sources, spec.Sort, spec.Limit = []core.CollectionSource{{Kind: "titles", Keys: keys}}, "source", len(keys)
		saved, err := a.collections.CreateSpec(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		page.Rows = append(page.Rows, core.Row{
			ID: fmt.Sprintf("rfolders%d", n+1), Name: spec.Name, Source: core.RowSource{Kind: "collection", Params: map[string]string{"collection": saved.ID}},
			Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: n + 1, Audience: core.Audience{Mode: core.AudienceEveryone}},
			Look:      core.RowLook{HideWatched: true},
		})
	}
	if _, err := a.personalize.SavePage(ctx, page); err != nil {
		t.Fatal(err)
	}
	var watched []core.RatingKey
	for _, title := range films[:24] {
		watched = append(watched, title.Key)
	}
	watchFolderTitles(t, a, owner.ID, watched...)

	inst, ok := a.frontends.registry.Instance("jellyfin")
	if !ok {
		if inst, err = a.frontends.registry.Mount(ctx, "jellyfin"); err != nil {
			t.Fatal(err)
		}
	}
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	token, err := grants.Issue(ctx, owner.ID, nil, "jellyfin", core.Device{ID: "folders"})
	if err != nil {
		t.Fatal(err)
	}
	read := func(path string, out any) {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("Authorization", fmt.Sprintf(`MediaBrowser Token=%q, Client="Jellyfin Web", Device="Test", DeviceId="folders", Version="1"`, token))
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), out) != nil {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
	}
	type item struct {
		ID, Name   string
		ChildCount int
	}
	type list struct {
		Items            []item
		TotalRecordCount int
	}
	names := func(items []item) []string {
		out := make([]string, len(items))
		for n := range items {
			out[n] = items[n].Name
		}
		return out
	}
	want := func(titles []core.Title) []string {
		out := make([]string, len(titles))
		for n := range titles {
			out[n] = titles[n].Title
		}
		return out
	}
	var views list
	read("/UserViews", &views)
	for name, test := range map[string]struct{ left, latest []core.Title }{
		"Films": {films[24:], films[24:48]},
		"Both":  {mixed[24:], slices.Concat(mixed[24:48], mixed[60:84])},
	} {
		at := slices.IndexFunc(views.Items, func(view item) bool { return view.Name == name })
		if at < 0 {
			t.Fatalf("%s is not listed: %+v", name, views.Items)
		}
		folder := views.Items[at]
		if folder.ChildCount != len(test.left) {
			t.Errorf("%s counts %d, want %d", name, folder.ChildCount, len(test.left))
		}
		var latest []item
		read("/Items/Latest?Limit=100&ParentId="+folder.ID, &latest)
		if got := names(latest); !slices.Equal(got, want(test.latest)) {
			t.Errorf("%s Latest = %v", name, got)
		}
		var all list
		read("/Items?Limit=200&ParentId="+folder.ID, &all)
		if got := names(all.Items); all.TotalRecordCount != len(test.left) || !slices.Equal(got, want(test.left)) {
			t.Errorf("%s folder has %d titles: %v", name, all.TotalRecordCount, got)
		}
	}
}
