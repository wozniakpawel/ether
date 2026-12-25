package plex

// The pre-play detail page of a title the viewer already played keeps
// listing that file's subtitle tracks, whatever capabilities the same device
// sends on later requests and whether or not a search can answer. Real
// playback.Manager, resolver profile selection, store and Plex request
// parsing; the indexer, engine bytes and container probe are offline
// stand-ins. Each case plays once with the decision capabilities and then
// reads the detail page with the capabilities of a later request.

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

// playedSource reports a configurable size so the average bitrate can exceed
// a remote ceiling; reads return zeros.
type playedSource struct {
	id   string
	size int64
}

func (s *playedSource) ReadAt(p []byte, off int64) (int, error) {
	if off >= s.size {
		return 0, io.EOF
	}
	n := min(int64(len(p)), s.size-off)
	clear(p[:n])
	if n < int64(len(p)) {
		return int(n), io.EOF
	}
	return int(n), nil
}
func (s *playedSource) Size() int64       { return s.size }
func (s *playedSource) Name() string      { return s.id + ".mkv" }
func (s *playedSource) ReleaseID() string { return s.id }
func (s *playedSource) Close() error      { return nil }

type playedEngine struct {
	size  int64
	sizes map[string]int64 // by release, where it differs
	hang  string           // a release that opens only once its caller gives up
	mu    sync.Mutex
	opens map[string]int // counted when set
}

func (e *playedEngine) Open(ctx context.Context, id string, _ []byte) (core.MediaSource, error) {
	e.mu.Lock()
	if e.opens != nil {
		e.opens[id]++
	}
	hang := id == e.hang
	e.mu.Unlock()
	if hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return &playedSource{id: id, size: cmp.Or(e.sizes[id], e.size)}, nil
}
func (e *playedEngine) Prefetch(context.Context, string, []byte, int64, int64) error { return nil }

// playedProbe is the container probe of the file: embedded tracks only.
func playedProbe(runtime time.Duration, size int64) core.MediaInfo {
	return core.MediaInfo{
		Container: "mkv", Duration: runtime, Size: size,
		Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "h264", Profile: "High", Width: 1920, Height: 1080, FrameRate: 23.976, BitDepth: 8},
			{Index: 1, Type: "audio", Codec: "eac3", Language: "en", Channels: 6, Default: true},
			{Index: 2, Type: "subtitle", Codec: "subrip", Language: "en"},
			{Index: 3, Type: "subtitle", Codec: "subrip", Language: "pt"},
		},
	}
}

const playedSubtitles = 2

type playedLab struct {
	dir      string
	cfg      config.Config
	title    core.Title
	idx      *etheLabIndexer
	engine   *playedEngine
	f        *fixture
	rs       *resolver.Service
	mgr      *playback.Manager
	db       *sql.DB
	probe    func(time.Duration, int64) core.MediaInfo
	clock    atomic.Int64 // manager and resolver time, unix nanoseconds
	timeline atomic.Int64
}

func (x *playedLab) now() time.Time { return time.Unix(0, x.clock.Load()) }

// age moves manager and resolver time forward; the Plex fixture keeps its own.
func (x *playedLab) age(d time.Duration) { x.clock.Add(int64(d)) }

const (
	playedLAN    = "192.168.1.50:51000"
	playedPublic = "203.0.113.7:51000"
)

var playedAndroid = map[string]string{
	"X-Plex-Product":            "Plex for Android (Mobile)",
	"X-Plex-Platform":           "Android",
	"X-Plex-Device":             "Pixel 7",
	"X-Plex-Client-Identifier":  "android-played",
	"X-Plex-Session-Identifier": "android-played-play",
}

func newPlayedLab(t *testing.T, remoteMaxKbps int, sourceSize int64) *playedLab {
	t.Helper()
	x := &playedLab{dir: t.TempDir(), probe: playedProbe}
	x.cfg = config.Defaults(x.dir)
	x.cfg.Quality.Profiles = []core.QualityProfile{{Name: "home", MaxHeight: 2160}, {Name: "away", MaxHeight: 1080}}
	x.cfg.Quality.Default = "home"
	x.cfg.Quality.DefaultAway = "away"
	x.cfg.Quality.Rules = nil
	x.cfg.Transcode.RemoteMaxBitrateKbps = remoteMaxKbps
	x.title = core.Title{Key: core.MovieKey(990001), Type: core.TypeMovie, Title: "Fjord Harbor", Year: 1999, Runtime: 2 * time.Hour, Language: "en"}
	name := "Fjord.Harbor.1999.1080p.WEB-DL.DDP5.1.H.264-GRP"
	x.idx = &etheLabIndexer{releases: []core.Release{{ID: "rel-1080", GUID: "rel-1080", Indexer: "offline", Name: name, Size: sourceSize, PubDate: fixedNow.Add(-24 * time.Hour), NZBURL: "offline", Info: releaseparse.Parse(name)}}}
	x.engine = &playedEngine{size: sourceSize}
	x.clock.Store(fixedNow.UnixNano())
	x.open(t)
	t.Cleanup(x.close)
	return x
}

