package debrid

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const laneFileSize = 3 << 30

// laneAnswers is how long the server takes to answer. Who asks within that time
// after a refusal cannot know of it.
const laneAnswers = 100 * time.Millisecond

// laneCDN gives every connection the same speed, however many there are.
type laneCDN struct {
	rate float64        // bytes per second and connection
	now  func() float64 // or the speed at this moment

	mu                         sync.Mutex
	requests, endedEarly, open int
	mostOpen                   int
	sent                       int64
	pieces                     map[int64]bool             // 32 KiB pieces sent
	refuse                     func(n int) *http.Response // the n-th request; nil body and status 0 is a broken connection
	breaks                     func(pos int64) bool       // a connection that breaks while it sends
}

func (c *laneCDN) RoundTrip(req *http.Request) (*http.Response, error) {
	var first, last int64
	if _, err := fmt.Sscanf(req.Header.Get("Range"), "bytes=%d-%d", &first, &last); err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.requests++
	n := c.requests
	c.mu.Unlock()
	if err := sleep(req.Context(), laneAnswers); err != nil {
		return nil, err
	}
	if c.refuse != nil {
		if resp := c.refuse(n); resp != nil {
			if resp.StatusCode == 0 {
				return nil, syscall.ECONNRESET
			}
			resp.Request, resp.Body = req, http.NoBody
			return resp, nil
		}
	}
	c.mu.Lock()
	c.open++
	c.mostOpen = max(c.mostOpen, c.open)
	c.mu.Unlock()
	return &http.Response{StatusCode: http.StatusPartialContent, Header: http.Header{
		"Content-Range":  {fmt.Sprintf("bytes %d-%d/%d", first, last, int64(laneFileSize))},
		"Content-Length": {strconv.FormatInt(last-first+1, 10)},
	}, ContentLength: last - first + 1, Body: &laneBody{ctx: req.Context(), cdn: c, pos: first, end: last + 1}, Request: req}, nil
}

type laneBody struct {
	ctx      context.Context
	cdn      *laneCDN
	pos, end int64
	closed   sync.Once
}

// laneByte is the file's content.
func laneByte(pos int64) byte { return byte(pos>>15) ^ byte(pos>>23) }

func (b *laneBody) Read(p []byte) (int, error) {
	const piece = 32 << 10
	n := min(int64(len(p)), piece-b.pos%piece, b.end-b.pos)
	if n == 0 {
		return 0, io.EOF
	}
	rate := b.cdn.rate
	if b.cdn.now != nil {
		rate = b.cdn.now()
	}
	if err := sleep(b.ctx, time.Duration(float64(n)/rate*float64(time.Second))); err != nil {
		return 0, err
	}
	if b.cdn.breaks != nil && b.cdn.breaks(b.pos) {
		return 0, syscall.ECONNRESET
	}
	for i := range p[:n] {
		p[i] = laneByte(b.pos + int64(i))
	}
	b.cdn.mu.Lock()
	b.cdn.sent += n
	b.cdn.pieces[b.pos/piece] = true
	b.cdn.mu.Unlock()
	b.pos += n
	return int(n), nil
}

func (b *laneBody) Close() error {
	b.closed.Do(func() {
		b.cdn.mu.Lock()
		defer b.cdn.mu.Unlock()
		b.cdn.open--
		if b.pos < b.end {
			b.cdn.endedEarly++
		}
	})
	return nil
}

