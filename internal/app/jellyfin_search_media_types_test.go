package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/store"
)

// The Videos row of a Jellyfin client's search does not repeat the series its
// Series row already lists.
func TestJellyfinSearchMediaTypes(t *testing.T) {
	ctx := t.Context()
	a := setupTestAppOwnerWith(t, Options{
		fixtureDisableAvailability: true, fixtureDisablePluginScheduler: true,
		fixtureDisablePluginWriteChunkBudget: true,
	})
	a.catalog.SetTMDB(searchDown{})
	if store.DialectOf(a.db) == store.Postgres {
		a.catalog.RunPostgresStoredLexicon(ctx)
	}
	if err := store.FinishOnlineUpgrade(ctx, a.db); err != nil {
		t.Fatal(err)
	}
	installHomeVideoSearchKinds(t, a) // holds the clip "Marble corridor"
	released := time.Unix(1_600_000_000, 0)
	for _, title := range []core.Title{
		{Key: core.MovieKey(71234), Type: core.TypeMovie, Title: "Marble Film", Released: released, HomeReleased: released},
		{Key: core.ShowKey(71235), Type: core.TypeShow, Title: "Marble Series", Released: released},
	} {
		if err := a.catalog.UpsertDetailedTitle(ctx, title); err != nil {
			t.Fatal(err)
		}
	}
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	token, err := grants.Issue(ctx, owner.ID, nil, "jellyfin", core.Device{ID: "media-types"})
	if err != nil {
		t.Fatal(err)
	}
	jellyfin, err := a.frontends.registry.Mount(ctx, "jellyfin")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.frontends.registry.Unmount(ctx, "jellyfin") })
	for _, tc := range []struct {
		filter string
		want   []string
	}{
		{"", []string{"Marble Film", "Marble Series", "Marble corridor"}},
		{"&includeItemTypes=Series", []string{"Marble Series"}},
		{"&mediaTypes=Video", []string{"Marble Film", "Marble corridor"}},
		// The Videos row. A plugin clip is stored as a movie, so excluding
		// Movie leaves it out here too, with or without mediaTypes.
		{"&mediaTypes=Video&excludeItemTypes=Movie,Episode,TvChannel", nil},
	} {
		r := httptest.NewRequest(http.MethodGet, "/Items?recursive=true&limit=25&searchTerm=marble"+tc.filter, nil)
		r.Header.Set("X-Emby-Token", token)
		w := httptest.NewRecorder()
		jellyfin.Handler().ServeHTTP(w, r)
		var body struct{ Items []struct{ Name string } }
		if err := json.Unmarshal(w.Body.Bytes(), &body); w.Code != http.StatusOK || err != nil {
			t.Fatalf("%q: HTTP %d %v: %s", tc.filter, w.Code, err, w.Body)
		}
		var names []string
		for _, item := range body.Items {
			names = append(names, item.Name)
		}
		slices.Sort(names)
		if !slices.Equal(names, tc.want) {
			t.Errorf("%q: %q, want %q", tc.filter, names, tc.want)
		}
	}
}
