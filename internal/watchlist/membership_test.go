package watchlist

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestMembershipSelectsLatestCurrentSourceAndUnknownTime(t *testing.T) {
	s, _, _, _, _, now := setup(t)
	ctx := context.Background()
	key := core.MovieKey(1)
	if present, at, err := s.Membership(ctx, 1, key); err != nil || present || at != nil {
		t.Fatal(present, at, err)
	}
	title := core.Title{Key: key, Title: "Test", Type: core.TypeMovie}
	if err := s.upsert(ctx, 1, "first", title); err != nil {
		t.Fatal(err)
	}
	first := *now
	*now = now.Add(time.Hour)
	if err := s.upsert(ctx, 1, "second", title); err != nil {
		t.Fatal(err)
	}
	if err := s.upsert(ctx, 1, "first", title); err != nil {
		t.Fatal(err)
	}
	p, at, err := s.Membership(ctx, 1, key)
	if err != nil || !p || at == nil || !at.Equal(*now) {
		t.Fatal(p, at, err)
	}
	if p, ts, e := s.Membership(ctx, 2, key); e != nil || p || ts != nil {
		t.Fatal("viewer isolation", p, ts, e)
	}
	if _, err = s.db.ExecContext(ctx, `DELETE FROM watchlist_items WHERE user_id=? AND item_key=? AND source=?`, 1, key, "second"); err != nil {
		t.Fatal(err)
	}
	p, at, err = s.Membership(ctx, 1, key)
	if err != nil || !p || at == nil || !at.Equal(first) {
		t.Fatal("source removal", p, at, err)
	}
	if _, err = s.db.ExecContext(ctx, `UPDATE watchlist_items SET added=0 WHERE user_id=? AND item_key=?`, 1, key); err != nil {
		t.Fatal(err)
	}
	if p, ts, e := s.Membership(ctx, 1, key); e != nil || !p || ts != nil {
		t.Fatal("unknown timestamp", p, ts, e)
	}
}

func TestTitleKeysListsMoviesAndShowsNewestFirst(t *testing.T) {
	s, _ := traktSyncSetup(t, Settings{Enabled: true, CheckHours: 6})
	ctx := context.Background()
	u := &core.User{ID: 1}
	clock := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	s.o.Now = func() time.Time { return clock }
	for _, key := range []core.RatingKey{core.MovieKey(10), core.MovieKey(11)} {
		if _, err := s.Mutate(ctx, u, key, true, MembershipWrite); err != nil {
			t.Fatal(err)
		}
		clock = clock.Add(time.Minute)
	}
	keys, all, err := s.TitleKeys(ctx, u.ID, 10)
	if err != nil || !all || len(keys) != 2 || keys[0] != core.MovieKey(11) || keys[1] != core.MovieKey(10) {
		t.Fatalf("keys = %v all=%v err=%v", keys, all, err)
	}
	keys, all, err = s.TitleKeys(ctx, u.ID, 1)
	if err != nil || all || len(keys) != 1 || keys[0] != core.MovieKey(11) {
		t.Fatalf("bounded keys = %v all=%v err=%v", keys, all, err)
	}
	if keys, _, _ := s.TitleKeys(ctx, 2, 10); len(keys) != 0 {
		t.Fatalf("other viewer keys = %v", keys)
	}
}
