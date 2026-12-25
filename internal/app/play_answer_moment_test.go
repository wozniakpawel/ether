package app

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontends/mediabrowser"
	"github.com/braedonsaunders/ether/internal/sessions"
	"github.com/braedonsaunders/ether/internal/subtitles"
	"github.com/braedonsaunders/ether/internal/trackprefs"
)

type syncLog struct {
	mu   sync.Mutex
	text strings.Builder
}

func (l *syncLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

func (l *syncLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

func subtitleLines(l *syncLog) string {
	var out strings.Builder
	for line := range strings.Lines(l.String()) {
		if strings.Contains(line, "subtitle") {
			out.WriteString(line)
		}
	}
	return out.String()
}

// rangeMedia serves sources whose ranges the subtitle hash can read.
type rangeMedia struct {
	*operabilityMedia
	onRead func(context.Context) error
}

type rangeSource struct {
	*operabilitySource
	onRead func(context.Context) error
}

func (s rangeSource) ReadMetadataAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if s.onRead != nil && core.IsSubtitleRead(ctx) {
		if err := s.onRead(ctx); err != nil {
			return 0, err
		}
	}
	return s.ReadAt(p, off)
}

func (m rangeMedia) Open(ctx context.Context, releaseID string, nzb []byte) (core.MediaSource, error) {
	src, err := m.operabilityMedia.Open(ctx, releaseID, nzb)
	if err != nil {
		return nil, err
	}
	return rangeSource{src.(*operabilitySource), m.onRead}, nil
}

// withFreeBox pads an MP4 with an ignored box of size bytes.
func withFreeBox(body []byte, size int) []byte {
	box := make([]byte, size)
	binary.BigEndian.PutUint32(box, uint32(size))
	copy(box[4:], "free")
	return append(append([]byte(nil), body...), box...)
}

// newUnhurriedClient is a Jellyfin app whose play answer has no limit of its
// own (see unhurriedBroker). An answer that waits for something the test holds
// back then ends as a timeout in the log, however fast the machine is.
func newUnhurriedClient(ctx context.Context, t *testing.T, a *App, viewer *core.Viewer, wrap ...func(unhurriedBroker) frontend.Sessions) mountedClient {
	t.Helper()
	var broker frontend.Sessions = unhurriedBroker{a.frontends.broker}
	if len(wrap) != 0 {
		broker = wrap[0](unhurriedBroker{a.frontends.broker})
	}
	caps := core.ClientCaps{ClientID: "device", Product: "offline", Containers: []string{"mp4"}, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}, SubtitleCodecs: []string{"srt", "mov_text"}}
	inst, err := (mediabrowser.Jellyfin{MachineID: "test"}).Mount(ctx, frontend.Host{
		Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*core.Viewer, error) { return viewer, nil }},
		Sessions: sessions.BindSurface(broker, "jellyfin"),
		Capabilities: frontendtest.Capabilities{BuildFunc: func(context.Context, frontend.CapabilityRequest) (frontend.CapabilityResult, error) {
			return frontend.CapabilityResult{Client: caps}, nil
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close(context.Background()) })
	return mountedClient{t: t, ctx: ctx, handler: inst.Handler(), headers: map[string]string{"Authorization": `MediaBrowser Client="offline", DeviceId="device", Token="test"`}}
}

// playAnswer is what a play answer lists: the provider subtitles by language
// and the language of the selected one.
type playAnswer struct {
	play     string
	external map[string]string // language to the text's address
	selected string
	number   map[string]int // language to the track's number
}

func readPlayAnswer(t *testing.T, body string) playAnswer {
	t.Helper()
	sources := readSources(t, body)
	if len(sources) != 1 {
		t.Fatalf("play answer with %d sources: %s", len(sources), body)
	}
	return sources[0]
}

