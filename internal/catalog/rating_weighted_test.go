package catalog

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func insertRatedTitle(t *testing.T, db *sql.DB, key core.RatingKey, typ core.MediaType, rating float64, votes int) {
	t.Helper()
	if _, err := db.ExecContext(context.Background(), `INSERT INTO catalog_titles(key,type,title,sort_title,released_ts,browsable,adult,detail,popularity,rating,vote_count,fetched_at)
		VALUES(?,?,?,?,?,1,0,1,1,?,?,1)`, int64(key), string(typ), "m", "m", time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC).Unix(), rating, votes); err != nil {
		t.Fatal(err)
	}
}

func insertRatedMovie(t *testing.T, c *Catalog, id int64, rating float64, votes int) core.RatingKey {
	t.Helper()
	key := core.MovieKey(id)
	insertRatedTitle(t, c.db, key, core.TypeMovie, rating, votes)
	return key
}

func browseKeys(t *testing.T, c *Catalog, q core.BrowseQuery) []core.RatingKey {
	t.Helper()
	page, err := c.Browse(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	keys := make([]core.RatingKey, 0, len(page.Items))
	for _, it := range page.Items {
		keys = append(keys, it.Key)
	}
	return keys
}

// Rating sorts order by the vote-weighted rating: a well-voted 8.2 ranks
// above a thinly voted 8.4, and an unrated title stays at the end of a
// descending list. Ascending is the exact reverse for rated titles.
func TestRatingSortIsVoteWeighted(t *testing.T) {
	c := newChunkTestCatalog(t)
	popular := insertRatedMovie(t, c, 1, 8.2, 19000)
	thin := insertRatedMovie(t, c, 2, 8.4, 250)
	unrated := insertRatedMovie(t, c, 3, 0, 0)
	middling := insertRatedMovie(t, c, 4, 6.5, 4000)
	desc := browseKeys(t, c, core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie}, Sort: core.SortRating, Desc: true, Limit: 10})
	if want := []core.RatingKey{popular, thin, middling, unrated}; !slices.Equal(desc, want) {
		t.Fatalf("descending: got %v, want %v", desc, want)
	}
	asc := browseKeys(t, c, core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie}, Sort: core.SortRating, Limit: 10})
	rated := slices.DeleteFunc(slices.Clone(asc), func(k core.RatingKey) bool { return k == unrated })
	if want := []core.RatingKey{middling, thin, popular}; !slices.Equal(rated, want) {
		t.Fatalf("ascending rated titles: got %v, want %v", rated, want)
	}
	// The displayed rating stays the real average.
	page, err := c.Browse(context.Background(), core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie}, Sort: core.SortRating, Desc: true, Limit: 1})
	if err != nil || len(page.Items) != 1 || page.Items[0].Rating != 8.2 || page.Items[0].VoteCount != 19000 {
		t.Fatalf("first item %+v, %v", page.Items, err)
	}
}

// Paging a rating sort over many equal values neither repeats nor skips a
// title, by offset and by seeking after the last title of a page.
func TestRatingSortPagesAreStable(t *testing.T) {
	c := newChunkTestCatalog(t)
	var all []core.RatingKey
	for i := range 60 {
		all = append(all, insertRatedMovie(t, c, int64(i+1), float64(6+i%3), 500*(1+i%2)))
	}
	for _, desc := range []bool{true, false} {
		q := core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie}, Sort: core.SortRating, Desc: desc}
		full := q
		full.Limit = 100
		want := browseKeys(t, c, full)
		if len(want) != len(all) {
			t.Fatalf("desc=%v: %d titles, want %d", desc, len(want), len(all))
		}
		var byOffset, bySeek []core.RatingKey
		for offset := 0; offset < len(all); offset += 7 {
			page := q
			page.Offset, page.Limit = offset, 7
			byOffset = append(byOffset, browseKeys(t, c, page)...)
		}
		for len(bySeek) < len(all) {
			page := q
			page.Limit = 7
			if len(bySeek) > 0 {
				page.AfterKey = bySeek[len(bySeek)-1]
			}
			next := browseKeys(t, c, page)
			if len(next) == 0 {
				break
			}
			bySeek = append(bySeek, next...)
		}
		if !slices.Equal(byOffset, want) {
			t.Fatalf("desc=%v: by offset %v\nfull %v", desc, byOffset, want)
		}
		if !slices.Equal(bySeek, want) {
			t.Fatalf("desc=%v: by seek %v\nfull %v", desc, bySeek, want)
		}
	}
}

