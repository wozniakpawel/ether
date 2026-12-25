package debrid

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestTorBoxHostAdmissionGivesPlaybackTheNextSlot(t *testing.T) {
	const host = "nexus.example"
	const origin = "https://" + host
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	h := &torBoxMediaHost{next: time.Now().Add(time.Hour), changed: make(chan struct{})}
	b := &torBoxMediaBudget{hosts: map[string]*torBoxMediaHost{host: h}}
	type result struct {
		request *http.Request
		err     error
	}
	results := make(chan result, 2)
	start := func(ctx context.Context) *http.Request {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/file", nil)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			_, err := b.admit(req, host, origin, time.Now)
			results <- result{req, err}
		}()
		return req
	}
	waitForQueue := func(n int) {
		t.Helper()
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		for {
			b.mu.Lock()
			waiting := len(h.waiters)
			b.mu.Unlock()
			if waiting == n {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatalf("queued %d requests, want %d", waiting, n)
			case <-tick.C:
			}
		}
	}

	background := start(core.WithUnattendedMedia(ctx))
	waitForQueue(1)
	playback := start(ctx)
	waitForQueue(2)

	b.mu.Lock()
	h.next = time.Time{}
	h.signal()
	b.mu.Unlock()

	for _, want := range []*http.Request{playback, background} {
		select {
		case got := <-results:
			if got.err != nil || got.request != want {
				t.Fatalf("admission = %p, %v; want %p admitted", got.request, got.err, want)
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for admission")
		}
	}
}

// A refusal without a time stops background work for the whole assumed
// lockout. A viewer's read may ask in between, one for everybody, and its
// answer ends the pause. A time TorBox named itself is kept by all.
func TestTorBoxViewerAsksDuringAssumedPause(t *testing.T) {
	clock := &testClock{t: time.Now()}
	b := &torBoxMediaBudget{}
	var sent int
	refuse, retryAfter := true, ""
	client := b.client(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		sent++
		resp := &http.Response{Request: req, StatusCode: http.StatusPartialContent, Header: make(http.Header), Body: http.NoBody}
		if refuse {
			resp.StatusCode = http.StatusTooManyRequests
			if retryAfter != "" {
				resp.Header.Set("Retry-After", retryAfter)
			}
		}
		return resp, nil
	})}, clock.now, false, nil)
	viewer, background := t.Context(), core.WithUnattendedMedia(t.Context())
	check := core.WithReleaseHealthCheck(t.Context())
	pressed := core.WithExplicitPlay(check)
	read := func(what string, ctx context.Context, wantSent, wantServed bool) {
		t.Helper()
		before := sent
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://nexus.example/file", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err == nil {
			resp.Body.Close()
		}
		if (sent > before) != wantSent || (err == nil) != wantServed {
			t.Fatalf("%s: sent %v, served %v (%v); want %v, %v", what, sent > before, err == nil, err, wantSent, wantServed)
		}
	}

	read("the first refusal", background, true, false)
	read("a viewer right after it", viewer, false, false)
	clock.add(torBoxAssumedRetry + time.Second)
	read("background work half a minute later", background, false, false)
	read("a viewer half a minute later", viewer, true, false)
	read("the next viewer", viewer, false, false)
	clock.add(torBoxAssumedRetry + time.Second)
	read("a check that no Play waits for", check, false, false)
	read("a warm-up", core.WithWarmExtras(pressed), false, false)
	warm, _ := core.WithSpeculative(pressed)
	read("a guess at the next film", warm, false, false)
	read("the check of a pressed Play", pressed, true, false)
	for range 3 {
		read("Play pressed again", pressed, false, false)
	}
	clock.add(torBoxAssumedRetry + time.Second)
	refuse = false
	read("a viewer when TorBox serves again", viewer, true, true)
	read("background work after that", background, true, true)

	refuse, retryAfter = true, "300"
	read("a refusal for five minutes", viewer, true, false)
	clock.add(torBoxAssumedRetry + time.Second)
	read("a viewer during a named pause", viewer, false, false)

	retryAfter = ""
	clock.add(5 * time.Minute)
	read("a refusal without a time", background, true, false)
	clock.add(torBoxAssumedRetry + time.Second)
	retryAfter = "300"
	read("a viewer who is told five minutes", viewer, true, false)
	clock.add(5*time.Minute + time.Second)
	refuse = false
	read("background work once those are over", background, true, true)
}

