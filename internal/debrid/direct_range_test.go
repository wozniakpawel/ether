package debrid

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// steadyCDN answers each range after firstByte, then sends it at rate bytes
// per second. It records what was asked for and how many requests overlap.
type steadyCDN struct {
	size      int64
	firstByte time.Duration
	rate      float64

	mu            sync.Mutex
	ranges        [][2]int64
	aborted       int
	open, maxOpen int
}

func (c *steadyCDN) RoundTrip(req *http.Request) (*http.Response, error) {
	var first, last int64
	if _, err := fmt.Sscanf(req.Header.Get("Range"), "bytes=%d-%d", &first, &last); err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.ranges = append(c.ranges, [2]int64{first, last + 1})
	c.open++
	c.maxOpen = max(c.maxOpen, c.open)
	c.mu.Unlock()
	if err := sleep(req.Context(), c.firstByte); err != nil {
		c.close(true)
		return nil, err
	}
	length := last - first + 1
	return &http.Response{
		StatusCode: http.StatusPartialContent,
		Header: http.Header{
			"Content-Range":  {fmt.Sprintf("bytes %d-%d/%d", first, last, c.size)},
			"Content-Length": {strconv.FormatInt(length, 10)},
		},
		ContentLength: length,
		Body:          &steadyBody{ctx: req.Context(), cdn: c, left: length},
		Request:       req,
	}, nil
}

func (c *steadyCDN) close(aborted bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.open--
	if aborted {
		c.aborted++
	}
}

// requested reports the requests so far and the end of the furthest one.
func (c *steadyCDN) requested() (n int, end int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, r := range c.ranges {
		end = max(end, r[1])
	}
	return len(c.ranges), end
}

type steadyBody struct {
	ctx  context.Context
	cdn  *steadyCDN
	left int64
	once sync.Once
}

func (b *steadyBody) Read(p []byte) (int, error) {
	if b.left == 0 {
		return 0, io.EOF
	}
	n := int(min(int64(len(p)), b.left, 64<<10))
	if err := sleep(b.ctx, time.Duration(float64(n)/b.cdn.rate*float64(time.Second))); err != nil {
		return 0, err
	}
	b.left -= int64(n)
	clear(p[:n])
	return n, nil
}

func (b *steadyBody) Close() error {
	b.once.Do(func() { b.cdn.close(b.left > 0) })
	return nil
}

// withDirectReader opens an uncached file on cdn and runs play in a bubble of
// fake time.
func withDirectReader(t *testing.T, cdn *steadyCDN, readAheadChunks int, play func(t *testing.T, s *httpSource)) {
	t.Helper()
	h := newHarness(t, int(cdn.size), "realdebrid")
	h.cacheEverywhere(testHash)
	cfg := h.svc.Config()
	cfg.ReadAheadChunks = readAheadChunks
	h.svc.UpdateConfig(cfg)
	rel := torrentRelease("steady")
	payload, err := h.svc.Acquire(t.Context(), rel)
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		engine := newFixtureEngine(h.svc, EngineOptions{
			Inner: &fakeInner{}, Cache: newMemCache(), HedgeDelay: -1,
			HTTPClient: &http.Client{Transport: cdn},
		})
		defer engine.Close()
		opened, err := engine.Open(t.Context(), rel.ID, payload)
		if err != nil {
			t.Fatal(err)
		}
		defer opened.Close()
		play(t, opened.(*httpSource))
	})
}

// steadyRead reads [off, end) of one response a block at a time, pausing for
// every after each. It reports how many reads had to wait for the host and for
// how long together, leaving out the opening group and the end of the file. The
// clock is the bubble's: it moves only while everything waits, so a read that
// took any time found its block not there and stood until the host sent it.
func steadyRead(t *testing.T, ctx context.Context, s *httpSource, off, end int64, every time.Duration) (waits int, waited time.Duration) {
	t.Helper()
	opening := off + maxReadAheadBytes/2
	buf := make([]byte, defaultBlockSize)
	for ; off < end; off += int64(len(buf)) {
		began := time.Now()
		if n, err := s.ReadAtConcurrentContext(ctx, buf, off); n != len(buf) || err != nil {
			t.Fatalf("read at %d = %d, %v", off, n, err)
		}
		if took := time.Since(began); took > 0 && off >= opening && off < s.f.size-maxReadAheadBytes {
			waits++
			waited += took
		}
		time.Sleep(every)
	}
	return waits, waited
}

const (
	steadyFileBytes = 160 << 20
	steadyBitrate   = 7_000_000              // 56 Mbit/s peak
	steadyEvery     = 160 * time.Millisecond // a 512 KiB block: about 26 Mbit/s
)

