package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/markers"
)

// An app reads the segments once, right after PlaybackInfo. On a title nobody
// has played, that read waits for TheIntroDB.
func TestFirstPlaySegmentsWaitForTheIntroDB(t *testing.T) {
	for _, product := range []string{"Infuse-Direct", "Jellyfin Android"} {
		t.Run(product, func(t *testing.T) {
			var asked atomic.Int32
			introDB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				asked.Add(1)
				time.Sleep(300 * time.Millisecond)
				_, _ = io.WriteString(w, `{"credits":[{"start_ms":100,"end_ms":null}]}`)
			}))
			defer introDB.Close()
			automaticSubtitleBrokerFlow(t, "jellyfin", automaticSubtitleFixture{mounted: func(ctx context.Context, a *App, viewer *core.Viewer, item core.RatingKey, _ func() (int32, int32)) {
				a.markers = markers.New(markers.Options{DB: a.db, Enabled: true, BaseURL: introDB.URL})
				defer a.markers.Close()
				c := newMountedClient(ctx, t, a, viewer, "jellyfin", product)
				id := ids.RatingKeyGUID(item)
				segments := func() []string {
					t.Helper()
					var doc struct{ Items []struct{ Type string } }
					if err := json.Unmarshal([]byte(c.call(http.MethodGet, "/MediaSegments/"+id, "")), &doc); err != nil {
						t.Fatal(err)
					}
					kinds := []string{}
					for _, segment := range doc.Items {
						kinds = append(kinds, segment.Type)
					}
					return kinds
				}
				c.call(http.MethodGet, "/Items/"+id, "")
				if n := asked.Load(); n != 0 {
					t.Fatalf("the detail page asked TheIntroDB %d times", n)
				}
				c.call(http.MethodPost, "/Items/"+id+"/PlaybackInfo", `{"IsPlayback":true}`)
				if got := segments(); len(got) != 1 || got[0] != "Outro" {
					time.Sleep(time.Second)
					t.Fatalf("first read: %v, a second later: %v, TheIntroDB asked %d times", got, segments(), asked.Load())
				}
				if got := segments(); len(got) != 1 || asked.Load() != 1 {
					t.Fatalf("second read: %v, TheIntroDB asked %d times", got, asked.Load())
				}
			}})
		})
	}
}
