package admin_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/viewerlang"
)

func TestMetadataLanguageIsPerViewer(t *testing.T) {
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
	viewerID, err := local.CreateViewer(ctx, "viewer", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	if err := users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	grants, _ := identity.NewGrants(db, users, time.Hour, nil)
	owner, _ := grants.Issue(ctx, ownerID, nil, "owner", core.Device{})
	portal, _ := grants.Issue(ctx, viewerID, nil, "viewer-portal", core.Device{})
	languages := viewerlang.New(db, func() string { return "en-GB" })
	h := admin.NewHandler(admin.Deps{
		Config: newStore(t, func(c *config.Config) { c.Catalog.Language, c.SetupComplete = "en-GB", true }), IdentityGrants: grants,
		Users: users, MetadataLanguage: languages, ActiveViewer: users.ActiveUser,
	})
	do := func(method, path, token, body string) (int, string) {
		r := req(method, path, body)
		r.Header.Set("Authorization", "Bearer "+token)
		w := serve(h, r)
		return w.Code, w.Body.String()
	}
	const mine, theirs = "/ether/api/me/metadata-language", "/ether/api/viewers/2/metadata-language"
	if code, body := do("GET", mine, portal, ""); code != 200 || !strings.Contains(body, `"language":""`) || !strings.Contains(body, `"serverLanguage":"en-GB"`) {
		t.Fatal(code, body)
	}
	if code, body := do("PUT", theirs, owner, `{"language":"pl-PL"}`); code != 200 || !strings.Contains(body, `"language":"pl-PL"`) {
		t.Fatal(code, body)
	}
	if languages.Language(ctx, viewerID) != "pl-PL" || languages.Language(ctx, ownerID) != "" {
		t.Fatal("the choice reached another viewer")
	}
	if code, body := do("GET", mine, portal, ""); code != 200 || !strings.Contains(body, `"language":"pl-PL"`) {
		t.Fatal(code, body)
	}
	for _, body := range []string{`{}`, `{"language":"klingon please"}`} {
		if code, _ := do("PUT", mine, portal, body); code != http.StatusBadRequest {
			t.Fatal(body, code)
		}
	}
	if code, _ := do("PUT", "/ether/api/viewers/1/metadata-language", portal, `{"language":"pl-PL"}`); code != http.StatusUnauthorized || languages.Language(ctx, ownerID) != "" {
		t.Fatal("a viewer reached somebody else's language", code)
	}
	if code, _ := do("PUT", "/ether/api/viewers/999/metadata-language", owner, `{"language":"pl-PL"}`); code != http.StatusNotFound {
		t.Fatal(code)
	}
	if code, _ := do("PUT", mine, portal, `{"language":""}`); code != 200 || languages.Language(ctx, viewerID) != "" {
		t.Fatal("could not return to the server's language", code)
	}
	r := req("PUT", mine, `{"language":"pl-PL"}`)
	r.Header.Set("Authorization", "Bearer "+portal)
	r.Header.Del("X-Ether-Request")
	if w := serve(h, r); w.Code != http.StatusForbidden {
		t.Fatal("accepted a request without the CSRF header", w.Code)
	}
}