// While Ether reads ahead, a direct play keeps the speed of its own
// connections. One long background request must not hold what the player needs.
func TestPlaybackReserveLeavesDirectPlayItsConnections(t *testing.T) {
	const mbit = 1e6 / 8
	for name, tc := range map[string]struct {
		provider     string
		connections  int     // the owner's limit, 0 for automatic
		perConn      float64 // Mbit/s
		film         float64 // Mbit/s
		second       bool    // another viewer of the same file
		apart        bool    // or of another one
		other        bool    // Ether reads another film ahead on the same host
		download     bool    // somebody downloads another film from the same host
		jump         bool    // the player jumps inside the reserve
		requests     int     // at most
		keepsReserve bool    // no request ends early, but for the last of each reserve
	}{
		"slow connections":                 {provider: "realdebrid", perConn: 14, film: 28, requests: 28},
		"slow connections, TorBox":         {provider: "torbox", perConn: 14, film: 24, requests: 28},
		"after a jump":                     {provider: "realdebrid", perConn: 14, film: 28, jump: true, requests: 32},
		"two viewers of one file":          {provider: "realdebrid", perConn: 14, film: 18, second: true, requests: 40},
		"two viewers of two films, TorBox": {provider: "torbox", perConn: 14, film: 16.5, second: true, apart: true, requests: 50},
		"another film is read ahead":       {provider: "realdebrid", perConn: 14, film: 31, other: true, requests: 40},
		"another film is downloaded":       {provider: "realdebrid", perConn: 14, film: 28, download: true, requests: 100},
		"one connection":                   {provider: "realdebrid", connections: 1, perConn: 14, film: 12, requests: 12, keepsReserve: true},
		"connections faster than films":    {provider: "realdebrid", perConn: 60, film: 28, requests: 24, keepsReserve: true},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, testBlock, tc.provider)
			for _, p := range h.provs {
				p.files = movieFiles(laneFileSize)
			}
			h.cacheEverywhere(testHash)
			cfg := h.svc.Config()
			cfg.MaxConnections = tc.connections
			h.svc.UpdateConfig(cfg)
			raw, err := h.svc.Acquire(t.Context(), torrentRelease("lanes"))
			if err != nil {
				t.Fatal(err)
			}
			if tc.provider == "torbox" { // a real host name
				p, err := DecodePayload(raw)
				if err != nil {
					t.Fatal(err)
				}
				u, _ := url.Parse(p.URL)
				p.URL = strings.Replace(p.URL, u.Scheme+"://"+u.Host, "https://nexus-001.wnam.tb-cdn.io", 1)
				raw = p.Encode()
			}
			synctest.Test(t, func(t *testing.T) {
				cdn := &laneCDN{rate: tc.perConn * mbit, pieces: map[int64]bool{}}
				engine := newFixtureEngine(h.svc, EngineOptions{Inner: &fakeInner{}, Cache: newLaneCache(t), HedgeDelay: -1, HTTPClient: &http.Client{Transport: cdn}})
				ctx, cancel := context.WithCancel(t.Context())
				defer func() {
					cancel()
					engine.Close()
					time.Sleep(10 * time.Second) // requests in flight end
				}()
				play := func(id string, from int64) error {
					opened, err := engine.Open(ctx, id, raw)
					if err != nil {
						return err
					}
					defer opened.Close()
					src := opened.(*httpSource)
					src.SetPlaybackRate(int64(tc.film * mbit))
					window := new(core.WarmReadWindow)
					window.Observe(from)
					const span = 32 << 20
					buf := make([]byte, 512<<10)
					var reserve sync.WaitGroup
					defer reserve.Wait()
					stopReserve := func() {}
					defer func() { stopReserve() }()
					began := time.Now()
					for i := range int64(5) {
						rctx, done := src.WithDirectRange(ctx, from, span)
						for off := from; off < from+span; off += int64(len(buf)) {
							window.Observe(off)
							if n, err := src.ReadAtContext(rctx, buf, off); n != len(buf) {
								done()
								return fmt.Errorf("read %d bytes at %d: %w", n, off, err)
							}
							if buf[0] != laneByte(off) || buf[len(buf)-1] != laneByte(off+int64(len(buf))-1) {
								done()
								return fmt.Errorf("wrong bytes at %d", off)
							}
						}
						done()
						from += span
						if i == 0 {
							ahead, stop := context.WithCancel(ctx)
							stopReserve = stop
							start := from
							reserve.Go(func() { _, _ = src.PrefetchPlaybackRange(ahead, window, start, 256<<20) })
							time.Sleep(time.Second)
							began = time.Now()
						}
						if i == 2 && tc.jump {
							from += 40 << 20
						}
					}
					got := 4 * span / mbit / time.Since(began).Seconds()
					t.Logf("the player got %.1f Mbit/s", got)
					if got < tc.film {
						return fmt.Errorf("the player got %.1f Mbit/s, the film needs %.0f", got, tc.film)
					}
					return nil
				}
				if tc.other {
					opened, err := engine.Open(ctx, "other", raw)
					if err != nil {
						t.Fatal(err)
					}
					defer opened.Close()
					window := new(core.WarmReadWindow)
					window.Observe(1600 << 20)
					go func() { _, _ = opened.(*httpSource).PrefetchPlaybackRange(ctx, window, 1600<<20, 512<<20) }()
					time.Sleep(2 * time.Second)
				}
				if tc.download {
					opened, err := engine.Open(ctx, "other", raw)
					if err != nil {
						t.Fatal(err)
					}
					defer opened.Close()
					go func() {
						dctx, buf := core.WithDownloadRange(ctx), make([]byte, 256<<10)
						off := int64(1600 << 20)
						for ; ctx.Err() == nil && off+int64(len(buf)) < laneFileSize; off += int64(len(buf)) {
							if _, err := opened.(*httpSource).ReadAtContext(dctx, buf, off); err != nil {
								break
							}
						}
						t.Logf("the download got %d MB", off>>20-1600)
					}()
					time.Sleep(5 * time.Second)
				}
				var viewers sync.WaitGroup
				var failed atomic.Pointer[error]
				watch := func(id string, from int64) {
					viewers.Go(func() {
						if err := play(id, from); err != nil {
							failed.Store(&err)
						}
					})
				}
				watch("lanes", 64<<20)
				switch {
				case tc.apart:
					watch("other", 1600<<20)
				case tc.second:
					watch("lanes", 128<<20)
				}
				viewers.Wait()
				cdn.mu.Lock()
				defer cdn.mu.Unlock()
				if err := failed.Load(); err != nil {
					t.Error(*err)
				}
				if cdn.requests > tc.requests || tc.keepsReserve && cdn.endedEarly > 2 {
					t.Errorf("%d requests, %d ended early", cdn.requests, cdn.endedEarly)
				}
				if twice := cdn.sent - int64(len(cdn.pieces))<<15; twice > 16<<20 { // two lanes, while another one waits for its answer
					t.Errorf("%d KB fetched twice", twice>>10)
				}
				t.Logf("%d requests, %d ended early, at most %d connections", cdn.requests, cdn.endedEarly, cdn.mostOpen)
			})
		})
	}
}

