package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/trackprefs"
)

// mountedClient calls one real frontend as a signed-in app.
type mountedClient struct {
	t       *testing.T
	ctx     context.Context
	handler http.Handler
	headers map[string]string
}

func newMountedClient(ctx context.Context, t *testing.T, a *App, viewer *core.Viewer, protocol core.Protocol, product string) mountedClient {
	t.Helper()
	inst, mounted := a.frontends.registry.Instance(protocol)
	if !mounted {
		var err error
		if inst, err = a.frontends.registry.Mount(ctx, protocol); err != nil {
			t.Fatal(err)
		}
	}
	c := mountedClient{t: t, ctx: ctx, handler: inst.Handler()}
	if protocol == "plex" {
		c.headers = map[string]string{"X-Plex-Token": "test-owner", "X-Plex-Client-Identifier": "device", "X-Plex-Product": product,
			"X-Plex-Platform": "Android", "X-Plex-Session-Identifier": "play", "Accept": "application/json"}
		return c
	}
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	token, err := grants.Issue(ctx, viewer.ID, nil, string(protocol), core.Device{ID: "device", Client: product, Product: product})
	if err != nil {
		t.Fatal(err)
	}
	c.headers = map[string]string{"Authorization": `MediaBrowser Client="` + product + `", DeviceId="device", Token="` + token + `"`}
	return c
}

func (c mountedClient) call(method, path, body string) string {
	c.t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(c.ctx)
	for name, value := range c.headers {
		r.Header.Set(name, value)
	}
	w := httptest.NewRecorder()
	c.handler.ServeHTTP(w, r)
	if w.Code/100 != 2 {
		c.t.Fatalf("%s %s = %d %s", method, path, w.Code, w.Body)
	}
	return w.Body.String()
}

