package catalog

import (
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

// People leave the article out. What they mean is the famous film, not one that
// nobody knows and that is called just that.
func TestSearchArticleDoesNotHideTheFamousTitle(t *testing.T) {
	c := newChunkTestCatalog(t)
	movie := func(id int64, title string, votes int, others ...string) core.Title {
		return core.Title{Key: core.MovieKey(id), IDs: core.IDs{TMDB: id}, Type: core.TypeMovie, Title: title, Year: 2000,
			Popularity: float64(votes) / 300, VoteCount: votes, AlternativeTitles: others, Released: c.now().AddDate(-5, 0, 0)}
	}
	series := func(id int64, name string, titles ...core.Title) (out []core.Title) {
		for _, title := range titles {
			title.CollectionID, title.CollectionName = id, name+" Collection"
			out = append(out, title)
		}
		return out
	}
	// A sequel that people look at more just now.
	darkFate := movie(12, "Terminator: Dark Fate", 6039, "Terminator", "The Terminator 6")
	darkFate.Popularity = 80
	if err := c.upsertMany(t.Context(), slices.Concat(
		series(1, "The Matrix", movie(1, "The Matrix", 29574), movie(4, "The Matrix Reloaded", 12692)),
		series(2, "The Godfather", movie(5, "The Godfather", 24227), movie(7, "The Godfather Part II", 14785)),
		series(3, "The Terminator", movie(11, "The Terminator", 13500), darkFate, movie(20, "Terminator 2: Judgment Day", 15395)),
		series(4, "The Avengers", movie(21, "The Avengers", 40766), movie(22, "Avengers: Infinity War", 33713), movie(23, "Avengers: Endgame", 29787)),
		[]core.Title{
			movie(2, "Matrix", 51), movie(3, "Matrix", 3), movie(6, "Godfather", 37), movie(24, "The Avengers", 829),
			movie(8, "The Shining", 19893), movie(9, "Twinkle Twinkle", 3, "Shining"), movie(10, "Shining Through", 242),
			movie(13, "Boys", 764), movie(14, "The Boys", 13805), movie(15, "Boys", 4),
			movie(16, "It", 21039), movie(17, "The It", 2), movie(18, "Die Hard", 13026), movie(19, "Hard", 900),
		}), upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	wants := map[string]string{
		"matrix":        "The Matrix, The Matrix Reloaded, Matrix, Matrix",
		"the matrix":    "The Matrix, The Matrix Reloaded, Matrix, Matrix",
		"godfather":     "The Godfather, The Godfather Part II, Godfather",
		"the godfather": "The Godfather, The Godfather Part II, Godfather",
		"shining":       "The Shining, Twinkle Twinkle, Shining Through",
		"terminator":    "The Terminator, Terminator 2: Judgment Day, Terminator: Dark Fate",
		"avengers":      "The Avengers, Avengers: Infinity War, Avengers: Endgame, The Avengers",
		"boys":          "Boys, The Boys, Boys",
		"it":            "It, The It",
		"die hard":      "Die Hard",
	}
	for query, want := range wants {
		// The list is the same before and after an update has given every
		// name its stored rank.
		early := reqmemo.With(t.Context())
		_, _ = reqmemo.Do(early, storedRankReadyKey, func() (bool, error) { return false, nil })
		before, handled, err := c.StoredRootSearchPage(core.WithSearchLocalOnly(early), query, []core.MediaType{core.TypeMovie},
			[]core.Filter{{Type: core.TypeMovie}}, core.SearchPageOrder{}, 0, 10, nil, nil, nil, nil)
		if err != nil || !handled || c.storedRankReady(early) || !c.storedRankReady(t.Context()) {
			t.Fatal(query, handled, err)
		}
		page, handled, err := c.StoredRootSearchPage(core.WithSearchLocalOnly(t.Context()), query, []core.MediaType{core.TypeMovie},
			[]core.Filter{{Type: core.TypeMovie}}, core.SearchPageOrder{}, 0, 10, nil, nil, nil, nil)
		if err != nil || !handled {
			t.Fatal(query, handled, err)
		}
		names := pageTitles(page)
		titles := strings.Split(want, ", ")
		if got := names[:min(len(names), len(titles))]; !slices.Equal(got, titles) {
			t.Errorf("%q finds %q, want %q", query, got, titles)
		}
		if got := pageTitles(before); !slices.Equal(got, names) {
			t.Errorf("%q during the update %q, after it %q", query, got, names)
		}
		// The list that a door sorts once more stays the same.
		again := slices.Clone(page.Items)
		RankTitleNames(query, again)
		if got := pageTitles(core.CanonicalSearchPage{Items: again}); !slices.Equal(got, names) {
			t.Errorf("%q sorted again: %q, want %q", query, got, names)
		}
		var paged []string
		for offset := range page.Total {
			one, _, err := c.StoredRootSearchPage(core.WithSearchLocalOnly(t.Context()), query, []core.MediaType{core.TypeMovie},
				[]core.Filter{{Type: core.TypeMovie}}, core.SearchPageOrder{}, offset, 1, nil, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			paged = append(paged, pageTitles(one)...)
		}
		if !slices.Equal(paged, names) {
			t.Errorf("%q one by one: %q, want %q", query, paged, names)
		}
	}

	// Until an update has finished the stored search, and in the console, the
	// titles kept in memory answer. They say the same.
	if _, err := c.db.ExecContext(t.Context(), "UPDATE catalog_search_lexicon_progress SET pending=1 WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	c.storedSearchReady.Store(false)
	for query, want := range wants {
		// Vela reads only what its cards show.
		cards, err := c.Search(core.WithSearchSummaryFacts(core.WithSearchLocalOnly(core.WithExplicitSearch(t.Context()))), query, []core.MediaType{core.TypeMovie}, 10)
		if err != nil {
			t.Fatal(err)
		}
		RankTitleNames(query, cards) // as the search over all sources does once more
		items, err := c.Search(core.WithSearchLocalOnly(core.WithExplicitSearch(t.Context())), query, []core.MediaType{core.TypeMovie}, 10)
		if err != nil {
			t.Fatal(err)
		}
		titles := strings.Split(want, ", ")
		names := pageTitles(core.CanonicalSearchPage{Items: items})
		if got := names[:min(len(names), len(titles))]; !slices.Equal(got, titles) {
			t.Errorf("%q in memory finds %q, want %q", query, got, titles)
		}
		if got := pageTitles(core.CanonicalSearchPage{Items: cards}); !slices.Equal(got, names) {
			t.Errorf("%q as cards %q, want %q", query, got, names)
		}
	}
}
