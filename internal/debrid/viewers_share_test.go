package debrid

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Several people watch different films from one TorBox server. Together the films
// need no more than its connections give, so nobody's picture may stand for long.
func TestViewersShareTorBoxConnections(t *testing.T) {
	const mbit = 1e6 / 8
	type viewer struct {
		film   float64       // Mbit/s
		reads  float64       // Mbit/s, when his player takes less
		ahead  time.Duration // his player holds so much
		starts time.Duration
		still  time.Duration // at most, in five minutes
	}
	for name, viewers := range map[string][]viewer{
		"a large film and a player that takes half of one": {
			{film: 28, ahead: 20 * time.Second, still: 20 * time.Second},
			{film: 28, reads: 14, ahead: 8 * time.Second, starts: 5 * time.Second, still: 5 * time.Second}},
		"a film that needs two whole connections beside a smaller one": {
			{film: 28, ahead: 20 * time.Second, still: 5 * time.Second},
			{film: 14, ahead: 20 * time.Second, starts: 7 * time.Second, still: 5 * time.Second}},
		// The neighbour always wants more, so a third request has to wait and
		// would run alone at the end of its group.
		"a film that just fits beside a greedy one": {
			{film: 26.5, ahead: 6 * time.Second, still: 5 * time.Second},
			{film: 60, ahead: 20 * time.Second, starts: 7 * time.Second, still: time.Hour}},
		"two equal films": {
			{film: 18, ahead: 20 * time.Second, still: 5 * time.Second},
			{film: 18, ahead: 20 * time.Second, starts: 5 * time.Second, still: 5 * time.Second}},
		"a large film and two small ones": {
			{film: 28, ahead: 20 * time.Second, still: 20 * time.Second},
			{film: 9, ahead: 20 * time.Second, starts: 5 * time.Second, still: 5 * time.Second},
			{film: 9, ahead: 20 * time.Second, starts: 60 * time.Second, still: 5 * time.Second}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, testBlock, "torbox")
			for _, p := range h.provs {
				p.files = movieFiles(laneFileSize)
			}
			h.cacheEverywhere(testHash)
			raw, err := h.svc.Acquire(t.Context(), torrentRelease("lanes"))
			if err != nil {
				t.Fatal(err)
			}
			p, err := DecodePayload(raw)
			if err != nil {
				t.Fatal(err)
			}
			u, _ := url.Parse(p.URL)
			p.URL = strings.Replace(p.URL, u.Scheme+"://"+u.Host, "https://nexus-001.wnam.tb-cdn.io", 1)
			raw = p.Encode()
			synctest.Test(t, func(t *testing.T) {
				cdn := &laneCDN{rate: 14 * mbit, pieces: map[int64]bool{}}
				engine := newFixtureEngine(h.svc, EngineOptions{Inner: &fakeInner{}, Cache: newLaneCache(t), HedgeDelay: -1, HTTPClient: &http.Client{Transport: cdn}})
				ctx, cancel := context.WithCancel(t.Context())
				defer func() {
					cancel()
					engine.Close()
					time.Sleep(10 * time.Second) // requests in flight end
				}()
				watch := func(i int, v viewer) {
					time.Sleep(v.starts)
					opened, err := engine.Open(ctx, fmt.Sprint("film", i), raw)
					if err != nil {
						t.Error(err)
						return
					}
					defer opened.Close()
					src := opened.(*httpSource)
					src.SetPlaybackRate(int64(v.film * mbit))
					reads := v.reads
					if reads == 0 {
						reads = v.film
					}
					last := func(played time.Duration) int64 { return int64(played.Seconds() * reads * mbit) }
					window := new(core.WarmReadWindow)
					window.Observe(0)
					rctx, done := src.WithDirectRange(ctx, 0, laneFileSize)
					defer done()
					var reserve sync.WaitGroup
					defer reserve.Wait()
					ahead, stop := context.WithCancel(ctx)
					defer stop()
					pressed := time.Now()
					var began time.Time
					var still time.Duration
					stops := 0
					buf := make([]byte, 512<<10)
					for off := int64(0); ; off += int64(len(buf)) {
						if !began.IsZero() {
							// The player reads on once it holds less than it may.
							if room := time.Duration(float64(off)/(reads*mbit)*float64(time.Second)) - v.ahead - (time.Since(began) - still); room > 0 {
								time.Sleep(room)
							}
							if time.Since(began) > 5*time.Minute {
								break
							}
						}
						window.Observe(off)
						if n, err := src.ReadAtContext(rctx, buf, off); n != len(buf) {
							t.Errorf("viewer %d read %d bytes at %d: %v", i+1, n, off, err)
							return
						}
						if off == 4<<20 {
							began = time.Now()
							reserve.Go(func() {
								for next := int64(32 << 20); ahead.Err() == nil; next += 256 << 20 {
									_, _ = src.PrefetchPlaybackRange(ahead, window, next, 256<<20)
								}
							})
						}
						if !began.IsZero() && last(time.Since(began)-still) > off {
							// It stands until it has two seconds again.
							late := time.Since(began) - still - time.Duration(float64(off)/(reads*mbit)*float64(time.Second))
							still += late + 2*time.Second
							stops++
						}
					}
					t.Logf("viewer %d: picture after %.1f s, stood still %.0f s in %d stops", i+1, began.Sub(pressed).Seconds(), still.Seconds(), stops)
					if still > v.still {
						t.Errorf("viewer %d stood still %.0f s, want at most %.0f", i+1, still.Seconds(), v.still.Seconds())
					}
				}
				var all sync.WaitGroup
				for i, v := range viewers {
					all.Go(func() { watch(i, v) })
				}
				all.Wait()
				cdn.mu.Lock()
				defer cdn.mu.Unlock()
				t.Logf("%d requests, %d ended early, at most %d connections, %d MB fetched twice", cdn.requests, cdn.endedEarly, cdn.mostOpen, (cdn.sent-int64(len(cdn.pieces))<<15)>>20)
			})
		})
	}
}
