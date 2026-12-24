package mediabrowser

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
)

type splitFolder struct {
	ID, Name, CollectionType string
	ChildCount               int
}

// splitRow holds movies and shows in turn. The owner placed it unless picked.
func splitRow(id string, purpose frontend.RowPurpose, films, series int, picked bool) frontend.Row {
	row := frontend.Row{ID: id, Title: id, Purpose: purpose}
	row.Layout.Present.RowID, row.Layout.Present.Picked = "row-"+id, picked
	for n := range max(films, series) {
		if n < films {
			row.Entries = append(row.Entries, frontend.RowEntry{Kind: frontend.RowEntryTitle, Title: &frontend.Title{Key: core.MovieKey(int64(n + 1)), Type: core.TypeMovie, Title: fmt.Sprintf("Movie %d", n+1)}})
		}
		if n < series {
			row.Entries = append(row.Entries, frontend.RowEntry{Kind: frontend.RowEntryTitle, Title: &frontend.Title{Key: core.ShowKey(int64(n + 1)), Type: core.TypeShow, Title: fmt.Sprintf("Show %d", n+1)}})
		}
	}
	return row
}

func mountSplit(t *testing.T, front frontend.Frontend, rows ...frontend.Row) frontend.Instance {
	t.Helper()
	experience := frontendtest.Experience{RowsFunc: func(context.Context, frontend.RowRequest) ([]frontend.Row, error) { return rows, nil }}
	identity := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
		return &frontend.Viewer{ID: 1, Username: "ada"}, nil
	}}
	instance, err := front.Mount(t.Context(), frontend.Host{Identity: identity, Experience: experience, Sessions: frontendtest.Sessions{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = instance.Close(context.Background()) })
	return instance
}

func askSplit(instance frontend.Instance, agent, language, path string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.Header.Set("Authorization", fmt.Sprintf(`MediaBrowser Token="grant", DeviceId="split-%s-%s", Client="Test"`, agent, language))
	r.Header.Set("User-Agent", agent)
	r.Header.Set("Accept-Language", language)
	w := httptest.NewRecorder()
	instance.Handler().ServeHTTP(w, r)
	return w
}

func readSplit(t *testing.T, instance frontend.Instance, agent, language, path string, out any) {
	t.Helper()
	w := askSplit(instance, agent, language, path)
	if w.Code != http.StatusOK {
		t.Fatalf("%s: %d %s", path, w.Code, w.Body)
	}
	if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
		t.Fatal(err)
	}
}

func splitViews(t *testing.T, instance frontend.Instance, agent, language string) []splitFolder {
	t.Helper()
	var views struct{ Items []splitFolder }
	readSplit(t, instance, agent, language, "/UserViews", &views)
	return views.Items
}

const infuseAgent = "Infuse/8.1 CFNetwork"

