package subtitles

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lifecycle"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/trackprefs"
)

type preparedTrackTransport func(*http.Request) (*http.Response, error)

func (f preparedTrackTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestPreparedSubtitleSearchPanicReleasesWorkerAndWaiters(t *testing.T) {
	s := New(Options{
		Config: config.OpenSubtitles{Enabled: true, APIKey: "offline"}, CacheDir: t.TempDir(),
		HTTPClient: &http.Client{Transport: preparedTrackTransport(func(*http.Request) (*http.Response, error) {
			panic("provider transport failed")
		})},
	})
	var work lifecycle.Group
	defer work.Close()
	p := automaticFixture()
	key := s.preparedLookupKey(p, PreparedTrackSource{ReleaseID: "copy"}, p.Languages[0])
	lookup := s.prepareTrackLookup(work.Start, nil, p, key)
	select {
	case <-lookup.done:
	case <-time.After(time.Second):
		t.Fatal("search panic left its waiters blocked")
	}
	s.prepared.mu.Lock()
	defer s.prepared.mu.Unlock()
	if s.prepared.workers != 0 || lookup.until.IsZero() || lookup.settled || lookup.candidate != nil {
		t.Fatalf("search panic left workers=%d or an invalid lookup: %+v", s.prepared.workers, lookup)
	}
}

func TestPreparedSubtitleReturnsBeforeTerminalPausePersists(t *testing.T) {
	db := store.OpenTest(t)
	db.SetMaxOpenConns(1)
	requested := make(chan struct{})
	respond := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(requested)
		select {
		case <-respond:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	s := New(Options{
		Config: config.OpenSubtitles{Enabled: true, APIKey: "offline"}, CacheDir: t.TempDir(),
		BaseURL: server.URL, HTTPClient: server.Client(),
	})
	budget := NewAutomaticBudget(db)
	var work lifecycle.Group
	defer work.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	got := make(chan []core.StreamInfo, 1)
	p := automaticFixture()
	go func() {
		got <- s.PrepareTracks(ctx, work.Start, budget, p, PreparedTrackSource{ReleaseID: "copy"}, time.Now().Add(3*time.Second))
	}()
	select {
	case <-requested:
	case <-ctx.Done():
		t.Fatal("provider was never called")
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	close(respond)
	select {
	case tracks := <-got:
		if len(tracks) != 0 {
			t.Fatalf("paused provider returned tracks: %v", tracks)
		}
	case <-time.After(time.Second):
		t.Fatal("foreground lookup is waiting for the provider pause to be written")
	}
	conn.Close()
	work.Close()
	if paused, err := budget.openSubtitlesPaused(ctx, time.Now()); err != nil || !paused {
		t.Fatalf("provider pause was not written: paused=%t err=%v", paused, err)
	}
}

func TestPreparedSubtitleSearchDoesNotDownload(t *testing.T) {
	for _, quota := range []bool{false, true} {
		t.Run(map[bool]string{false: "working", true: "provider limit"}[quota], func(t *testing.T) {
			f := newOSFake(t)
			f.quota = quota
			s := newSvc(t, f, config.OpenSubtitles{}, t.TempDir())
			budget := NewAutomaticBudget(store.OpenTest(t))
			var work lifecycle.Group
			t.Cleanup(work.Close)
			p := automaticFixture()
			source := PreparedTrackSource{ReleaseID: "copy", Revision: "revision"}
			s.PrepareTracks(t.Context(), work.Start, budget, p, source, time.Time{})
			tracks := s.PrepareTracks(t.Context(), work.Start, budget, p, source, time.Now().Add(3*time.Second))
			if len(tracks) != 1 || !IsPreparedTrack(tracks[0].ExternalURL) || f.searches.Load() != 1 || f.downloads.Load() != 0 {
				t.Fatalf("tracks=%v searches=%d downloads=%d", tracks, f.searches.Load(), f.downloads.Load())
			}
			id := tracks[0].ExternalURL
			for _, forbidden := range []struct {
				viewer int64
				source PreparedTrackSource
			}{{p.Viewer + 1, source}, {p.Viewer, PreparedTrackSource{ReleaseID: "copy", Revision: "replaced"}}} {
				if _, _, err := s.OpenPreparedTrack(t.Context(), work.Start, budget, forbidden.viewer, p.Title.Key, "play", forbidden.source, id, "vtt"); !errors.Is(err, core.ErrNotFound) {
					t.Fatalf("unbound track was served: %v", err)
				}
			}
			for range 2 {
				r, format, err := s.OpenPreparedTrack(t.Context(), work.Start, budget, p.Viewer, p.Title.Key, "play", source, id, "vtt")
				if err != nil {
					t.Fatal(err)
				}
				body, err := io.ReadAll(r)
				r.Close()
				if err != nil || format != "vtt" || !strings.HasPrefix(string(body), "WEBVTT") || strings.Contains(string(body), "Hallo") == quota {
					t.Fatalf("subtitle: format=%s body=%q err=%v", format, body, err)
				}
			}
			if f.downloads.Load() != 1 {
				t.Fatalf("downloads=%d, want one on the first authorized read", f.downloads.Load())
			}
		})
	}
}

func TestPreparedSubtitleFetchSurvivesResponseCancellation(t *testing.T) {
	f := newOSFake(t)
	fetching, release := make(chan struct{}), make(chan struct{})
	var signal, finish sync.Once
	f.body = func(int64) []byte {
		signal.Do(func() { close(fetching) })
		<-release
		return []byte("1\n00:00:01,000 --> 00:00:02,000\nHallo\n\n")
	}
	s := newSvc(t, f, config.OpenSubtitles{}, t.TempDir())
	budget := NewAutomaticBudget(store.OpenTest(t))
	var work lifecycle.Group
	defer work.Close()
	defer finish.Do(func() { close(release) })
	p := automaticFixture()
	src := PreparedTrackSource{ReleaseID: "copy", Revision: "a"}
	tracks := s.PrepareTracks(t.Context(), work.Start, budget, p, src, time.Now().Add(3*time.Second))
	if len(tracks) != 1 {
		t.Fatalf("tracks=%v", tracks)
	}
	id := tracks[0].ExternalURL
	firstSource, retire := context.WithCancel(t.Context())
	defer retire()
	open := func(ctx context.Context, playID string) (string, error) {
		start := work.Start
		if playID == "play" {
			start = func(run func(context.Context)) bool {
				return work.Start(func(parent context.Context) {
					run(WithPreparedSourceLifetime(parent, firstSource))
				})
			}
		}
		r, _, err := s.OpenPreparedTrack(ctx, start, budget, p.Viewer, p.Title.Key, playID, src, id, "vtt")
		if err != nil {
			return "", err
		}
		defer r.Close()
		buf, err := io.ReadAll(r)
		return string(buf), err
	}
	firstCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	type response struct {
		body string
		err  error
	}
	first := make(chan response, 1)
	go func() {
		body, err := open(firstCtx, "play")
		first <- response{body, err}
	}()
	select {
	case <-fetching:
	case <-time.After(3 * time.Second):
		t.Fatal("file request did not reach the provider")
	}
	cancel()
	select {
	case got := <-first:
		if got.err != nil || got.body != "WEBVTT\n\n" {
			t.Fatalf("canceled response: %+v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("response did not return while the file was held")
	}
	// The provider is already sending the file after the quota spend.
	// Retiring the first playback must still let the worker cache it.
	retire()
	for _, playID := range []string{"", "replacement-play"} {
		if !s.CanSelectPreparedTrack(t.Context(), budget, p.Viewer, p.Title.Key, playID, src, id) {
			t.Fatalf("pending download is unavailable to projection for %q", playID)
		}
	}
	nextCtx, stop := context.WithTimeout(t.Context(), 3*time.Second)
	defer stop()
	next := make(chan response, 1)
	go func() {
		body, err := open(nextCtx, "replacement-play")
		next <- response{body, err}
	}()
	select {
	case got := <-next:
		t.Fatalf("replacement returned before the pending file: %+v", got)
	case <-time.After(50 * time.Millisecond):
	}
	finish.Do(func() { close(release) })
	select {
	case got := <-next:
		if got.err != nil || !strings.Contains(got.body, "Hallo") || f.downloads.Load() != 1 || f.files.Load() != 1 {
			t.Fatalf("replacement read: %+v downloads=%d files=%d", got, f.downloads.Load(), f.files.Load())
		}
	case <-nextCtx.Done():
		t.Fatal("replacement did not receive the pending file")
	}
}

func TestPreparedSubtitleEagerAndPlayingShareDownload(t *testing.T) {
	for _, delay := range []time.Duration{200 * time.Millisecond, 2500 * time.Millisecond, 6 * time.Second} {
		for _, playingFirst := range []bool{true, false} {
			t.Run(delay.String()+"/playing-first="+strconv.FormatBool(playingFirst), func(t *testing.T) {
				f := newOSFake(t)
				fetching := make(chan struct{})
				var signal sync.Once
				f.body = func(int64) []byte {
					signal.Do(func() { close(fetching) })
					time.Sleep(delay)
					return []byte("1\n00:00:01,000 --> 00:00:02,000\nHallo\n\n")
				}
				s := newSvc(t, f, config.OpenSubtitles{}, t.TempDir())
				budget := NewAutomaticBudget(store.OpenTest(t))
				var work lifecycle.Group
				defer work.Close()
				p := automaticFixture()
				src := PreparedTrackSource{ReleaseID: "copy", Revision: "a"}
				tracks := s.PrepareTracks(t.Context(), work.Start, budget, p, src, time.Now().Add(3*time.Second))
				if len(tracks) != 1 || f.downloads.Load() != 0 {
					t.Fatalf("prepared tracks=%v downloads=%d", tracks, f.downloads.Load())
				}
				id := tracks[0].ExternalURL
				eager := func() {
					s.StartPreparedTrack(t.Context(), work.Start, budget, p.Viewer, p.Title.Key, "play", src, id)
				}
				playing := func() {
					t.Helper()
					err := s.RunAutomatic(t.Context(), budget, AutomaticTarget{
						Current:        func(context.Context) (AutomaticPlayback, error) { return p, nil },
						Attach:         func(context.Context, AutomaticPlayback, core.StreamInfo) error { return nil },
						PreparedSource: src,
						UsePrepared: func(ctx context.Context, _ AutomaticPlayback, picked core.StreamInfo) error {
							if picked.ExternalURL != id {
								t.Fatalf("playing chose %s, want %s", picked.ExternalURL, id)
							}
							s.StartPreparedTrack(ctx, work.Start, budget, p.Viewer, p.Title.Key, "play", src, picked.ExternalURL)
							return nil
						},
					})
					if err != nil {
						t.Fatal(err)
					}
				}
				if playingFirst {
					playing()
				} else {
					eager()
				}
				select {
				case <-fetching:
				case <-time.After(3 * time.Second):
					t.Fatal("Play did not start a provider fetch before any subtitle GET")
				}
				if playingFirst {
					eager()
				} else {
					playing()
				}
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				r, _, err := s.OpenPreparedTrack(ctx, work.Start, budget, p.Viewer, p.Title.Key, "play", src, id, "vtt")
				if err != nil {
					t.Fatal(err)
				}
				defer r.Close()
				body, err := io.ReadAll(r)
				if err != nil || !strings.Contains(string(body), "Hallo") || f.searches.Load() != 1 || f.downloads.Load() != 1 || f.files.Load() != 1 {
					t.Fatalf("body=%q err=%v searches=%d downloads=%d files=%d", body, err, f.searches.Load(), f.downloads.Load(), f.files.Load())
				}
			})
		}
	}
}

func TestPreparedSubtitleDoesNotPreselectUncachedSpentAttempt(t *testing.T) {
	f := newOSFake(t)
	f.quota = true
	s := newSvc(t, f, config.OpenSubtitles{}, t.TempDir())
	budget := NewAutomaticBudget(store.OpenTest(t))
	var work lifecycle.Group
	defer work.Close()
	p := automaticFixture()
	src := PreparedTrackSource{ReleaseID: "copy", Revision: "a"}
	tracks := s.PrepareTracks(t.Context(), work.Start, budget, p, src, time.Now().Add(3*time.Second))
	if len(tracks) != 1 {
		t.Fatalf("tracks=%v", tracks)
	}
	id := tracks[0].ExternalURL
	if !s.CanSelectPreparedTrack(t.Context(), budget, p.Viewer, p.Title.Key, "first-play", src, id) {
		t.Fatal("first play may spend on its selected track")
	}
	r, _, err := s.OpenPreparedTrack(t.Context(), work.Start, budget, p.Viewer, p.Title.Key, "first-play", src, id, "vtt")
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	if f.downloads.Load() != 1 || s.CanSelectPreparedTrack(t.Context(), budget, p.Viewer, p.Title.Key, "second-play", src, id) {
		t.Fatalf("uncached provider refusal remains selectable on a second play, downloads=%d", f.downloads.Load())
	}
}

func TestPreparedSubtitleCachesCopySpecificMiss(t *testing.T) {
	f := newOSFake(t)
	f.empty = true
	s := newSvc(t, f, config.OpenSubtitles{}, t.TempDir())
	var work lifecycle.Group
	t.Cleanup(work.Close)
	p := automaticFixture()
	starts := 0
	start := func(run func(context.Context)) bool {
		starts++
		return work.Start(run)
	}
	for _, copyID := range []string{"first", "first", "different"} {
		if got := s.PrepareTracks(context.Background(), start, nil, p, PreparedTrackSource{ReleaseID: copyID}, time.Now().Add(3*time.Second)); len(got) != 0 {
			t.Fatalf("unexpected match for %s: %v", copyID, got)
		}
	}
	if starts != 2 || f.searches.Load() != 1 || f.downloads.Load() != 0 {
		t.Fatalf("copy searches=%d provider searches=%d downloads=%d", starts, f.searches.Load(), f.downloads.Load())
	}
}

func TestPreparedSubtitleOfferKeepsItsRevision(t *testing.T) {
	f := newOSFake(t)
	s := newSvc(t, f, config.OpenSubtitles{}, t.TempDir())
	budget := NewAutomaticBudget(store.OpenTest(t))
	var work lifecycle.Group
	t.Cleanup(work.Close)
	p := automaticFixture()
	a := PreparedTrackSource{ReleaseID: "copy", Revision: "a", Size: 100}
	b := PreparedTrackSource{ReleaseID: "copy", Revision: "b", Size: 100}
	getOffer := func(source PreparedTrackSource) string {
		t.Helper()
		tracks := s.PrepareTracks(t.Context(), work.Start, budget, p, source, time.Now().Add(3*time.Second))
		if len(tracks) != 1 {
			t.Fatalf("tracks=%v", tracks)
		}
		return tracks[0].ExternalURL
	}
	first, second := getOffer(a), getOffer(b)
	page := getOffer(PreparedTrackSource{ReleaseID: "copy", Size: 100})
	if first == second || first == page || second == page || f.searches.Load() != 1 {
		t.Fatalf("distinct revision offers should share one provider search: %d", f.searches.Load())
	}
	wire := core.PreparedSubtitleWireKey(first)
	if wire == first || wire != core.PreparedSubtitleWireKey(second) || wire != core.PreparedSubtitleWireKey(page) {
		t.Fatal("provider match changed its wire identity between source revisions")
	}
	if _, _, err := s.OpenPreparedTrack(t.Context(), work.Start, budget, p.Viewer, p.Title.Key, "play-c", PreparedTrackSource{ReleaseID: "copy", Revision: "c", Size: 100}, wire, "srt"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("revisionless detail projection weakened the wire binding: %v", err)
	}
	if _, _, err := s.OpenPreparedTrack(t.Context(), work.Start, budget, p.Viewer, p.Title.Key, "play-b", b, first, "srt"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("the old offer reached a replacement source: %v", err)
	}
	r, _, err := s.OpenPreparedTrack(t.Context(), work.Start, budget, p.Viewer, p.Title.Key, "play-a", a, wire, "srt")
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
}

func TestPreparedSubtitleSlowSearchDelaysOnePlayOnce(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	defer close(release)
	s := New(Options{
		Config: config.OpenSubtitles{Enabled: true, APIKey: "offline"}, CacheDir: t.TempDir(),
		BaseURL: server.URL, HTTPClient: server.Client(),
	})
	var work lifecycle.Group
	defer work.Close()
	p := automaticFixture()
	p.Foreground = true
	src := PreparedTrackSource{ReleaseID: "copy"}
	budget := NewAutomaticBudget(store.OpenTest(t))
	s.PrepareTracks(t.Context(), work.Start, budget, p, src, time.Now().Add(20*time.Millisecond))
	// The decision's own allowance would outlast this test. It must return
	// because the queue already used the wait for this lookup.
	if tracks := s.PrepareTracks(t.Context(), work.Start, budget, p, src, time.Now().Add(time.Hour)); len(tracks) != 0 {
		t.Fatalf("pending search returned tracks: %v", tracks)
	}
	s.prepared.mu.Lock()
	lookup := s.prepared.lookups[s.preparedLookupKey(p, src, NeededAutomaticLanguages(p)[0])]
	s.prepared.mu.Unlock()
	select {
	case <-lookup.done:
		t.Fatal("second response waited for the search to end")
	default:
	}
}

// A wanted language that is not listed gets one log line with the reason.
func TestAutomaticSkipReasons(t *testing.T) {
	ctx := t.Context()
	var log strings.Builder
	f := newOSFake(t)
	svc := New(Options{Config: config.OpenSubtitles{Enabled: true, APIKey: "k"}, CacheDir: t.TempDir(), BaseURL: f.srv.URL, Logger: slog.New(slog.NewTextHandler(&log, nil))})
	budget := NewAutomaticBudget(store.OpenTest(t))
	p, src := automaticFixture(), PreparedTrackSource{ReleaseID: "copy"}
	off := New(Options{CacheDir: t.TempDir(), Logger: slog.New(slog.DiscardHandler)})
	if got := off.PreparedSearchOutcome(p, src, "de"); got != "no_provider" {
		t.Errorf("without a provider: %s", got)
	}
	if got := svc.PreparedSearchOutcome(p, PreparedTrackSource{}, "de"); got != "unknown_copy" {
		t.Errorf("without a copy: %s", got)
	}
	if got := svc.PreparedSearchOutcome(p, src, "de"); got != "not_searched" {
		t.Errorf("before a search: %s", got)
	}
	svc.prepared.mu.Lock()
	svc.prepared.workers = preparedSearchSlots
	svc.prepared.mu.Unlock()
	if got := svc.PreparedSearchOutcome(p, src, "de"); got != "search_slots_full" {
		t.Errorf("with every slot taken: %s", got)
	}
	svc.prepared.mu.Lock()
	svc.prepared.workers = 0
	svc.prepared.mu.Unlock()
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
	svc.PrepareTracks(ctx, start, budget, p, src, time.Now().Add(time.Hour))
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
