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
// OpenSubtitles has a plain English file; polish answers for the Polish one. It
// lists a second file for another release in each language. more adds providers.
type automaticDownload struct {
	links    atomic.Int64
	attached map[string]string // language -> stored SubRip
	log      strings.Builder
	budget   *AutomaticBudget
	err      error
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
	})
	for _, provider := range more {
		svc.RegisterPluginProvider(provider)
	}
	out.err = svc.RunAutomatic(t.Context(), out.budget, AutomaticTarget{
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
	})
	return out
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
			status, err := got.budget.Status(t.Context(), 1, episode.Key, "pl", automaticFixture().Release)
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

// fallbackProvider is a plugin with a file in lang for a nearby release. With
// hash its file is the first match, and with err the download fails.
type fallbackProvider struct {
	lang      string
	hash      bool
	err       error
	downloads int
}

func (*fallbackProvider) ID() string { return "fallback" }

func (p *fallbackProvider) Search(_ context.Context, _ *core.Title, lang, _ string, _ int64) ([]Candidate, error) {
	if lang != p.lang {
		return nil, nil
	}
	return []Candidate{{FileID: 33, Language: lang, Release: "Show.S01E02.720p.HDTV", Provider: "Fallback", ProviderID: "fallback", PluginID: "fallback", HashMatch: p.hash}}, nil
}

func (*fallbackProvider) Pick(ctx context.Context, _ *core.Title, _ Candidate) (context.Context, error) {
	return ctx, nil
}

func (p *fallbackProvider) Download(context.Context, Candidate) ([]byte, error) {
	p.downloads++
	return []byte("1\n00:00:01,000 --> 00:00:02,000\nZapas\n"), p.err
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
			next := &fallbackProvider{lang: "pl"}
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
			status, err := got.budget.Status(t.Context(), 1, episode.Key, "pl", automaticFixture().Release)
			if err != nil || status.Status != "attached" || !status.Spent {
				t.Errorf("status %+v, %v", status, err)
			}
		})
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
	svc.RegisterPluginProvider(&fallbackProvider{lang: "pl"})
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
	status, err := budget.Status(ctx, p.Viewer, p.Title.Key, "pl", p.Release)
	if err != nil || status.Status != "attached" || !strings.Contains(log.String(), "404 Not Found") {
		t.Fatalf("status %+v, %v\n%s", status, err, log.String())
	}
}

// brokenProvider's first match fails while OpenSubtitles asks for a pause.
type brokenProvider struct {
	fallbackProvider
	budget *AutomaticBudget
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
			svc.RegisterPluginProvider(&brokenProvider{fallbackProvider{lang: "pl", hash: true}, budget})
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

// attemptRow is what the budget keeps of a title's German subtitle.
type attemptRow struct {
	status          string
	spent, failures int64
	retry           time.Time
}

func (f *refusingService) row() attemptRow {
	var row attemptRow
	var retry int64
	if err := f.budget.db.QueryRowContext(f.t.Context(), `SELECT status,spent,failures,retry_at FROM subtitles_auto_releases WHERE viewer_id=1 AND rating_key=? AND language='de'`,
		int64(episode.Key)).Scan(&row.status, &row.spent, &row.failures, &retry); err != nil {
		f.t.Fatal(err)
	}
	row.retry = time.UnixMilli(retry)
	return row
}

// OpenSubtitles refuses and the next provider has the file: the title has its
// subtitle, and its row keeps nothing of the refusal.
func TestNoRefusalIsStoredWhenTheNextProviderSucceeds(t *testing.T) {
	for name, answer := range map[string]func(*refusingService, http.ResponseWriter){"unavailable": status(503), "too many requests": status(429), "limit of the day": usedUp} {
		t.Run(name, func(t *testing.T) {
			f, next := newRefusingService(t, answer), &fallbackProvider{lang: "de"}
			svc := f.service()
			svc.RegisterPluginProvider(next)
			f.open(svc, episode.Key)
			if f.downloads.Load() != 1 || next.downloads != 1 || f.attached != 1 {
				t.Fatalf("%d requests, %d from the next provider, %d attached", f.downloads.Load(), next.downloads, f.attached)
			}
			if row := f.row(); row.status != "attached" || row.spent != 1 || row.failures != automaticUnknownOutcome {
				t.Fatalf("row %+v", row)
			}
			f.now = f.now.Add(7 * 24 * time.Hour)
			f.open(svc, episode.Key)
			if f.downloads.Load() != 1 || next.downloads != 1 || f.attached != 2 {
				t.Fatalf("asked again: %d requests, %d from the next provider, %d attached", f.downloads.Load(), next.downloads, f.attached)
			}
		})
	}
}

// No file of an attempt works. Its row is the one that a lone failure leaves: of
// the refusal when there was one, before or after a file that could not be read.
func TestFailedFilesOfOneAttemptAreSettledOnce(t *testing.T) {
	for _, tc := range []struct {
		name     string
		answer   func(*refusingService, http.ResponseWriter)
		first    bool // the file that cannot be read is the first match
		status   string
		refusals int64
	}{
		{"refused, then unreadable", status(503), false, "quota", 1},
		{"unreadable, then refused", status(503), true, "quota", 1},
		{"limit of the day, then unreadable", usedUp, false, "quota", 1},
		{"no permission, then unreadable", status(403), false, "error", 0},
		{"unreadable, then a broken line", broken, true, "error", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, next := newRefusingService(t, tc.answer), &fallbackProvider{lang: "de", hash: tc.first, err: errors.New("broken file")}
			svc := f.service()
			svc.RegisterPluginProvider(next)
			f.open(svc, episode.Key)
			if f.downloads.Load() != 1 || next.downloads != 1 || f.attached != 0 {
				t.Fatalf("%d requests, %d from the next provider, %d attached", f.downloads.Load(), next.downloads, f.attached)
			}
			alone := newRefusingService(t, tc.answer)
			alone.open(alone.service(), episode.Key)
			row := f.row()
			if row != alone.row() || row.status != tc.status || row.failures%automaticUnknownOutcome != tc.refusals {
				t.Fatalf("row %+v, of the lone failure %+v", row, alone.row())
			}
		})
	}
}