func waitForSubtitleIndex(ctx context.Context, t *testing.T, a *App, item core.RatingKey) {
	t.Helper()
	for !a.subtitles.HasTitleSelections(item) {
		select {
		case <-ctx.Done():
			t.Fatal("the downloaded subtitle was never indexed")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// The first play downloads the viewer's subtitle. The running play keeps that
// one track. On the reloaded page, also after a restart with the provider down,
// the file is listed and selected, and the next play serves it.
func TestDownloadedSubtitleStaysListedJellyfin(t *testing.T) {
	for _, tc := range []struct {
		protocol core.Protocol
		product  string
	}{{"jellyfin", "Jellyfin for Android"}, {"jellyfin", "Infuse-Direct"}, {"emby", "Emby"}} {
		t.Run(string(tc.protocol)+"/"+tc.product, func(t *testing.T) {
			automaticSubtitleBrokerFlow(t, tc.protocol, automaticSubtitleFixture{mounted: func(ctx context.Context, a *App, viewer *core.Viewer, item core.RatingKey, stopProvider func() (int32, int32)) {
				c := newMountedClient(ctx, t, a, viewer, tc.protocol, tc.product)
				page := "/Items/" + ids.RatingKeyGUID(item)
				type source struct {
					Id                                                  string
					DefaultAudioStreamIndex, DefaultSubtitleStreamIndex *int
					MediaStreams                                        []struct {
						Index                       int
						Type, Language, DeliveryUrl string
					}
				}
				var shown source
				read := func(name, body string) (string, int, string) {
					t.Helper()
					var doc struct {
						PlaySessionId string
						MediaSources  []source
					}
					if err := json.Unmarshal([]byte(body), &doc); err != nil || len(doc.MediaSources) == 0 {
						t.Fatalf("%s: %v %s", name, err, body)
					}
					src, dutch, text := doc.MediaSources[0], -1, ""
					for _, st := range src.MediaStreams {
						if st.Type == "Subtitle" && st.Language == "nld" {
							if dutch >= 0 {
								t.Fatalf("%s lists Dutch twice: %+v", name, src.MediaStreams)
							}
							dutch, text = st.Index, st.DeliveryUrl
						}
					}
					if dutch < 0 || src.DefaultSubtitleStreamIndex == nil || *src.DefaultSubtitleStreamIndex != dutch {
						t.Fatalf("%s does not list and select Dutch: %s", name, body)
					}
					shown = src
					return doc.PlaySessionId, dutch, text
				}
				c.call(http.MethodGet, page, "")
				play, index, text := read("first play", c.call(http.MethodPost, page+"/PlaybackInfo", `{"IsPlayback":true}`))
				if cues := c.call(http.MethodGet, text, ""); !strings.Contains(cues, "Automatische ondertiteling") {
					t.Fatalf("first play text: %s", cues)
				}
				streams := func() []core.StreamInfo {
					t.Helper()
					ps, ok := a.playback.Session(a.frontends.broker.PlayIDFor(play))
					if !ok {
						t.Fatal("play ended")
					}
					return ps.Info.Streams
				}
				before := slices.Clone(streams())
				if before[len(before)-1].Index != index {
					t.Fatalf("the play holds %v, the app got index %d", before, index)
				}
				waitForSubtitleIndex(ctx, t, a, item)
				if cues := c.call(http.MethodGet, text, ""); !strings.Contains(cues, "Automatische ondertiteling") {
					t.Fatalf("second read: %s", cues)
				}
				if after := streams(); !reflect.DeepEqual(before, after) {
					t.Fatalf("tracks changed during the play:\n%v\n%v", before, after)
				}
				c.call(http.MethodPost, "/Sessions/Playing/Stopped", `{"ItemId":"`+ids.RatingKeyGUID(item)+`","PlaySessionId":"`+play+`","PositionTicks":10000000}`)

				if _, got, _ := read("reloaded page", c.call(http.MethodGet, page, "")); got != index {
					t.Fatalf("Dutch is track %d on the reloaded page, %d in the play", got, index)
				}
				searches, downloads := stopProvider()
				if _, got, _ := read("page after a restart", c.call(http.MethodGet, page, "")); got != index {
					t.Fatalf("Dutch is track %d on the page after a restart, %d in the play", got, index)
				}
				// The app posts what the page has selected.
				body := fmt.Sprintf(`{"IsPlayback":true,"MediaSourceId":%q,"AudioStreamIndex":%d,"SubtitleStreamIndex":%d}`, shown.Id, *shown.DefaultAudioStreamIndex, *shown.DefaultSubtitleStreamIndex)
				_, _, text = read("second play", c.call(http.MethodPost, page+"/PlaybackInfo", body))
				if cues := c.call(http.MethodGet, text, ""); !strings.Contains(cues, "Automatische ondertiteling") {
					t.Fatalf("second play text: %s", cues)
				}
				if s, d := stopProvider(); s != searches || d != downloads || d != 1 {
					t.Fatalf("searches %d to %d, downloads %d to %d", searches, s, downloads, d)
				}
			}})
		})
	}
}

func TestDownloadedSubtitleStaysListedPlex(t *testing.T) {
	automaticSubtitleBrokerFlow(t, "plex", automaticSubtitleFixture{mounted: func(ctx context.Context, a *App, viewer *core.Viewer, item core.RatingKey, stopProvider func() (int32, int32)) {
		c := newMountedClient(ctx, t, a, viewer, "plex", "Plex for Android (TV)")
		page := "/library/metadata/" + item.String()
		dutch := func(name, body string) string {
			t.Helper()
			var doc struct {
				MediaContainer struct {
					Metadata []struct {
						Media []struct {
							Part []struct{ Stream []map[string]any }
						}
					}
				}
			}
			if err := json.Unmarshal([]byte(body), &doc); err != nil || len(doc.MediaContainer.Metadata) == 0 {
				t.Fatalf("%s: %v %s", name, err, body)
			}
			// Every version of the title has its own list. The first is Auto.
			first := ""
			for i, media := range doc.MediaContainer.Metadata[0].Media {
				var tracks []map[string]any
				for _, part := range media.Part {
					for _, st := range part.Stream {
						if fmt.Sprint(st["streamType"]) == "3" && (st["languageCode"] == "nld" || st["languageCode"] == "dut") {
							tracks = append(tracks, st)
						}
					}
				}
				if len(tracks) > 1 || i == 0 && (len(tracks) != 1 || tracks[0]["selected"] != true || tracks[0]["key"] == nil) {
					t.Fatalf("%s: version %d has Dutch tracks %v in %s", name, i, tracks, body)
				}
				if i == 0 {
					first = fmt.Sprint(tracks[0]["key"])
				}
			}
			return first
		}
		play := func(name string) string {
			t.Helper()
			uri := url.QueryEscape("server://" + a.cfg.Get().Server.MachineIdentifier + "/com.plexapp.plugins.library" + page)
			key := dutch(name+" queue", c.call(http.MethodPost, "/playQueues?type=video&uri="+uri, ""))
			decision := dutch(name+" decision", c.call(http.MethodGet, "/video/:/transcode/universal/decision?path="+url.QueryEscape(page)+"&directPlay=1&directStream=1&hasMDE=1&subtitles=none&session="+name, ""))
			if decision != key {
				t.Fatalf("%s: queue %s, decision %s", name, key, decision)
			}
			if cues := c.call(http.MethodGet, key, ""); !strings.Contains(cues, "Automatische ondertiteling") {
				t.Fatalf("%s text: %s", name, cues)
			}
			return key
		}
		first := play("first")
		waitForSubtitleIndex(ctx, t, a, item)
		if again := dutch("page during the play", c.call(http.MethodGet, page, "")); again != first {
			t.Fatalf("Dutch changed from %s to %s during the play", first, again)
		}
		if again := play("second"); again != first {
			t.Fatalf("Dutch changed from %s to %s on the second play", first, again)
		}
		searches, downloads := stopProvider()
		dutch("page after a restart", c.call(http.MethodGet, page, ""))
		play("restarted")
		if s, d := stopProvider(); s != searches || d != downloads || d != 1 {
			t.Fatalf("searches %d to %d, downloads %d to %d", searches, s, downloads, d)
		}
	}})
}

// A Play begins the search when its file's tracks are known. The menu that is
// written later joins it.
func TestPlexPlayBeginsTheSubtitleSearchBeforeItsMenu(t *testing.T) {
	automaticSubtitleBrokerFlow(t, "plex", automaticSubtitleFixture{mounted: func(ctx context.Context, a *App, viewer *core.Viewer, item core.RatingKey, stopProvider func() (int32, int32)) {
		title, err := a.catalog.Get(ctx, item)
		if err != nil {
			t.Fatal(err)
		}
		media := core.MediaInfo{Container: "mp4", Size: 100, Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "h264"}, {Index: 1, Type: "subtitle", Codec: "subrip", Language: "en"}}}
		release := core.Release{ID: "copy", Name: "Automatic.Fixture.2000.720p"}
		a.beginPlayTracks(title, viewer, core.ClientCaps{ClientID: "device", Protocol: "plex"}, release, media)
		requested := time.Now()
		info := subtitleSurface{app: a}.ProjectSourceTracks(ctx, frontend.SourceTrackRequest{
			Access: frontend.SessionAccess{Viewer: viewer, Device: core.Device{ID: "device"}, Protocol: "plex"}, Title: title, Media: media,
			ReleaseID: release.ID, ReleaseName: release.Name, RequestedAt: requested, SourceOpenedAt: requested})
		if !slices.ContainsFunc(info.Streams, func(st core.StreamInfo) bool { return st.Language == "nl" && st.Default }) {
			t.Fatalf("no Dutch in the menu: %+v", info.Streams)
		}
		if searches, downloads := stopProvider(); searches != 1 || downloads != 0 {
			t.Fatalf("%d searches, %d downloads", searches, downloads)
		}
	}})
}

// A search result lasts an hour. A longer film keeps the track it plays while
// the next search runs, unless the viewer's rules no longer ask for it.
func TestPlexKeepsPlayingSubtitleAfterSearchExpires(t *testing.T) {
	var skew atomic.Int64
	fixture := automaticSubtitleFixture{now: func() time.Time { return time.Now().Add(time.Duration(skew.Load())) }}
	fixture.mounted = func(ctx context.Context, a *App, viewer *core.Viewer, item core.RatingKey, _ func() (int32, int32)) {
		title, err := a.catalog.Get(ctx, item)
		if err != nil {
			t.Fatal(err)
		}
		media := core.MediaInfo{Container: "mp4", Size: 100, Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "h264"}, {Index: 1, Type: "subtitle", Codec: "subrip", Language: "en"}}}
		request := frontend.SourceTrackRequest{Access: frontend.SessionAccess{Viewer: viewer, Device: core.Device{ID: "device"}, Protocol: "plex"},
			Title: title, Media: media, ReleaseID: "copy", ReleaseName: "Automatic.Fixture.2000.720p", SourceRevision: "revision", PlayID: "play"}
		surface := subtitleSurface{app: a}
		dutch := func() []core.StreamInfo {
			info := surface.ProjectSourceTracks(ctx, request)
			return slices.DeleteFunc(info.Streams, func(st core.StreamInfo) bool { return st.Language != "nl" })
		}
		request.RequestedAt, request.SourceOpenedAt = time.Now(), time.Now()
		first := dutch()
		if len(first) != 1 || !first[0].Default {
			t.Fatalf("first play: %+v", first)
		}
		request.Media.Streams = append(slices.Clone(media.Streams), first[0])
		request.RequestedAt, request.SourceOpenedAt = time.Time{}, time.Time{}
		skew.Store(int64(61 * time.Minute))
		if kept := dutch(); len(kept) != 1 || kept[0].ExternalURL != first[0].ExternalURL || !kept[0].Default {
			t.Fatalf("after an hour: %+v, want %+v", kept, first)
		}
		rules := trackprefs.Default()
		rules.SubtitleMode = "off"
		if err := a.trackprefs.PutRules(ctx, viewer.ID, rules); err != nil {
			t.Fatal(err)
		}
		if off := dutch(); slices.ContainsFunc(off, func(st core.StreamInfo) bool { return st.Default }) {
			t.Fatalf("selected although the viewer turned subtitles off: %+v", off)
		}
	}
	automaticSubtitleBrokerFlow(t, "plex", fixture)
}

