package catalog

import (
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// A viewer's search keeps the library's well-known titles that hold the typed
// word on the first page, above the long tail's titles that are the word.
func TestViewerSearchKeepsKnownTitlesAboveOutsideNamesakes(t *testing.T) {
	c := outsideSearchCatalog(t)
	tail := []core.Title{{Key: core.MovieKey(4000), Type: core.TypeMovie, Title: "Butt", Year: 1990, Popularity: 0.6}}
	for i := range int64(40) {
		tail = append(tail,
			core.Title{Key: core.MovieKey(1000 + i), Type: core.TypeMovie, Title: []string{"Button", "The Button", "Buttons"}[i%3], Year: 1990, Popularity: 0.6},
			core.Title{Key: core.MovieKey(2000 + i), Type: core.TypeMovie, Title: "Home", Year: 1990, Popularity: 0.6})
	}
	c.setTailIndex(rankingTail(tail))
	ctx := core.WithViewerSearch(core.WithExplicitSearch(t.Context()))
	for _, tc := range []struct {
		query string
		want  []string // the first titles, in order
	}{
		// "Butt" itself is only a long-tail film: it leaves nothing out.
		{"butt", []string{"The Curious Case of Benjamin Button", "War of the Buttons"}},
		{"butto", []string{"The Curious Case of Benjamin Button", "War of the Buttons"}},
		{"button", []string{"The Curious Case of Benjamin Button"}},
		{"home", []string{"Home", "Home Alone", "Home Alone 2: Lost in New York"}},
	} {
		page := outsideSearchPage(t, c, ctx, tc.query)
		got := pageTitles(page)
		if tc.query == "butt" {
			// The film called Butt may stand anywhere among them.
			got = slices.DeleteFunc(got, func(title string) bool { return title == "Butt" })
		}
		if len(got) < len(tc.want) || !slices.Equal(got[:len(tc.want)], tc.want) {
			t.Errorf("%q: %q, want %q first", tc.query, got, tc.want)
		}
	}
	if got := pageTitles(outsideSearchPage(t, c, ctx, "button")); len(got) != 25 {
		t.Errorf("button: %d titles, want the long tail's films to fill the page", len(got))
	}
}
