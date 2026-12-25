package debrid

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestDemandReadSurvivesAllDebridReadAheadPause(t *testing.T) {
	r := newEngineRigWithProvider(t, testBlock, -1, "alldebrid")
	src, err := r.eng.Open(t.Context(), r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()

	f := src.(*httpSource).f
	p, _ := f.payload()
	token := strings.SplitN(strings.TrimPrefix(p.URL, r.media.URL+"/m/"), "?", 2)[0]
	r.media.mu.Lock()
	r.media.status[token] = http.StatusNoContent
	r.media.mu.Unlock()
	flight, _ := f.startRun(t.Context(), 0, 1, fetchReadAhead, false)
	<-flight.done
	if !errors.Is(flight.err, ErrRateLimited) {
		t.Fatalf("read-ahead error = %v, want rate limit", flight.err)
	}
	r.media.mu.Lock()
	delete(r.media.status, token)
	r.media.mu.Unlock()

	got := make([]byte, 256)
	n, err := src.ReadAt(got, 0)
	if err != nil || n != len(got) || !bytes.Equal(got, r.media.data[:len(got)]) {
		t.Fatalf("demand read after read-ahead pause: n=%d err=%v", n, err)
	}
}

func TestCDNRateLimitFailsFastAndSharesRetryAfterAcrossFiles(t *testing.T) {
	r := newEngineRig(t, 1<<20, -1)
	clock := &testClock{t: time.Now()}
	r.eng.now = clock.now
	var calls atomic.Int64
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
		w.(http.Flusher).Flush()
		// A rate-limited CDN may never finish its error body. Only the
		// headers are needed; closing the body cancels this handler.
		<-req.Context().Done()
	}))
	defer cdn.Close()
	p, err := DecodePayload(r.pl)
	if err != nil {
		t.Fatal(err)
	}
	p.URL = cdn.URL + "/first?signature=secret"
	f, err := r.eng.acquireFile(t.Context(), "first", p.Encode())
	if err != nil {
		t.Fatal(err)
	}
	defer r.eng.releaseFile(f)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, _, _, err = f.rangeGet(ctx, 0, 100, false)
	if !errors.Is(err, core.ErrSourceUnavailable) || !errors.Is(err, ErrRateLimited) || calls.Load() != 1 {
		t.Fatalf("rate limit retried or misclassified: calls=%d err=%v", calls.Load(), err)
	}
	if ctx.Err() != nil {
		t.Fatal("reading the rate-limit body exhausted the caller's deadline")
	}
	if strings.Contains(err.Error(), "secret") {
		t.Fatal("signed URL leaked into error")
	}
	if errors.Is(err, core.ErrArticleMissing) || errors.Is(err, core.ErrReleaseRejected) {
		t.Fatal("temporary CDN limit became permanent")
	}
	p.URL = cdn.URL + "/another?signature=other"
	other, err := r.eng.acquireFile(ctx, "second", p.Encode())
	if err != nil {
		t.Fatal(err)
	}
	defer r.eng.releaseFile(other)
	_, _, _, err = other.rangeGet(ctx, 0, 100, false)
	if !errors.Is(err, ErrRateLimited) || calls.Load() != 1 {
		t.Fatalf("parallel file ignored Retry-After: %v calls=%d", err, calls.Load())
	}
	clock.add(61 * time.Second)
	_, _, _, _ = other.rangeGet(ctx, 0, 100, false)
	if calls.Load() != 2 {
		t.Fatalf("cooldown never recovered: %d", calls.Load())
	}
	if err := r.eng.checkMediaPause("another-account", p.URL); err != nil {
		t.Fatal("one account paused another")
	}
	if err := r.eng.checkMediaPause(p.Provider, "https://other-cdn.invalid/file"); !errors.Is(err, ErrRateLimited) {
		t.Fatal("an account should cool down across CDN hosts")
	}
}

func TestSharedCDNPauseDoesNotInterruptAnEstablishedHealthyFile(t *testing.T) {
	r := newEngineRig(t, 1<<20, -1)
	f, err := r.eng.acquireFile(t.Context(), "established", r.pl)
	if err != nil {
		t.Fatal(err)
	}
	defer r.eng.releaseFile(f)
	body, _, _, err := f.rangeGet(t.Context(), 0, 100, false)
	if err != nil {
		t.Fatal(err)
	}
	body.Close()
	p, _ := f.payload()
	_ = r.eng.pauseMedia(p.Provider, p.URL, http.StatusTooManyRequests, time.Minute)
	body, _, _, err = f.rangeGet(t.Context(), 101, 200, false)
	if err != nil {
		t.Fatalf("another file's rate limit stopped a healthy viewer: %v", err)
	}
	body.Close()
	_ = f.pauseMedia(p.Provider, p.URL, http.StatusTooManyRequests, time.Minute)
	if err := f.checkMediaPause(p.Provider, p.URL); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("established file ignored its own rate limit: %v", err)
	}
}

