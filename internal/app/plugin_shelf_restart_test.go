package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/personalize"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPluginShelfRestartAcrossClientRoutes(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	const ownerToken = "fixture-shelf-owner"
	if err := cfg.Update(func(c *config.Config) error {
		c.SetupComplete = true
		c.Plex.Token = ownerToken
		c.Transcode.FFmpegPath = "/not-installed/ffmpeg"
		c.Frontends = map[string]config.Frontend{
			"plex":     {Enabled: true},
			"jellyfin": {Enabled: true, Settings: map[string]any{"port": float64(0), "discovery": false}},
			"emby":     {Enabled: true, Settings: map[string]any{"port": float64(0), "discovery": false}},
			"silo":     {Enabled: true, Settings: map[string]any{"port": float64(0), "discovery": false}},
			"vela":     {Enabled: true},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	open := func() *App {
		t.Helper()
		a, err := New(ctx, Options{
			DataDir: dir, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
			FixtureMedia:               &operabilityMedia{tmdb: 999, relID: "unused", body: []byte("media")},
			FixtureTranscoder:          &operabilityTranscoder{max: 2},
			plextvHTTP:                 &http.Client{Transport: fakePlexTVTransport{}},
			fixtureDisableAvailability: true, fixtureDisablePluginScheduler: true, fixtureDisablePluginWriteChunkBudget: true,
			fixtureEphemeralFrontendPorts: true,
			diskUsage:                     func() (int64, int64, error) { return 1 << 40, 1 << 39, nil },
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(a.Close)
		a.frontends.control.Reconcile(a.frontends.ctx, a.cfg.Read())
		a.frontends.publishLibrarySections()
		return a
	}
	a := open()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, ownerToken); err != nil {
		t.Fatal(err)
	}
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	const pluginID = "community.example.shelf-restart"
	const kind = "feature"
	const manifest = `{
		"id":"community.example.shelf-restart","version":"1.0.0","name":"Shelf Restart",
		"ether":{"protocol":1,"kind":"content","summary":"Fixture for shelf recovery","runtime":{"kind":"hosted","entry":"dist/plugin.js"},
		"capabilities":["catalog_provider","kind_resolver"],"contributes":{"mediaKinds":[{
			"key":"feature","label":"Features","media":"video","library":{"name":"Shelf Restart",
			"shelves":[{"key":"sample","label":"Archive selection","level":"feature","sort":"released"}]},
			"levels":[{"key":"feature","label":"Feature","role":"movie","playable":true}],
			"fields":[{"key":"contentRating","type":"string","label":"Rating"}],
			"present":{"plex":{"base":"movie"},"mediaBrowser":{"collectionType":"movies"},"silo":{"type":"Movie"}},
			"sync":{"mode":"push"}}]}}}`
	preview, err := a.pluginsRT.mgr.PreviewInstall(ctx, plugins.Source{Kind: "studio", Manifest: []byte(manifest),
		Files: map[string][]byte{"dist/plugin.js": []byte(`function handle() { return {status: 200, body: {status: "ok"}}; }`)}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.pluginsRT.mgr.Install(ctx, preview, plugins.InstallOptions{AcceptAddedPermissions: true}); err != nil {
		t.Fatal(err)
	}
	put := func(a *App, id, title, rating string, release int64) {
		t.Helper()
		if _, err := a.pluginsRT.pluginitems.UpsertItems(ctx, pluginID, kind, []core.KindItem{{
			ID: id, Level: kind, Title: title, Playable: true, Released: release,
			Fields: map[string]json.RawMessage{"contentRating": json.RawMessage(strconv.Quote(rating))},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	put(a, "permitted", "Shared Shelf Film", "PG", 1704067200)
	put(a, "restricted", "Owner Only Shelf Film", "R", 1706745600)
	_, library, err := a.pluginsRT.pluginitems.GetByExternal(ctx, pluginID, kind, "permitted")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.personalize.SavePage(ctx, core.RowPage{Key: core.PageHome, Rows: []core.Row{{
		Name: "Archive selection", Scope: core.RowScope{Libraries: []core.LibraryID{library}},
		Source:    core.RowSource{Kind: personalize.SourceShelf, Params: map[string]string{"shelf": "sample"}},
		Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 1, Audience: core.Audience{Mode: core.AudienceEveryone}},
	}}}); err != nil {
		t.Fatal(err)
	}
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	guest, err := local.CreateViewer(ctx, "shelf-guest", "fixture-secret-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.users.UpdateUser(ctx, core.User{ID: guest, AllowedLibraries: []core.LibraryID{library}, MaxContentRating: "PG"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{owner.ID, guest} {
		a.publishViewerPluginShelfAdmission(ctx, id)
	}
	a.frontends.publishLibrarySections()
	if err := store.DrainOnlineWork(ctx, a.db); err != nil {
		t.Fatal(err)
	}

	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	libraryGUID, err := ids.GUID(ids.View, int64(library))
	if err != nil {
		t.Fatal(err)
	}
	lib := strconv.FormatInt(int64(library), 10)
	type check struct {
		name, method, path, body string
		headers                  map[string]string
		owner                    bool
	}
	checks := []check{
		{"Plex", "GET", "/hubs?contentDirectoryID=" + lib + "&pinnedContentDirectoryID=" + lib + "&count=12&includeMeta=1", "",
			map[string]string{"X-Plex-Token": ownerToken, "X-Plex-Platform": "tvOS", "X-Plex-Product": "Plex for Apple TV", "Accept": "application/json"}, true},
		{"Console", "POST", "/ether/api/pages/library:" + lib + "~recommended/preview", fmt.Sprintf(`{"viewer":%d,"count":12}`, guest),
			map[string]string{"X-Plex-Token": ownerToken, "X-Ether-Request": "1", "Content-Type": "application/json"}, false},
	}
	for _, surface := range []string{"vela", "silo", "jellyfin", "emby"} {
		device := core.Device{ID: "fixture-" + surface}
		token, err := grants.Issue(ctx, guest, nil, surface, device)
		if err != nil {
			t.Fatal(err)
		}
		switch surface {
		case "vela":
			if _, err := grants.IssueRefresh(ctx, surface, token, device); err != nil {
				t.Fatal(err)
			}
			checks = append(checks, check{"Vela", "GET", "/vela/v0/libraries/" + lib + "/rows", "",
				map[string]string{"Authorization": "Bearer " + token, "X-Vela-Device-Id": device.ID}, false})
		case "silo":
			checks = append(checks, check{"Silo", "GET", "/api/v2/user/libraries", "",
				map[string]string{"Authorization": "Bearer " + token, "X-Silo-Device-Id": device.ID, "X-Silo-Client": "tv"}, false})
		default:
			checks = append(checks, check{surface, "GET", "/" + surface + "/Movies/Recommendations?ParentId=" + libraryGUID + "&CategoryLimit=10&ItemLimit=12", "",
				map[string]string{"Authorization": fmt.Sprintf(`MediaBrowser Client="Fixture", Device="TV", DeviceId=%q, Version="10.9.0", Token=%q`, device.ID, token)}, false})
		}
	}
	unlistedIndexPending := false
	checkShelfAdmission := false
	call := func(a *App, c check) (int, string, http.Header) {
		t.Helper()
		request := ctx
		var stats *store.QueryStats
		if unlistedIndexPending || checkShelfAdmission && c.name == "Console" {
			request, stats = store.WithQueryStats(request)
			stats.TrackAllStatements()
		}
		r := httptest.NewRequestWithContext(request, c.method, c.path, strings.NewReader(c.body))
		r.Host = "localhost:32400"
		r.RemoteAddr = "127.0.0.1:40100"
		for name, value := range c.headers {
			r.Header.Set(name, value)
		}
		w := httptest.NewRecorder()
		started := time.Now()
		a.Handler().ServeHTTP(w, r)
		if stats != nil {
			admitted := false
			for _, stat := range stats.Statements() {
				if unlistedIndexPending && strings.Contains(stat.SQL, "(item_flags & 2) <> 0") {
					t.Fatalf("%s searched for unlisted items with the index pending", c.name)
				}
				if strings.Contains(stat.SQL, " AS shelf_idx") && strings.Contains(stat.SQL, "plugin_shelf_entry") &&
					strings.Contains(stat.SQL, "(i.item_flags & 2) = 0") {
					admitted = true
				}
			}
			if checkShelfAdmission && c.name == "Console" && !admitted {
				t.Fatal("the mounted shelf preview did not use the published admission index with live unlisting")
			}
			t.Logf("%s with pluginitems/92 pending=%t: HTTP %d in %s", c.name, unlistedIndexPending, w.Code, time.Since(started))
		}
		return w.Code, w.Body.String(), w.Header()
	}
	assert := func(stage string, c check, a *App, refreshed bool) {
		t.Helper()
		status, body, headers := call(a, c)
		partial := headers.Get("X-Ether-Home-Partial")
		if c.name == "Plex" && stage == "first request after restart" && (partial != "1" || headers.Get("Cache-Control") != "no-store") {
			t.Errorf("first Plex Home lost refresh headers: %v", headers)
		}
		if c.name == "Plex" && stage == "after ordinary Home work" && partial != "" {
			t.Errorf("finished Plex Home still has refresh headers: %v", headers)
		}
		if status != 200 || !strings.Contains(body, "Shared Shelf Film") || strings.Contains(body, "Owner Only Shelf Film") != c.owner ||
			strings.Contains(body, "New Shelf Film") != refreshed || strings.Contains(body, "Unlisted Upgrade Film") {
			t.Errorf("%s %s: HTTP %d partial=%q, %s", stage, c.name, status, partial, body[:min(len(body), 1800)])
		}
	}
	for i, c := range checks {
		if c.name == "Plex" {
			discover := c
			discover.path = "/library/sections"
			status, body, _ := call(a, discover)
			var sections struct {
				MediaContainer struct{ Directory []struct{ Key, Title string } }
			}
			if status != 200 || json.Unmarshal([]byte(body), &sections) != nil {
				t.Fatalf("Plex sections: %d %s", status, body)
			}
			for _, section := range sections.MediaContainer.Directory {
				if section.Title == "Shelf Restart" {
					c.path = "/hubs?contentDirectoryID=1," + section.Key + "&pinnedContentDirectoryID=1," + section.Key + "&count=12&includeMeta=1&excludeFields=summary"
					checks[i] = c
				}
			}
		}
		if c.name == "Silo" {
			status, body, _ := call(a, c)
			var views struct{ Items []struct{ ID, Name string } }
			if status != 200 || json.Unmarshal([]byte(body), &views) != nil {
				t.Fatalf("Silo views: %d %s", status, body)
			}
			for _, view := range views.Items {
				if view.Name == "Shelf Restart" {
					c.path = "/api/v2/library/" + view.ID + "/sections"
					checks[i] = c
				}
			}
		}
		assert("prime", c, a, false)
	}
	if t.Failed() {
		return
	}
	if err := store.DrainOnlineWork(ctx, a.db); err != nil {
		t.Fatal(err)
	}
	a.Close()
	a = open()
	put(a, "new", "New Shelf Film", "PG", 1709251200)
	store.UseTestConnections(t, a.db)
	release := store.HoldBackgroundWriters(ctx, a.db)
	t.Cleanup(release)
	for _, statement := range []string{
		`UPDATE plugin_shelf_library SET epoch=epoch+1 WHERE library_id=?`,
		`UPDATE plugin_shelf_policy SET since=(SELECT epoch FROM plugin_shelf_library WHERE library_id=plugin_shelf_policy.library_id) WHERE library_id=?`,
	} {
		if _, err := a.db.ExecContext(ctx, statement, library); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range checks {
		assert("first request after restart", c, a, false)
	}
	epoch := core.HomeWorkEpoch()
	release()
	if err := store.DrainOnlineWork(ctx, a.db); err != nil {
		t.Fatal(err)
	}
	if core.HomeWorkEpoch() == epoch {
		t.Fatal("admission completion did not wake pending pages")
	}
	for _, c := range checks {
		assert("after ready event", c, a, true)
	}
	if !a.quiesce(ctx, 4*time.Second) {
		t.Fatal("ordinary Home work did not finish")
	}
	assert("after ordinary Home work", checks[0], a, true)
	if t.Failed() {
		return
	}

	a.Close()
	a = open()
	holdPluginUnlistedIndex(t, a)
	if _, err := a.pluginsRT.pluginitems.UpsertItems(ctx, pluginID, kind, []core.KindItem{{
		ID: "unlisted", Level: kind, Title: "Unlisted Upgrade Film", Playable: true, Hidden: true, Released: 1711929600,
	}}); err != nil {
		t.Fatal(err)
	}
	unlistedIndexPending = true
	checkShelfAdmission = true
	// Plex's Home waits 13 of its 15 seconds for a shelf that is still to be made. A
	// server makes it beside its pages, and doesn't make the index by that.
	serve, stop := context.WithCancel(ctx)
	served := make(chan struct{})
	go func() { defer close(served); store.ServeOnlineWork(serve, a.db, nil) }()
	stopServing := sync.OnceFunc(func() { stop(); <-served })
	t.Cleanup(stopServing)
	for _, c := range checks {
		assert("cold with the visibility index held back", c, a, true)
	}
	stopServing()
	if err := store.Migrate(ctx, a.db); err != nil {
		t.Fatal(err)
	}
	store.UseTestConnections(t, a.db)
	unlistedIndexPending = false
	assert("after the visibility index is ready", checks[1], a, true)
	if _, err := a.pluginsRT.pluginitems.UpsertItems(ctx, pluginID, kind, []core.KindItem{{
		ID: "new", Level: kind, Title: "New Shelf Film", Playable: true, Hidden: true, Released: 1709251200,
		Fields: map[string]json.RawMessage{"contentRating": json.RawMessage(`"PG"`)},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := store.DrainOnlineWork(ctx, a.db); err != nil {
		t.Fatal(err)
	}
	for _, c := range checks {
		if c.name == "Plex" {
			// The stored Home is shown once more: the film is still theirs to play.
			for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
				if _, body, _ := call(a, c); !strings.Contains(body, "New Shelf Film") {
					break
				}
			}
		}
		assert("after unlisting a previously visible film", c, a, false)
	}
}
