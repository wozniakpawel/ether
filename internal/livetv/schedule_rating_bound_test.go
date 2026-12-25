package livetv

import (
	"context"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

type ratedCatalog struct {
	core.Catalog
	ratings map[core.RatingKey]string
	read    int
}

func (c *ratedCatalog) CachedPolicyRows(_ context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	c.read += len(keys)
	out := map[core.RatingKey]core.Title{}
	for _, key := range keys {
		if rating, ok := c.ratings[key]; ok {
			out[key] = core.Title{Key: key, Type: core.TypeMovie, ContentRating: rating, EnforcementRating: rating}
		}
	}
	return out, nil
}

// Opening Plex must not read every title that the own channels can air. An age
// limit is decided by a sample where that shows a title above it, and by all of
// a channel's titles only where it doesn't.
func TestColdScheduleBoundsReadsASampleFirst(t *testing.T) {
	const titles = 500
	catalogue := &ratedCatalog{ratings: map[core.RatingKey]string{}}
	var channels []Channel
	add := func(id string, rating func(i int) string) {
		c := testChannel()
		c.ID, c.Items = id, nil
		for i := range titles {
			key := core.MovieKey(int64(len(channels)*titles + i + 1))
			if r := rating(i); r != "missing" {
				catalogue.ratings[key] = r
			}
			c.Items = append(c.Items, Item{Key: key, DurationMS: 1000})
		}
		channels = append(channels, c)
	}
	add("mixed", func(i int) string { return []string{"G", "R"}[i/250] })
	add("one late", func(i int) string {
		if i == 333 {
			return "R"
		}
		return "G"
	})
	add("clean", func(int) string { return "G" })
	add("unknown", func(int) string { return "missing" })
	s := &Service{o: Options{Catalog: catalogue}}
	see := func(limit string) (shown []string, read int) {
		t.Helper()
		catalogue.read = 0
		exceeds := Policy{}.ratingLimit(&core.User{MaxContentRating: limit})
		bounds, err := s.coldScheduleBounds(t.Context(), channels, map[string]bool{}, exceeds)
		if err != nil || len(bounds) != len(channels) {
			t.Fatalf("%d bounds, %v", len(bounds), err)
		}
		for _, c := range channels {
			if exceeds != nil && !exceeds(bounds[c.ID]) {
				shown = append(shown, c.ID)
			}
		}
		return shown, catalogue.read
	}
	for _, step := range []struct {
		limit string
		shown []string
		read  int
	}{
		{"", nil, 0},
		{"PG", []string{"clean"}, 4*boundSample + 2*titles},
		{"G", []string{"clean"}, 0},
		{"R", []string{"mixed", "one late", "clean"}, boundSample + titles},
		{"PG", []string{"clean"}, 0},
	} {
		if shown, read := see(step.limit); !slices.Equal(shown, step.shown) || read != step.read {
			t.Errorf("limit %q: %v shown after reading %d titles, want %v after %d", step.limit, shown, read, step.shown, step.read)
		}
	}
}