func (x *playedLab) open(t *testing.T) {
	t.Helper()
	var err error
	x.db, err = store.Open(context.Background(), x.dir)
	if err != nil {
		t.Fatal(err)
	}
	x.f = newFixture(func(d *testServerDeps) {
		setDepsConfig(d, func() config.Config { return x.cfg })
		d.DisableEnrichment = true
	})
	x.f.catalog.titles[x.title.Key] = x.title
	watch := state.New(x.db, state.Options{Now: x.now})
	x.f.srv.setState(watch)
	quiet := slog.New(slog.DiscardHandler)
	// Shared store as in internal/app/build_sources.go: remembered
	// candidates and pins survive a restart the same way.
	x.rs = resolver.New(x.idx, nil, x.db, x.cfg, resolver.Options{Now: x.now, Logger: quiet})
	// Profile selection is wired as in internal/app/build_playback.go.
	x.mgr, err = playback.New(playback.Deps{
		Catalog: x.f.catalog, State: watch, Resolver: x.rs, Engine: x.engine, Transcoder: x.f.trans, DB: x.db, Logger: quiet,
		Timeline: func(playback.TimelineEvent) { x.timeline.Add(1) },
		SelectTitleProfile: func(c core.ClientCaps, u *core.User, k core.RatingKey) core.QualityProfile {
			return x.rs.ProfileForTitle(context.Background(), c, u, &core.Title{Key: k})
		},
		SelectProfile: func(c core.ClientCaps, u *core.User, media string) core.QualityProfile {
			return resolver.SelectProfileForMedia(x.cfg.Quality, c, u, media)
		},
		NativeProbe: func(_ context.Context, s core.MediaSource) (*core.MediaInfo, error) {
			info := x.probe(x.title.Runtime, s.Size())
			return &info, nil
		},
	}, x.cfg, playback.Options{SessionSurface: func(surface string) string {
		if surface == "plex" {
			return ""
		}
		return surface
	}, DataDir: x.dir, Now: x.now, PinInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	x.f.srv.setPlayback(x.mgr)
	x.f.srv.setVariants(x.rs)
}

func (x *playedLab) close() {
	x.f.srv.Close()
	x.mgr.Close()
	x.rs.Close()
	x.db.Close()
}

// restart is a clean shutdown and reopen: the resume row and probe stay on
// disk, the in-process copy and warm entries do not.
func (x *playedLab) restart(t *testing.T) {
	t.Helper()
	x.close()
	x.open(t)
}

// setSearch makes every later search answer with the release (up) or fail
// (an indexer outage or rate limit). A detail refill can overlap the switch.
func (x *playedLab) setSearch(t *testing.T, up bool, release []core.Release) {
	t.Helper()
	x.drainWarm(t)
	if up {
		x.idx.setSearchResult(release, nil)
		return
	}
	x.idx.setSearchResult(nil, errors.New("indexer unavailable"))
}

// drainWarm waits for the device's detail warm-up, if any, to finish.
func (x *playedLab) drainWarm(t *testing.T) {
	t.Helper()
	for _, remote := range []bool{false, true} {
		x.mgr.WaitWarmProbe(context.Background(), &ownerUser, x.detailCaps(remote), x.title.Key, 5*time.Second)
	}
}

func (x *playedLab) request(t *testing.T, target, remoteAddr string, extra ...string) *httptest.ResponseRecorder {
	t.Helper()
	req := playedRequest(http.MethodGet, target, remoteAddr, extra...)
	rec := httptest.NewRecorder()
	x.f.srv.ServeHTTP(rec, req)
	return rec
}

func playedRequest(method, target, remoteAddr string, extra ...string) *http.Request {
	req := httptest.NewRequest(method, target, nil)
	req.RemoteAddr = remoteAddr
	for k, v := range playedAndroid {
		req.Header.Set(k, v)
	}
	for i := 0; i+1 < len(extra); i += 2 {
		req.Header.Set(extra[i], extra[i+1])
	}
	req.Header.Set("X-Plex-Token", ownerToken)
	return req
}

// detailSubs renders GET /library/metadata/{key} and counts the subtitle
// streams on the selected (or first) Media.
func (x *playedLab) detailSubs(t *testing.T, remoteAddr string) int {
	t.Helper()
	rec := x.request(t, "/library/metadata/"+x.title.Key.String(), remoteAddr, "Accept", "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("detail status %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		MediaContainer struct {
			Metadata []struct {
				Media []struct {
					Selected bool `json:"selected"`
					Part     []struct {
						Stream []struct {
							StreamType int `json:"streamType"`
						} `json:"Stream"`
					} `json:"Part"`
				} `json:"Media"`
			} `json:"Metadata"`
		} `json:"MediaContainer"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.MediaContainer.Metadata) != 1 || len(resp.MediaContainer.Metadata[0].Media) == 0 {
		t.Fatalf("detail without media: %s", rec.Body.String())
	}
	media := resp.MediaContainer.Metadata[0].Media
	pick := 0
	for i, m := range media {
		if m.Selected {
			pick = i
			break
		}
	}
	subs := 0
	for _, p := range media[pick].Part {
		for _, st := range p.Stream {
			if st.StreamType == 3 {
				subs++
			}
		}
	}
	x.drainWarm(t)
	return subs
}

const playedStopPath = "/video/:/transcode/universal/stop?session=played-play"

func (x *playedLab) decisionPath(query url.Values) string {
	q := url.Values{"path": {"/library/metadata/" + x.title.Key.String()}, "session": {"played-play"}, "protocol": {"dash"}, "directPlay": {"0"}, "directStream": {"1"}, "hasMDE": {"1"}, "mediaIndex": {"0"}, "partIndex": {"0"}, "offset": {"0"}}
	for k, v := range query {
		q[k] = v
	}
	return "/video/:/transcode/universal/decision?" + q.Encode()
}

// play sends the Plex decision for this device, then stops the session the
// way a client leaving the player does, so SessionFor no longer answers.
func (x *playedLab) play(t *testing.T, remoteAddr string, query url.Values) {
	t.Helper()
	rec := x.request(t, x.decisionPath(query), remoteAddr)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "generalDecisionCode") {
		t.Fatalf("decision %d: %s", rec.Code, rec.Body.String())
	}
	sessions := x.mgr.Sessions()
	if len(sessions) != 1 {
		t.Fatalf("decision admitted %d sessions", len(sessions))
	}
	if rec := x.request(t, playedStopPath, remoteAddr); rec.Code != http.StatusOK {
		t.Fatalf("stop %d: %s", rec.Code, rec.Body.String())
	}
	if _, ok := x.mgr.SessionFor(ownerUser.ID, playedAndroid["X-Plex-Client-Identifier"], x.title.Key); ok {
		t.Fatal("stopped session still answers SessionFor")
	}
}

func TestDecisionTrackEvidenceRequiresSuccessfulGetAndExplicitStop(t *testing.T) {
	for _, outcome := range []string{"explicit stop", "internal cleanup", "generic stop", "HEAD decision", "HEAD stop", "failed response", "canceled response"} {
		t.Run(outcome, func(t *testing.T) {
			x := newPlayedLab(t, 0, playedLowBitrate)
			x.detailSubs(t, playedLAN)
			req := playedRequest(http.MethodGet, x.decisionPath(nil), playedLAN)
			if outcome == "HEAD decision" {
				req.Method = http.MethodHead
			}
			ctx, cancel := context.WithCancel(req.Context())
			defer cancel()
			rec := &playedDecisionResponse{
				ResponseRecorder: httptest.NewRecorder(),
				fail:             outcome == "failed response",
			}
			if outcome == "canceled response" {
				rec.cancel = cancel
			}
			x.f.srv.ServeHTTP(rec, req.WithContext(ctx))
			if rec.Code != http.StatusOK {
				t.Fatalf("decision %d: %s", rec.Code, rec.Body.String())
			}
			if point, err := x.mgr.ResumePoint(t.Context(), ownerUser.ID, x.title.Key); err != nil || point != nil {
				t.Fatalf("decision alone saved a resume source: %v, %v", point != nil, err)
			}

			switch outcome {
			case "HEAD decision":
				if rec := x.request(t, playedStopPath, playedLAN); rec.Code != http.StatusNotFound {
					t.Fatalf("HEAD created a binding for stop: %d %s", rec.Code, rec.Body.String())
				}
			case "HEAD stop":
				head := httptest.NewRecorder()
				x.f.srv.ServeHTTP(head, playedRequest(http.MethodHead, playedStopPath, playedLAN))
				if head.Code != http.StatusOK {
					t.Fatalf("HEAD stop status %d", head.Code)
				}
			case "internal cleanup":
				sessions := x.mgr.Sessions()
				if len(sessions) != 1 {
					t.Fatalf("decision admitted %d sessions", len(sessions))
				}
				x.mgr.Stop(sessions[0].ID)
			case "generic stop":
				access := x.f.srv.plexAccess(&Request{User: &ownerUser, ClientID: playedAndroid["X-Plex-Client-Identifier"]})
				if err := x.f.srv.broker().Stop(t.Context(), access, "played-play"); err != nil {
					t.Fatal(err)
				}
			default:
				if rec := x.request(t, playedStopPath, playedLAN); rec.Code != http.StatusOK {
					t.Fatalf("stop %d: %s", rec.Code, rec.Body.String())
				}
			}

			x.age(7 * time.Hour)
			x.restart(t)
			_, id, ok := x.mgr.ResumedTracks(t.Context(), &ownerUser, x.title.Key, x.detailCaps(false))
			if want := outcome == "explicit stop"; ok != want || want && id != "rel-1080" {
				t.Fatalf("remembered tracks after restart = %q, %v, want hit %v", id, ok, want)
			}
			if _, _, ok := x.mgr.ResumedTracks(t.Context(), &friendUser, x.title.Key, x.detailCaps(false)); ok {
				t.Fatal("decision tracks crossed viewers")
			}
			status, err := x.f.srv.state().Get(t.Context(), ownerUser.ID, x.title.Key)
			if err != nil || status.ViewOffset != 0 || status.ViewCount != 0 || !status.LastViewedAt.IsZero() {
				t.Fatalf("decision changed watch history: %+v, %v", status, err)
			}
			if outcome == "explicit stop" && x.timeline.Load() != 0 {
				t.Fatal("decision and stop published a playback timeline without delivery")
			}
		})
	}
}

type playedDecisionResponse struct {
	*httptest.ResponseRecorder
	cancel context.CancelFunc
	fail   bool
}

func (w *playedDecisionResponse) Write(p []byte) (int, error) {
	if w.fail {
		return 0, io.ErrClosedPipe
	}
	if w.cancel != nil {
		w.cancel()
	}
	return w.ResponseRecorder.Write(p)
}

// detailCaps are the caps the Plex server derives for this device's detail
// request (no decision query), as warmDetail and mediaInfoWithSource use them.
func (x *playedLab) detailCaps(remote bool) core.ClientCaps {
	pr := &Request{User: &ownerUser, ClientID: playedAndroid["X-Plex-Client-Identifier"], Product: playedAndroid["X-Plex-Product"], Platform: playedAndroid["X-Plex-Platform"], Device: playedAndroid["X-Plex-Device"], Remote: remote}
	return x.f.srv.clientCapsForKey(pr, x.title.Key)
}

// 1080p WEB-DL, two hours: 4 GB is about 4.4 Mbps, 9 GB about 10 Mbps.
const (
	playedLowBitrate  = int64(4) << 30
	playedHighBitrate = int64(9) << 30
)

// The detail page lists the played file's subtitle tracks after play under
// every capability change below, in every phase:
//   - right after play, in the same process;
//   - seven hours later, past the warm entry Play kept (60 min) and the
//     resolver's search cache (6 h);
//   - when search answers again, and sixteen minutes after that;
//   - after a clean restart, without and with search.
//
// With searchDown every search after play fails. ResumedTracks answers while
// the profile selection key and the source fit still match (wantResumed);
// otherwise the detail warm-up lists the tracks of the release the viewer
// last played.
func TestDetailKeepsPlayedReleaseTracksWhenSearchFails(t *testing.T) {
	wan := url.Values{"location": {"wan"}, "maxVideoBitrate": {"20000"}, "videoResolution": {"1920x1080"}}
	cases := []struct {
		name        string
		remoteMax   int
		size        int64
		playAddr    string
		playQuery   url.Values
		detailAddr  string
		wantResumed bool
	}{
		// LAN decision, LAN detail.
		{"lan", 0, playedLowBitrate, playedLAN, url.Values{}, playedLAN, true},
		// The player asks a lower bitrate than the detail request declares.
		{"decision-bitrate-only", 0, playedHighBitrate, playedLAN, url.Values{"maxVideoBitrate": {"4000"}}, playedLAN, true},
		// A LAN client sending location=wan stays local (source IP decides).
		{"decision-wan-detail-lan", 0, playedLowBitrate, playedLAN, wan, playedLAN, true},
		// Same with a remote ceiling configured: LAN client stays local and is not remote-capped.
		{"decision-wan-detail-lan-remote-cap", 8000, playedHighBitrate, playedLAN, wan, playedLAN, true},
		// The WAN output cap leaves the remembered source eligible on LAN.
		{"wan-play-lan-detail-remote-cap", 8000, playedHighBitrate, playedPublic, wan, playedLAN, true},
		// Played at home, detail page later opened away from home.
		{"lan-play-wan-detail", 0, playedLowBitrate, playedLAN, url.Values{}, playedPublic, false},
	}
	for _, searchDown := range []bool{false, true} {
		for _, tc := range cases {
			name := tc.name
			if searchDown {
				name += "/search-down"
			}
			t.Run(name, func(t *testing.T) {
				x := newPlayedLab(t, tc.remoteMax, tc.size)
				releases := x.idx.releases
				search := func(up bool) { x.setSearch(t, up || !searchDown, releases) }
				check := func(phase string) {
					t.Helper()
					if got := x.detailSubs(t, tc.detailAddr); got != playedSubtitles {
						// The helper drains any background warm-up after the read.
						if got = x.detailSubs(t, tc.detailAddr); got != playedSubtitles {
							t.Errorf("%s: detail lists %d subtitles after background warm-up, want %d", phase, got, playedSubtitles)
						}
					}
				}

				x.detailSubs(t, tc.playAddr) // Trigger and drain the background warm-up.
				if got := x.detailSubs(t, tc.playAddr); got != playedSubtitles {
					t.Fatalf("before play: warm detail lists %d subtitles, want %d", got, playedSubtitles)
				}
				x.play(t, tc.playAddr, tc.playQuery)
				_, _, resumed := x.mgr.ResumedTracks(context.Background(), &ownerUser, x.title.Key, x.detailCaps(tc.detailAddr == playedPublic))
				if resumed != tc.wantResumed {
					t.Errorf("ResumedTracks answered=%v, want %v", resumed, tc.wantResumed)
				}
				search(false)
				check("after play")
				x.age(7 * time.Hour)
				check("seven hours later")
				search(true)
				check("search answers again")
				x.age(16 * time.Minute)
				check("sixteen minutes later")
				search(false)
				x.restart(t)
				check("after restart")
				search(true)
				check("after restart, search answers")
			})
		}
	}
}

// The page of a film played before shows the tracks of the file played last.
// Unless the film is half watched, Play weighs that file against the offers of
// today and can open a better one. The player keeps the tracks of its queue,
// so the queue has to answer with those of the version that plays.
func TestQueueListsTheVersionThatPlays(t *testing.T) {
	const other = playedLowBitrate + 1<<20
	offer := func(id, height string, size int64) core.Release {
		name := "Fjord.Harbor.1999." + height + ".WEB-DL.DDP5.1.H.264-GRP"
		return core.Release{ID: id, GUID: id, Indexer: "offline", Name: name, Size: size, PubDate: fixedNow.Add(-24 * time.Hour), NZBURL: "offline", Info: releaseparse.Parse(name)}
	}
	old, better := offer("rel-old", "720p", playedLowBitrate), offer("rel-other", "1080p", other)
	for _, tc := range []struct {
		name        string
		remote      bool // away from home, under another profile
		halfWatched bool
		stays       bool // nothing better turned up
		wantOld     bool
	}{
		{name: "played under this profile"},
		{name: "played under another profile", remote: true},
		{name: "nothing better", stays: true, wantOld: true},
		{name: "half watched", halfWatched: true, wantOld: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newPlayedLab(t, 0, playedLowBitrate)
			x.engine.sizes = map[string]int64{"rel-other": other}
			x.probe = func(length time.Duration, size int64) core.MediaInfo {
				info := playedProbe(length, size)
				if size == other {
					info.Streams = append(info.Streams,
						core.StreamInfo{Index: 4, Type: "audio", Codec: "ac3", Language: "ja", Channels: 6},
						core.StreamInfo{Index: 5, Type: "subtitle", Codec: "subrip", Language: "fr"})
					return info
				}
				info.Streams = info.Streams[:2]
				info.Streams[0].Width, info.Streams[0].Height = 1280, 720
				info.Streams[1].Codec, info.Streams[1].Language = "aac", ""
				return info
			}
			addr := playedLAN
			if tc.remote {
				addr = playedPublic
			}
			path := "/library/metadata/" + x.title.Key.String()
			tracks := func(method, target string) (audio, subtitles int, body string) {
				t.Helper()
				rec := httptest.NewRecorder()
				x.f.srv.ServeHTTP(rec, playedRequest(method, target, addr, "Accept", "application/json"))
				if rec.Code != http.StatusOK {
					t.Fatalf("%s %s: %d %s", method, target, rec.Code, rec.Body)
				}
				body = rec.Body.String()
				return strings.Count(body, `"streamType":2`), strings.Count(body, `"streamType":3`), body
			}

			x.setSearch(t, true, []core.Release{old})
			x.detailSubs(t, playedLAN)
			x.play(t, playedLAN, nil)
			if tc.halfWatched {
				if err := x.f.srv.state().Progress(t.Context(), ownerUser.ID, x.title.Key, time.Hour, x.title.Runtime, "stopped"); err != nil {
					t.Fatal(err)
				}
			}
			x.setSearch(t, false, nil)
			x.age(7 * time.Hour)
			x.detailSubs(t, addr)
			if audio, subtitles, body := tracks(http.MethodGet, path); audio != 1 || subtitles != 0 || !strings.Contains(body, "Unknown (AAC 5.1)") {
				t.Fatalf("page: %d audio and %d subtitle tracks, want those of the file played last: %s", audio, subtitles, body)
			}

			offers := []core.Release{old}
			if !tc.stays {
				offers = append(offers, better)
			}
			x.setSearch(t, true, offers)
			uri := url.QueryEscape("server://" + x.f.srv.identity().MachineIdentifier + "/com.plexapp.plugins.library" + path)
			queueAudio, queueSubtitles, queue := tracks(http.MethodPost, "/playQueues?type=video&uri="+uri)
			metaAudio, metaSubtitles, _ := tracks(http.MethodGet, path)
			for x.request(t, x.decisionPath(nil), addr).Code == http.StatusServiceUnavailable {
				runtime.Gosched() // still preparing: apps ask again
			}
			sessions := x.mgr.Sessions()
			if len(sessions) != 1 {
				t.Fatalf("%d sessions", len(sessions))
			}
			played := sessions[0].Resolution.Release.ID
			if tc.wantOld && played != "rel-old" {
				t.Fatalf("played %s, want the file played last", played)
			}
			// A slow search can leave Play with the old version. Whatever
			// plays, the app has its tracks before the picture.
			audio, subtitles := 2, 3
			if played != "rel-other" {
				audio, subtitles = 1, 0
			}
			if queueAudio != audio || queueSubtitles != subtitles || metaAudio != audio || metaSubtitles != subtitles {
				t.Fatalf("queue %d+%d, metadata %d+%d, plays %s with %d+%d audio and subtitle tracks: %s",
					queueAudio, queueSubtitles, metaAudio, metaSubtitles, played, audio, subtitles, queue)
			}
		})
	}
}

// A film that was played from Usenet and is in the owner's folder since plays
// from there, and the queue lists its tracks. Whoever is in the middle of the
// Usenet copy stays on it. Progress that came from another server names no copy,
// so the file plays then as well, from the place reached there.
func TestLocalFilePlaysAfterAUsenetCopy(t *testing.T) {
	const fileSize = playedLowBitrate - 1<<20
	for _, tc := range []struct {
		name           string
		played, middle bool
	}{
		{name: "played before", played: true},
		{name: "half watched here", played: true, middle: true},
		{name: "half watched on another server", middle: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newPlayedLab(t, 0, playedLowBitrate)
			x.engine.sizes = map[string]int64{"local:7": fileSize}
			x.probe = func(length time.Duration, size int64) core.MediaInfo {
				info := playedProbe(length, size)
				info.Streams = info.Streams[:2]
				if size == fileSize {
					info.Streams = append(info.Streams, core.StreamInfo{Index: 2, Type: "audio", Codec: "ac3", Language: "en", Channels: 6})
				}
				return info
			}
			x.detailSubs(t, playedLAN)
			if tc.played {
				x.play(t, playedLAN, nil)
			}
			if tc.middle {
				if err := x.f.srv.state().Progress(t.Context(), ownerUser.ID, x.title.Key, time.Hour, x.title.Runtime, "stopped"); err != nil {
					t.Fatal(err)
				}
			}
			x.drainWarm(t)
			name := "Fjord.Harbor.1999.720p.WEB-DL.DDP5.1.H.264-GRP.mkv"
			x.idx.mu.Lock()
			x.idx.files = []core.Release{{ID: "local:7", GUID: "local-file:7", Protocol: "direct", Indexer: "Local files", Name: name, Size: fileSize, Info: releaseparse.Parse(name)}}
			x.idx.mu.Unlock()
			x.age(time.Hour)

			uri := url.QueryEscape("server://" + x.f.srv.identity().MachineIdentifier + "/com.plexapp.plugins.library/library/metadata/" + x.title.Key.String())
			rec := httptest.NewRecorder()
			x.f.srv.ServeHTTP(rec, playedRequest(http.MethodPost, "/playQueues?type=video&uri="+uri, playedLAN, "Accept", "application/json"))
			listed := strings.Count(rec.Body.String(), `"streamType":2`)
			for x.request(t, x.decisionPath(nil), playedLAN).Code == http.StatusServiceUnavailable {
				runtime.Gosched() // still preparing: apps ask again
			}
			sessions := x.mgr.Sessions()
			if len(sessions) != 1 {
				t.Fatalf("%d sessions", len(sessions))
			}
			want, tracks := "local:7", 2
			if tc.played && tc.middle {
				want, tracks = "rel-1080", 1
			}
			if played := sessions[0].Resolution.Release.ID; played != want || listed != tracks {
				t.Fatalf("plays %s, queue lists %d audio tracks, want %s and %d", played, listed, want, tracks)
			}
			body := x.request(t, "/library/metadata/"+x.title.Key.String(), playedLAN, "Accept", "application/json").Body.String()
			if resumes := strings.Contains(body, `"viewOffset":3600000`); resumes != tc.middle {
				t.Errorf("offers to resume after an hour: %v, want %v", resumes, tc.middle)
			}
			caps := core.ClientCaps{Protocol: "jellyfin", ClientID: "5:another-device", Product: "Jellyfin", MaxHeight: 1080, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac", "ac3", "eac3"}, Containers: []string{"mkv", "mp4"}}
			ps, err := x.mgr.PrepareSurface(core.WithExplicitPlay(t.Context()), &ownerUser, x.title.Key, caps, "", false)
			if err != nil {
				t.Fatal(err)
			}
			defer x.mgr.Stop(ps.ID)
			if got := ps.Resolution.Release.ID; got != want {
				t.Errorf("Jellyfin plays %s, want %s", got, want)
			}
		})
	}
}

// The first file can turn out not to have the viewer's language. The app keeps
// the tracks of its queue, so the queue has to go on to the file that plays. If
// no file has the language, Play takes the one the queue listed and does not
// open the others again.
func TestQueueGoesOnToTheViewersLanguage(t *testing.T) {
	const firstSize, secondSize, thirdSize = playedLowBitrate + 2<<20, playedLowBitrate + 1<<20, playedLowBitrate
	for _, tc := range []struct {
		name   string
		second string // audio language of the second file
		slow   bool   // the second file takes longer than a queue may wait
		tracks int    // audio tracks the queue lists: the first file has one, the second two
		plays  string // "" where Play may go on by itself, as when a queue had no time
	}{
		{name: "the second file has it", second: "en", tracks: 2, plays: "rel-second"},
		{name: "no file has it", second: "fr", tracks: 1, plays: "rel-first"},
		{name: "no time to find it", second: "en", slow: true, tracks: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newPlayedLab(t, 0, thirdSize)
			offer := func(id, height string, size int64) core.Release {
				name := "Fjord.Harbor.1999." + height + ".WEB-DL.DDP5.1.H.264-GRP"
				return core.Release{ID: id, GUID: id, Indexer: "offline", Name: name, Size: size, PubDate: fixedNow.Add(-24 * time.Hour), NZBURL: "offline", Info: releaseparse.Parse(name)}
			}
			x.engine.sizes = map[string]int64{"rel-first": firstSize, "rel-second": secondSize}
			x.engine.opens = map[string]int{}
			if tc.slow {
				x.engine.hang = "rel-second"
			}
			x.probe = func(length time.Duration, size int64) core.MediaInfo {
				info := playedProbe(length, size)
				info.Streams = info.Streams[:2]
				info.Streams[1].Language = "fr"
				if size == secondSize {
					info.Streams[1].Language = tc.second
					info.Streams = append(info.Streams, core.StreamInfo{Index: 2, Type: "audio", Codec: "ac3", Language: tc.second, Channels: 6})
				}
				return info
			}
			offers := []core.Release{offer("rel-first", "1080p", firstSize), offer("rel-second", "720p", secondSize)}
			for i := range 8 { // more than a queue may try
				offers = append(offers, offer(fmt.Sprintf("rel-more-%d", i), "480p", thirdSize-int64(i)<<20))
			}
			x.setSearch(t, true, offers)
			uri := url.QueryEscape("server://" + x.f.srv.identity().MachineIdentifier + "/com.plexapp.plugins.library/library/metadata/" + x.title.Key.String())
			rec := httptest.NewRecorder()
			x.f.srv.ServeHTTP(rec, playedRequest(http.MethodPost, "/playQueues?type=video&uri="+uri, playedLAN, "Accept", "application/json"))
			if got := strings.Count(rec.Body.String(), `"streamType":2`); rec.Code != http.StatusOK || got != tc.tracks {
				t.Fatalf("queue %d lists %d audio tracks, want %d", rec.Code, got, tc.tracks)
			}
			x.engine.mu.Lock()
			x.engine.hang = ""
			queued := maps.Clone(x.engine.opens)
			x.engine.mu.Unlock()
			for x.request(t, x.decisionPath(nil), playedLAN).Code == http.StatusServiceUnavailable {
				runtime.Gosched() // still preparing: apps ask again
			}
			sessions := x.mgr.Sessions()
			if len(sessions) != 1 {
				t.Fatalf("%d sessions", len(sessions))
			}
			if tc.plays == "" {
				return
			}
			if played := sessions[0].Resolution.Release.ID; played != tc.plays {
				t.Fatalf("plays %s, want %s", played, tc.plays)
			}
			x.engine.mu.Lock()
			defer x.engine.mu.Unlock()
			for id, n := range x.engine.opens {
				if id != tc.plays && n != queued[id] {
					t.Errorf("Play opened %s again: %d times, %d by the queue", id, n, queued[id])
				}
			}
		})
	}
}

func TestEpisodeDetailsShowTheAudioThatResumes(t *testing.T) {
	x := newPlayedLab(t, 0, playedLowBitrate)
	transcoder := &deliveryTranscoder{fakeTranscoder: x.f.trans}
	x.f.srv.setTranscoder(transcoder)
	x.title = bbE1
	x.title.Runtime = 45 * time.Minute
	x.f.catalog.titles[x.title.Key] = x.title
	name := x.title.ShowTitle + ".S01E01.1080p.WEB-DL.DUAL.DDP5.1.H.264-GRP"
	x.setSearch(t, true, []core.Release{{ID: "dual", GUID: "dual", Indexer: "offline", Name: name, Size: playedLowBitrate, PubDate: fixedNow.Add(-time.Hour), NZBURL: "offline", Info: releaseparse.Parse(name)}})
	x.probe = func(runtime time.Duration, size int64) core.MediaInfo {
		info := playedProbe(runtime, size)
		info.Streams[1].Language = "ja"
		info.Streams = append(info.Streams, core.StreamInfo{Index: 4, Type: "audio", Codec: "aac", Language: "en", Channels: 2})
		return info
	}
	key := x.title.Key.String()
	path := "/library/metadata/" + key
	x.detailSubs(t, playedLAN)
	play := func(session, offset string) {
		t.Helper()
		q := url.Values{"path": {path}, "session": {session}, "protocol": {"hls"}, "directPlay": {"0"}, "directStream": {"1"}, "hasMDE": {"1"}, "mediaIndex": {"0"}, "offset": {offset}}
		decision := x.request(t, "/video/:/transcode/universal/decision?"+q.Encode(), playedLAN)
		if decision.Code != http.StatusOK || !strings.Contains(decision.Body.String(), `languageCode="eng"`) {
			t.Fatalf("decision: %d %s", decision.Code, decision.Body.String())
		}
		start := x.request(t, "/video/:/transcode/universal/start.m3u8?"+q.Encode(), playedLAN)
		if start.Code != http.StatusOK {
			t.Fatalf("start: %d %s", start.Code, start.Body.String())
		}
		segment := x.request(t, "/video/:/transcode/universal/session/"+session+"/base/00000.ts", playedLAN)
		if segment.Code != http.StatusOK || !transcoder.delivered.Load() {
			t.Fatalf("segment: %d %s", segment.Code, segment.Body.String())
		}
		x.f.trans.mu.Lock()
		chosen := x.f.trans.lastOpts.AudioStream
		x.f.trans.mu.Unlock()
		if chosen != 4 {
			t.Fatalf("stream selected for playback: %d, want English stream 4", chosen)
		}
		if sessions := x.mgr.Sessions(); len(sessions) != 1 || sessions[0].Resolution.Release.ID != "dual" {
			t.Fatalf("decision did not admit the dual-audio release: %+v", sessions)
		}
	}
	play("played-play", "0")
	timeline := "/:/timeline?ratingKey=" + key + "&key=" + path + "&time=120000&duration=2700000&session=played-play"
	if report := x.request(t, timeline+"&state=playing", playedLAN); report.Code != http.StatusOK {
		t.Fatalf("playing timeline: %d %s", report.Code, report.Body.String())
	}
	stop := x.request(t, timeline+"&state=stopped", playedLAN)
	if stop.Code != http.StatusOK {
		t.Fatalf("timeline: %d %s", stop.Code, stop.Body.String())
	}
	if _, active := x.mgr.SessionFor(ownerUser.ID, playedAndroid["X-Plex-Client-Identifier"], x.title.Key); active {
		t.Fatal("the timeline stop left playback active")
	}
	if status, err := x.f.srv.state().Get(context.Background(), ownerUser.ID, x.title.Key); err != nil || status.ViewOffset != 2*time.Minute {
		t.Fatalf("saved position after stop: %+v, %v", status, err)
	}
	for _, query := range []string{"?includeMarkers=1&checkFiles=1", ""} {
		detail := x.request(t, path+query, playedLAN)
		var result struct {
			Episode struct {
				Media []struct {
					Selected bool   `xml:"selected,attr"`
					Audio    string `xml:"audioCodec,attr"`
					Part     struct {
						Selected   bool `xml:"selected,attr"`
						Exists     bool `xml:"exists,attr"`
						Accessible bool `xml:"accessible,attr"`
						Streams    []struct {
							Type     int  `xml:"streamType,attr"`
							Index    int  `xml:"index,attr"`
							Selected bool `xml:"selected,attr"`
							Default  bool `xml:"default,attr"`
						} `xml:"Stream"`
					} `xml:"Part"`
				} `xml:"Media"`
			} `xml:"Video"`
		}
		if err := xml.Unmarshal(detail.Body.Bytes(), &result); err != nil || detail.Code != http.StatusOK || len(result.Episode.Media) == 0 {
			t.Fatalf("details %q: %d %v %s", query, detail.Code, err, detail.Body.String())
		}
		media := result.Episode.Media[0]
		if strings.Contains(query, "checkFiles=1") && (!media.Part.Exists || !media.Part.Accessible) {
			t.Errorf("checkFiles did not return an available resume Part: %+v", media.Part)
		}
		var selected []int
		for _, st := range media.Part.Streams {
			if st.Type == 2 && st.Selected {
				selected = append(selected, st.Index)
			}
			if st.Type == 2 && st.Default != (st.Index == 4) {
				t.Errorf("details %q: audio stream %d has default=%t", query, st.Index, st.Default)
			}
		}
		if media.Audio != "aac" || len(selected) != 1 || selected[0] != 4 || !media.Selected || !media.Part.Selected {
			t.Errorf("details %q: media selected=%t, part selected=%t, codec=%s, audio indexes=%v", query, media.Selected, media.Part.Selected, media.Audio, selected)
		}
	}
	play("played-resume", "120")
}
