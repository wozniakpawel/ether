package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/perfharness"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/store"
)

// In a library with shows the genre usually stands on the show alone. A viewer
// who may not see the show doesn't find its seasons and episodes either.
func TestViewerLimitsReachTheEpisodesOfAPluginShow(t *testing.T) {
	ctx := t.Context()
	a := setupTestAppConfigured(t, true, Options{fixtureDisablePluginWriteChunkBudget: true, FixtureTranscoder: &operabilityTranscoder{max: 2},
		plextvHTTP: &http.Client{Transport: fakePlexTVTransport{}}}, func(c *config.Config) {
		own := map[string]any{"port": float64(0), "discovery": false}
		c.Frontends = map[string]config.Frontend{"plex": {Enabled: true}, "vela": {Enabled: true}, "jellyfin": {Enabled: true, Settings: own}, "emby": {Enabled: true, Settings: own}}
	})
	root := t.TempDir()
	file := filepath.Join(root, "part.ts")
	if err := os.WriteFile(file, []byte("recording"), 0o600); err != nil {
		t.Fatal(err)
	}
	const plugin = "ether.tales"
	kind := dvrKinds()[0]
	kind.Key, kind.Label, kind.Library.Name = "tale", "Tales", "Tales"
	kind.Fields = append(kind.Fields, plugins.KindField{Key: "genre", Type: "string", Label: "Genre"})
	lib, err := a.pluginsRT.kindCatalog.RegisterHostKind(ctx, adapters.HostKind{PluginID: plugin, Kind: kind, Root: func() string { return root }, Resolve: dvrResolve})
	if err != nil {
		t.Fatal(err)
	}
	hints, _ := json.Marshal(dvrHints{Path: file, DurationSec: 60})
	var items []core.KindItem
	for i, name := range []string{"Evil", "Calm", "Bare"} {
		show := core.KindItem{ID: name, Level: "show", Title: name + " Tale", Released: 1704067200}
		if genre := map[string]string{"Evil": `"Horror"`, "Calm": `"Drama"`}[name]; genre != "" {
			show.Fields = map[string]json.RawMessage{"genre": json.RawMessage(genre)}
		}
		items = append(items, show, core.KindItem{ID: name + "-s1", Level: "season", ParentID: name, Index: 1, Title: name + " Season"})
		for n := 1; n <= 2; n++ {
			items = append(items, core.KindItem{ID: fmt.Sprintf("%s-e%d", name, n), Level: "episode", ParentID: name + "-s1", Index: n, Title: fmt.Sprintf("%s Part %d", name, n),
				Released: 1704067200 + int64(i*10+n), Playable: true, Hints: hints, Fields: map[string]json.RawMessage{"duration": json.RawMessage("60")}})
		}
	}
	if _, err := a.pluginsRT.pluginitems.UpsertItems(ctx, plugin, kind.Key, items); err != nil {
		t.Fatal(err)
	}
	key := func(id string) core.RatingKey {
		t.Helper()
		item, _, err := a.pluginsRT.pluginitems.GetByExternal(ctx, plugin, kind.Key, id)
		if err != nil {
			t.Fatal(err)
		}
		return item.Key
	}
	if _, err := a.db.ExecContext(ctx, `INSERT INTO auth_users(id,plex_id,username,is_owner,active,created_at,updated_at)
		VALUES(1,101,'owner',1,1,0,0),(2,102,'parent',0,1,0,0),(3,103,'child',0,1,0,0)`); err != nil {
		t.Fatal(err)
	}
	viewers, err := perfharness.MintCredentials(ctx, a.db, 3)
	if err == nil {
		err = a.users.RefreshViewers(ctx)
	}
	if err == nil {
		err = a.safety.Put(ctx, 3, safety.Policy{BlockedGenres: []string{"horror"}})
	}
	if err != nil {
		t.Fatal(err)
	}
	// The pages leave a plugin's shelves out until they are made, and wait for them. A
	// server makes them beside its pages.
	serve, stop := context.WithCancel(ctx)
	served := make(chan struct{})
	go func() { defer close(served); store.ServeOnlineWork(serve, a.db, nil) }()
	t.Cleanup(func() { stop(); <-served })
	server := httptest.NewServer(a.Handler())
	t.Cleanup(server.Close)
	a.frontends.start(ctx, server.Listener.Addr())
	t.Cleanup(a.frontends.stop)

	for _, viewer := range viewers[1:] {
		blocked := viewer.ID == 3
		call := signInToApps(t, server.URL, viewer)
		_, views := call("jellyfin", "GET", "/jellyfin/UserViews", "")
		var list struct{ Items []struct{ Name, Id string } }
		_ = json.Unmarshal([]byte(views), &list)
		view := ""
		for _, v := range list.Items {
			if v.Name == "Tales" {
				view = v.Id
			}
		}
		looks := []struct{ app, path string }{
			{"plex", fmt.Sprintf("/library/sections/%d/all?type=2", lib.ID)}, {"plex", fmt.Sprintf("/library/sections/%d/all?type=3", lib.ID)}, {"plex", fmt.Sprintf("/library/sections/%d/all?type=4", lib.ID)},
			{"plex", fmt.Sprintf("/library/sections/%d/newest", lib.ID)}, {"plex", fmt.Sprintf("/library/sections/%d/recentlyAdded", lib.ID)}, {"plex", "/hubs/search?query=Part"}, {"plex", fmt.Sprintf("/hubs/sections/%d", lib.ID)}, {"plex", "/hubs"},
			{"vela", fmt.Sprintf("/libraries/%d/items", lib.ID)}, {"vela", fmt.Sprintf("/libraries/%d/rows", lib.ID)}, {"vela", "/rows?placement=home"},
		}
		for _, app := range []string{"jellyfin", "emby"} {
			for _, p := range []string{"/Items?ParentId=" + view, "/Items?Recursive=true&ParentId=" + view, "/Items?Recursive=true&IncludeItemTypes=Episode&ParentId=" + view, "/Items?Recursive=true&IncludeItemTypes=Season&ParentId=" + view,
				"/Items?Recursive=true&IncludeItemTypes=Episode", "/Items/Latest?ParentId=" + view, "/Items/Latest?IncludeItemTypes=Episode", "/Items?Recursive=true&SearchTerm=Part&ParentId=" + view, "/Items?Recursive=true&SearchTerm=Evil&ParentId=" + view,
				"/Items?Recursive=true&SearchTerm=Part", "/Search/Hints?searchTerm=Part", "/Shows/NextUp", "/Items?Recursive=true&SortBy=Random&IncludeItemTypes=Episode&ParentId=" + view} {
				looks = append(looks, struct{ app, path string }{app, p})
			}
		}
		for _, look := range looks {
			prefix := map[string]string{"jellyfin": "/jellyfin", "emby": "/emby", "vela": "/vela/v0"}[look.app]
			code, body := call(look.app, "GET", prefix+look.path, "")
			evil, rest := strings.Contains(body, "Evil"), strings.Contains(body, "Calm") && strings.Contains(body, "Bare")
			if whole := strings.Contains(look.path, "ParentId") || strings.Contains(look.path, "/all") || strings.Contains(look.path, "/items"); code != http.StatusOK || blocked && evil || whole && !strings.Contains(look.path, "=Evil") && !rest {
				t.Errorf("%s, %s %s: %d, the blocked show or a part of it %v, the others %v", viewer.Username, look.app, look.path, code, evil, rest)
			}
		}
		for _, id := range []string{"Evil", "Evil-s1", "Evil-e1", "Bare-e1", "Calm-e1"} {
			k := key(id)
			guid := ids.RatingKeyGUID(k)
			for _, open := range []struct{ app, method, path, body string }{
				{"jellyfin", "GET", "/jellyfin/Items/" + guid, ""}, {"jellyfin", "GET", "/jellyfin/Items?ParentId=" + guid, ""},
				{"jellyfin", "POST", "/jellyfin/Items/" + guid + "/PlaybackInfo", `{"IsPlayback":true}`},
				{"jellyfin", "GET", "/jellyfin/Videos/" + guid + "/stream?Static=true", ""}, {"emby", "GET", "/emby/Videos/" + guid + "/stream?Static=true", ""},
				{"plex", "GET", "/library/metadata/" + k.String(), ""}, {"plex", "GET", "/library/metadata/" + k.String() + "/children", ""},
				{"plex", "GET", "/library/metadata/" + k.String() + "/allLeaves", ""}, {"vela", "GET", "/vela/v0/titles/" + guid, ""}, {"vela", "GET", "/vela/v0/titles/" + guid + "/children", ""},
			} {
				code, body := call(open.app, open.method, open.path, open.body)
				if evil := strings.HasPrefix(id, "Evil"); blocked && evil && code != http.StatusNotFound && strings.Contains(body, "Evil") || blocked && evil && code == 200 && !strings.Contains(open.path, "hildren") && !strings.Contains(open.path, "ParentId") && !strings.Contains(open.path, "Leaves") {
					t.Errorf("%s %s of %s answers %d %.120s", open.app, open.path, id, code, body)
				} else if !evil && open.path == "/vela/v0/titles/"+guid && code != http.StatusOK {
					t.Errorf("%s: %s can't be opened: %d", viewer.Username, id, code)
				}
			}
		}
	}
}
