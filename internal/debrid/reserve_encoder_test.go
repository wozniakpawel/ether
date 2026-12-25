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

// An encoder reads behind a reserve that is already under way. What the reserve
// has asked for in one request comes on one connection, and the encoder waits
// for it. On a connection slower than the film a converted film stopped again
// and again, although the server had three more connections for it.
func TestEncoderBehindReserve(t *testing.T) {
	const mbit = 1e6 / 8
	for _, tc := range []struct {
		name       string
		film, conn float64 // Mbit/s
		requests   int     // at most, in 60 s
		downloads  int     // of other films, from the same server
	}{
		{"half as fast as the film", 28, 14, 45, 0},
		{"half as fast, 4K", 80, 40, 125, 0},
		{"three times as fast", 28, 100, 25, 0},
		{"half as fast, beside a download", 28, 14, 100, 1},
		{"half as fast, beside two downloads", 28, 14, 100, 2},
		{"half as fast, the film's speed unknown", 28, 14, 45, 0},
	} {
		for _, provider := range []string{"realdebrid", "torbox"} {
			t.Run(tc.name+", "+provider, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					svc, raw := laneRig(t, provider)
					cdn := &laneCDN{rate: tc.conn * mbit, pieces: map[int64]bool{}}
					engine := newFixtureEngine(svc, EngineOptions{Inner: &fakeInner{}, Cache: newLaneCache(t), HedgeDelay: -1, HTTPClient: &http.Client{Transport: cdn}})
					ctx, cancel := context.WithCancel(core.WithExplicitPlay(t.Context()))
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
					film := tc.film * mbit
					if !strings.HasSuffix(tc.name, "unknown") {
						src.SetPlaybackRate(int64(film))
					}
					buf := make([]byte, 512<<10)
					read := func(pos int64) {
						if n, err := src.ReadAtContext(ctx, buf, pos); err != nil || n != len(buf) || buf[0] != laneByte(pos) {
							t.Fatalf("read %d bytes at %d: %v", n, pos, err)
						}
					}
					for pos := int64(0); pos < 16<<20; pos += int64(len(buf)) {
						read(pos) // its speed gets known
					}
					for n := range tc.downloads {
						other, err := engine.Open(ctx, fmt.Sprint("other", n), raw)
						if err != nil {
							t.Fatal(err)
						}
						defer other.Close()
						go func() {
							dctx, buf := core.WithDownloadRange(ctx), make([]byte, 256<<10)
							pos := int64(0)
							for ctx.Err() == nil {
								if _, err := other.(*httpSource).ReadAtContext(dctx, buf, pos); err != nil {
									break
								}
								pos += int64(len(buf))
							}
							t.Logf("a download got %d MB", pos>>20)
						}()
					}
					time.Sleep(time.Duration(tc.downloads) * 10 * time.Second)
					const from = 512 << 20
					window := new(core.WarmReadWindow)
					window.Observe(from)
					go func() { _, _ = src.PrefetchPlaybackRange(ctx, window, from, 256<<20) }()
					time.Sleep(time.Second) // the reserve is under way
					cdn.mu.Lock()
					before := cdn.requests
					cdn.mu.Unlock()

					// The film plays from what has arrived, 5 s later.
					began := time.Now()
					for pos := int64(from); time.Since(began) < time.Minute; pos += int64(len(buf)) {
						if ahead := time.Duration(float64(pos-from)/film*1e9) + 5*time.Second - time.Since(began); ahead < 0 {
							t.Fatalf("the film stops after %v with %d MB", time.Since(began), (pos-from)>>20)
						} else if ahead > 30*time.Second {
							time.Sleep(ahead - 30*time.Second)
						}
						read(pos)
					}
					cdn.mu.Lock()
					defer cdn.mu.Unlock()
					t.Logf("%d requests in a minute, at most %d connections", cdn.requests-before, cdn.mostOpen)
					if n := cdn.requests - before; n > tc.requests {
						t.Errorf("%d requests in a minute, want at most %d", n, tc.requests)
					}
				})
			})
		}
	}
}

// A reserve gives way at every 8 MB of a slow connection. Whatever else reads
// the file and has joined it, for subtitles, chapter pictures or the tracks,
// asks for its piece itself then. It must not fail.
func TestReadersOutliveAReserveThatGivesWay(t *testing.T) {
	for name, reader := range map[string]func(context.Context) context.Context{
		"player":          func(ctx context.Context) context.Context { return ctx },
		"subtitles":       core.WithSubtitleRead,
		"subtitle window": core.WithSubtitleWindowRead,
		"probe":           core.WithPlaybackProbe,
		"unattended":      core.WithUnattendedMedia,
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				svc, raw := laneRig(t, "realdebrid")
				const conn = 14e6 / 8
				engine := newFixtureEngine(svc, EngineOptions{Inner: &fakeInner{}, Cache: newLaneCache(t), HedgeDelay: -1, HTTPClient: &http.Client{Transport: &laneCDN{rate: conn, pieces: map[int64]bool{}}}})
				ctx, cancel := context.WithCancel(core.WithExplicitPlay(t.Context()))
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
				src.SetPlaybackRate(28e6 / 8)
				const from = 64 << 20
				window := new(core.WarmReadWindow)
				window.Observe(from)
				go func() { _, _ = src.PrefetchPlaybackRange(ctx, window, from, 256<<20) }()
				time.Sleep(time.Second)
				src.f.bmu.Lock()
				src.f.tput = conn // as reads elsewhere in the file have shown
				src.f.bmu.Unlock()
				buf := make([]byte, 64<<10)
				for _, ahead := range []int64{12 << 20, 40 << 20, 100 << 20} {
					n, err := src.ReadAtContext(reader(ctx), buf, from+ahead)
					if err != nil || n != len(buf) || buf[0] != laneByte(from+ahead) {
						t.Errorf("%d MB ahead of the reserve's start: %d bytes, %v", ahead>>20, n, err)
					}
				}
			})
		})
	}
}
