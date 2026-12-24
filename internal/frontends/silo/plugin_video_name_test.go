package silo

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

// Silo names a version's file by its film name, and by the plain title only
// for a video of a plugin's home-videos library.
func TestPluginVideoFileNameFollowsItsKind(t *testing.T) {
	for _, tc := range []struct {
		home bool
		want string
	}{{true, `"file_name":"Warm up - 1080p`}, {false, `"file_name":"Warm up (2017) - 1080p`}} {
		title := frontend.Title{Key: core.PluginKey(11), Type: frontend.TypeMovie, MBItemType: "Video", HomeVideo: tc.home, Title: "Warm up", Year: 2017}
		media := frontend.MediaInfo{Container: "mp4", Duration: time.Minute, Streams: []frontend.StreamInfo{{Type: "video", Codec: "h264", Width: 1920, Height: 1080}}}
		inst, err := (Frontend{MachineID: "test"}).Mount(t.Context(), frontend.Host{
			Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return &frontend.Viewer{ID: 1}, nil }},
			Experience: frontendtest.Experience{ItemFunc: func(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error) {
				return frontend.ItemDetail{Title: title, Versions: []frontend.Version{{ID: "v", FileName: "real.mp4", Media: media}}}, nil
			}},
			Sessions: frontendtest.Sessions{PlanFunc: func(context.Context, frontend.PlanRequest) (frontend.PlayPlan, error) {
				return frontend.PlayPlan{Estimated: true, Media: media}, nil
			}},
			SourceOffers: testSourceOffers{}, VersionHandles: testVersionHandles{}, Capabilities: frontendtest.Capabilities{},
			IDs: ids.Codecs{Allocator: fileIDs{}}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = inst.Close(context.Background()) })
		r := httptest.NewRequest("GET", "/api/v2/catalog/items/"+ids.RatingKeyGUID(title.Key), nil)
		r.Header.Set("Authorization", "Bearer grant")
		r.Header.Set("X-Silo-Device-Id", "tv")
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		if w.Code != 200 || !strings.Contains(w.Body.String(), tc.want) {
			t.Errorf("home %v: %d, want %s in %s", tc.home, w.Code, tc.want, w.Body)
		}
	}
}
