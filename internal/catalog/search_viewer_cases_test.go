package catalog

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// viewerStoredPage reads one page of a client's search through the stored
// index, as the frontends' Search does.
func viewerStoredPage(t *testing.T, c *Catalog, query string, offset, limit int) core.CanonicalSearchPage {
	t.Helper()
	ctx := core.WithViewerSearch(core.WithExplicitSearch(core.WithSearchLocalOnly(t.Context())))
	page, handled, err := c.StoredRootSearchPage(ctx, query, []core.MediaType{core.TypeMovie, core.TypeShow},
		[]core.Filter{{Type: core.TypeMovie}, {Type: core.TypeShow}}, core.SearchPageOrder{}, offset, limit, nil, nil, nil, nil)
	if err != nil || !handled {
		t.Fatalf("search %q at %d+%d: handled %t, %v", query, offset, limit, handled, err)
	}
	return page
}

func viewerStoredTitles(t *testing.T, c *Catalog, query string) []string {
	t.Helper()
	var out []string
	for _, item := range viewerStoredPage(t, c, query, 0, 50).Items {
		out = append(out, item.Title)
	}
	return out
}

func storeViewerTitles(t *testing.T, titles []core.Title) *Catalog {
	t.Helper()
	c := newChunkTestCatalog(t)
	for i := range titles {
		titles[i].Type = core.TypeMovie
		titles[i].Released = c.now().Add(-72 * time.Hour)
	}
	if err := c.upsertMany(t.Context(), titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	return c
}

// A foreign film is found by its original name, whole and as typed so far,
// with and without its accents, also when another film's displayed name
// holds the same words.
func TestViewerSearchFindsOriginalTitles(t *testing.T) {
	c := storeViewerTitles(t, []core.Title{
		{Key: core.MovieKey(1), Title: "The Lives of Others", OriginalTitle: "Das Leben der Anderen", VoteCount: 3700, Popularity: 14},
		{Key: core.MovieKey(2), Title: "Das Leben: A Portrait", VoteCount: 3},
		{Key: core.MovieKey(3), Title: "City of God", OriginalTitle: "Cidade de Deus", VoteCount: 7500, Popularity: 20},
		{Key: core.MovieKey(4), Title: "Cidade Baixa", VoteCount: 40},
		{Key: core.MovieKey(5), Title: "The Secret in Their Eyes", OriginalTitle: "El secreto de sus ojos", VoteCount: 3000, Popularity: 12},
		{Key: core.MovieKey(6), Title: "Life Is Beautiful", OriginalTitle: "La vita è bella", VoteCount: 13000, Popularity: 30},
		{Key: core.MovieKey(7), Title: "La vita possibile", VoteCount: 60},
		{Key: core.MovieKey(8), Title: "The Intouchables", OriginalTitle: "Intouchables", VoteCount: 17000, Popularity: 30},
		{Key: core.MovieKey(9), Title: "Pain and Glory", OriginalTitle: "Dolor y gloria", VoteCount: 1900, Popularity: 9},
		{Key: core.MovieKey(10), Title: "Dolores", VoteCount: 20},
		{Key: core.MovieKey(11), Title: "The Worst Person in the World", OriginalTitle: "Verdens verste menneske", VoteCount: 1500, Popularity: 9},
		{Key: core.MovieKey(12), Title: "Wings of Desire", OriginalTitle: "Der Himmel über Berlin", VoteCount: 1200, Popularity: 9},
		{Key: core.MovieKey(13), Title: "Himmel", VoteCount: 5},
		{Key: core.MovieKey(14), Title: "Breathless", OriginalTitle: "À bout de souffle", VoteCount: 1300, Popularity: 9},
		{Key: core.MovieKey(15), Title: "Bout de Souffle: The Making Of", VoteCount: 4},
		{Key: core.MovieKey(16), Title: "Parasite", OriginalTitle: "기생충", VoteCount: 17000, Popularity: 30},
	})
	for _, tc := range []struct {
		want    string
		queries []string
	}{
		{"The Lives of Others", []string{"Das Leben der Anderen", "das leben", "das leben der", "das leben der and"}},
		{"City of God", []string{"Cidade de Deus", "cidade", "cida", "cidade de", "cidade de d"}},
		{"The Secret in Their Eyes", []string{"El secreto de sus ojos", "el secreto", "el secreto de sus o"}},
		{"Life Is Beautiful", []string{"La vita è bella", "la vita e bella", "la vita", "la vi", "la vita è", "la vita e be"}},
		{"The Intouchables", []string{"Intouchables", "intouchab", "intou"}},
		{"Pain and Glory", []string{"Dolor y gloria", "dolor", "dolo", "dolor y", "dolor y glo"}},
		{"The Worst Person in the World", []string{"Verdens verste menneske", "verdens", "verd", "verdens verste me"}},
		{"Wings of Desire", []string{"Der Himmel über Berlin", "der himmel uber berlin", "der himmel", "der himmel üb", "der himmel ub"}},
		{"Breathless", []string{"À bout de souffle", "a bout de souffle", "à bout", "a bout de souf"}},
		{"Parasite", []string{"기생충", "기생"}},
	} {
		for _, q := range tc.queries {
			if got := viewerStoredTitles(t, c, q); !slices.Contains(got, tc.want) {
				t.Errorf("search %q = %q, missing %q", q, got, tc.want)
			}
		}
	}
}

// A person's name, also a first name alone, finds the titles they are
// credited on, after the titles named with it.
func TestViewerSearchFindsPeopleBesideTitles(t *testing.T) {
	person := func(id int64, name string) []core.Person { return []core.Person{{TMDB: id, Name: name}} }
	spielberg, dean := person(488, "Steven Spielberg"), person(2749, "James Dean")
	c := storeViewerTitles(t, []core.Title{
		{Key: core.MovieKey(1), Title: "Jaws", Directors: spielberg, VoteCount: 10000, Popularity: 30},
		{Key: core.MovieKey(2), Title: "Munich", Directors: spielberg, VoteCount: 2500, Popularity: 12},
		{Key: core.MovieKey(3), Title: "Spielberg", VoteCount: 200, Popularity: 4},
		{Key: core.MovieKey(4), Title: "Giant", Cast: dean, VoteCount: 600, Popularity: 9},
		{Key: core.MovieKey(5), Title: "East of Eden", Cast: dean, VoteCount: 600, Popularity: 9},
		{Key: core.MovieKey(6), Title: "James Dean", VoteCount: 80, Popularity: 3},
		{Key: core.MovieKey(7), Title: "Contact", Cast: person(1038, "Jodie Foster"), VoteCount: 4000, Popularity: 15},
		{Key: core.MovieKey(8), Title: "Evita", Cast: person(3125, "Madonna"), VoteCount: 600, Popularity: 8},
		{Key: core.MovieKey(9), Title: "Madonna: Truth or Dare", VoteCount: 150, Popularity: 4},
		{Key: core.MovieKey(10), Title: "Troy", VoteCount: 11000, Popularity: 19},
		{Key: core.MovieKey(11), Title: "Run Ronnie Run", Directors: person(77, "Troy Miller"), VoteCount: 90, Popularity: 3},
		{Key: core.MovieKey(12), Title: "Amélie", Cast: person(2405, "Audrey Tautou"), VoteCount: 11000, Popularity: 19},
	})
	for _, tc := range []struct {
		query string
		want  []string
	}{
		{"steven spielberg", []string{"Jaws", "Munich"}},
		{"spielberg", []string{"Spielberg", "Jaws", "Munich"}},
		{"spielb", []string{"Spielberg", "Jaws", "Munich"}},
		{"james dean", []string{"James Dean", "East of Eden", "Giant"}},
		{"James Dea", []string{"James Dean", "East of Eden", "Giant"}},
		{"jodie foster", []string{"Contact"}},
		{"foster", []string{"Contact"}},
		{"madonna", []string{"Madonna: Truth or Dare", "Evita"}},
		{"audrey tautou", []string{"Amélie"}},
		{"troy", []string{"Troy", "Run Ronnie Run"}},
		{"troy miller", []string{"Run Ronnie Run"}},
	} {
		got := viewerStoredTitles(t, c, tc.query)
		named := len(got) > 0 && got[0] == tc.want[0] || tc.query == "steven spielberg"
		sorted, want := slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(tc.want))
		if !named || !slices.Equal(sorted, want) {
			t.Errorf("search %q = %q, want %q", tc.query, got, tc.want)
		}
	}
}