// During a refusal without a time nobody watches. A Play pressed half a minute
// later sends one request. If TorBox serves it, this Play has its film, also the
// reads that came while it was asking. If not, nobody asks for half a minute.
func TestTorBoxNewPlayAsksDuringAssumedPause(t *testing.T) {
	clock := newClock()
	h := newHarnessWithClock(t, 4<<20, clock.now, "torbox")
	h.cacheEverywhere(testHash)
	rel := torrentRelease("rel-new-play")
	raw, err := h.svc.Acquire(t.Context(), rel)
	if err != nil {
		t.Fatal(err)
	}
	p, err := DecodePayload(raw)
	if err != nil {
		t.Fatal(err)
	}
	token := p.URL[strings.LastIndex(p.URL, "/")+1:]
	answer := func(status int) {
		h.media.mu.Lock()
		h.media.status[token] = status
		h.media.mu.Unlock()
	}
	eng := newFixtureEngine(h.svc, EngineOptions{Inner: &fakeInner{}, Cache: newMemCache(), Now: clock.now, HedgeDelay: -1, BlockSize: testBlock, Logger: h.svc.log})
	defer eng.Close()
	src, err := eng.Open(t.Context(), rel.ID, raw)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	read := func(ctx context.Context, block int64) error {
		_, err := src.(interface {
			ReadAtContext(context.Context, []byte, int64) (int, error)
		}).ReadAtContext(ctx, make([]byte, 100), block*testBlock)
		return err
	}
	pressed := core.WithPlaybackProbe(core.WithExplicitPlay(t.Context()))

	answer(http.StatusTooManyRequests)
	if read(core.WithUnattendedMedia(t.Context()), 1) == nil {
		t.Fatal("the refusal was not one")
	}
	clock.add(torBoxAssumedRetry + time.Second)
	before := h.media.requests.Load()
	for i := range 4 {
		err := read(pressed, int64(4+4*i))
		if err == nil {
			t.Fatal("a refused read was served")
		}
		if wait := core.SourceRetryAt(err).Sub(clock.now()); wait > torBoxAssumedRetry || !core.SourceRetryAssumed(err) {
			t.Errorf("Play %d is told to wait %v (assumed %v)", i, wait, core.SourceRetryAssumed(err))
		}
	}
	if sent := h.media.requests.Load() - before; sent != 1 {
		t.Fatalf("four Plays in a row sent %d requests, want 1", sent)
	}

	clock.add(torBoxAssumedRetry + time.Second)
	answer(0)
	errs := make(chan error)
	for i := range 3 {
		go func() { errs <- read(pressed, int64(20+8*i)) }()
	}
	for range 3 {
		if err := <-errs; err != nil {
			t.Errorf("a read of the Play that TorBox served: %v", err)
		}
	}
}

