package catalog

import (
	"encoding/json"
	"maps"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestCollectionMemberPresenceMatchesCounts(t *testing.T) {
	c := newChunkTestCatalog(t)
	t.Cleanup(c.Close)
	ctx := t.Context()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c.SetNow(func() time.Time { return now })
	mirror := NewMirror(c.db, func() time.Time { return now })
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := c.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TABLE collections_members (
		spec_id BIGINT NOT NULL, pos INTEGER NOT NULL, key BIGINT NOT NULL, shared INTEGER NOT NULL,
		PRIMARY KEY (spec_id,pos))`)
	exec(`CREATE INDEX collections_members_profile_lookup ON collections_members(spec_id,key,shared)`)
	const released, blocked, future, digital, adult, series = 1, 2, 3, 4, 5, 6
	for _, title := range []core.Title{
		{Key: core.MovieKey(released), Type: core.TypeMovie, Released: now.Add(-time.Hour), ContentRating: "PG"},
		{Key: core.MovieKey(blocked), Type: core.TypeMovie, Released: now.Add(-time.Hour), ContentRating: "R"},
		{Key: core.MovieKey(future), Type: core.TypeMovie, Released: now.Add(time.Hour), ContentRating: "PG"},
		{Key: core.MovieKey(digital), Type: core.TypeMovie, Released: now.Add(time.Hour), ContentRating: "PG"},
		{Key: core.MovieKey(adult), Type: core.TypeMovie, Released: now.Add(-time.Hour), ContentRating: "PG", Adult: true},
		{Key: core.ShowKey(series), Type: core.TypeShow, Released: now.Add(-time.Hour), ContentRating: "TV-PG"},
	} {
		title.Title = "Collection candidate"
		if err := c.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO catalog_home_release(key,checked,earliest_ts,attempted_at) VALUES(?,1,?,?)`,
		core.MovieKey(digital), now.Add(-time.Hour).Unix(), now.Unix())
	exec(`INSERT INTO catalog_owner_tags(key,tag) VALUES (?,'kids'), (?,'kids'), (?,'kids'), (?,'kids')`,
		core.MovieKey(released), core.MovieKey(blocked), core.MovieKey(future), core.ShowKey(series))
	exec(`INSERT INTO collections_members(spec_id,pos,key,shared) VALUES
		(1,0,?,1),(1,1,?,1),(1,2,?,0),(1,3,?,1),(1,4,?,1),
		(2,0,?,0),(3,0,?,1),(4,0,?,1),(5,0,?,1),(7,0,?,1)`,
		core.MovieKey(blocked), core.MovieKey(future), core.MovieKey(released), core.MovieKey(released), core.MovieKey(released),
		core.MovieKey(released), core.MovieKey(digital), core.MovieKey(future), core.MovieKey(adult), core.ShowKey(series))

	ids := []int64{1, 2, 3, 4, 5, 6, 7, 1}
	filter := core.Filter{Type: core.TypeMovie, LocalOnly: true, MaxContentRating: "PG", RequireViewerTags: []string{"kids"}}
	check := func(want map[int64]int) {
		t.Helper()
		counts, err := c.CollectionMemberCounts(ctx, filter, ids)
		if err != nil || !maps.Equal(counts, want) {
			t.Fatalf("visible counts = %v, want %v: %v", counts, want, err)
		}
		presence, err := c.CollectionMemberPresence(ctx, filter, ids)
		for id, n := range want {
			want[id] = min(n, 1)
		}
		if err != nil || !maps.Equal(presence, want) {
			t.Fatalf("visible presence = %v, want %v: %v", presence, want, err)
		}
	}
	check(map[int64]int{1: 1, 2: 0, 3: 0, 4: 0, 5: 0, 6: 0, 7: 0})

	heads, err := mirror.CollectionMemberHeads(ctx, ids, 0, false)
	if err != nil || heads[1].Count != 4 || heads[2].Count != 1 || heads[3].Count != 1 {
		t.Fatalf("released counts = %+v: %v", heads, err)
	}
	wantReleased := map[int64]int{1: 1, 2: 1, 3: 1, 4: 0, 5: 0, 6: 0, 7: 1}
	presence, err := mirror.CollectionReleasedMemberPresence(ctx, ids)
	if err != nil || !maps.Equal(presence, wantReleased) {
		t.Fatalf("released presence = %v, want %v: %v", presence, wantReleased, err)
	}

	exec(`UPDATE collections_members SET shared=0 WHERE spec_id=1 AND key=?`, core.MovieKey(released))
	exec(`UPDATE collections_members SET shared=1 WHERE spec_id=2`)
	check(map[int64]int{1: 0, 2: 1, 3: 0, 4: 0, 5: 0, 6: 0, 7: 0})
	exec(`DELETE FROM catalog_owner_tags WHERE key=?`, core.MovieKey(released))
	check(map[int64]int{1: 0, 2: 0, 3: 0, 4: 0, 5: 0, 6: 0, 7: 0})
	exec(`DELETE FROM catalog_home_release WHERE key=?`, core.MovieKey(digital))
	wantReleased[3] = 0
	presence, err = mirror.CollectionReleasedMemberPresence(ctx, ids)
	if err != nil || !maps.Equal(presence, wantReleased) {
		t.Fatalf("released presence after revocation = %v, want %v: %v", presence, wantReleased, err)
	}
}