func TestMixedHomeRowsAreMoviesAndShowsFoldersInInfuse(t *testing.T) {
	watchlist := splitRow("watchlist.saved", frontend.RowWatchlist, 2, 1, false)
	watchlist.Title, watchlist.TitleMessage = "Watchlist", rowtext.Label("Watchlist")
	instance := mountSplit(t, Jellyfin{MachineID: "test"},
		splitRow("Placed", frontend.RowRecommendation, 3, 2, false),
		splitRow("Picked", frontend.RowRecommendation, 3, 2, true),
		splitRow("Picked films", frontend.RowRecommendation, 3, 0, true),
		watchlist,
	)
	views := splitViews(t, instance, infuseAgent, "en")
	got := make([]splitFolder, len(views))
	for n, view := range views {
		got[n] = splitFolder{Name: view.Name, CollectionType: view.CollectionType, ChildCount: view.ChildCount}
	}
	if want := []splitFolder{
		{Name: "Placed: Movies", CollectionType: "movies", ChildCount: 3},
		{Name: "Placed: Shows", CollectionType: "tvshows", ChildCount: 2},
		{Name: "Picked", CollectionType: "movies", ChildCount: 5},
		{Name: "Picked films", CollectionType: "movies", ChildCount: 3},
		{Name: "Watchlist: Movies", CollectionType: "movies", ChildCount: 2},
		{Name: "Watchlist: Shows", CollectionType: "tvshows", ChildCount: 1},
	}; !slices.Equal(got, want) {
		t.Fatalf("Infuse folders = %+v, want %+v", got, want)
	}

	for n, want := range [][]string{{"Movie 1", "Movie 2", "Movie 3"}, {"Show 1", "Show 2"}} {
		var page struct {
			Items            []splitFolder
			TotalRecordCount int
		}
		readSplit(t, instance, infuseAgent, "en", "/Items?Limit=50&ParentId="+views[n].ID, &page)
		var latest []splitFolder
		readSplit(t, instance, infuseAgent, "en", "/Items/Latest?ParentId="+views[n].ID, &latest)
		for source, items := range map[string][]splitFolder{"folder": page.Items, "Latest": latest} {
			names := make([]string, len(items))
			for index, item := range items {
				names[index] = item.Name
			}
			if !slices.Equal(names, want) {
				t.Errorf("%s %s = %v, want %v", views[n].Name, source, names, want)
			}
		}
		if page.TotalRecordCount != len(want) {
			t.Errorf("%s total = %d, want %d", views[n].Name, page.TotalRecordCount, len(want))
		}
		if w := askSplit(instance, infuseAgent, "en", "/Items/"+views[n].ID); w.Code != http.StatusOK {
			t.Errorf("%s: %d", views[n].Name, w.Code)
		}
	}

	// Ether's own pick is listed and served whole.
	var picked struct{ TotalRecordCount int }
	readSplit(t, instance, infuseAgent, "en", "/Items?Limit=50&ParentId="+views[2].ID, &picked)
	if picked.TotalRecordCount != 5 {
		t.Errorf("Picked total = %d, want 5", picked.TotalRecordCount)
	}

	german := splitViews(t, instance, infuseAgent, "de")
	if len(german) != 6 || german[4].Name != "Merkliste: Filme" && german[4].Name != rowtext.Label("Watchlist").Render("de", "")+": Filme" || german[1].Name != "Placed: Serien" {
		t.Fatalf("German folders = %+v", german)
	}
	if german[4].ID != views[4].ID {
		t.Fatal("a folder's id follows its language")
	}
}

func TestInfuseIsNotServedAMixedRowByItsOldFolder(t *testing.T) {
	instance := mountSplit(t, Jellyfin{MachineID: "test"}, splitRow("Placed", frontend.RowRecommendation, 3, 2, false))
	whole, err := ids.GUID(ids.View, personalViewNumber(1, "Placed"))
	if err != nil {
		t.Fatal(err)
	}
	var page struct{ TotalRecordCount int }
	readSplit(t, instance, infuseAgent, "en", "/Items?Limit=50&ParentId="+whole, &page)
	if page.TotalRecordCount != 0 {
		t.Fatalf("old folder total = %d", page.TotalRecordCount)
	}
	if w := askSplit(instance, infuseAgent, "en", "/Items/"+whole); w.Code != http.StatusNotFound {
		t.Fatalf("old folder: %d", w.Code)
	}
}

func TestOtherClientsKeepMixedRowsWhole(t *testing.T) {
	row := splitRow("Placed", frontend.RowRecommendation, 3, 2, false)
	part, err := ids.GUID(ids.View, personalViewNumber(1, "Placed#films"))
	if err != nil {
		t.Fatal(err)
	}
	for _, client := range []struct {
		front frontend.Frontend
		agent string
	}{{Jellyfin{MachineID: "test"}, "Swiftfin/1.4"}, {Emby{MachineID: "test"}, infuseAgent}} {
		instance := mountSplit(t, client.front, row)
		views := splitViews(t, instance, client.agent, "en")
		if len(views) != 1 || views[0].Name != "Placed" || views[0].CollectionType != "movies" || views[0].ChildCount != 5 {
			t.Fatalf("%s folders = %+v", client.agent, views)
		}
		if w := askSplit(instance, client.agent, "en", "/Items/"+part); w.Code != http.StatusNotFound {
			t.Fatalf("%s is served an Infuse folder: %d", client.agent, w.Code)
		}
	}
}

