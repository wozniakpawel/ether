package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/partids"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestVariantRegistryPointLookups(t *testing.T) {
	db := store.OpenTest(t)
	key := core.MovieKey(603)
	first := NewVariantIDs(db, time.Now)
	wanted := first.IDFor(key, "selected")
	for i := int64(1); i <= 8; i++ {
		first.IDFor(core.MovieKey(i), "unrelated")
	}
	restarted := NewVariantIDs(db, time.Now)
	if len(restarted.byID) != 0 {
		t.Fatal("eager registry load")
	}
	ref, ok := restarted.Lookup(wanted)
	if !ok || ref.Key != key || ref.ReleaseID != "selected" {
		t.Fatalf("persisted lookup: %+v %v", ref, ok)
	}
	if len(restarted.byID) != 1 {
		t.Fatalf("lookup loaded %d mappings, want one", len(restarted.byID))
	}
	if id := restarted.IDFor(key, "selected"); id != wanted {
		t.Fatal("restart changed id")
	}
	// Occupied hash values are checked using a point read too.
	collision := VariantHash(key, "collision")
	if _, err := db.Exec(`INSERT INTO variants_ids(media_id,rating_key,release_id,last_seen) VALUES(?,?,?,?)`, collision, int64(core.MovieKey(99)), "occupied", time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	if got := restarted.IDFor(key, "collision"); got == collision {
		t.Fatal("persisted collision was overwritten")
	}
	if len(restarted.byID) > 3 {
		t.Fatal("collision scanned registry")
	}
}

// A cache generation may end between a touch and its flush, or between
// a client receiving an ID and pruning protecting that client's live pair.
func TestVariantRegistryRetentionAcrossEviction(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	now := time.Now()
	r := NewVariantIDs(db, func() time.Time { return now })
	touched := VariantRef{Key: core.MovieKey(1), ReleaseID: "touched"}
	live := VariantRef{Key: core.MovieKey(2), ReleaseID: "live"}
	expired := VariantRef{Key: core.MovieKey(3), ReleaseID: "expired"}
	ids, err := r.IDsFor(ctx, []VariantRef{touched, live, expired})
	if err != nil {
		t.Fatal(err)
	}

	now = now.Add(variantRetention + time.Hour)
	if got := r.IDFor(touched.Key, touched.ReleaseID); got != ids[touched] {
		t.Fatal("lookup before eviction missed")
	}
	for i := int64(0); len(r.byID) < maxVariantIDs; i++ {
		r.cacheLocked(-i-1, variantEntry{ref: VariantRef{Key: core.MovieKey(i + 4)}})
	}
	// A reverse lookup of a row outside the cache must enforce the same cap.
	miss := VariantRef{Key: core.MovieKey(4), ReleaseID: "uncached"}
	missID := NewVariantIDs(db, func() time.Time { return now }).IDFor(miss.Key, miss.ReleaseID)
	if ref, ok := r.Lookup(missID); !ok || ref != miss {
		t.Fatalf("reverse lookup across eviction = %+v, %v", ref, ok)
	}
	if len(r.byID) > maxVariantIDs || len(r.byPair) != len(r.byID) {
		t.Fatal("reverse lookup left the cache over capacity or its indexes out of sync")
	}

	if _, err := r.Prune(ctx, nil, []VariantRef{live}); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []VariantRef{touched, live} {
		if got, ok := r.Lookup(ids[ref]); !ok || got != ref {
			t.Fatalf("prune lost %v after eviction", ref)
		}
	}
	if _, ok := r.byID[ids[expired]]; ok {
		t.Fatal("prune kept an expired, unreferenced mapping in the cache")
	}
	if got, ok := r.Lookup(ids[expired]); ok {
		t.Fatalf("prune kept an expired binding: %v", got)
	}
}

