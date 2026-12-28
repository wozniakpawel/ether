package catalog

import (
	"context"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The "Matrix" search of the live catalogue on 20 Dec 2026: the Matrix
// films and, below the library's bar (popularity 5 or 100 votes), the
// little-known films whose names hold the word too.
func obscureMatrixCatalog(t *testing.T) *Catalog {
	t.Helper()
	c, err := New(store.OpenTest(t), nil, config.Catalog{MinPopularity: 5, MinVotes: 100}, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.SetNow(func() time.Time { return time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC) })
	titles := []core.Title{
		{Key: core.MovieKey(603), Type: core.TypeMovie, Title: "The Matrix", Year: 1999, Popularity: 49.8, VoteCount: 29534},
		{Key: core.MovieKey(604), Type: core.TypeMovie, Title: "The Matrix Reloaded", Year: 2003, Popularity: 15.2, VoteCount: 12681},
		{Key: core.MovieKey(605), Type: core.TypeMovie, Title: "The Matrix Revolutions", Year: 2003, Popularity: 10.9, VoteCount: 11451},
		{Key: core.MovieKey(624860), Type: core.TypeMovie, Title: "The Matrix Resurrections", Year: 2021, Popularity: 12.6, VoteCount: 6961},
		{Key: core.MovieKey(14543), Type: core.TypeMovie, Title: "The Matrix Revisited", Year: 2001, Popularity: 1.8, VoteCount: 218},
		{Key: core.MovieKey(555879), Type: core.TypeMovie, Title: "Matrix", Year: 1998, Popularity: 0.5, VoteCount: 51},
		{Key: core.MovieKey(775293), Type: core.TypeMovie, Title: "Matrix", Year: 1973, Popularity: 0.2, VoteCount: 25},
		{Key: core.MovieKey(373223), Type: core.TypeMovie, Title: "Matrix", Year: 1973, Popularity: 0.4, VoteCount: 22},
		{Key: core.MovieKey(411948), Type: core.TypeMovie, Title: "Matrix", Year: 1971, Popularity: 0.5, VoteCount: 3},
		{Key: core.MovieKey(1386216), Type: core.TypeMovie, Title: "The Matrix", Year: 2004, Popularity: 0.2},
		{Key: core.MovieKey(393587), Type: core.TypeMovie, Title: "Matrix III", Year: 1972, Popularity: 0.2, VoteCount: 9},
		{Key: core.MovieKey(1456523), Type: core.TypeMovie, Title: "Matrix II", Year: 1974, Popularity: 0.4},
		{Key: core.MovieKey(217056), Type: core.TypeMovie, Title: "Matrix of Evil", Year: 2003, Popularity: 0.1, VoteCount: 6},
		{Key: core.MovieKey(602546), Type: core.TypeMovie, Title: "Matrix of Power", Year: 2007, Popularity: 0.3, VoteCount: 2},
		{Key: core.MovieKey(1091448), Type: core.TypeMovie, Title: "Matrix Jumper", Year: 2022, Popularity: 0.1, VoteCount: 1},
		{Key: core.MovieKey(1217455), Type: core.TypeMovie, Title: "The Matrix: Generation", Year: 2023, Popularity: 1, VoteCount: 26},
		{Key: core.MovieKey(21769), Type: core.TypeMovie, Title: "Armitage: Dual Matrix", Year: 2002, Popularity: 2.5, VoteCount: 62},
		{Key: core.MovieKey(684431), Type: core.TypeMovie, Title: "Making \"The Matrix\"", Year: 1999, Popularity: 0.9, VoteCount: 60},
		{Key: core.MovieKey(9001), Type: core.TypeMovie, Title: "Troy", Year: 2004, Popularity: 18.7, VoteCount: 11856},
		{Key: core.MovieKey(9002), Type: core.TypeMovie, Title: "Toy Story", Year: 1995, Popularity: 26.3, VoteCount: 21008},
		{Key: core.MovieKey(9003), Type: core.TypeMovie, Title: "Toy Story 2", Year: 1999, Popularity: 19.9, VoteCount: 15716},
		{Key: core.MovieKey(9004), Type: core.TypeMovie, Title: "Toy", Year: 2015, Popularity: 0.6, VoteCount: 12},
		{Key: core.MovieKey(9005), Type: core.TypeMovie, Title: "Toys", Year: 1992, Popularity: 6, VoteCount: 900},
	}
	for i := range titles {
		titles[i].Released = time.Date(titles[i].Year, 3, 1, 0, 0, 0, 0, time.UTC)
	}
	if err := c.upsertMany(context.Background(), titles, upsertOpts{browsable: true}); err != nil {
		t.Fatal(err)
	}
	waitSearchIndex(t, c, context.Background())
	return c
}

func searchKeyYears(t *testing.T, c *Catalog, ctx context.Context, q string, limit int) []string {
	t.Helper()
	got, err := c.Search(ctx, q, nil, limit)
	if err != nil {
		t.Fatalf("Search(%q): %v", q, err)
	}
	out := make([]string, len(got))
	for i, g := range got {
		out[i] = g.Title + " (" + time.Date(g.Year, 1, 1, 0, 0, 0, 0, time.UTC).Format("2006") + ")"
	}
	return out
}

// A viewer's search lists every title whose name holds the typed words,
// however little known: "matrix" is every film called Matrix or The
// Matrix, the films beginning with it and those holding it, and nothing
// else (Troy, Toy Story). Each tier lists the best-known titles first.
func TestViewerSearchListsEveryTitleNamedAsTyped(t *testing.T) {
	c := obscureMatrixCatalog(t)
	viewer := core.WithViewerSearch(core.WithExplicitSearch(context.Background()))
	want := []string{
		// The name is the word.
		"The Matrix (1999)", "Matrix (1998)", "Matrix (1973)", "Matrix (1973)", "Matrix (1971)", "The Matrix (2004)",
		// The name begins with it.
		"The Matrix Reloaded (2003)", "The Matrix Revolutions (2003)", "The Matrix Resurrections (2021)", "The Matrix Revisited (2001)",
		"The Matrix: Generation (2023)", "Matrix III (1972)", "Matrix of Evil (2003)", "Matrix of Power (2007)", "Matrix Jumper (2022)", "Matrix II (1974)",
		// The name holds it.
		"Armitage: Dual Matrix (2002)", "Making \"The Matrix\" (1999)",
	}
	for _, q := range []string{"Matrix", "matrix", "the matrix", "MATRIX"} {
		got := searchKeyYears(t, c, viewer, q, 24)
		if !slices.Equal(got, want) {
			t.Errorf("viewer Search(%q) = %v, want %v", q, got, want)
		}
	}
	if got := searchKeyYears(t, c, viewer, "matrix", 2); !slices.Equal(got, want[:2]) {
		t.Errorf("viewer Search(matrix, 2) = %v, want %v", got, want[:2])
	}
	// Every other search (console, imports, matching) still reads them.
	all := searchKeyYears(t, c, core.WithExplicitSearch(context.Background()), "matrix", 50)
	for _, namesake := range []string{"Matrix (1998)", "Matrix of Evil (2003)", "Armitage: Dual Matrix (2002)"} {
		if !slices.Contains(all, namesake) {
			t.Errorf("console Search(matrix) = %v, missing %q", all, namesake)
		}
	}
}

// A viewer who types an obscure title still finds it: no title above the bar
// answers "matrix of evil", and "matrix 1998" names the 1998 film better
// than The Matrix (1999) answers it.
func TestViewerSearchStillFindsATypedObscureTitle(t *testing.T) {
	c := obscureMatrixCatalog(t)
	viewer := core.WithViewerSearch(core.WithExplicitSearch(context.Background()))
	for q, first := range map[string]string{
		"matrix of evil":  "Matrix of Evil (2003)",
		"Matrix of Power": "Matrix of Power (2007)",
		"matrix jumper":   "Matrix Jumper (2022)",
		"matrix 1998":     "Matrix (1998)",
	} {
		got := searchKeyYears(t, c, viewer, q, 24)
		if len(got) == 0 || got[0] != first {
			t.Errorf("viewer Search(%q) = %v, want %q first", q, got, first)
		}
	}
}

// The cut judges names, not votes: every title named as typed stays, the
// best known first within its tier, and "matrix of evil" is the film of
// that name, not The Matrix. Seasons keep their place, and a search no
// title's name answers keeps everything (a person's name, a correction).
func TestViewerSearchCutKeepsNamesakesWhateverTheirVotes(t *testing.T) {
	c, err := New(store.OpenTest(t), nil, config.Catalog{MinPopularity: 5, MinVotes: 100}, nil)
	if err != nil {
		t.Fatal(err)
	}
	items := func() []core.Title {
		return []core.Title{
			{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Matrix of Evil", VoteCount: 6},
			{Key: core.MovieKey(2), Type: core.TypeMovie, Title: "Matrix", VoteCount: 51},
			{Key: core.MovieKey(3), Type: core.TypeMovie, Title: "The Matrix", VoteCount: 29000},
			{Key: core.MovieKey(4), Type: core.TypeMovie, Title: "The Matrix Reloaded", VoteCount: 12000},
			{Key: core.SeasonKey(5, 1), Type: core.TypeSeason, Title: "Season 1"},
		}
	}
	titles := func(items []core.Title) []string {
		var out []string
		for _, t := range items {
			out = append(out, t.Title)
		}
		return out
	}
	for q, want := range map[string][]string{
		"matrix":         {"The Matrix", "Matrix", "The Matrix Reloaded", "Matrix of Evil", "Season 1"},
		"matrix of evil": {"Matrix of Evil", "Season 1"},
		"keanu reeves":   {"Matrix of Evil", "Matrix", "The Matrix", "The Matrix Reloaded", "Season 1"},
	} {
		if got := titles(c.keepViewerSearch(context.Background(), q, items())); !slices.Equal(got, want) {
			t.Errorf("keepViewerSearch(%q) = %v, want %v", q, got, want)
		}
	}
}

// A viewer's stored search page is cut after the titles whose names do not
// hold the words are left out: the page is full and Total and the exact
// prefix count only what stays.
func TestViewerSearchPageCutsAfterLeavingOutUnnamedTitles(t *testing.T) {
	c, err := New(store.OpenTest(t), nil, config.Catalog{MinPopularity: 5, MinVotes: 100}, nil)
	if err != nil {
		t.Fatal(err)
	}
	all := []core.Title{
		{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Matrix", SearchScore: 1.03, VoteCount: 51},
		{Key: core.MovieKey(2), Type: core.TypeMovie, Title: "The Matrix", SearchScore: 1.05, VoteCount: 29000},
		{Key: core.MovieKey(6), Type: core.TypeMovie, Title: "Armitage III", SearchScore: 0.97, VoteCount: 50},
		{Key: core.MovieKey(3), Type: core.TypeMovie, Title: "Matrix II", SearchScore: 0.9, VoteCount: 3},
		{Key: core.MovieKey(4), Type: core.TypeMovie, Title: "The Matrix Reloaded", SearchScore: 0.95, VoteCount: 12000},
		{Key: core.MovieKey(5), Type: core.TypeMovie, Title: "The Matrix Revolutions", SearchScore: 0.94, VoteCount: 11000},
	}
	var reads [][2]int
	read := func(offset, limit int) (core.CanonicalSearchPage, error) {
		reads = append(reads, [2]int{offset, limit})
		start := min(offset, len(all))
		end := len(all)
		if limit < end-start {
			end = start + limit
		}
		items := slices.Clone(all[start:end])
		return core.CanonicalSearchPage{Items: items, Total: len(all), ExactTitlePrefix: 2}, nil
	}
	viewer := core.WithViewerSearch(context.Background())
	page, err := c.viewerSearchPage(viewer, "matrix", core.SearchPageOrder{}, 1, 2, read)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, item := range page.Items {
		got = append(got, item.Title)
	}
	if want := []string{"Matrix", "The Matrix Reloaded"}; !slices.Equal(got, want) || page.Total != 5 || page.ExactTitlePrefix != 2 {
		t.Fatalf("page = %v total %d exact %d, want %v total 5 exact 2", got, page.Total, page.ExactTitlePrefix, want)
	}
	if len(reads) != 1 || reads[0] != [2]int{0, searchCutTitles} {
		t.Fatalf("read %v, want the judged titles once", reads)
	}
	// Other searches, and explicit sorts, read the page as asked.
	reads = nil
	if page, _ := c.viewerSearchPage(context.Background(), "matrix", core.SearchPageOrder{}, 1, 2, read); len(page.Items) != 2 || page.Items[0].Title != "The Matrix" || reads[0] != [2]int{1, 2} {
		t.Fatalf("non-viewer page %+v reads %v", page.Items, reads)
	}
	reads = nil
	if _, _ = c.viewerSearchPage(viewer, "matrix", core.SearchPageOrder{Sort: core.SortTitle}, 1, 2, read); reads[0] != [2]int{1, 2} {
		t.Fatalf("sorted viewer page reads %v, want the page as asked", reads)
	}
	// However deep or large the page, the cut judges the same titles: a client
	// cannot make it rank a huge window, and past the end nothing more is read.
	for _, tc := range [][2]int{{0, 24}, {0, searchCutTitles}, {searchCutTitles, 1}, {1 << 40, 24}, {0, math.MaxInt}, {math.MaxInt, math.MaxInt}} {
		reads = nil
		page, err := c.viewerSearchPage(viewer, "matrix", core.SearchPageOrder{}, tc[0], tc[1], read)
		if err != nil || len(reads) != 1 || reads[0] != [2]int{0, searchCutTitles} || page.Total != 5 {
			t.Fatalf("viewer page offset %d limit %d reads %v total %d, %v", tc[0], tc[1], reads, page.Total, err)
		}
		if want := max(0, min(5, 5-tc[0])); len(page.Items) != want {
			t.Fatalf("viewer page offset %d limit %d holds %d titles, want %d", tc[0], tc[1], len(page.Items), want)
		}
	}
}

// Where the search counts nothing, a viewer's pages are still one list and say
// only whether more follows; a caller that wants the count alone gets it.
func TestViewerSearchPagesWithoutATotal(t *testing.T) {
	c, err := New(store.OpenTest(t), nil, config.Catalog{MinPopularity: 5, MinVotes: 100}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Every tenth of the judged titles does not hold the word.
	const all = searchCutTitles + 30
	title := func(i int) core.Title {
		name := "The Matrix Part"
		if i < searchCutTitles && i%10 == 9 {
			name = "Armitage III"
		}
		return core.Title{Key: core.MovieKey(int64(i + 1)), Type: core.TypeMovie, Title: name, VoteCount: 1000 - i}
	}
	read := func(offset, limit int) (core.CanonicalSearchPage, error) {
		if limit == 0 {
			return core.CanonicalSearchPage{Total: all}, nil
		}
		var page core.CanonicalSearchPage
		for i := offset; i < min(all, offset+limit); i++ {
			page.Items = append(page.Items, title(i))
		}
		if len(page.Items) == 0 {
			page.NoTotal = offset > 0
			return page, nil
		}
		page.Total = offset + len(page.Items)
		if page.Total < all {
			page.Total, page.NoTotal = page.Total+1, true
		}
		return page, nil
	}
	viewer := core.WithViewerSearch(context.Background())
	order := core.SearchPageOrder{NoTotal: true}
	const kept = all - searchCutTitles/10
	seen := map[core.RatingKey]bool{}
	for offset := 0; offset < kept; offset += 25 {
		page, err := c.viewerSearchPage(viewer, "matrix", order, offset, 25, read)
		if err != nil {
			t.Fatal(err)
		}
		end := min(offset+25, kept)
		if len(page.Items) != end-offset {
			t.Fatalf("page at %d holds %d titles, want %d", offset, len(page.Items), end-offset)
		}
		if want := min(end+1, kept); page.Total != want || page.NoTotal != (end < kept) {
			t.Fatalf("page at %d says total %d, more %t, want %d, %t", offset, page.Total, page.NoTotal, want, end < kept)
		}
		for _, item := range page.Items {
			if seen[item.Key] || item.Title == "Armitage III" {
				t.Fatalf("page at %d lists %q (%d) again or without its name", offset, item.Title, item.Key)
			}
			seen[item.Key] = true
		}
	}
	if page, err := c.viewerSearchPage(viewer, "matrix", order, kept+25, 25, read); err != nil || len(page.Items) != 0 || page.Total != 0 {
		t.Fatalf("past the end: %d titles, total %d, %v", len(page.Items), page.Total, err)
	}
	if page, err := c.viewerSearchPage(viewer, "matrix", core.SearchPageOrder{}, 0, 0, read); err != nil || page.Total != kept || page.NoTotal {
		t.Fatalf("count alone: total %d, open %t, %v, want %d", page.Total, page.NoTotal, err, kept)
	}
}
