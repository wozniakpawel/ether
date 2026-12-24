package markers

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func pageEpisode(n int) core.Title {
	return core.Title{Key: core.EpisodeKey(1396, 1, n), Type: core.TypeEpisode, Season: 1, Episode: n}
}

func pageService(t *testing.T, o Options, handler http.HandlerFunc) *Service {
	t.Helper()
	db, err := store.OpenMemory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	o.DB, o.BaseURL = db, server.URL
	s := New(o)
	t.Cleanup(s.Close)
	return s
}

func TestPageMarkersAskOnceAndStayOnTheReferenceTimeline(t *testing.T) {
	ctx := t.Context()
	var asked atomic.Int32
	aligner := &offsetAligner{}
	s := pageService(t, Options{Enabled: true, Aligner: aligner}, func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		q := r.URL.Query()
		if q.Get("tmdb_id") != "1396" || q.Get("season") != "1" || q.Get("episode") != "2" || q.Get("duration_ms") != "2820000" {
			t.Errorf("query %s", r.URL.RawQuery)
		}
		_, _ = io.WriteString(w, `{"group_duration_ms":2901000,"intro":[{"start_ms":314499,"end_ms":331126}],"credits":[{"start_ms":2848809,"end_ms":null}]}`)
	})
	title := pageEpisode(2)
	for range 3 {
		<-s.WarmPageMarkers(ctx, title, 47*time.Minute)
	}
	if n := asked.Load(); n != 1 {
		t.Fatalf("TheIntroDB asked %d times", n)
	}
	got := s.PageMarkers(ctx, title.Key, 0)
	if len(got) != 2 || got[0].StartMS != 314499 || got[0].EndMS != 331126 || got[1].EndMS != 2901000 {
		t.Fatalf("unknown release: %+v", got)
	}
	if got = s.PageMarkers(ctx, title.Key, 48*time.Minute); len(got) != 2 || got[1].EndMS != (48*time.Minute).Milliseconds() {
		t.Fatalf("known release: %+v", got)
	}
	if got = s.PageMarkers(ctx, title.Key, 40*time.Minute); len(got) != 1 || got[0].Type != "intro" {
		t.Fatalf("shorter release: %+v", got)
	}
	// The page's ranges never stand in for a lookup of the played release.
	if got, _ := s.CachedMarkers(ctx, title.Key, core.MediaInfo{Duration: 47 * time.Minute}); len(got) != 0 {
		t.Fatalf("page ranges served as a release's: %+v", got)
	}
}

func TestPageMarkersOmitAnUnknownRuntime(t *testing.T) {
	s := pageService(t, Options{Enabled: true}, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("duration_ms") {
			t.Errorf("query %s", r.URL.RawQuery)
		}
		_, _ = io.WriteString(w, `{"group_duration_ms":2901000,"intro":[{"start_ms":1000,"end_ms":2000}]}`)
	})
	<-s.WarmPageMarkers(t.Context(), pageEpisode(1), 0)
	if got := s.PageMarkers(t.Context(), pageEpisode(1).Key, 0); len(got) != 1 {
		t.Fatalf("markers %+v", got)
	}
}

func TestPageMarkersFollowTheSwitches(t *testing.T) {
	var asked atomic.Int32
	cfg := Lookup{}
	s := pageService(t, Options{Config: func() Lookup { return cfg }}, func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		_, _ = io.WriteString(w, `{"intro":[{"start_ms":1000,"end_ms":2000}]}`)
	})
	title := pageEpisode(1)
	open := func() int32 {
		<-s.WarmPageMarkers(t.Context(), title, time.Hour)
		return asked.Load()
	}
	if n := open(); n != 0 {
		t.Fatalf("source off: asked %d times", n)
	}
	cfg = Lookup{Enabled: true, IntroOff: true, CreditsOff: true}
	if n := open(); n != 0 {
		t.Fatalf("both buttons off: asked %d times", n)
	}
	cfg = Lookup{Enabled: true}
	if n := open(); n != 1 || len(s.PageMarkers(t.Context(), title.Key, 0)) != 1 {
		t.Fatalf("source on: asked %d times", n)
	}
	cfg = Lookup{Enabled: true, IntroOff: true}
	if got := s.PageMarkers(t.Context(), title.Key, 0); len(got) != 0 {
		t.Fatalf("intro off: %+v", got)
	}
	cfg = Lookup{}
	if got := s.PageMarkers(t.Context(), title.Key, 0); len(got) != 0 {
		t.Fatalf("source off again: %+v", got)
	}
}

// A title without ranges is remembered too. After a failure page lookups pause.
func TestPageMarkersRememberAMissAndPauseAfterAFailure(t *testing.T) {
	var asked atomic.Int32
	status := http.StatusNotFound
	now := time.Now()
	s := pageService(t, Options{Enabled: true, Now: func() time.Time { return now }}, func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		w.WriteHeader(status)
	})
	open := func(n int) int32 {
		<-s.WarmPageMarkers(t.Context(), pageEpisode(n), time.Hour)
		return asked.Load()
	}
	if open(1); open(1) != 1 {
		t.Fatalf("miss asked %d times", asked.Load())
	}
	status = http.StatusTooManyRequests
	if open(2); open(3) != 2 {
		t.Fatalf("refused lookup did not pause: %d", asked.Load())
	}
	now = now.Add(pageRetryAfter + time.Second)
	if open(3) != 3 {
		t.Fatalf("lookups never resumed: %d", asked.Load())
	}
}

func TestPageMarkersDropWorkUnderLoadAndLeavePlaysTheirSlots(t *testing.T) {
	release := make(chan struct{})
	var asked atomic.Int32
	s := pageService(t, Options{Enabled: true, HTTPClient: &http.Client{Timeout: 30 * time.Second}}, func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		<-release
		_, _ = io.WriteString(w, `{"intro":[{"start_ms":1000,"end_ms":2000}]}`)
	})
	ctx := context.Background()
	var running []<-chan struct{}
	for n := 1; n <= maxConcurrentWarms; n++ {
		running = append(running, s.WarmPageMarkers(ctx, pageEpisode(n), time.Hour))
	}
	select {
	case <-s.WarmPageMarkers(ctx, pageEpisode(20), time.Hour):
	case <-time.After(10 * time.Second):
		t.Fatal("a lookup over the limit was queued")
	}
	play := s.Warm(pageEpisode(21).Key, core.MediaInfo{Duration: time.Hour})
	select {
	case <-play:
		t.Fatal("page lookups took the play's slot")
	default:
	}
	close(release)
	for _, done := range append(running, play) {
		<-done
	}
	if n := asked.Load(); n != maxConcurrentWarms+1 {
		t.Fatalf("TheIntroDB asked %d times", n)
	}
}

func TestPageMarkersShareOneLookup(t *testing.T) {
	release := make(chan struct{})
	var asked atomic.Int32
	s := pageService(t, Options{Enabled: true, HTTPClient: &http.Client{Timeout: 30 * time.Second}}, func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		<-release
		_, _ = io.WriteString(w, `{"intro":[{"start_ms":1000,"end_ms":2000}]}`)
	})
	var opened []<-chan struct{}
	for range 9 {
		opened = append(opened, s.WarmPageMarkers(t.Context(), pageEpisode(1), time.Hour))
	}
	close(release)
	for _, done := range opened {
		<-done
	}
	if n := asked.Load(); n != 1 {
		t.Fatalf("TheIntroDB asked %d times", n)
	}
}