func TestReadVariantIDsDoesNotPublishMissesOrTouchHits(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	now := time.Now()
	writer := NewVariantIDs(db, func() time.Time { return now })
	key := core.MovieKey(603)
	legacy := VariantRef{Key: key, ReleaseID: "legacy"}
	legacyID := writer.IDFor(key, legacy.ReleaseID)
	if legacyID == 0 {
		t.Fatal("failed to publish legacy binding")
	}
	concrete := VariantRef{Key: key, ReleaseID: "observed"}
	if err := partids.Publish(ctx, db, key, []string{concrete.ReleaseID}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Hour * 24)
	reader := NewVariantIDs(db, func() time.Time { return now })
	choice := VariantRef{Key: key, ReleaseID: partids.ReleaseChoicePrefix + concrete.ReleaseID}
	missing := VariantRef{Key: key, ReleaseID: "no stored source"}
	ids, err := reader.ReadIDs(ctx, []VariantRef{legacy, concrete, choice, missing})
	if err != nil {
		t.Fatal(err)
	}
	if ids[legacy] != legacyID || ids[concrete] == 0 || ids[choice] == 0 || ids[choice] == ids[concrete] || ids[missing] != 0 {
		t.Fatalf("unexpected read projection: %v", ids)
	}
	for _, want := range []VariantRef{legacy, concrete, choice} {
		if got, ok := reader.Lookup(ids[want]); !ok || got != want {
			t.Fatalf("replay of %d: %+v, %v", ids[want], got, ok)
		}
	}
	if len(reader.pending) != 0 {
		t.Fatalf("reads scheduled writes: %v", reader.pending)
	}
}

