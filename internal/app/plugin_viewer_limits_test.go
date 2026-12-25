package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/perfharness"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/safety"
)

// A viewer's limits hold in every plugin library and every app, whatever the
// plugin calls the field that sorts its titles.
func TestViewerLimitsApplyToEveryPluginLibrary(t *testing.T) {
	for _, kind := range []struct{ name, field, item string }{
		{"genre", `{"key":"genre","label":"Group","type":"string","indexed":true}`, `{"genre":%q}`},
		{"another name", `{"key":"category","label":"Group","type":"string","indexed":true}`, `{"category":%q}`},
		{"several values", `{"key":"category","label":"Group","type":"strings","indexed":true}`, `{"category":["Short",%q]}`},
	} {
		t.Run(kind.name, func(t *testing.T) { testPluginViewerLimits(t, kind.field, kind.item) })
	}
}

func testPluginViewerLimits(t *testing.T, field, fields string) {
	ctx := t.Context()
	const pluginID, poster = "community.example.clips", "https://art.example.test/clip.png"
	pictures := staticUntrustedImages{byURL: map[string]struct {
		data []byte
		ct   string
	}{poster: {makeTestPNG(t, 200, 300), "image/png"}}}
	a := setupTestAppConfigured(t, true, Options{fixtureDisablePluginWriteChunkBudget: true, FixtureTranscoder: &operabilityTranscoder{max: 2},
		plextvHTTP: &http.Client{Transport: fakePlexTVTransport{}}, urlImages: pictures}, func(c *config.Config) {
		own := map[string]any{"port": float64(0), "discovery": false}
		c.Frontends = map[string]config.Frontend{"plex": {Enabled: true}, "vela": {Enabled: true}, "jellyfin": {Enabled: true, Settings: own}, "emby": {Enabled: true, Settings: own}}
	})
	var decl struct{ Key string }
	if err := json.Unmarshal([]byte(field), &decl); err != nil {
		t.Fatal(err)
	}
	install := func(version, script string) {
		t.Helper()
		manifest := fmt.Appendf(nil, `{"id":%q,"version":%q,"name":"Clips","description":"Viewer limits","ether":{"protocol":1,"kind":"content","summary":"Clips",
			"runtime":{"kind":"hosted","entry":"dist/plugin.js"},"capabilities":["catalog_provider","kind_resolver"],
			"contributes":{"mediaKinds":[{"key":"clip","label":"Clips","library":{"name":"Clips"},"levels":[{"key":"clip","label":"Clip","playable":true}],
			"fields":[%s],"browse":{"facets":[%q],"sorts":["title"]},"sync":{"mode":"push"},
			"present":{"mediaBrowser":{"collectionType":"movies"},"plex":{"base":"movie"},"vela":{"type":"movies"}}}]}}}`, pluginID, version, field, decl.Key)
		preview, err := a.pluginsRT.mgr.PreviewInstall(ctx, plugins.Source{Kind: "studio", Manifest: manifest, Files: map[string][]byte{"dist/plugin.js": []byte(script)}})
		if err == nil {
			_, err = a.pluginsRT.mgr.Install(ctx, preview, plugins.InstallOptions{AcceptAddedPermissions: true})
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	install("1.0.0", `function handle(req) { return {status: 200, body: {status: "ok"}}; }`)
	// "Clip two" belongs to the blocked group.
	var items []core.KindItem
	for title, group := range map[string]string{"Clip one": "Drama", "Clip two": "Horror"} {
		var values map[string]json.RawMessage
		if err := json.Unmarshal(fmt.Appendf(nil, fields, group), &values); err != nil {
			t.Fatal(err)
		}
		items = append(items, core.KindItem{ID: strings.ReplaceAll(title, " ", "-"), Level: "clip", Title: title, Year: 2025, Released: 1704067200, Rating: map[string]float64{"Drama": 9, "Horror": 5}[group], Playable: true, Fields: values,
			Art: []core.KindArtRef{{Role: "poster", URL: poster}}})
	}
	if _, err := a.pluginsRT.pluginitems.UpsertItems(ctx, pluginID, "clip", items); err != nil {
		t.Fatal(err)
	}
	two, libID, err := a.pluginsRT.pluginitems.GetByExternal(ctx, pluginID, "clip", "Clip-two")
	if err != nil {
		t.Fatal(err)
	}
	guid, key := ids.RatingKeyGUID(two.Key), two.Key.String()
	lib, err := a.libraries.Get(ctx, libID)
	if err != nil {
		t.Fatal(err)
	}
	media := bytes.Repeat([]byte("0123456789abcdef"), 64)
	copy(media, []byte{0, 0, 0, 24, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm'})
	a.pluginsRT.blobcache.BindPluginLibrary(pluginID, lib.Key)
	blob, err := a.pluginsRT.blobcache.Namespace(lib.Key, blobcache.Quota{MaxBytes: 1 << 20}).Put(ctx, "clip", bytes.NewReader(media), int64(len(media)))
	if err != nil {
		t.Fatal(err)
	}
	install("1.0.1", fmt.Sprintf(`function handle(req) { if (req.path && req.path.indexOf("/resolve") !== -1) return {status: 200, body: {sources: [
		{id: "src", pattern: "range", mime: "video/mp4", size: %d, blobRef: %q, label: "clip.mp4"}]}}; return {status: 200, body: {status: "ok"}}; }`, len(media), string(blob)))

	if _, err := a.db.ExecContext(ctx, `INSERT INTO auth_users(id,plex_id,username,is_owner,active,created_at,updated_at)
		VALUES(1,101,'owner',1,1,0,0),(2,102,'parent',0,1,0,0),(3,103,'child',0,1,0,0)`); err != nil {
		t.Fatal(err)
	}
	viewers, err := perfharness.MintCredentials(ctx, a.db, 3)
	if err == nil {
		err = a.users.RefreshViewers(ctx)
	}
	if err == nil {
		err = a.safety.Put(ctx, 3, safety.Policy{BlockedGenres: []string{" horror "}})
	}
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(a.Handler())
	t.Cleanup(server.Close)
	a.frontends.start(ctx, server.Listener.Addr())
	t.Cleanup(a.frontends.stop)

	for _, viewer := range viewers[1:] {
		blocked := viewer.ID == 3
		headers := map[string]map[string]string{}
		call := func(app, method, path, body string) (int, string) {
			t.Helper()
			req, _ := http.NewRequestWithContext(ctx, method, server.URL+path, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json")
			for k, v := range headers[app] {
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
		signIn := func(app, path, body string) string {
			t.Helper()
			_, answer := call(app, "POST", path, body)
			var session struct{ AccessToken string }
			if json.Unmarshal([]byte(answer), &session) != nil || session.AccessToken == "" {
				t.Fatalf("%s sign in: %s", app, answer)
			}
			return session.AccessToken
		}
		for _, app := range []string{"jellyfin", "emby"} {
			client := `MediaBrowser Client="Web", Device="Browser", DeviceId="dev", Version="1.0"`
			headers[app] = map[string]string{"Authorization": client}
			token := signIn(app, "/"+app+"/Users/AuthenticateByName", fmt.Sprintf(`{"Username":%q,"Pw":%q}`, viewer.Username, perfharness.Password))
			headers[app] = map[string]string{"Authorization": client + `, Token="` + token + `"`, "X-Emby-Token": token}
		}
		headers["plex"] = map[string]string{"X-Plex-Token": viewer.PlexToken, "X-Plex-Client-Identifier": "dev"}
		headers["vela"] = map[string]string{"X-Vela-Device-Id": "dev", "Authorization": "Bearer " + signIn("vela", "/vela/v0/auth/sign-in",
			fmt.Sprintf(`{"idempotencyKey":"limits-%d","username":%q,"password":%q,"device":{"id":"dev","name":"dev","platform":"web"}}`, viewer.ID, viewer.Username, perfharness.Password))}

		_, views := call("jellyfin", "GET", "/jellyfin/UserViews", "")
		var list struct{ Items []struct{ Name, Id string } }
		_ = json.Unmarshal([]byte(views), &list)
		view := ""
		for _, v := range list.Items {
			if v.Name == "Clips" {
				view = v.Id
			}
		}
		if view == "" {
			t.Fatalf("no Clips library: %s", views)
		}
		// A filter the plugin doesn't know never lists everything instead.
		for filter, want := range map[string][]string{
			"Tags=nobody": nil, "Filters=IsResumable": nil, "MinCommunityRating=8": {"Clip one"}, "MinCommunityRating=10": nil,
			"NameStartsWith=C": {"Clip one", "Clip two"}, "NameStartsWith=X": nil, "OfficialRatings=PG": nil,
			"MinPremiereDate=2030-01-01T00:00:00Z": nil, "Years=1999": nil, "Years=2025": {"Clip one", "Clip two"},
		} {
			_, body := call("jellyfin", "GET", "/jellyfin/Items?Recursive=true&SortBy=SortName&ParentId="+view+"&"+filter, "")
			var page struct {
				Items            []struct{ Name string }
				TotalRecordCount int
			}
			if err := json.Unmarshal([]byte(body), &page); err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, item := range page.Items {
				got = append(got, item.Name)
			}
			if blocked {
				want = slices.DeleteFunc(slices.Clone(want), func(name string) bool { return name == "Clip two" })
			}
			if !slices.Equal(got, want) || page.TotalRecordCount != len(want) {
				t.Errorf("blocked=%v %s: %q of %d, want %q", blocked, filter, got, page.TotalRecordCount, want)
			}
		}
		// title: the answer names the title to a viewer without limits.
		// group: it names the group. Neither may reach the other viewer.
		for _, look := range []struct{ app, path, shows string }{
			{"jellyfin", "/Items?ParentId=" + view, "title"},
			{"jellyfin", "/Items?Recursive=true&IncludeItemTypes=Movie&ParentId=" + view, "title"},
			{"jellyfin", "/Items?Recursive=true&SortBy=Random&ParentId=" + view, "title"},
			{"jellyfin", "/Items?Recursive=true&IncludeItemTypes=Movie", "title"},
			{"jellyfin", "/Items?Recursive=true&SearchTerm=Clip", "title"},
			{"jellyfin", "/Items?Recursive=true&SearchTerm=Clip&ParentId=" + view, "title"},
			{"jellyfin", "/Items?Ids=" + guid, "title"},
			{"jellyfin", "/Items/Latest?ParentId=" + view, "title"},
			{"jellyfin", "/Items/Latest", "title"},
			{"jellyfin", "/Search/Hints?searchTerm=Clip", "title"},
			{"jellyfin", "/Genres?ParentId=" + view, "group"},
			{"emby", "/Items?Recursive=true&ParentId=" + view, "title"},
			{"emby", "/Items/Latest?ParentId=" + view, "title"},
			{"emby", "/Genres?ParentId=" + view, "group"},
			{"plex", fmt.Sprintf("/library/sections/%d/all?type=1", libID), "title"},
			{"plex", fmt.Sprintf("/library/sections/%d/newest", libID), "title"},
			{"plex", fmt.Sprintf("/library/sections/%d/genre", libID), "group"},
			{"plex", fmt.Sprintf("/hubs/sections/%d", libID), "title"},
			{"plex", "/hubs/search?query=Clip", "title"},
			{"plex", "/hubs", ""},
			{"vela", fmt.Sprintf("/libraries/%d/items", libID), "title"},
			{"vela", fmt.Sprintf("/libraries/%d/rows", libID), "title"},
			{"vela", fmt.Sprintf("/libraries/%d/facets/%s", libID, decl.Key), "group"},

			{"vela", "/rows?placement=home", ""},
		} {
			prefix := map[string]string{"jellyfin": "/jellyfin", "emby": "/emby", "vela": "/vela/v0"}[look.app]
			code, body := call(look.app, "GET", prefix+look.path, "")
			title, group := strings.Contains(body, "Clip two"), strings.Contains(body, "Horror")
			if code != http.StatusOK || blocked && (title || group) || !blocked && (look.shows == "title" && !title || look.shows == "group" && !group) {
				t.Errorf("blocked=%v %s %s: %d, names the title %v, the group %v", blocked, look.app, look.path, code, title, group)
			}
		}
		for _, open := range []struct{ app, method, path, body string }{
			{"jellyfin", "GET", "/jellyfin/Items/" + guid, ""},
			{"jellyfin", "GET", "/jellyfin/Items/" + guid + "/Images/Primary", ""},
			{"jellyfin", "POST", "/jellyfin/Items/" + guid + "/PlaybackInfo", `{"IsPlayback":true}`},
			{"jellyfin", "GET", "/jellyfin/Videos/" + guid + "/stream?Static=true", ""},
			{"emby", "GET", "/emby/Items/" + guid + "/Images/Primary", ""},
			{"emby", "GET", "/emby/Videos/" + guid + "/stream?Static=true", ""},
			{"plex", "GET", "/library/metadata/" + key, ""},
			{"plex", "GET", "/library/metadata/" + key + "/thumb/1", ""},
			{"vela", "GET", "/vela/v0/titles/" + guid, ""},
			{"vela", "POST", "/vela/v0/playback", fmt.Sprintf(`{"idempotencyKey":"play-%d","titleId":%q,"client":{"device":{"id":"dev"},"maxWidth":1920,"maxHeight":1080,"hls":true}}`, viewer.ID, guid)},
		} {
			code, body := call(open.app, open.method, open.path, open.body)
			// The fixture has no encoder for Vela, so only "not found" counts.
			if hidden := code == http.StatusNotFound; hidden != blocked {
				t.Errorf("blocked=%v %s %s %s: %d %.200s", blocked, open.app, open.method, open.path, code, body)
			}
		}
	}
}
