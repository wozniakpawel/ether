package catalog

import (
	"context"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// Five searches on one library, as a Jellyfin client's search page asks them:
// a well-known title that holds the word stays on the first page among the
// long tail's films that are the word, and a film found by the name it has in
// a viewer's language comes before the titles that are only spelled alike. The
// films of the person a first name names come between the titles and those.
func TestViewerSearchKnownAndTranslatedTitlesTogether(t *testing.T) {
	c := outsideSearchCatalog(t) // the films called Button and Home
	const shawshank, dune = 278, 438631
	keanu := []core.Person{{TMDB: 6384, Name: "Keanu Reeves"}}
	library := []core.Title{
		{Key: core.MovieKey(shawshank), Title: "The Shawshank Redemption", AlternativeTitles: []string{"Skazani na Shawshank"}, VoteCount: 29000, Popularity: 57},
		{Key: core.MovieKey(dune), Title: "Dune", AlternativeTitles: []string{"Diuna"}, VoteCount: 14000, Popularity: 119},
		{Key: core.MovieKey(118289), Title: "Diana", VoteCount: 700, Popularity: 2},
		{Key: core.MovieKey(342521), Title: "Keanu", VoteCount: 900, Popularity: 8},
		{Key: core.MovieKey(603), Title: "The Matrix", Cast: keanu, VoteCount: 29000, Popularity: 50},
		{Key: core.MovieKey(1637), Title: "Speed", Cast: keanu, VoteCount: 6500, Popularity: 25},
	}
	for i := range library {
		library[i].Type = core.TypeMovie
		library[i].Released = c.now().AddDate(-1, 0, 0)
	}
	if err := c.upsertMany(t.Context(), library, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	c.SetViewerLanguages(func(context.Context) []string { return []string{"pl-PL"} })
	c.SetViewerLanguage(func(context.Context) string { return "pl-PL" })
	if err := c.storeTitleTexts(t.Context(), []titleTextRow{
		{core.MovieKey(shawshank), core.TitleText{Language: "pl-PL", Title: "Skazani na Shawshank"}},
		{core.MovieKey(dune), core.TitleText{Language: "pl-PL", Title: "Diuna"}},
	}); err != nil {
		t.Fatal(err)
	}
	c.awaitTranslatedNames(t.Context())
	// Corrections of the typed words, from outside the library.
	var near []core.Title
	for i, title := range []string{"Kazan", "Kahani", "Kazan", "Diana", "Kean", "Keane", "Keanu Rising"} {
		near = append(near, core.Title{Key: core.MovieKey(int64(9000 + i)), Type: core.TypeMovie, Title: title, SearchScore: 0.54, SearchOutside: true})
	}
	near[4].VoteCount, near[4].Popularity = 20000, 60 // better known than any film for "keanu" but The Matrix
	ctx := core.WithViewerSearch(core.WithExplicitSearch(t.Context()))
	for _, tc := range []struct {
		query, want string
		live        []core.Title
		first       bool     // want leads the page
		next        []string // follow want, in this order
		behind      []string // listed after want and next
	}{
		{query: "button", want: "The Curious Case of Benjamin Button", behind: []string{"Button"}},
		{query: "home", want: "Home Alone"},
		{query: "skazani", want: "The Shawshank Redemption", live: near[:3], first: true, behind: []string{"Kazan", "Kahani"}},
		{query: "diuna", want: "Dune", live: near[3:4], first: true, behind: []string{"Diana"}},
		// The long tail's Keanu Rising holds the word: a title, if a little-known one.
		{query: "keanu", want: "Keanu", live: near[4:], first: true, next: []string{"Keanu Rising", "The Matrix", "Speed"}, behind: []string{"Kean"}},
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
			if rest := got[at+1:]; len(rest) < len(tc.next) || !slices.Equal(rest[:len(tc.next)], tc.next) {
				t.Fatalf("%q, want %q right after %q", got, tc.next, tc.want)
			}
			at += len(tc.next)
			for _, title := range tc.behind {
				if i := slices.Index(got, title); i < at {
					t.Errorf("%q: %q is at %d, want it listed after %q at %d", got, title, i, got[at], at)
				}
			}
		})
	}
}
