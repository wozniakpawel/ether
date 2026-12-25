package plex

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Prune keeps every id a live session holds, a play queue renders, or a
// publication refreshed within 90 days. It deletes the others.
func TestVariantPruneKeepsHeldIDs(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	clock := time.Now()
	r := newVariantIDRegistryAt(testStores(), db, func() time.Time { return clock })
	day := 24 * time.Hour

	live := variantRef{key: fightClub.Key, releaseID: "rel-live"}
	queued := variantRef{key: alien.Key, releaseID: "rel-queued"}
	recent := variantRef{key: breakingBad.Key, releaseID: "rel-recent"}
	old := variantRef{key: bbE1.Key, releaseID: "rel-old"}
	// squatter holds old's hash slot, so old was probed past it.
	squatter := variantRef{key: bbE2.Key, releaseID: "rel-squatter"}
	slot := variantHash(old.key, old.releaseID)
	if _, err := db.ExecContext(ctx, `INSERT INTO variants_ids(media_id, rating_key, release_id, last_seen) VALUES (?,?,?,?)`, slot, int64(squatter.key), squatter.releaseID, clock.Unix()); err != nil {
		t.Fatal(err)
	}
	ids := map[variantRef]int64{}
	for _, ref := range []variantRef{live, queued, recent, old} {
		ids[ref] = r.idFor(ref.key, ref.releaseID)
	}
	if ids[old] == slot {
		t.Fatal("old was not probed past the squatter")
	}

	// Explicit publication refreshes recent and the squatter at 95 days
	// and queued at 100 days. The live session still holds its original ID.
	clock = clock.Add(95 * day)
	r.idFor(recent.key, recent.releaseID)
	r.idFor(squatter.key, squatter.releaseID)
	clock = clock.Add(5 * day)
	r.idFor(queued.key, queued.releaseID)
	if err := r.flush(ctx); err != nil {
		t.Fatal(err)
	}
	srv := &Server{variantIDs: r, playIDs: newPlayIdentities()}
	srv.playIDs.m[playIdentityKey{userID: 1, clientID: "tv", key: live.key}] = &playIdentity{
		frozen: true, selected: ids[live],
		variants: []core.ReleaseVariant{{Auto: true, Release: core.Release{ID: "rel-auto"}}, {Release: core.Release{ID: live.releaseID}}},
	}
	if n, err := srv.Prune(ctx); err != nil || n != 1 {
		t.Fatalf("pruned %d: %v", n, err)
	}
	for _, ref := range []variantRef{live, queued, recent} {
		if got, ok := r.lookup(ids[ref]); !ok || got != ref {
			t.Fatalf("held id %d for %v lost: %v %v", ids[ref], ref, got, ok)
		}
	}
	if got, ok := r.lookup(ids[old]); ok {
		t.Fatalf("pruned Part ID still names %v", got)
	}
	var rows int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM variants_ids WHERE media_id<>0`).Scan(&rows); err != nil || rows != 4 {
		t.Fatalf("rows = %d (%v), want 4", rows, err)
	}
	restarted := newVariantIDRegistry(testStores(), db)
	if got, ok := restarted.lookup(slot); !ok || got != squatter {
		t.Fatalf("squatter after restart = %v %v", got, ok)
	}
}

// The first minute after an update from 0.4.1: the title has no anchor yet, and
// an app still shows the numbers from before. All versions have a number of their
// own, and those the app holds keep opening their version when the title gets its
// anchor. Three days later the old number is not found and opens nothing else.
func TestOldPartNumbersInAnOpenAppAfterTheUpdate(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	var updated int64
	if err := db.QueryRowContext(ctx, `SELECT last_seen FROM variants_ids WHERE media_id=0`).Scan(&updated); err != nil {
		t.Fatal(err)
	}
	clock := time.Unix(updated, 0)
	slot := func(n int) core.ReleaseVariant {
		id := core.VersionSlotSelector{Kind: "alternative", Ordinal: n}.ID()
		return mkVariant(id, "Same-quality version", "", false, 1080, "h264", "ac3", false, 8000)
	}
	versions := []core.ReleaseVariant{mkVariant("rel-auto", "Auto", "", true, 1080, "h264", "ac3", false, 7600), slot(0), slot(1), mkVariant("rel-4k", "4K", "", false, 2160, "hevc", "truehd", true, 45000)}
	f, _ := newVariantPlaybackFixture(t)
	f.srv.setVariants(&listSlotVariants{byKey: map[core.RatingKey][]core.ReleaseVariant{fightClub.Key: versions}})
	f.srv.variantIDs = newVariantIDRegistryAt(testStores(), db, func() time.Time { return clock })
	old := variantHash(fightClub.Key, versions[1].ID)
	if _, err := db.ExecContext(ctx, `INSERT INTO variants_ids(media_id,rating_key,release_id,last_seen) VALUES(?,?,?,?)`, old, int64(fightClub.Key), versions[1].ID, updated); err != nil {
		t.Fatal(err)
	}
	listed := func() []int64 {
		t.Helper()
		media := configuredResponseMedia(t, f.get(t, "/library/metadata/"+fightClub.Key.String(), "Accept", "application/json"), fightClub.Key)
		seen, ids := map[int64]bool{}, []int64{}
		for _, m := range media {
			id := int64(m.Part[0].ID)
			if id == 0 || seen[id] {
				t.Fatalf("versions without a number of their own: %+v", media)
			}
			seen[id], ids = true, append(ids, id)
		}
		if len(ids) != len(versions) {
			t.Fatalf("%d versions listed, want %d", len(ids), len(versions))
		}
		return ids
	}
	opens := func(id int64) (file, tracks int, version string) {
		t.Helper()
		_, version, _ = f.srv.partTitle(id)
		file = f.get(t, fmt.Sprintf("/library/parts/%d/0/file.mkv", id), "Range", "bytes=0-9").Code
		req := httptest.NewRequest(http.MethodPut, fmt.Sprintf("/library/parts/%d?subtitleStreamID=0&allParts=1", id), nil)
		req.Header.Set("X-Plex-Token", ownerToken)
		req.Header.Set("X-Plex-Client-Identifier", "client-1")
		rec := httptest.NewRecorder()
		f.srv.ServeHTTP(rec, req)
		return file, rec.Code, version
	}
	held := listed()
	if held[1] != old {
		t.Fatalf("without an anchor the version is listed as %d, want its old number %d", held[1], old)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO catalog_plex_part_anchors(rating_key) VALUES(?)`, int64(fightClub.Key)); err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(time.Hour)
	if now := listed(); !core.IsConfiguredVersionPartID(now[1]) || !core.IsConfiguredVersionPartID(now[2]) {
		t.Fatalf("with an anchor the versions are listed as %v", now)
	}
	for i, id := range held {
		file, tracks, version := opens(id)
		if file != http.StatusPartialContent || tracks != http.StatusOK || i > 0 && version != versions[i].ID {
			t.Errorf("number %d from the first minute: file %d, tracks %d, version %q", id, file, tracks, version)
		}
	}
	clock = clock.Add(3 * 24 * time.Hour)
	f.srv.playIDs = newPlayIdentities()
	if _, err := f.srv.variantIDs.prune(ctx, nil, nil); err != nil {
		t.Fatal(err)
	}
	if file, tracks, version := opens(old); file != http.StatusNotFound || tracks != http.StatusNotFound || version != "" {
		t.Errorf("a deleted number: file %d, tracks %d, version %q", file, tracks, version)
	}
}