func TestCollectionMemberCountsCapDistinctAdmittedKeys(t *testing.T) {
	c := newChunkTestCatalog(t)
	t.Cleanup(c.Close)
	ctx := t.Context()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := c.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TABLE collections_members (
		spec_id BIGINT NOT NULL, pos INTEGER NOT NULL, key BIGINT NOT NULL, shared INTEGER NOT NULL,
		PRIMARY KEY (spec_id,pos))`)
	exec(`CREATE INDEX collections_members_profile_lookup ON collections_members(spec_id,key,shared)`)
	upsertGenreMovies(t, ctx, c, 1028)
	// The first two keys fail different parts of admission. Duplicate rows
	// cannot consume slots, and an unshared row cannot hide a shared copy.
	exec(`UPDATE catalog_titles SET adult=1 WHERE key=?`, core.MovieKey(1))
	exec(`INSERT INTO collections_members(spec_id,pos,key,shared)
		SELECT 1, CAST(row_number() OVER (ORDER BY key) AS INTEGER), key, CASE WHEN key=? THEN 0 ELSE 1 END
		FROM catalog_titles`, core.MovieKey(2))
	exec(`WITH RECURSIVE positions(n) AS (SELECT 2000 UNION ALL SELECT n+1 FROM positions WHERE n<3099)
		INSERT INTO collections_members(spec_id,pos,key,shared) SELECT 1,n,?,1 FROM positions`, core.MovieKey(3))
	exec(`INSERT INTO collections_members(spec_id,pos,key,shared) VALUES (1,3100,?,0),(2,0,?,1),(2,1,?,0)`,
		core.MovieKey(3), core.MovieKey(3), core.MovieKey(2))
	check := func(wantFirst int) {
		t.Helper()
		counts, err := c.CollectionMemberCounts(ctx, core.Filter{Type: core.TypeMovie, LocalOnly: true}, []int64{1, 2, 3, 1})
		want := map[int64]int{1: wantFirst, 2: 1, 3: 0}
		if err != nil || !maps.Equal(counts, want) {
			t.Fatalf("visible counts = %v, want %v: %v", counts, want, err)
		}
	}
	check(1025)
	exec(`UPDATE collections_members SET shared=0 WHERE spec_id=1 AND key=?`, core.MovieKey(3))
	exec(`DELETE FROM collections_members WHERE spec_id=1 AND key=?`, core.MovieKey(4))
	check(1024)
}

func TestCollectionMemberLabelPresenceTracksLiveGrants(t *testing.T) {
	c := newChunkTestCatalog(t)
	t.Cleanup(c.Close)
	ctx := t.Context()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := c.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TABLE collections_members (
		spec_id BIGINT NOT NULL, pos INTEGER NOT NULL, key BIGINT NOT NULL, shared INTEGER NOT NULL,
		PRIMARY KEY (spec_id,pos))`)
	exec(`CREATE INDEX collections_members_profile_lookup ON collections_members(spec_id,key,shared)`)
	upsertGenreMovies(t, ctx, c, 4)
	named, tagged, shared, denied := core.MovieKey(1), core.MovieKey(2), core.MovieKey(3), core.MovieKey(4)
	exec(`UPDATE catalog_titles SET collection_name=' Family ' WHERE key=? OR key=?`, named, denied)
	exec(`INSERT INTO catalog_owner_tags(key,tag) VALUES (?,'family'),(?,'hidden')`, tagged, denied)
	exec(`INSERT INTO collections_members(spec_id,pos,key,shared) VALUES
		(1,0,?,1),(1,1,?,1),(2,0,?,1),(2,1,?,1),(3,0,?,0),(4,0,?,1),(5,0,?,1)`,
		tagged, denied, denied, tagged, named, named, shared)
	ids := []int64{1, 2, 3, 4, 5, 1}
	filter := core.Filter{Type: core.TypeMovie, LocalOnly: true, IncludeCollectionNames: []string{"FAMILY"}, ExcludeCollectionNames: []string{"hidden"}}
	check := func(want map[int64]int) {
		t.Helper()
		presence, err := c.CollectionMemberPresence(ctx, filter, ids)
		if err != nil || !maps.Equal(presence, want) {
			t.Fatalf("visible presence = %v, want %v: %v", presence, want, err)
		}
		for id, expected := range want {
			single, err := c.CollectionMemberPresence(ctx, filter, []int64{id})
			if err != nil || single[id] != expected {
				t.Fatalf("collection %d single presence = %v, want %d: %v", id, single, expected, err)
			}
		}
	}
	check(map[int64]int{1: 1, 2: 1, 3: 0, 4: 1, 5: 0})
	exec(`DELETE FROM catalog_owner_tags WHERE key=? AND tag='family'`, tagged)
	// A title without a collection name doesn't carry the label, whether or
	// not another title has it as a tag.
	check(map[int64]int{1: 0, 2: 0, 3: 0, 4: 1, 5: 0})
	exec(`UPDATE catalog_titles SET collection_name='Family' WHERE key=?`, tagged)
	check(map[int64]int{1: 1, 2: 1, 3: 0, 4: 1, 5: 0})
}