// The SQL expression is core.WeightedRating with the same floating-point
// operations, so SQL and in-memory sorts agree exactly.
func TestWeightedRatingSQLMatchesGo(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := context.Background()
	rows := []struct {
		key   core.RatingKey
		typ   core.MediaType
		r     float64
		votes int
	}{
		{core.MovieKey(1), core.TypeMovie, 8.2, 19000}, {core.MovieKey(2), core.TypeMovie, 8.4, 250},
		{core.MovieKey(3), core.TypeMovie, 0, 0}, {core.MovieKey(4), core.TypeMovie, 6.123, 1},
		{core.MovieKey(5), core.TypeMovie, 7.3, 0}, {core.MovieKey(6), core.TypeMovie, 0, 900},
		{core.ShowKey(7), core.TypeShow, 8.9, 312}, {core.ShowKey(8), core.TypeShow, 7.7, 0},
		{core.EpisodeKey(9, 1, 2), core.TypeEpisode, 9.1, 12},
	}
	for _, r := range rows {
		insertRatedTitle(t, c.db, r.key, r.typ, r.r, r.votes)
	}
	for _, r := range rows {
		var got float64
		if err := c.db.QueryRowContext(ctx, `SELECT `+weightedRatingSQL("t")+` FROM catalog_titles t WHERE t.key=?`, int64(r.key)).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if want := core.WeightedRating(r.typ, r.r, r.votes); got != want {
			t.Errorf("%v %s %.3f/%d: SQL %v, Go %v", r.key, r.typ, r.r, r.votes, got, want)
		}
	}
}

// A rating page of one type walks the weighted index in order instead of
// sorting every title of that type.
func TestRatingSortUsesWeightedIndex(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) == store.Postgres {
		t.Skip("SQLite query plan")
	}
	for _, desc := range []bool{true, false} {
		dir, index := " ASC", "catalog_titles_rating_weighted_asc"
		if desc {
			dir, index = " DESC", "catalog_titles_rating_weighted_desc"
		}
		plan := queryPlan(t, c.db, `SELECT t.key FROM catalog_titles t WHERE t.type='movie' AND t.adult=0 AND t.browsable=1
			ORDER BY `+sortColumn("t", core.SortRating)+dir+`, t.key ASC LIMIT 50`)
		if !strings.Contains(plan, index) || strings.Contains(plan, "TEMP B-TREE") {
			t.Fatalf("desc=%v: plan does not walk %s:\n%s", desc, index, plan)
		}
	}
}

func queryPlan(t *testing.T, db *sql.DB, query string) string {
	t.Helper()
	rows, err := db.Query("EXPLAIN QUERY PLAN " + query)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out strings.Builder
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		out.WriteString(detail + "\n")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// A database from before the weighted indexes sorts by the weighted rating
// at once and gets the indexes from the upgrade.
func TestWeightedRatingUpgrade(t *testing.T) {
	ctx := t.Context()
	opts := store.Options{DataDir: t.TempDir()}
	old, _, err := store.OpenWith(store.WithMigrationCeiling(ctx, map[string]int{"catalog_rating_weighted": 0}), opts)
	if err != nil {
		t.Fatal(err)
	}
	popular, thin := core.MovieKey(1), core.MovieKey(2)
	insertRatedTitle(t, old, popular, core.TypeMovie, 8.2, 19000)
	insertRatedTitle(t, old, thin, core.TypeMovie, 8.4, 250)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	db, _, err := store.OpenWith(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var indexes int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name GLOB 'catalog_titles_rating_weighted_*'`).Scan(&indexes); err != nil || indexes != 2 {
		t.Fatalf("weighted indexes %d, %v", indexes, err)
	}
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if got := browseKeys(t, c, core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie}, Sort: core.SortRating, Desc: true, Limit: 10}); !slices.Equal(got, []core.RatingKey{popular, thin}) {
		t.Fatalf("after upgrade: %v", got)
	}
}
