package subtitles

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/text/encoding/charmap"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/trackprefs"
)

const (
	automaticEnglishFile = 11
	automaticPolishFile  = 22
	automaticLinkSecret  = "link-secret"
)

// automaticDownload plays a title for a viewer who reads English and Polish.
// OpenSubtitles has a plain English file; polish answers for the Polish one.
// more adds providers.
type automaticDownload struct {
	links    atomic.Int64
	attached map[string]string // language -> stored SubRip
	log      strings.Builder
	budget   *AutomaticBudget
	err      error
	later    time.Duration // how long after the first play play runs
	play     func(context.Context) error
}

func runAutomaticDownload(t *testing.T, fps float64, polish http.HandlerFunc, more ...PluginProvider) *automaticDownload {
	t.Helper()
	out := &automaticDownload{attached: map[string]string{}, budget: NewAutomaticBudget(store.OpenTest(t))}
	p := automaticFixture()
	p.Languages = []string{"en", "pl"}
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	mux.HandleFunc("/subtitles", func(w http.ResponseWriter, r *http.Request) {
		lang, id := r.URL.Query().Get("languages"), automaticEnglishFile
		if lang == "pl" {
			id = automaticPolishFile
		}
		entry := func(release string, id int) map[string]any {
			return map[string]any{"attributes": map[string]any{
				"language": lang, "release": release, "fps": fps,
				"files": []any{map[string]any{"file_id": id, "file_name": "subtitle.srt"}},
			}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{entry(p.Release, id), entry("Show.S01E02.WEB.Other", id+100)}})
	})
	mux.HandleFunc("/download", func(w http.ResponseWriter, r *http.Request) {
		out.links.Add(1)
		var body struct {
			FileID int `json:"file_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		link := srv.URL + "/file/en"
		if body.FileID == automaticPolishFile {
			link = srv.URL + "/file/" + automaticLinkSecret
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"link": link, "remaining": 5})
	})
	mux.HandleFunc("/file/en", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "1\n00:00:01,000 --> 00:00:02,000\nHello\n\n")
	})
	mux.HandleFunc("/file/"+automaticLinkSecret, polish)
	svc := New(Options{
		Config: config.OpenSubtitles{Enabled: true, APIKey: "k"}, CacheDir: t.TempDir(), BaseURL: srv.URL,
		Logger: slog.New(slog.NewTextHandler(&out.log, nil)),
		Now:    func() time.Time { return time.Now().Add(out.later) },
	})
	for _, provider := range more {
		svc.RegisterPluginProvider(provider)
	}
	target := AutomaticTarget{
		Current: func(context.Context) (AutomaticPlayback, error) { return p, nil },
		Attach: func(_ context.Context, _ AutomaticPlayback, st core.StreamInfo) error {
			r, _, err := svc.OpenFormat(st.ExternalURL, "srt")
			if err != nil {
				return err
			}
			defer r.Close()
			raw, err := io.ReadAll(r)
			out.attached[st.Language] = string(raw)
			return err
		},
	}
	out.play = func(ctx context.Context) error { return svc.RunAutomatic(ctx, out.budget, target) }
	out.err = out.play(t.Context())
	return out
}

func TestAutomaticReadsPolishFilesFromOpenSubtitles(t *testing.T) {
	const line = "Zażółć gęślą jaźń"
	const srt = "1\r\n00:00:01,000 --> 00:00:02,000\r\n" + line + "\r\n\r\n"
	for _, tc := range []struct {
		name, body string
		fps        float64
		page       *charmap.Charmap
		want       string
	}{
		{"SubRip in UTF-8", srt, 0, nil, "00:00:01,000 --> 00:00:02,000\n" + line},
		{"SubRip in Windows-1250", srt, 0, charmap.Windows1250, "00:00:01,000 --> 00:00:02,000\n" + line},
		// Read as Windows-1250, which places ą, ś and ź elsewhere.
		{"SubRip in ISO-8859-2", srt, 0, charmap.ISO8859_2, "00:00:01,000 --> 00:00:02,000\nZażółć"},
		{"SubRip with English dialogue", strings.Replace(srt, line, "Where are you going?", 1), 0, nil, "Where are you going?"},
		{"MicroDVD with its own rate", "{1}{1}25\r\n{25}{50}" + line + "|/dwa\r\n", 0, charmap.Windows1250, "00:00:01,000 --> 00:00:02,000\n" + line + "\n<i>dwa</i>"},
		{"MicroDVD with the listed rate", "{25}{50}" + line + "\r\n", 25, charmap.Windows1250, "00:00:01,000 --> 00:00:02,000\n" + line},
		{"MPL2", "[10][20]" + line + "\r\n", 0, charmap.Windows1250, "00:00:01,000 --> 00:00:02,000\n" + line},
		{"TMPlayer", "00:00:01:" + line + "\r\n00:00:02:Dwa\r\n", 0, charmap.Windows1250, "00:00:01,000 --> 00:00:02,000\n" + line},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := tc.body
			if tc.page != nil {
				var err error
				if body, err = tc.page.NewEncoder().String(body); err != nil {
					t.Fatal(err)
				}
			}
			got := runAutomaticDownload(t, tc.fps, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) })
			if got.err != nil || !strings.Contains(got.attached["en"], "Hello") || !strings.Contains(got.attached["pl"], tc.want) {
				t.Fatalf("attached %q, err %v\n%s", got.attached, got.err, got.log.String())
			}
		})
	}
}

func TestAutomaticLogsWhyADownloadFailed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		polish http.HandlerFunc
		want   string
		paused bool
	}{
		{"MicroDVD without a rate", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "{25}{50}Raz\n") }, "no subtitle cues found", false},
		{"web page", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "<html>Sorry</html>") }, "no subtitle cues found", false},
		{"rate limit", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTooManyRequests) }, "429 Too Many Requests", true},
		{"refused", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }, "403 Forbidden", false},
		{"dropped connection", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, "EOF", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := runAutomaticDownload(t, 0, tc.polish)
			if got.err == nil || got.attached["en"] == "" || got.attached["pl"] != "" {
				t.Fatalf("attached %q, err %v", got.attached, got.err)
			}
			var warning string
			for line := range strings.Lines(got.log.String()) {
				if strings.Contains(line, "level=WARN") {
					warning += line
				}
			}
			for _, want := range []string{"language=pl", "provider=opensubtitles", "file=22", tc.want} {
				if !strings.Contains(warning, want) {
					t.Errorf("warning %q lacks %q", warning, want)
				}
			}
			if strings.Contains(got.log.String(), automaticLinkSecret) {
				t.Errorf("the log holds the download link:\n%s", got.log.String())
			}
			status, err := got.budget.Status(t.Context(), 1, episode.Key, "pl")
			if err != nil || status.Status != "error" || !status.Spent || got.links.Load() != 2 {
				t.Errorf("status %+v, links %d, err %v", status, got.links.Load(), err)
			}
			paused, err := got.budget.openSubtitlesPaused(t.Context(), time.Now())
			if err != nil || paused != tc.paused {
				t.Errorf("paused = %v, %v", paused, err)
			}
		})
	}
}

// fallbackProvider is a plugin with a Polish file for a nearby release.
type fallbackProvider struct{ downloads int }

func (*fallbackProvider) ID() string { return "fallback" }

func (*fallbackProvider) Search(_ context.Context, _ *core.Title, lang, _ string, _ int64) ([]Candidate, error) {
	if lang != "pl" {
		return nil, nil
	}
	return []Candidate{{FileID: 33, Language: "pl", Release: "Show.S01E02.720p.HDTV", Provider: "Fallback", ProviderID: "fallback", PluginID: "fallback"}}, nil
}

func (*fallbackProvider) Pick(ctx context.Context, _ *core.Title, _ Candidate) (context.Context, error) {
	return ctx, nil
}

func (p *fallbackProvider) Download(context.Context, Candidate) ([]byte, error) {
	p.downloads++
	return []byte("1\n00:00:01,000 --> 00:00:02,000\nZapas\n"), nil
}

func TestAutomaticTriesTheNextProviderAfterAFailedFile(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"refused", http.StatusForbidden, ""},
		{"rate limit", http.StatusTooManyRequests, ""},
		{"unreadable", http.StatusOK, "<html>Sorry</html>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := &fallbackProvider{}
			got := runAutomaticDownload(t, 0, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}, next)
			if got.err != nil || !strings.Contains(got.attached["pl"], "Zapas") || next.downloads != 1 {
				t.Fatalf("attached %q, downloads %d, err %v\n%s", got.attached, next.downloads, got.err, got.log.String())
			}
			// One English and one Polish link: OpenSubtitles lists a
			// second Polish file, which is not asked for.
			if got.links.Load() != 2 || !strings.Contains(got.log.String(), "automatic subtitle failed") {
				t.Errorf("links %d\n%s", got.links.Load(), got.log.String())
			}
			status, err := got.budget.Status(t.Context(), 1, episode.Key, "pl")
			if err != nil || status.Status != "attached" || !status.Spent {
				t.Errorf("status %+v, %v", status, err)
			}
		})
	}
}

// The detail page offers a subtitle for every wanted language. After a failed
// download that offer is refused, which ended the look-up without a log line.
func TestAutomaticSaysWhyARefusedOfferIsNotUsed(t *testing.T) {
	ctx := t.Context()
	var log strings.Builder
	f := newOSFake(t)
	svc := New(Options{
		Config: config.OpenSubtitles{Enabled: true, APIKey: "k"}, CacheDir: t.TempDir(), BaseURL: f.srv.URL,
		Logger: slog.New(slog.NewTextHandler(&log, nil)),
	})
	budget := NewAutomaticBudget(store.OpenTest(t))
	p, src := automaticFixture(), PreparedTrackSource{ReleaseID: "copy"}
	start := func(work func(context.Context)) bool { go work(ctx); return true }
	if offers := svc.PrepareTracks(ctx, start, budget, p, src, time.Now().Add(10*time.Second)); len(offers) != 1 {
		t.Fatalf("offers %+v", offers)
	}
	attempt, ok, err := budget.Begin(ctx, p.Viewer, p.Title.Key, "de", time.Now())
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if ok, err = budget.Spend(ctx, attempt, time.Now(), true); err != nil || !ok {
		t.Fatal(ok, err)
	}
	refused := 0
	err = svc.RunAutomatic(ctx, budget, AutomaticTarget{
		Current:        func(context.Context) (AutomaticPlayback, error) { return p, nil },
		Attach:         func(context.Context, AutomaticPlayback, core.StreamInfo) error { t.Fatal("attached"); return nil },
		PreparedSource: src,
		UsePrepared: func(context.Context, AutomaticPlayback, core.StreamInfo) error {
			refused++
			return ErrPreparedUnavailable
		},
	})
	if err != nil || refused != 1 || f.downloads.Load() != 0 || !strings.Contains(log.String(), "status=reservation_or_backoff") {
		t.Fatalf("refused %d, downloads %d, err %v\n%s", refused, f.downloads.Load(), err, log.String())
	}
}

// The app holds the address of the offered file. When that file fails, the next
// provider's file is served there.
func TestOfferServesTheNextProviderAfterAFailedFile(t *testing.T) {
	ctx := t.Context()
	var log strings.Builder
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	p, src := automaticFixture(), PreparedTrackSource{ReleaseID: "copy"}
	p.Languages = []string{"pl"}
	mux.HandleFunc("/subtitles", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"attributes": map[string]any{
			"language": "pl", "release": p.Release, "files": []any{map[string]any{"file_id": automaticPolishFile, "file_name": "subtitle.srt"}},
		}}}})
	})
	mux.HandleFunc("/download", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"link": srv.URL + "/refused", "remaining": 5})
	})
	svc := New(Options{
		Config: config.OpenSubtitles{Enabled: true, APIKey: "k"}, CacheDir: t.TempDir(), BaseURL: srv.URL,
		Logger: slog.New(slog.NewTextHandler(&log, nil)),
	})
	svc.RegisterPluginProvider(&fallbackProvider{})
	budget := NewAutomaticBudget(store.OpenTest(t))
	start := func(work func(context.Context)) bool { go work(ctx); return true }
	offers := svc.PrepareTracks(ctx, start, budget, p, src, time.Now().Add(10*time.Second))
	if len(offers) != 1 {
		t.Fatalf("offers %+v", offers)
	}
	r, _, err := svc.OpenPreparedTrack(ctx, start, budget, p.Viewer, p.Title.Key, "play", src, offers[0].ExternalURL, "srt")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if text, err := io.ReadAll(r); err != nil || !strings.Contains(string(text), "Zapas") {
		t.Fatalf("text %q, %v\n%s", text, err, log.String())
	}
	// The replacement has its own ID, and the offer keeps leading to it.
	actual := matchProviderLanguage(searchLanguages("pl"), "pl").actual
	if s, own := svc.cached(cacheID(p.Title, actual, automaticPolishFile), "srt"), svc.cached(cacheID(p.Title, actual, 33), "srt"); s || !own {
		t.Errorf("stored under the failed file's ID: %v, under its own: %v", s, own)
	}
	again, _, err := svc.OpenPreparedTrack(ctx, start, budget, p.Viewer, p.Title.Key, "next play", src, offers[0].ExternalURL, "srt")
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if text, err := io.ReadAll(again); err != nil || !strings.Contains(string(text), "Zapas") {
		t.Errorf("second read %q, %v", text, err)
	}
	if later := svc.PrepareTracks(ctx, start, budget, p, src, time.Now().Add(10*time.Second)); len(later) != 1 || later[0].ExternalURL != offers[0].ExternalURL {
		t.Errorf("the offer changed its address: %+v", later)
	}
	if !strings.Contains(log.String(), "404 Not Found") || !strings.Contains(log.String(), "language=pl status=attached") {
		t.Fatalf("log:\n%s", log.String())
	}
}

// brokenProvider's exact match fails while OpenSubtitles asks for a pause.
type brokenProvider struct {
	fallbackProvider
	budget *AutomaticBudget
}

func (p *brokenProvider) Search(ctx context.Context, title *core.Title, lang, hash string, size int64) ([]Candidate, error) {
	found, err := p.fallbackProvider.Search(ctx, title, lang, hash, size)
	for i := range found {
		found[i].Release, found[i].HashMatch = "Show.S01E02.1080p.WEB", true
	}
	return found, err
}

func (p *brokenProvider) Download(ctx context.Context, _ Candidate) ([]byte, error) {
	if err := p.budget.Pause(ctx, time.Now().Add(time.Hour)); err != nil {
		return nil, err
	}
	return nil, errors.New("broken file")
}

func TestFallbackKeepsAnOpenSubtitlesPause(t *testing.T) {
	for _, offered := range []bool{false, true} {
		t.Run(map[bool]string{false: "look-up", true: "offer"}[offered], func(t *testing.T) {
			ctx := t.Context()
			var log strings.Builder
			links := atomic.Int64{}
			p, src := automaticFixture(), PreparedTrackSource{ReleaseID: "copy"}
			p.Languages = []string{"pl"}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/download" {
					links.Add(1)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"attributes": map[string]any{
					"language": "pl", "release": p.Release, "files": []any{map[string]any{"file_id": automaticPolishFile, "file_name": "subtitle.srt"}},
				}}}})
			}))
			defer srv.Close()
			svc := New(Options{Config: config.OpenSubtitles{Enabled: true, APIKey: "k"}, CacheDir: t.TempDir(), BaseURL: srv.URL, Logger: slog.New(slog.NewTextHandler(&log, nil))})
			budget := NewAutomaticBudget(store.OpenTest(t))
			svc.RegisterPluginProvider(&brokenProvider{budget: budget})
			if offered {
				start := func(work func(context.Context)) bool { go work(ctx); return true }
				offers := svc.PrepareTracks(ctx, start, budget, p, src, time.Now().Add(10*time.Second))
				if len(offers) != 1 {
					t.Fatalf("offers %+v", offers)
				}
				r, _, err := svc.OpenPreparedTrack(ctx, start, budget, p.Viewer, p.Title.Key, "play", src, offers[0].ExternalURL, "srt")
				if err != nil {
					t.Fatal(err)
				}
				r.Close()
			} else {
				_ = svc.RunAutomatic(ctx, budget, AutomaticTarget{
					Current: func(context.Context) (AutomaticPlayback, error) { return p, nil },
					Attach:  func(context.Context, AutomaticPlayback, core.StreamInfo) error { return nil },
				})
			}
			if !strings.Contains(log.String(), "broken file") || links.Load() != 0 {
				t.Fatalf("asked OpenSubtitles %d times during its pause\n%s", links.Load(), log.String())
			}
		})
	}
}

func TestAutomaticSkipReasons(t *testing.T) {
	ctx := t.Context()
	var log strings.Builder
	f := newOSFake(t)
	svc := New(Options{Config: config.OpenSubtitles{Enabled: true, APIKey: "k"}, CacheDir: t.TempDir(), BaseURL: f.srv.URL, Logger: slog.New(slog.NewTextHandler(&log, nil))})
	budget := NewAutomaticBudget(store.OpenTest(t))
	p, src := automaticFixture(), PreparedTrackSource{ReleaseID: "copy"}
	if got := svc.PreparedSearchOutcome(p, src, "de"); got != "search_slots_full" {
		t.Errorf("before a search: %s", got)
	}
	release := make(chan struct{})
	start := func(work func(context.Context)) bool {
		go func() { <-release; work(ctx) }()
		return true
	}
	svc.PrepareTracks(ctx, start, budget, p, src, time.Time{})
	if got := svc.PreparedSearchOutcome(p, src, "de"); got != "search_still_running" {
		t.Errorf("during a search: %s", got)
	}
	close(release)
	svc.PrepareTracks(ctx, start, budget, p, src, time.Now().Add(10*time.Second))
	p.Languages, p.Remembered = []string{"de", "pl"}, &trackprefs.Choice{Language: "de"}
	if err := svc.RunAutomatic(ctx, budget, AutomaticTarget{
		Current: func(context.Context) (AutomaticPlayback, error) { return p, nil },
		Attach:  func(context.Context, AutomaticPlayback, core.StreamInfo) error { return nil },
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), "language=pl reason=remembered_other_language") {
		t.Errorf("no reason for Polish\n%s", log.String())
	}
}
