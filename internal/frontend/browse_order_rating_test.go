package frontend

import (
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// The in-memory rating sort matches the catalogue's: catalogue titles by the
// vote-weighted rating, plugin items without vote counts by their plain
// rating, unrated titles last in either direction.
func TestSortBrowseTitlesRatingIsVoteWeighted(t *testing.T) {
	popular := core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Rating: 8.2, VoteCount: 19000}
	thin := core.Title{Key: core.MovieKey(2), Type: core.TypeMovie, Rating: 8.4, VoteCount: 250}
	unrated := core.Title{Key: core.MovieKey(3), Type: core.TypeMovie}
	plugin := core.Title{Key: core.PluginKey(4), Type: core.TypeMovie, Rating: 7.5}
	keys := func(items []core.Title) []core.RatingKey {
		out := make([]core.RatingKey, len(items))
		for i, it := range items {
			out[i] = it.Key
		}
		return out
	}
	items := []core.Title{unrated, thin, plugin, popular}
	SortBrowseTitles(items, ItemQuery{Sort: core.SortRating, Desc: true})
	if got, want := keys(items), []core.RatingKey{popular.Key, plugin.Key, thin.Key, unrated.Key}; !slices.Equal(got, want) {
		t.Fatalf("descending: got %v, want %v", got, want)
	}
	SortBrowseTitles(items, ItemQuery{Sort: core.SortRating})
	if got, want := keys(items), []core.RatingKey{thin.Key, plugin.Key, popular.Key, unrated.Key}; !slices.Equal(got, want) {
		t.Fatalf("ascending: got %v, want %v", got, want)
	}
}
