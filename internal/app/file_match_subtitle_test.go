package app

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/subtitles"
)

// slowStartBroker reaches the play answer's wait only at the test's signal, as
// a stream does that takes its time to start.
type slowStartBroker struct {
	unhurriedBroker
	started <-chan struct{}
}

func (b slowStartBroker) PreferredSubtitleAtStart(ctx context.Context, a frontend.SessionAccess, id, revision string) (core.StreamInfo, bool) {
	select {
	case <-b.started:
	case <-ctx.Done():
	}
	return b.unhurriedBroker.PreferredSubtitleAtStart(ctx, a, id, revision)
}

// polishProviders answers as OpenSubtitles with one Polish offer, and as
// NapiProjekt with the opened file's own subtitle.
func polishProviders(t *testing.T) *httptest.Server {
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
	t.Cleanup(provider.Close)
	return provider
}

// NapiProjekt matches the opened file, so the search at the start cannot offer
// its subtitle. It is asked beside the play and takes none of the answer's
// time. Its subtitle is in the first answer when it arrives while the stream is
// still starting. When the answer leaves first, the next play lists it, without
// another read of the file.
func TestFileSubtitleTakesNoneOfTheAnswersTime(t *testing.T) {
	for _, tc := range []struct {
		name        string
		beforeStart bool // the file's subtitle is there before the stream has started
	}{
		{"found while the stream starts", true},
		{"found after the answer", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The file's read goes on after the answer or, where its subtitle is
			// to be there before the stream has started, once the search is done
			// and the worker waits for the answer with what it has.
			held, searched, matched := newHeldBack(), newHeldBack(), newHeldBack()
			defer held.release()
			defer searched.release()
			log := signalLog{&syncLog{}, []logSignal{
				{[]string{"startup subtitle early work finished", "outcome=answer_pending"}, searched.release},
				{[]string{"automatic subtitle matched by file"}, matched.release},
			}}
			var reads atomic.Int32
			fixture := automaticSubtitleFixture{hashable: true, log: log, onRead: func(ctx context.Context) error {
				if reads.Add(1); tc.beforeStart {
					return searched.wait(ctx)
				}
				return held.wait(ctx)
			}}
			fixture.mounted = func(ctx context.Context, a *App, viewer *core.Viewer, item core.RatingKey, _ func() (int32, int32)) {
				provider := polishProviders(t)
				a.subtitles = subtitles.New(subtitles.Options{NapiProjekt: config.NapiProjekt{Enabled: true}, NapiProjektURL: provider.URL,
					Providers: []config.SubtitleProvider{{Kind: config.SubtitleProviderNapiProjekt, Enabled: true}},
					CacheDir:  filepath.Join(a.opts.DataDir, "subtitles"), Logger: slog.New(slog.NewTextHandler(log, nil))})
				wantSubtitles(t, a, viewer, "pl")
				started := make(chan struct{})
				if tc.beforeStart {
					started = matched.gone
				} else {
					close(started)
				}
				v := &subtitleViewer{t: t, ctx: ctx, a: a, viewer: viewer, item: item, page: newMountedClient(ctx, t, a, viewer, "jellyfin", "Test Player"),
					app: newUnhurriedClient(ctx, t, a, viewer, func(b unhurriedBroker) frontend.Sessions { return slowStartBroker{b, started} })}
				play := v.app.play(item, `{"IsPlayback":true}`)
				held.release()
				if strings.Contains(log.String(), "outcome=timeout") {
					t.Errorf("the answer waited for the file\n%s", subtitleLines(log.syncLog))
				}
				if tc.beforeStart {
					if play.selected != "pl" {
						t.Errorf("selected %q, want Polish: %+v\n%s", play.selected, play, subtitleLines(log.syncLog))
					}
					v.wantText(play, "pl", "Z pliku")
				} else if _, ok := play.external["pl"]; ok {
					t.Errorf("Polish is listed, but the file's read was held back: %+v", play)
				}
				if err := matched.wait(ctx); err != nil {
					t.Fatalf("the file's subtitle was never stored\n%s", subtitleLines(log.syncLog))
				}
				v.report(play, "stopped")
				next := v.page.play(item, `{"IsPlayback":true}`)
				if next.selected != "pl" {
					t.Errorf("the next play selected %q: %+v", next.selected, next)
				}
				if text := v.page.call(http.MethodGet, next.external["pl"], ""); !strings.Contains(text, "Z pliku") {
					t.Errorf("the next play has %q", text)
				}
				if n := reads.Load(); n != 1 {
					t.Errorf("read the file's start %d times", n)
				}
			}
			automaticSubtitleBrokerFlow(t, "jellyfin", fixture)
		})
	}
}

