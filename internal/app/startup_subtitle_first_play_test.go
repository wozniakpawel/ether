package app

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/langtag"
	"github.com/braedonsaunders/ether/internal/subtitles"
	"github.com/braedonsaunders/ether/internal/trackprefs"
)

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

type startedPlay struct {
	c        mountedClient
	play     string
	text     string // the wanted subtitle's URL, "" when not listed
	selected bool
}

func startPlay(c mountedClient, item core.RatingKey, language string) startedPlay {
	c.t.Helper()
	p := startedPlay{c: c}
	body := c.call(http.MethodPost, "/Items/"+ids.RatingKeyGUID(item)+"/PlaybackInfo", `{"IsPlayback":true}`)
	var doc struct {
		PlaySessionId string
		MediaSources  []struct {
			DefaultSubtitleStreamIndex *int
			MediaStreams               []struct {
				Index                       int
				Type, Language, DeliveryUrl string
			}
		}
	}
	if err := json.Unmarshal([]byte(body), &doc); err != nil || len(doc.MediaSources) == 0 {
		c.t.Fatalf("PlaybackInfo: %v %s", err, body)
	}
	src := doc.MediaSources[0]
	p.play = doc.PlaySessionId
	for _, st := range src.MediaStreams {
		if st.Type == "Subtitle" && langtag.Normalize(st.Language) == language {
			p.text = st.DeliveryUrl
			p.selected = src.DefaultSubtitleStreamIndex != nil && *src.DefaultSubtitleStreamIndex == st.Index
		}
	}
	return p
}

func (p startedPlay) wantText(cue string) {
	p.c.t.Helper()
	if p.text == "" || !p.selected {
		p.c.t.Fatalf("subtitle not listed and selected: %+v", p)
	}
	if text := p.c.call(http.MethodGet, p.text, ""); !strings.Contains(text, cue) {
		p.c.t.Fatalf("subtitle text: %q", text)
	}
}

// A search that outlasts the play answer still saves its subtitle, so a later
// play has it after a restart and without the provider.
func TestSubtitleFoundAfterPlayAnswerIsSaved(t *testing.T) {
	for _, protocol := range []core.Protocol{"jellyfin", "emby"} {
		t.Run(string(protocol), func(t *testing.T) {
			answered := make(chan struct{})
			answer := sync.OnceFunc(func() { close(answered) })
			defer answer()
			automaticSubtitleBrokerFlow(t, protocol, automaticSubtitleFixture{onSearch: func() { <-answered }, mounted: func(ctx context.Context, a *App, viewer *core.Viewer, item core.RatingKey, stopProvider func() (int32, int32)) {
				c := newMountedClient(ctx, t, a, viewer, protocol, "Test Player")
				first := startPlay(c, item, "nl")
				if first.text != "" {
					t.Fatal("listed before the provider answered")
				}
				access := frontend.SessionAccess{Viewer: viewer, Device: core.Device{ID: "device"}, Protocol: protocol}
				report := func(state string) {
					t.Helper()
					if err := a.frontends.broker.Report(ctx, access, first.play, frontend.Timeline{State: state, Position: time.Second, Duration: time.Minute}); err != nil {
						t.Fatal(err)
					}
				}
				report("playing")
				answer()
				for !a.subtitles.HasTitleSelections(item) && ctx.Err() == nil {
					time.Sleep(50 * time.Millisecond)
					report("playing")
				}
				report("stopped")
				searches, downloads := stopProvider()
				startPlay(c, item, "nl").wantText("Automatische ondertiteling")
				if s, d := stopProvider(); s != searches || d != downloads || d != 1 {
					t.Fatalf("searches %d to %d, downloads %d to %d", searches, s, downloads, d)
				}
			}})
		})
	}
}

// NapiProjekt matches the opened file and answers with the subtitle itself, so
// a detail page cannot offer it. The first play has it all the same.
func TestNapiProjektSubtitleOnFirstPlay(t *testing.T) {
	var asked atomic.Int32
	napi := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		_, _ = io.WriteString(w, "1\n00:00:00,000 --> 00:00:01,000\nAutomatyczne napisy\n")
	}))
	defer napi.Close()
	automaticSubtitleBrokerFlow(t, "jellyfin", automaticSubtitleFixture{hashable: true, mounted: func(ctx context.Context, a *App, viewer *core.Viewer, item core.RatingKey, _ func() (int32, int32)) {
		// The mounted routes read files from the app's own folder.
		a.subtitles = subtitles.New(subtitles.Options{NapiProjekt: config.NapiProjekt{Enabled: true}, NapiProjektURL: napi.URL,
			Providers: []config.SubtitleProvider{{Kind: config.SubtitleProviderNapiProjekt, Enabled: true}},
			CacheDir:  filepath.Join(a.opts.DataDir, "subtitles"), Logger: slog.New(slog.DiscardHandler)})
		rules := trackprefs.Default()
		rules.SubtitleMode, rules.SubtitleLanguages, rules.AudioLanguages = "always", []string{"pl"}, []string{"en"}
		if err := a.trackprefs.PutRules(ctx, viewer.ID, rules); err != nil {
			t.Fatal(err)
		}
		c := newMountedClient(ctx, t, a, viewer, "jellyfin", "Test Player")
		c.call(http.MethodGet, "/Items/"+ids.RatingKeyGUID(item), "")
		if n := asked.Load(); n != 0 {
			t.Fatalf("the detail page asked NapiProjekt %d times", n)
		}
		startPlay(c, item, "pl").wantText("Automatyczne napisy")
		if n := asked.Load(); n != 1 {
			t.Fatalf("asked NapiProjekt %d times", n)
		}
	}})
}
