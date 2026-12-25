package debrid

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// The player jumps ahead of his reserve. Until the server has accepted the
// jump's own requests the reserve goes on, so that he still gets the film when
// they are refused, and a server that takes them serves him at once.
func TestJumpAheadOfReserve(t *testing.T) {
	refusal := func(after string) *http.Response {
		header := http.Header{}
		if after != "" {
			header.Set("Retry-After", after)
		}
		return &http.Response{StatusCode: http.StatusTooManyRequests, Header: header}
	}
	for _, provider := range []string{"realdebrid", "torbox"} {
		for _, server := range []string{"accepts", "refuses for 300 s", "refuses", "breaks", "fails"} {
			for _, behind := range []int64{0, 2, 8, 20} { // MB
				t.Run(fmt.Sprintf("%s %s, %d MB behind", provider, server, behind), func(t *testing.T) {
					h := newHarness(t, testBlock, provider)
					for _, p := range h.provs {
						p.files = movieFiles(laneFileSize)
					}
					h.cacheEverywhere(testHash)
					raw, err := h.svc.Acquire(t.Context(), torrentRelease("lanes"))
					if err != nil {
						t.Fatal(err)
					}
					synctest.Test(t, func(t *testing.T) {
						cdn := &laneCDN{rate: 40e6 / 8, pieces: map[int64]bool{}}
						cdn.refuse = func(n int) *http.Response {
							switch {
							case n == 1 || server == "accepts":
								return nil
							case server == "breaks":
								return &http.Response{}
							case server == "fails":
								return &http.Response{StatusCode: http.StatusInternalServerError, Header: http.Header{}}
							case strings.HasSuffix(server, "300 s"):
								return refusal("300")
							}
							return refusal("")
						}
						engine := newFixtureEngine(h.svc, EngineOptions{Inner: &fakeInner{}, Cache: newLaneCache(t), HedgeDelay: -1, HTTPClient: &http.Client{Transport: cdn}})
						ctx, cancel := context.WithCancel(t.Context())
						defer func() {
							cancel()
							engine.Close()
							// A broken host is noted on a goroutine of the bubble.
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
						src.SetPlaybackRate(24e6 / 8)
						const from, length = 64 << 20, 32 << 20
						window := new(core.WarmReadWindow)
						window.Observe(from)
						go func() { _, _ = src.PrefetchPlaybackRange(ctx, window, from, 256<<20) }()
						time.Sleep(time.Second)
						pos := from + 1<<20 + behind<<20
						rctx, done := src.WithDirectRange(ctx, pos, length)
						defer done()
						began, first := time.Now(), time.Duration(0)
						buf := make([]byte, 512<<10)
						for end := pos + length; pos < end; pos += int64(len(buf)) {
							n, err := src.ReadAtContext(rctx, buf, pos)
							if err != nil || n != len(buf) {
								t.Fatalf("after %v: %d bytes, %v", time.Since(began), n, err)
							}
							if buf[0] != laneByte(pos) || buf[n-1] != laneByte(pos+int64(n)-1) {
								t.Fatalf("wrong bytes at %d", pos)
							}
							if first == 0 {
								first = time.Since(began)
							}
						}
						limit := time.Second
						if server != "accepts" { // the reserve has to come here first
							limit += time.Duration(float64(behind<<20) / cdn.rate * float64(time.Second))
						}
						cdn.mu.Lock()
						requests := cdn.requests
						cdn.mu.Unlock()
						t.Logf("first bytes after %v, all after %v, %d requests", first, time.Since(began), requests)
						if first > limit {
							t.Errorf("the first bytes came after %v, want %v", first, limit)
						}
					})
				})
			}
		}
	}
}
