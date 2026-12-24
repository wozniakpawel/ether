package mediabrowser

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

type pageTrackSearch struct {
	frontend.SubtitleCatalog
	requests []frontend.SourceTrackRequest
}

func (s *pageTrackSearch) Enabled() bool { return true }

func (s *pageTrackSearch) ProjectSourceTracks(_ context.Context, req frontend.SourceTrackRequest) frontend.MediaInfo {
	s.requests = append(s.requests, req)
	return req.Media
}

func TestMediaBrowserSearchesSubtitlesForRefilledAutoSource(t *testing.T) {
	for _, protocol := range []frontend.Protocol{"jellyfin", "emby"} {
		t.Run(string(protocol), func(t *testing.T) {
			viewer := &frontend.Viewer{ID: 41}
			title := frontend.Title{Key: frontend.MovieKey(81), Type: "movie", Title: "First Tracks"}
			search := &pageTrackSearch{}
			editions := &refillCountingEditions{}
			inst, err := mount(t.Context(), frontend.Host{
				Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }},
				Experience: frontendtest.Experience{ItemFunc: func(_ context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
					version := frontend.Version{ID: frontend.KindAutoVersionID, Name: "Auto"}
					if req.VersionsOnly {
						version.ReleaseID = "refilled-copy"
						version.Display.ReleaseName = "First.Tracks.2026"
						version.Media = frontend.MediaInfo{Container: "mp4", Streams: []frontend.StreamInfo{
							{Index: 0, Type: "video", Codec: "h264"},
							{Index: 1, Type: "audio", Codec: "aac", Language: "nl", Channels: 2},
						}}
					}
					return frontend.ItemDetail{Title: title, Versions: []frontend.Version{version}}, nil
				}},
				Capabilities: frontendtest.Capabilities{},
				Editions:     editions,
				Sessions:     frontendtest.Sessions{},
				Subtitles:    search,
			}, "test", protocol)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = inst.Close(context.Background()) })

			r := httptest.NewRequest(http.MethodGet, "/Items/"+ids.RatingKeyGUID(title.Key), nil)
			r.Header.Set("Authorization", `MediaBrowser Client="Jellyfin Web", DeviceId="device", Token="grant"`)
			w := httptest.NewRecorder()
			inst.Handler().ServeHTTP(w, r)
			if w.Code != http.StatusOK || editions.refills.Load() != 1 || !strings.Contains(w.Body.String(), `"Language":"nl"`) {
				t.Fatalf("refilled item = HTTP %d, search refills=%d, body=%s", w.Code, editions.refills.Load(), w.Body)
			}
			if len(search.requests) != 1 || search.requests[0].ReleaseID != "refilled-copy" {
				t.Fatalf("expected search for refilled source, got %+v", search.requests)
			}
		})
	}
}

type playbackTrackSearch struct {
	baseSessions
	calls                         []string
	requested, openedAt, deadline time.Time
	track                         frontend.StreamInfo
}

func (s *playbackTrackSearch) StartPreferredSubtitle(ctx context.Context, _ frontend.SessionAccess, _, _ string, requested time.Time) bool {
	s.calls = append(s.calls, "search")
	s.requested = requested
	s.openedAt = frontend.StartupSourceOpenedAt(ctx)
	return true
}

func (s *playbackTrackSearch) PreferredSubtitleAtStart(ctx context.Context, _ frontend.SessionAccess, _, _ string) (frontend.StreamInfo, bool) {
	s.calls = append(s.calls, "tracks")
	s.deadline = frontend.StartupTrackWaitDeadline(ctx)
	return s.track, true
}

