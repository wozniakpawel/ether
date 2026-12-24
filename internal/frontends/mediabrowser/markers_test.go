package mediabrowser

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/conform/openapi/spectest"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

func TestMediaSegments(t *testing.T) {
	ident := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return &frontend.Viewer{ID: 1}, nil }}
	exp := frontendtest.Experience{ItemFunc: func(_ context.Context, r frontend.ItemRequest) (frontend.ItemDetail, error) {
		return frontend.ItemDetail{Markers: []frontend.Marker{{Type: "intro", Start: time.Second, End: 2 * time.Second}, {Type: "credits", Start: 3 * time.Second, End: 4 * time.Second}}}, nil
	}}
	inst, err := (Jellyfin{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: ident, Experience: exp})
	if err != nil {
		t.Fatal(err)
	}
	path := "/MediaSegments/" + ids.RatingKeyGUID(5) + "?includeSegmentTypes=Intro"
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", path, nil)
	r.Header.Set("X-Emby-Token", "grant")
	inst.Handler().ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"Type":"Intro"`) || strings.Contains(w.Body.String(), `"Type":"Outro"`) {
		t.Fatal(w.Code, w.Body.String())
	}
	doc := spectest.Document(t, "jellyfin")
	if doc == nil {
		return
	}
	if err := doc.Validate("GET", path, w.Code, w.Header().Get("Content-Type"), w.Body.Bytes()); err != nil {
		t.Fatal(err)
	}
}

type rokuMarkerWarmerStub struct {
	done    chan struct{}
	started chan frontend.MediaInfo
}

func (*rokuMarkerWarmerStub) CanWarmMarkers(frontend.Title) bool { return true }

func (s *rokuMarkerWarmerStub) WarmMarkers(_ frontend.Title, info frontend.MediaInfo) []<-chan struct{} {
	s.started <- info
	return []<-chan struct{}{s.done}
}

func (s *rokuMarkerWarmerStub) CachedMarkers(_ context.Context, _ frontend.RatingKey, info frontend.MediaInfo) ([]frontend.MarkerRange, error) {
	select {
	case <-s.done:
		if info.Duration == 18*time.Minute {
			return []frontend.MarkerRange{
				{Type: "intro", StartMS: 25000, EndMS: 55000},
				{Type: "credits", StartMS: 1000000, EndMS: 1080000},
			}, nil
		}
	default:
	}
	return nil, nil
}

func TestRokuFirstPlayWarmsRemoteSegments(t *testing.T) {
	warmer := &rokuMarkerWarmerStub{done: make(chan struct{}), started: make(chan frontend.MediaInfo, 1)}
	identity := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
		return &frontend.Viewer{ID: 1}, nil
	}}
	exp := frontendtest.Experience{ItemFunc: func(_ context.Context, _ frontend.ItemRequest) (frontend.ItemDetail, error) {
		return frontend.ItemDetail{Title: frontend.Title{Key: 5, Type: "episode"}}, nil
	}}
	inst, err := (Jellyfin{MachineID: "test"}).Mount(context.Background(), frontend.Host{
		Identity: identity, Experience: exp, SkipMarkers: warmer, Capabilities: frontendtest.Capabilities{},
		Sessions: &detailPlannerStub{embeddedSessions: frontendtest.Sessions{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("Authorization", `MediaBrowser Client="Jellyfin Roku", Version="3.2.5", DeviceId="device", Token="grant"`)
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	id := ids.RatingKeyGUID(5)
	if w := get("/Items/" + id); w.Code != 200 || strings.Contains(w.Body.String(), `"HasSegments":true`) {
		t.Fatalf("plain item detail started marker work: %d %s", w.Code, w.Body.String())
	}
	if w := get("/Items/" + id + "?fields=Chapters,Trickplay"); w.Code != 200 || !strings.Contains(w.Body.String(), `"HasSegments":true`) {
		t.Fatalf("Roku detail did not advertise segments: %d %s", w.Code, w.Body.String())
	}
	select {
	case <-warmer.started:
		t.Fatal("Roku detail contacted a marker provider before the segment request")
	default:
	}
	response := make(chan *httptest.ResponseRecorder, 1)
	go func() { response <- get("/mediasegments/" + id) }()
	select {
	case media := <-warmer.started:
		close(warmer.done)
		if media.Duration != 18*time.Minute {
			t.Fatalf("marker lookup used the wrong source runtime: %v", media.Duration)
		}
	case w := <-response:
		t.Fatalf("segment request never started the marker lookup: %d %s", w.Code, w.Body.String())
	}
	w := <-response
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"Type":"Intro"`) || !strings.Contains(w.Body.String(), `"Type":"Outro"`) {
		t.Fatalf("first-play segments missing: %d %s", w.Code, w.Body.String())
	}
	if w := get("/items/" + id + "/intros"); w.Code != 200 {
		t.Fatalf("pre-roll response: %d %s", w.Code, w.Body.String())
	}
	if w := get("/Items/" + id + "?fields=Chapters,Trickplay"); w.Code != 200 {
		t.Fatalf("playback detail after pre-roll: %d %s", w.Code, w.Body.String())
	}
	select {
	case <-warmer.started:
	default:
		t.Fatal("fresh play did not start the marker warm at item detail")
	}
}

