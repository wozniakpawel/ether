package viewerlang_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/viewerlang"
)

func TestChoiceDefaultsToTheServerLanguage(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	if _, err := auth.New(ctx, db, auth.Options{}); err != nil {
		t.Fatal(err)
	}
	local, _ := identity.NewLocal(db)
	first, err := local.CreateViewer(ctx, "first", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	second, err := local.CreateViewer(ctx, "second", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	server := "en-GB"
	s := viewerlang.New(db, func() string { return server })
	changes := 0
	s.OnChange(func() { changes++ })
	if got := s.Language(ctx, first); got != "" || len(s.Languages(ctx)) != 0 {
		t.Fatal("an unset viewer has a language", got)
	}
	gen := s.Generation()
	if saved, err := s.Set(ctx, first, "pl-pl"); err != nil || saved != "pl-PL" {
		t.Fatal(saved, err)
	}
	if s.Language(ctx, first) != "pl-PL" || s.Language(ctx, second) != "" {
		t.Fatal(s.Language(ctx, first), s.Language(ctx, second))
	}
	if s.Generation() == gen || changes != 1 {
		t.Fatal("the change was not announced", changes)
	}
	// Choosing the server's own language needs no translation.
	if _, err := s.Set(ctx, second, "en-GB"); err != nil {
		t.Fatal(err)
	}
	if got := s.Languages(ctx); !slices.Equal(got, []string{"pl-PL"}) {
		t.Fatal(got)
	}
	// The saved choice still stands if the server's language moves.
	server = "de-DE"
	if s.Language(ctx, second) != "en-GB" {
		t.Fatal(s.Language(ctx, second))
	}
	if _, err := s.Set(ctx, first, ""); err != nil {
		t.Fatal(err)
	}
	if choice, err := s.Choice(ctx, first); err != nil || choice != "" || s.Language(ctx, first) != "" {
		t.Fatal(choice, err)
	}
	if _, err := s.Set(ctx, first, "not a language"); !errors.Is(err, viewerlang.ErrLanguage) {
		t.Fatal(err)
	}
}

// A choice saved on one node of a cluster is the other node's at once: its
// pages change and its fill is woken, without waiting for the next look.
func TestAChoiceReachesTheOtherNodes(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	if _, err := auth.New(ctx, db, auth.Options{}); err != nil {
		t.Fatal(err)
	}
	local, _ := identity.NewLocal(db)
	viewer, err := local.CreateViewer(ctx, "first", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	hub := clusterbus.NewHub()
	saving := viewerlang.New(db, func() string { return "en-GB" })
	saving.SetBus(hub.Node("saving"))
	defer saving.SetBus(nil)
	leader := viewerlang.New(db, func() string { return "en-GB" })
	leader.SetBus(hub.Node("leader"))
	defer leader.SetBus(nil)
	woken := make(chan struct{}, 1)
	leader.OnChange(func() { woken <- struct{}{} })
	// The leader has just looked, so by itself it would not look again yet.
	if got := leader.Languages(ctx); len(got) != 0 {
		t.Fatal(got)
	}
	gen := leader.Generation()
	if _, err := saving.Set(ctx, viewer, "pl-PL"); err != nil {
		t.Fatal(err)
	}
	<-woken
	if got := leader.Languages(ctx); !slices.Equal(got, []string{"pl-PL"}) || leader.Generation() == gen {
		t.Fatalf("the leader reads %v at generation %d (was %d)", got, leader.Generation(), gen)
	}
}
