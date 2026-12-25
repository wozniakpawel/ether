package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

type countingTMDB struct {
	searchDown
	reads *atomic.Int32
}

func (c countingTMDB) MovieDetails(_ context.Context, id int64) (*tmdb.MovieDetails, error) {
	c.reads.Add(1)
	return &tmdb.MovieDetails{Movie: tmdb.Movie{ID: id, Title: fmt.Sprintf("Film %d", id), ReleaseDate: "2020-01-02"}, Runtime: 90, ReleaseDates: &tmdb.ReleaseDates{}}, nil
}

// A connected Radarr is asked every hour what it has, whether or not Ether can
// reach its files and whether or not a library lists it, so a title page says
// Missing for an hour at most. That question brings in no titles. One that is
// off is left alone, and one that doesn't answer waits for the next hour.
func TestConnectedRadarrIsReadEveryHour(t *testing.T) {
	ctx := context.Background()
	var reads, offReads, deadReads, details atomic.Int32
	var hasFile atomic.Bool
	const kept, removed, added = 9101, 9104, 9108
	film := func(id int, tmdbID int64, has bool) map[string]any {
		return map[string]any{"id": id, "tmdbId": tmdbID, "title": "Film", "monitored": true, "hasFile": has, "path": "/movies/x"}
	}
	arr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		out := []any{}
		switch r.URL.Path {
		case "/dead/api/v3/movie":
			deadReads.Add(1)
			w.WriteHeader(http.StatusBadGateway)
			return
		case "/off/api/v3/movie":
			offReads.Add(1)
		case "/on/api/v3/movie":
			reads.Add(1)
			out = append(out, film(1, kept, hasFile.Load()))
			if hasFile.Load() { // the owner also added a film and removed one
				out = append(out, film(3, added, true))
			} else {
				out = append(out, film(2, removed, false))
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(arr.Close)
	var rows []config.ArrIntegration
	for _, id := range []string{"dead", "off", "on"} {
		row := config.ArrIntegration{ID: id, Kind: "radarr", Name: id, URL: arr.URL + "/" + id, APIKey: "k", Mode: "readonly", Disabled: id == "off"}
		if err := row.Normalize(); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, row)
	}
	a := setupTestAppConfigured(t, true, Options{}, func(c *config.Config) { c.ArrIntegrations = rows })
	a.catalog.SetTMDB(countingTMDB{reads: &details})
	source := core.CatalogueSourceStorageKey(core.ArrCatalogueSourcePrefix + "on")
	has := func(id int64) string {
		t.Helper()
		item, err := a.storedArrItem(ctx, rows[2], core.MovieKey(id))
		switch {
		case err != nil:
			return "unknown"
		case item.HasFile:
			return "downloaded"
		}
		return "missing"
	}
	count := func(query string) (n int) {
		t.Helper()
		if err := a.db.QueryRowContext(ctx, query).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	synced := func() bool {
		return count(fmt.Sprintf(`SELECT COALESCE(MAX(refreshed),0) FROM libraries_catalogue_state WHERE source_id='%s'`, source)) > 0
	}
	// Saving the connection asks for the sync. A slow machine may need more than
	// the time that one sync has; the reads count from the end of it.
	for !synced() || has(kept) != "missing" || has(removed) != "missing" {
		if err := a.queueCatalogueSync(ctx, core.ArrCatalogueSourcePrefix+"on"); err != nil {
			t.Fatal(err)
		}
		a.refreshDueCatalogueSources(ctx)
	}
	connected := reads.Load()
	titles, members, asked := count(`SELECT COUNT(*) FROM catalog_titles`), count(`SELECT COUNT(*) FROM libraries_catalogue_members`), details.Load()

	hasFile.Store(true)
	for range 3 { // the round runs every minute
		a.refreshDueCatalogueSources(ctx)
	}
	if n := reads.Load() - connected; n != 0 {
		t.Errorf("Radarr was read %d times within the hour", n)
	}
	if _, err := a.db.ExecContext(ctx, `UPDATE libraries_catalogue_state SET refreshed=refreshed-3700 WHERE source_id=?`, source); err != nil {
		t.Fatal(err)
	}
	a.refreshCatalogueSources(ctx, true) // beside the copy from before an upgrade
	if n := reads.Load() - connected; n != 0 {
		t.Errorf("Radarr was read although nobody asked")
	}
	for range 3 {
		a.refreshDueCatalogueSources(ctx)
	}
	if n := reads.Load() - connected; n != 1 || has(kept) != "downloaded" || has(removed) != "unknown" {
		t.Errorf("an hour later Radarr was read %d times: %s, the removed film %s", n, has(kept), has(removed))
	}
	if n := count(`SELECT COUNT(*) FROM catalog_titles`); n != titles || has(added) != "unknown" {
		t.Errorf("the question brought in %d titles", n-titles)
	}
	if n := count(`SELECT COUNT(*) FROM libraries_catalogue_members`); n != members {
		t.Errorf("the question changed a library by %d titles", n-members)
	}
	if n := details.Load(); n != asked {
		t.Errorf("the question read the details of %d films", n-asked)
	}

	// A restart asks again at once and writes nothing when nothing changed.
	a.arrStatesTried = nil
	if _, err := a.db.ExecContext(ctx, `CREATE TRIGGER deny_states BEFORE INSERT ON arr_titles BEGIN SELECT RAISE(ABORT,'written'); END`); err != nil {
		t.Fatal(err)
	}
	a.refreshDueCatalogueSources(ctx)
	if n := reads.Load() - connected; n != 2 || has(kept) != "downloaded" {
		t.Errorf("after a restart Radarr was read %d times: %s", n, has(kept))
	}
	items, err := collections.ReadArrCatalogue(ctx, rows[2])
	if err != nil {
		t.Fatal(err)
	}
	if err := a.saveArrStates(ctx, source, rows[2], items); err != nil {
		t.Errorf("an answer without news: %v", err)
	}
	if _, err := a.db.ExecContext(ctx, `DROP TRIGGER deny_states`); err != nil {
		t.Fatal(err)
	}
	deadReads.Add(-1) // its second read is the restart's

	// The question is no sync: a library that takes the connection as its
	// source gets its titles with the next round.
	w := httptest.NewRecorder()
	(&librariesConsole{app: a}).handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/",
		strings.NewReader(fmt.Sprintf(`{"name":"Radarr","mediaType":"movie","sources":[%q]}`, core.ArrCatalogueSourcePrefix+"on"))))
	if w.Code != http.StatusCreated {
		t.Fatalf("create library: %d %s", w.Code, w.Body)
	}
	a.refreshDueCatalogueSources(ctx)
	for !synced() || has(added) != "downloaded" { // as above, on a slow machine
		if err := a.queueCatalogueSync(ctx, core.ArrCatalogueSourcePrefix+"on"); err != nil {
			t.Fatal(err)
		}
		a.refreshDueCatalogueSources(ctx)
	}
	if deadReads.Load() != 1 || offReads.Load() != 0 {
		t.Errorf("read the unreachable Radarr %d times in the hour and the one that is off %d times", deadReads.Load(), offReads.Load())
	}
}