// A first name lists the titles named with it, then those of the person, the
// best known first, then spelling corrections. Without such a title the
// person's films are the answer.
func TestViewerSearchListsFirstNamesBelowTitles(t *testing.T) {
	keanu := []core.Person{{TMDB: 6384, Name: "Keanu Reeves"}}
	herbert := []core.Person{{TMDB: 5506, Name: "Herbert Ross"}}
	films := []core.Title{
		{Key: core.MovieKey(1), Title: "Speed", Cast: keanu, VoteCount: 6500, Popularity: 25},
		{Key: core.MovieKey(2), Title: "The Matrix", Cast: keanu, VoteCount: 29000, Popularity: 50},
		{Key: core.MovieKey(3), Title: "Point Break", Cast: keanu, VoteCount: 3500, Popularity: 15},
		{Key: core.MovieKey(4), Title: "Kean", VoteCount: 20000, Popularity: 40},
		{Key: core.MovieKey(5), Title: "Heat", VoteCount: 7800, Popularity: 30},
		{Key: core.MovieKey(6), Title: "Her", VoteCount: 14000, Popularity: 30},
		{Key: core.MovieKey(7), Title: "Footloose", Directors: herbert, VoteCount: 2000, Popularity: 15},
	}
	titled := append(slices.Clone(films),
		core.Title{Key: core.MovieKey(8), Title: "Keanu", VoteCount: 900, Popularity: 8},
		core.Title{Key: core.MovieKey(9), Title: "Finding Keanu", VoteCount: 2},
		core.Title{Key: core.MovieKey(10), Title: "Best Friends", AlternativeTitles: []string{"Mr. Keanu"}, VoteCount: 10})
	credits := []string{"The Matrix", "Speed", "Point Break"}
	with, without := storeViewerTitles(t, titled), storeViewerTitles(t, films)
	for _, tc := range []struct {
		c     *Catalog
		query string
		want  []string
	}{
		{with, "keanu", append([]string{"Keanu", "Finding Keanu"}, credits...)},
		{with, "Keanu", append([]string{"Keanu", "Finding Keanu"}, credits...)},
		{with, "keanu reeves", credits},
		{without, "keanu", credits},
		// The start of a first name is not the name.
		{with, "her", []string{"Her"}},
	} {
		got := viewerStoredTitles(t, tc.c, tc.query)
		// Corrections, where the index returns them, come last.
		if n := len(got); n > 0 && got[n-1] == "Kean" {
			got = got[:n-1]
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("search %q = %q, want %q", tc.query, got, tc.want)
		}
	}
	// Pages of two join into the same list.
	all := viewerStoredPage(t, with, "keanu", 0, 50)
	var joined []string
	for at := 0; at < all.Total; at += 2 {
		joined = append(joined, pageTitles(viewerStoredPage(t, with, "keanu", at, 2))...)
	}
	if !slices.Equal(joined, pageTitles(all)) {
		t.Errorf("pages of two = %q, want %q", joined, pageTitles(all))
	}
}

