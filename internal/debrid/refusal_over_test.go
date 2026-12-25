package debrid

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// The server refuses every request for a while. When that is over the player
// needs the speed he had: a film of 28 Mbit/s over connections of 14 does not
// go on with one of them. The refused group is asked for again on several
// connections, not piece by piece on one, and never while the server refuses.
func TestSpeedAfterRefusal(t *testing.T) {
	const mbit = 1e6 / 8
	const film = 28 * mbit
	for _, tc := range []struct {
		name     string
		refusals []time.Duration // each lasts so long, one after the other
		pauses   int
	}{
		{"for 5 s", []time.Duration{5 * time.Second}, 0},
		{"for 5 s and again", []time.Duration{5 * time.Second, 5 * time.Second}, 0},
		{"for 20 s", []time.Duration{20 * time.Second}, 1}, // as long as what he has in hand
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, testBlock, "torbox")
			for _, p := range h.provs {
				p.files = movieFiles(laneFileSize)
			}
			h.cacheEverywhere(testHash)
			raw, err := h.svc.Acquire(t.Context(), torrentRelease("lanes"))
			if err != nil {
				t.Fatal(err)
			}
			synctest.Test(t, func(t *testing.T) {
				cdn := &laneCDN{rate: 14 * mbit, pieces: map[int64]bool{}}
				var began, until time.Time
				refused, late := 0, 0
				left := tc.refusals
				start := time.Now().Add(30 * time.Second)
				cdn.refuse = func(int) *http.Response {
					cdn.mu.Lock()
					defer cdn.mu.Unlock()
					now := time.Now()
					if len(left) > 0 && now.After(start) && !now.Before(until) {
						began, until, left = now, now.Add(left[0]), left[1:]
					}
					if !now.Before(until) {
						return nil
					}
					refused++
					if now.Sub(began) >= laneAnswers {
						late++
					}
					seconds := int(until.Sub(now)/time.Second) + 1
					return &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {strconv.Itoa(seconds)}}}
				}
				engine := newFixtureEngine(h.svc, EngineOptions{Inner: &fakeInner{}, Cache: newLaneCache(t), HedgeDelay: -1, HTTPClient: &http.Client{Transport: cdn}})
				ctx, cancel := context.WithCancel(core.WithExplicitPlay(t.Context()))
				defer func() {
					cancel()
					engine.Close()
					h.svc.Close()
					h.svc.verdictWriter.done = nil
					time.Sleep(time.Minute)
				}()
				opened, err := engine.Open(ctx, "lanes", raw)
				if err != nil {
					t.Fatal(err)
				}
				defer opened.Close()
				src := opened.(*httpSource)
				src.SetPlaybackRate(film)

				// The player keeps 20 s in hand, asks for 32 MB at a time and goes on
				// after a pause when he has 2 s.
				const response, hand = 32 << 20, 20 * time.Second
				var ahead, waited time.Duration
				var slowest time.Duration
				playing, pauses, last := false, 0, time.Now()
				buf := make([]byte, 512<<10)
				for pos := int64(0); pos < 100*film; {
					rctx, done := src.WithDirectRange(ctx, pos, response)
					for end := pos + response; pos < end; pos += int64(len(buf)) {
						if ahead > hand {
							time.Sleep(ahead - hand)
						}
						asked := time.Now()
						n, err := src.ReadAtContext(rctx, buf, pos)
						for again := core.SourceRetryAt(err); err != nil && !again.IsZero(); again = core.SourceRetryAt(err) {
							time.Sleep(time.Until(again)) // playback holds the response that long
							n, err = src.ReadAtContext(rctx, buf, pos)
						}
						if err != nil || n != len(buf) {
							t.Fatalf("at %d after %v: %d bytes, %v", pos, time.Since(asked), n, err)
						}
						if buf[0] != laneByte(pos) || buf[n-1] != laneByte(pos+int64(n)-1) {
							t.Fatalf("wrong bytes at %d", pos)
						}
						now := time.Now()
						if playing {
							ahead -= now.Sub(last)
						} else {
							waited += now.Sub(last)
						}
						if playing && ahead < 0 {
							playing, ahead = false, 0
							pauses++
						}
						last = now
						ahead += time.Duration(float64(n) / film * float64(time.Second))
						playing = playing || ahead >= 2*time.Second
						slowest = max(slowest, now.Sub(asked))
					}
					done()
				}
				cdn.mu.Lock()
				defer cdn.mu.Unlock()
				t.Logf("%d pauses of %v, slowest read %v, %d requests, %d refused, %d MB sent for %d", pauses, waited, slowest, cdn.requests, refused, cdn.sent>>20, int64(100*film)>>20)
				if pauses > tc.pauses {
					t.Errorf("%d pauses, want %d", pauses, tc.pauses)
				}
				if refused > 4*len(tc.refusals) {
					t.Errorf("%d requests were refused in %d refusals, want at most the four connections each time", refused, len(tc.refusals))
				}
				if late > 0 || len(left) > 0 {
					t.Errorf("%d requests came while the server was known to refuse, %d refusals were not met", late, len(left))
				}
			})
		})
	}
}
