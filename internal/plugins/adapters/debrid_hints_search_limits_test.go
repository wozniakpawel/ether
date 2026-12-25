package adapters

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/wasm"
)

type searchCaller struct {
	mu     sync.Mutex
	called []string
	pools  map[string]wasm.PoolStats
	fail   bool
	busy   bool          // a call is refused as busy before it starts
	block  chan struct{} // when set, a call waits for it (or ctx)
	enter  chan struct{} // when set, a call signals it on entry
}

func (c *searchCaller) Call(ctx context.Context, id string, req plugins.Request) (plugins.Response, error) {
	c.mu.Lock()
	c.called = append(c.called, id)
	block, enter, fail, busy := c.block, c.enter, c.fail, c.busy
	c.mu.Unlock()
	if !req.CacheHintSearch {
		return plugins.Response{}, errors.New("not a search-time ask")
	}
	if busy {
		return plugins.Response{}, fmt.Errorf("%w: %w", plugins.ErrBusy, wasm.ErrPoolBusy)
	}
	if enter != nil {
		enter <- struct{}{}
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return plugins.Response{}, ctx.Err()
		}
	}
	if fail {
		return plugins.Response{}, errors.New("timeout")
	}
	return plugins.Response{Status: 200, Body: []byte(`{"cached":{}}`)}, nil
}

func (c *searchCaller) PoolStats(id string) (wasm.PoolStats, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s, ok := c.pools[id]
	return s, ok
}

func (c *searchCaller) calls() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.called)
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

var searchCands = []debrid.CacheHintCandidate{{InfoHash: "abc", ProviderKinds: []string{"realdebrid"}}}

func newSearchHints(caller *searchCaller, clock *fakeClock, ids ...string) *DebridCacheHints {
	h := &DebridCacheHints{mgr: caller, active: map[string]bool{}, search: map[string]bool{}, now: clock.now,
		reserved: map[searchHintKey]time.Time{}, inFlight: map[string]bool{}, started: map[string]time.Time{}}
	for _, id := range ids {
		h.search[id] = true
	}
	return h
}

func (h *DebridCacheHints) askSearch(t *testing.T, key string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	h.SearchCacheHints(ctx, key, searchCands, func(map[string][]string) {})
}

// A plugin is asked about a title once in 30 minutes, misses and timeouts
// included, and starts at most one search-time ask every 5 seconds; a
// title skipped for the spacing is not reserved and is asked later.
func TestDebridCacheHintsSearchAsksOncePerTitle(t *testing.T) {
	caller := &searchCaller{}
	clock := &fakeClock{t: time.Unix(1_800_000_000, 0)}
	h := newSearchHints(caller, clock, "p")
	h.askSearch(t, "movie:1") // 1
	clock.add(time.Second)
	h.askSearch(t, "movie:2") // spacing: skipped, not reserved
	clock.add(10 * time.Second)
	h.askSearch(t, "movie:1") // reserved
	h.askSearch(t, "movie:2") // 2
	caller.mu.Lock()
	caller.fail = true
	caller.mu.Unlock()
	clock.add(6 * time.Second)
	h.askSearch(t, "movie:3") // 3, fails
	clock.add(6 * time.Second)
	h.askSearch(t, "movie:3") // a failed ask stays reserved
	if n := len(caller.calls()); n != 3 {
		t.Fatalf("asked %d times, want 3: %v", n, caller.calls())
	}
	clock.add(30 * time.Minute)
	h.askSearch(t, "movie:1") // 4: the reservation ran out
	if n := len(caller.calls()); n != 4 {
		t.Fatalf("asked %d times after the reservation ran out, want 4", n)
	}
}

// SearchReady follows the same rules without claiming anything: false for
// a title every plugin was asked about within 30 minutes (so the caller
// reads nothing), true for another title once the spacing has passed, and
// true again when the reservation runs out.
func TestDebridCacheHintsSearchReadyFollowsReservations(t *testing.T) {
	caller := &searchCaller{}
	clock := &fakeClock{t: time.Unix(1_800_000_000, 0)}
	h := newSearchHints(caller, clock, "p")
	if !h.SearchReady("movie:1") {
		t.Fatal("not ready before any ask")
	}
	if !h.SearchReady("movie:1") {
		t.Fatal("a readiness check claimed the plugin")
	}
	h.askSearch(t, "movie:1")
	clock.add(searchHintSpacing)
	if h.SearchReady("movie:1") || !h.SearchReady("movie:2") {
		t.Fatalf("ready movie:1 %v, movie:2 %v; want false, true", h.SearchReady("movie:1"), h.SearchReady("movie:2"))
	}
	clock.add(searchHintReserve)
	if !h.SearchReady("movie:1") {
		t.Fatal("not ready once the reservation ran out")
	}
	if n := len(caller.calls()); n != 1 {
		t.Fatalf("asked %d times, want 1", n)
	}
	if (*DebridCacheHints)(nil).SearchReady("movie:1") {
		t.Fatal("a nil hinter is ready")
	}
}

// While a search-time ask is in flight the plugin is skipped at once,
// never queued, even past the 5 s spacing.
func TestDebridCacheHintsSearchOneInFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		caller := &searchCaller{block: make(chan struct{}), enter: make(chan struct{}, 1)}
		clock := &fakeClock{t: time.Unix(1_800_000_000, 0)}
		h := newSearchHints(caller, clock, "p")
		done := make(chan struct{})
		go func() {
			defer close(done)
			h.askSearch(t, "movie:1")
		}()
		<-caller.enter
		clock.add(10 * time.Second)
		start := time.Now()
		h.askSearch(t, "movie:2")
		if took := time.Since(start); took != 0 {
			t.Fatalf("waited %v behind an ask in flight", took)
		}
		close(caller.block)
		<-done
		if n := len(caller.calls()); n != 1 {
			t.Fatalf("asked %d times while one ask was in flight", n)
		}
		caller.mu.Lock()
		caller.enter = nil
		caller.mu.Unlock()
		h.askSearch(t, "movie:2")
		if n := len(caller.calls()); n != 2 {
			t.Fatalf("not asked once the first ask ended (%d calls)", n)
		}
	})
}