// A person's films come below an alternative title that holds the typed word
// and above spelling corrections, however well known those are.
func TestViewerSearchTiersPeopleBetweenAliasesAndCorrections(t *testing.T) {
	keanu := []core.Person{{TMDB: 6384, Name: "Keanu Reeves"}}
	c := storeViewerTitles(t, []core.Title{
		{Key: core.MovieKey(1), Title: "Speed", Cast: keanu, VoteCount: 6500, Popularity: 25},
		{Key: core.MovieKey(2), Title: "The Matrix", Cast: keanu, VoteCount: 29000, Popularity: 50},
		{Key: core.MovieKey(3), Title: "Keany", VoteCount: 20000, Popularity: 40},
		{Key: core.MovieKey(4), Title: "Best Friends", AlternativeTitles: []string{"Mr. Keanu"}, VoteCount: 10},
	})
	window := func() []core.Title {
		var items []core.Title
		for _, key := range []int64{3, 2, 1, 4} {
			title, err := c.Get(t.Context(), core.MovieKey(key))
			if err != nil {
				t.Fatal(err)
			}
			items = append(items, *title)
		}
		return items
	}
	names := func(items []core.Title) []string { return pageTitles(core.CanonicalSearchPage{Items: items}) }
	if got, want := names(c.keepViewerSearch(t.Context(), "keanu", window()[:3])), []string{"The Matrix", "Speed", "Keany"}; !slices.Equal(got, want) {
		t.Errorf("without an alternative title = %q, want %q", got, want)
	}
	if got, want := names(c.keepViewerSearch(t.Context(), "keanu", window())), []string{"Best Friends", "The Matrix", "Speed", "Keany"}; !slices.Equal(got, want) {
		t.Errorf("with an alternative title = %q, want %q", got, want)
	}
}

