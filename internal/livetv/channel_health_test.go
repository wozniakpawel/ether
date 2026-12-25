package livetv

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
)

// A channel is unavailable once the provider told somebody who tuned in that
// each of its streams is removed, until one opens again. Nobody else asks the
// provider: a running service opens no channel by itself.
func TestChannelHealthComesFromUse(t *testing.T) {
	ctx := t.Context()
	var requests atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusGone)
	}))
	defer up.Close()
	s := testService(t, Options{HTTPClient: up.Client()})
	c, err := s.SaveChannel(ctx, Channel{ID: "ch", Name: "Test", Number: "1", Kind: "iptv", Enabled: true, StreamSources: []StreamSource{
		{ID: "one", URL: up.URL + "/1.ts", Enabled: true}, {ID: "two", URL: up.URL + "/2.ts", Enabled: true},
	}})
	if err != nil {
		t.Fatal(err)
	}
	health := func(want string) {
		t.Helper()
		summaries, err := s.ChannelSummaries(ctx)
		if err != nil || len(summaries) != 1 || summaries[0].Health != want {
			t.Fatalf("%+v, %v, want health %q", summaries, err, want)
		}
		if state := s.channelWatchHealth(ctx, c, s.o.Now()); (state == watchChannelHealthy) != (want == "") {
			t.Fatalf("offered for live events: %v", state)
		}
	}
	health("")
	if requests.Load() != 0 {
		t.Fatal("the channel was opened before anybody tuned in")
	}
	if _, err := s.Tune(ctx, &core.User{ID: 1}, c.ID, core.ClientCaps{ClientID: "tv"}); err == nil {
		t.Fatal("a removed stream played")
	}
	health(channelUnavailable)
	// One stream that opens is enough, and a busy provider removes nothing.
	s.recordSourceHealth(c.ID, c.StreamSources[1], nil, true)
	health("")
	for _, src := range c.StreamSources {
		s.recordSourceHealth(c.ID, src, providerResponseError(http.StatusServiceUnavailable), false)
	}
	if got := s.channelHealth(c); got != "" {
		t.Fatalf("a busy provider made the channel %q", got)
	}
}

// A provider that refuses a second stream while it delivers one is full. Its
// sign-in works, so nobody is told to look at it. Without another stream the same
// answer is a rejected sign-in.
func TestRefusedSecondStreamIsNoRejectedSignIn(t *testing.T) {
	ctx := t.Context()
	var busy atomic.Bool
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !busy.CompareAndSwap(false, true) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "video/mp2t")
		for r.Context().Err() == nil {
			if _, err := w.Write(make([]byte, 188)); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			time.Sleep(2 * time.Millisecond)
		}
	}))
	defer up.Close()
	bus, rec := events.NewTestBus(t)
	s := testService(t, Options{Transcoder: &fakeTranscoder{}, HTTPClient: up.Client(), Events: bus})
	if _, err := s.ImportSource(ctx, Source{ID: "provider", Name: "Provider", Playlist: "#EXTM3U\n#EXTINF:-1,One\n" + up.URL + "/1.ts\n#EXTINF:-1,Two\n" + up.URL + "/2.ts\n"}); err != nil {
		t.Fatal(err)
	}
	cs, err := s.Channels(ctx)
	if err != nil || len(cs) != 2 {
		t.Fatal(cs, err)
	}
	caps := core.ClientCaps{ClientID: "tv", HLSContainers: []string{"mpegts"}}
	first, err := s.Tune(ctx, &core.User{ID: 1}, cs[0].ID, caps)
	if err != nil {
		t.Fatal(err)
	}
	watching, stop := context.WithCancel(ctx)
	out := newContinuousNotifyWriter()
	done := make(chan bool, 1)
	go func() {
		done <- s.ServeContinuous(out, httptest.NewRequest(http.MethodGet, "/stream.ts", nil).WithContext(watching), first.ID, &core.User{ID: 1})
	}()
	<-out.written
	rejected := func() (n int) {
		for _, e := range rec.Events() {
			if e.Type == events.EventLiveTVProviderAuthFailed {
				n++
			}
		}
		return n
	}
	if _, err := s.Tune(ctx, &core.User{ID: 2}, cs[1].ID, caps); err == nil {
		t.Fatal("a refused stream played")
	}
	if n := rejected(); n != 0 {
		t.Fatalf("%d rejected sign-ins reported beside a running stream", n)
	}
	stop()
	<-done
	if err := s.Stop(ctx, first.ID, &core.User{ID: 1}); err != nil && !errors.Is(err, core.ErrNotFound) {
		t.Fatal(err)
	}
	for s.inputRelay.taps.open("provider") > 0 {
		time.Sleep(time.Millisecond)
	}
	s.sourceMu.Lock()
	clear(s.sourceHealth)
	s.sourceMu.Unlock()
	s.inputRelay.taps.mu.Lock()
	clear(s.inputRelay.taps.pace) // long after the other stream
	s.inputRelay.taps.mu.Unlock()
	busy.Store(true)
	if _, err := s.Tune(ctx, &core.User{ID: 2}, cs[1].ID, caps); err == nil {
		t.Fatal("a refused stream played")
	}
	rec.WaitFor(t, events.EventLiveTVProviderAuthFailed, 5*time.Second)
}