// A read that was sent before the refusal does not end the assumed pause.
func TestTorBoxEarlierReadKeepsAssumedPause(t *testing.T) {
	h := &torBoxMediaHost{pausedUntil: time.Now().Add(time.Hour), retryAt: time.Now().Add(time.Minute), changed: make(chan struct{})}
	b := &torBoxMediaBudget{hosts: map[string]*torBoxMediaHost{"nexus.example": h}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://nexus.example/file", nil)
	if err != nil {
		t.Fatal(err)
	}
	b.answered("nexus.example", req, true)
	if !b.paused("https://nexus.example/file", time.Now()) {
		t.Fatal("an earlier read ended the pause")
	}
}

// A refusal says in the log who sent the last minute's requests to the host,
// without the link.
func TestTorBoxRefusalNamesReaders(t *testing.T) {
	r := newEngineRigWithProvider(t, 4<<20, -1, "torbox")
	var logged bytes.Buffer
	r.eng.torBoxMedia.log = slog.New(slog.NewTextHandler(&logged, nil))
	p, err := DecodePayload(r.pl)
	if err != nil {
		t.Fatal(err)
	}
	src, err := r.eng.Open(t.Context(), r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	read := func(reader string, block int64) {
		_, _ = src.(core.PrefetchReaderAt).ReadAtPrefetchContext(core.WithReadOrigin(t.Context(), reader, "test"), make([]byte, 100), block*testBlock)
	}
	read("loudness", 1)
	read("playback.version_header", 3)
	read("loudness", 5)
	r.media.mu.Lock()
	r.media.status[p.URL[strings.LastIndex(p.URL, "/")+1:]] = http.StatusTooManyRequests
	r.media.mu.Unlock()
	read("loudness", 7)
	line := logged.String()
	for _, want := range []string{"refused a read", "reader=loudness", `requests_last_minute="loudness 3, playback.version_header 1"`, "named=false", "region=unknown", "pause=1h7m0s"} {
		if !strings.Contains(line, want) {
			t.Errorf("no %s in %s", want, line)
		}
	}
	if u, _ := url.Parse(p.URL); strings.Contains(line, u.Path) || strings.Contains(line, u.Hostname()) {
		t.Errorf("the log has the link or the server: %s", line)
	}
}

// The beginning of a film is on the disk while TorBox refuses. Play does not
// start there to end at the first piece that is missing: it is told at once,
// asks when somebody may ask, and starts when TorBox serves again.
func TestPlayFromDiskAsksPausedTorBox(t *testing.T) {
	clock := newClock()
	h := newHarnessWithClock(t, 4<<20, clock.now, "torbox")
	h.cacheEverywhere(testHash)
	cfg := h.svc.Config()
	cfg.ReadAheadChunks = -1 // or it brings the piece that is refused below
	h.svc.UpdateConfig(cfg)
	rel := torrentRelease("rel-begun")
	raw, err := h.svc.Acquire(t.Context(), rel)
	if err != nil {
		t.Fatal(err)
	}
	var refuse atomic.Bool
	var requests atomic.Int64
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests.Add(1)
		if refuse.Load() {
			return &http.Response{Request: req, StatusCode: http.StatusTooManyRequests, Header: http.Header{}, Body: http.NoBody}, nil
		}
		return http.DefaultTransport.RoundTrip(req)
	})}
	eng := newFixtureEngine(h.svc, EngineOptions{HTTPClient: client, Inner: &fakeInner{}, Cache: newMemCache(), Now: clock.now, HedgeDelay: -1, BlockSize: testBlock, Logger: h.svc.log})
	defer eng.Close()
	read := func(ctx context.Context, src core.MediaSource, off int64) error {
		_, err := src.(interface {
			ReadAtContext(context.Context, []byte, int64) (int, error)
		}).ReadAtContext(ctx, make([]byte, testBlock), off)
		return err
	}
	background := core.WithUnattendedMedia(t.Context())
	src, err := eng.Open(background, rel.ID, raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := read(background, src, 0); err != nil {
		t.Fatal(err)
	}
	refuse.Store(true)
	if read(background, src, 40*testBlock) == nil {
		t.Fatal("the refusal was not one")
	}
	play := func(what string, wantAsked int64, wantStart bool) {
		t.Helper()
		before := requests.Load()
		film, err := eng.Open(core.WithExplicitPlay(t.Context()), rel.ID, raw)
		if err == nil {
			film.Close()
		} else if !core.SourceRetryAssumed(err) {
			t.Errorf("%s: %v is no refusal without a time", what, err)
		}
		if asked := requests.Load() - before; asked != wantAsked || (err == nil) != wantStart {
			t.Errorf("%s: asked %d times, starts %v; want %d, %v", what, asked, err == nil, wantAsked, wantStart)
		}
	}
	play("right after the refusal", 0, false)
	clock.add(torBoxAssumedRetry + time.Second)
	play("half a minute later", 1, false)
	play("pressed again", 0, false)
	refuse.Store(false)
	clock.add(torBoxAssumedRetry + time.Second)
	play("TorBox serves again", 1, true)

	named := func(d time.Duration) {
		eng.torBoxMedia.mu.Lock()
		defer eng.torBoxMedia.mu.Unlock()
		for _, host := range eng.torBoxMedia.hosts {
			host.pausedUntil, host.retryAt = clock.now().Add(d), time.Time{}
		}
	}
	named(20 * time.Second)
	play("a named pause that the film waits out", 0, true)
	named(time.Minute)
	held := int64(0)
	for src.(*httpSource).f.present(held) {
		held++
	}
	src.(*httpSource).SetPlaybackRate(held * testBlock / 70) // the disk holds 70 s of it
	play("the film on the disk outlasts the pause", 0, true)
	named(5 * time.Minute)
	film, err := eng.Open(core.WithExplicitPlay(t.Context()), rel.ID, raw)
	if wait := core.SourceRetryAt(err).Sub(clock.now()); wait != 5*time.Minute || core.SourceRetryAssumed(err) {
		t.Errorf("five minutes named: %v, %v", film, err)
	}
	named(0)

	for off := int64(0); off < src.Size(); off += testBlock {
		if err := read(t.Context(), src, off); err != nil {
			t.Fatal(err)
		}
	}
	refuse.Store(true)
	eng.torBoxMedia.mu.Lock()
	for _, host := range eng.torBoxMedia.hosts {
		host.pausedUntil = clock.now().Add(torBoxHostCooldown)
	}
	eng.torBoxMedia.mu.Unlock()
	play("the whole film is on the disk", 0, true)
	src.Close()
}

