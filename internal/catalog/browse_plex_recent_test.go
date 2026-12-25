package catalog_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plexmeta"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPostgresPlexHomeRecentlyAddedRestrictedMovies(t *testing.T) {
	ctx := core.WithExactListingTotal(t.Context())
	db := openCollectionLibraryCatalogDB(t)
	if store.DialectOf(db) != store.Postgres {
		t.Skip("PostgreSQL restricted Plex Recently Added")
	}
	c, err := catalog.New(db, nil, config.Catalog{}, nil, catalog.WithSaferRatingSQL(plexmeta.RatingSQL{}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	now := time.Unix(1_800_000_000, 0)
	c.SetNow(func() time.Time { return now })
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}

	const label = "Featured Clips"
	named, tagged, member := core.MovieKey(1), core.MovieKey(2), core.MovieKey(3)
	unnamed, watched, denied := core.MovieKey(4), core.MovieKey(5), core.MovieKey(6)
	mature, future, unknown := core.MovieKey(7), core.MovieKey(8), core.MovieKey(9)
	privateMember, overlay, excluded := core.MovieKey(10), core.MovieKey(11), core.MovieKey(12)
	for _, movie := range []struct {
		key        core.RatingKey
		collection string
		rating     string
		released   int64
	}{
		{named, "  FEATURED CLIPS  ", "PG", now.Unix() - 10},
		{tagged, "Other", "PG", now.Unix() - 10},
		{member, "Other", "PG", -86400},
		{unnamed, "", "PG", now.Unix() - 1},
		{watched, label, "PG", now.Unix() - 1},
		{denied, label, "PG", now.Unix() - 1},
		{mature, label, "R", now.Unix() - 1},
		{future, label, "PG", now.Unix() + 1},
		{unknown, label, "PG", 0},
		{privateMember, "Other", "PG", now.Unix() - 1},
		{overlay, label, "PG", now.Unix() - 1},
		{excluded, label, "PG", now.Unix() - 1},
	} {
		exec(`INSERT INTO catalog_titles(key,type,title,collection_name,content_rating,content_rating_rank,browsable,released_ts)
			VALUES (?,'movie','Movie',?,?,?,1,?)`, movie.key, movie.collection, movie.rating,
			int(contentrating.EnforceLevelOf(movie.rating)), movie.released)
	}
	exec(`INSERT INTO catalog_titles(key,type,title,collection_name,content_rating,content_rating_rank,browsable,released_ts)
		SELECT CAST(? AS BIGINT)+n,'movie','Unlabelled movie','Other','PG',?,1,?
		FROM generate_series(1,2048) n`, core.MovieKey(1000), int(contentrating.EnforceLevelOf("PG")), now.Unix()-1)
	parent := core.ShowKey(1)
	exec(`UPDATE catalog_titles SET show_key=? WHERE key=?`, parent, tagged)
	exec(`INSERT INTO catalog_owner_tags(key,tag) VALUES (?,'featured clips'),(?,'hidden'),(?,'featured clips')`,
		parent, denied, core.PluginKeyOffset+1)
	exec(`INSERT INTO collections_specs(id,spec_json,owner_user_id) VALUES
		(71,'{"name":" Featured Clips "}',0),(72,'{"name":"Featured Clips"}',42)`)
	exec(`INSERT INTO collections_members(spec_id,pos,key) VALUES (71,0,?),(71,1,?),(71,2,?),(72,0,?)`,
		named, member, member, privateMember)
	exec(`INSERT INTO state_watch(user_id,rating_key,view_count) VALUES (2,?,1)`, watched)
	const guid = "plex://movie/aaaaaaaaaaaaaaaaaaaaaaaa"
	exec(`INSERT INTO plexguid_mappings(rating_key,guid,checked_at) VALUES (?,?,?)`, overlay, guid, time.Now().Unix())
	exec(`INSERT INTO plexguid_verified(rating_key,guid) VALUES (?,?)`, overlay, guid)
	exec(`INSERT INTO plexguid_identity(rating_key,guid,tmdb,credits_rule) VALUES (?,?,?,2)`, overlay, guid, overlay.TMDB())
	exec(`INSERT INTO plexmeta_titles(rating_key,guid,payload,fetched_at,rating_level) VALUES (?,?,'{}',?,?)`,
		overlay, guid, now.Unix(), int(contentrating.EnforceLevelOf("R")))

	unwatched := true
	q := core.BrowseQuery{Filter: core.Filter{
		Type: core.TypeMovie, KnownAddedDate: true, MaxContentRating: "PG", SaferPlexRating: true,
		IncludeCollectionNames: []string{label}, ExcludeCollectionNames: []string{"Hidden"},
		ExcludeKeys: []core.RatingKey{excluded}, Group: &core.FilterGroup{UserID: 2, Unwatched: &unwatched},
	}, Sort: core.SortAdded, Desc: true, Limit: 2}
	check := func(offset, total int, want ...core.RatingKey) *store.QueryStats {
		t.Helper()
		q.Offset = offset
		measured, stats := store.WithQueryStats(core.WithPlexHomeRecentlyAdded(ctx))
		page, err := c.Browse(measured, q)
		if err != nil {
			t.Fatal(err)
		}
		var got []core.RatingKey
		for _, item := range page.Items {
			got = append(got, item.Key)
		}
		if !slices.Equal(got, want) || !page.TotalExact || page.Total != total {
			t.Fatalf("offset %d: keys %v, total %d (exact %t), want %v and exact total %d",
				offset, got, page.Total, page.TotalExact, want, total)
		}
		var counts, pages int64
		for _, stmt := range stats.Statements() {
			if !strings.Contains(stmt.SQL, "recent_labelled AS MATERIALIZED") {
				continue
			}
			if strings.Contains(stmt.SQL, "recent_page AS") {
				pages += stmt.Count
			} else {
				counts += stmt.Count
			}
		}
		wantPages := int64(0)
		if offset < total {
			wantPages = 1
		}
		if counts != 1 || pages != wantPages {
			t.Fatalf("offset %d: got %d set-based counts and %d pages, want 1 count and %d pages", offset, counts, pages, wantPages)
		}
		return stats
	}
	exec(`ANALYZE catalog_titles`)
	store.CaptureStatementArgs(true)
	defer store.CaptureStatementArgs(false)
	assertPostgresMovieLabelPlan(t, db, check(0, 3, named, tagged), "recent_labelled AS MATERIALIZED", 2)
	// Recently Released uses the same live grants, but pages by release date
	// without requesting a count or the Plex-specific source marker.
	released := q
	released.NoTotal, released.Sort, released.Filter.KnownAddedDate = true, core.SortReleased, false
	checkReleased := func(offset int, want ...core.RatingKey) *store.QueryStats {
		t.Helper()
		released.Offset = offset
		measured, stats := store.WithQueryStats(t.Context())
		page, err := c.Browse(measured, released)
		if err != nil {
			t.Fatal(err)
		}
		var got []core.RatingKey
		for _, item := range page.Items {
			got = append(got, item.Key)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("released offset %d got %v want %v", offset, got, want)
		}
		return stats
	}
	assertPostgresMovieLabelPlan(t, db, checkReleased(0, named, tagged), "recent_labelled AS MATERIALIZED", 1)
	checkReleased(2, member)
	check(2, 3, member)
	check(3, 3)
	exec(`UPDATE collections_members SET shared=0 WHERE spec_id=71 AND key=?`, member)
	check(2, 2)
	checkReleased(2)
	exec(`DELETE FROM catalog_owner_tags WHERE key=?`, parent)
	check(0, 1, named)
	exec(`DELETE FROM catalog_owner_tags WHERE key=?`, core.PluginKeyOffset+1)
	check(0, 1, named)
	checkReleased(0, named)
	exec(`DROP INDEX catalog_titles_latest_movie_label`)
	checkReleased(0, named)
	check(0, 1, named)
}
