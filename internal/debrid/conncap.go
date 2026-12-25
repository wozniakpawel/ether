package debrid

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/safefetch"
)

// Keep a conservative shared ceiling across primary and hedge pools. TorBox
// recommends at most four connections, while other providers may impose
// host-specific limits. No operator tuning is needed.
const defaultHostConnections = 4

const resetCooldown = 3 * time.Minute

// connCap counts open connections per dial address and makes a dial wait,
// after asking the transports to drop idle connections, rather than exceed
// the limit. A dial that waits only for its spacing leaves them alone.
type connCap struct {
	limit     int
	closeIdle func()
	log       *slog.Logger

	now func() time.Time

	mu       sync.Mutex
	open     map[string]int
	nextDial map[string]time.Time
	dialGap  time.Duration
	reduced  map[string]time.Time // addr -> end of its reduced-cap cooldown
	freed    chan struct{}        // closed and replaced whenever admission changes
	waiters  map[string][]*dialWaiter
}

func newConnCap(limit int) *connCap {
	return &connCap{limit: limit, now: time.Now, open: map[string]int{}, nextDial: map[string]time.Time{}, reduced: map[string]time.Time{}, freed: make(chan struct{}), waiters: map[string][]*dialWaiter{}}
}

// torBoxCDNHost reports a host name of TorBox's CDN. Its regions use several
// endings: tb-cdn.io, .st, .cx, .pw and .earth.
func torBoxCDNHost(host string) bool {
	labels := strings.Split(strings.ToLower(strings.TrimSuffix(host, ".")), ".")
	n := len(labels) - 2
	return n >= 1 && labels[n] == "tb-cdn" && !slices.Contains(labels, "")
}

// torBoxCDNRegion is the region a CDN host name states ("SOCE"), or "unknown".
// It is the last word before tb-cdn that has only letters: nexus-001.soce.tb-cdn.io.
func torBoxCDNRegion(host string) string {
	labels := strings.Split(strings.ToUpper(strings.TrimSuffix(host, ".")), ".")
	if region := labels[max(0, len(labels)-3)]; torBoxCDNHost(host) && region != "NEXUS" && strings.Trim(region, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") == "" {
		return region
	}
	return "unknown"
}

// limitLocked is addr's effective cap and, while it is reduced, when the
// reduction ends.
func (c *connCap) limitLocked(addr string) (int, time.Time) {
	limit := c.limit
	until, ok := c.reduced[addr]
	if !ok {
		return limit, time.Time{}
	}
	if !c.now().Before(until) {
		delete(c.reduced, addr)
		if c.log != nil {
			c.log.Info("media host connection cap restored", "host", addr, "limit", limit)
		}
		return limit, time.Time{}
	}
	return 1, until
}

// reduce lowers addr's cap for resetCooldown; further resets extend it.
// Open connections are left alone; new dials wait under the lower cap.
func (c *connCap) reduce(addr string) {
	if addr == "" {
		return
	}
	c.mu.Lock()
	_, already := c.reduced[addr]
	c.reduced[addr] = c.now().Add(resetCooldown)
	lim, _ := c.limitLocked(addr)
	c.mu.Unlock()
	if !already && c.log != nil {
		c.log.Warn("media host connection cap reduced", "host", addr, "limit", lim, "cooldown", resetCooldown)
	}
}

type dialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

func (c *connCap) wrap(next dialFunc) dialFunc {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		key := safefetch.OriginalDialAddress(ctx, addr)
		if err := c.acquire(ctx, key); err != nil {
			return nil, err
		}
		conn, err := next(ctx, network, addr)
		if err != nil {
			c.release(key)
			return nil, err
		}
		return &cappedConn{Conn: conn, release: func() { c.release(key) }}, nil
	}
}

// hedgeDialKey keeps speculative duplicate dials on the paced path even when
// they inherit a foreground request's priority.
type hedgeDialKey struct{}

// readAheadDialKey carries a live, bounded buffer check only to dial admission.
// It does not promote speculative requests to hedges or change host caps.
type readAheadDialKey struct{}

type speedDialKey struct{}

var errSpeedDialBusy = errors.New("debrid: no spare media dial slot")

func dialUrgent(ctx context.Context) bool {
	if gateUrgent(ctx) {
		return true
	}
	refill, _ := ctx.Value(readAheadDialKey{}).(func() bool)
	return refill != nil && refill()
}

type dialWaiter struct {
	urgent  func() bool
	hedge   bool
	granted bool
}