// Jellyfin for Android's native player parses a subtitle file as its announced
// codec and showed no cue when SubRip arrived as WebVTT. The web player in the
// same app and every other client keep WebVTT.
func TestJellyfinAndroidSubtitleMatchesItsCodec(t *testing.T) {
	automaticSubtitleBrokerFlow(t, "jellyfin", automaticSubtitleFixture{mounted: func(ctx context.Context, a *App, viewer *core.Viewer, item core.RatingKey, _ func() (int32, int32)) {
		const external = `"SubtitleProfiles":[{"Format":"srt","Method":"External"},{"Format":"subrip","Method":"External"},{"Format":"vtt","Method":"External"}]`
		for _, tc := range []struct{ product, profile, format string }{
			{"Jellyfin for Android", `"Name":"Jellyfin for Android",`, "srt"},
			{"Jellyfin for Android", "", "vtt"},
			{"Jellyfin for Android", `"Name":"Jellyfin for Android External Player",`, "vtt"},
			{"Jellyfin Web", "", "vtt"},
			{"Infuse-Direct", "", "vtt"},
		} {
			c := newMountedClient(ctx, t, a, viewer, "jellyfin", tc.product)
			body := c.call(http.MethodPost, "/Items/"+ids.RatingKeyGUID(item)+"/PlaybackInfo", `{"IsPlayback":true,"DeviceProfile":{`+tc.profile+external+`}}`)
			var doc struct {
				MediaSources []struct {
					MediaStreams []struct{ Language, Codec, DeliveryMethod, DeliveryUrl string }
				}
			}
			if err := json.Unmarshal([]byte(body), &doc); err != nil || len(doc.MediaSources) == 0 {
				t.Fatalf("%+v: %v %s", tc, err, body)
			}
			found := false
			for _, st := range doc.MediaSources[0].MediaStreams {
				if st.Language != "nld" {
					continue
				}
				found = true
				path, _, _ := strings.Cut(st.DeliveryUrl, "?")
				if st.DeliveryMethod != "External" || !strings.HasSuffix(path, "."+tc.format) {
					t.Fatalf("%+v: %+v", tc, st)
				}
				text := c.call(http.MethodGet, st.DeliveryUrl, "")
				if !strings.Contains(text, "Automatische ondertiteling") || strings.HasPrefix(text, "WEBVTT") != (tc.format == "vtt") ||
					strings.Contains(text, "00:00:00,000 -->") != (tc.format == "srt") {
					t.Fatalf("%+v got %q", tc, text)
				}
			}
			if !found {
				t.Fatalf("%+v: no Dutch in %s", tc, body)
			}
		}
	}})
}