// A Play begins with two reads of the same place: the check of the copy and work
// ahead, which may not ask during an assumed pause. Whichever comes first, the
// check asks, and the film plays.
func TestPressedReadAsksAfterSharedRefusal(t *testing.T) {
	for _, first := range []string{"the work ahead", "the check"} {
		t.Run(first+" first", func(t *testing.T) {
			clock := newClock()
			h := newHarnessWithClock(t, 4<<20, clock.now, "torbox")
			h.cacheEverywhere(testHash)
			rel := torrentRelease("rel-shared")
			raw, err := h.svc.Acquire(t.Context(), rel)
			if err != nil {
				t.Fatal(err)
			}
			var requests atomic.Int64
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				requests.Add(1)
				return http.DefaultTransport.RoundTrip(req)
			})}
			eng := newFixtureEngine(h.svc, EngineOptions{HTTPClient: client, Inner: &fakeInner{}, Cache: newMemCache(), Now: clock.now, HedgeDelay: -1, BlockSize: testBlock, Logger: h.svc.log})
			defer eng.Close()
			src, err := eng.Open(t.Context(), rel.ID, raw)
			if err != nil {
				t.Fatal(err)
			}
			defer src.Close()
			f := src.(*httpSource).f
			p, _ := f.payload()
			u, _ := url.Parse(p.URL)
			b := &eng.torBoxMedia
			b.mu.Lock() // no read is refused or sent before both are there
			b.hosts = map[string]*torBoxMediaHost{torBoxMediaHostKey(u): {
				pausedUntil: clock.now().Add(time.Hour), retryAt: clock.now().Add(-time.Second), changed: make(chan struct{})}}

			pressed := core.WithPlaybackProbe(core.WithExplicitPlay(t.Context()))
			joined := func() bool {
				f.bmu.Lock()
				defer f.bmu.Unlock()
				fl := f.flights[0]
				return fl != nil && fl.transfer.Watched()
			}
			wait := func(ready func() bool) {
				for !ready() {
					runtime.Gosched()
				}
			}
			ahead, check := make(chan struct{}), make(chan error, 1)
			readAhead := func() {
				defer close(ahead)
				_, _ = src.(core.PrefetchReaderAt).ReadAtPrefetchContext(core.WithReadOrigin(pressed, "playback.index", "test"), make([]byte, 100), 0)
			}
			readCheck := func() {
				ctx := core.WithSourceProgress(pressed, &core.SourceProgress{Received: func(int) {}})
				_, err := src.(core.MetadataReaderAt).ReadMetadataAtContext(ctx, make([]byte, 100), 0)
				check <- err
			}
			if first == "the check" {
				go readCheck()
				wait(joined)
				go readAhead()
			} else {
				go readAhead()
				wait(func() bool {
					f.bmu.Lock()
					defer f.bmu.Unlock()
					return f.flights[0] != nil
				})
				go readCheck()
				wait(joined)
			}
			b.mu.Unlock()
			if err := <-check; err != nil {
				t.Errorf("the check of a pressed Play: %v", err)
			}
			<-ahead
			if n := requests.Load(); n != 1 {
				t.Errorf("%d requests, want 1", n)
			}
		})
	}
}
