package catalog_test

import (
	"context"
	"database/sql"
	"reflect"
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

func TestSQLiteRestrictedMovieBrowseLabelPaging(t *testing.T) {
	db := openCollectionLibraryCatalogDB(t)
	if store.DialectOf(db) != store.SQLite {
		t.Skip("SQLite restricted movie browse")
	}
	ctx := t.Context()
	c, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	now := time.Unix(1_800_000_000, 0)
	c.SetNow(func() time.Time { return now })
	c.SetRankReady(true)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	const label = "Écran"
	const tag = "écran"
	named, tagged, member, blank := core.MovieKey(1), core.MovieKey(2), core.MovieKey(3), core.MovieKey(4)
	inheritedTag, inheritedMember := core.MovieKey(10), core.MovieKey(11)
	tagParent, memberParent := core.ShowKey(10), core.ShowKey(11)
	denyParent := core.ShowKey(13)
	released := time.Unix(-86_400, 0)
	for _, m := range []struct {
		key          core.RatingKey
		name, rating string
		sortTitle    string
		release      time.Time
		popularity   int
	}{
		{named, "  ÉCRAN  ", "PG", "same", released, 10},
		{tagged, "Other", "PG", "z", now.Add(-time.Hour), 20},
		{member, "Other", "G", "same", released, 10},
		{blank, "   ", "PG", "blank", released, 30},
		{core.MovieKey(5), label, "R", "rating", released, 40},
		{core.MovieKey(6), label, "PG", "future", now.Add(time.Hour), 40},
		{core.MovieKey(7), label, "PG", "excluded key", released, 40},
		{core.MovieKey(8), "Other", "PG", "private and builtin", released, 40},
		{core.MovieKey(9), "Hidden", "PG", "denied name", released, 40},
		{inheritedTag, "Other", "PG", "a", released.Add(-time.Hour), 9},
		{inheritedMember, "Other", "PG", "t", released.Add(-time.Hour), 8},
		{core.MovieKey(12), label, "PG", "denied tag", released, 40},
		{core.MovieKey(13), label, "PG", "denied membership", released, 40},
		{core.MovieKey(14), "Other", "PG", "membership on the wrong key", released, 40},
	} {
		exec(`INSERT INTO catalog_titles(key,type,title,sort_title,collection_name,content_rating,content_rating_rank,
			browsable,released_ts,popularity) VALUES (?,'movie','Movie',?,?,?,?,1,?,?)`,
			m.key, m.sortTitle, m.name, m.rating, int(contentrating.EnforceLevelOf(m.rating)), m.release.Unix(), m.popularity)
	}
	exec(`UPDATE catalog_titles SET show_key=? WHERE key=?`, tagParent, inheritedTag)
	exec(`UPDATE catalog_titles SET show_key=? WHERE key=?`, memberParent, inheritedMember)
	exec(`UPDATE catalog_titles SET show_key=? WHERE key=?`, denyParent, core.MovieKey(13))
	exec(`UPDATE catalog_titles SET show_key=? WHERE key=?`, core.ShowKey(14), core.MovieKey(14))
	exec(`INSERT INTO collections_specs(id,spec_json,owner_user_id,builtin) VALUES
		(71,'{"name":" ÉCRAN "}',0,0),(72,'{"name":"Écran"}',42,0),(73,'{"name":"Hidden"}',0,0),(74,'{"name":"Écran"}',0,1)`)
	exec(`INSERT INTO collections_members(spec_id,pos,key) VALUES
		(71,0,?),(71,1,?),(71,2,?),(71,3,?),(71,4,?),(72,0,?),(73,0,?),(74,0,?)`,
		named, member, memberParent, memberParent, core.MovieKey(14), core.MovieKey(8), denyParent, core.MovieKey(8))
	exec(`INSERT INTO catalog_owner_tags(key,tag) VALUES (?,?),(?,?),(?,?),(?,?),(?,'hidden')`,
		tagged, tag, core.MovieKey(9), tag, core.PluginKeyOffset+1, tag, tagParent, tag, core.MovieKey(12))
	exec(`UPDATE catalog_titles SET popularity=1000 WHERE key=?`, named)
	// Unlabelled movies lead the rank and date orders. A sparse page must
	// reach the labelled keys without driving from either order index.
	noise := core.MovieKey(1000)
	exec(`WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<2048)
		INSERT INTO catalog_titles(key,type,title,collection_name,content_rating,content_rating_rank,browsable,released_ts,popularity)
		SELECT ?+i,'movie','Unlabelled','Other','PG',?,1,?,100 FROM n`,
		noise, int(contentrating.EnforceLevelOf("PG")), now.Add(-time.Minute).Unix())

	check := func(ctx context.Context, q core.BrowseQuery, total int, exact bool, want ...core.RatingKey) *store.QueryStats {
		t.Helper()
		measured, stats := store.WithQueryStats(ctx)
		page, err := c.Browse(measured, q)
		if err != nil {
			t.Fatal(err)
		}
		keys := make([]core.RatingKey, 0, len(page.Items))
		for _, item := range page.Items {
			keys = append(keys, item.Key)
		}
		if !slices.Equal(keys, want) || page.Total != total || page.TotalExact != exact {
			t.Fatalf("sort %q offset %d: keys %v total %d exact %t, want %v total %d exact %t",
				q.Sort, q.Offset, keys, page.Total, page.TotalExact, want, total, exact)
		}
		return stats
	}
	f := core.Filter{Type: core.TypeMovie, MaxContentRating: "PG", IncludeCollectionNames: []string{"  " + label + "  "},
		ExcludeCollectionNames: []string{"Hidden", " "}, ExcludeKeys: []core.RatingKey{core.MovieKey(7)}}
	page := core.BrowseQuery{Filter: f, Limit: 2, NoTotal: true, ListPolicyFacts: true}
	store.CaptureStatementArgs(true)
	t.Cleanup(func() { store.CaptureStatementArgs(false) })
	rankStats := check(ctx, page, 2, false, tagged, named)
	checkSQLiteLabelledMovieRankPlan(t, db, rankStats)
	page.Offset = 2
	check(ctx, page, 4, false, member, inheritedTag)
	page.Offset = 1000
	check(ctx, page, 1000, false)

	recent := core.BrowseQuery{Filter: f, Sort: core.SortAdded, Desc: true, Limit: 2}
	recent.Filter.KnownAddedDate = true
	stats := check(core.WithPlexHomeRecentlyAdded(ctx), recent, 5, true, tagged, named)
	var eligibleStatements int64
	for _, stmt := range stats.Statements() {
		if strings.Contains(stmt.SQL, "labelled_movies AS MATERIALIZED") {
			eligibleStatements += stmt.Count
		}
	}
	if eligibleStatements != 2 {
		t.Fatalf("expected both page and exact count to use the eligible keys, got %d statements", eligibleStatements)
	}
	recent.Offset = 2
	check(core.WithPlexHomeRecentlyAdded(ctx), recent, 5, true, member, inheritedTag)
	recent.Offset, recent.NoTotal = 0, true
	check(core.WithEmbyUserLatest(ctx), recent, 2, false, tagged, named)

	sectionCtx := core.WithExactListingTotal(ctx)
	section := core.BrowseQuery{Filter: f, Sort: core.SortTitle, Limit: 3}
	check(sectionCtx, section, 5, true, inheritedTag, named, member)
	section.Sort = core.SortReleased
	check(sectionCtx, section, 5, true, inheritedMember, inheritedTag, member)
	section.Sort = core.SortTitle
	section.Offset = 6
	check(sectionCtx, section, 5, true)
	section.Offset = 0
	exec(`UPDATE collections_members SET shared=0 WHERE spec_id=71 AND key IN (?,?)`, member, memberParent)
	check(sectionCtx, section, 3, true, inheritedTag, named, tagged)
	exec(`DELETE FROM catalog_owner_tags WHERE tag=? AND key<>?`, tag, core.PluginKeyOffset+1)
	check(sectionCtx, section, 1, true, named)
	exec(`DELETE FROM catalog_owner_tags WHERE tag=?`, tag)
	check(sectionCtx, section, 1, true, named)

	// A second label can fill a deep window. Neither grant source may be
	// truncated before the global sort and offset.
	exec(`WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<1024)
		INSERT INTO catalog_owner_tags(key,tag) SELECT ?+i,'second label' FROM n`, noise)
	page.Filter.IncludeCollectionNames = []string{label, " Second Label "}
	check(ctx, page, 1002, false, noise+1001, noise+1002)
	page.Offset = 1023
	check(ctx, page, 1025, false, noise+1024, named)
}

func checkSQLiteLabelledMovieRankPlan(t *testing.T, db *sql.DB, stats *store.QueryStats) {
	t.Helper()
	for _, stmt := range stats.Statements() {
		if !strings.Contains(stmt.SQL, "labelled_movies AS MATERIALIZED") || !strings.Contains(stmt.SQL, "CROSS JOIN catalog_rank") {
			continue
		}
		if stmt.Count != 1 || len(stmt.Args) != 1 {
			t.Fatalf("expected one captured rank page statement, got %+v", stmt)
		}
		rows, err := db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+stmt.SQL, stmt.Args[0]...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var plan []string
		keyedRank := false
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
			keyedRank = keyedRank || strings.Contains(detail, "SEARCH catalog_rank_") && strings.Contains(detail, "rowid=?")
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if !keyedRank {
			t.Fatalf("rank should seek by key, got:\n%s", strings.Join(plan, "\n"))
		}
		return
	}
	t.Fatal("missing SQLite labelled rank page statement")
}

func TestSQLiteSparseMovieLabelReadsStayBounded(t *testing.T) {
	db := openCollectionLibraryCatalogDB(t)
	if store.DialectOf(db) != store.SQLite {
		t.Skip("SQLite movie label name index")
	}
	ctx := store.WithCatalogueRead(core.WithExactListingTotal(t.Context()))
	c, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	pg := int(contentrating.EnforceLevelOf("PG"))
	named := core.MovieKey(1)
	exec(`INSERT INTO catalog_titles(key,type,title,collection_name,content_rating,content_rating_rank,browsable,released_ts)
		VALUES (?,'movie','Named','  KIDS  ','PG',?,1,100),
		       (?,'movie','Different fold','Kids','PG',?,1,100)`, named, pg, core.MovieKey(2), pg)
	exec(`INSERT INTO catalog_owner_tags(key,tag) VALUES (?,'kids')`, core.PluginKeyOffset+1)

	seed := func(first, last int) {
		t.Helper()
		exec(`WITH RECURSIVE n(i) AS (VALUES(?) UNION ALL SELECT i+1 FROM n WHERE i<?)
			INSERT INTO catalog_titles(key,type,title,collection_name,content_rating,content_rating_rank,browsable,released_ts)
			SELECT ?+i,'movie','Unrelated',CASE WHEN i%2=0 THEN '' ELSE 'Other '||i END,'PG',?,1,100 FROM n`,
			first, last, core.MovieKey(100), pg)
		exec(`ANALYZE catalog_titles`)
	}
	f := core.Filter{Type: core.TypeMovie, ManualLibraryID: 17, MaxContentRating: "PG",
		KnownAddedDate: true, IncludeCollectionNames: []string{" Kids "}}
	store.CaptureStatementArgs(true)
	t.Cleanup(func() { store.CaptureStatementArgs(false) })
	measure := func(measureSteps, checkSeeks bool) [3]int64 {
		t.Helper()
		pageCtx, pageStats := store.WithQueryStats(ctx)
		page, err := c.Browse(pageCtx, core.BrowseQuery{Filter: f, Sort: core.SortAdded, Desc: true, Limit: 10})
		if err != nil || len(page.Items) != 1 || page.Items[0].Key != named || page.Total != 1 || !page.TotalExact {
			t.Fatalf("page = %+v, %v, want one named movie and exact total", page, err)
		}
		countCtx, countStats := store.WithQueryStats(ctx)
		count, err := c.CountLibraryBrowse(countCtx, f)
		if err != nil || count != 1 {
			t.Fatalf("count = %d, %v, want 1", count, err)
		}
		facetCtx, facetStats := store.WithQueryStats(ctx)
		ratings, err := c.MediaBrowserFacetFilter(facetCtx, f, "contentRating")
		if err != nil || !reflect.DeepEqual(ratings, []core.FacetValue{{Key: "PG", Title: "PG", Count: 1}}) {
			t.Fatalf("ratings = %v, %v, want one PG movie", ratings, err)
		}

		var work [3]int64
		if !measureSteps {
			return work
		}
		for i, stats := range []*store.QueryStats{pageStats, countStats, facetStats} {
			var statements int
			for _, stmt := range stats.Statements() {
				if !strings.Contains(stmt.SQL, " FROM labelled_movies candidate ") {
					continue
				}
				if stmt.Count != 1 || len(stmt.Args) != 1 {
					t.Fatalf("expected one execution per labelled read, got %+v", stmt)
				}
				if checkSeeks {
					checkSQLiteSparseMovieLabelSeeks(t, db, stmt.SQL, stmt.Args[0])
				}
				steps, err := store.SQLiteStatementSteps(ctx, db, stmt.SQL, stmt.Args[0])
				if err != nil {
					t.Fatal(err)
				}
				statements++
				work[i] += steps
			}
			if want := [...]int{2, 1, 1}[i]; statements != want {
				t.Fatalf("read %d captured %d labelled statements, want %d", i, statements, want)
			}
		}
		return work
	}
	seed(1, 64)
	small := measure(true, false)
	seed(65, 4096)
	large := measure(true, true)
	t.Logf("sparse movie page/count/facet SQLite VM steps: %v -> %v", small, large)
	for i, steps := range large {
		if steps > small[i]+128 {
			t.Errorf("read %d grew from %d to %d SQLite steps after adding unrelated movies", i, small[i], steps)
		}
	}
	// The same queries must serve exact results before the index is built.
	exec(`DROP INDEX catalog_titles_movie_label_name`)
	measure(false, false)
}

func checkSQLiteSparseMovieLabelSeeks(t *testing.T, db *sql.DB, query string, args []any) {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	var names, parents, tags int
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
		if !strings.HasPrefix(detail, "SEARCH ") {
			continue
		}
		switch {
		case strings.Contains(detail, "catalog_titles_movie_label_name (<expr>=?)"):
			names++
		case strings.Contains(detail, "catalog_titles_children (show_key=?)"):
			parents++
		case strings.Contains(detail, "catalog_owner_tags_value (tag=?)"):
			tags++
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if names != 1 || parents != 2 || tags != 1 {
		t.Errorf("expected seeks for named movies, both inherited grants, and the tag label, got:\n%s", strings.Join(plan, "\n"))
	}
}