// readSources reads every copy a play answer or a title's page lists.
func readSources(t *testing.T, body string) []playAnswer {
	t.Helper()
	var doc struct {
		PlaySessionId string
		MediaSources  []struct {
			DefaultSubtitleStreamIndex *int
			MediaStreams               []struct {
				Index                       int
				Type, Language, DeliveryUrl string
				IsExternal                  bool
			}
		}
	}
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatalf("play answer: %v %s", err, body)
	}
	var sources []playAnswer
	for _, src := range doc.MediaSources {
		out := playAnswer{play: doc.PlaySessionId, external: map[string]string{}, number: map[string]int{}}
		for _, st := range src.MediaStreams {
			if st.Type != "Subtitle" {
				continue
			}
			language := st.Language
			if len(language) > 2 {
				language = map[string]string{"dut": "nl", "nld": "nl", "ger": "de", "deu": "de", "pol": "pl", "eng": "en", "spa": "es"}[language]
			}
			if out.number[language] = st.Index; st.IsExternal {
				out.external[language] = st.DeliveryUrl
			}
			if src.DefaultSubtitleStreamIndex != nil && *src.DefaultSubtitleStreamIndex == st.Index {
				out.selected = language
			}
		}
		sources = append(sources, out)
	}
	return sources
}

func (c mountedClient) play(item core.RatingKey, body string) playAnswer {
	c.t.Helper()
	return readPlayAnswer(c.t, c.call(http.MethodPost, "/Items/"+ids.RatingKeyGUID(item)+"/PlaybackInfo", body))
}

// embeddedSubtitle is the number of the file's own subtitle track, read from a
// play that looks nothing up.
func (c mountedClient) embeddedSubtitle(a *App, viewer *core.Viewer, item core.RatingKey) int {
	c.t.Helper()
	wantSubtitles(c.t, a, viewer, "en")
	var doc struct {
		PlaySessionId string
		MediaSources  []struct {
			MediaStreams []struct {
				Index      int
				Type       string
				IsExternal bool
			}
		}
	}
	body := c.call(http.MethodPost, "/Items/"+ids.RatingKeyGUID(item)+"/PlaybackInfo", `{"IsPlayback":true}`)
	if err := json.Unmarshal([]byte(body), &doc); err != nil || len(doc.MediaSources) != 1 {
		c.t.Fatalf("sources: %v %s", err, body)
	}
	if err := a.frontends.broker.Stop(c.ctx, frontend.SessionAccess{Viewer: viewer, Device: core.Device{ID: "device"}, Protocol: "jellyfin"}, doc.PlaySessionId); err != nil {
		c.t.Fatal(err)
	}
	for _, st := range doc.MediaSources[0].MediaStreams {
		if st.Type == "Subtitle" && !st.IsExternal {
			return st.Index
		}
	}
	c.t.Fatalf("the file has no subtitle: %s", body)
	return -1
}

// heldBack is something the play answer may not wait for: a provider's search or
// the read of the opened file. It stays held until the answer has left. A
// search that gives up while it is still held was waited for.
type heldBack struct {
	release func()
	gone    chan struct{}
	givenUp atomic.Bool
}

func newHeldBack() *heldBack {
	h := &heldBack{gone: make(chan struct{})}
	h.release = sync.OnceFunc(func() { close(h.gone) })
	return h
}

func (h *heldBack) wait(ctx context.Context) error {
	select {
	case <-h.gone:
		return nil
	case <-ctx.Done():
		h.givenUp.Store(true)
		return ctx.Err()
	}
}

func wantSubtitles(t *testing.T, a *App, viewer *core.Viewer, languages ...string) {
	t.Helper()
	rules := trackprefs.Default()
	rules.SubtitleMode, rules.SubtitleLanguages, rules.AudioLanguages = "always", languages, []string{"en"}
	if err := a.trackprefs.PutRules(t.Context(), viewer.ID, rules); err != nil {
		t.Fatal(err)
	}
}