// The play is over once OpenSubtitles has failed, before the next provider is asked.
// interrupt also cancels the worker, as a stop does and a pause doesn't.
func (f *refusingService) endAfterFailedFile(svc *Service, interrupt bool) error {
	ctx, cancel := context.WithCancel(f.t.Context())
	defer cancel()
	p, asked := automaticFixture(), f.downloads.Load()
	return svc.RunAutomatic(ctx, f.budget, AutomaticTarget{
		Current: func(context.Context) (AutomaticPlayback, error) {
			if f.downloads.Load() == asked {
				return p, nil
			}
			if interrupt {
				cancel()
			}
			return AutomaticPlayback{}, core.ErrSourceChanged
		},
		Attach: func(context.Context, AutomaticPlayback, core.StreamInfo) error {
			f.t.Error("attached a file")
			return nil
		},
	})
}

// A play that ends between two files is settled by the file that failed, like an
// attempt in which none worked: the title is tried again after the same rest.
func TestPlayEndedAfterAFailedFileIsSettledByIt(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer func(*refusingService, http.ResponseWriter)
		status string
		spent  int64
		rest   time.Duration
	}{
		{"unavailable", status(503), "quota", 0, 6 * time.Hour},
		{"limit of the day", usedUp, "quota", 0, 20 * time.Hour},
		{"broken line", broken, "error", 1, 24 * time.Hour},
	} {
		for _, interrupt := range []bool{false, true} {
			t.Run(tc.name+map[bool]string{false: ", paused", true: ", stopped"}[interrupt], func(t *testing.T) {
				f, next := newRefusingService(t, tc.answer), &fallbackProvider{lang: "de"}
				svc := f.service()
				svc.RegisterPluginProvider(next)
				if err := f.endAfterFailedFile(svc, interrupt); !errors.Is(err, core.ErrSourceChanged) || f.downloads.Load() != 1 || next.downloads != 0 {
					t.Fatalf("%d requests, %d from the next provider, err %v", f.downloads.Load(), next.downloads, err)
				}
				alone := newRefusingService(t, tc.answer)
				alone.open(alone.service(), episode.Key)
				row := f.row()
				if row != alone.row() || row.status != tc.status || row.spent != tc.spent || !row.retry.Equal(f.now.Add(tc.rest)) {
					t.Fatalf("row %+v, of the lone failure %+v", row, alone.row())
				}
				works := link
				f.answer.Store(&works)
				f.now = f.now.Add(tc.rest - time.Minute)
				f.open(svc, episode.Key)
				if f.downloads.Load() != 1 || next.downloads != 0 || f.attached != 0 {
					t.Fatalf("asked during the rest: %d requests, %d from the next provider", f.downloads.Load(), next.downloads)
				}
				f.now = f.now.Add(time.Minute)
				f.open(svc, episode.Key)
				if f.downloads.Load() != 2 || f.attached != 1 {
					t.Fatalf("%d requests, %d attached after the rest", f.downloads.Load(), f.attached)
				}
			})
		}
	}
}

// The file is stored, but the play ended before it could be attached. The title keeps
// that download, and its next play takes the file from the disk.
func TestPlayEndedAfterAStoredFileKeepsTheDownload(t *testing.T) {
	f := newRefusingService(t, link)
	svc, p := f.service(), automaticFixture()
	err := svc.RunAutomatic(t.Context(), f.budget, AutomaticTarget{
		Current: func(context.Context) (AutomaticPlayback, error) { return p, nil },
		Attach:  func(context.Context, AutomaticPlayback, core.StreamInfo) error { return core.ErrSourceChanged },
	})
	if row := f.row(); !errors.Is(err, core.ErrSourceChanged) || row.status != "cached" || row.spent != 1 {
		t.Fatalf("row %+v, err %v", row, err)
	}
	f.open(svc, episode.Key)
	if f.downloads.Load() != 1 || f.attached != 1 {
		t.Fatalf("%d requests, %d attached", f.downloads.Load(), f.attached)
	}
	// Without the file, on another server, the download still counts.
	f.now = f.now.Add(365 * 24 * time.Hour)
	f.open(f.service(), episode.Key)
	if f.downloads.Load() != 1 {
		t.Fatalf("%d requests", f.downloads.Load())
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
	attempt, ok, err := budget.Begin(ctx, p.Viewer, p.Title.Key, "de", automaticReleaseOf(p.Release, ""), time.Now())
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
