package subtitles

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// refusingService is OpenSubtitles with one answer to every download request.
// Titles are opened by a server that has just started, on a clock that is held.
type refusingService struct {
	t                   *testing.T
	srv                 *httptest.Server
	budget              *AutomaticBudget
	now                 time.Time
	answer              atomic.Pointer[func(*refusingService, http.ResponseWriter)]
	searches, downloads atomic.Int32
	attached            int
}

func newRefusingService(t *testing.T, answer func(*refusingService, http.ResponseWriter)) *refusingService {
	f := &refusingService{t: t, budget: NewAutomaticBudget(store.OpenTest(t)), now: time.Date(2026, 12, 24, 18, 0, 0, 0, time.UTC)}
	mux := http.NewServeMux()
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	mux.HandleFunc("/subtitles", func(w http.ResponseWriter, r *http.Request) {
		f.searches.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"attributes": map[string]any{
			"language": r.URL.Query().Get("languages"), "release": automaticFixture().Release,
			"files": []any{map[string]any{"file_id": 7, "file_name": "subtitle.srt"}},
		}}}})
	})
	mux.HandleFunc("/download", func(w http.ResponseWriter, _ *http.Request) {
		f.downloads.Add(1)
		(*f.answer.Load())(f, w)
	})
	mux.HandleFunc("/file", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "1\n00:00:01,000 --> 00:00:02,000\nHallo\n\n")
	})
	f.answer.Store(&answer)
	return f
}

func (f *refusingService) service() *Service {
	return New(Options{Config: config.OpenSubtitles{Enabled: true, APIKey: "k"}, CacheDir: f.t.TempDir(), BaseURL: f.srv.URL, Now: func() time.Time { return f.now }})
}

func (f *refusingService) open(svc *Service, key core.RatingKey) {
	p := automaticFixture()
	title := *p.Title
	title.Key = key
	p.Title = &title
	_ = svc.RunAutomatic(f.t.Context(), f.budget, AutomaticTarget{
		Current: func(context.Context) (AutomaticPlayback, error) { return p, nil },
		Attach:  func(context.Context, AutomaticPlayback, core.StreamInfo) error { f.attached++; return nil },
	})
}

func status(code int, header ...string) func(*refusingService, http.ResponseWriter) {
	return func(_ *refusingService, w http.ResponseWriter) {
		for i := 0; i < len(header); i += 2 {
			w.Header().Set(header[i], header[i+1])
		}
		w.WriteHeader(code)
	}
}

func usedUp(f *refusingService, w http.ResponseWriter) {
	w.WriteHeader(http.StatusNotAcceptable)
	_ = json.NewEncoder(w).Encode(map[string]any{"reset_time_utc": f.now.Add(20 * time.Hour)})
}

func broken(*refusingService, http.ResponseWriter) { panic(http.ErrAbortHandler) }

func link(f *refusingService, w http.ResponseWriter) {
	_ = json.NewEncoder(w).Encode(map[string]any{"link": f.srv.URL + "/file", "remaining": 5})
}

// A title is opened every hour for a week and the service never gives the file.
func TestRefusedAutomaticSubtitleAsksAFewTimesAWeek(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer func(*refusingService, http.ResponseWriter)
		at     []int // the hours of the requests
	}{
		{"unavailable", status(503), []int{0, 6, 12, 24}},
		{"too many requests", status(429), []int{0, 6, 12, 24}},
		{"a longer rest named", status(503, "Retry-After", "36000"), []int{0, 10, 20, 30}},
		{"limit of the day", usedUp, []int{0, 20, 40}},
		{"broken line", broken, []int{0, 24}},
		{"no permission", status(403), []int{0, 24}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRefusingService(t, tc.answer)
			var at []int
			for hour := range 7 * 24 {
				before := f.downloads.Load()
				f.open(f.service(), episode.Key)
				if f.downloads.Load() != before {
					at = append(at, hour)
				}
				f.now = f.now.Add(time.Hour)
			}
			if fmt.Sprint(at) != fmt.Sprint(tc.at) || int(f.downloads.Load()) != len(tc.at) || int(f.searches.Load()) != len(tc.at) || f.attached != 0 {
				t.Fatalf("asked at the hours %v, want %v; %d requests, %d searches", at, tc.at, f.downloads.Load(), f.searches.Load())
			}
		})
	}
}