// Blocks that arrive while a direct play takes the reserve back are neither
// lost nor replaced, and no reader is left waiting.
func TestReserveTakenBackWhileItsBlocksArrive(t *testing.T) {
	const size = 24 << 20
	h := newHarness(t, testBlock, "realdebrid")
	for _, p := range h.provs {
		p.files = movieFiles(laneFileSize)
	}
	h.cacheEverywhere(testHash)
	raw, err := h.svc.Acquire(t.Context(), torrentRelease("lanes"))
	if err != nil {
		t.Fatal(err)
	}
	cdn := &laneCDN{rate: 1e12, pieces: map[int64]bool{}}
	engine := newFixtureEngine(h.svc, EngineOptions{Inner: &fakeInner{}, Cache: newLaneCache(t), HedgeDelay: -1, BlockSize: testBlock, HTTPClient: &http.Client{Transport: cdn}})
	defer engine.Close()
	opened, err := engine.Open(t.Context(), "lanes", raw)
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	src := opened.(*httpSource)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var others, readers sync.WaitGroup
	others.Go(func() {
		for next := int64(0); ctx.Err() == nil; next = (next + 7) % (size / testBlock) {
			src.f.bmu.Lock()
			src.f.cutReserveLocked(next)
			src.f.bmu.Unlock()
		}
	})
	for viewer := range 3 {
		window := new(core.WarmReadWindow)
		readers.Go(func() {
			if viewer < 2 {
				if _, err := src.PrefetchPlaybackRange(ctx, window, 0, size); err != nil {
					t.Error(err)
				}
				return
			}
			rctx, done := src.WithDirectRange(ctx, 0, size)
			defer done()
			buf := make([]byte, testBlock)
			for off := int64(0); off < size; off += testBlock {
				if n, err := src.ReadAtContext(rctx, buf, off); n != len(buf) {
					t.Errorf("read %d bytes at %d: %v", n, off, err)
					return
				}
				for i := range buf {
					if buf[i] != laneByte(off+int64(i)) {
						t.Errorf("wrong byte at %d", off+int64(i))
						return
					}
				}
			}
		})
	}
	readers.Wait()
	cancel()
	others.Wait()
}

