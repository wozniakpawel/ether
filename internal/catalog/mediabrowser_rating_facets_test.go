package catalog_test

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestMediaBrowserRatingFacetsMatchLiveLabelGrants(t *testing.T) {
	ctx := store.WithCatalogueRead(t.Context())
	db := openCollectionLibraryCatalogDB(t)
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
	g := int(contentrating.EnforceLevelOf("G"))
	pg := int(contentrating.EnforceLevelOf("PG"))
	r := int(contentrating.EnforceLevelOf("R"))
	exec(`INSERT INTO catalog_titles(key,type,title,collection_name,show_key,manual_type,manual_library,
		content_rating,content_rating_rank,browsable,released_ts)
		VALUES (1,'movie','Named','  FEATURED Clips  ',0,'',0,'PG',?,1,100),
		       (2,'movie','Unnamed','  ',0,'',0,'G',?,1,100),
		       (3,'movie','Shared owner member','Other',0,'',0,'de/6',?,1,100),
		       (4,'movie','Unshared owner member','Other',0,'',0,'G',?,1,100),
		       (5,'movie','Inherited tag','Other',50,'',0,'PG',?,1,100),
		       (6,'movie','Other manual library','Featured Clips',0,'movie',18,'PG',?,1,100),
		       (7,'movie','Over cap','Featured Clips',0,'',0,'R',?,1,100),
		       (8,'movie','Unreleased','Featured Clips',0,'',0,'PG',?,1,?),
		       (9,'movie','Private member','Other',0,'',0,'G',?,1,100),
		       (10,'movie','Built-in member','Other',0,'',0,'G',?,1,100),
		       (11,'movie','No display rating','Featured Clips',0,'',0,'',?,1,100),
		       (12,'movie','Direct tag','Other',0,'',0,'de/6',?,1,100)`,
		pg, g, pg, g, pg, pg, r, pg, now.Add(time.Hour).Unix(), g, g, pg, pg)
	exec(`INSERT INTO collections_specs(id,spec_json,owner_user_id,builtin) VALUES
		(71,'{"name":" Featured Clips "}',0,0),
		(72,'{"name":"Featured Clips"}',42,0),
		(73,'{"name":"Featured Clips"}',0,1)`)
	exec(`INSERT INTO collections_members(spec_id,pos,key,shared)
		VALUES (71,0,3,1),(71,1,4,0),(72,0,9,1),(73,0,10,1)`)

	filter := core.Filter{Type: core.TypeMovie, ManualLibraryID: 17, MaxContentRating: "PG",
		IncludeCollectionNames: []string{"  FEATURED Clips  "}, ExcludeCollectionNames: []string{"Hidden"}}
	value := func(key string, count int) core.FacetValue {
		return core.FacetValue{Key: key, Title: key, Count: count}
	}
	check := func(want ...core.FacetValue) {
		t.Helper()
		request, stats := store.WithQueryStats(ctx)
		got, err := c.MediaBrowserFacetFilter(request, filter, "contentRating")
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("rating facets = %v, %v, want %v", got, err, want)
		}
		generic, err := c.FacetFilter(ctx, filter, "contentRating")
		if err != nil || !reflect.DeepEqual(got, generic) {
			t.Fatalf("generic rating facets = %v, %v, optimized = %v", generic, err, got)
		}
		if store.DialectOf(db) == store.SQLite {
			var reads int64
			for _, stmt := range stats.Statements() {
				if strings.Contains(stmt.SQL, "SELECT t.content_rating, COUNT(*)") {
					if !strings.HasPrefix(stmt.SQL, "WITH movie_allow_tags AS MATERIALIZED") ||
						!strings.Contains(stmt.SQL, "FROM labelled_movies candidate CROSS JOIN catalog_titles t NOT INDEXED ON t.key=candidate.key") {
						t.Fatalf("expected one rating read driven by live label grants, got %s", stmt.SQL)
					}
					reads += stmt.Count
				}
			}
			if reads != 1 {
				t.Fatalf("rating reads = %d, want 1", reads)
			}
		}
	}
	check(value("PG", 1), value("de/6", 1))
	exec(`INSERT INTO catalog_owner_tags(key,tag) VALUES(?,'featured clips')`, core.PluginKeyOffset+1)
	check(value("PG", 1), value("de/6", 1))
	exec(`INSERT INTO catalog_owner_tags(key,tag) VALUES
		(1,'featured clips'),(50,'featured clips'),(12,'featured clips'),(12,'hidden')`)
	check(value("PG", 2), value("de/6", 1))
	exec(`DELETE FROM catalog_owner_tags WHERE key=12 AND tag='hidden'`)
	exec(`UPDATE collections_members SET shared=1 WHERE spec_id=71 AND key=4`)
	check(value("G", 1), value("PG", 2), value("de/6", 2))
	exec(`DELETE FROM catalog_owner_tags WHERE tag='featured clips'`)
	exec(`UPDATE collections_members SET shared=0 WHERE spec_id=71 AND key=3`)
	check(value("G", 1), value("PG", 1))
}
