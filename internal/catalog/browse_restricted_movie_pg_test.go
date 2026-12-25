package catalog_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPostgresRestrictedMovieBrowseLabelPaging(t *testing.T) {
	ctx := t.Context()
	db := openCollectionLibraryCatalogDB(t)
	if store.DialectOf(db) != store.Postgres {
		t.Skip("PostgreSQL restricted movie browse")
	}
	c, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	now := time.Unix(1_800_000_000, 0)
	c.SetNow(func() time.Time { return now })
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}

	const label = "Featured Clips"
	const tag = "featured clips"
	named, tagged, member, unnamed := core.MovieKey(1), core.MovieKey(2), core.MovieKey(3), core.MovieKey(4)
	inheritedTag, inheritedMember := core.MovieKey(10), core.MovieKey(11)
	tagParent, memberParent := core.ShowKey(10), core.ShowKey(11)
	released := now.AddDate(-1, 0, 0)
	for _, movie := range []struct {
		key        core.RatingKey
		collection string
		rating     string
		release    time.Time
		popularity int
	}{
		{named, "  FEATURED CLIPS  ", "PG", released, 10},
		{tagged, "Other", "PG", released, 20},
		{member, "Other", "G", released, 10},
		{unnamed, "   ", "PG", released, 30},
		{core.MovieKey(5), label, "R", released, 40},
		{core.MovieKey(6), label, "PG", now.Add(time.Hour), 40},
		{core.MovieKey(7), label, "PG", released, 40},    // Excluded by key.
		{core.MovieKey(8), "Other", "PG", released, 40},  // Private collection.
		{core.MovieKey(9), "Hidden", "PG", released, 40}, // Denied despite its owner tag.
		{inheritedTag, "Other", "PG", released, 9},
		{inheritedMember, "Other", "PG", released, 8},
		{core.MovieKey(12), label, "PG", released, 40}, // Denied by a tag.
		{core.MovieKey(13), label, "PG", released, 40}, // Denied by a shared collection.
	} {
		exec(`INSERT INTO catalog_titles(key,type,title,collection_name,content_rating,content_rating_rank,
			browsable,released_ts,popularity) VALUES (?,'movie','Movie',?,?,?,1,?,?)`,
			movie.key, movie.collection, movie.rating, int(contentrating.EnforceLevelOf(movie.rating)), movie.release.Unix(), movie.popularity)
	}
	exec(`UPDATE catalog_titles SET show_key=? WHERE key=?`, tagParent, inheritedTag)
	exec(`UPDATE catalog_titles SET show_key=? WHERE key=?`, memberParent, inheritedMember)
	exec(`INSERT INTO collections_specs(id,spec_json,owner_user_id) VALUES
		(71,'{"name":" Featured Clips "}',0),(72,'{"name":"Featured Clips"}',42),(73,'{"name":"Hidden"}',0),(74,'{"name":"Featured Clips"}',0)`)
	exec(`UPDATE collections_specs SET builtin=1 WHERE id=74`)
	exec(`INSERT INTO collections_members(spec_id,pos,key) VALUES (71,0,?),(71,1,?),(71,2,?),(71,3,?),(72,0,?),(73,0,?),(74,0,?)`,
		named, member, memberParent, memberParent, core.MovieKey(8), core.MovieKey(13), core.MovieKey(8))
	exec(`INSERT INTO catalog_owner_tags(key,tag) VALUES (?,?),(?,?),(?,?),(?,?),(?,'hidden')`,
		tagged, tag, core.MovieKey(9), tag, core.PluginKeyOffset+1, tag, tagParent, tag, core.MovieKey(12))
	exec(`INSERT INTO catalog_genres(key,genre) VALUES (?,'Action'),(?,'Action')`, named, core.MovieKey(7))
	// Nearly all rank entries precede the few grants, reproducing the sparse
	// page's work without depending on a wall-clock threshold.
	exec(`INSERT INTO catalog_titles(key,type,title,collection_name,content_rating,content_rating_rank,browsable,released_ts,popularity)
		SELECT CAST(? AS BIGINT)+n,'movie','Unlabelled movie','Other','PG',?,1,?,100 FROM generate_series(1,2048) n`,
		core.MovieKey(1000), int(contentrating.EnforceLevelOf("PG")), released.Unix())
	exec(`ANALYZE catalog_titles`)
	exec(`ANALYZE catalog_rank_a`)
	exec(`ANALYZE catalog_owner_tags`)
	c.SetRankReady(true)

	// Use the same uncounted, default-order catalogue page as Stremio.
	q := core.BrowseQuery{Filter: core.Filter{
		Type: core.TypeMovie, MaxContentRating: "PG", ExcludeContentRatings: []string{"NC-17"},
		IncludeCollectionNames: []string{label}, ExcludeCollectionNames: []string{"Hidden"},
		ExcludeKeys: []core.RatingKey{core.MovieKey(7)},
	}, ListPolicyFacts: true, NoTotal: true, Limit: 2}
	check := func(offset int, want ...core.RatingKey) *store.QueryStats {
		t.Helper()
		q.Offset = offset
		measured, stats := store.WithQueryStats(ctx)
		page, err := c.Browse(measured, q)
		if err != nil {
			t.Fatal(err)
		}
		got := make([]core.RatingKey, len(page.Items))
		for i, item := range page.Items {
			got[i] = item.Key
		}
		if !slices.Equal(got, want) || page.TotalExact || page.Total != offset+len(want) {
			t.Fatalf("offset %d: keys %v, total %d (exact %t), want %v and observed total %d",
				offset, got, page.Total, page.TotalExact, want, offset+len(want))
		}
		return stats
	}
	store.CaptureStatementArgs(true)
	defer store.CaptureStatementArgs(false)
	checkPlan := func(stats *store.QueryStats, maxRankProbes int) {
		t.Helper()
		for _, stmt := range stats.Statements() {
			if !strings.Contains(stmt.SQL, "FROM catalog_rank") || !strings.Contains(stmt.SQL, "page_key") {
				continue
			}
			if stmt.Count != 1 || len(stmt.Args) != 1 {
				t.Fatalf("expected one captured rank page statement, got %+v", stmt)
			}
			var raw []byte
			if err := db.QueryRowContext(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+stmt.SQL, stmt.Args[0]...).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			type node struct {
				Relation string `json:"Relation Name"`
				Loops    int    `json:"Actual Loops"`
				Rows     int    `json:"Actual Rows"`
				Plans    []node
			}
			var plan []struct{ Plan node }
			if err := json.Unmarshal(raw, &plan); err != nil || len(plan) != 1 {
				t.Fatalf("invalid PostgreSQL plan %s: %v", raw, err)
			}
			rankProbes, rankRows := 0, 0
			var visit func(node)
			visit = func(n node) {
				if strings.HasPrefix(n.Relation, "catalog_rank_") {
					rankProbes += n.Loops
					rankRows += n.Loops * n.Rows
				}
				if n.Relation == "catalog_owner_tags" && n.Loops > 1 {
					t.Errorf("tag access repeated %d times within the page", n.Loops)
				}
				for _, child := range n.Plans {
					visit(child)
				}
			}
			visit(plan[0].Plan)
			if rankProbes < 1 || rankProbes > maxRankProbes || rankRows != rankProbes {
				t.Fatalf("rank should seek only eligible keys, got %d probes and %d rows in %s", rankProbes, rankRows, raw)
			}
			return
		}
		t.Fatal("missing ranked movie page query")
	}
	checkPlan(check(0, tagged, named), 5)
	check(2, member, inheritedTag)
	check(4, inheritedMember)
	check(5)
	check(1000)
	check(10000)
	q.Filter.Genres = []string{"Action"}
	checkPlan(check(0, named), 1)
	check(1000)
	q.Filter.Genres = nil

	if err := c.SetTitleTags(ctx, tagged, nil); err != nil {
		t.Fatal(err)
	}
	check(0, named, member)
	exec(`UPDATE collections_members SET shared=0 WHERE spec_id=71 AND key IN (?,?)`, member, memberParent)
	check(0, named, inheritedTag)
	check(2)
	exec(`DELETE FROM catalog_owner_tags WHERE key=? AND tag=?`, tagParent, tag)
	if err := c.SetTitleTags(ctx, core.MovieKey(9), nil); err != nil {
		t.Fatal(err)
	}
	check(0, named)
	exec(`DELETE FROM catalog_owner_tags WHERE key=? AND tag=?`, core.PluginKeyOffset+1, tag)
	check(0, named) // The unnamed movie doesn't carry the label.

	// A second allowed label can fill a deep page. No early cap on either
	// grant set or rank scan can change the ordinal of these titles.
	exec(`INSERT INTO catalog_owner_tags(key,tag)
		SELECT CAST(? AS BIGINT)+n,'second label' FROM generate_series(1,1024) n`, core.MovieKey(1000))
	q.Filter.IncludeCollectionNames = []string{label, " Second Label "}
	check(1000, core.MovieKey(2001), core.MovieKey(2002))
	check(1023, core.MovieKey(2024), named)
	check(1025)
}
