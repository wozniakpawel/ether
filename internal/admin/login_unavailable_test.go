package admin_test

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/store"
)

// The right password while the server can't store the sign-in: "try again later".
// It does not count. A wrong password does, and a wrong name can't be told from it.
func TestLoginThatCannotBeStoredIsNotAWrongPassword(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	users, err := auth.New(ctx, db, auth.Options{})
	if err != nil {
		t.Fatal(err)
	}
	local, _ := identity.NewLocal(db)
	grants, _ := identity.NewGrants(db, users, time.Hour, nil)
	limiter, _ := identity.NewLoginLimiter(db, 15*time.Minute, 100, 10, nil)
	deps := admin.Deps{Config: newStore(t, nil), LocalIdentity: local, IdentityGrants: grants, IdentityLimiter: limiter,
		RefreshViewers:       users.RefreshViewers,
		LocalOwnerConfigured: func(ctx context.Context) bool { x, err := users.Owner(ctx); return err == nil && x.PlexID == 0 }}
	if setup := serve(admin.NewHandler(deps), req("POST", "/ether/api/setup/local", `{"username":"owner","password":"owner-secret-12"}`)); setup.Code != 200 {
		t.Fatalf("setup: %d %s", setup.Code, setup.Body)
	}
	away := store.OpenTest(t)
	deps.IdentityGrants, _ = identity.NewGrants(away, users, time.Hour, nil)
	_ = away.Close()
	h := admin.NewHandler(deps)
	here := deps
	here.IdentityGrants = grants
	answering := admin.NewHandler(here)
	for _, path := range []string{"/ether/api/me/login", "/ether/api/auth/local"} {
		login := func(name, password string, want int) string {
			t.Helper()
			res := serve(h, req("POST", path, fmt.Sprintf(`{"username":%q,"password":%q}`, name, password)))
			if res.Code != want {
				t.Fatalf("%s %s: %d %s, want %d", path, name, res.Code, res.Body, want)
			}
			return res.Body.String()
		}
		for range 12 {
			login("owner", "owner-secret-12", http.StatusServiceUnavailable)
		}
		if name, password := login("nobody", "wrong-secret-12", 401), login("owner", "wrong-secret-12", 401); name != password {
			t.Fatalf("wrong name %s, wrong password %s", name, password)
		}
		for range 9 {
			login("owner", "wrong-secret-12", 401)
		}
		login("owner", "owner-secret-12", http.StatusTooManyRequests)
		if _, err := limiter.ClearAll(ctx); err != nil {
			t.Fatal(err)
		}
		if res := serve(answering, req("POST", path, `{"username":"owner","password":"owner-secret-12"}`)); res.Code != 200 {
			t.Fatalf("%s: %d %s", path, res.Code, res.Body)
		}
	}
}