func TestSavedFolderListKeepsMixedRowParts(t *testing.T) {
	shelves := shelvesFromRows(&frontend.Viewer{ID: 1}, []frontend.Row{
		splitRow("Placed", frontend.RowRecommendation, 3, 2, false),
		splitRow("Picked", frontend.RowRecommendation, 3, 2, true),
	}, frontend.PlacementHome, "")
	body, err := encodeShelves(shelves)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := decodeShelves(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved) != 2 || !slices.Equal(saved[0].parts, shelves[0].parts) || len(saved[0].parts) != 2 || saved[1].parts != nil {
		t.Fatalf("saved folders = %+v", saved)
	}
}

func TestSplitFoldersDuringRebuild(t *testing.T) {
	s := newHomeFolderServer(t, Jellyfin{MachineID: "test"}, frontend.Host{})
	s.setRows(false, splitRow("Placed", frontend.RowRecommendation, 1, 1, false))
	films, series := homeFolderID(t, 1, "Placed#films"), homeFolderID(t, 1, "Placed#shows")
	whole := homeFolderID(t, 1, "Placed")
	s.want("/UserViews", films)

	s.hold()
	s.revision.Add(1)
	// The build stays held, so these answers cannot be its.
	for folder, want := range map[string][2]string{films: {"Placed: Movies", "Movie 1"}, series: {"Placed: Shows", "Show 1"}} {
		s.want("/Items/"+folder, want[0])
		s.want("/Items?ParentId="+folder, want[1])
		s.want("/Items/Latest?ParentId="+folder, want[1])
	}
	started := time.Now()
	s.want("/Items?ParentId="+whole, `"TotalRecordCount":0`)
	if w := s.get("ada", "/Items/"+whole); w.Code != http.StatusNotFound {
		t.Errorf("whole-row folder = %d %s, want 404", w.Code, w.Body)
	}
	if took := time.Since(started); took >= personalFolderWait {
		t.Errorf("the whole-row folder waited %s for the rebuild", took)
	}
}

func TestRestrictedViewerIsNotServedStaleSplitFolders(t *testing.T) {
	s := newHomeFolderServer(t, Jellyfin{MachineID: "test"}, frontend.Host{})
	s.setRows(false, splitRow("Placed", frontend.RowRecommendation, 1, 1, false))
	films, series := homeFolderID(t, 1, "Placed#films"), homeFolderID(t, 1, "Placed#shows")
	for _, part := range []string{films, series} {
		if w := s.get("ada-limited", "/Items/"+part); w.Code != http.StatusOK {
			t.Fatalf("listed part = %d %s", w.Code, w.Body)
		}
	}

	// The viewer loses the shows, which leaves one folder of movies.
	s.setRows(false, splitRow("Placed", frontend.RowRecommendation, 1, 0, false))
	release := s.hold()
	s.policy.Add(1)
	time.AfterFunc(2*personalConfigurationWait, release)
	for _, part := range []string{series, films} {
		if w := s.get("ada-limited", "/Items/"+part); w.Code != http.StatusNotFound {
			t.Errorf("stale part = %d %s, want 404", w.Code, w.Body)
		}
		if w := s.get("ada-limited", "/Items?ParentId="+part); strings.Contains(w.Body.String(), "Show 1") || strings.Contains(w.Body.String(), "Movie 1") {
			t.Errorf("stale part's titles = %s", w.Body)
		}
	}
	if w := s.get("ada-limited", "/Items?ParentId="+homeFolderID(t, 1, "Placed")); !strings.Contains(w.Body.String(), "Movie 1") {
		t.Errorf("current folder = %d %s", w.Code, w.Body)
	}
}
