package catalog_test

import (
	"context"
	"database/sql"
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

func TestPostgresEmbyMovieLatestLiveLabels(t *testing.T) {
	ctx := t.Context()
	db := openCollectionLibraryCatalogDB(t)
	if store.DialectOf(db) != store.Postgres {
		t.Skip("PostgreSQL Emby Latest")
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
	named, tagged, member := core.MovieKey(1), core.MovieKey(2), core.MovieKey(3)
	unnamed, watched := core.MovieKey(4), core.MovieKey(5)
	foreignManual, ownManual := core.MovieKey(6), core.MovieKey(7)
	neverReleased, future, mature := core.MovieKey(8), core.MovieKey(9), core.MovieKey(10)
	privateMember, denied := core.MovieKey(11), core.MovieKey(12)
	alternate, inheritedTag, inheritedMember, wrongMember := core.MovieKey(13), core.MovieKey(14), core.MovieKey(15), core.MovieKey(16)
	tagParent, memberParent := core.ShowKey(14), core.ShowKey(15)
	for _, movie := range []struct {
		key        core.RatingKey
		collection string
		rating     string
		released   int64
	}{
		{named, "  FEATURED CLIPS  ", "PG", now.Unix() - 10},
		{tagged, "Other", "PG", now.Unix() - 10},
		{member, "Other", "PG", now.Unix() - 20},
		{unnamed, "   ", "PG", now.Unix() - 1},
		{watched, label, "PG", now.Unix() - 1},
		{foreignManual, label, "PG", now.Unix() - 1},
		{ownManual, label, "PG", now.Unix() - 15},
		{neverReleased, label, "PG", 0},
		{future, label, "PG", now.Unix() + 1},
		{mature, label, "R", now.Unix() - 1},
		{privateMember, "Other", "PG", now.Unix() - 1},
		{denied, label, "PG", now.Unix() - 1},
		{alternate, "Alt Clips", "PG", now.Unix() - 11},
		{inheritedTag, "Other", "PG", now.Unix() - 17},
		{inheritedMember, "Other", "PG", now.Unix() - 18},
		{wrongMember, "Other", "PG", now.Unix() - 2},
	} {
		exec(`INSERT INTO catalog_titles(key,type,title,collection_name,content_rating,content_rating_rank,browsable,released_ts)
			VALUES (?,'movie','Movie',?,?,?,1,?)`, movie.key, movie.collection, movie.rating,
			int(contentrating.EnforceLevelOf(movie.rating)), movie.released)
	}
	exec(`UPDATE catalog_titles SET manual_type='movie',manual_library=? WHERE key=?`, core.LibraryMovies, ownManual)
	exec(`UPDATE catalog_titles SET manual_type='movie',manual_library=99 WHERE key=?`, foreignManual)
	exec(`UPDATE catalog_titles SET show_key=? WHERE key=?`, tagParent, inheritedTag)
	exec(`UPDATE catalog_titles SET show_key=? WHERE key=?`, memberParent, inheritedMember)
	exec(`UPDATE catalog_titles SET show_key=? WHERE key=?`, core.ShowKey(16), wrongMember)
	exec(`INSERT INTO state_watch(user_id,rating_key,view_count) VALUES (2,?,1)`, watched)
	exec(`INSERT INTO catalog_owner_tags(key,tag) VALUES (?,'featured clips'),(?,'featured clips'),(?,'hidden')`,
		tagged, tagParent, denied)
	exec(`INSERT INTO collections_specs(id,spec_json,owner_user_id) VALUES
		(71,'{"name":" Featured Clips "}',0),(72,'{"name":"Featured Clips"}',42)`)
	exec(`INSERT INTO collections_members(spec_id,pos,key) VALUES
		(71,0,?),(71,1,?),(71,2,?),(71,3,?),(71,4,?),(71,5,?),(71,6,?),(72,0,?)`,
		named, member, member, memberParent, wrongMember, watched, denied, privateMember)
	// Newer movies dominate the date order, but none match the allowed names
	// or grants. An ordered walk over the movie catalogue must reject them all.
	exec(`INSERT INTO catalog_titles(key,type,title,collection_name,content_rating,content_rating_rank,browsable,released_ts)
		SELECT CAST(? AS BIGINT)+n,'movie','Other movie','Other','PG',?,1,? FROM generate_series(1,4096) n`,
		core.MovieKey(1000), int(contentrating.EnforceLevelOf("PG")), now.Unix()-1)
	exec(`ANALYZE catalog_titles`)

	unwatched := true
	query := core.BrowseQuery{Filter: core.Filter{
		Type: core.TypeMovie, KnownAddedDate: true, ManualLibraryID: core.LibraryMovies,
		MaxContentRating: "PG", IncludeCollectionNames: []string{label, " Alt Clips "}, ExcludeCollectionNames: []string{"Hidden"},
		Group: &core.FilterGroup{UserID: 2, Unwatched: &unwatched},
	}, Sort: core.SortAdded, Desc: true, NoTotal: true, Limit: 2}
	check := func(ctx context.Context, offset int, want ...core.RatingKey) *store.QueryStats {
		t.Helper()
		query.Offset = offset
		measured, stats := store.WithQueryStats(ctx)
		page, err := c.Browse(measured, query)
		if err != nil {
			t.Fatal(err)
		}
		keys := make([]core.RatingKey, 0, len(page.Items))
		for _, title := range page.Items {
			keys = append(keys, title.Key)
		}
		if !slices.Equal(keys, want) || page.TotalExact || page.Total != offset+len(want) {
			t.Fatalf("offset %d: keys %v, total %d (exact %t), want %v and observed total %d",
				offset, keys, page.Total, page.TotalExact, want, offset+len(want))
		}
		var livePageReads int64
		for _, stmt := range stats.Statements() {
			if strings.Contains(stmt.SQL, "latest_names AS") {
				livePageReads += stmt.Count
			}
		}
		wantReads := int64(0)
		if core.EmbyUserLatest(ctx) {
			wantReads = 1
		}
		if livePageReads != wantReads {
			t.Fatalf("live-label page reads %d, want %d", livePageReads, wantReads)
		}
		return stats
	}

	userPath := core.WithEmbyUserLatest(ctx)
	check(ctx, 0, named, tagged)
	store.CaptureStatementArgs(true)
	defer store.CaptureStatementArgs(false)
	stats := check(userPath, 0, named, tagged)
	assertPostgresMovieLabelPlan(t, db, stats, "latest_names AS", 1)
	check(userPath, 2, alternate, ownManual)
	check(userPath, 4, inheritedTag, inheritedMember)
	check(userPath, 6, member)
	check(userPath, 7)

	exec(`UPDATE collections_members SET shared=0 WHERE spec_id=71 AND key=?`, member)
	check(userPath, 6)
	exec(`DELETE FROM catalog_owner_tags WHERE tag='featured clips'`)
	check(userPath, 0, named, alternate)
	check(userPath, 2, ownManual, inheritedMember)
	check(userPath, 4)

	// A live upgrade can still be building the optional index.
	exec(`DROP INDEX catalog_titles_latest_movie_label`)
	check(userPath, 0, named, alternate)
}

func assertPostgresMovieLabelPlan(t *testing.T, db *sql.DB, stats *store.QueryStats, marker string, want int) {
	seen := 0
	t.Helper()
	for _, stmt := range stats.Statements() {
		if !strings.Contains(stmt.SQL, marker) {
			continue
		}
		if stmt.Count != 1 || len(stmt.Args) != 1 {
			t.Fatalf("expected one captured movie statement, got %+v", stmt)
		}
		var raw []byte
		if err := db.QueryRowContext(t.Context(), "EXPLAIN (ANALYZE, FORMAT JSON) "+stmt.SQL, stmt.Args[0]...).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		type node struct {
			Relation string  `json:"Relation Name"`
			Index    string  `json:"Index Name"`
			Loops    float64 `json:"Actual Loops"`
			Rows     float64 `json:"Actual Rows"`
			Rejected float64 `json:"Rows Removed by Filter"`
			Plans    []node
		}
		var plan []struct{ Plan node }
		if err := json.Unmarshal(raw, &plan); err != nil || len(plan) != 1 {
			t.Fatalf("invalid PostgreSQL plan %s: %v", raw, err)
		}
		var movieReads float64
		var usedNameIndex bool
		var visit func(node)
		visit = func(n node) {
			if n.Index == "catalog_titles_latest_movie_label" && n.Loops > 0 {
				usedNameIndex = true
			}
			if n.Relation == "catalog_titles" {
				movieReads += n.Loops * (n.Rows + n.Rejected)
			}
			for _, child := range n.Plans {
				visit(child)
			}
		}
		visit(plan[0].Plan)
		if !usedNameIndex || movieReads > 64 {
			t.Fatalf("labelled movies should seek allowed names and grant keys, got %.0f title reads with name index used=%t in %s",
				movieReads, usedNameIndex, raw)
		}
		seen++
	}
	if seen != want {
		t.Fatalf("got %d statements containing %q, want %d", seen, marker, want)
	}
}
