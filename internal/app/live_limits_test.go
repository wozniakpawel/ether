package app

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/perfharness"
	"github.com/braedonsaunders/ether/internal/safety"
)

// A genre the guide names counts for the channels, the guide and the catch-up
// of a provider, in every app. A programme without a genre stays.
func TestViewerLimitsApplyToLiveTV(t *testing.T) {
	ctx := t.Context()
	a := setupTestAppConfigured(t, true, Options{fixtureDisablePluginWriteChunkBudget: true, FixtureTranscoder: &operabilityTranscoder{max: 2},
		plextvHTTP: &http.Client{Transport: fakePlexTVTransport{}}}, func(c *config.Config) {
		own := map[string]any{"port": float64(0), "discovery": false}
		c.Frontends = map[string]config.Frontend{"plex": {Enabled: true}, "vela": {Enabled: true}, "jellyfin": {Enabled: true, Settings: own}, "emby": {Enabled: true, Settings: own}}
	})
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
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) }))
	t.Cleanup(upstream.Close)
	now := time.Now().UTC().Truncate(time.Minute)
	stamp := func(at time.Time) string { return at.Format("20060102150405 -0700") }
	playlist, guide := "#EXTM3U\n", "<tv>"
	// Each channel has shown one programme, shows one now and shows one next.
	for _, c := range []struct {
		id              string
		past, now, next [2]string
	}{
		{"one", [2]string{"Evil Past", "Movie</category><category>HORROR"}, [2]string{"Calm One", "Drama"}, [2]string{"Evil Next", "Horror"}},
		{"two", [2]string{"Calm Past", "Drama"}, [2]string{"Evil Now", "horror"}, [2]string{"Calm Two", "Drama"}},
		{"three", [2]string{"Bare Past", ""}, [2]string{"Bare Now", ""}, [2]string{"Bare Next", ""}},
	} {
		playlist += fmt.Sprintf("#EXTINF:-1 tvg-id=%q catchup=\"default\" catchup-days=\"3\" catchup-source=\"%s/archive?utc={utc}\",Channel %s\n%s/%s.ts\n", c.id, upstream.URL, c.id, upstream.URL, c.id)
		guide += fmt.Sprintf("<channel id=%q><display-name>Channel %s</display-name></channel>", c.id, c.id)
		for i, p := range [][2]string{c.past, c.now, c.next} {
			start := now.Add(time.Duration(i-1)*time.Hour - 30*time.Minute)
			category := ""
			if p[1] != "" {
				category = "<category>" + p[1] + "</category>"
			}
			guide += fmt.Sprintf("<programme channel=%q start=%q stop=%q><title>%s</title>%s</programme>", c.id, stamp(start), stamp(start.Add(time.Hour)), p[0], category)
		}
	}
	if _, err := a.livetv.ImportSource(ctx, livetv.Source{ID: "provider", Name: "Provider", Playlist: playlist, Guide: guide + "</tv>"}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(a.Handler())
	t.Cleanup(server.Close)
	a.frontends.start(ctx, server.Listener.Addr())
	t.Cleanup(a.frontends.stop)
	from, until := now.Add(-2*time.Hour).Format(time.RFC3339), now.Add(3*time.Hour).Format(time.RFC3339)
	for _, viewer := range viewers[1:] {
		catchUp, _ := ids.GUID(ids.View, 1<<61+2) // the catch-up library in Jellyfin and Emby
		call := signInToApps(t, server.URL, viewer)
		for _, look := range []struct{ app, path string }{
			{"jellyfin", "/LiveTv/Channels"}, {"jellyfin", "/LiveTv/Programs?MinEndDate=" + from + "&MaxStartDate=" + until}, {"jellyfin", "/LiveTv/Programs/Recommended?Limit=50"}, {"jellyfin", "/LiveTv/Programs/Recommended?IsAiring=true&Limit=50"},
			{"jellyfin", "/Items?Recursive=true&SearchTerm=Evil"}, {"jellyfin", "/Items?Recursive=true&ParentId=" + catchUp},
			{"emby", "/LiveTv/Channels"}, {"emby", "/LiveTv/Programs?MinEndDate=" + from + "&MaxStartDate=" + until}, {"emby", "/LiveTv/Programs/Recommended?Limit=50"}, {"emby", "/Items?Recursive=true&ParentId=" + catchUp},
			{"vela", "/live/channels"}, {"vela", "/live/guide?from=" + from + "&until=" + until},
		} {
			prefix := map[string]string{"jellyfin": "/jellyfin", "emby": "/emby", "vela": "/vela/v0"}[look.app]
			code, body := call(look.app, "GET", prefix+look.path, "")
			var evil, calm, bare []string
			for _, title := range []string{"Evil Past", "Evil Now", "Evil Next", "Channel two"} {
				if strings.Contains(body, title) {
					evil = append(evil, title)
				}
			}
			for _, title := range []string{"Calm One", "Channel one", "Channel three"} {
				if strings.Contains(body, title) {
					calm = append(calm, title)
				}
			}
			for _, title := range []string{"Bare Past", "Bare Now", "Bare Next"} {
				if strings.Contains(body, title) {
					bare = append(bare, title)
				}
			}
			blocked := viewer.ID == 3
			search := strings.Contains(look.path, "Evil")
			if code != http.StatusOK || blocked == (len(evil) > 0) || !search && len(calm)+len(bare) == 0 {
				t.Errorf("%s, %s %s: %d, names %q %q %q", viewer.Username, look.app, look.path, code, evil, calm, bare)
			}
		}
		user, err := a.users.ActiveUser(ctx, viewer.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, app := range []string{"plex", "jellyfin", "emby", "vela"} {
			facade := surfaceLiveTV{app: a, surface: app}
			channels, err := facade.Channels(ctx, user)
			if want := map[int64]int{2: 3, 3: 2}[viewer.ID]; err != nil || len(channels) != want {
				t.Errorf("%s, %s: %d channels, want %d: %v", viewer.Username, app, len(channels), want, err)
			}
			for id, shown := range map[string]bool{"one": true, "two": viewer.ID != 3, "three": true} {
				channel, err := a.livetv.AllowedChannel(core.WithLiveApp(ctx, app), user, map[string]string{"one": "1", "two": "2", "three": "3"}[id])
				if (err == nil) != shown {
					t.Errorf("%s, %s: channel %s (%s) can be opened %v, want %v", viewer.Username, app, id, channel.Name, err == nil, shown)
				}
			}
		}
	}
	// The limit counts at once when it changes, both ways.
	if err := a.safety.Put(ctx, 2, safety.Policy{BlockedGenres: []string{"HORROR"}}); err != nil {
		t.Fatal(err)
	}
	if err := a.safety.Put(ctx, 3, safety.Policy{}); err != nil {
		t.Fatal(err)
	}
	for _, viewer := range viewers[1:] {
		_, body := signInToApps(t, server.URL, viewer)("jellyfin", "GET", "/jellyfin/LiveTv/Channels", "")
		if strings.Contains(body, "Channel two") != (viewer.ID == 3) {
			t.Errorf("%s: the changed limit does not count: %s", viewer.Username, body)
		}
	}
}