// Equal-priority dials with the same spacing policy keep FIFO order. Background
// dials resume after the foreground queue drains; open connections stay put.
func (c *connCap) acquire(ctx context.Context, addr string) error {
	if ctx.Value(speedDialKey{}) != nil {
		return c.trySpeedDial(ctx, addr)
	}
	w := &dialWaiter{urgent: func() bool { return dialUrgent(ctx) }, hedge: ctx.Value(hedgeDialKey{}) != nil}
	c.mu.Lock()
	c.waiters[addr] = append(c.waiters[addr], w)
	c.signalLocked()
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		q := c.waiters[addr]
		for i, other := range q {
			if other == w {
				q = append(q[:i], q[i+1:]...)
				break
			}
		}
		if len(q) == 0 {
			delete(c.waiters, addr)
		} else {
			c.waiters[addr] = q
		}
		c.signalLocked()
		c.mu.Unlock()
	}()
	asked := false
	began := time.Now()
	waited := false
	defer func() {
		if waited {
			recordCapWait(ctx, began)
		}
	}()
	lim := c.limit
	defer func() {
		if wait := time.Since(began); wait > 250*time.Millisecond && c.log != nil {
			c.log.Info("media connection waited for the host cap", "host", addr, "wait", wait, "limit", lim)
		}
	}()
	for {
		c.mu.Lock()
		if w.granted {
			c.mu.Unlock()
			return nil
		}
		if err := ctx.Err(); err != nil {
			c.mu.Unlock()
			return err
		}
		var until time.Time
		lim, until = c.limitLocked(addr)
		// Any awake waiter can grant the selected dial. Priority may change
		// while that dial sleeps; progress cannot depend on it waking itself.
		q := c.waiters[addr]
		if c.open[addr] < lim {
			pick := 0
			for i, candidate := range q {
				if candidate.urgent() {
					pick = i
					break
				}
			}
			// A paced hedge must not hold an exempt playhead dial behind it.
			if until.IsZero() && c.now().Before(c.nextDial[addr]) && q[pick].hedge {
				for i, candidate := range q {
					if !candidate.hedge && candidate.urgent() {
						pick = i
						break
					}
				}
			}
			chosen := q[pick]
			// Spacing was introduced with the conservative CDN cap and reset/
			// refusal recovery. Keep it for speculation and troubled hosts, but
			// let playhead reads refill immediately after open, seek or early
			// close: serial handshakes can otherwise exhaust the audio reserve.
			// Every dial still owns a slot under the effective host cap, and
			// even an exempt dial pushes the next background dial back one gap.
			foreground := chosen.urgent() && !chosen.hedge && until.IsZero()
			if foreground || !c.now().Before(c.nextDial[addr]) {
				c.waiters[addr] = append(q[:pick:pick], q[pick+1:]...)
				chosen.granted = true
				c.open[addr]++
				if c.dialGap > 0 {
					c.nextDial[addr] = c.now().Add(c.dialGap)
				}
				c.signalLocked()
				if chosen == w {
					c.mu.Unlock()
					return nil
				}
			}
		}
		// A spare slot gets a timer even when another waiter is currently
		// selected. When it expires we can grant a newly promoted sleeper.
		if c.open[addr] < lim {
			until = c.nextDial[addr]
		}
		waited = true
		full := c.open[addr] >= lim
		freed := c.freed
		c.mu.Unlock()
		if full && !asked && c.closeIdle != nil {
			// Idle keep-alives are the cheapest connections to give back. A
			// dial that only waits for its spacing needs no slot: closing
			// them for it makes the next requests dial again too.
			asked = true
			go c.closeIdle()
		}
		var restored <-chan time.Time
		var t *time.Timer
		if !until.IsZero() {
			// Wake for dial spacing or cap restoration, even if nothing closes.
			t = time.NewTimer(until.Sub(c.now()))
			restored = t.C
		}
		select {
		case <-freed:
		case <-restored:
		case <-ctx.Done():
			if t != nil {
				t.Stop()
			}
			continue // recheck a grant racing with cancellation under c.mu
		}
		if t != nil {
			t.Stop()
		}
	}
}

// A diagnostic may reuse an idle socket or dial a genuinely free slot.
// It cannot join the playback dial queue or ask the transport to close idle sockets.
func (c *connCap) trySpeedDial(ctx context.Context, addr string) error {
	for {
		c.mu.Lock()
		if err := ctx.Err(); err != nil {
			c.mu.Unlock()
			return err
		}
		lim, _ := c.limitLocked(addr)
		if c.open[addr] >= lim || len(c.waiters[addr]) > 0 {
			c.mu.Unlock()
			return errSpeedDialBusy
		}
		now := c.now()
		delay := c.nextDial[addr].Sub(now)
		if delay <= 0 {
			c.open[addr]++
			if c.dialGap > 0 {
				c.nextDial[addr] = now.Add(c.dialGap)
			}
			c.mu.Unlock()
			return nil
		}
		c.mu.Unlock()
		// Dial spacing still applies. Recheck capacity after the pause.
		if err := sleep(ctx, delay); err != nil {
			return err
		}
	}
}

