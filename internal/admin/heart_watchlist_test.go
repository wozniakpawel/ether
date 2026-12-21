package admin_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/store"
)

type fakeHeart struct{ on map[int64]bool }

func (f *fakeHeart) HeartIsWatchlist(_ context.Context, u *core.User) (bool, error) {
	return f.on[u.ID], nil
}
func (f *fakeHeart) SetHeartIsWatchlist(_ context.Context, u *core.User, on bool) error {
	f.on[u.ID] = on
	return nil
}

func TestHeartWatchlistAuthorization(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	users, err := auth.New(ctx, db, auth.Options{})
	if err != nil {
		t.Fatal(err)
	}
	local, _ := identity.NewLocal(db)
	ownerID, err := local.CreateOwner(ctx, "owner", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	otherID, err := local.CreateViewer(ctx, "viewer", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	if err = users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	grants, _ := identity.NewGrants(db, users, time.Hour, nil)
	owner, _ := grants.Issue(ctx, ownerID, nil, "owner", core.Device{})
	portal, _ := grants.Issue(ctx, otherID, nil, "viewer-portal", core.Device{})
	heart := &fakeHeart{on: map[int64]bool{}}
	h := admin.NewHandler(admin.Deps{Config: newStore(t, nil), IdentityGrants: grants, HeartWatchlist: heart, ActiveViewer: users.ActiveUser})
	do := func(method, path, token, body string) (int, string) {
		r := req(method, path, body)
		r.Header.Set("Authorization", "Bearer "+token)
		res := serve(h, r)
		return res.Code, res.Body.String()
	}
	if code, body := do("GET", "/ether/api/me/heart-watchlist", portal, ""); code != 200 || body != "{\"enabled\":false}\n" {
		t.Fatal("portal default", code, body)
	}
	if code, _ := do("GET", "/ether/api/me/heart-watchlist", owner, ""); code != http.StatusUnauthorized {
		t.Fatal("owner token on portal", code)
	}
	if code, _ := do("POST", "/ether/api/me/heart-watchlist", portal, `{"enabled":true}`); code != 200 || !heart.on[otherID] {
		t.Fatal(code, heart.on)
	}
	if code, _ := do("POST", "/ether/api/viewers/2/heart-watchlist", portal, `{"enabled":false}`); code == 200 {
		t.Fatal("portal token reached owner")
	}
	if code, _ := do("POST", "/ether/api/viewers/2/heart-watchlist", owner, `{"enabled":false}`); code != 200 || heart.on[otherID] {
		t.Fatal(code, heart.on)
	}
	if code, _ := do("GET", "/ether/api/viewers/999/heart-watchlist", owner, ""); code != 404 {
		t.Fatal(code)
	}
	if code, _ := do("POST", "/ether/api/me/heart-watchlist", portal, `{}`); code != 400 {
		t.Fatal("missing value", code)
	}
	r := req("POST", "/ether/api/me/heart-watchlist", `{"enabled":true}`)
	r.Header.Set("Authorization", "Bearer "+portal)
	r.Header.Del("X-Ether-Request")
	if res := serve(h, r); res.Code != http.StatusForbidden {
		t.Fatal("portal accepted missing CSRF header", res.Code)
	}
}