func TestConfiguredFrenchLanguageSlotIDsRemainStable(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	key := core.MovieKey(603)
	const anchor = 71
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS catalog_plex_part_anchors (id BIGINT PRIMARY KEY, rating_key BIGINT NOT NULL UNIQUE)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO catalog_plex_part_anchors(id,rating_key) VALUES (?,?)`, anchor, key); err != nil {
		t.Fatal(err)
	}
	// Existing IDs are deliberately hard-coded. A fresh registry must decode
	// an ID issued before the two regional languages were added.
	for lang, ordinal := range map[string]int64{
		"french": 8207, "portuguese-portugal": 8233, "vietnamese": 8251,
		"french-france": 8252, "french-canada": 8253,
	} {
		ref := VariantRef{Key: key, ReleaseID: (core.VersionSlotSelector{Kind: "language", Language: lang}).ID()}
		id := anchor*core.ConfiguredVersionPartStride + ordinal
		issued, err := NewVariantIDs(db, nil).ReadIDs(ctx, []VariantRef{ref})
		if err != nil || issued[ref] != id {
			t.Errorf("%s issued %v, %v; want %d", lang, issued, err, id)
		}
		if got, ok := NewVariantIDs(db, nil).Lookup(id); !ok || got != ref {
			t.Errorf("lookup %d = %+v, %v; want %+v", id, got, ok, ref)
		}
	}
}

func TestVariantBatchReadsOnlyRequestedBindings(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	// The sessions test store does not register the catalogue migrations.
	exec(`CREATE TABLE IF NOT EXISTS catalog_plex_part_anchors (id BIGINT PRIMARY KEY, rating_key BIGINT NOT NULL UNIQUE)`)

	key, other, missingKey := core.MovieKey(603), core.MovieKey(604), core.MovieKey(605)
	slot := fixedSlotSelector(17)
	issued := VariantRef{Key: key, ReleaseID: "issued"}
	issuedSlot := VariantRef{Key: other, ReleaseID: slot}
	concrete := VariantRef{Key: key, ReleaseID: "published"}
	choice := VariantRef{Key: key, ReleaseID: partids.ReleaseChoicePrefix + concrete.ReleaseID}
	configured := VariantRef{Key: key, ReleaseID: slot}
	missing := VariantRef{Key: other, ReleaseID: concrete.ReleaseID}
	missingSlot := VariantRef{Key: missingKey, ReleaseID: slot}
	unanchored := VariantRef{Key: core.MovieKey(606), ReleaseID: slot}
	refs := []VariantRef{missing, configured, issued, concrete, choice, issuedSlot, missingSlot, unanchored, concrete}
	const issuedID, issuedSlotID, unanchoredID int64 = variantIDBase + 1, variantIDBase + 2, variantIDBase + 3
	exec(`INSERT INTO variants_ids(media_id,rating_key,release_id) VALUES (?,?,?),(?,?,?),(?,?,?)`,
		issuedID, issued.Key, issued.ReleaseID, issuedSlotID, issuedSlot.Key, issuedSlot.ReleaseID, unanchoredID, unanchored.Key, unanchored.ReleaseID)
	exec(`INSERT INTO plex_release_parts(id,rating_key,release_id) VALUES (41,?,?),(42,?,?),(43,?,?)`,
		concrete.Key, concrete.ReleaseID, issued.Key, issued.ReleaseID, configured.Key, configured.ReleaseID)
	exec(`INSERT INTO catalog_plex_part_anchors(id,rating_key) VALUES (71,?),(72,?)`, key, other)

	postgres := store.DialectOf(db) == store.Postgres
	if postgres {
		exec(`INSERT INTO variants_ids(media_id,rating_key,release_id)
			SELECT n,n,'unrelated' FROM generate_series(10000,17999) n`)
		exec(`INSERT INTO plex_release_parts(id,rating_key,release_id)
			SELECT n,n,'unrelated' FROM generate_series(10000,17999) n`)
		exec(`INSERT INTO catalog_plex_part_anchors(id,rating_key)
			SELECT n,n FROM generate_series(10000,17999) n`)
		exec(`ANALYZE variants_ids, plex_release_parts, catalog_plex_part_anchors`)
		store.CaptureStatementArgs(true)
		t.Cleanup(func() { store.CaptureStatementArgs(false) })
	}

	registry := NewVariantIDs(db, nil)
	measured, stats := store.WithQueryStats(ctx)
	got, err := registry.ReadIDs(measured, refs)
	want := map[VariantRef]int64{
		issued:     issuedID,
		issuedSlot: 72*core.ConfiguredVersionPartStride + 17,
		unanchored: unanchoredID,
		concrete:   partids.EncodeRelease(41, false),
		choice:     partids.EncodeRelease(41, true),
		configured: 71*core.ConfiguredVersionPartStride + 17,
	}
	if err != nil || !maps.Equal(got, want) {
		t.Fatalf("ReadIDs = %v, %v; want %v", got, err, want)
	}
	if postgres {
		checkVariantBatchPlan(t, db, stats, "variants_ids", "plex_release_parts", "catalog_plex_part_anchors")
	}

	measured, stats = store.WithQueryStats(ctx)
	got = make(map[VariantRef]int64)
	err = registry.readPairs(measured, refs, func(id int64, entry variantEntry) {
		got[entry.ref] = id
	})
	want = map[VariantRef]int64{issued: issuedID, issuedSlot: issuedSlotID, unanchored: unanchoredID}
	if err != nil || !maps.Equal(got, want) {
		t.Fatalf("readPairs = %v, %v; want %v", got, err, want)
	}
	if postgres {
		checkVariantBatchPlan(t, db, stats, "variants_ids")
	}
}

func checkVariantBatchPlan(t *testing.T, db *sql.DB, stats *store.QueryStats, relations ...string) {
	t.Helper()
	stmts := stats.Statements()
	if len(stmts) != 1 || stmts[0].Count != 1 || len(stmts[0].Args) != 1 {
		t.Fatalf("expected one batched lookup, got %+v", stmts)
	}
	var raw []byte
	if err := db.QueryRowContext(t.Context(), "EXPLAIN (ANALYZE, FORMAT JSON) "+stmts[0].SQL, stmts[0].Args[0]...).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	type planNode struct {
		Relation string     `json:"Relation Name"`
		Rows     float64    `json:"Actual Rows"`
		Rejected float64    `json:"Rows Removed by Filter"`
		Loops    int        `json:"Actual Loops"`
		Children []planNode `json:"Plans"`
	}
	var plan []struct{ Plan planNode }
	if err := json.Unmarshal(raw, &plan); err != nil || len(plan) != 1 {
		t.Fatalf("plan = %s: %v", raw, err)
	}
	seen := make(map[string]bool)
	var visit func(planNode)
	visit = func(node planNode) {
		if node.Relation != "" && node.Loops > 0 {
			seen[node.Relation] = true
			if (node.Rows+node.Rejected)*float64(node.Loops) > 32 {
				t.Fatalf("lookup read unrelated %s rows: %s", node.Relation, raw)
			}
		}
		for _, child := range node.Children {
			visit(child)
		}
	}
	visit(plan[0].Plan)
	for _, relation := range relations {
		if !seen[relation] {
			t.Fatalf("lookup did not exercise %s: %s", relation, raw)
		}
	}
}
