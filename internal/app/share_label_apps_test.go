package app

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/perfharness"
	"github.com/braedonsaunders/ether/internal/safety"
)

// A share limited to a label shows only titles that carry it: in every app, in
// lists, search and on Home, and by their own address. The label can be in use
// as a tag or only be known as the name of a collection.
func TestShareLabelHoldsInEveryApp(t *testing.T) {
	for _, tagged := range []bool{true, false} {
		t.Run(fmt.Sprintf("in use as a tag %v", tagged), func(t *testing.T) { testShareLabelApps(t, tagged) })
	}
}

func testShareLabelApps(t *testing.T, tagged bool) {
	ctx := t.Context()
	a := setupTestAppConfigured(t, true, Options{CatalogNow: perfGateNow, fixtureNow: perfGateNow, fixtureDisablePluginScheduler: true,
		plextvHTTP: &http.Client{Transport: fakePlexTVTransport{}}}, func(c *config.Config) {
		own := map[string]any{"port": float64(0), "discovery": false}
		c.Frontends = map[string]config.Frontend{"plex": {Enabled: true}, "vela": {Enabled: true},
			"jellyfin": {Enabled: true, Settings: own}, "emby": {Enabled: true, Settings: own}, "silo": {Enabled: true, Settings: own}}
	})
	released := perfGateNow().AddDate(-1, 0, 0)
	carries, plain, other, show := core.MovieKey(8101), core.MovieKey(8102), core.MovieKey(8103), core.ShowKey(8104)
	name := "Kids"
	if tagged {
		name = ""
	}
	for _, title := range []core.Title{
		{Key: carries, IDs: core.IDs{TMDB: 8101}, Type: core.TypeMovie, Title: "Harbour Label", CollectionName: name, ContentRating: "G", Popularity: 9, Released: released},
		{Key: plain, IDs: core.IDs{TMDB: 8102}, Type: core.TypeMovie, Title: "Harbour Plain", ContentRating: "G", Popularity: 8, Released: released},
		{Key: other, IDs: core.IDs{TMDB: 8103}, Type: core.TypeMovie, Title: "Harbour Other", CollectionName: "Other", ContentRating: "G", Popularity: 7, Released: released},
		{Key: show, IDs: core.IDs{TMDB: 8104}, Type: core.TypeShow, Title: "Harbour Stage", ContentRating: "TV-G", Popularity: 6, Released: released, LastAirDate: released, LeafCount: 1},
	} {
		if err := a.catalog.UpsertDetailedTitle(ctx, title); err != nil {
			t.Fatal(err)
		}
	}
	if tagged {
		if tags, err := a.catalog.BulkTags(ctx, []core.RatingKey{carries}, []string{"Kids"}, nil); err != nil || len(tags.Skipped) != 0 {
			t.Fatalf("tag: %+v, %v", tags, err)
		}
	}
	if _, err := a.db.ExecContext(ctx, `INSERT INTO auth_users(id,plex_id,username,is_owner,active,created_at,updated_at)
		VALUES(1,101,'owner',1,1,0,0),(2,102,'parent',0,1,0,0),(3,103,'child',0,1,0,0)`); err != nil {
		t.Fatal(err)
	}
	viewers, err := perfharness.MintCredentials(ctx, a.db, 3)
	if err == nil {
		err = a.users.RefreshViewers(ctx)
	}
	if err != nil {
		t.Fatal(err)
	}
	a.safety.SetPlexShare(func(u *core.User) safety.PlexShare {
		if u == nil || u.ID != 3 {
			return safety.PlexShare{}
		}
		return safety.PlexShare{FilterMovies: "label=Kids", FilterTelevision: "label=Kids"}
	})
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(a.Handler())
	t.Cleanup(server.Close)
	a.frontends.start(ctx, server.Listener.Addr())
	t.Cleanup(a.frontends.stop)

	hidden := []string{"Harbour Plain", "Harbour Other", "Harbour Stage"}
	for _, viewer := range viewers[1:] {
		limited := viewer.ID == 3
		headers := map[string]map[string]string{"plex": {"X-Plex-Token": viewer.PlexToken, "X-Plex-Client-Identifier": "dev"}}
		for _, app := range []string{"jellyfin", "emby", "vela", "silo"} {
			device := core.Device{ID: "dev-" + app}
			token, err := grants.Issue(ctx, viewer.ID, nil, app, device)
			if err != nil {
				t.Fatal(err)
			}
			switch app {
			case "vela":
				if _, err := grants.IssueRefresh(ctx, app, token, device); err != nil {
					t.Fatal(err)
				}
				headers[app] = map[string]string{"Authorization": "Bearer " + token, "X-Vela-Device-Id": device.ID}
			case "silo":
				headers[app] = map[string]string{"Authorization": "Bearer " + token, "X-Silo-Device-Id": device.ID, "X-Silo-Client": "tv"}
			default:
				headers[app] = map[string]string{"Authorization": fmt.Sprintf(`MediaBrowser Client="Web", Device="Browser", DeviceId=%q, Version="10.9.0", Token=%q`, device.ID, token)}
			}
		}
		call := func(app, path string) (int, string) {
			t.Helper()
			method, body := "GET", ""
			if path == "/vela/v0/search" {
				method, body = "POST", fmt.Sprintf(`{"idempotencyKey":"harbour-%d","query":"Harbour","mode":"fast","limit":20}`, viewer.ID)
			}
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
		for _, look := range []struct {
			app, path string
			names     bool // it names the titles to who may see them
		}{
			{"plex", "/library/sections/1/all?type=1", true},
			{"plex", "/library/sections/2/all?type=2", true},
			{"plex", "/library/sections/1/newest", true},
			{"plex", "/hubs/sections/1", false},
			{"plex", "/hubs/search?query=Harbour", true},
			{"plex", "/hubs", false},
			{"jellyfin", "/jellyfin/Items?Recursive=true&IncludeItemTypes=Movie,Series", true},
			{"jellyfin", "/jellyfin/Items?Recursive=true&SearchTerm=Harbour", true},
			{"jellyfin", "/jellyfin/Search/Hints?searchTerm=Harbour", true},
			{"jellyfin", "/jellyfin/Items/Latest", false},
			{"emby", "/emby/Items?Recursive=true&IncludeItemTypes=Movie,Series", true},
			{"emby", "/emby/Items?Recursive=true&SearchTerm=Harbour", true},
			{"emby", "/emby/Items/Latest", false},
			{"vela", "/vela/v0/libraries/1/items", true},
			{"vela", "/vela/v0/libraries/2/items", true},
			{"vela", "/vela/v0/libraries/1/rows", false},
			{"vela", "/vela/v0/search", true},
			{"vela", "/vela/v0/rows?placement=home", false},
			{"silo", "/silo/api/v2/catalog?q=Harbour", true},
			{"silo", "/silo/api/v2/home/sections", false},
		} {
			code, body := call(look.app, look.path)
			if code != http.StatusOK {
				t.Errorf("limited=%v %s: HTTP %d %.200s", limited, look.path, code, body)
				continue
			}
			shown := 0
			for _, title := range hidden {
				if strings.Contains(body, title) {
					shown++
				}
			}
			movies := !strings.Contains(look.path, "sections/2") && !strings.Contains(look.path, "libraries/2")
			if limited && shown > 0 {
				t.Errorf("%s shows %d titles that don't carry the label", look.path, shown)
			}
			if look.names && (!limited && shown == 0 || movies && !strings.Contains(body, "Harbour Label")) {
				t.Errorf("limited=%v %s doesn't show what it may: %.300s", limited, look.path, body)
			}
		}
		for _, title := range []struct {
			key   core.RatingKey
			shown bool
		}{{carries, true}, {plain, !limited}, {other, !limited}, {show, !limited}} {
			guid := ids.RatingKeyGUID(title.key)
			for app, path := range map[string]string{
				"plex": "/library/metadata/" + title.key.String(), "jellyfin": "/jellyfin/Items/" + guid, "emby": "/emby/Items?Ids=" + guid,
				"vela": "/vela/v0/titles/" + guid, "silo": "/silo/api/v2/catalog/items/" + guid,
			} {
				code, body := call(app, path)
				if shown := code == http.StatusOK && strings.Contains(body, "Harbour"); shown != title.shown {
					t.Errorf("limited=%v %s: %d, shown %v, %.200s", limited, path, code, shown, body)
				}
				if !json.Valid([]byte(body)) && code == http.StatusOK {
					t.Errorf("%s: %.100s", path, body)
				}
			}
		}
	}
}
