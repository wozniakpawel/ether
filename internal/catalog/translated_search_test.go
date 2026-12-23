package catalog

import (
	"context"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// The projector on 23 Dec 2026: "skazani" listed only Kazan, Kazan, Kahani
// and Kazan, corrections of the word among titles outside the library. An
// alternative title that holds the word comes before them, whether or not a
// viewer reads that language, and gives way to a title of that name.
func TestViewerSearchPutsAliasesBeforeCorrections(t *testing.T) {
	for _, languages := range [][]string{nil, {"pl-PL"}} {
		c := storeViewerTitles(t, []core.Title{
			{Key: core.MovieKey(278), Title: "The Shawshank Redemption", AlternativeTitles: []string{"Skazani na Shawshank", "Upadek"}, VoteCount: 29000, Popularity: 57},
			{Key: core.MovieKey(14160), Title: "Up", VoteCount: 20000, Popularity: 30},
		})
		c.SetViewerLanguages(func(context.Context) []string { return languages })
		ctx := core.WithViewerSearch(core.WithExplicitSearch(core.WithSearchLocalOnly(t.Context())))
		search := func(query string, live ...core.Title) []string {
			t.Helper()
			page, _, err := c.StoredRootSearchPage(ctx, query, []core.MediaType{core.TypeMovie}, []core.Filter{{Type: core.TypeMovie}},
				core.SearchPageOrder{}, 0, 25, nil, live, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			var out []string
			for _, item := range page.Items {
				out = append(out, item.Title)
			}
			return out
		}
		outside := func(id int64, title string) core.Title {
			return core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, Title: title, SearchScore: 0.54}
		}
		for _, q := range []string{"skazani", "skazan", "skazani na"} {
			got := search(q, outside(9001, "Kazan"), outside(9002, "Kahani"), outside(9003, "Kazan"))
			if len(got) == 0 || got[0] != "The Shawshank Redemption" {
				t.Errorf("%v: search %q = %q, want The Shawshank Redemption first", languages, q, got)
			}
		}
		if got := search("up"); !slices.Equal(got, []string{"Up"}) {
			t.Errorf("%v: search up = %q, want Up alone", languages, got)
		}
	}
}