func (c *connCap) release(addr string) {
	c.mu.Lock()
	if c.open[addr] <= 1 {
		delete(c.open, addr)
	} else {
		c.open[addr]--
	}
	c.signalLocked()
	c.mu.Unlock()
}

// wake re-evaluates queued dials after playhead progress or demand promotion.
func (c *connCap) wake() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.signalLocked()
	c.mu.Unlock()
}

func (c *connCap) signalLocked() {
	close(c.freed)
	c.freed = make(chan struct{})
}

// Reserve headroom for real reads, including connections in both pools.
func (c *connCap) hedgeAllowed(addr string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	limit, _ := c.limitLocked(addr)
	return limit > 1 && c.open[addr] < limit-1
}

type cappedConn struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *cappedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.release)
	return err
}

// current is addr's effective cap and, while it is reduced, when the
// reduction ends.
func (c *connCap) current(addr string) (int, time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.limitLocked(addr)
}

// hostGate admits media requests to a host up to its connection cap, held
// until the response body is closed. The dial cap alone cannot order
// waiters: the transport hands a connection that turns idle to whichever
// request asked first, so a queued read-ahead could take it ahead of the
// playback read that is stalling a viewer. The gate decides instead: a
// waiting urgent read goes before every queued read-ahead and prefetch,
// and requests of equal priority keep their order.
type hostGate struct {
	limit func(addr string) (int, time.Time)
	now   func() time.Time
	log   *slog.Logger

	mu         sync.Mutex
	busy       map[string]int
	waiters    map[string][]*gateWaiter
	foreground map[string]int
	drains     map[string]map[*drainLease]struct{}
	active     map[string]map[*gateWaiter]struct{}
	// Of each host: downloads that hold a slot, and when somebody last read a
	// film from it for which one connection is not clearly faster.
	downloads map[string]int
	slowFilm  map[string]time.Time
}

// slowFilmWindow is how long such a film counts as watched after a read. A
// player or an encoder with enough in hand pauses that long.
const slowFilmWindow = 30 * time.Second

// watchesSlowFilm notes a read of such a film.
func (g *hostGate) watchesSlowFilm(addr string) {
	if g == nil || addr == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.slowFilm == nil {
		g.slowFilm = map[string]time.Time{}
	}
	g.slowFilm[addr] = g.now()
}

// heldLocked reports a download that has to wait: while somebody watches a film
// that needs several connections, all downloads together get one.
func (g *hostGate) heldLocked(addr string, w *gateWaiter) bool {
	return w.read.download && g.downloads[addr] > 0 && g.now().Sub(g.slowFilm[addr]) < slowFilmWindow
}

// countLocked keeps the number of downloads that hold a slot.
func (g *hostGate) countLocked(addr string, w *gateWaiter, by int) {
	if !w.read.download {
		return
	}
	if g.downloads == nil {
		g.downloads = map[string]int{}
	}
	if g.downloads[addr] += by; g.downloads[addr] <= 0 {
		delete(g.downloads, addr)
	}
}

type gateWaiter struct {
	urgent  func() bool // evaluated at grant time: a warm-up can turn into Play
	ready   chan struct{}
	granted bool
	preempt context.CancelFunc
	read    gateRead
}

type gateReadKey struct{}

// gateRead says what a request is for, so that the right one gives way.
type gateRead struct {
	file  any   // whatever is one per open file
	start int64 // where in the file
	ahead bool  // a player's own next pieces, not a reserve, a warm-up or a download
	near  bool  // the reserve of this file brings it soon as well

	download bool // of the original file, to a device
}

func gateReadOf(ctx context.Context, file any, start int64) gateRead {
	mode, _ := ctx.Value(fetchModeKey{}).(fetchMode)
	lane, _ := ctx.Value(directLaneKey{}).(*directLane)
	download := core.DownloadRange(ctx)
	return gateRead{file: file, start: start, near: lane != nil && lane.near, ahead: mode == fetchReadAhead && !download, download: download}
}

