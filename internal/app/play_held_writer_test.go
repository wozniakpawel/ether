package app

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

// An update of a large library builds an index that holds SQLite's only writer
// for up to half a minute. A film whose copies were never listed before starts
// all the same, and "watched" is accepted and shown.
func TestPlayStartsWhileTheWriterIsHeld(t *testing.T) {
	for _, tc := range []struct {
		app core.Protocol
		// picked plays a copy chosen in the version menu instead of Auto.
		picked bool
	}{{"plex", false}, {"plex", true}, {"jellyfin", false}} {
		app := tc.app
		t.Run(fmt.Sprintf("%s picked=%v", app, tc.picked), func(t *testing.T) {
			automaticSubtitleBrokerFlow(t, "plex", automaticSubtitleFixture{mounted: func(ctx context.Context, a *App, viewer *core.Viewer, item core.RatingKey, _ func() (int32, int32)) {
				c := newMountedClient(ctx, t, a, viewer, app, map[core.Protocol]string{"plex": "Plex for Android (TV)", "jellyfin": "Jellyfin Web"}[app])
				// While the writer is held, a request that needs it runs into its
				// own limit.
				do := func(method, path, body string) string {
					t.Helper()
					ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
					defer cancel()
					r := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
					for name, value := range c.headers {
						r.Header.Set(name, value)
					}
					w := httptest.NewRecorder()
					c.handler.ServeHTTP(w, r)
					if w.Code >= 300 || ctx.Err() != nil {
						t.Fatalf("%s %s: %d after %v: %.300s", method, path, w.Code, ctx.Err(), w.Body.String())
					}
					return w.Body.String()
				}
				match := func(pattern, body string) string {
					t.Helper()
					found := regexp.MustCompile(pattern).FindStringSubmatch(body)
					if found == nil {
						t.Fatalf("no %s in %.600s", pattern, body)
					}
					return found[len(found)-1]
				}
				menu := "/library/metadata/" + item.String() + "?checkFiles=1&includeExtras=1"
				media := "0"
				if tc.picked {
					// Only a copy that has its number is in the menu.
					for media = "1"; strings.Count(do(http.MethodGet, menu, ""), `"/library/parts/`) < 2; {
						if ctx.Err() != nil {
							t.Fatal("the menu never listed the copy")
						}
					}
				}
				writer, err := a.db.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer writer.Rollback()
				if _, err := writer.ExecContext(ctx, `UPDATE viewer_policy_epoch SET generation=generation+1 WHERE id=1`); err != nil {
					t.Fatal(err)
				}
				if app == "plex" {
					key := item.String()
					do(http.MethodGet, menu, "")
					decision := do(http.MethodGet, "/video/:/transcode/universal/decision?path=%2Flibrary%2Fmetadata%2F"+key+"&mediaIndex="+media+"&partIndex=0&protocol=http&directPlay=1&directStream=1&hasMDE=1&session=play&X-Plex-Session-Identifier=play", "")
					do(http.MethodGet, strings.ReplaceAll(match(`/library/parts/[^"]+`, decision), "&amp;", "&"), "")
					do(http.MethodGet, "/:/scrobble?key="+key+"&identifier=com.plexapp.plugins.library", "")
				} else {
					id := ids.RatingKeyGUID(item)
					info := do(http.MethodPost, "/Items/"+id+"/PlaybackInfo", `{"IsPlayback":true,"DeviceProfile":{"DirectPlayProfiles":[{"Container":"mp4,mkv","Type":"Video"}]}}`)
					do(http.MethodGet, "/Videos/"+id+"/stream?static=true&mediaSourceId="+match(`"Id":"([^"]+)"`, info)+"&playSessionId="+match(`"PlaySessionId":"([^"]+)"`, info), "")
					do(http.MethodPost, "/UserPlayedItems/"+id, "")
				}
				watched := func() {
					t.Helper()
					if status, err := a.state.Get(ctx, viewer.ID, item); err != nil || status.ViewCount != 1 {
						t.Fatalf("watched %+v, %v", status, err)
					}
				}
				watched()
				if err := writer.Rollback(); err != nil {
					t.Fatal(err)
				}
				if idle := a.state.WatchWritesIdle(); idle != nil {
					<-idle
				}
				watched()
				var stored int
				if err := a.db.QueryRowContext(ctx, `SELECT view_count FROM state_watch WHERE user_id=? AND rating_key=?`, viewer.ID, int64(item)).Scan(&stored); err != nil || stored != 1 {
					t.Fatalf("stored %d, %v", stored, err)
				}
			}})
		})
	}
}
