package catalog_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestRestrictedMovieLibraryCountUsesLiveLabelSet(t *testing.T) {
	ctx := t.Context()
	db := openCollectionLibraryCatalogDB(t)
	dialect := store.DialectOf(db)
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
	pg := int(contentrating.EnforceLevelOf("PG"))
	r := int(contentrating.EnforceLevelOf("R"))
	exec(`INSERT INTO catalog_titles(key,type,title,collection_name,show_key,manual_type,manual_library,
		content_rating_rank,browsable,released_ts)
		VALUES (1,'movie','Named','  FEATURED Clips  ',0,'',0,?,1,100),
		       (2,'movie','Unnamed','   ',0,'',0,?,1,100),
		       (3,'movie','Owner collection','Other',0,'',0,?,1,100),
		       (4,'movie','Unshared member','Other',0,'',0,?,1,100),
		       (5,'movie','Tag on show key','Other',50,'',0,?,1,100),
		       (6,'movie','Other manual library','Featured Clips',0,'movie',18,?,1,100),
		       (7,'movie','Over cap','Featured Clips',0,'',0,?,1,100),
		       (8,'movie','Unreleased','Featured Clips',0,'',0,?,1,?),
		       (9,'movie','Unknown release','Featured Clips',0,'',0,?,1,0),
		       (10,'movie','Private collection','Other',0,'',0,?,1,100),
		       (11,'movie','Inherited collection','Other',51,'',0,?,1,100),
		       (12,'movie','Collection on wrong key','Other',52,'',0,?,1,100),
		       (13,'movie','Builtin collection','Other',0,'',0,?,1,100),
		       (14,'movie','Second label','Second Label',0,'',0,?,1,100)`,
		pg, pg, pg, pg, pg, pg, r, pg, now.Add(time.Minute).Unix(), pg, pg, pg, pg, pg, pg)
	exec(`INSERT INTO collections_specs(id,spec_json,owner_user_id,builtin) VALUES
		(71,'{"name":" Featured Clips "}',0,0),(72,'{"name":"Featured Clips"}',42,0),
		(73,'{"name":"Featured Clips"}',0,1),(74,'{"name":"Blocked"}',0,0)`)
	exec(`INSERT INTO collections_members(spec_id,pos,key,shared) VALUES
		(71,0,3,1),(71,1,4,0),(71,2,51,0),(71,3,12,1),(71,4,1,1),(72,0,10,1),
		(73,0,13,1),(74,0,51,1)`)

	filter := core.Filter{Type: core.TypeMovie, ManualLibraryID: 17, MaxContentRating: "PG",
		IncludeCollectionNames: []string{"  FEATURED Clips  "}}
	candidates := []core.RatingKey{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14}
	pinned := false
	check := func(want ...core.RatingKey) {
		t.Helper()
		request, stats := store.WithQueryStats(ctx)
		got, err := c.CountLibraryBrowse(request, filter)
		if err != nil || got != len(want) {
			t.Fatalf("library count = %d, %v, want %d for movies %v", got, err, len(want), want)
		}
		var counts int64
		candidateSet := "library_count_candidates"
		if dialect == store.SQLite {
			candidateSet = "labelled_movies"
		}
		for _, stmt := range stats.Statements() {
			if !strings.Contains(stmt.SQL, "SELECT COUNT(*) FROM "+candidateSet) {
				continue
			}
			counts += stmt.Count
			if !strings.Contains(stmt.SQL, candidateSet+" AS MATERIALIZED") ||
				strings.Contains(stmt.SQL, "catalog_owner_tags ot") {
				t.Fatalf("expected a statement-local union of name and grant keys: %s", stmt.SQL)
			}
			if dialect == store.Postgres {
				usesIndexedNames := strings.Contains(stmt.SQL, "LOWER(BTRIM(t.collection_name))=names.name")
				if usesIndexedNames != !pinned {
					t.Fatalf("movie-name index bounds with pin present=%v: %s", pinned, stmt.SQL)
				}
			}
		}
		if counts != 1 {
			t.Fatalf("executed %d exact library counts, want 1", counts)
		}
		keyFilter := filter
		keyFilter.IncludeKeys = candidates
		matched, err := c.MatchTitleKeys(ctx, keyFilter)
		if err != nil || len(matched) != got {
			t.Fatalf("matched movies = %v, %v, want %v", matched, err, want)
		}
		for _, key := range want {
			if !matched[key] {
				t.Errorf("movie %d missing from matches %v", key, matched)
			}
		}
	}
	check(1, 3) // The unnamed movie doesn't carry the label.
	exec(`INSERT INTO catalog_owner_tags(key,tag) VALUES(?,'featured clips')`, core.PluginKeyOffset+1)
	check(1, 3) // Nor does a tag outside the movie library change that.
	exec(`INSERT INTO catalog_owner_tags(key,tag) VALUES (1,'featured clips'),(50,'featured clips')`)
	check(1, 3, 5) // The name and tag overlap on movie 1 and count it once.
	exec(`UPDATE collections_members SET shared=1 WHERE spec_id=71 AND key=4`)
	check(1, 3, 4, 5)
	exec(`UPDATE catalog_titles SET manual_library=17 WHERE key=6`)
	check(1, 3, 4, 5, 6)
	c.SetNow(func() time.Time { return now.Add(2 * time.Minute) })
	check(1, 3, 4, 5, 6, 8)
	exec(`DELETE FROM catalog_owner_tags WHERE tag='featured clips'`)
	check(1, 3, 4, 6, 8) // The tag-only movie drops out.
	exec(`UPDATE collections_members SET shared=0 WHERE spec_id=71 AND key=3`)
	check(1, 4, 6, 8)

	exec(`UPDATE collections_members SET shared=1 WHERE spec_id=71 AND key=51`)
	filter.IncludeCollectionNames = append(filter.IncludeCollectionNames, " Second Label ")
	check(1, 4, 6, 8, 11, 14)
	filter.ExcludeCollectionNames = []string{" Blocked "}
	exec(`INSERT INTO catalog_owner_tags(key,tag) VALUES (1,'blocked')`)
	check(4, 6, 8, 14)
	exec(`DELETE FROM catalog_owner_tags WHERE tag='blocked'`)
	exec(`UPDATE collections_members SET shared=0 WHERE spec_id=74 AND key=51`)
	check(1, 4, 6, 8, 11, 14)

	// A pinned movie with an unknown release still has to pass the view's
	// name rule. The PostgreSQL movie-name index cannot supply this row.
	exec(`CREATE TABLE IF NOT EXISTS resolver_pins(rating_key BIGINT PRIMARY KEY, release_id TEXT NOT NULL,
		release_json TEXT NOT NULL, pinned_at BIGINT NOT NULL)`)
	exec(`INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at) VALUES (9,'test','{}',1)`)
	pinned = true
	c.SetPlaybackPins(func(key core.RatingKey) bool { return key == 9 })
	check(1, 4, 6, 8, 9, 11, 14)
	exec(`DELETE FROM resolver_pins WHERE rating_key=9`)
	pinned = false
	c.SetPlaybackPins(func(core.RatingKey) bool { return false })
	check(1, 4, 6, 8, 11, 14)
}