// Jellyfin apps other than Roku wait for the markers of the source that the
// detail names, and never for a title whose source is still an estimate.
func TestFirstPlayWaitsForRemoteSegments(t *testing.T) {
	warmer := &rokuMarkerWarmerStub{done: make(chan struct{}), started: make(chan frontend.MediaInfo, 1)}
	identity := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
		return &frontend.Viewer{ID: 1}, nil
	}}
	media := frontend.MediaInfo{Duration: 18 * time.Minute, Estimated: true}
	exp := frontendtest.Experience{ItemFunc: func(_ context.Context, _ frontend.ItemRequest) (frontend.ItemDetail, error) {
		return frontend.ItemDetail{Title: frontend.Title{Key: 5, Type: "episode"}, MarkerMedia: media}, nil
	}}
	inst, err := (Jellyfin{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: identity, Experience: exp, SkipMarkers: warmer})
	if err != nil {
		t.Fatal(err)
	}
	get := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/MediaSegments/"+ids.RatingKeyGUID(5), nil)
		r.Header.Set("Authorization", `MediaBrowser Client="Infuse-Direct", Version="8", DeviceId="device", Token="grant"`)
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	if w := get(); w.Code != 200 || !strings.Contains(w.Body.String(), `"Items":[]`) || len(warmer.started) != 0 {
		t.Fatalf("estimated source: %d %s", w.Code, w.Body.String())
	}
	media.Estimated = false
	response := make(chan *httptest.ResponseRecorder, 1)
	go func() { response <- get() }()
	select {
	case <-warmer.started:
		close(warmer.done)
	case w := <-response:
		t.Fatalf("answered without a marker lookup: %d %s", w.Code, w.Body.String())
	}
	if w := <-response; w.Code != 200 || !strings.Contains(w.Body.String(), `"Type":"Intro"`) || !strings.Contains(w.Body.String(), `"Type":"Outro"`) {
		t.Fatalf("first-play segments missing: %d %s", w.Code, w.Body.String())
	}
}

func TestRokuMediaSegmentDiscovery(t *testing.T) {
	ident := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
		return &frontend.Viewer{ID: 1}, nil
	}}
	exp := frontendtest.Experience{ItemFunc: func(_ context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
		markers := []frontend.Marker{{Type: "intro", Start: 25 * time.Second, End: 55 * time.Second}}
		if req.Key == 5 {
			markers = append(markers, frontend.Marker{Type: "credits", Start: 20 * time.Minute, End: 21 * time.Minute})
		} else {
			markers[0].End = markers[0].Start
		}
		return frontend.ItemDetail{Title: frontend.Title{Key: req.Key, Type: "episode"}, Markers: markers}, nil
	}}
	inst, err := (Jellyfin{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: ident, Experience: exp})
	if err != nil {
		t.Fatal(err)
	}
	userID, _ := ids.GUID(ids.User, 1)
	for _, key := range []frontend.RatingKey{5, 6} {
		id := ids.RatingKeyGUID(key)
		code, body := rokuGet(t, inst, "/Items/"+id+"?userid="+userID+"&fields=Chapters,Trickplay")
		if code != 200 {
			t.Fatalf("item detail: %d %s", code, body)
		}
		sources, _ := rokuJSON(t, body)["MediaSources"].([]any)
		if len(sources) == 0 || sources[0].(map[string]any)["HasSegments"] != (key == 5) {
			t.Fatalf("unexpected source flags for %s: %v", id, sources)
		}
	}
	id := ids.RatingKeyGUID(5)
	code, body := rokuGet(t, inst, "/mediasegments/"+id)
	if code != 200 {
		t.Fatalf("segments: %d %s", code, body)
	}
	reply := rokuJSON(t, body)
	items, _ := reply["Items"].([]any)
	if reply["TotalRecordCount"] != float64(2) || reply["StartIndex"] != float64(0) || len(items) != 2 {
		t.Fatalf("unexpected segment list: %s", body)
	}
	for n, want := range []struct {
		kind       string
		start, end float64
	}{
		{"Intro", 250000000, 550000000},
		{"Outro", 12000000000, 12600000000},
	} {
		item := items[n].(map[string]any)
		if item["ItemId"] != id || item["Type"] != want.kind || item["StartTicks"] != want.start || item["EndTicks"] != want.end {
			t.Fatalf("unexpected %s segment: %v", want.kind, item)
		}
	}
}
