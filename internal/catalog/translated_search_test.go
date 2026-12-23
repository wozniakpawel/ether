package catalog

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// translatedSearchCatalog holds films a Polish viewer knows by their Polish
// names, beside films whose own names are close to what that viewer types.
func translatedSearchCatalog(t *testing.T) *Catalog {
	t.Helper()
	c := storeViewerTitles(t, []core.Title{
		{Key: core.MovieKey(278), Title: "The Shawshank Redemption", VoteCount: 29000, Popularity: 57},
		{Key: core.MovieKey(438631), Title: "Dune", VoteCount: 14000, Popularity: 119},
		{Key: core.MovieKey(693134), Title: "Dune: Part Two", VoteCount: 7500, Popularity: 133},
		{Key: core.MovieKey(238), Title: "The Godfather", VoteCount: 21000, Popularity: 40},
		{Key: core.MovieKey(118289), Title: "Diana", VoteCount: 700, Popularity: 2},
		{Key: core.MovieKey(210522), Title: "Diana", Popularity: 0.1},
		{Key: core.MovieKey(377045), Title: "Dina", Popularity: 0.4},
		{Key: core.MovieKey(501), Title: "Skazany", VoteCount: 4, Popularity: 0.2},
		{Key: core.MovieKey(502), Title: "Skazani: Wyznania zza krat", VoteCount: 1, Popularity: 0.3},
		{Key: core.MovieKey(503), Title: "Ojciec", VoteCount: 9, Popularity: 0.3},
	})
	c.SetViewerLanguages(func(context.Context) []string { return []string{"pl-PL"} })
	c.SetViewerLanguage(func(context.Context) string { return "pl-PL" })
	var rows []titleTextRow
	for key, name := range map[core.RatingKey]string{
		core.MovieKey(278): "Skazani na Shawshank", core.MovieKey(438631): "Diuna",
		core.MovieKey(693134): "Diuna: Część druga", core.MovieKey(238): "Ojciec chrzestny",
	} {
		rows = append(rows, titleTextRow{key, core.TitleText{Language: "pl-PL", Title: name}})
	}
	if err := c.storeTitleTexts(t.Context(), rows); err != nil {
		t.Fatal(err)
	}
	c.awaitTranslatedNames(t.Context())
	return c
}

// A film is found by the name it has in the language the viewer reads, whole
// and as typed so far: also when another film's own name holds the word or is
// one letter away from it. A viewer who reads the server's language never sees
// that name and is not shown the film for it.
func TestViewerSearchFindsTranslatedNames(t *testing.T) {
	c := translatedSearchCatalog(t)
	for _, tc := range []struct {
		want    string
		queries []string
	}{
		{"The Shawshank Redemption", []string{"skazani", "Skazani", "skaza", "skazani na", "skazani na shaw", "skazani na shawshank"}},
		{"Dune", []string{"diuna", "Diuna", "diun"}},
		{"Dune: Part Two", []string{"diuna", "diuna czesc", "Diuna: Część druga", "diuna druga"}},
		{"The Godfather", []string{"ojciec", "ojciec chrz", "chrzestny"}},
	} {
		for _, q := range tc.queries {
			if got := viewerStoredTitles(t, c, q); !slices.Contains(got, tc.want) {
				t.Errorf("search %q = %q, missing %q", q, got, tc.want)
			}
		}
	}
	if got := viewerStoredTitles(t, c, "diuna"); len(got) == 0 || got[0] != "Dune" {
		t.Errorf("search diuna = %q, want Dune first", got)
	}
	if got := viewerStoredTitles(t, c, "skazani"); len(got) == 0 || got[0] != "The Shawshank Redemption" {
		t.Errorf("search skazani = %q, want The Shawshank Redemption first", got)
	}
	c.SetViewerLanguage(func(context.Context) string { return "" })
	if got := viewerStoredTitles(t, c, "ojciec"); !slices.Equal(got, []string{"Ojciec"}) {
		t.Errorf("search ojciec by a viewer who reads the server's language = %q, want Ojciec alone", got)
	}
}

// A search of the index in memory lists the film whose translated name is the
// query before corrections of it.
func TestIndexSearchFindsTranslatedNames(t *testing.T) {
	c := translatedSearchCatalog(t)
	waitSearchIndex(t, c, t.Context())
	ctx := core.WithLocalResponse(core.WithExplicitSearch(t.Context()))
	for q, want := range map[string]string{"diuna": "Dune", "skazani na shawshank": "The Shawshank Redemption"} {
		got, err := c.SearchAll(ctx, q, nil, 24)
		if err != nil || len(got) == 0 || got[0].Title != want {
			var names []string
			for _, item := range got {
				names = append(names, item.Title)
			}
			t.Errorf("search %q = %q, %v, want %s first", q, names, err, want)
		}
	}
}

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
		c.SetViewerLanguage(func(context.Context) string { return strings.Join(languages, "") })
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