// laneCache keeps the tag of each block and makes its bytes again, so that a
// long film costs no memory. It refuses to be given wrong bytes.
type laneCache struct {
	*memCache
	t *testing.T
}

func newLaneCache(t *testing.T) laneCache { return laneCache{newMemCache(), t} }

func (c laneCache) Put(id string, seg int, data []byte) error {
	const tag = 8
	block := max(testBlock, 512<<10)
	if len(data)-tag == testBlock {
		block = testBlock
	}
	for i, b := range data[tag:] {
		if b != laneByte(int64(seg)*int64(block)+int64(i)) {
			c.t.Errorf("wrong bytes for block %d in the cache", seg)
			break
		}
	}
	return c.memCache.Put(id, seg, fmt.Appendf(data[:tag:tag], "%d %d", len(data)-tag, block))
}

func (c laneCache) Get(id string, seg int) ([]byte, bool) {
	kept, ok := c.memCache.Get(id, seg)
	if !ok {
		return nil, false
	}
	var n, block int64
	if _, err := fmt.Sscanf(string(kept[8:]), "%d %d", &n, &block); err != nil {
		c.t.Error(err)
		return nil, false
	}
	data := append(kept[:8:8], make([]byte, n)...)
	for i := range data[8:] {
		data[8+i] = laneByte(int64(seg)*block + int64(i))
	}
	return data, true
}

// laneRig opens one debrid file on a rebuilt server.
func laneRig(t *testing.T, provider string) (*Service, []byte) {
	t.Helper()
	h := newHarness(t, testBlock, provider)
	for _, p := range h.provs {
		p.files = movieFiles(laneFileSize)
	}
	h.cacheEverywhere(testHash)
	raw, err := h.svc.Acquire(t.Context(), torrentRelease("lanes"))
	if err != nil {
		t.Fatal(err)
	}
	h.media.Close() // its listener would keep the fake clock from moving
	return h.svc, raw
}

func laneRefusal(kind string) *http.Response {
	resp := &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{}}
	switch kind {
	case "429 for five minutes":
		resp.Header.Set("Retry-After", "300")
	case "broken connection":
		resp.StatusCode = 0
	}
	return resp
}

// A direct play asks for blocks that a reserve is bringing, and the server
// refuses. The film goes on with what the reserve brings.
func TestRefusedLaneLeavesTheReserve(t *testing.T) {
	for _, provider := range []string{"realdebrid", "torbox"} {
		for _, kind := range []string{"429 for five minutes", "429 without a time", "broken connection"} {
			t.Run(provider+", "+kind, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					svc, raw := laneRig(t, provider)
					cdn := &laneCDN{rate: 14e6 / 8, pieces: map[int64]bool{}, refuse: func(n int) *http.Response {
						if n == 1 {
							return nil // the reserve's request
						}
						return laneRefusal(kind)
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
					src.SetPlaybackRate(28e6 / 8)
					const from, piece = 64 << 20, 32 << 20
					window := new(core.WarmReadWindow)
					window.Observe(from)
					go func() { _, _ = src.PrefetchPlaybackRange(ctx, window, from, 256<<20) }()
					time.Sleep(time.Second)
					began := time.Now()
					buf := make([]byte, 512<<10)
					for start := int64(from); start < from+3*piece; start += piece {
						rctx, done := src.WithDirectRange(ctx, start, piece)
						for off := start; off < start+piece; off += int64(len(buf)) {
							if n, err := src.ReadAtContext(rctx, buf, off); n != len(buf) || buf[0] != laneByte(off) {
								t.Fatalf("read %d bytes %d MB after the start: %v", n, (off-from)>>20, err)
							}
						}
						done()
					}
					if got := 3 * piece * 8 / 1e6 / time.Since(began).Seconds(); got < 13 {
						t.Errorf("the reserve's connection brings 14 Mbit/s, the player got %.1f", got)
					}
				})
			})
		}
	}
}

