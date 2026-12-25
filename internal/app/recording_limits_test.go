package app

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"github.com/braedonsaunders/ether/internal/perfharness"
	"github.com/braedonsaunders/ether/internal/safety"
)

// A genre the guide names counts for a recording as for any other title, in
// every app, whichever recording of a show was made first and also for the
// recordings made before their genres reached the library.
func TestViewerLimitsApplyToRecordings(t *testing.T) {
	ctx := t.Context()
	a := setupTestAppConfigured(t, true, Options{fixtureDisablePluginWriteChunkBudget: true, FixtureTranscoder: &operabilityTranscoder{max: 2},
		plextvHTTP: &http.Client{Transport: fakePlexTVTransport{}}}, func(c *config.Config) {
		own := map[string]any{"port": float64(0), "discovery": false}
		c.Frontends = map[string]config.Frontend{"plex": {Enabled: true}, "vela": {Enabled: true}, "jellyfin": {Enabled: true, Settings: own}, "emby": {Enabled: true, Settings: own}}
	})
	l := a.liveDVRLibrary
	if l == nil {
		t.Fatal("no recordings library")
	}
	root := t.TempDir()
	if err := a.cfg.Update(func(c *config.Config) error { c.LiveTV.DVR.Path = root; return nil }); err != nil {
		t.Fatal(err)
	}
	record := func(id string, p dvr.Programme) {
		t.Helper()
		path := filepath.Join(root, id+".ts")
		if err := os.WriteFile(path, []byte("recording"), 0o600); err != nil {
			t.Fatal(err)
		}
		p.Start = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		if err := l.store.SaveRecording(ctx, &dvr.Recording{ID: id, UserID: 1, Status: dvr.JobCompleted, Path: path, SizeBytes: 9, DurationMS: 60000, Programme: p}); err != nil {
			t.Fatal(err)
		}
	}
	project := func() {
		t.Helper()
		for more := true; more; {
			var err error
			if more, err = l.sync(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	episode := func(show string, n int, genres ...string) dvr.Programme {
		return dvr.Programme{Title: show, EpisodeTitle: fmt.Sprintf("%s part %d", show, n), MediaType: "episode", Season: 1, Episode: n, Genres: genres}
	}
	// An ordinary film of the same genre, for the genres Plex lists.
	if err := a.catalog.UpsertDetailedTitle(ctx, core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Plain Film", Year: 2020, Genres: []string{"Horror", "Comedy"}, Released: time.Unix(1577836800, 0)}); err != nil {
		t.Fatal(err)
	}
	record("a-film", dvr.Programme{Title: "Evil Film", MediaType: "movie", Genres: []string{"Movie", "HORROR"}})
	record("b-film", dvr.Programme{Title: "Calm Film", MediaType: "movie", Genres: []string{"Movie"}})
	record("c-first", episode("Evil First", 1, "Horror"))
	for i := range 4 {
		record(fmt.Sprintf("d-plain-%d", i), episode(fmt.Sprintf("Calm Talk %d", i), 1))
	}
	project()
	record("e-first", episode("Evil First", 2, "Drama"))
	record("f-last", episode("Evil Last", 1, "Drama"))
	project()
	record("g-last", episode("Evil Last", 2, "Horror"))
	project()

	if _, err := a.db.ExecContext(ctx, `INSERT INTO auth_users(id,plex_id,username,is_owner,active,created_at,updated_at)
		VALUES(1,101,'owner',1,1,0,0),(2,102,'parent',0,1,0,0),(3,103,'child',0,1,0,0),(4,104,'labels',0,1,0,0)`); err != nil {
		t.Fatal(err)
	}
	viewers, err := perfharness.MintCredentials(ctx, a.db, 4)
	if err == nil {
		err = a.users.RefreshViewers(ctx)
	}
	if err == nil {
		err = a.safety.Put(ctx, 3, safety.Policy{BlockedGenres: []string{" horror "}})
	}
	if err == nil {
		err = a.safety.Put(ctx, 4, safety.Policy{AllowedTags: []string{"kids"}})
	}
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(a.Handler())
	t.Cleanup(server.Close)
	a.frontends.start(ctx, server.Listener.Addr())
	t.Cleanup(a.frontends.stop)

	apps := map[int64]func(app, method, path, body string) (int, string){}
	check := func(state string) {
		t.Helper()
		film, filmLib, err := l.items.GetByExternal(ctx, dvrLibraryPlugin, dvrMoviesKind, "rec-a-film")
		if err != nil {
			t.Fatal(err)
		}
		part, tvLib, err := l.items.GetByExternal(ctx, dvrLibraryPlugin, dvrTVKind, "rec-f-last")
		if err != nil {
			t.Fatal(err)
		}
		for _, viewer := range viewers[1:] {
			if apps[viewer.ID] == nil {
				apps[viewer.ID] = signInToApps(t, server.URL, viewer)
			}
			call := apps[viewer.ID]
			_, views := call("jellyfin", "GET", "/jellyfin/UserViews", "")
			var list struct{ Items []struct{ Name, Id string } }
			_ = json.Unmarshal([]byte(views), &list)
			view := map[string]string{}
			for _, v := range list.Items {
				view[v.Name] = v.Id
			}
			// Only the parent is without limits. No recording carries a label, so
			// a viewer who may see labelled titles only sees none of them.
			evil, calm := viewer.ID == 2, viewer.ID != 4
			// Until the update knows a recording's genres, it is hidden from a
			// viewer with a blocked one.
			waits := state == "during the update" && viewer.ID == 3
			looks := []struct{ app, path string }{
				{"jellyfin", "/Items?Recursive=true&SearchTerm=Evil"}, {"jellyfin", "/Items/Latest"}, {"jellyfin", "/Search/Hints?searchTerm=Evil"},
				{"emby", "/Items?Recursive=true&SearchTerm=Evil"}, {"emby", "/Items/Latest"},
				{"plex", fmt.Sprintf("/library/sections/%d/all?type=1", filmLib)}, {"plex", fmt.Sprintf("/library/sections/%d/all?type=2", tvLib)}, {"plex", fmt.Sprintf("/library/sections/%d/all?type=4", tvLib)},
				{"plex", fmt.Sprintf("/library/sections/%d/newest", tvLib)}, {"plex", fmt.Sprintf("/hubs/sections/%d", tvLib)}, {"plex", "/hubs/search?query=Evil"}, {"plex", "/hubs"},
				{"vela", fmt.Sprintf("/libraries/%d/items", filmLib)}, {"vela", fmt.Sprintf("/libraries/%d/items", tvLib)}, {"vela", fmt.Sprintf("/libraries/%d/rows", tvLib)}, {"vela", "/rows?placement=home"},
			}
			for _, app := range []string{"jellyfin", "emby"} {
				for _, name := range []string{"Recorded TV", "Recorded Movies"} {
					looks = append(looks, struct{ app, path string }{app, "/Items?ParentId=" + view[name]}, struct{ app, path string }{app, "/Items?Recursive=true&ParentId=" + view[name]}, struct{ app, path string }{app, "/Items?Recursive=true&SearchTerm=Evil&ParentId=" + view[name]}, struct{ app, path string }{app, "/Items/Latest?ParentId=" + view[name]})
				}
			}
			for _, look := range looks {
				prefix := map[string]string{"jellyfin": "/jellyfin", "emby": "/emby", "vela": "/vela/v0"}[look.app]
				code, body := call(look.app, "GET", prefix+look.path, "")
				sawEvil, sawCalm := strings.Contains(body, "Evil"), strings.Contains(body, "Calm")
				// Rows and a search of the whole server may leave recordings out.
				full := !strings.Contains(look.path, "rows") && !strings.Contains(look.path, "hubs") && (!strings.Contains(look.path, "earchTerm") || strings.Contains(look.path, "ParentId"))
				named := strings.Contains(look.path, "Evil")
				if code != http.StatusOK || sawEvil && !evil || sawCalm && !calm || full && (evil && !sawEvil || calm && !waits && !named && !sawCalm) {
					t.Errorf("%s, %s, %s %s: %d, blocked recording %v, other recording %v", state, viewer.Username, look.app, look.path, code, sawEvil, sawCalm)
				}
			}
			if _, genres := call("plex", "GET", "/library/sections/1/genre", ""); viewer.ID != 4 && (strings.Contains(genres, "Horror") != evil || !strings.Contains(genres, "Comedy")) {
				t.Errorf("%s, %s, plex genres: %s", state, viewer.Username, genres)
			}
			for _, key := range []core.RatingKey{film.Key, part.Key} {
				guid := ids.RatingKeyGUID(key)
				for _, open := range []struct{ app, method, path, body string }{
					{"jellyfin", "GET", "/jellyfin/Items/" + guid, ""},
					{"jellyfin", "POST", "/jellyfin/Items/" + guid + "/PlaybackInfo", `{"IsPlayback":true}`},
					{"jellyfin", "GET", "/jellyfin/Videos/" + guid + "/stream?Static=true", ""},
					{"emby", "GET", "/emby/Videos/" + guid + "/stream?Static=true", ""},
					{"plex", "GET", "/library/metadata/" + key.String(), ""},
					{"vela", "GET", "/vela/v0/titles/" + guid, ""},
					{"vela", "POST", "/vela/v0/playback", fmt.Sprintf(`{"idempotencyKey":"play-%s-%d-%d","titleId":%q,"client":{"device":{"id":"dev"},"maxWidth":1920,"maxHeight":1080,"hls":true}}`, state, viewer.ID, key, guid)},
				} {
					code, body := call(open.app, open.method, open.path, open.body)
					// The fixture has no encoder, so only "not found" counts.
					if hidden := code == http.StatusNotFound; hidden == evil {
						t.Errorf("%s, %s, %s %s %s: %d %.200s", state, viewer.Username, open.app, open.method, open.path, code, body)
					}
				}
			}
		}
	}
	check("new")
	// What a server held before: items without genres, and the recordings
	// queued once more by the upgrade.
	for _, kind := range []string{dvrTVKind, dvrMoviesKind} {
		page, err := l.items.KindItems(ctx, dvrLibraryPlugin, kind, "", 100)
		if err != nil {
			t.Fatal(err)
		}
		for i := range page.Items {
			delete(page.Items[i].Fields, "genres")
			var h dvrHints
			if json.Unmarshal(page.Items[i].Hints, &h) == nil && h.Path != "" {
				h.Genres = nil
				page.Items[i].Hints, _ = json.Marshal(h)
			}
		}
		if _, err := l.items.UpsertItems(ctx, dvrLibraryPlugin, kind, page.Items); err != nil {
			t.Fatal(kind, err)
		}
	}
	if _, err := a.db.ExecContext(ctx, `INSERT INTO livetv_dvr_projection(id,data,deleted) SELECT id,data,0 FROM livetv_dvr_recordings WHERE status='completed'`); err != nil {
		t.Fatal(err)
	}
	a.recordingGenres.settled.Store(false)
	check("during the update") // fewer than a batch wait, but all of them
	project()
	check("update")

	// The blocked recording goes, and with it what hid the rest of its show.
	if _, err := a.db.ExecContext(ctx, `DELETE FROM livetv_dvr_recordings WHERE id='g-last'`); err != nil {
		t.Fatal(err)
	}
	project()
	part, _, err := l.items.GetByExternal(ctx, dvrLibraryPlugin, dvrTVKind, "rec-f-last")
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := apps[viewers[2].ID]("plex", "GET", "/library/metadata/"+part.Key.String(), ""); code != http.StatusOK {
		t.Errorf("the show stays hidden without its blocked recording: %d", code)
	}

	// A recording whose own record is damaged stays hidden with its show. Those
	// behind it get their genres, also when the update queues them after the
	// first pass.
	exec := func(query string) {
		t.Helper()
		if _, err := a.db.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	exec(`DELETE FROM schema_migrations WHERE component='livetv_dvr_recording_genres'`)
	const queue = `INSERT INTO livetv_dvr_projection(id,data,deleted) SELECT id,data,0 FROM livetv_dvr_recordings WHERE status='completed'`
	exec(queue + ` AND id IN ('a-film','d-plain-0')`)
	exec(`UPDATE livetv_dvr_projection SET data='{'`)
	a.recordingGenres.settled.Store(false)
	l.changed()
	for hidden := a.recordingGenres.announced.Load(); hidden == nil || !hidden.All; hidden = a.recordingGenres.announced.Load() {
		time.Sleep(time.Millisecond)
	}
	exec(queue + ` ON CONFLICT(id) DO NOTHING`)
	exec(`INSERT INTO schema_migrations(component,version) VALUES('livetv_dvr_recording_genres',1)`)
	for hidden := a.recordingGenresUnknown(ctx, ""); hidden.All || len(hidden.Tops) != 2; hidden = a.recordingGenresUnknown(ctx, "") {
		time.Sleep(time.Millisecond)
	}
	child := apps[viewers[2].ID]
	for id, want := range map[string]int{"d-plain-0": http.StatusNotFound, "b-film": http.StatusOK} {
		item, _, err := l.items.GetByExternal(ctx, dvrLibraryPlugin, map[bool]string{true: dvrMoviesKind, false: dvrTVKind}[id == "b-film"], "rec-"+id)
		if err != nil {
			t.Fatal(err)
		}
		if code, _ := child("plex", "GET", "/library/metadata/"+item.Key.String(), ""); code != want {
			t.Errorf("%s next to a damaged recording: %d, want %d", id, code, want)
		}
	}
	lib, err := l.libs.ByPluginKind(ctx, dvrLibraryPlugin, dvrTVKind)
	if err != nil {
		t.Fatal(err)
	}
	if _, body := child("vela", "GET", fmt.Sprintf("/vela/v0/libraries/%d/items", lib.ID), ""); strings.Contains(body, "Calm Talk 0") || !strings.Contains(body, "Calm Talk 1") {
		t.Errorf("shows next to a damaged recording: %.300s", body)
	}
}

// signInToApps signs a viewer in to each app and returns how to ask it.
func signInToApps(t *testing.T, server string, viewer perfharness.Viewer) func(app, method, path, body string) (int, string) {
	t.Helper()
	headers := map[string]map[string]string{}
	call := func(app, method, path, body string) (int, string) {
		t.Helper()
		req, _ := http.NewRequestWithContext(t.Context(), method, server+path, strings.NewReader(body))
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
		fmt.Sprintf(`{"idempotencyKey":%q,"username":%q,"password":%q,"device":{"id":"dev","name":"dev","platform":"web"}}`, rand.Text(), viewer.Username, perfharness.Password))}
	return call
}
