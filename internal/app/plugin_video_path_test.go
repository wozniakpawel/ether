package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/plugins"
)

// Only a kind presented as home videos names an unidentified video by its
// plain title. The same video of any other kind keeps its film name. Lists,
// details and PlaybackInfo agree on every surface and for every viewer.
func TestPluginVideoPathFollowsItsKind(t *testing.T) {
	ctx := context.Background()
	a := setupTestAppWith(t, true, Options{fixtureDisableAvailability: true})
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	guest, err := local.CreateViewer(ctx, "path-guest", "fixture-secret-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}

	type kind struct {
		name, collection, folder string
		file                     string // on surfaces without a library name
		plexFile                 string
		folderKey, videoKey      core.RatingKey
		library                  core.LibraryID
	}
	kinds := []*kind{
		{name: "Clips", collection: "homevideos", folder: "Folder", file: "/Videos/Warm up", plexFile: "/Clips/Warm up"},
		{name: "Lessons", collection: "movies", folder: "Series",
			file: "/Movies/Warm up (2017)/Warm up (2017)", plexFile: "/Lessons/Warm up (2017)/Warm up (2017)"},
	}
	var libraries []core.LibraryID
	for _, k := range kinds {
		id := "community.example." + strings.ToLower(k.name)
		manifest := fmt.Sprintf(`{"id":%q,"version":"1.0.0","name":%q,
			"ether":{"protocol":1,"kind":"content","summary":"Unidentified videos","runtime":{"kind":"hosted","entry":"dist/plugin.js"},
			"capabilities":["catalog_provider","kind_resolver"],"contributes":{"mediaKinds":[{
				"key":"clip","label":"Clips","media":"video","library":{"name":%q},
				"levels":[{"key":"playlist","label":"Playlist","role":"collection"},{"key":"video","label":"Video","role":"item","playable":true}],
				"present":{"plex":{"base":"movie"},"silo":{"type":"movies"},
					"mediaBrowser":{"collectionType":%q,"itemTypes":{"playlist":%q,"video":"Video"}}},
				"sync":{"mode":"push"}}]}}}`, id, k.name, k.name, k.collection, k.folder)
		preview, err := a.pluginsRT.mgr.PreviewInstall(ctx, plugins.Source{Kind: "studio", Manifest: []byte(manifest),
			Files: map[string][]byte{"dist/plugin.js": []byte(`function handle() { return {status: 200, body: {status: "ok"}}; }`)}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.pluginsRT.mgr.Install(ctx, preview, plugins.InstallOptions{AcceptAddedPermissions: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := a.pluginsRT.pluginitems.UpsertItems(ctx, id, "clip", []core.KindItem{
			{ID: "p", Level: "playlist", Title: "Workout"},
			{ID: "v", Level: "video", ParentID: "p", Title: "Warm: up?", Year: 2017, Playable: true},
		}); err != nil {
			t.Fatal(err)
		}
		folder, library, err := a.pluginsRT.pluginitems.GetByExternal(ctx, id, "clip", "p")
		if err != nil {
			t.Fatal(err)
		}
		video, _, err := a.pluginsRT.pluginitems.GetByExternal(ctx, id, "clip", "v")
		if err != nil {
			t.Fatal(err)
		}
		k.folderKey, k.videoKey, k.library = folder.Key, video.Key, library
		libraries = append(libraries, library)
	}
	if err := a.users.UpdateUser(ctx, core.User{ID: guest, AllowedLibraries: libraries}); err != nil {
		t.Fatal(err)
	}
	a.frontends.publishLibrarySections()

	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	call := func(h http.Handler, method, target string, headers map[string]string, dst any) {
		t.Helper()
		r := httptest.NewRequest(method, target, strings.NewReader(`{"IsPlayback":false}`))
		r.RemoteAddr = "192.0.2.20:1234"
		r.Header.Set("Content-Type", "application/json")
		for name, value := range headers {
			r.Header.Set(name, value)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if err := json.Unmarshal(w.Body.Bytes(), dst); w.Code != http.StatusOK || err != nil {
			t.Fatalf("%s %s: %d %v %s", method, target, w.Code, err, w.Body)
		}
	}
	check := func(where, got, want string) {
		t.Helper()
		if strings.TrimSuffix(got, path.Ext(got)) != want {
			t.Errorf("%s: path = %q, want %s and an extension", where, got, want)
		}
	}

	type source struct{ Path string }
	type item struct {
		ID           string `json:"Id"`
		Path         string
		MediaSources []source
	}
	for _, protocol := range []core.Protocol{"jellyfin", "emby"} {
		inst, err := a.frontends.registry.Mount(ctx, protocol)
		if err != nil {
			t.Fatal(err)
		}
		defer a.frontends.registry.Unmount(ctx, protocol)
		for viewer, id := range map[string]int64{"owner": owner.ID, "guest": guest} {
			token, err := grants.Issue(ctx, id, nil, string(protocol), core.Device{ID: "infuse-" + viewer})
			if err != nil {
				t.Fatal(err)
			}
			headers := map[string]string{"Authorization": `MediaBrowser Client="Infuse-Direct", Device="iPhone", DeviceId="infuse-` + viewer + `", Version="8.5.9", Token="` + token + `"`}
			for _, k := range kinds {
				where := fmt.Sprintf("%s %s %s", protocol, viewer, k.name)
				guid := ids.RatingKeyGUID(k.videoKey)
				var list struct{ Items []item }
				call(inst.Handler(), http.MethodGet, "/Items?Fields=Path,MediaSources&ParentId="+ids.RatingKeyGUID(k.folderKey), headers, &list)
				if len(list.Items) != 1 || list.Items[0].ID != guid || len(list.Items[0].MediaSources) == 0 {
					t.Fatalf("%s list = %+v", where, list.Items)
				}
				check(where+" list", list.Items[0].Path, k.file)
				check(where+" list source", list.Items[0].MediaSources[0].Path, k.file)
				var detail item
				call(inst.Handler(), http.MethodGet, "/Items/"+guid, headers, &detail)
				if len(detail.MediaSources) == 0 {
					t.Fatalf("%s detail has no source", where)
				}
				check(where+" detail", detail.Path, k.file)
				check(where+" detail source", detail.MediaSources[0].Path, k.file)
				var info struct{ MediaSources []source }
				call(inst.Handler(), http.MethodPost, "/Items/"+guid+"/PlaybackInfo", headers, &info)
				if len(info.MediaSources) == 0 {
					t.Fatalf("%s PlaybackInfo has no source", where)
				}
				check(where+" PlaybackInfo", info.MediaSources[0].Path, k.file)
			}
		}
	}

	plexHeaders := map[string]string{"X-Plex-Token": "test-owner", "X-Plex-Client-Identifier": "path", "Accept": "application/json"}
	for _, k := range kinds {
		for _, target := range []string{fmt.Sprintf("/library/metadata/%d", k.videoKey), fmt.Sprintf("/library/sections/%d/all?type=1", k.library)} {
			var doc struct {
				MediaContainer struct {
					Metadata []struct {
						RatingKey string `json:"ratingKey"`
						Media     []struct {
							Part []struct {
								File string `json:"file"`
							}
						}
					}
				}
			}
			call(a.Handler(), http.MethodGet, target, plexHeaders, &doc)
			file := ""
			for _, row := range doc.MediaContainer.Metadata {
				if row.RatingKey == k.videoKey.String() && len(row.Media) != 0 && len(row.Media[0].Part) != 0 {
					file = row.Media[0].Part[0].File
				}
			}
			check("plex "+k.name+" "+target, file, k.plexFile)
		}
	}
}
