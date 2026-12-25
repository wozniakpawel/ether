package catalog

import (
	"maps"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestStoredTitleKeys(t *testing.T) {
	db := store.OpenTest(t)
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	ctx := t.Context()
	for _, id := range []int64{1, 2, 3} {
		if err := c.UpsertTitle(ctx, core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, Title: "Film"}, true); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM catalog_titles WHERE key=?`, int64(core.MovieKey(2))); err != nil {
		t.Fatal(err)
	}
	keys := []core.RatingKey{core.MovieKey(1), core.MovieKey(2), core.MovieKey(3), core.MovieKey(1), core.MovieKey(4)}
	stored, err := c.StoredTitleKeys(ctx, keys)
	if want := map[core.RatingKey]bool{core.MovieKey(1): true, core.MovieKey(3): true}; err != nil || !maps.Equal(stored, want) {
		t.Errorf("%v, %v, want %v", stored, err, want)
	}
}