// Pages of any size, read to the end, are the one list a single large read
// gives: no title is skipped or repeated, also where the cut's window ends
// and among titles that rank alike.
func TestViewerSearchPagesJoinIntoOneList(t *testing.T) {
	var titles []core.Title
	named := 0
	for i := range 1100 {
		title := core.Title{Key: core.MovieKey(int64(1000 + i)), VoteCount: i % 5 * 400, Popularity: float64(i % 3 * 10)}
		switch {
		case i%97 == 5:
			title.Title = "Dune"
		case i%4 == 0:
			title.Title, title.OriginalTitle = fmt.Sprintf("Fall %d", i), fmt.Sprintf("Anatomie d'une chute %d", i)
			title.VoteCount += 9000
		case i%4 == 1:
			title.Title = fmt.Sprintf("Story %d of Dune", i)
		default:
			title.Title = fmt.Sprintf("Dune Story %d", i)
		}
		if title.OriginalTitle == "" {
			named++
		}
		titles = append(titles, title)
	}
	c := storeViewerTitles(t, titles)
	all := viewerStoredPage(t, c, "dune", 0, 5000)
	seen := map[core.RatingKey]bool{}
	for _, item := range all.Items {
		seen[item.Key] = true
	}
	if len(seen) != len(all.Items) || len(seen) != all.Total || len(seen) < named {
		t.Fatalf("one read holds %d titles, %d distinct, total %d, %d named", len(all.Items), len(seen), all.Total, named)
	}
	for _, size := range []int{17, 24, 50, 100, 333, 499, 500, 501, 600} {
		at := 0
		for {
			page := viewerStoredPage(t, c, "dune", at, size)
			if page.Total != all.Total || page.ExactTitlePrefix != all.ExactTitlePrefix {
				t.Fatalf("size %d at %d: total %d exact %d, want %d and %d", size, at, page.Total, page.ExactTitlePrefix, all.Total, all.ExactTitlePrefix)
			}
			for i, item := range page.Items {
				if at+i >= len(all.Items) || item.Key != all.Items[at+i].Key {
					t.Fatalf("size %d: position %d is %q, not the title one read has there", size, at+i, item.Title)
				}
			}
			at += len(page.Items)
			if len(page.Items) < size {
				break
			}
		}
		if at != all.Total {
			t.Fatalf("size %d ends after %d titles of %d", size, at, all.Total)
		}
	}
	// A client that asks only for the count gets the same one.
	if count := viewerStoredPage(t, c, "dune", 0, 0); count.Total != all.Total || count.ExactTitlePrefix != all.ExactTitlePrefix || len(count.Items) != 0 {
		t.Fatalf("count = %d exact %d with %d items, want %d and %d", count.Total, count.ExactTitlePrefix, len(count.Items), all.Total, all.ExactTitlePrefix)
	}
}