func TestRestrictedShowLibraryCountMatchesLiveAdmission(t *testing.T) {
	ctx := t.Context()
	db := openCollectionLibraryCatalogDB(t)
	c, err := catalog.New(db, nil, config.Catalog{}, nil, catalog.WithLibraryPolicies(catalog.LibraryPolicies{
		ShowRules: []core.LibraryExclusion{{
			Name: "Hide French series", Match: "all", Scope: core.VisibilityEverywhere,
			Rules: []core.CollectionRule{{Field: "language", Op: "is", Value: json.RawMessage(`"fr"`)}},
		}},
	}))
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
	old := now.Add(-72 * time.Hour).Unix()
	recent := now.Add(-time.Hour).Unix()
	future := now.Add(time.Hour).Unix()
	pg := int(contentrating.EnforceLevelOf("TV-PG"))
	mature := int(contentrating.EnforceLevelOf("TV-MA"))
	var candidates []core.RatingKey
	for i, show := range []struct {
		name, collection, language string
		released, lastAir          int64
		ratingRank, manualLibrary  int
	}{
		{"Settled", "", "en", old, old, pg, 0},
		{"Aired season", "", "en", old, 0, pg, 0},
		{"Awaiting first episode", "", "en", old, 0, pg, 0},
		{"Recent premiere", "", "en", recent, 0, pg, 0},
		{"This manual library", "", "en", old, 0, pg, 17},
		{"Other manual library", "", "en", old, 0, pg, 18},
		{"Hidden by owner tag", "", "en", old, old, pg, 0},
		{"Hidden by shared owner collection", "Other", "en", old, old, pg, 0},
		{"Hidden by inherited rules", "", "fr", old, old, pg, 0},
		{"Over cap", "", "en", old, old, mature, 0},
		{"Future title", "", "en", now.Add(48 * time.Hour).Unix(), old, pg, 0},
		{"Unknown release", "", "en", 0, old, pg, 0},
		{"Hidden by collection name", "  HIDDEN  ", "en", old, old, pg, 0},
		{"Private collection member", "Other", "en", old, old, pg, 0},
	} {
		key := core.ShowKey(int64(i + 1))
		manualType := ""
		if show.manualLibrary != 0 {
			manualType = "show"
		}
		exec(`INSERT INTO catalog_titles(key,type,title,collection_name,language,released_ts,last_air_ts,
			content_rating_rank,manual_type,manual_library,browsable,detail)
			VALUES (?,'show',?,?,?,?,?,?,?,?,1,1)`, key, show.name, show.collection, show.language,
			show.released, show.lastAir, show.ratingRank, manualType, show.manualLibrary)
		candidates = append(candidates, key)
	}
	exec(`INSERT INTO catalog_titles(key,type,show_key,season,released_ts) VALUES (?,'season',?,1,?)`, core.SeasonKey(2, 1), core.ShowKey(2), old)
	exec(`INSERT INTO catalog_titles(key,type,show_key,season,episode,released_ts) VALUES
		(?,'episode',?,1,1,?),(?,'episode',?,1,1,?)`, core.EpisodeKey(3, 1, 1), core.ShowKey(3), future, core.EpisodeKey(4, 1, 1), core.ShowKey(4), recent)
	exec(`CREATE TABLE IF NOT EXISTS availability_releases(rating_key BIGINT NOT NULL,state TEXT NOT NULL)`)
	exec(`INSERT INTO catalog_owner_tags(key,tag) VALUES (?,'hidden')`, core.ShowKey(7))
	exec(`INSERT INTO collections_specs(id,spec_json,owner_user_id) VALUES (71,'{"name":" Hidden "}',0),(72,'{"name":"Hidden"}',42)`)
	exec(`INSERT INTO collections_members(spec_id,pos,key,shared) VALUES (71,0,?,1),(72,0,?,1)`, core.ShowKey(8), core.ShowKey(14))

	filter := core.Filter{Type: core.TypeShow, CatalogViewerID: 42, ManualLibraryID: 17, MaxContentRating: "TV-14",
		ExcludeContentRatings: []string{"TV-MA", "NC-17"}, ExcludeCollectionNames: []string{"Hidden"},
		GateShowAired: true, ShowGateCutoff: now.Add(-24 * time.Hour).Unix()}
	check := func(want ...int64) {
		t.Helper()
		filter.GateNow = now.Unix()
		request, stats := store.WithQueryStats(ctx)
		total, err := c.CountLibraryBrowse(request, filter)
		if err != nil || total != len(want) {
			t.Fatalf("library count = %d, %v, want %d for shows %v", total, err, len(want), want)
		}
		var counts int64
		for _, stmt := range stats.Statements() {
			if !strings.Contains(stmt.SQL, "SELECT COUNT(*) FROM catalog_titles t") {
				continue
			}
			counts += stmt.Count
			if !strings.Contains(stmt.SQL, "_tags AS MATERIALIZED") ||
				!strings.Contains(stmt.SQL, "_members AS MATERIALIZED") ||
				strings.Contains(stmt.SQL, "catalog_owner_tags ot") {
				t.Fatalf("expected statement-local deny tags and shared members: %s", stmt.SQL)
			}
		}
		if counts != 1 {
			t.Fatalf("executed %d exact library counts, want 1", counts)
		}
		keyFilter := filter
		keyFilter.IncludeKeys = candidates
		matched, err := c.MatchTitleKeys(ctx, keyFilter)
		if err != nil || len(matched) != total {
			t.Fatalf("matched shows = %v, %v, want %d matches", matched, err, total)
		}
		for _, id := range want {
			if !matched[core.ShowKey(id)] {
				t.Errorf("show %d missing from matches %v", id, matched)
			}
		}
	}
	check(1, 2, 5, 14)
	exec(`INSERT INTO availability_releases(rating_key,state) VALUES (?,'verified')`, core.EpisodeKey(4, 1, 1))
	check(1, 2, 4, 5, 14)
	now = now.Add(2 * time.Hour)
	check(1, 2, 3, 4, 5, 14)
	exec(`DELETE FROM catalog_owner_tags WHERE key=? AND tag='hidden'`, core.ShowKey(7))
	exec(`UPDATE collections_members SET shared=0 WHERE spec_id=71`)
	check(1, 2, 3, 4, 5, 7, 8, 14)
	exec(`INSERT INTO catalog_owner_tags(key,tag) VALUES (?,'hidden')`, core.ShowKey(1))
	exec(`DELETE FROM availability_releases WHERE rating_key=?`, core.EpisodeKey(4, 1, 1))
	exec(`UPDATE catalog_titles SET manual_library=18 WHERE key=?`, core.ShowKey(5))
	check(2, 3, 7, 8, 14)
}
