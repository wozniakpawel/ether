package catalog

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// outsideSearchCatalog holds a few known films beside a long tail with 40
// little-known films called Button, The Button or Buttons, and as many
// called Home.
func outsideSearchCatalog(t *testing.T) *Catalog {
	t.Helper()
	c := newChunkTestCatalog(t)
	library := []core.Title{
		{Key: core.MovieKey(1), Title: "The Curious Case of Benjamin Button", VoteCount: 13500, Popularity: 45},
		{Key: core.MovieKey(2), Title: "War of the Buttons", VoteCount: 300, Popularity: 8},
		{Key: core.MovieKey(3), Title: "Home Alone", VoteCount: 11500, Popularity: 40},
		{Key: core.MovieKey(4), Title: "Home Alone 2: Lost in New York", VoteCount: 9800, Popularity: 35},
		{Key: core.MovieKey(5), Title: "Home", VoteCount: 3900, Popularity: 20},
	}
	for i := range library {
		library[i].Type = core.TypeMovie
		library[i].Released = c.now().Add(-72 * time.Hour)
	}
	if err := c.upsertMany(t.Context(), library, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	var tail []core.Title
	add := func(id int64, name string) {
		tail = append(tail, core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, Title: name, Year: 1990, Popularity: 0.6})
	}
	for i := range int64(40) {
		add(1000+i, []string{"Button", "The Button", "Buttons"}[i%3])
		add(2000+i, "Home")
	}
	add(3000, "Quiet Lanterns")
	c.setTailIndex(rankingTail(tail))
	return c
}

func outsideSearchPage(t *testing.T, c *Catalog, ctx context.Context, query string) core.CanonicalSearchPage {
	t.Helper()
	page, handled, err := c.StoredRootSearchPage(ctx, query, []core.MediaType{core.TypeMovie},
		[]core.Filter{{Type: core.TypeMovie}}, core.SearchPageOrder{}, 0, 25, nil, nil, nil, nil)
	if err != nil || !handled {
		t.Fatalf("search %q: handled %t, %v", query, handled, err)
	}
	return page
}

func pageTitles(page core.CanonicalSearchPage) []string {
	var out []string
	for _, item := range page.Items {
		out = append(out, item.Title)
	}
	return out
}

// Little-known films from outside the library whose name is the typed word
// do not push the library's well-known films off the first page.
func TestSearchKeepsKnownTitlesAboveOutsideNamesakes(t *testing.T) {
	c := outsideSearchCatalog(t)
	for _, tc := range []struct {
		query string
		want  []string // the first titles, in order
	}{
		{"butto", []string{"The Curious Case of Benjamin Button"}},
		{"button", []string{"The Curious Case of Benjamin Button"}},
		{"home", []string{"Home", "Home Alone", "Home Alone 2: Lost in New York"}},
		{"quiet lanterns", []string{"Quiet Lanterns"}},
	} {
		page := outsideSearchPage(t, c, t.Context(), tc.query)
		got := pageTitles(page)
		if len(got) < len(tc.want) || !slices.Equal(got[:len(tc.want)], tc.want) {
			t.Errorf("%q: %q, want %q first", tc.query, got, tc.want)
		}
		if tc.query == "home" && (page.ExactTitlePrefix != 1 || len(got) != 25) {
			t.Errorf("home: exact prefix %d, %d titles; want 1 and 25", page.ExactTitlePrefix, len(got))
		}
		if tc.query == "quiet lanterns" && !page.Named {
			t.Error("an exact title outside the library must still name the query")
		}
	}
}

type buttonSearchTMDB struct{ TMDB }

func (buttonSearchTMDB) SearchMovies(context.Context, string, int) (*tmdb.Paged[tmdb.Movie], error) {
	out := &tmdb.Paged[tmdb.Movie]{TotalPages: 1}
	for i := range int64(20) {
		out.Results = append(out.Results, tmdb.Movie{ID: 5000 + i, Title: []string{"Button", "Buttons"}[i%2], ReleaseDate: "1995-01-01", Popularity: 0.4, VoteCount: 2})
	}
	out.Results = append(out.Results, tmdb.Movie{ID: 6000, Title: "Button", ReleaseDate: "2024-01-01", Popularity: 90, VoteCount: 20000})
	return out, nil
}

// The same holds for TMDB's own answers; a well-known film the library lacks
// keeps its standing.
func TestSearchKeepsKnownTitlesAboveProviderNamesakes(t *testing.T) {
	c := outsideSearchCatalog(t)
	c.setTailIndex(rankingTail([]core.Title{{Key: core.MovieKey(9000), Type: core.TypeMovie, Title: "Unrelated", Year: 1990}}))
	c.SetTMDB(buttonSearchTMDB{})
	page := outsideSearchPage(t, c, core.WithColdSearch(t.Context()), "button")
	got := pageTitles(page)
	if len(got) < 20 || page.Items[0].Key != core.MovieKey(6000) || got[1] != "The Curious Case of Benjamin Button" {
		t.Errorf("button: %q, want the known Button, then Benjamin Button, then the rest", got)
	}
}

// The console's search ranks its window by name as well.
func TestConsoleSearchKeepsKnownTitlesAboveOutsideNamesakes(t *testing.T) {
	c := outsideSearchCatalog(t)
	ctx := core.WithLocalResponse(core.WithExplicitSearch(t.Context()))
	if err := c.PrepareSearch(ctx); err != nil {
		t.Fatal(err)
	}
	for query, want := range map[string][]string{
		"button": {"The Curious Case of Benjamin Button"},
		"home":   {"Home", "Home Alone", "Home Alone 2: Lost in New York"},
	} {
		items, err := c.SearchAll(ctx, query, nil, 24)
		if err != nil {
			t.Fatal(err)
		}
		// The console handler ranks the window again.
		if RankTitleNames(query, items) != ExactTitleName {
			t.Errorf("%q: the long tail's exact titles must still name the query", query)
		}
		got := pageTitles(core.CanonicalSearchPage{Items: items})
		if len(got) < len(want) || !slices.Equal(got[:len(want)], want) {
			t.Errorf("%q: %q, want %q first", query, got, want)
		}
	}
}
