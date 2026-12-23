package mediabrowser

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

type pageMarkersStub struct {
	opened chan time.Duration
	block  chan struct{}
}

func (*pageMarkersStub) CachedMarkers(context.Context, frontend.RatingKey, frontend.MediaInfo) ([]frontend.MarkerRange, error) {
	return nil, nil
}

func (s *pageMarkersStub) WarmPageMarkers(_ context.Context, _ frontend.Title, runtime time.Duration) <-chan struct{} {
	s.opened <- runtime
	<-s.block
	return s.block
}

func (*pageMarkersStub) PageMarkers(context.Context, frontend.RatingKey, time.Duration) []frontend.MarkerRange {
	return []frontend.MarkerRange{{Type: "intro", StartMS: 25000, EndMS: 55000}}
}

// The item read alone looks nothing up: Infuse sends it for neighbours as well.
func TestExtrasReadOfAnOpenedTitleStartsTheMarkerLookup(t *testing.T) {
	no := false
	episode := frontend.Title{Key: 5, Type: "episode", Runtime: 45 * time.Minute}
	probed := frontend.Version{Media: frontend.MediaInfo{Duration: 42 * time.Minute}}
	for _, tc := range []struct {
		name, client string
		emby         bool
		detail       frontend.ItemDetail
		want         time.Duration // 0: no lookup
	}{
		{name: "episode", client: "Infuse-Direct", detail: frontend.ItemDetail{Title: episode}, want: 45 * time.Minute},
		{name: "probed episode", client: "Infuse-Direct", detail: frontend.ItemDetail{Title: episode, Versions: []frontend.Version{probed}}, want: 42 * time.Minute},
		{name: "movie", client: "Jellyfin Web", detail: frontend.ItemDetail{Title: frontend.Title{Key: 5, Type: "movie", Runtime: time.Hour}}, want: time.Hour},
		{name: "show", client: "Infuse-Direct", detail: frontend.ItemDetail{Title: frontend.Title{Key: 5, Type: "show", Runtime: time.Hour}}},
		{name: "season", client: "Infuse-Direct", detail: frontend.ItemDetail{Title: frontend.Title{Key: 5, Type: "season", Runtime: time.Hour}}},
		{name: "not playable", client: "Infuse-Direct", detail: frontend.ItemDetail{Title: episode, CanPlay: &no}},
		{name: "markers known", client: "Infuse-Direct", detail: frontend.ItemDetail{Title: episode, Markers: []frontend.Marker{{Type: "intro", End: time.Second}}}},
		{name: "roku", client: "Jellyfin Roku", detail: frontend.ItemDetail{Title: episode}},
		{name: "emby", client: "Emby", emby: true, detail: frontend.ItemDetail{Title: episode}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			markers := &pageMarkersStub{opened: make(chan time.Duration, 4), block: make(chan struct{})}
			host := frontend.Host{
				Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
					return &frontend.Viewer{ID: 1}, nil
				}},
				Experience: frontendtest.Experience{ItemFunc: func(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error) {
					return tc.detail, nil
				}},
				SkipMarkers: markers,
			}
			var inst frontend.Instance
			var err error
			if tc.emby {
				inst, err = (Emby{MachineID: "test"}).Mount(context.Background(), host)
			} else {
				inst, err = (Jellyfin{MachineID: "test"}).Mount(context.Background(), host)
			}
			if err != nil {
				t.Fatal(err)
			}
			// The lookup hangs until here; every answer below comes without it.
			defer func() { close(markers.block); _ = inst.Close(context.Background()) }()
			get := func(path string) string {
				t.Helper()
				r := httptest.NewRequest(http.MethodGet, path, nil)
				r.Header.Set("Authorization", `MediaBrowser Client="`+tc.client+`", Version="8", DeviceId="device", Token="grant"`)
				w := httptest.NewRecorder()
				inst.Handler().ServeHTTP(w, r)
				if w.Code != http.StatusOK {
					t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
				}
				return w.Body.String()
			}
			id := ids.RatingKeyGUID(5)
			get("/Items/" + id)
			select {
			case <-markers.opened:
				t.Fatal("the item read started a lookup")
			case <-time.After(50 * time.Millisecond):
			}
			get("/Items/" + id + "/SpecialFeatures")
			if tc.want > 0 {
				select {
				case runtime := <-markers.opened:
					if runtime != tc.want {
						t.Fatalf("runtime %v, want %v", runtime, tc.want)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("no lookup started")
				}
				if body := get("/MediaSegments/" + id); !strings.Contains(body, `"Type":"Intro"`) || !strings.Contains(body, `"StartTicks":250000000`) {
					t.Fatalf("segments %s", body)
				}
				return
			}
			select {
			case <-markers.opened:
				t.Fatal("a lookup started")
			case <-time.After(50 * time.Millisecond):
			}
		})
	}
}
