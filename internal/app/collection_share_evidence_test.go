package app

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestCollectionShareEvidenceIncludesNonBrowsableMembers(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	cat, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cat.Close)
	policy, err := safety.New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	policy.SetOwnerTags(cat)
	policy.SetPlexShare(func(*core.User) safety.PlexShare {
		return safety.PlexShare{FilterMovies: "label=Kids", FilterTelevision: "label!=Kids"}
	})
	viewer := &core.User{ID: 2}
	for _, title := range []core.Title{
		{Key: core.MovieKey(1), IDs: core.IDs{TMDB: 1}, Type: core.TypeMovie, Title: "Allowed"},
		{Key: core.MovieKey(2), IDs: core.IDs{TMDB: 2}, Type: core.TypeMovie, Title: "Excluded", CollectionName: "Other"},
	} {
		if err := cat.UpsertDetailedTitle(ctx, title); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, "UPDATE catalog_titles SET browsable=0 WHERE key=?", core.MovieKey(1)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO catalog_owner_tags(key,tag) VALUES(?,'kids')", core.MovieKey(1)); err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for id := int64(1); id <= 20; id++ {
		plain := 1
		if id == 2 {
			plain = -1 // A legacy build has no published membership fact.
		}
		if _, err := db.ExecContext(ctx, "INSERT INTO collections_specs(id,spec_json,members_plain) VALUES(?,'{}',?)", id, plain); err != nil {
			t.Fatal(err)
		}
		key := core.MovieKey(2)
		if id == 1 {
			key = core.MovieKey(1)
		}
		if _, err := db.ExecContext(ctx, "INSERT INTO collections_members(spec_id,pos,key,shared) VALUES(?,0,?,1)", id, key); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	for _, size := range []int{2, len(ids)} {
		measured, stats := store.WithQueryStats(ctx)
		excluded, err := policy.CollectionsExcludedByShareLabels(measured, viewer, core.TypeMovie, ids[:size])
		if err != nil || len(excluded) != size-2 || excluded[1] || excluded[2] {
			t.Fatalf("%d specs: exclusions %v, err %v", size, excluded, err)
		}
		if got := stats.Queries(); got > 1 {
			t.Fatalf("%d specs: share evidence used %d statements", size, got)
		}
	}
}

func TestCollectionShareEvidenceTracksLiveOwnerMembership(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	cat, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cat.Close)
	policy, err := safety.New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	policy.SetOwnerTags(cat)
	policy.SetPlexShare(func(*core.User) safety.PlexShare {
		return safety.PlexShare{FilterMovies: "label=Family|label!=Hidden"}
	})
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	for i, name := range []string{"Other", "", "Family"} {
		id := int64(i + 1)
		if err := cat.UpsertDetailedTitle(ctx, core.Title{
			Key: core.MovieKey(id), IDs: core.IDs{TMDB: id}, Type: core.TypeMovie, Title: "Member", CollectionName: name,
		}); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO collections_specs(id,owner_user_id,builtin,spec_json,members_plain) VALUES
		(1,0,0,'{}',1),(2,0,0,'{}',1),(3,0,0,'{}',-1),(4,0,0,'{}',1),
		(5,0,0,'{"name":" Family "}',1),(6,0,0,'{"name":"Hidden"}',1),
		(7,9,0,'{"name":"Family"}',1),(8,0,1,'{"name":"Family"}',1)`)
	exec(`INSERT INTO collections_members(spec_id,pos,key,shared) VALUES
		(1,0,?,1),(2,0,?,1),(3,0,?,1),(4,0,?,1),(5,0,?,1),(6,0,?,1),(7,0,?,1),(8,0,?,1)`,
		core.MovieKey(1), core.MovieKey(2), core.MovieKey(1), core.MovieKey(3),
		core.MovieKey(1), core.MovieKey(3), core.MovieKey(1), core.MovieKey(1))
	// Another title's tag says nothing about a title without a name.
	exec(`INSERT INTO catalog_owner_tags(key,tag) VALUES (?,'family')`, core.MovieKey(99))
	viewer := &core.User{ID: 2}
	check := func(want ...int64) {
		t.Helper()
		ids := []int64{1, 2, 3, 4, 1}
		excluded, err := policy.CollectionsExcludedByShareLabels(ctx, viewer, core.TypeMovie, ids)
		if err != nil || len(excluded) != len(want) {
			t.Fatalf("excluded = %v, want %v: %v", excluded, want, err)
		}
		for _, id := range want {
			if !excluded[id] {
				t.Errorf("collection %d was not excluded", id)
			}
		}
		for _, id := range ids[:4] {
			single, err := policy.CollectionsExcludedByShareLabels(ctx, viewer, core.TypeMovie, []int64{id})
			if err != nil || single[id] != excluded[id] {
				t.Fatalf("collection %d single exclusion = %v, batch = %v: %v", id, single, excluded, err)
			}
		}
	}
	check(2, 4)
	exec(`UPDATE collections_members SET shared=0 WHERE spec_id IN (5,6)`)
	check(1, 2)
	exec(`DELETE FROM catalog_owner_tags WHERE tag='family'`)
	check(1, 2)
	exec(`INSERT INTO catalog_owner_tags(key,tag) VALUES (?,'family')`, core.MovieKey(2))
	check(1)
}
