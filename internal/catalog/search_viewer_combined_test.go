package catalog

import (
	"context"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// Four searches on one library, as a Jellyfin client's search page asks them:
// a well-known title that holds the word stays on the first page among the
// long tail's films that are the word, and a film found by the name it has in
// a viewer's language comes before the titles that are only spelled alike.
func TestViewerSearchKnownAndTranslatedTitlesTogether(t *testing.T) {
	c := outsideSearchCatalog(t) // the films called Button and Home
	const shawshank, dune = 278, 438631
	library := []core.Title{
		{Key: core.MovieKey(shawshank), Title: "The Shawshank Redemption", AlternativeTitles: []string{"Skazani na Shawshank"}, VoteCount: 29000, Popularity: 57},
		{Key: core.MovieKey(dune), Title: "Dune", AlternativeTitles: []string{"Diuna"}, VoteCount: 14000, Popularity: 119},
		{Key: core.MovieKey(118289), Title: "Diana", VoteCount: 700, Popularity: 2},
	}
	for i := range library {
		library[i].Type = core.TypeMovie
		library[i].Released = c.now().AddDate(-1, 0, 0)
	}
	if err := c.upsertMany(t.Context(), library, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	c.SetViewerLanguages(func(context.Context) []string { return []string{"pl-PL"} })
	if err := c.storeTitleTexts(t.Context(), []titleTextRow{
		{core.MovieKey(shawshank), core.TitleText{Language: "pl-PL", Title: "Skazani na Shawshank"}},
		{core.MovieKey(dune), core.TitleText{Language: "pl-PL", Title: "Diuna"}},
	}); err != nil {
		t.Fatal(err)
	}
	// Corrections of the typed words, from outside the library.
	var near []core.Title
	for i, title := range []string{"Kazan", "Kahani", "Kazan", "Diana"} {
		near = append(near, core.Title{Key: core.MovieKey(int64(9000 + i)), Type: core.TypeMovie, Title: title, SearchScore: 0.54, SearchOutside: true})
	}
	ctx := core.WithViewerSearch(core.WithExplicitSearch(t.Context()))
	for _, tc := range []struct {
		query, want string
		live        []core.Title
		first       bool     // want leads the page
		behind      []string // listed after want
	}{
		{query: "button", want: "The Curious Case of Benjamin Button", behind: []string{"Button"}},
		{query: "home", want: "Home Alone"},
		{query: "skazani", want: "The Shawshank Redemption", live: near[:3], first: true, behind: []string{"Kazan", "Kahani"}},
		{query: "diuna", want: "Dune", live: near[3:], first: true, behind: []string{"Diana"}},
	} {
		t.Run(tc.query, func(t *testing.T) {
			page, handled, err := c.StoredRootSearchPage(ctx, tc.query, []core.MediaType{core.TypeMovie},
				[]core.Filter{{Type: core.TypeMovie}}, core.SearchPageOrder{}, 0, 25, nil, tc.live, nil, nil)
			if err != nil || !handled {
				t.Fatalf("handled %t, %v", handled, err)
			}
			got := pageTitles(page)
			at := slices.Index(got, tc.want)
			if at < 0 || tc.first && at != 0 {
				t.Fatalf("%q, want %q on the page (first: %t)", got, tc.want, tc.first)
			}
			for _, title := range tc.behind {
				if i := slices.Index(got, title); i < at {
					t.Errorf("%q: %q is at %d, want it listed after %q at %d", got, title, i, tc.want, at)
				}
			}
		})
	}
}