// A search has a Polish offer, and NapiProjekt has the opened file's own
// subtitle. The answer never waits for the file. When both are there as it
// leaves, the owner's order of the providers decides which one it lists, and
// the same order decides which one the next play has.
func TestOwnerOrderDecidesBetweenTheFilesSubtitleAndAnOffer(t *testing.T) {
	napiFirst := []config.SubtitleProvider{{Kind: config.SubtitleProviderNapiProjekt, Enabled: true}, {Kind: config.SubtitleProviderOpenSubtitles, Enabled: true}}
	offerFirst := []config.SubtitleProvider{{Kind: config.SubtitleProviderOpenSubtitles, Enabled: true}, {Kind: config.SubtitleProviderNapiProjekt, Enabled: true}}
	for _, tc := range []struct {
		name        string
		providers   []config.SubtitleProvider
		beforeStart bool
		first, next string
	}{
		{"NapiProjekt first, both there", napiFirst, true, "Z pliku", "Z pliku"},
		{"NapiProjekt last, both there", offerFirst, true, "Z oferty", "Z oferty"},
		{"NapiProjekt first, the file is late", napiFirst, false, "Z oferty", "Z pliku"},
		{"NapiProjekt last, the file is late", offerFirst, false, "Z oferty", "Z oferty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The file's read goes on after the answer or, where its subtitle is
			// to be there before the stream has started, once the search is done
			// and the worker waits for the answer with what it has.
			held, searched, matched := newHeldBack(), newHeldBack(), newHeldBack()
			defer held.release()
			defer searched.release()
			log := signalLog{&syncLog{}, []logSignal{
				{[]string{"startup subtitle early work finished", "outcome=answer_pending"}, searched.release},
				{[]string{"automatic subtitle matched by file"}, matched.release},
			}}
			var reads atomic.Int32
			fixture := automaticSubtitleFixture{hashable: true, log: log, onRead: func(ctx context.Context) error {
				if reads.Add(1); tc.beforeStart {
					return searched.wait(ctx)
				}
				return held.wait(ctx)
			}}
			fixture.mounted = func(ctx context.Context, a *App, viewer *core.Viewer, item core.RatingKey, _ func() (int32, int32)) {
				provider := polishProviders(t)
				a.subtitles = subtitles.New(subtitles.Options{Config: config.OpenSubtitles{Enabled: true, APIKey: "k", AutomaticPreferred: true}, BaseURL: provider.URL,
					NapiProjekt: config.NapiProjekt{Enabled: true}, NapiProjektURL: provider.URL, Providers: tc.providers,
					CacheDir: filepath.Join(a.opts.DataDir, "subtitles"), Logger: slog.New(slog.NewTextHandler(log, nil))})
				wantSubtitles(t, a, viewer, "pl")
				started := make(chan struct{})
				if tc.beforeStart {
					started = matched.gone
				} else {
					close(started)
				}
				v := &subtitleViewer{t: t, ctx: ctx, a: a, viewer: viewer, item: item, page: newMountedClient(ctx, t, a, viewer, "jellyfin", "Test Player"),
					app: newUnhurriedClient(ctx, t, a, viewer, func(b unhurriedBroker) frontend.Sessions { return slowStartBroker{b, started} })}
				play := v.app.play(item, `{"IsPlayback":true}`)
				held.release()
				if strings.Contains(log.String(), "outcome=timeout") {
					t.Errorf("the answer waited for the file\n%s", subtitleLines(log.syncLog))
				}
				if play.selected != "pl" {
					t.Errorf("selected %q, want Polish: %+v\n%s", play.selected, play, subtitleLines(log.syncLog))
				}
				v.wantText(play, "pl", tc.first)
				if err := matched.wait(ctx); err != nil {
					t.Fatalf("the file's subtitle was never stored\n%s", subtitleLines(log.syncLog))
				}
				if tc.first == "Z oferty" {
					v.watch(play, "pl") // until the offer's file is stored as well
				} else {
					v.report(play, "stopped")
				}
				next := v.page.play(item, `{"IsPlayback":true}`)
				if next.selected != "pl" {
					t.Errorf("the next play selected %q: %+v", next.selected, next)
				}
				if text := v.page.call(http.MethodGet, next.external["pl"], ""); !strings.Contains(text, tc.next) {
					t.Errorf("the next play has %q, want %q\n%s", text, tc.next, subtitleLines(log.syncLog))
				}
				if n := reads.Load(); n != 1 {
					t.Errorf("read the file's start %d times", n)
				}
			}
			automaticSubtitleBrokerFlow(t, "jellyfin", fixture)
		})
	}
}
