package auth

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestClaimAttachesLocalOwner(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	_, err := db.ExecContext(ctx, `INSERT INTO auth_users(id,plex_id,username,is_owner,active,origin,created_at,updated_at) VALUES(77,NULL,'local',1,1,'local',1,1)`)
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(ctx, db, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.SetOwner(ctx, plextv.Account{ID: 42, Username: "plex"}, "token"); err != nil {
		t.Fatal(err)
	}
	u, err := s.Owner(ctx)
	if err != nil || u.ID != 77 || u.PlexID != 42 {
		t.Fatalf("owner=%+v err=%v", u, err)
	}
	u, err = s.Authenticate(ctx, "token")
	if err != nil || u.ID != 77 {
		t.Fatalf("token owner=%+v err=%v", u, err)
	}
}

// A viewer whom another node added, and switched off, is not in memory yet.
func TestRefreshOfAnUnknownInactiveViewer(t *testing.T) {
	db := store.OpenTest(t)
	s, err := New(t.Context(), db, Options{})
	if err != nil {
		t.Fatal(err)
	}
	const id = 78
	if _, err := db.ExecContext(t.Context(), `INSERT INTO auth_users(id,username,title,is_owner,active,origin,created_at,updated_at) VALUES(78,'new','New',0,0,'local',1,1)`); err != nil {
		t.Fatal(err)
	}
	before := s.AccessGeneration()
	if err := s.refreshViewer(t.Context(), id); err != nil || s.AccessGeneration() == before {
		t.Fatalf("access did not move: %v", err)
	}
	before = s.AccessGeneration()
	if err := s.refreshViewer(t.Context(), id); err != nil || s.AccessGeneration() != before {
		t.Fatalf("access moved without a change: %v", err)
	}
}
