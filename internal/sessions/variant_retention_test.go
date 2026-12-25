package sessions

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The numbers that versions up to 0.4.1 gave out go when nobody can still know
// them. A slot is listed with its number of today from the update on, and the old
// one plays for three days more. A release's goes 90 days after its last use and
// is no longer listed in the week before.
func TestOldPartNumbersGoAfterTheirTime(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	var updated int64
	if err := db.QueryRowContext(ctx, `SELECT last_seen FROM variants_ids WHERE media_id=0`).Scan(&updated); err != nil {
		t.Fatal(err)
	}
	episode, movie := core.EpisodeKey(95396, 1, 1), core.MovieKey(603)
	slot := core.VersionSlotSelector{Kind: "alternative", Ordinal: 1}.ID()
	refs := map[string]VariantRef{
		"slot": {Key: episode, ReleaseID: slot}, "held slot": {Key: movie, ReleaseID: slot}, "release": {Key: movie, ReleaseID: "rel"},
	}
	// The sessions test store does not register the catalogue migrations.
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS catalog_plex_part_anchors (id BIGINT PRIMARY KEY, rating_key BIGINT NOT NULL UNIQUE)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO catalog_plex_part_anchors(id,rating_key) VALUES(71,?),(72,?)`, int64(episode), int64(movie)); err != nil {
		t.Fatal(err)
	}
	old := map[string]int64{}
	for name, ref := range refs {
		old[name] = VariantHash(ref.Key, ref.ReleaseID)
		if _, err := db.ExecContext(ctx, `INSERT INTO variants_ids(media_id,rating_key,release_id,last_seen) VALUES(?,?,?,?)`, old[name], int64(ref.Key), ref.ReleaseID, updated); err != nil {
			t.Fatal(err)
		}
	}
	const day = 24 * time.Hour
	for _, step := range []struct {
		after             time.Duration
		listed            bool // the release, with its old number
		slot, held, plays bool // which old number still plays: slot, held slot, release
	}{
		{5 * time.Hour, true, true, true, true},
		{3*day - time.Hour, true, true, true, true},
		{3*day + time.Hour, true, false, true, true},
		{4*day + time.Hour, true, false, false, true},
		{84 * day, false, false, false, true},
		{91 * day, false, false, false, false},
	} {
		// A new registry each time: the server restarted meanwhile.
		r := NewVariantIDs(db, func() time.Time { return time.Unix(updated, 0).Add(step.after) })
		// Somebody still plays with one of them on the third day.
		live := []int64{}
		if step.after == 3*day+time.Hour {
			live = append(live, old["held slot"])
		}
		if _, err := r.Prune(ctx, live, nil); err != nil {
			t.Fatal(err)
		}
		all := make([]VariantRef, 0, len(refs))
		for _, ref := range refs {
			all = append(all, ref)
		}
		ids, err := r.ReadIDs(ctx, all)
		if err != nil {
			t.Fatal(err)
		}
		for name, plays := range map[string]bool{"slot": step.slot, "held slot": step.held, "release": step.plays} {
			ref := refs[name]
			if name == "release" {
				if (ids[ref] == old[name]) != step.listed {
					t.Errorf("after %v the release is listed as %d", step.after, ids[ref])
				}
			} else if !core.IsConfiguredVersionPartID(ids[ref]) {
				t.Errorf("after %v the %s is listed as %d", step.after, name, ids[ref])
			}
			if got, ok := r.Lookup(old[name]); ok != plays || ok && got != ref {
				t.Errorf("after %v the old number of the %s: %v, %v; want %v", step.after, name, got, ok, plays)
			}
		}
	}
}