// Whoever waits for a block of a reserve hears of it, also when a jump has
// taken the block off the list before a direct play ends the reserve.
func TestEndedReserveLeavesNobodyWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc, raw := laneRig(t, "realdebrid")
		cdn := &laneCDN{rate: 14e6 / 8, pieces: map[int64]bool{}}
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
		f := opened.(*httpSource).f
		const first = 100
		if _, started := f.startRun(core.WithReadOrigin(ctx, "playback.reserve", "resume"), first, 8, fetchPrefetch, false); !started {
			t.Fatal("no reserve")
		}
		f.bmu.Lock()
		waited := f.flights[first+5]
		f.bmu.Unlock()
		time.Sleep(50 * time.Millisecond)
		go func() { _, _ = f.block(ctx, first+5, fetchUrgent, 1, nil, nil) }()
		synctest.Wait()
		f.bmu.Lock()
		f.cutReserveLocked(first + 3)
		f.bmu.Unlock()
		select {
		case <-waited.done:
		case <-time.After(10 * time.Minute):
			t.Error("a viewer waits for ever")
		}
	})
}

// Several viewers of one file play, jump, pause and join each other's requests
// while reserves run and the server refuses requests and breaks connections.
// Every byte is right, nobody waits for ever, and nothing is left behind.
func TestReserveLanesAtRandom(t *testing.T) {
	for seed := range uint64(16) {
		synctest.Test(t, func(t *testing.T) {
			svc, raw := laneRig(t, []string{"realdebrid", "torbox"}[seed%2])
			cfg := svc.Config()
			cfg.MaxConnections = 2 + int(seed/2%4)
			if seed/8%2 == 1 {
				cfg.ChunkBytes = 8 << 20 // the owner's own request size
			}
			svc.UpdateConfig(cfg)
			var mu sync.Mutex
			faults := rand.New(rand.NewPCG(seed, 1))
			chance := func(p float64) bool {
				mu.Lock()
				defer mu.Unlock()
				return faults.Float64() < p
			}
			cdn := &laneCDN{rate: 14e6 / 8, pieces: map[int64]bool{}}
			cdn.refuse = func(int) *http.Response {
				if !chance(0.06) {
					return nil
				}
				kinds := []string{"429 without a time", "broken connection"}
				if chance(0.1) {
					kinds = []string{"429 for five minutes"}
				}
				mu.Lock()
				defer mu.Unlock()
				return laneRefusal(kinds[faults.IntN(len(kinds))])
			}
			cdn.breaks = func(int64) bool { return chance(0.0005) }
			engine := newFixtureEngine(svc, EngineOptions{Inner: &fakeInner{}, Cache: newLaneCache(t), HedgeDelay: -1, HTTPClient: &http.Client{Transport: cdn}})
			ctx, cancel := context.WithCancel(t.Context())
			var file *remoteFile
			var viewers sync.WaitGroup
			for n := range uint64(6) {
				rnd := rand.New(rand.NewPCG(seed, 2+n))
				opened, err := engine.Open(ctx, "lanes", raw)
				if err != nil {
					t.Fatal(err)
				}
				src := opened.(*httpSource)
				src.SetPlaybackRate(28e6 / 8)
				file = src.f
				viewers.Go(func() {
					defer src.Close()
					buf := make([]byte, 512<<10)
					read := func(ctx context.Context, off int64) {
						began := time.Now()
						n, err := src.ReadAtContext(ctx, buf, off)
						if took := time.Since(began); took > 5*time.Minute {
							t.Errorf("seed %d: a read at %d took %v", seed, off, took)
						}
						if n < len(buf) && err == nil {
							t.Errorf("seed %d: %d bytes at %d without an error", seed, n, off)
						}
						for i := range buf[:n] {
							if buf[i] != laneByte(off+int64(i)) {
								t.Fatalf("seed %d: wrong byte at %d", seed, off+int64(i))
							}
						}
						if err != nil {
							time.Sleep(3 * time.Second)
						}
					}
					for range 6 {
						time.Sleep(time.Duration(rnd.IntN(4000)) * time.Millisecond)
						at := int64(64+rnd.IntN(96)) << 20
						switch {
						case n < 2: // a reserve; some viewers leave in the middle
							ahead, stop := context.WithTimeout(ctx, time.Duration(5+rnd.IntN(60))*time.Second)
							_, _ = src.PrefetchPlaybackRange(ahead, new(core.WarmReadWindow), at, int64(8+rnd.IntN(120))<<20)
							stop()
						case n < 5: // a direct play
							span := int64(4+rnd.IntN(28)) << 20
							rctx, done := src.WithDirectRange(ctx, at, span)
							leaves := rnd.IntN(4) == 0
							for off := at; off < at+span && !(leaves && off > at+span/2); off += int64(len(buf)) {
								read(rctx, off)
							}
							done()
						default:
							read(ctx, at)
						}
					}
				})
			}
			viewers.Wait()
			cancel()
			time.Sleep(time.Minute)
			file.bmu.Lock()
			if len(file.flights) != 0 || file.runCount != 0 {
				t.Errorf("seed %d: %d blocks and %d requests are left behind", seed, len(file.flights), file.runCount)
			}
			file.bmu.Unlock()
			engine.Close()
			time.Sleep(10 * time.Second)
		})
	}
}