// Ten episodes in an evening, and one of them opened twenty times.
func TestRefusedAutomaticSubtitlesOfAnEvening(t *testing.T) {
	for name, tc := range map[string]struct {
		answer func(*refusingService, http.ResponseWriter)
		want   int32
	}{"limit of the day": {usedUp, 1}, "unavailable": {status(503), 10}} {
		t.Run(name, func(t *testing.T) {
			f := newRefusingService(t, tc.answer)
			svc := f.service()
			for number := 1; number <= 10; number++ {
				f.open(svc, core.EpisodeKey(1, 1, number))
				f.now = f.now.Add(25 * time.Minute)
			}
			for range 20 {
				f.open(svc, core.EpisodeKey(1, 1, 1))
			}
			if f.downloads.Load() != tc.want {
				t.Fatalf("%d requests, want %d", f.downloads.Load(), tc.want)
			}
		})
	}
}

// The service answers again: the next time the title is opened after the rest it
// gets its subtitle.
func TestRefusedAutomaticSubtitleComesBack(t *testing.T) {
	for name, answer := range map[string]func(*refusingService, http.ResponseWriter){"unavailable": status(503), "limit of the day": usedUp, "broken line": broken} {
		t.Run(name, func(t *testing.T) {
			f := newRefusingService(t, answer)
			f.open(f.service(), episode.Key)
			works := link
			f.answer.Store(&works)
			f.now = f.now.Add(5 * time.Hour)
			f.open(f.service(), episode.Key)
			if f.downloads.Load() != 1 || f.budget.canStartPreparedDownload(t.Context(), 1, episode.Key, "de", f.now, true) {
				t.Fatalf("%d requests during the rest", f.downloads.Load())
			}
			f.now = f.now.Add(19 * time.Hour)
			if !f.budget.canStartPreparedDownload(t.Context(), 1, episode.Key, "de", f.now, true) {
				t.Fatal("not offered after the rest")
			}
			f.open(f.service(), episode.Key)
			if f.downloads.Load() != 2 || f.attached != 1 {
				t.Fatalf("%d requests, %d attached after the rest", f.downloads.Load(), f.attached)
			}
		})
	}
}

// Opened in the evening, at midnight and in the morning of a used-up day, which the
// service only answers with "too many requests": the next evening it is there.
func TestThreeRefusalsOfOneDayDoNotLockTheTitle(t *testing.T) {
	f := newRefusingService(t, status(429))
	for range 3 {
		f.open(f.service(), episode.Key)
		f.now = f.now.Add(6 * time.Hour)
	}
	works := link
	f.answer.Store(&works)
	f.open(f.service(), episode.Key)
	if f.downloads.Load() != 3 {
		t.Fatalf("%d requests in the day", f.downloads.Load())
	}
	f.now = f.now.Add(6 * time.Hour)
	f.open(f.service(), episode.Key)
	if f.downloads.Load() != 4 || f.attached != 1 {
		t.Fatalf("%d requests, %d attached the next evening", f.downloads.Load(), f.attached)
	}
}

// Rows that 0.4.1 and the betas locked for good get one more try once the six hours
// they were given are over. One that brought its file does not.
func TestLockedAutomaticSubtitlesGetOneMoreTry(t *testing.T) {
	for _, tc := range []struct {
		status string
		want   int32
	}{{"error", 1}, {"reserved", 1}, {"quota", 1}, {"attached", 0}, {"cached", 0}, {"cancelled", 0}} {
		t.Run(tc.status, func(t *testing.T) {
			f := newRefusingService(t, broken)
			if _, err := f.budget.db.ExecContext(t.Context(), `INSERT INTO subtitles_auto_attempts(viewer_id,rating_key,language,token,retry_at,spent,status) VALUES(1,?,'de','old',?,1,?)`,
				int64(episode.Key), f.now.Add(6*time.Hour).UnixMilli(), tc.status); err != nil {
				t.Fatal(err)
			}
			for hour := range 7 * 24 {
				f.open(f.service(), episode.Key)
				if (f.downloads.Load() != 0) != (hour >= 6 && tc.want != 0) {
					t.Fatalf("%d requests after %d hours", f.downloads.Load(), hour)
				}
				f.now = f.now.Add(time.Hour)
			}
			if f.downloads.Load() != tc.want {
				t.Fatalf("%d requests, want %d", f.downloads.Load(), tc.want)
			}
		})
	}
}
