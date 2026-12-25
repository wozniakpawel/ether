package debrid

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A connection is fast at first and then slower than the film. Ether sees that
// while the request runs, and further connections bring the rest of it.
func TestConnectionThatBecomesSlow(t *testing.T) {
	const mbit = 1e6 / 8
	for _, tc := range []struct {
		fast, slow float64 // Mbit/s
		film       float64
		still      time.Duration // at most, in two minutes
		requests   int           // at most
	}{
		{fast: 60, slow: 14, film: 28, still: 8 * time.Second, requests: 60},
		{fast: 300, slow: 14, film: 28, still: 8 * time.Second, requests: 60},
		{fast: 60, slow: 60, film: 28, still: 3 * time.Second, requests: 20},
	} {
		for _, how := range []string{"direct", "direct with a reserve", "converted"} {
			t.Run(fmt.Sprintf("from %.0f to %.0f, %s", tc.fast, tc.slow, how), func(t *testing.T) {
				svc, raw := laneRig(t, "torbox")
				synctest.Test(t, func(t *testing.T) {
					start := time.Now()
					cdn := &laneCDN{pieces: map[int64]bool{}, now: func() float64 {
						if time.Since(start) < 20*time.Second {
							return tc.fast * mbit
						}
						return tc.slow * mbit
					}}
					engine := newFixtureEngine(svc, EngineOptions{Inner: &fakeInner{}, Cache: newLaneCache(t), HedgeDelay: -1, HTTPClient: &http.Client{Transport: cdn}})
					ctx, cancel := context.WithCancel(t.Context())
					defer func() {
						cancel()
						engine.Close()
						time.Sleep(10 * time.Second)
					}()
					opened, err := engine.Open(ctx, "lanes", raw)
					if err != nil {
						t.Fatal(err)
					}
					defer opened.Close()
					src := opened.(*httpSource)
					src.SetPlaybackRate(int64(tc.film * mbit))
					window := new(core.WarmReadWindow)
					rctx := ctx
					if how != "converted" {
						var done func()
						rctx, done = src.WithDirectRange(ctx, 0, laneFileSize)
						defer done()
					}
					if how == "direct with a reserve" {
						go func() { _, _ = src.PrefetchPlaybackRange(ctx, window, 32<<20, 256<<20) }()
					}
					// The player holds ten seconds.
					played := func(off int64) time.Duration {
						return time.Duration(float64(off) / (tc.film * mbit) * float64(time.Second))
					}
					var still time.Duration
					buf := make([]byte, 512<<10)
					for off := int64(0); time.Since(start) < 140*time.Second; off += int64(len(buf)) {
						if room := played(off) - 10*time.Second - (time.Since(start) - still); room > 0 {
							time.Sleep(room)
						}
						window.Observe(off)
						if n, err := src.ReadAtContext(rctx, buf, off); n != len(buf) || buf[0] != laneByte(off) {
							t.Fatalf("read %d bytes at %d: %v", n, off, err)
						}
						if late := time.Since(start) - still - played(off); late > 0 {
							still += late
						}
					}
					cdn.mu.Lock()
					defer cdn.mu.Unlock()
					twice := cdn.sent - int64(len(cdn.pieces))<<15
					t.Logf("stood still %.1f s, %d requests, at most %d connections, %d KB fetched twice", still.Seconds(), cdn.requests, cdn.mostOpen, twice>>10)
					if how == "converted" {
						tc.requests = tc.requests * 3 / 2 // smaller ones, as ever
					}
					if still > tc.still || cdn.requests > tc.requests || twice > 16<<20 {
						t.Errorf("want at most %.0f s and %d requests", tc.still.Seconds(), tc.requests)
					}
				})
			})
		}
	}
}