// before reports that a gives its connection up rather than b when a request
// of file waits: first what nobody waits for in another film, then the reserve
// of this one. What players need next goes last, the waiting player's own
// before another one's, and of a film the farthest piece.
func (a gateRead) before(b gateRead, file any) bool {
	rank := func(r gateRead) int {
		switch {
		case r.ahead && r.file == file:
			return 2
		case r.ahead:
			return 3
		case r.file == file:
			return 1
		}
		return 0
	}
	if x, y := rank(a), rank(b); x != y {
		return x < y
	}
	return a.file == b.file && a.start > b.start
}

func newHostGate(c *connCap) *hostGate {
	return &hostGate{limit: c.current, now: func() time.Time { return c.now() }, busy: map[string]int{}, waiters: map[string][]*gateWaiter{}}
}

// A drain owns its connection normally, but may keep it only while no
// foreground request is entering admission. Cancellation aborts the HTTP
// body; neither the request gate nor the physical connection cap is bypassed.
type drainLease struct{ cancel context.CancelFunc }

func (g *hostGate) beginForeground(addr string) func() {
	if g == nil {
		return func() {}
	}
	g.mu.Lock()
	if g.foreground == nil {
		g.foreground = make(map[string]int)
	}
	g.foreground[addr]++
	var cancel []context.CancelFunc
	for d := range g.drains[addr] {
		cancel = append(cancel, d.cancel)
	}
	g.mu.Unlock()
	for _, stop := range cancel {
		stop()
	}
	return func() {
		g.mu.Lock()
		g.foreground[addr]--
		if g.foreground[addr] == 0 {
			delete(g.foreground, addr)
		}
		g.mu.Unlock()
	}
}

// wanted reports requests waiting for a slot to addr. While the server refuses
// some, a connection that delivers is worth more than one that is free.
func (g *hostGate) wanted(addr string) bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	_, reduced := g.limit(addr)
	return reduced.IsZero() && slices.ContainsFunc(g.waiters[addr], func(w *gateWaiter) bool { return !g.heldLocked(addr, w) })
}

