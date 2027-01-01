package app

import (
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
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

// A viewer wants Dutch, then German. Opening the page keeps an offer for both.
// A Jellyfin app reads its tracks once, when a play starts, so nobody opens an
// offer attached later: the German file has to be fetched during the first play
// and both must be listed when the next one starts.
func TestSecondLanguageSubtitleIsListedOnTheNextPlay(t *testing.T) {
	for _, protocol := range []core.Protocol{"jellyfin", "emby"} {
		t.Run(string(protocol), func(t *testing.T) {
			log := &syncLog{}
			automaticSubtitleBrokerFlow(t, protocol, automaticSubtitleFixture{log: log, mounted: func(ctx context.Context, a *App, viewer *core.Viewer, item core.RatingKey, stopProvider func() (int32, int32)) {
				rules := trackprefs.Default()
				rules.SubtitleMode, rules.SubtitleLanguages, rules.AudioLanguages = "always", []string{"nl", "de"}, []string{"en"}
				c := newMountedClient(ctx, t, a, viewer, protocol, "Test Player")
				access := frontend.SessionAccess{Viewer: viewer, Device: core.Device{ID: "device"}, Protocol: protocol}
				stored := func(lang string) bool {
					files, err := a.subtitles.CachedSubtitles()
					if err != nil {
						t.Fatal(err)
					}
					return slices.ContainsFunc(files, func(file subtitles.CachedSubtitle) bool { return file.Language == lang })
				}
				play := func(want string) {
					t.Helper()
					c.call(http.MethodGet, "/Items/"+ids.RatingKeyGUID(item), "")
					p := startPlay(c, item, "nl")
					p.wantText("Automatische ondertiteling")
					report := func(state string) {
						t.Helper()
						if err := a.frontends.broker.Report(ctx, access, p.play, frontend.Timeline{State: state, Position: time.Second, Duration: time.Minute}); err != nil {
							t.Fatal(err)
						}
					}
					for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
						report("playing")
						if want != "" && stored(want) {
							break
						}
					}
					report("stopped")
				}
				// An earlier evening: only Dutch was wanted, so only Dutch is stored.
				play("nl")
				if !stored("nl") {
					t.Fatal("the Dutch subtitle was not stored")
				}
				if err := a.trackprefs.PutRules(ctx, viewer.ID, rules); err != nil {
					t.Fatal(err)
				}
				play("de")
				if !stored("de") {
					t.Errorf("the German subtitle was offered but never fetched\n%s", subtitleLines(log))
				}
				searches, downloads := stopProvider()
				if p := startPlay(c, item, "nl"); p.text == "" || !p.selected {
					t.Errorf("Dutch is not listed and selected on the next play: %+v", p)
				}
				if p := startPlay(c, item, "de"); p.text == "" || p.selected {
					t.Errorf("German is not listed beside Dutch on the next play: %+v", p)
				} else if text := c.call(http.MethodGet, p.text, ""); !strings.Contains(text, "Automatische ondertiteling") {
					t.Errorf("German text: %q", text)
				}
				if s, d := stopProvider(); d != 2 || d != downloads || s != searches {
					t.Errorf("searches %d to %d, downloads %d to %d", searches, s, downloads, d)
				}
			}})
		})
	}
}