// Concurrent searches for one title ask the plugin once.
func TestDebridCacheHintsSearchConcurrentOpensCoalesce(t *testing.T) {
	caller := &searchCaller{}
	clock := &fakeClock{t: time.Unix(1_800_000_000, 0)}
	h := newSearchHints(caller, clock, "p", "q")
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() { h.askSearch(t, "movie:1") })
	}
	wg.Wait()
	got := caller.calls()
	slices.Sort(got)
	if !slices.Equal(got, []string{"p", "q"}) {
		t.Fatalf("asked %v, want each plugin once", got)
	}
}

// A plugin whose pool is busy is skipped without a reservation or a start.
func TestDebridCacheHintsSearchSkipsBusyPool(t *testing.T) {
	caller := &searchCaller{pools: map[string]wasm.PoolStats{"p": {Size: 2, InUse: 2}}}
	clock := &fakeClock{t: time.Unix(1_800_000_000, 0)}
	h := newSearchHints(caller, clock, "p")
	h.askSearch(t, "movie:1")
	if n := len(caller.calls()); n != 0 {
		t.Fatalf("busy plugin asked %d times", n)
	}
	caller.mu.Lock()
	caller.pools = nil
	caller.mu.Unlock()
	h.askSearch(t, "movie:1")
	if n := len(caller.calls()); n != 1 {
		t.Fatalf("asked %d times once the pool was free, want 1", n)
	}
}

// The reservations are bounded: old ones make room for new titles.
func TestDebridCacheHintsSearchReservationsBounded(t *testing.T) {
	caller := &searchCaller{}
	clock := &fakeClock{t: time.Unix(1_800_000_000, 0)}
	h := newSearchHints(caller, clock, "p")
	for i := range maxSearchHintReservations + 50 {
		clock.add(searchHintSpacing)
		h.askSearch(t, fmt.Sprint("movie:", i))
	}
	h.mu.Lock()
	n := len(h.reserved)
	h.mu.Unlock()
	if n > maxSearchHintReservations {
		t.Fatalf("%d reservations kept, want at most %d", n, maxSearchHintReservations)
	}
	if got := len(caller.calls()); got != maxSearchHintReservations+50 {
		t.Fatalf("asked %d times, want every new title", got)
	}
}

// A plugin that turns out busy when called (its handler never ran) keeps
// no claim: the title is asked about on the next search, without waiting
// for the reservation or the spacing.
func TestDebridCacheHintsSearchBusyReleasesClaim(t *testing.T) {
	caller := &searchCaller{busy: true}
	clock := &fakeClock{t: time.Unix(1_800_000_000, 0)}
	h := newSearchHints(caller, clock, "p")
	h.askSearch(t, "movie:1")
	h.mu.Lock()
	_, reserved := h.reserved[searchHintKey{"p", "movie:1"}]
	inFlight, started := h.inFlight["p"], !h.started["p"].IsZero()
	h.mu.Unlock()
	if reserved || inFlight || started {
		t.Fatalf("the busy plugin kept its claim: reserved %v, in flight %v, started %v", reserved, inFlight, started)
	}
	if !h.SearchReady("movie:1") {
		t.Fatal("not ready after a busy refusal")
	}
	caller.mu.Lock()
	caller.busy = false
	caller.mu.Unlock()
	h.askSearch(t, "movie:1")
	if n := len(caller.calls()); n != 2 {
		t.Fatalf("asked %d times, want the busy ask and the retry", n)
	}
	if h.SearchReady("movie:1") {
		t.Fatal("ready again right after the retry ran")
	}
}

// At the bound every reservation is still live (twelve plugins, 342
// titles five seconds apart): no live one is dropped, so no title is
// asked about twice within 30 minutes, and no plugin is asked about a new
// title until a reservation runs out; SearchReady agrees.
func TestDebridCacheHintsSearchFullReservationsRefuse(t *testing.T) {
	caller := &searchCaller{}
	clock := &fakeClock{t: time.Unix(1_800_000_000, 0)}
	var ids []string
	for i := range 12 {
		ids = append(ids, fmt.Sprintf("p%02d", i))
	}
	h := newSearchHints(caller, clock, ids...)
	for i := range 342 {
		h.askSearch(t, fmt.Sprint("movie:", i))
		clock.add(searchHintSpacing)
	}
	h.mu.Lock()
	n := len(h.reserved)
	h.mu.Unlock()
	if n != maxSearchHintReservations || len(caller.calls()) != maxSearchHintReservations {
		t.Fatalf("%d reservations, %d asks; want both %d", n, len(caller.calls()), maxSearchHintReservations)
	}
	for _, key := range []string{"movie:0", "movie:340", "movie:new"} {
		if h.SearchReady(key) {
			t.Fatalf("%s ready at the bound", key)
		}
		h.askSearch(t, key)
	}
	if got := len(caller.calls()); got != maxSearchHintReservations {
		t.Fatalf("asked %d times at the bound, want no more", got)
	}
	clock.add(searchHintReserve - 341*searchHintSpacing)
	if !h.SearchReady("movie:new") {
		t.Fatal("not ready once the first reservations ran out")
	}
	h.askSearch(t, "movie:new")
	if got := len(caller.calls()); got == maxSearchHintReservations {
		t.Fatal("not asked once the first reservations ran out")
	}
}