func TestPostgresCollectionPresenceStopsAtFirstMember(t *testing.T) {
	c := newChunkTestCatalog(t)
	t.Cleanup(c.Close)
	if store.DialectOf(c.db) != store.Postgres {
		t.Skip("PostgreSQL execution plan")
	}
	ctx := t.Context()
	if _, err := c.db.ExecContext(ctx, `CREATE TABLE collections_members (
		spec_id BIGINT NOT NULL, pos INTEGER NOT NULL, key BIGINT NOT NULL, shared INTEGER NOT NULL,
		PRIMARY KEY (spec_id,pos))`); err != nil {
		t.Fatal(err)
	}
	upsertGenreMovies(t, ctx, c, 256)
	if _, err := c.db.ExecContext(ctx, `INSERT INTO collections_members(spec_id,pos,key,shared)
		SELECT 1, CAST(row_number() OVER (ORDER BY key) AS INTEGER), key, 1 FROM catalog_titles`); err != nil {
		t.Fatal(err)
	}

	check := func(sharedOnly bool, where string, args ...any) {
		t.Helper()
		var raw []byte
		query := collectionMemberPresenceSQL(c.db, sharedOnly, where)
		if err := c.db.QueryRowContext(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+query, append([]any{"[1]"}, args...)...).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		type node struct {
			Relation string  `json:"Relation Name"`
			Rows     float64 `json:"Actual Rows"`
			Loops    int     `json:"Actual Loops"`
			Plans    []node
		}
		var plan []struct{ Plan node }
		if err := json.Unmarshal(raw, &plan); err != nil || len(plan) != 1 {
			t.Fatalf("plan = %s: %v", raw, err)
		}
		var memberRows float64
		titleVisits := 0
		var visit func(node)
		visit = func(n node) {
			switch n.Relation {
			case "collections_members":
				memberRows += n.Rows * float64(n.Loops)
			case "catalog_titles":
				titleVisits += n.Loops
			}
			for _, child := range n.Plans {
				visit(child)
			}
		}
		visit(plan[0].Plan)
		if memberRows != 1 || titleVisits != 1 {
			t.Fatalf("wanted one member and one title lookup, got %g and %d in %s", memberRows, titleVisits, raw)
		}
	}
	where, args, err := c.collectionMemberPredicate(ctx, core.Filter{Type: core.TypeMovie, LocalOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	check(true, where, args...)
	now := c.now().Unix()
	check(false, "t.adult=0 AND "+collectionMemberReleasedSQL, now, now)
}