// On the first play ever, also without opening the page before it, the answer
// lists every wanted language. The first one is selected, unless the file has
// it: then nothing is, and the other language is still there to pick.
func TestFirstPlayListsEveryWantedLanguage(t *testing.T) {
	for _, tc := range []struct {
		name          string
		first         string
		page, matched bool
		together      bool
	}{
		{"both from the provider", "nl", false, true, false},
		{"both offered on the page", "nl", true, true, false},
		{"first language in the file", "en", false, false, false},
		// The provider answers no search before it has both.
		{"searched together", "nl", false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log, searching := &syncLog{}, make(chan struct{}, 16)
			automaticSubtitleBrokerFlow(t, "jellyfin", automaticSubtitleFixture{log: log, onSearchLanguage: func(ctx context.Context, _ string) {
				if searching <- struct{}{}; tc.together {
					for len(searching) < 2 && ctx.Err() == nil {
						time.Sleep(time.Millisecond)
					}
				}
			}, mounted: func(ctx context.Context, a *App, viewer *core.Viewer, item core.RatingKey, stopProvider func() (int32, int32)) {
				rules := trackprefs.Default()
				rules.SubtitleMode, rules.SubtitleLanguages, rules.AudioLanguages = "always", []string{tc.first, "de"}, []string{"en"}
				if err := a.trackprefs.PutRules(ctx, viewer.ID, rules); err != nil {
					t.Fatal(err)
				}
				c := newMountedClient(ctx, t, a, viewer, "jellyfin", "Test Player")
				if tc.page {
					c.call(http.MethodGet, "/Items/"+ids.RatingKeyGUID(item), "")
				}
				body := c.call(http.MethodPost, "/Items/"+ids.RatingKeyGUID(item)+"/PlaybackInfo", `{"IsPlayback":true}`)
				var doc struct {
					MediaSources []struct {
						DefaultSubtitleStreamIndex *int
						MediaStreams               []struct {
							Index                       int
							Type, Language, DeliveryUrl string
							IsDefault                   bool
						}
					}
				}
				if err := json.Unmarshal([]byte(body), &doc); err != nil || len(doc.MediaSources) == 0 {
					t.Fatalf("%v %s", err, body)
				}
				src, found := doc.MediaSources[0], map[string]int{}
				for _, st := range src.MediaStreams {
					if st.Type != "Subtitle" {
						continue
					}
					found[st.Language[:2]]++
					selected := src.DefaultSubtitleStreamIndex != nil && *src.DefaultSubtitleStreamIndex == st.Index
					if strings.HasPrefix(st.Language, "de") {
						if selected || st.IsDefault {
							t.Errorf("German took the first language's place: %s", body)
						}
						if text := c.call(http.MethodGet, st.DeliveryUrl, ""); !strings.Contains(text, "Automatische ondertiteling") {
							t.Errorf("German text: %q", text)
						}
					} else if strings.HasPrefix(st.Language, "nl") && !selected {
						t.Errorf("Dutch is not selected: %s", body)
					}
				}
				if found["de"] != 1 || found[tc.first] != 1 {
					t.Fatalf("tracks %v in %s\n%s", found, body, subtitleLines(log))
				}
				want := int32(1)
				if tc.matched {
					want = 2
				}
				if _, d := stopProvider(); d > want {
					t.Errorf("%d downloads, want at most %d", d, want)
				}
				// The first play stored it: the next one needs no provider.
				if p := startPlay(c, item, "de"); p.text == "" || p.selected {
					t.Errorf("German is not listed without the provider: %+v", p)
				}
			}})
		})
	}
}

// The answer leaves with the languages that are found at its deadline, whichever
// of them is slow.
func TestPlayAnswerDoesNotWaitForTheSlowLanguage(t *testing.T) {
	for _, slow := range []string{"nl", "de"} {
		t.Run(slow+" is slow", func(t *testing.T) {
			ready := map[string]string{"nl": "de", "de": "nl"}[slow]
			log, answered := &syncLog{}, make(chan struct{})
			answer := sync.OnceFunc(func() { close(answered) })
			defer answer()
			// The slow search ends only after the answer, which waits its whole
			// limit: long enough for the other language on a busy machine.
			automaticSubtitleBrokerFlow(t, "jellyfin", automaticSubtitleFixture{log: log, answerLimit: 8 * time.Second, onSearchLanguage: func(ctx context.Context, language string) {
				if language == slow {
					select {
					case <-answered:
					case <-ctx.Done():
					}
				}
			},
				mounted: func(ctx context.Context, a *App, viewer *core.Viewer, item core.RatingKey, _ func() (int32, int32)) {
					rules := trackprefs.Default()
					rules.SubtitleMode, rules.SubtitleLanguages, rules.AudioLanguages = "always", []string{"nl", "de"}, []string{"en"}
					if err := a.trackprefs.PutRules(ctx, viewer.ID, rules); err != nil {
						t.Fatal(err)
					}
					c := newMountedClient(ctx, t, a, viewer, "jellyfin", "Test Player")
					p := startPlay(c, item, ready)
					answer()
					if p.text == "" || p.selected != (ready == "nl") {
						t.Fatalf("%s: %+v\n%s", ready, p, subtitleLines(log))
					}
					if text := c.call(http.MethodGet, p.text, ""); !strings.Contains(text, "Automatische ondertiteling") {
						t.Errorf("text %q", text)
					}
					if !strings.Contains(log.String(), "language="+slow+" reason=search_still_running") {
						t.Errorf("nothing says why %s is missing\n%s", slow, subtitleLines(log))
					}
				}})
		})
	}
}

// NapiProjekt reads the opened file, so its subtitle in a second language can be
// found at the start only, and is listed in that answer.
func TestFirstPlayListsNapiProjektBesideTheFirstLanguage(t *testing.T) {
	napi := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "1\n00:00:00,000 --> 00:00:01,000\nAutomatyczne napisy\n")
	}))
	defer napi.Close()
	automaticSubtitleBrokerFlow(t, "jellyfin", automaticSubtitleFixture{hashable: true, mounted: func(ctx context.Context, a *App, viewer *core.Viewer, item core.RatingKey, _ func() (int32, int32)) {
		a.subtitles = subtitles.New(subtitles.Options{NapiProjekt: config.NapiProjekt{Enabled: true}, NapiProjektURL: napi.URL,
			Providers: []config.SubtitleProvider{{Kind: config.SubtitleProviderNapiProjekt, Enabled: true}},
			CacheDir:  filepath.Join(a.opts.DataDir, "subtitles"), Logger: slog.New(slog.DiscardHandler)})
		rules := trackprefs.Default()
		rules.SubtitleMode, rules.SubtitleLanguages, rules.AudioLanguages = "always", []string{"en", "pl"}, []string{"en"}
		if err := a.trackprefs.PutRules(ctx, viewer.ID, rules); err != nil {
			t.Fatal(err)
		}
		c := newMountedClient(ctx, t, a, viewer, "jellyfin", "Test Player")
		p := startPlay(c, item, "pl")
		if p.text == "" || p.selected {
			t.Fatalf("Polish is not listed beside English: %+v", p)
		}
		if text := c.call(http.MethodGet, p.text, ""); !strings.Contains(text, "Automatyczne napisy") {
			t.Fatalf("text %q", text)
		}
	}})
}