func TestMediaBrowserProjectsFirstPlaybackTracks(t *testing.T) {
	for _, client := range []struct {
		protocol frontend.Protocol
		product  string
	}{
		{"jellyfin", "Jellyfin Web"},
		{"emby", "Emby"},
		{"jellyfin", "Infuse-Direct"},
		{"emby", "Infuse-Direct"},
	} {
		for _, automatic := range []bool{true, false} {
			mode := "offered"
			if automatic {
				mode = "selected"
			}
			t.Run(string(client.protocol)+"/"+client.product+"/"+mode, func(t *testing.T) {
				assertFirstPlaybackTracks(t, client.protocol, client.product, automatic)
			})
		}
	}
}

func assertFirstPlaybackTracks(t *testing.T, protocol frontend.Protocol, product string, automatic bool) {
	t.Helper()
	viewer := &frontend.Viewer{ID: 41}
	key := frontend.MovieKey(81)
	title := frontend.Title{Key: key, Type: "movie", Title: "First Tracks"}
	media := frontend.MediaInfo{Container: "mp4", Streams: []frontend.StreamInfo{
		{Index: 0, Type: "video", Codec: "h264"},
		{Index: 1, Type: "audio", Codec: "aac", Language: "en", Channels: 2, Default: true},
		{Index: 2, Type: "audio", Codec: "eac3", Language: "nl", Channels: 6},
		{Index: 3, Type: "subtitle", Codec: "mov_text", Language: "en", DefaultDisposition: new(true)},
	}}
	search := &pageTrackSearch{}
	broker := &playbackTrackSearch{track: frontend.StreamInfo{
		Index: 4, Type: "subtitle", Codec: "srt", Language: "nl", External: true, Default: automatic,
	}}
	broker.PlanFunc = func(_ context.Context, req frontend.PlanRequest) (frontend.PlayPlan, error) {
		return frontend.PlayPlan{ID: "plan", ETag: "revision", Estimated: req.Intent.Estimate,
			Decision: frontend.Decision{Kind: "directplay", AudioStream: 2, SubtitleStream: -1, VideoCopy: true, AudioCopy: true},
			Media:    media, DirectPlay: true,
		}, nil
	}
	var openReturning, streamStarting time.Time
	broker.OpenFunc = func(context.Context, frontend.OpenRequest) (frontend.Session, error) {
		broker.calls = append(broker.calls, "open")
		openReturning = time.Now()
		return frontend.Session{ID: "session"}, nil
	}
	broker.StartStreamFunc = func(_ context.Context, _ frontend.SessionAccess, _ string, req frontend.StreamRequest) (string, error) {
		broker.calls = append(broker.calls, string(req.Format))
		streamStarting = time.Now()
		return "/sessions/media/session/scoped/file", nil
	}
	broker.SubtitleURLFunc = func(_ context.Context, _ frontend.SessionAccess, _ string, index int, format string) (string, error) {
		if index == 4 && format == "vtt" {
			return "/sessions/media/session/scoped/subtitles/4.vtt", nil
		}
		return "", frontend.ErrNotAvailable
	}
	inst, err := mount(t.Context(), frontend.Host{
		Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }},
		Experience: frontendtest.Experience{ItemFunc: func(_ context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
			if req.Key != key {
				return frontend.ItemDetail{}, frontend.ErrNotFound
			}
			return frontend.ItemDetail{Title: title, Versions: []frontend.Version{{
				ID: "release", ReleaseID: "release", ETag: "revision", Media: media,
				Display: frontend.VersionDisplay{ReleaseName: "First.Tracks.2026"},
			}}}, nil
		}},
		Capabilities: frontendtest.Capabilities{}, Sessions: broker, Subtitles: search,
	}, "test", protocol)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close(context.Background()) })
	call := func(method, path, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", `MediaBrowser Client="`+product+`", DeviceId="device", Token="grant"`)
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s = %d %s", method, path, w.Code, w.Body)
		}
		return w
	}
	path := "/Items/" + ids.RatingKeyGUID(key)
	call(http.MethodGet, "/Items/"+ids.RatingKeyGUID(frontend.MovieKey(82)), "", http.StatusNotFound)
	call(http.MethodPost, path+"/PlaybackInfo", `{"IsPlayback":false}`, http.StatusOK)
	if len(search.requests) != 0 || len(broker.calls) != 0 {
		t.Fatalf("non-play request searched or opened a source: searches=%d, calls=%v", len(search.requests), broker.calls)
	}
	page := call(http.MethodGet, path, "", http.StatusOK)
	if len(search.requests) != 1 || len(broker.calls) != 0 {
		t.Fatalf("title page searches=%d, playback calls=%v", len(search.requests), broker.calls)
	}
	req := search.requests[0]
	if req.Access.Viewer.ID != viewer.ID || req.Access.Device.ID != "device" || req.Access.Protocol != protocol ||
		req.Title == nil || req.Title.Key != key || req.ReleaseID != "release" || req.ReleaseName != "First.Tracks.2026" || req.SourceRevision != "revision" ||
		!req.RequestedAt.IsZero() || !req.SourceOpenedAt.IsZero() {
		t.Fatalf("unbound detail search: %+v", req)
	}
	if !strings.Contains(page.Body.String(), `"Language":"nl"`) || strings.Contains(page.Body.String(), "/subtitles/4.vtt") {
		t.Fatalf("title page lost file tracks or claimed a playback URL: %s", page.Body)
	}

	before := time.Now()
	w := call(http.MethodPost, path+"/PlaybackInfo", `{"IsPlayback":true}`, http.StatusOK)
	wantCalls := []string{"open", "search", string(frontend.StreamDirect), "tracks"}
	if !slices.Equal(broker.calls, wantCalls) || broker.requested.Before(before) || broker.requested.After(openReturning) ||
		broker.openedAt.Before(openReturning) || broker.openedAt.After(streamStarting) {
		t.Fatalf("startup calls or timing: %q requested=%s opened=%s open return=%s stream start=%s", broker.calls, broker.requested, broker.openedAt, openReturning, streamStarting)
	}
	if deadline := frontend.StartupTrackDeadline(broker.requested, broker.openedAt); !broker.deadline.Equal(deadline) {
		t.Fatalf("startup waiter deadline = %s, want %s", broker.deadline, deadline)
	}
	var info struct {
		PlaySessionId string
		MediaSources  []struct {
			SupportsDirectPlay         bool
			DefaultAudioStreamIndex    int
			DefaultSubtitleStreamIndex *int
			MediaStreams               []struct {
				Index                       int
				Language, Type, DeliveryUrl string
				IsDefault                   bool
			}
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &info); err != nil || info.PlaySessionId != "session" || len(info.MediaSources) != 1 {
		t.Fatalf("first PlaybackInfo: %v %s", err, w.Body)
	}
	source := info.MediaSources[0]
	subtitle := -1
	if automatic {
		subtitle = 4
	}
	if !source.SupportsDirectPlay || source.DefaultAudioStreamIndex != 2 || source.DefaultSubtitleStreamIndex == nil ||
		*source.DefaultSubtitleStreamIndex != subtitle || len(source.MediaStreams) != 5 {
		t.Fatalf("first PlaybackInfo lost source facts or selection: %s", w.Body)
	}
	nlAudio, nlSubtitle := source.MediaStreams[2], source.MediaStreams[4]
	if nlAudio.Index != 2 || nlAudio.Type != "Audio" || nlAudio.Language != "nl" ||
		nlSubtitle.Index != 4 || nlSubtitle.Type != "Subtitle" || nlSubtitle.Language != "nld" ||
		nlSubtitle.IsDefault != automatic || nlSubtitle.DeliveryUrl != "/sessions/media/session/scoped/subtitles/4.vtt" {
		t.Fatalf("first PlaybackInfo lost real tracks or sidecar delivery: %s", w.Body)
	}
	if embedded := source.MediaStreams[3]; embedded.Index != 3 || embedded.IsDefault == automatic {
		t.Fatalf("default flags disagree with the startup choice: %s", w.Body)
	}
}
