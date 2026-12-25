package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/perfharness"
	"github.com/braedonsaunders/ether/internal/store"
)

// The owner can hide a Home row for everyone and save the page. The row is then
// gone from every app and the console's list, comes back when it is shown
// again, and a row hidden for one viewer stays that viewer's own choice.
func TestHomeRowHiddenForEveryone(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := perfharness.Generate(ctx, db, perfharness.Scale{Movies: 60, Shows: 10, SeasonsPerShow: 1, EpisodesPerSeason: 2, Viewers: 5}, now); err != nil {
		t.Fatal(err)
	}
	minted, err := perfharness.MintCredentials(ctx, db, 5)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	a := setupTestAppIn(t, dir, true, Options{CatalogNow: func() time.Time { return now }}, func(c *config.Config) {
		own := map[string]any{"port": float64(0), "discovery": false}
		c.Frontends = map[string]config.Frontend{"plex": {Enabled: true}, "vela": {Enabled: true}, "jellyfin": {Enabled: true, Settings: own}, "emby": {Enabled: true, Settings: own}}
	})
	if _, err := a.catalog.RebuildRank(ctx); err != nil {
		t.Fatal(err)
	}
	var viewers []perfharness.Viewer
	ownerToken := ""
	for _, v := range minted {
		if v.Owner {
			ownerToken = v.PlexToken
		}
		if !v.Owner && !v.Restricted {
			viewers = append(viewers, v)
		}
	}
	both, one := viewers[0], viewers[1]

	page := core.RowPage{Key: core.PageHome, ListOrder: true}
	for i, name := range []string{"Shared row", "Other row"} {
		var keys []string
		for n := range 12 {
			keys = append(keys, core.MovieKey(int64(1+i*20+n)).String())
		}
		c, err := a.collections.CreateSpec(ctx, core.CollectionSpec{Name: name, MediaType: "movie", Sources: []core.CollectionSource{{Kind: "titles", Keys: keys}}})
		if err != nil {
			t.Fatal(err)
		}
		page.Rows = append(page.Rows, core.Row{ID: []string{"raaaaaaaa", "rbbbbbbbb"}[i], Source: core.RowSource{Kind: "collection", Params: map[string]string{"collection": fmt.Sprint(c.ID)}},
			Placement: core.RowPlacement{Mode: core.PlacementAuto, Audience: core.Audience{Mode: core.AudienceEveryone}}})
	}
	page.Variants = []core.PageVariant{{Viewer: one.ID, Rows: []core.RowOverride{{Row: page.Rows[1].ID, Placement: &core.RowPlacement{Mode: core.PlacementHide, Audience: core.Audience{Mode: core.AudienceEveryone}}}}}}

	server := httptest.NewServer(a.Handler())
	t.Cleanup(server.Close)
	a.frontends.start(context.Background(), server.Listener.Addr())
	t.Cleanup(a.frontends.stop)

	call := func(method, path, body string, headers map[string]string) (int, string) {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, method, server.URL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		data, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(data)
	}
	signIn := func(path, body string, headers map[string]string) string {
		t.Helper()
		_, answer := call("POST", path, body, headers)
		var session struct{ AccessToken string }
		if json.Unmarshal([]byte(answer), &session) != nil || session.AccessToken == "" {
			t.Fatalf("sign in at %s: %s", path, answer)
		}
		return session.AccessToken
	}
	const client = `MediaBrowser Client="Web", Device="Browser", DeviceId="dev", Version="1.0"`
	device := map[string]string{"X-Vela-Device-Id": "dev"}
	tokens := map[string]string{}
	for _, v := range []perfharness.Viewer{both, one} {
		for _, app := range []string{"jellyfin", "emby"} {
			tokens[app+v.Username] = signIn("/"+app+"/Users/AuthenticateByName", fmt.Sprintf(`{"Username":%q,"Pw":%q}`, v.Username, perfharness.Password), map[string]string{"Authorization": client})
		}
		tokens["vela"+v.Username] = signIn("/vela/v0/auth/sign-in", fmt.Sprintf(`{"idempotencyKey":"row-%d","username":%q,"password":%q,"device":{"id":"dev","name":"dev","platform":"web"}}`, v.ID, v.Username, perfharness.Password), device)
	}
	owner := map[string]string{"X-Plex-Token": ownerToken, "X-Ether-Request": "1"}
	save := func(mode string) {
		t.Helper()
		_, current := call("GET", "/ether/api/pages/home", "", owner)
		var state struct{ Page core.RowPage }
		if err := json.Unmarshal([]byte(current), &state); err != nil {
			t.Fatal(err)
		}
		page.Rows[0].Placement.Mode = mode
		page.Revision = state.Page.Revision
		page.ScopeBaseRevision = state.Page.ScopeBaseRevision
		body, _ := json.Marshal(page)
		withMatch := maps.Clone(owner)
		withMatch["If-Match"] = fmt.Sprintf("%q", fmt.Sprint(state.Page.Revision))
		if code, answer := call("PUT", "/ether/api/pages/home", string(body), withMatch); code != http.StatusOK {
			t.Fatalf("save with %q: %d %s", mode, code, answer)
		}
	}
	for _, mode := range []string{core.PlacementAuto, core.PlacementHide, core.PlacementAuto} {
		save(mode)
		for _, viewer := range []perfharness.Viewer{both, one} {
			_, answer := call("POST", "/ether/api/pages/home/preview", fmt.Sprintf(`{"viewer":%d}`, viewer.ID), owner)
			var list struct {
				Rows []struct {
					Title, Mode string
					Ghost       bool
				}
			}
			if err := json.Unmarshal([]byte(answer), &list); err != nil {
				t.Fatal(err)
			}
			shown := map[string]bool{}
			for _, row := range list.Rows {
				shown[row.Title] = !row.Ghost && row.Mode != core.PlacementHide
			}
			wantShared, wantOther := mode != core.PlacementHide, viewer.ID == both.ID
			if shown["Shared row"] != wantShared || shown["Other row"] != wantOther {
				t.Errorf("%q, %s, console: shows %v", mode, viewer.Username, shown)
			}
			for app, path := range map[string]string{"plex": "/hubs", "vela": "/vela/v0/rows?placement=home", "jellyfin": "/jellyfin/UserViews", "emby": "/emby/UserViews"} {
				token := tokens[app+viewer.Username]
				code, answer := call("GET", path, "", map[string]map[string]string{
					"plex":     {"X-Plex-Token": viewer.PlexToken, "X-Plex-Client-Identifier": "dev"},
					"vela":     {"X-Vela-Device-Id": "dev", "Authorization": "Bearer " + token},
					"jellyfin": {"Authorization": client + `, Token="` + token + `"`},
					"emby":     {"X-Emby-Token": token},
				}[app])
				if shared, other := strings.Contains(answer, "Shared row"), strings.Contains(answer, "Other row"); code != http.StatusOK || shared != wantShared || other != wantOther {
					t.Errorf("%q, %s, %s: %d, shared row %v, other row %v", mode, viewer.Username, app, code, shared, other)
				}
			}
		}
	}
}