// The play answer leaves when the look-up of the viewer's first language is
// done, and at once when there is nothing to look up for it. Nothing else may
// hold it: not another language, not the read of the opened file, not a look-up
// beside a choice made by hand. Each case holds back what the answer may not
// wait for until the answer is there. An answer that waits all the same leaves
// only when the held search has given up or, as the app has no limit of its
// own, as a timeout in the log.
func TestPlayAnswerLeavesAtTheSameMoment(t *testing.T) {
	for _, tc := range []struct {
		name      string
		languages []string
		held      []string // the languages whose search is held back
		napiOnly  bool     // NapiProjekt is the only provider, and the file's read is held back
		manual    bool     // the viewer picked a track by hand on an earlier play
		named     bool     // the play request names its track
		selected  string   // the file's own subtitle is English
	}{
		{name: "first language in the file", languages: []string{"en", "de"}, held: []string{"de"}, selected: "en"},
		{name: "first language found at once", languages: []string{"nl", "de"}, held: []string{"de"}, selected: "nl"},
		{name: "NapiProjekt the only provider", languages: []string{"pl"}, napiOnly: true, selected: "en"},
		{name: "after a manual choice", languages: []string{"nl", "de"}, held: []string{"nl", "de"}, manual: true, selected: "en"},
		{name: "with a named track", languages: []string{"nl", "de"}, held: []string{"nl", "de"}, named: true, selected: "en"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			held, log := newHeldBack(), &syncLog{}
			defer held.release()
			fixture := automaticSubtitleFixture{log: log, hashable: tc.napiOnly, onRead: held.wait, onSearchLanguage: func(ctx context.Context, language string) {
				for _, slow := range tc.held {
					if language == slow {
						_ = held.wait(ctx)
					}
				}
			}}
			fixture.mounted = func(ctx context.Context, a *App, viewer *core.Viewer, item core.RatingKey, _ func() (int32, int32)) {
				if tc.napiOnly {
					napi := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						_, _ = io.WriteString(w, "1\n00:00:00,000 --> 00:00:01,000\nAutomatyczne napisy\n")
					}))
					defer napi.Close()
					a.subtitles = subtitles.New(subtitles.Options{NapiProjekt: config.NapiProjekt{Enabled: true}, NapiProjektURL: napi.URL,
						Providers: []config.SubtitleProvider{{Kind: config.SubtitleProviderNapiProjekt, Enabled: true}},
						CacheDir:  filepath.Join(a.opts.DataDir, "subtitles"), Logger: slog.New(slog.NewTextHandler(log, nil))})
				}
				c := newUnhurriedClient(ctx, t, a, viewer)
				body := `{"IsPlayback":true}`
				if tc.named {
					body = fmt.Sprintf(`{"IsPlayback":true,"SubtitleStreamIndex":%d}`, c.embeddedSubtitle(a, viewer, item))
				}
				wantSubtitles(t, a, viewer, tc.languages...)
				if tc.manual {
					if err := sessions.NewSubtitleIntents(a.db).Record(ctx, viewer.ID, item, true); err != nil {
						t.Fatal(err)
					}
				}
				answer := c.play(item, body)
				// Only now may the held search or read go on.
				waited := held.givenUp.Load() || strings.Contains(log.String(), "outcome=timeout")
				held.release()
				if waited {
					t.Errorf("the answer waited for what was held back\n%s", subtitleLines(log))
				}
				if answer.selected != tc.selected {
					t.Errorf("selected %q, want %q: %+v", answer.selected, tc.selected, answer)
				}
				for _, language := range tc.held {
					if _, listed := answer.external[language]; listed {
						t.Errorf("%s is listed, but its search was held back: %+v", language, answer)
					}
				}
				if err := a.frontends.broker.Stop(ctx, frontend.SessionAccess{Viewer: viewer, Device: core.Device{ID: "device"}, Protocol: "jellyfin"}, answer.play); err != nil {
					t.Error(err)
				}
			}
			automaticSubtitleBrokerFlow(t, "jellyfin", fixture)
		})
	}
}
