package favorites

import (
	"context"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestHeartIsWatchlistDefaultsOffPerViewerAndKeepsFavorites(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	s, err := New(Options{DB: db, Marked: state.New(db, state.Options{}).Playlists().(core.TransactionalMarkedPlaylists), Active: func(_ context.Context, id int64) (*core.User, error) {
		if id == 9 {
			return nil, errors.New("revoked")
		}
		return &core.User{ID: id}, nil
	}, Allowed: func(context.Context, *core.User, Subject) bool { return true }, Changed: func(context.Context, int64, Subject) {}})
	if err != nil {
		t.Fatal(err)
	}
	alice, bob := &core.User{ID: 1}, &core.User{ID: 2}
	film := Subject{Kind: KindTitle, ID: core.MovieKey(7).String()}
	if _, err := s.Set(ctx, alice, film, true); err != nil {
		t.Fatal(err)
	}
	if on, err := s.HeartIsWatchlist(ctx, alice); err != nil || on {
		t.Fatalf("default = %v, %v", on, err)
	}
	gen := s.Generation()
	if err := s.SetHeartIsWatchlist(ctx, alice, true); err != nil {
		t.Fatal(err)
	}
	if s.Generation() == gen {
		t.Fatal("switching the heart did not change the favorites generation")
	}
	if on, err := s.HeartIsWatchlist(ctx, alice); err != nil || !on {
		t.Fatalf("after on = %v, %v", on, err)
	}
	if on, err := s.HeartIsWatchlist(ctx, bob); err != nil || on {
		t.Fatalf("second viewer = %v, %v", on, err)
	}
	if err := s.SetHeartIsWatchlist(ctx, alice, false); err != nil {
		t.Fatal(err)
	}
	if on, _ := s.HeartIsWatchlist(ctx, alice); on {
		t.Fatal("switch did not turn off")
	}
	if yes, err := s.Has(ctx, alice, film); err != nil || !yes {
		t.Fatalf("favourite lost across the switch: %v, %v", yes, err)
	}
	if err := s.SetHeartIsWatchlist(ctx, &core.User{ID: 9}, true); !errors.Is(err, ErrForbidden) {
		t.Fatalf("revoked viewer = %v", err)
	}
	if _, err := s.HeartIsWatchlist(ctx, &core.User{ID: 9}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("revoked viewer read = %v", err)
	}
}