func TestRateLimitedSourceDisablesDirectPlayRetryAndReadAhead(t *testing.T) {
	r := newEngineRig(t, 4<<20, -1)
	src, err := r.eng.Open(t.Context(), r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	hs := src.(*httpSource)
	if !hs.RetryDirectPlay() {
		t.Fatal("expected healthy httpSource to allow direct play retry")
	}
	p, _ := hs.f.payload()
	_ = hs.f.pauseMedia(p.Provider, p.URL, http.StatusTooManyRequests, 3*time.Minute)
	if hs.RetryDirectPlay() {
		t.Fatal("expected rate-limited httpSource to disable direct play retry so playback fails over immediately")
	}
}

func TestCDNUnavailableSkipsProviderForReplacement(t *testing.T) {
	h := newHarness(t, 1<<20, "torbox", "realdebrid")
	h.cacheEverywhere(testHash)
	clock := &testClock{t: time.Now().UTC().Truncate(time.Second)}
	e := newFixtureEngine(h.svc, EngineOptions{Inner: &fakeInner{}, Cache: newMemCache(), HedgeDelay: -1, BlockSize: testBlock})
	defer e.Close()
	e.now = clock.now
	var calls atomic.Int64
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", clock.now().Add(5*time.Minute).Format(http.TimeFormat))
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer cdn.Close()

	ctx := t.Context()
	b, err := h.svc.Acquire(ctx, torrentRelease("first"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := DecodePayload(b)
	if err != nil || p.Provider != "torbox-0" {
		t.Fatalf("initial provider = %s, err = %v", p.Provider, err)
	}
	p.URL = cdn.URL + "/watch"
	f, err := e.acquireFile(ctx, "first", p.Encode())
	if err != nil {
		t.Fatal(err)
	}
	defer e.releaseFile(f)
	_, _, _, err = f.rangeGet(ctx, 0, 255, false)
	if !errors.Is(err, ErrRateLimited) || calls.Load() != 1 {
		t.Fatalf("CDN calls=%d, error=%v", calls.Load(), err)
	}

	// A prepared alternate can already carry a TorBox link on a
	// different CDN. Reject it before it gets to the read path.
	p.URL = h.media.URL + "/alternate"
	if alt, err := e.Open(ctx, "prepared", p.Encode()); !errors.Is(err, ErrRateLimited) {
		if alt != nil {
			alt.Close()
		}
		t.Fatalf("prepared alternate bypassed account cooldown: %v", err)
	}
	acquire := func(id, want string) {
		t.Helper()
		b, err := h.svc.Acquire(ctx, torrentRelease(id))
		if err != nil {
			t.Fatal(err)
		}
		got, err := DecodePayload(b)
		if err != nil || got.Provider != want {
			t.Fatalf("%s: provider=%s, want %s, err=%v", id, got.Provider, want, err)
		}
	}
	clock.add(4*time.Minute + 59*time.Second)
	acquire("replacement", "realdebrid-1")
	clock.add(time.Second)
	acquire("after-cooldown", "torbox-0")
}

func TestMediaPauseCapsRetryAfter(t *testing.T) {
	now := time.Unix(1700000000, 0)
	e := &Engine{now: func() time.Time { return now }}
	err := e.pauseMedia("fixture", "", http.StatusTooManyRequests, 36*time.Hour)
	var paused *mediaPauseError
	if !errors.As(err, &paused) || !paused.until.Equal(now.Add(mediaPauseLimit)) || !core.SourceRetryAt(err).Equal(paused.until) {
		t.Fatalf("unexpected media pause: %v", err)
	}
}

func TestTorBoxMediaThrottleStaysOnRespondingHost(t *testing.T) {
	h := newHarness(t, 1<<20, "torbox")
	h.cacheEverywhere(testHash)
	clock := &testClock{t: time.Now()}
	const (
		first     = "https://nexus-first.example/file"
		limited   = "https://nexus-limited.example/file?token=secret"
		alternate = "https://nexus-alternate.example/file"
	)
	var calls atomic.Int64
	e := newFixtureEngine(h.svc, EngineOptions{
		Inner: &fakeInner{}, Cache: newMemCache(), HedgeDelay: -1, BlockSize: testBlock,
		WrapMediaTransport: func(http.RoundTripper) http.RoundTripper {
			return roundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls.Add(1)
				resp := &http.Response{Request: req, Header: make(http.Header), Body: http.NoBody}
				switch req.URL.String() {
				case first:
					resp.StatusCode = http.StatusFound
					resp.Header.Set("Location", limited)
				case limited:
					resp.StatusCode = http.StatusTooManyRequests
				case alternate:
					resp.StatusCode = http.StatusPartialContent
					resp.Header.Set("Content-Range", "bytes 0-255/1048576")
					resp.ContentLength = 256
					resp.Body = io.NopCloser(bytes.NewReader(make([]byte, 256)))
				default:
					t.Errorf("unexpected media URL %s", req.URL)
					resp.StatusCode = http.StatusNotFound
				}
				return resp, nil
			})
		},
	})
	defer e.Close()
	e.now = clock.now

	ctx := t.Context()
	payload, err := h.svc.Acquire(ctx, torrentRelease("first"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := DecodePayload(payload)
	if err != nil {
		t.Fatal(err)
	}
	p.URL = first
	f, err := e.acquireFile(ctx, "first", p.Encode())
	if err != nil {
		t.Fatal(err)
	}
	defer e.releaseFile(f)
	prefetch := context.WithValue(ctx, fetchModeKey{}, fetchPrefetch)
	_, _, _, err = f.rangeGet(prefetch, 0, 255, false)
	if !errors.Is(err, ErrRateLimited) || !core.SourceRetryAt(err).Equal(clock.now().Add(torBoxHostCooldown)) ||
		strings.Contains(err.Error(), "secret") || calls.Load() != 2 {
		t.Fatalf("redirected range: calls=%d, error=%v", calls.Load(), err)
	}
	if e.torBoxHostPaused(p.Provider, first) || !e.torBoxHostPaused(p.Provider, limited) {
		t.Fatal("expected only the redirect destination to cool down")
	}

	req, err := http.NewRequestWithContext(e.providerMediaContext(ctx, p.Provider, limited), http.MethodGet, limited, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=256-511")
	if _, err := e.doMediaRequest(e.hedge, req); !errors.Is(err, ErrRateLimited) || calls.Load() != 2 {
		t.Fatalf("another reader sent to the paused host: calls=%d, error=%v", calls.Load(), err)
	}

	if err := e.accountCooldown(p.Provider); err != nil {
		t.Fatalf("media refusal paused the API: %v", err)
	}
	if _, err := h.svc.Acquire(ctx, torrentRelease("replacement")); err != nil {
		t.Fatalf("acquisition after media refusal: %v", err)
	}
	p.URL = alternate
	f2, err := e.acquireFile(ctx, "alternate", p.Encode())
	if err != nil {
		t.Fatal(err)
	}
	defer e.releaseFile(f2)
	body, _, _, err := f2.rangeGet(ctx, 0, 255, true)
	if err != nil {
		t.Fatalf("playback on alternate host: %v", err)
	}
	body.Close()
	if calls.Load() != 3 {
		t.Fatalf("alternate host: got %d total requests, want 3", calls.Load())
	}
}

// The account refuses for five minutes. A film that lies on the disk as a whole
// needs nobody and plays, also after a restart. One with a gap is told at once.
func TestStoredFilmPlaysWhileTheAccountRefuses(t *testing.T) {
	h := newHarness(t, 2<<20, "torbox")
	h.cacheEverywhere(testHash)
	rel := torrentRelease("rel-stored")
	raw, err := h.svc.Acquire(t.Context(), rel)
	if err != nil {
		t.Fatal(err)
	}
	cache := newMemCache()
	open := func() *Engine {
		e := newFixtureEngine(h.svc, EngineOptions{Inner: &fakeInner{}, Cache: cache, HedgeDelay: -1, BlockSize: testBlock, Logger: h.svc.log})
		t.Cleanup(func() { e.Close() })
		return e
	}
	read := func(e *Engine) error {
		asks := cache.asks.Load()
		payload, err := h.svc.Acquire(t.Context(), rel)
		if err != nil {
			return err
		}
		src, err := e.Open(core.WithExplicitPlay(t.Context()), rel.ID, payload)
		if err != nil {
			return err
		}
		defer src.Close()
		if n := cache.asks.Load() - asks; n >= int64(len(h.media.data)/testBlock) {
			t.Errorf("asks for %d single blocks before the film opens", n) // each can be a question to the database
		}
		if got := readAll(t, src); !bytes.Equal(got, h.media.data) {
			t.Error("other bytes than the film's")
		}
		return nil
	}
	src, err := open().Open(t.Context(), rel.ID, raw)
	if err != nil {
		t.Fatal(err)
	}
	readAll(t, src)
	src.Close()

	entry := h.svc.active()[0]
	entry.api = &accountPacer{kind: entry.config().Kind, now: time.Now, until: time.Now().Add(5 * time.Minute)}
	restarted := open()
	before := h.media.requests.Load()
	if err := read(restarted); err != nil || h.media.requests.Load() != before {
		t.Fatalf("the whole film: %v, %d requests", err, h.media.requests.Load()-before)
	}
	cache.mu.Lock()
	delete(cache.segs, cache.key(rel.ID, 20))
	cache.mu.Unlock()
	if err := read(open()); core.SourceRetryAt(err).IsZero() {
		t.Fatalf("a film with a gap: %v, want the time to try again", err)
	}
}
