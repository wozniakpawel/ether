package plex

import (
	"net/http"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Both of Plex's searches keep the catalogue's order: the famous film before
// those that nobody knows and that are called just what the viewer typed.
func TestSearchDoorsPutTheFamousTitleFirst(t *testing.T) {
	cat, err := catalog.New(store.OpenTest(t), nil, config.Catalog{}, nil, catalog.WithNow(func() time.Time { return fixedNow }))
	if err != nil {
		t.Fatal(err)
	}
	for id, title := range []core.Title{
		{Title: "The Matrix", VoteCount: 29574}, {Title: "Matrix", VoteCount: 51}, {Title: "Matrix", VoteCount: 3},
		{Title: "The Matrix Reloaded", VoteCount: 12692}, {Title: "The Godfather", VoteCount: 24227},
		{Title: "Godfather", VoteCount: 37}, {Title: "The Godfather Part II", VoteCount: 14785},
	} {
		title.Key, title.IDs = core.MovieKey(int64(id+1)), core.IDs{TMDB: int64(id + 1)}
		title.Type, title.Year, title.Released = core.TypeMovie, 2000, fixedNow.AddDate(-5, 0, 0)
		title.Popularity, title.PosterPath = float64(title.VoteCount)/300, "/poster.jpg"
		if err := cat.UpsertTitle(t.Context(), title, true); err != nil {
			t.Fatal(err)
		}
	}
	f := newFixture(func(d *testServerDeps) { d.Catalog = cat })
	defer f.srv.Close()
	for query, want := range map[string][]string{
		"matrix":        {"The Matrix", "Matrix", "Matrix", "The Matrix Reloaded"},
		"godfather":     {"The Godfather", "Godfather", "The Godfather Part II"},
		"the godfather": {"The Godfather"}, // the rest as the catalogue has it (TestSearchArticleDoesNotHideTheFamousTitle)
	} {
		rec := f.get(t, "/library/search?searchTypes=movies&limit=10&query="+url.QueryEscape(query), jsonAccept...)
		if rec.Code != http.StatusOK {
			t.Fatal(rec.Code, rec.Body)
		}
		var library []string
		for _, raw := range decodeJSON(t, rec)["SearchResult"].([]any) {
			if md, ok := raw.(map[string]any)["Metadata"].(map[string]any); ok {
				library = append(library, md["title"].(string))
			}
		}
		if !slices.Equal(library[:min(len(library), len(want))], want) {
			t.Errorf("/library/search %q: %q, want %q", query, library, want)
		}
		rec = f.get(t, "/hubs/search?limit=10&query="+url.QueryEscape(query), jsonAccept...)
		if rec.Code != http.StatusOK {
			t.Fatal(rec.Code, rec.Body)
		}
		var hubs []string
		for _, raw := range decodeJSON(t, rec)["Hub"].([]any) {
			hub := raw.(map[string]any)
			if items, ok := hub["Metadata"].([]any); ok && hub["hubIdentifier"] == "movie" {
				for _, md := range items {
					hubs = append(hubs, md.(map[string]any)["title"].(string))
				}
			}
		}
		if !slices.Equal(hubs[:min(len(hubs), len(want))], want) {
			t.Errorf("/hubs/search %q: %q, want %q", query, hubs, want)
		}
	}
}