// A Polish offer is ready and the opened file reads slowly. The answer leaves
// with the offer after a short grace, long before its limit. NapiProjekt's match
// is still completed, and the next play lists it without another read.
func TestReadyOfferDoesNotWaitForASlowFile(t *testing.T) {
	for _, languages := range [][]string{{"pl"}, {"en", "pl"}} {
		t.Run(strings.Join(languages, ","), func(t *testing.T) {
			var provider *httptest.Server
			provider = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/subtitles":
					_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"attributes": map[string]any{
						"language": "pl", "release": "Automatic Fixture.2000.720p.WEB-DL.H264.AAC", "files": []any{map[string]any{"file_id": 7, "file_name": "a.srt"}},
					}}}})
				case "/download":
					_ = json.NewEncoder(w).Encode(map[string]any{"link": provider.URL + "/file", "remaining": 9})
				case "/file":
					_, _ = io.WriteString(w, "1\n00:00:00,000 --> 00:00:01,000\nZ oferty\n")
				default:
					_, _ = io.WriteString(w, "1\n00:00:00,000 --> 00:00:01,000\nZ pliku\n")
				}
			}))
			defer provider.Close()
			const limit = time.Minute
			var reads, cut atomic.Int32
			readable := make(chan struct{})
			release := sync.OnceFunc(func() { close(readable) })
			defer release()
			automaticSubtitleBrokerFlow(t, "jellyfin", automaticSubtitleFixture{hashable: true, answerLimit: limit, onRead: func(ctx context.Context) error {
				reads.Add(1)
				select {
				case <-readable:
					return nil
				case <-ctx.Done():
					cut.Add(1)
					return ctx.Err()
				}
			}, mounted: func(ctx context.Context, a *App, viewer *core.Viewer, item core.RatingKey, _ func() (int32, int32)) {
				log := &syncLog{}
				a.subtitles = subtitles.New(subtitles.Options{Config: config.OpenSubtitles{Enabled: true, APIKey: "k"}, BaseURL: provider.URL,
					NapiProjekt: config.NapiProjekt{Enabled: true}, NapiProjektURL: provider.URL,
					CacheDir: filepath.Join(a.opts.DataDir, "subtitles"), Logger: slog.New(slog.NewTextHandler(log, nil))})
				rules := trackprefs.Default()
				rules.SubtitleMode, rules.SubtitleLanguages, rules.AudioLanguages = "always", languages, []string{"en"}
				if err := a.trackprefs.PutRules(ctx, viewer.ID, rules); err != nil {
					t.Fatal(err)
				}
				c := newMountedClient(ctx, t, a, viewer, "jellyfin", "Test Player")
				started := time.Now()
				p := startPlay(c, item, "pl")
				// An answer that waits for the file leaves only once the read ends.
				if took := time.Since(started); took > limit/2 || cut.Load() != 0 {
					t.Errorf("the ready offer waited %s for the file", took)
				}
				if p.text == "" || p.selected != (languages[0] == "pl") {
					t.Fatalf("Polish: %+v\n%s", p, log.String())
				}
				if text := c.call(http.MethodGet, p.text, ""); !strings.Contains(text, "Z oferty") {
					t.Errorf("text %q", text)
				}
				release()
				// The match is logged first and stored after that. The next play needs it stored.
				for deadline := time.Now().Add(limit / 2); !storedSelection(filepath.Join(a.opts.DataDir, "subtitles", "index"), "NapiProjekt") && time.Now().Before(deadline); {
					time.Sleep(10 * time.Millisecond)
				}
				c.call(http.MethodPost, "/Sessions/Playing/Stopped", `{"ItemId":"`+ids.RatingKeyGUID(item)+`","PlaySessionId":"`+p.play+`","PositionTicks":10000000}`)
				p = startPlay(c, item, "pl")
				if text := c.call(http.MethodGet, p.text, ""); !strings.Contains(text, "Z pliku") {
					t.Errorf("the next play has %q\n%s", text, log.String())
				}
				if n := reads.Load(); n != 1 {
					t.Errorf("read the file's start %d times", n)
				}
			}})
		})
	}
}

// storedSelection reports whether an index file below dir names the provider.
func storedSelection(dir, provider string) bool {
	found := false
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || found {
			return nil
		}
		raw, _ := os.ReadFile(path)
		found = json.Valid(raw) && strings.Contains(string(raw), `"`+provider+`"`)
		return nil
	})
	return found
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