func (g *hostGate) tryDrain(addr string, cancel context.CancelFunc) (func(), bool) {
	if g == nil {
		return nil, false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.foreground[addr] > 0 {
		return nil, false
	}
	if g.drains == nil {
		g.drains = make(map[string]map[*drainLease]struct{})
	}
	if g.drains[addr] == nil {
		g.drains[addr] = make(map[*drainLease]struct{})
	}
	d := &drainLease{cancel: cancel}
	g.drains[addr][d] = struct{}{}
	return func() {
		g.mu.Lock()
		delete(g.drains[addr], d)
		if len(g.drains[addr]) == 0 {
			delete(g.drains, addr)
		}
		g.mu.Unlock()
	}, true
}

// acquire waits for a request slot to addr. urgent reports whether a viewer
// is waiting on this request; it is consulted again whenever a slot frees.
func (g *hostGate) acquire(ctx context.Context, addr string, urgent func() bool, preempt ...context.CancelFunc) (func(), error) {
	if g == nil || addr == "" {
		return func() {}, nil
	}
	began := time.Now()
	w := &gateWaiter{urgent: urgent, ready: make(chan struct{})}
	if len(preempt) > 0 {
		w.preempt = preempt[0]
	}
	w.read, _ = ctx.Value(gateReadKey{}).(gateRead)
	g.mu.Lock()
	lim, until := g.limit(addr)
	if err := ctx.Err(); err != nil {
		g.mu.Unlock()
		return nil, err
	}
	if g.busy[addr] < lim && len(g.waiters[addr]) == 0 && !g.heldLocked(addr, w) {
		g.busy[addr]++
		g.trackLocked(addr, w)
		g.mu.Unlock()
		return g.trackedReleaser(addr, w), nil
	}
	g.waiters[addr] = append(g.waiters[addr], w)
	g.dispatchLocked(addr)
	if !w.granted {
		defer recordCapWait(ctx, began)
	}
	// An admitted warm body must yield too; queue priority alone cannot free
	// a host whose slots are all occupied by background work.
	if !w.granted && urgent() && !g.heldLocked(addr, w) {
		var yields *gateWaiter
		for active := range g.active[addr] {
			if !until.IsZero() && w.read.near && active.read.file == w.read.file && !active.read.ahead {
				continue // while the server refuses, the reserve that delivers stays
			}
			if active.preempt != nil && !active.urgent() && (yields == nil || active.read.before(yields.read, w.read.file)) {
				yields = active
			}
		}
		if yields != nil {
			yields.preempt()
			yields.preempt = nil
		}
	}
	g.mu.Unlock()
	defer func() {
		if wait := time.Since(began); wait > 250*time.Millisecond && g.log != nil {
			g.log.Info("media request waited for the host cap", "host", addr, "wait", wait, "limit", lim, "urgent", urgent())
		}
	}()
	for {
		var restored <-chan time.Time
		var t *time.Timer
		if !until.IsZero() {
			// A reduced cap rises when its cooldown ends, even if nothing
			// releases a slot.
			t = time.NewTimer(max(0, until.Sub(g.now())))
			restored = t.C
		}
		select {
		case <-w.ready:
			if t != nil {
				t.Stop()
			}
			return g.trackedReleaser(addr, w), nil
		case <-restored:
			g.mu.Lock()
			g.dispatchLocked(addr)
			lim, until = g.limit(addr)
			g.mu.Unlock()
		case <-ctx.Done():
			if t != nil {
				t.Stop()
			}
			g.mu.Lock()
			if w.granted {
				g.countLocked(addr, w, -1)
				delete(g.active[addr], w)
				if len(g.active[addr]) == 0 {
					delete(g.active, addr)
				}
				g.mu.Unlock()
				g.release(addr)
			} else {
				q := g.waiters[addr]
				for i, o := range q {
					if o == w {
						g.waiters[addr] = append(q[:i:i], q[i+1:]...)
						break
					}
				}
				if len(g.waiters[addr]) == 0 {
					delete(g.waiters, addr)
				}
				g.mu.Unlock()
			}
			return nil, ctx.Err()
		}
	}
}

// tryAcquire takes a spare slot without queueing (speculative hedges).
func (g *hostGate) tryAcquire(addr string) (func(), bool) {
	if g == nil || addr == "" {
		return func() {}, true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	lim, _ := g.limit(addr)
	if g.busy[addr] >= lim || len(g.waiters[addr]) > 0 {
		return nil, false
	}
	g.busy[addr]++
	return g.releaser(addr), true
}

// trySpeedTest takes a spare request slot without joining the playback queue.
func (g *hostGate) trySpeedTest(addr string, stop context.CancelFunc, reserve int) (release func(), spareOnly bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	lim, _ := g.limit(addr)
	busy := g.busy[addr]
	if busy >= lim-reserve || len(g.waiters[addr]) > 0 {
		return nil, true
	}
	w := &gateWaiter{urgent: func() bool { return false }, preempt: stop}
	g.busy[addr]++
	g.trackLocked(addr, w)
	return g.trackedReleaser(addr, w), busy > 0 || reserve > 0
}

func (g *hostGate) releaser(addr string) func() {
	var once sync.Once
	return func() { once.Do(func() { g.release(addr) }) }
}

func (g *hostGate) release(addr string) {
	g.mu.Lock()
	if g.busy[addr] <= 1 {
		delete(g.busy, addr)
	} else {
		g.busy[addr]--
	}
	g.dispatchLocked(addr)
	g.mu.Unlock()
}

// dispatchLocked grants free slots: the oldest urgent waiter first, else
// the oldest waiter.
func (g *hostGate) dispatchLocked(addr string) {
	lim, _ := g.limit(addr)
	for g.busy[addr] < lim {
		q := g.waiters[addr]
		if len(q) == 0 {
			break
		}
		pick := -1
		for i, w := range q {
			if g.heldLocked(addr, w) {
				continue
			}
			if urgent := w.urgent(); urgent || pick < 0 {
				pick = i
				if urgent {
					break
				}
			}
		}
		if pick < 0 {
			break
		}
		w := q[pick]
		q = append(q[:pick:pick], q[pick+1:]...)
		if len(q) == 0 {
			delete(g.waiters, addr)
		} else {
			g.waiters[addr] = q
		}
		g.busy[addr]++
		g.trackLocked(addr, w)
		w.granted = true
		close(w.ready)
	}
}

func (g *hostGate) trackLocked(addr string, w *gateWaiter) {
	g.countLocked(addr, w, 1)
	if w.preempt == nil {
		return
	}
	if g.active == nil {
		g.active = make(map[string]map[*gateWaiter]struct{})
	}
	if g.active[addr] == nil {
		g.active[addr] = make(map[*gateWaiter]struct{})
	}
	g.active[addr][w] = struct{}{}
}
func (g *hostGate) trackedReleaser(addr string, w *gateWaiter) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			g.countLocked(addr, w, -1)
			delete(g.active[addr], w)
			if len(g.active[addr]) == 0 {
				delete(g.active, addr)
			}
			g.mu.Unlock()
			g.release(addr)
		})
	}
}