// The player is ahead of the reserve when the server begins to refuse. A
// reserve that is near brings the film. One that is far says when it will be
// near, so that another copy can play at once; without one the film goes on
// then.
func TestReserveBehindPlayerDuringRefusal(t *testing.T) {
	for _, tc := range []struct {
		name, provider string
		mbit           float64
		ahead          int64 // MB
		far            bool
	}{
		{"near", "realdebrid", 60, 48, false},
		{"near", "torbox", 60, 48, false},
		{"far", "realdebrid", 14, 48, true},
		{"far", "torbox", 14, 48, true},
	} {
		t.Run(tc.name+", "+tc.provider, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				svc, raw := laneRig(t, tc.provider)
				var refusing atomic.Bool
				cdn := &laneCDN{rate: tc.mbit * 1e6 / 8, pieces: map[int64]bool{}, refuse: func(int) *http.Response {
					if !refusing.Load() {
						return nil
					}
					return laneRefusal("429 for five minutes")
				}}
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
				src.SetPlaybackRate(28e6 / 8)
				const from = 64 << 20
				buf := make([]byte, 512<<10)
				window := new(core.WarmReadWindow)
				window.Observe(from)
				go func() { _, _ = src.PrefetchPlaybackRange(ctx, window, from, 256<<20) }()
				time.Sleep(2 * time.Second) // it is under way
				refusing.Store(true)
				// Something else on the host is refused first.
				if _, _, _, err := src.f.rangeGet(context.WithValue(ctx, fetchModeKey{}, fetchPrefetch), 1<<30, 1<<30+1023, false); !errors.Is(err, ErrRateLimited) {
					t.Fatalf("the server did not refuse: %v", err)
				}
				start := from + tc.ahead<<20
				src.f.bmu.Lock()
				src.f.tput = cdn.rate // as earlier reads have measured it
				src.f.bmu.Unlock()
				if tc.far {
					began := time.Now()
					_, err := src.ReadAtContext(ctx, buf, start)
					again := time.Until(core.SourceRetryAt(err))
					if !errors.Is(err, ErrRateLimited) || time.Since(began) > time.Second || again < 5*time.Second || again > 25*time.Second {
						t.Fatalf("after %s: %v, again in %s; want the refusal at once and a time when the reserve is near", time.Since(began), err, again)
					}
					time.Sleep(again)
				}
				for off := start; off < start+16<<20; off += int64(len(buf)) {
					if n, err := src.ReadAtContext(ctx, buf, off); n != len(buf) || buf[0] != laneByte(off) {
						t.Fatalf("read %d bytes %d MB ahead of the reserve's start: %v", n, (off-from)>>20, err)
					}
				}
			})
		})
	}
}