// A player reads a film at its own pace from a host that takes half a second to
// answer a request. On a connection much faster than the film, no read after the
// opening may wait for the host, and that must cost no further request. Where
// reading ahead is switched off or the player pauses, nothing is asked early.
func TestDirectRangeRefillsBeforeReaderRunsOut(t *testing.T) {
	var unhurried int // requests without asking early
	for _, tc := range []struct {
		name      string
		rate      float64
		readAhead int
		paused    bool
		waits     bool
	}{
		{name: "read-ahead off", rate: 60e6, readAhead: -1, waits: true},
		{name: "paused", rate: 60e6, paused: true, waits: true},
		{name: "fast connection", rate: 60e6},
		{name: "several slow connections", rate: 3e6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cdn := &steadyCDN{size: steadyFileBytes, firstByte: 500 * time.Millisecond, rate: tc.rate}
			withDirectReader(t, cdn, tc.readAhead, func(t *testing.T, s *httpSource) {
				s.SetPlaybackRate(steadyBitrate)
				s.SetPlaybackPaused(tc.paused)
				ctx, done := s.WithDirectRange(t.Context(), 0, steadyFileBytes)
				defer done()
				waits, waited := steadyRead(t, ctx, s, 0, steadyFileBytes, steadyEvery)
				synctest.Wait()
				requests, _ := cdn.requested()
				t.Logf("%d reads waited %v for the host, %d requests, %d at once", waits, waited, requests, cdn.maxOpen)
				if tc.waits != (waits > 0) {
					t.Errorf("%d reads waited for the host, want waiting %v", waits, tc.waits)
				}
				if tc.readAhead < 0 {
					unhurried = requests
				} else if tc.rate == 60e6 && requests != unhurried {
					t.Errorf("%d requests, want the %d it takes without asking early", requests, unhurried)
				}
				if cdn.maxOpen > defaultHostConnections {
					t.Errorf("%d overlapping requests, want at most %d", cdn.maxOpen, defaultHostConnections)
				}
				var asked int64
				for _, r := range cdn.ranges {
					asked += r[1] - r[0]
				}
				if asked != steadyFileBytes {
					t.Errorf("asked the host for %d bytes of a %d byte file", asked, int64(steadyFileBytes))
				}
			})
		})
	}
}

// One group is asked for beyond the one being read, and only when half of that
// one is left at most: never more than a group and a half ahead of the reader.
func TestDirectRangeStaysWithinOneGroup(t *testing.T) {
	cdn := &steadyCDN{size: steadyFileBytes, firstByte: 500 * time.Millisecond, rate: 60e6}
	withDirectReader(t, cdn, 0, func(t *testing.T, s *httpSource) {
		s.SetPlaybackRate(steadyBitrate)
		ctx, done := s.WithDirectRange(t.Context(), 0, steadyFileBytes)
		defer done()
		for off := int64(0); off < steadyFileBytes; off += defaultBlockSize {
			steadyRead(t, ctx, s, off, off+defaultBlockSize, steadyEvery)
			if _, end := cdn.requested(); end-off > maxReadAheadBytes*3/2 {
				t.Fatalf("requested up to %d with the reader at %d", end, off)
			}
		}
	})
}

// A client that seeks closes its response and opens another. The refill that
// was on its way ends with the old response, and the new one reads normally.
func TestDirectRangeSeekCancelsRefill(t *testing.T) {
	cdn := &steadyCDN{size: steadyFileBytes, firstByte: 500 * time.Millisecond, rate: 60e6}
	withDirectReader(t, cdn, 0, func(t *testing.T, s *httpSource) {
		s.SetPlaybackRate(steadyBitrate)
		response, hangUp := context.WithCancel(t.Context())
		defer hangUp()
		ctx, done := s.WithDirectRange(response, 0, steadyFileBytes)
		opening := 0
		for off := int64(0); ; off += defaultBlockSize {
			if off == maxReadAheadBytes {
				t.Fatal("no refill before the end of the first group")
			}
			steadyRead(t, ctx, s, off, off+defaultBlockSize, steadyEvery)
			n, end := cdn.requested()
			if end > maxReadAheadBytes {
				break // the refill is waiting for its first byte
			}
			opening = n
		}
		hangUp()
		done()
		synctest.Wait()
		if cdn.aborted != 1 || cdn.open != 0 {
			t.Fatalf("after the hang-up: %d requests aborted and %d open, want 1 and 0", cdn.aborted, cdn.open)
		}
		if s.f.isRateLimited() {
			t.Fatal("the cancelled refill paused the host")
		}

		const target = 96 << 20
		ctx, done = s.WithDirectRange(t.Context(), target, steadyFileBytes-target)
		defer done()
		steadyRead(t, ctx, s, target, target+4*defaultBlockSize, steadyEvery)
		cdn.mu.Lock()
		defer cdn.mu.Unlock()
		if got := cdn.ranges[opening+1:]; len(got) == 0 || got[0][0] != target {
			t.Fatalf("requests after the seek = %v, want the first at %d", got, int64(target))
		}
	})
}
