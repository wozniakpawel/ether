package usenet

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/logredact"
)

// pool holds the connections of one provider. At most target() connections
// exist at any time (cfg.Connections, or this node's share of them in a
// cluster): every connection is either idle or held by the request that
// owns one of the priority semaphore's slots, and new connections are only
// dialled by a slot holder when no idle one is left. After the target
// shrinks, connections above it close as they are returned.
type pool struct {
	bodyMu               sync.Mutex
	bodyWG               sync.WaitGroup
	bodyQueue            [numPriorities][]*bodyFlight
	bodyWorkers          [numPriorities]int
	bodyClaimed          [numPriorities]int // workers holding a dequeued flight
	bodyFlights          map[bodyKey]*bodyFlight
	bodyAdmission        *prioSem
	bodySpillClaims      atomic.Int32
	raisedBodies         int           // registered raised flights, guarded by bodyMu
	raisedChanged        chan struct{} // closed on completion or capacity changes
	bodyBatches          atomic.Int64
	bodyPipelined        atomic.Int64
	speculativeBodyUntil atomic.Int64
	lastPlaybackTimeout  atomic.Int64
	key                  string // unique per pool instance (provider id + generation)
	cfg                  config.UsenetProvider
	sockets              *socketBudget
	socketOwner          socketOwner
	dialGen              uint64 // fetcher dial generation; a bump drops warm connections
	o                    *Options
	addrs                *addrPlan
	log                  *slog.Logger
	sem                  *prioSem
	brk                  *breaker
	statTrust            *statTrust
	tlsSessions          tls.ClientSessionCache
	// backboneName is the live backbone name (backbone.go). cfg.Backbone
	// can be stale: a backbone-only edit reuses the pool.
	backboneName atomic.Pointer[string]

	mu       sync.Mutex
	warmMu   sync.Mutex
	idle     []*Conn       // LIFO: the most recently used connection is reused first
	idleWake chan struct{} // closed and replaced when idle transitions 0 -> 1
	live     int           // idle + in use + being dialled
	closed   bool
	// size is the configured connection count; limit is what the server
	// was learned to allow (see limit.go), which can hold the semaphore
	// below it.
	size  int
	limit connLimit
	// resizeMu serializes computing and applying the semaphore size.
	resizeMu sync.Mutex
	// Warm-floor background redial state (guarded by mu): at most one
	// warmLoop runs at a time, and after a failed dial it waits until
	// warmNext (exponential backoff) before trying again.
	warmActive bool
	warmFails  int
	warmNext   time.Time
	// share, when positive, is this node's part of size in a cluster (the
	// account's connection limit is divided among live nodes).
	share int
	// prefetchFraction is the share of the semaphore PriorityPrefetch may
	// hold (Options.PrefetchFraction; Fetcher.UpdateConfig changes it).
	prefetchFraction float64

	// minIdle is this pool's effective warm floor setting (per-provider
	// override or the fetcher-wide value); negative disables the floor.
	minIdle atomic.Int32

	ctx         context.Context // cancelled by close; parent of background dials
	cancel      context.CancelFunc
	abortCtx    context.Context // cancelled only when aborting active BODY work
	abortCancel context.CancelFunc
	stop        chan struct{}
	wg          sync.WaitGroup

	bytes         atomic.Int64
	articles      atomic.Int64
	misses        atomic.Int64
	backfillSaves atomic.Int64
	spillovers    atomic.Int64 // requests served here because higher tiers were saturated
	bodyMisses    atomic.Int64
	bodyTakedowns atomic.Int64
	errs          atomic.Int64
	dials         atomic.Int64
	connSeq       atomic.Int64
	tcpTime       atomic.Int64
	tlsTime       atomic.Int64
	greetingTime  atomic.Int64
	authTime      atomic.Int64
	statBatches   atomic.Int64
	statBatchTime atomic.Int64
	statLimiter   statLimiter
	// statPipe learns whether this provider answers a pipelined STAT batch
	// together or one command after another (statDepth).
	statPipe statPipeGate
	// retention is this provider's learned article retention (retention.go).
	retention     retentionModel
	bgRedials     atomic.Int64 // connections dialled by the floor janitor
	redialFails   atomic.Int64 // failed background redials
	limitRefusals atomic.Int64 // dials refused as over the server's connection limit
	// teardownRefusals are refusals explained by sockets the server may
	// still be counting after we closed them (limit.go), retried rather
	// than learned.
	teardownRefusals atomic.Int64

	latMu    sync.Mutex
	latency  ewma // command round trip
	fetching ewma // whole article
	// solo holds the newest first replies of BODY batches (later pipelined
	// replies include the earlier transfers in both times); soloNext is the
	// slot the next one overwrites.
	solo     [readAheadGateSamples]soloSample
	soloNext int
	pipeOpen bool // read-ahead pipelining gate, with hysteresis
	liveLat  latencyWindow

	// firstByte is the first body line of an unpipelined BODY: how soon an
	// article's bytes start to arrive, beside fetching (all of them).
	firstByte ewma

	// onBatchStarted, set only by tests, runs once a BODY batch is on the wire.
	onBatchStarted func()

	// Head-of-line hedges this provider served for another stalled live fetch.
	hedges      atomic.Int64
	hedgeWins   atomic.Int64
	hedgeLosses atomic.Int64
	hedgeWaste  atomic.Int64
}

type ewma struct {
	v float64
	n int64
}

func (e *ewma) add(d time.Duration) {
	const alpha = 0.1
	if e.n == 0 {
		e.v = float64(d)
	} else {
		e.v += alpha * (float64(d) - e.v)
	}
	e.n++
}

// effectiveMinIdle resolves a provider's warm floor: the provider's own
// MinIdle when set (nonzero), else the fetcher-wide value.
func effectiveMinIdle(cfg config.UsenetProvider, global int) int {
	if cfg.MinIdle != 0 {
		return cfg.MinIdle
	}
	return global
}

func newPool(key string, cfg config.UsenetProvider, o *Options, log *slog.Logger, globalMinIdle int, sockets *socketBudget) *pool {
	size := cfg.Connections
	if size <= 0 {
		size = DefaultConnections
	}
	if sockets == nil {
		sockets = new(socketBudget)
	}
	ctx, cancel := context.WithCancel(context.Background())
	abortCtx, abortCancel := context.WithCancel(context.Background())
	p := &pool{
		size:          size,
		sockets:       sockets,
		socketOwner:   socketOwner{pool: key, providerID: cfg.ID, account: accountFor(cfg)},
		bodyFlights:   make(map[bodyKey]*bodyFlight),
		bodyAdmission: newPrioSem(max(64, size*16), max(16, size*4)),
		key:           key,
		cfg:           cfg,
		o:             o,
		addrs:         newAddrPlan(cfg.Host, cfg.Port, cfg.TLS),
		log:           log.With("provider", providerLabel(cfg)),
		sem:           newPrioSem(size, prefetchSlots(size, o.PrefetchFraction)),
		brk:           newBreaker(o.BackoffMin, o.BackoffMax, o.FailThreshold, time.Now),
		statTrust:     newStatTrust(time.Now),
		idleWake:      make(chan struct{}),
		ctx:           ctx,
		cancel:        cancel,
		abortCtx:      abortCtx,
		abortCancel:   abortCancel,
		stop:          make(chan struct{}),
	}
	if cfg.TLS {
		// Pool generations isolate tickets across provider and dial settings.
		p.tlsSessions = tls.NewLRUClientSessionCache(32)
	}
	p.sem.reserveLive = true
	p.sem.onRelease = sockets.signalBodyCapacity
	// Sockets other pools closed before this one existed reach it only
	// through inheritGhosts.
	sockets.mu.Lock()
	p.limit.closesSeen = sockets.closeSeq
	sockets.mu.Unlock()
	p.prefetchFraction = o.PrefetchFraction
	p.brk.onChange = o.OnStateChange
	p.brk.hasHealthy = func() bool { return p.establishedCount() > 0 }
	p.wireEvents()
	if o.AuthRetryMin > 0 {
		p.brk.authMin = o.AuthRetryMin
	}
	if o.AuthRetryMax > 0 {
		p.brk.authMax = max(o.AuthRetryMax, p.brk.authMin)
	}
	p.minIdle.Store(int32(effectiveMinIdle(cfg, globalMinIdle)))
	p.setBackbone(cfg.Backbone)
	p.addrs.dial = p.boundedDial(p.addrs.dial)
	return p
}

func (p *pool) startJanitor() {
	p.wg.Add(1)
	go p.janitor()
}

// setPrefetchFraction applies a changed prefetch share of this pool's
// connections. resizeMu orders it with applySize, which reads the share.
func (p *pool) setPrefetchFraction(fraction float64) {
	p.resizeMu.Lock()
	defer p.resizeMu.Unlock()
	p.mu.Lock()
	p.prefetchFraction = fraction
	p.mu.Unlock()
	p.sem.setPrefetchFraction(fraction)
}

// setGlobalMinIdle applies a changed fetcher-wide floor to this pool
// (honouring its per-provider override).
func (p *pool) setGlobalMinIdle(global int) {
	p.minIdle.Store(int32(effectiveMinIdle(p.cfg, global)))
}

func providerLabel(cfg config.UsenetProvider) string {
	return cmp.Or(cfg.Name, cfg.ID, "Usenet provider")
}

type dialAttempt struct {
	tcp, tls, greeting, auth time.Duration
}

func (p *pool) bodyResponseWindow() time.Duration {
	p.latMu.Lock()
	defer p.latMu.Unlock()
	// Clamp before multiplying so even a very large sample cannot overflow.
	return 4 * min(max(time.Duration(p.firstByte.v), DefaultIdleReadTimeout/4), 10*time.Second/4)
}

func (p *pool) dialOptions(attempt *dialAttempt) DialOptions {
	dial := p.o.DialContext
	if dial != nil {
		dial = p.boundedDial(dial)
	} else {
		dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return egress.DialUsenet(ctx, network, addr, p.addrs.dialContext, p.boundedDial)
		}
	}
	opts := DialOptions{
		Host:               p.cfg.Host,
		Port:               p.cfg.Port,
		TLS:                p.cfg.TLS,
		Username:           p.cfg.Username,
		Password:           p.cfg.Password,
		TLSConfig:          p.o.TLSConfig,
		tlsSessions:        p.tlsSessions,
		Timeout:            p.o.DialTimeout,
		CommandTimeout:     p.o.CommandTimeout,
		IdleReadTimeout:    p.o.IdleReadTimeout,
		DialContext:        dial,
		bodyResponseWindow: p.bodyResponseWindow,
		BytesRead:          &p.bytes,
		OnPhase: func(phase string, d time.Duration) {
			switch phase {
			case "tcp":
				p.tcpTime.Add(int64(d))
				if attempt != nil {
					attempt.tcp = d
				}
			case "tls":
				p.tlsTime.Add(int64(d))
				if attempt != nil {
					attempt.tls = d
				}
			case "greeting":
				p.greetingTime.Add(int64(d))
				if attempt != nil {
					attempt.greeting = d
				}
			case "auth":
				p.authTime.Add(int64(d))
				if attempt != nil {
					attempt.auth = d
				}
			}
		},
	}
	if p.o.TraceProtocol {
		connID := p.connSeq.Add(1)
		opts.traceEnabled = func() bool { return debuggate.Enabled(context.Background(), p.log) }
		opts.OnStatus = func(line string) {
			token, _, _ := strings.Cut(line, " ")
			if code, err := strconv.Atoi(token); err == nil && code >= 100 && code <= 599 {
				p.log.Debug("nntp status", "connection", connID, "code", code)
			}
		}
		opts.OnCommand = func(line string) {
			verb, _, _ := strings.Cut(line, " ")
			p.log.Debug("nntp command", "connection", connID, "verb", verb)
		}
	}
	return opts
}

func (p *pool) dialWithDiagnostics(ctx context.Context, message string, probe bool, policy socketDialPolicy) (*Conn, error) {
	// Waiting on the retiring pool uses the request deadline. The NNTP
	// handshake timeout starts once the account has capacity for a dial.
	if err := p.waitSocket(ctx, policy, false); err != nil {
		return nil, err
	}
	return p.dialHandshake(ctx, message, probe, policy)
}

func (p *pool) dialHandshake(ctx context.Context, message string, probe bool, policy socketDialPolicy) (*Conn, error) {
	start := debuggate.Start(ctx, p.log)
	var attempt *dialAttempt
	if !start.IsZero() {
		attempt = new(dialAttempt)
	}
	c, err := Dial(context.WithValue(ctx, socketDialPolicyKey{}, policy), p.dialOptions(attempt))
	if err == nil && attempt != nil {
		p.log.Debug(message, "tcp", attempt.tcp, "tls", attempt.tls,
			"greeting", attempt.greeting, "auth", attempt.auth,
			"total", time.Since(start), "probe", probe)
	}
	return c, err
}

// noteBodyTransfer records a warm BODY transfer on c for address-level
// throughput tracking when the default multi-address dialer is active.
func (p *pool) noteBodyTransfer(c *Conn, wireBytes int64, d time.Duration) {
	if p.o.DialContext == nil && p.addrs != nil && c != nil {
		p.addrs.noteBodyRate(c.RemoteIP(), wireBytes, d)
	}
}

// get acquires a slot at prio and returns a connection for it. The caller
// must hand the connection back with put using the same prio.
// Connect backoff pauses new dials only. Command backoff refuses idle
// sockets too: those sockets are what failed. A credential lockout refuses
// every socket.
func (p *pool) get(ctx context.Context, prio core.Priority) (*Conn, error) {
	return p.getFor(ctx, prio, nil, nil, false)
}

func (p *pool) getFor(ctx context.Context, prio core.Priority, body *bodyFlight, yield *context.CancelCauseFunc, preferFresh bool) (_ *Conn, resultErr error) {
	if prio == core.PriorityLive {
		defer func() { p.reportThrottleImpact(ctx, resultErr) }()
	}
	if isStatBorrow(ctx) {
		return p.borrowIdle(prio)
	}
	if yield == nil {
		yield, _ = ctx.Value(commandYieldKey{}).(*context.CancelCauseFunc)
	}
	for try := 0; ; {
		if err := p.brk.idleAllowed(); err != nil {
			return nil, err
		}
		waitStart := debuggate.Start(ctx, p.log)
		var finishColdWait func()
		if p.establishedCount() == 0 {
			finishColdWait = core.BeginUsenetConnect(ctx)
		}
		err := p.sem.Acquire(ctx, prio)
		if finishColdWait != nil {
			finishColdWait()
		}
		if err == nil && body != nil {
			body.hasSlot.Store(true)
		}
		if !waitStart.IsZero() {
			if wait := time.Since(waitStart); wait >= 10*time.Millisecond {
				p.log.Debug("usenet: pool acquire wait", "prio", prio, "wait", wait, "outcome", logredact.ErrorKind(err))
			}
		}
		if err != nil {
			return nil, err
		}
		if yield != nil {
			p.sem.addPrefetchBody(yield)
		}
		var c *Conn
		if err = ctx.Err(); err == nil && body != nil {
			err = p.bodyBackoff(prio)
		}
		if err == nil {
			c, _, err = p.checkout(ctx, prio, preferFresh)
		}
		if err == nil {
			c.prefetchYield = yield
			return c, nil
		}
		if yield != nil {
			p.sem.donePrefetchBody(yield)
		}
		if body != nil {
			body.hasSlot.Store(false)
		}
		p.sem.Release(prio)
		if isTeardownRefusal(err) {
			// The server still counts sockets we closed: wait out the
			// teardown pause. That is not a failed try. Excused rounds are
			// bounded, so a server that keeps refusing soon gives a refusal
			// that is not excused, and that one counts.
			continue
		}
		if !errors.Is(err, errAtLimit) || try >= 3 {
			if errors.Is(err, errAtLimit) {
				p.limitUnusable(err, 0)
			}
			return nil, err
		}
		// The pool just shrank to what the server allows: wait for a slot
		// (and the dial pause) instead of failing.
		try++
	}
}

// checkout uses a slot already held by the caller. The slot remains the
// caller's responsibility even if checkout fails.
func (p *pool) checkout(ctx context.Context, prio core.Priority, preferFresh bool) (*Conn, bool, error) {
	for {
		if err := p.brk.idleAllowed(); err != nil {
			return nil, false, err
		}
		if !preferFresh {
			c, err := p.takeIdle()
			if c != nil || err != nil {
				return c, false, err
			}
		}
		if err := p.brk.allow(); err != nil {
			return nil, false, err
		}
		probe, err := p.brk.admit()
		if err != nil {
			return nil, false, err
		}
		if probe != 0 && debuggate.Enabled(ctx, p.log) {
			p.log.Debug("usenet: breaker admitting recovery probe")
		}
		c, err := p.dialConn(ctx, probe, prio, false, !preferFresh)
		if preferFresh && errors.Is(err, errAtLimit) {
			p.brk.releaseProbe(probe)
			preferFresh = false
			continue
		}
		if errors.Is(err, errIdleAvailable) {
			p.brk.releaseProbe(probe)
			if err := ctxErr(ctx); err != nil {
				return nil, false, err
			}
			continue
		}
		if err != nil {
			p.brk.releaseProbe(probe)
			return nil, false, err
		}
		c.recoveryProbe = probe
		return c, true, nil
	}
}

// errAtLimit marks a dial refused because the account is at its server-side
// connection limit while other connections of this pool are working, or
// because the server had not yet released a socket Ether just closed.
var errAtLimit = errors.New("usenet: provider connection limit reached")

type atLimitError struct {
	err error
	// teardown: the server still counts sockets we closed (see
	// refusalTeardown). Waiting it out is not a failed try.
	teardown bool
}

func (e atLimitError) Error() string        { return fmt.Sprintf("%v: %v", errAtLimit, e.err) }
func (e atLimitError) Unwrap() error        { return e.err }
func (e atLimitError) Is(target error) bool { return target == errAtLimit }

// isTeardownRefusal reports whether err is a refusal excused as the server
// still tearing down sockets we closed.
func isTeardownRefusal(err error) bool {
	var al atLimitError
	return errors.As(err, &al) && al.teardown
}

// limitUnusable records a server capacity refusal that left this pool with no
// established connections at all (for example, another client holds every slot
// on the account), so health reflects that the provider cannot serve traffic.
func (p *pool) limitUnusable(err error, probe uint64) {
	var al atLimitError
	if !errors.As(err, &al) || al.teardown || p.establishedCount() > 0 {
		return
	}
	p.errs.Add(1)
	p.dialFailed()
	if d := p.brk.connLimitFailure(probe, al.err); d > 0 {
		p.log.Warn("usenet: connect failed; backing off", "outcome", logredact.ErrorKind(al.err), "backoff", d)
	} else {
		p.log.Warn("usenet: connect failed", "outcome", logredact.ErrorKind(al.err))
	}
}

// backoffWait reports whether this pool can serve immediately, is permanently
// unavailable (closed or credential-disabled), or provides wakeup channels/timer
// until it may serve again.
func (p *pool) backoffWait() (ready, disabled, hasTimer bool, wait time.Duration, brkCh, idleCh <-chan struct{}) {
	p.mu.Lock()
	closed := p.closed
	hasIdle := !closed && len(p.idle) > 0
	var iCh <-chan struct{}
	if !closed && !hasIdle {
		iCh = p.idleWake
	}
	p.mu.Unlock()
	if closed {
		return false, true, false, 0, nil, nil
	}
	ready, disabled, hasTimer, wait, brkCh = p.brk.backoffWait(hasIdle)
	if ready || disabled {
		return ready, disabled, false, 0, nil, nil
	}
	if p.brk.idleAllowed() != nil {
		iCh = nil
	}
	return false, false, hasTimer, wait, brkCh, iCh
}

// takeIdle returns a live idle connection, or (nil, nil) when the caller
// must dial. The caller already holds a semaphore slot.
func (p *pool) takeIdle() (*Conn, error) {
	// The floor is read once, outside p.mu: idleFloor takes the semaphore
	// lock, and the lock order elsewhere is semaphore before p.mu.
	floor := p.idleFloor()
	for {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return nil, ErrPoolClosed
		}
		if n := len(p.idle); n > 0 {
			c := p.idle[n-1]
			p.idle[n-1] = nil
			p.idle = p.idle[:n-1]
			expire := time.Since(c.idleSince) > p.o.IdleTimeout && p.live > floor
			p.mu.Unlock()
			if expire {
				p.discard(c)
				continue
			}
			return c, nil
		}
		p.mu.Unlock()
		return nil, nil
	}
}

// dialNew dials, negotiates TLS and authenticates one fresh connection,
// accounting it in live. The caller must hold a semaphore slot. probe marks
// the circuit breaker's half-open recovery dial, which the breaker already
// paced.
func (p *pool) dialNew(ctx context.Context, probe uint64) (*Conn, error) {
	return p.dialConn(ctx, probe, core.PriorityPrefetch, false, false)
}

// errIdleAvailable is returned to a checkout that was waiting for a pending
// close to finish when an idle socket became available instead.
var errIdleAvailable = errors.New("usenet: idle connection available")

// dialHedge dials one fresh connection for an admitted hedge. It consumes one
// hedgeReserved count atomically under p.mu, never dials past effectiveLocked
// (including sockets still in teardown grace) or while dials are paused, and
// never lowers the learned connection limit if the server refuses it.
func (p *pool) dialHedge(ctx context.Context) (*Conn, error) {
	return p.dialConn(ctx, 0, core.PriorityLive, true, false)
}

func (p *pool) dialConn(ctx context.Context, probe uint64, prio core.Priority, hedge, wakeIdle bool) (*Conn, error) {
	finishConnect := core.BeginUsenetConnect(ctx)
	defer finishConnect()
	ticket, err := p.reserveDial(ctx, probe, prio, hedge, wakeIdle)
	if err != nil {
		return nil, err
	}
	// Re-check the breaker: another request may have tripped it while we
	// waited for a slot.
	if err := p.brk.allow(); err != nil {
		p.releaseFailedDial(false)
		return nil, err
	}
	policy := socketDialPolicy{hedge: hedge, wakeIdle: wakeIdle, opened: new(atomic.Bool)}
	if err := p.waitSocket(ctx, policy, false); err != nil {
		ferr := p.accountDialFailure(ctx, err, probe, hedge, ticket)
		p.releaseFailedDial(false)
		return nil, ferr
	}
	if probe == 0 && !hedge && wakeIdle {
		return p.dialDetachable(ctx, ticket, policy)
	}
	c, err := p.dialHandshake(ctx, "usenet: connection dialed", probe != 0, policy)
	if err != nil {
		// Keep this dial in the wave until its refusal is accounted for.
		defer p.releaseFailedDial(policy.admitted(err))
		return nil, p.accountDialFailure(ctx, err, probe, hedge, ticket)
	}
	p.dials.Add(1)
	p.dialSucceeded(ticket)

	return c, nil
}

func (p *pool) accountDialFailure(dialCtx context.Context, err error, probe uint64, hedge bool, ticket dialTicket) error {
	if refusal := p.recordAccountCooldown(err); refusal != nil {
		return refusal
	}
	switch {
	case ctxErr(dialCtx) != nil:
		return ctxErr(dialCtx)
	case socketAdmissionError(err):
		return err
	case hedge && isTemporaryHedgeCapacityRefusal(err, p.establishedCount()):
		// A speculative hedge hitting a temporary connection-capacity
		// refusal must not shrink the pool's learned limit or trip its
		// breaker, while real outages, IP locks, and stated limits keep
		// their normal handling.
		p.hedgeRefused()
		return atLimitError{err: err}
	case errors.Is(err, ErrAuthFailed):
		p.errs.Add(1)
		d := p.brk.authFailureProbe(probe, err)
		p.log.Error("usenet: provider rejected credentials; disabled until a login probe succeeds or its settings change", "outcome", logredact.ErrorKind(err), "retry_in", d)
	case errors.Is(err, ErrConnectionLimit):
		if kind := p.refused(err, ticket); kind != refusalFailed {
			// The server is up and serving our other connections (the
			// account is at its real connection limit, now learned), or
			// it is still tearing down a socket we closed. Either way
			// keep the provider in rotation.
			p.brk.noteError(err)
			return atLimitError{err: err, teardown: kind == refusalTeardown}
		}
		p.connectFailed(probe, err)
	default:
		p.connectFailed(probe, err)
	}
	return err
}

// connectFailed counts a failed handshake against the provider.
func (p *pool) connectFailed(probe uint64, err error) {
	p.errs.Add(1)
	p.dialFailed()
	if d := p.brk.connFailureProbe(probe, err); d > 0 {
		p.log.Warn("usenet: connect failed; backing off", "outcome", logredact.ErrorKind(err), "backoff", d)
	} else {
		p.log.Warn("usenet: connect failed", "outcome", logredact.ErrorKind(err))
	}
}

// dialDetachable finishes an already-started normal NNTP handshake into the
// pool's idle set if the caller's attempt context expires mid-handshake, so
// high-RTT setups (TCP + TLS + greeting + AUTHINFO) survive across presses
// instead of tearing down and leaving the server another closed socket to
// retire on every timeout.
func (p *pool) dialDetachable(ctx context.Context, ticket dialTicket, policy socketDialPolicy) (*Conn, error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		p.releaseFailedDial(false)
		return nil, ErrPoolClosed
	}
	p.wg.Add(1)
	p.mu.Unlock()

	dialCtx, cancelDial := context.WithCancel(context.WithoutCancel(ctx))
	stopPool := context.AfterFunc(p.ctx, cancelDial)

	type dialOutcome struct {
		c   *Conn
		err error
	}
	handoff := make(chan dialOutcome, 1)
	done := make(chan struct{})
	detached := false

	go func() {
		defer close(done)
		defer p.wg.Done()
		defer stopPool()
		defer cancelDial()

		c, err := p.dialHandshake(dialCtx, "usenet: connection dialed", false, policy)
		if err != nil {
			ferr := p.accountDialFailure(dialCtx, err, 0, false, ticket)
			p.mu.Lock()
			if detached {
				p.limit.detachedDialing--
			} else {
				handoff <- dialOutcome{err: ferr}
			}
			p.live--
			p.limit.dialing--
			if policy.admitted(err) {
				p.noteCloseLocked(1)
			}
			p.signalDialLocked()
			p.mu.Unlock()
			return
		}

		p.dials.Add(1)
		p.mu.Lock()
		if !detached {
			resized := p.dialSucceededLocked(ticket)
			handoff <- dialOutcome{c: c}
			p.mu.Unlock()
			if resized {
				p.applySize()
			}
			return
		}
		p.limit.detachedDialing--
		resized := p.dialSucceededLocked(ticket)
		p.mu.Unlock()
		if resized {
			p.applySize()
		}
		p.depositDetachedConn(c)
	}()

	select {
	case out := <-handoff:
		<-done
		return out.c, out.err
	case <-ctx.Done():
		p.mu.Lock()
		select {
		case out := <-handoff:
			p.mu.Unlock()
			<-done
			if out.c != nil {
				p.depositDetachedConn(out.c)
			}
			return nil, ctxErr(ctx)
		default:
			detached = true
			p.limit.detachedDialing++
			p.mu.Unlock()
			return nil, ctxErr(ctx)
		}
	}
}

func (p *pool) depositDetachedConn(c *Conn) {
	if c.Broken() || p.brk.idleAllowed() != nil {
		p.discard(c)
		return
	}
	now := time.Now()
	p.mu.Lock()
	if p.closed || p.live-p.limit.dialing > p.effectiveLocked() {
		closed := p.closed
		p.live--
		p.limit.closing++
		p.mu.Unlock()
		if closed {
			p.finishClose(c, false)
		} else {
			go p.finishClose(c, true)
		}
		return
	}
	wasEmpty := len(p.idle) == 0
	c.idleSince = now
	p.idle = append(p.idle, c)
	if wasEmpty && p.idleWake != nil {
		close(p.idleWake)
		p.idleWake = make(chan struct{})
	}
	p.signalDialLocked()
	p.mu.Unlock()
}

const maxPoolHandshakes = 8

func (p *pool) reserveDial(ctx context.Context, probe uint64, prio core.Priority, hedge, wakeIdle bool) (dialTicket, error) {
	// Only a pool whose last handshake failed waits here; cold dials start
	// at once and in parallel. Speculative hedges never wait on a dial pause.
	if probe == 0 && !hedge {
		if err := p.paceDial(ctx); err != nil {
			return dialTicket{}, err
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if hedge {
		p.limit.hedgeReserved--
	}
	if p.closed {
		return dialTicket{}, ErrPoolClosed
	}
	// Slots acquired before a concurrent refusal may exceed the newly learned
	// size. Count pending handshakes under the same lock as the ceiling so
	// those old admissions cannot start another over-limit connection.
	// Speculative hedges additionally account for sockets still tearing down
	// on the server and bail out while any dial pause is active.
	if hedge {
		if p.handshakesLocked() >= maxPoolHandshakes || p.limit.liveDialWaiters > 0 {
			return dialTicket{}, errHedgeDialSkipped
		}
		now := time.Now()
		if now.Before(p.limit.dialAfter) || now.Before(p.limit.hedgeDialAfter) ||
			p.live+p.closingLocked(now) >= p.effectiveLocked() {
			return dialTicket{}, errAtLimit
		}
	} else {
		if err := p.waitForDialLocked(ctx, probe, prio, wakeIdle); err != nil {
			return dialTicket{}, err
		}
	}
	if p.limit.dialing == 0 {
		p.limit.dialPeak = p.live
	}
	p.live++
	p.limit.dialing++
	return dialTicket{widenGeneration: p.limit.widenGeneration, refusalRound: p.limit.refusalRound}, nil
}

// waitForDialLocked waits for teardown and a handshake slot with p.mu held
// across the final checks and reservation. Live callers waiting here take
// precedence over background and speculative dials.
func (p *pool) waitForDialLocked(ctx context.Context, probe uint64, prio core.Priority, wakeIdle bool) error {
	liveWaiter, detachedWaiter := false, false
	setDetachedWaiter := func(want bool) {
		if detachedWaiter == want {
			return
		}
		detachedWaiter = want
		if want {
			p.limit.detachedWaiters++
		} else {
			p.limit.detachedWaiters--
			p.signalDialLocked()
		}
	}
	defer func() {
		setDetachedWaiter(false)
		if liveWaiter {
			p.limit.liveDialWaiters--
			if p.limit.liveDialWaiters == 0 {
				p.signalDialLocked()
			}
		}
	}()
	for !p.closed {
		if err := ctxErr(ctx); err != nil {
			return err
		}
		if wakeIdle && len(p.idle) > 0 {
			return errIdleAvailable
		}
		claimDetached := wakeIdle && probe == 0 && (detachedWaiter && p.limit.detachedWaiters <= p.limit.detachedDialing ||
			!detachedWaiter && p.limit.detachedWaiters < p.limit.detachedDialing)
		setDetachedWaiter(claimDetached)
		waitingOnDetached := claimDetached || (p.limit.detachedDialing > 0 && p.live >= p.effectiveLocked())
		tearingDown := p.limit.closing > 0 && p.live+p.limit.closing >= p.effectiveLocked()
		if !tearingDown && !waitingOnDetached && p.live >= p.effectiveLocked() {
			return errAtLimit
		}
		blocked := p.handshakesLocked() >= maxPoolHandshakes ||
			(probe == 0 && prio != core.PriorityLive && p.limit.liveDialWaiters > 0)
		// A refusal or failed handshake while this dial waited (or since
		// paceDial let it through) paces it too: every normal dial is
		// reserved outside a dial pause, so refusal rounds are a pause apart.
		var delay time.Duration
		if probe == 0 {
			delay = time.Until(p.limit.dialAfter)
		}
		if !tearingDown && !waitingOnDetached && !blocked && delay <= 0 {
			return nil
		}
		if !liveWaiter && prio == core.PriorityLive {
			liveWaiter = true
			p.limit.liveDialWaiters++
		}
		if err := p.waitDialSlotLocked(ctx, wakeIdle, true, delay); err != nil {
			return err
		}
	}
	return ErrPoolClosed
}

func (p *pool) handshakesLocked() int {
	return p.limit.dialing + p.limit.authDialing
}

// waitDialSlotLocked returns with p.mu held.
func (p *pool) waitDialSlotLocked(ctx context.Context, wakeIdle, checkBreaker bool, delay time.Duration) error {
	if p.limit.closeWake == nil {
		p.limit.closeWake = make(chan struct{})
	}
	ch := p.limit.closeWake
	var idleCh <-chan struct{}
	if wakeIdle {
		idleCh = p.idleWake
	}
	p.mu.Unlock()
	defer p.mu.Lock()
	var breakerWake <-chan struct{}
	if checkBreaker {
		// The breaker can acquire p.mu when it checks for healthy sockets.
		var err error
		breakerWake, err = p.brk.allowWithWake()
		if err != nil {
			return err
		}
	}
	var paced <-chan time.Time
	if delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		paced = timer.C
	}
	select {
	case <-paced:
	case <-ch:
	case <-idleCh:
	case <-breakerWake:
		return p.brk.allow()
	case <-ctx.Done():
		return ctxErr(ctx)
	case <-p.stop:
		return ErrPoolClosed
	}
	return nil
}

// releaseFailedDial drops a failed dial from the pool's counts. A socket the
// server admitted before the handshake failed (or its caller gave up) becomes
// a ghost in the same step, so it is never missing from what the server may
// count.
func (p *pool) releaseFailedDial(admitted bool) {
	p.mu.Lock()
	p.live--
	p.limit.dialing--
	if admitted {
		p.noteCloseLocked(1)
	}
	p.signalDialLocked()
	p.mu.Unlock()
}

// establishedCount excludes handshakes that have not proved usable yet.
func (p *pool) establishedCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.live - p.limit.dialing
}

// put returns a connection and its slot. Broken connections are closed.
func (p *pool) put(c *Conn, prio core.Priority) {
	if c.prefetchYield != nil {
		p.sem.donePrefetchBody(c.prefetchYield)
		c.prefetchYield = nil
	}
	probe := c.recoveryProbe
	c.recoveryProbe = 0
	widened := false
	if c.Broken() {
		p.discard(c)
	} else {
		now := time.Now()
		p.mu.Lock()
		p.heldLocked()
		widened = p.widenLocked(now)
		if p.closed || p.live-p.limit.dialing > p.effectiveLocked() {
			// Pending handshakes above a learned cap may still be refused.
			// Trim only established sockets that exceed the effective size.
			p.live--
			p.limit.closing++
			p.mu.Unlock()
			go p.finishClose(c, true)
		} else {
			wasEmpty := len(p.idle) == 0
			c.idleSince = now
			p.idle = append(p.idle, c)
			if wasEmpty && p.idleWake != nil {
				close(p.idleWake)
				p.idleWake = make(chan struct{})
			}
			p.mu.Unlock()
		}
	}
	// Releases only this socket's own reservation; a no-op if connectOK
	// already cleared it or a newer probe holds the breaker.
	p.brk.releaseProbe(probe)
	p.sem.Release(prio)
	if widened {
		if n, changed := p.applySize(); changed {
			p.log.Debug("usenet: widening connection cap after refusals", "using", n, "configured", p.target())
		}
	}
}

// finishClose closes c (with QUIT when quit is true), then decrements closing
// and records the socket as a ghost only after it has actually closed.
func (p *pool) finishClose(c *Conn, quit bool) {
	if quit {
		_ = c.Quit()
	} else {
		_ = c.Close()
	}
	p.mu.Lock()
	p.limit.closing--
	p.noteCloseLocked(1)
	p.signalDialLocked()
	p.mu.Unlock()
}

func (p *pool) signalDialLocked() {
	if ch := p.limit.closeWake; ch != nil {
		close(ch)
		p.limit.closeWake = nil
	}
}

func (p *pool) discard(c *Conn) {
	p.mu.Lock()
	p.live--
	p.limit.closing++
	p.mu.Unlock()
	p.finishClose(c, false)
}

// discardIdle closes every idle connection before an authentication probe.
func (p *pool) discardIdle() {
	p.mu.Lock()
	idle := p.idle
	p.idle = nil
	p.live -= len(idle)
	p.limit.closing += len(idle)
	p.mu.Unlock()
	for _, c := range idle {
		p.finishClose(c, false)
	}
	if len(idle) > 0 {
		p.maintainFloor()
	}
}

// discardClosedIdle checks idle siblings after a reused connection fails.
// Each sibling needs independent evidence of a peer close. Keep the idle
// order and leave checked-out connections to their owners.
func (p *pool) discardClosedIdle() {
	p.mu.Lock()
	var closed []*Conn
	keep := p.idle[:0]
	for _, c := range p.idle {
		if c.idlePeerClosed() {
			closed = append(closed, c)
		} else {
			keep = append(keep, c)
		}
	}
	clear(p.idle[len(keep):])
	p.idle = keep
	p.live -= len(closed)
	p.limit.closing += len(closed)
	p.mu.Unlock()
	for _, c := range closed {
		p.finishClose(c, false)
	}
}

// janitor closes connections idle beyond IdleTimeout, pings ones idle
// beyond KeepAlive so servers do not drop them silently, and maintains
// the warm floor by redialling in the background when live connections
// have fallen below it.
func (p *pool) janitor() {
	defer p.wg.Done()
	every := p.o.IdleTimeout / 2
	if p.o.KeepAlive > 0 && p.o.KeepAlive/2 < every {
		every = p.o.KeepAlive / 2
	}
	every = max(every, 50*time.Millisecond)
	// Establish the floor right away so the first Play after startup (or
	// after a config Update created this pool) does not pay a cold dial.
	p.maintainFloor()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-p.stop:
			return
		case <-t.C:
			p.sweep()
		}
	}
}

func (p *pool) sweep() {
	if p.brk.authProbeDue() {
		p.wg.Add(1) // janitor holds a count, so this cannot race close's Wait
		go p.authProbe()
	}
	now := time.Now()
	floor := p.idleFloor()
	var expired []*Conn
	p.mu.Lock()
	keep := p.idle[:0]
	for _, c := range p.idle {
		if now.Sub(c.idleSince) > p.o.IdleTimeout && p.live-len(expired) > floor {
			expired = append(expired, c)
		} else {
			keep = append(keep, c)
		}
	}
	clear(p.idle[len(keep):])
	p.idle = keep
	p.live -= len(expired)
	p.limit.closing += len(expired)
	p.mu.Unlock()
	for _, c := range expired {
		p.finishClose(c, true)
	}
	if p.o.KeepAlive > 0 {
		for i := 0; i < 4; i++ {
			if !p.keepAliveOne(now) {
				break
			}
		}
	}
	// A failed keepalive above may have discarded a floor connection, or
	// the server may have dropped idle sockets since the last sweep.
	p.maintainFloor()
}

// maintainFloor starts a background redial when this primary pool has
// fewer live connections than its warm floor. It never blocks: at most
// one warmLoop runs, dials happen outside locks at prefetch priority,
// and a provider in circuit-breaker backoff or past a failed redial's
// backoff deadline is left alone.
func (p *pool) maintainFloor() {
	floor := p.idleFloor()
	if floor == 0 {
		return
	}
	if err := p.brk.allow(); err != nil {
		return
	}
	p.mu.Lock()
	if p.closed || p.warmActive || p.live >= floor || time.Now().Before(p.warmNext) {
		p.mu.Unlock()
		return
	}
	p.warmActive = true
	p.wg.Add(1) // under mu: close sets closed under mu before it Waits
	p.mu.Unlock()
	go p.warmLoop()
}

// warmLoop dials until the floor is reached, the pool gets busy (no free
// prefetch slot — live traffic will create its own connections), a dial
// fails (back off), or the pool closes.
func (p *pool) warmLoop() {
	defer p.wg.Done()
	defer func() {
		p.mu.Lock()
		p.warmActive = false
		p.mu.Unlock()
	}()
	for {
		floor := p.idleFloor()
		if floor == 0 {
			return
		}
		probe, err := p.brk.admit()
		if err != nil {
			return
		}
		p.mu.Lock()
		done := p.closed || p.live >= floor || time.Now().Before(p.warmNext)
		p.mu.Unlock()
		if done {
			p.brk.releaseProbe(probe)
			return
		}
		if !p.sem.TryAcquire(core.PriorityPrefetch) {
			p.brk.releaseProbe(probe)
			return
		}
		c, err := p.dialNew(p.ctx, probe)
		if err != nil {
			p.sem.Release(core.PriorityPrefetch)
			if p.ctx.Err() != nil {
				p.brk.releaseProbe(probe)
				return
			}
			p.redialFails.Add(1)
			p.mu.Lock()
			// A refusal excused as our own teardown is not a failure: it
			// waits on the warm backoff but leaves the count alone.
			if !isTeardownRefusal(err) {
				p.warmFails++
			}
			fails := p.warmFails
			p.warmNext = time.Now().Add(p.warmBackoff(fails))
			p.mu.Unlock()
			// Capacity refusals retry on the warm backoff, never in a tight
			// loop against the provider; only a run of them with no
			// established connection marks the provider unusable.
			if errors.Is(err, errAtLimit) && fails >= 3 {
				p.limitUnusable(err, probe)
			}
			// A cooldown-setting failure has already released its probe.
			p.brk.releaseProbe(probe)
			if debuggate.Enabled(context.Background(), p.log) {
				p.log.Debug("usenet: background warm redial failed; backing off", "outcome", logredact.ErrorKind(err))
			}
			return
		}
		if probe != 0 {
			// A recovery probe must complete an NNTP command before clearing
			// connect backoff; greeting/login alone is not sufficient.
			if cmdErr := p.firstCommand(p.ctx, c); cmdErr != nil {
				p.discard(c)
				p.sem.Release(core.PriorityPrefetch)
				if p.ctx.Err() != nil {
					p.brk.releaseProbe(probe)
					return
				}
				p.errs.Add(1)
				// Cooldown recorded and reservation released in one lock hold.
				p.brk.connFailureProbe(probe, cmdErr)
				p.redialFails.Add(1)
				p.mu.Lock()
				p.warmFails++
				p.warmNext = time.Now().Add(p.warmBackoff(p.warmFails))
				p.mu.Unlock()
				return
			}
			p.brk.connectOK(probe)
		}
		c.recoveryProbe = 0 // proven; put must not release a later reservation
		p.bgRedials.Add(1)
		p.mu.Lock()
		p.warmFails = 0
		p.warmNext = time.Time{}
		p.mu.Unlock()
		p.put(c, core.PriorityPrefetch)
	}
}

// firstCommand runs the NNTP command that proves a freshly logged-in socket
// usable during a recovery probe. A provider that rejects DATE as unsupported
// (500, 501) still completed a round trip, so that is accepted, as keepAliveOne
// does. Service (400, 502, 503) and authentication (480-483) replies mean the
// provider is not usable, and a failed or stalled socket is an error too.
func (p *pool) firstCommand(ctx context.Context, c *Conn) error {
	cctx, cancel := context.WithTimeout(ctx, p.o.CommandTimeout)
	defer cancel()
	_, err := c.Date(cctx)
	if refusal := p.recordAccountCooldown(err); refusal != nil {
		return refusal
	}
	var pe *ProtocolError
	if err != nil && errors.As(err, &pe) && !c.Broken() && !probeRejecting(pe) {
		return nil
	}
	return err
}

// probeRejecting reports whether a DATE reply says the provider cannot serve
// us (service unavailable or authentication), as opposed to not knowing DATE.
func probeRejecting(pe *ProtocolError) bool {
	switch pe.Code {
	case 400, 502, 503, 480, 481, 482, 483:
		return true
	}
	return errors.Is(pe, ErrServiceUnavailable) || errors.Is(pe, ErrAuthRequired) ||
		errors.Is(pe, ErrAuthFailed) || errors.Is(pe, ErrConnectionLimit)
}

// warmBackoff is the delay before the next background redial after fails
// consecutive failures: BackoffMin doubling up to BackoffMax, plus jitter.
func (p *pool) warmBackoff(fails int) time.Duration {
	d := p.o.BackoffMin
	for i := 1; i < fails && d < p.o.BackoffMax; i++ {
		d = cappedDouble(d, p.o.BackoffMin, p.o.BackoffMax)
	}
	d = min(d, p.o.BackoffMax)
	if d > 0 {
		d += time.Duration(rand.Float64() * float64(d) / 4)
	}
	return d
}

// keepAliveOne pings the longest-idle connection if it has been idle beyond
// KeepAlive (pings do not reset the idle timeout). A ping needs a slot like any other use of a connection, so the
// connection limit holds; when the pool is busy it is skipped (busy pools
// keep their connections alive with traffic). It reports whether it pinged.
func (p *pool) keepAliveOne(now time.Time) bool {
	if !p.sem.TryAcquire(core.PriorityReadahead) {
		return false
	}
	defer p.sem.Release(core.PriorityReadahead)
	p.mu.Lock()
	// Request recency and ping recency differ. Find the oldest wire activity
	// rather than repeatedly pinging the bottom of the request LIFO stack.
	oldest := -1
	for i, c := range p.idle {
		if now.Sub(c.used) > p.o.KeepAlive && (oldest < 0 || c.used.Before(p.idle[oldest].used)) {
			oldest = i
		}
	}
	if p.closed || oldest < 0 {
		p.mu.Unlock()
		return false
	}
	c := p.idle[oldest]
	p.idle = slices.Delete(p.idle, oldest, oldest+1)
	p.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), p.o.CommandTimeout)
	_, err := c.Date(ctx)
	cancel()
	var pe *ProtocolError
	refused := errors.As(err, &pe) && probeRejecting(pe)
	if err != nil && pe != nil && !c.Broken() {
		err = nil // DATE unsupported; the round trip still kept it alive
	}
	if err == nil && !refused {
		p.brk.answered()
	}
	if err != nil {
		if debuggate.Enabled(context.Background(), p.log) {
			p.log.Debug("usenet: keepalive failed; closing idle connection", "outcome", logredact.ErrorKind(err))
		}
		p.discard(c)
		return true
	}
	p.mu.Lock()
	if p.closed {
		p.live--
		p.limit.closing++
		p.mu.Unlock()
		p.finishClose(c, false)
		return true
	}
	// Just pinged, but still the least recently used for requests: keep it
	// at the bottom of the stack.
	wasEmpty := len(p.idle) == 0
	p.idle = slices.Insert(p.idle, 0, c)
	if wasEmpty && p.idleWake != nil {
		close(p.idleWake)
		p.idleWake = make(chan struct{})
	}
	p.mu.Unlock()
	return true
}

// close stops the pool. Waiters fail with ErrPoolClosed, idle connections
// are closed now and busy ones when they are returned.
func (p *pool) close() { p.closeMode(true) }

// closeMode permits a provider configuration reload to finish active article
// windows; explicit fetcher shutdown cancels and joins them.
func (p *pool) closeMode(abort bool) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		if abort {
			p.abortBodies()
		}
		return
	}
	p.closed = true
	if p.idleWake != nil {
		close(p.idleWake)
		p.idleWake = nil
	}
	idle := p.idle
	p.idle = nil
	p.live -= len(idle)
	p.limit.closing += len(idle)
	p.mu.Unlock()
	p.cancel() // interrupt background dials
	if abort {
		p.cancelBodies()
	}
	p.bodyAdmission.Close()
	p.sem.Close()
	close(p.stop)
	for _, c := range idle {
		go p.finishClose(c, true)
	}
	p.wg.Wait()
	if abort {
		p.bodyWG.Wait()
	}
}

// commandPriority keeps a viewer-facing health check on the live lane.
// Availability sweeps and the post-start optimistic check carry a background
// budget and run as prefetch so they yield to playback.
func commandPriority(ctx context.Context) core.Priority {
	if core.IsBackgroundCheck(ctx) {
		return core.PriorityPrefetch
	}
	return core.PriorityLive
}

type commandYieldKey struct{}

// A verification may spend only the connection capacity left by playback.
var errPlaybackCheckDeferred = fmt.Errorf("Usenet check yielded to playback: %w", core.ErrBudgetExhausted)

// withConn runs fn on a pooled connection. A transport failure can retry
// once on another socket without consuming the fetcher's provider retries.
func (p *pool) withConn(ctx context.Context, prio core.Priority, statBatch bool, attempts int, fn func(context.Context, *Conn) error) error {
	slot := core.PlaybackUsenetCheckSlot(ctx)
	if prio == core.PriorityPrefetch && core.IsBackgroundCheck(ctx) {
		if slot != nil {
			select {
			case slot <- struct{}{}:
				defer func() { <-slot }()
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		var cancel context.CancelCauseFunc
		ctx, cancel = context.WithCancelCause(ctx)
		ctx = context.WithValue(ctx, commandYieldKey{}, &cancel)
		defer cancel(nil)
	}
	return p.withConnAttempts(ctx, prio, attempts, false, func(preferFresh bool) (*Conn, error) {
		if slot != nil && p.sem.stats().Size == 1 {
			return nil, errPlaybackCheckDeferred
		}
		c, getErr := p.getFor(ctx, prio, nil, nil, preferFresh)
		if getErr != nil {
			if context.Cause(ctx) == errPrefetchYield {
				return nil, errPlaybackCheckDeferred
			}
			return nil, getErr
		}
		if (slot != nil && p.sem.stats().Size == 1) || !p.sem.startBackgroundCommand(c.prefetchYield, statBatch) {
			p.put(c, prio)
			return nil, errPlaybackCheckDeferred
		}
		return c, nil
	}, fn)
}

// withConnAttempts shares transport retry and connection return across normal
// and startup checkouts. The startup checkout can decline a retry if it would
// have to wait for a slot.
func (p *pool) withConnAttempts(ctx context.Context, prio core.Priority, attempts int, startup bool, checkout func(bool) (*Conn, error), fn func(context.Context, *Conn) error) error {
	var err error
	preferFresh := false
	for range attempts {
		c, getErr := checkout(preferFresh)
		if getErr != nil {
			return getErr
		}
		reused := c.uses > 0 || !c.idleSince.IsZero()
		c.uses++
		err = fn(ctx, c)
		if startup && c.bodyStarted {
			reused = false // a socket that sent a BODY didn't fail from idle reuse
		}
		if err != nil && context.Cause(ctx) == errPrefetchYield {
			p.put(c, prio)
			return errPlaybackCheckDeferred
		}
		// Before put releases a connect probe. A completed command, including
		// a 430, is what re-opens concurrent dials; the dial alone does not.
		if err != nil && c.recoveryProbe != 0 {
			err = p.commandFailed(c, err, reused, ctx)
			p.put(c, prio)
			return err
		}
		if err == nil || errors.Is(err, ErrNoSuchArticle) {
			p.brk.connectOK(c.recoveryProbe)
			c.recoveryProbe = 0
		}
		p.put(c, prio)
		if err == nil {
			return nil
		}
		if errors.Is(err, errRetryStatSequential) {
			return p.failed(err, reused, ctx)
		}
		err = p.failed(err, reused, ctx)
		preferFresh = errors.Is(err, errStaleReuse)
		if ctxErr(ctx) != nil || (!preferFresh && !isNetworkError(err)) {
			return err
		}
	}
	return err
}

// stat runs STAT on one connection. A present article or a 430 resets the
// connect ladder only. The command ladder waits for a BODY success.
func (p *pool) stat(ctx context.Context, id string) (bool, error) {
	prio := commandPriority(ctx)
	var ok bool
	var rtt time.Duration
	err := p.withConn(ctx, prio, false, 2, func(ctx context.Context, c *Conn) error {
		var e error
		ok, e = c.Stat(ctx, id)
		if e == nil {
			rtt = c.lastRTT
		}
		return e
	})
	if err != nil {
		return false, err
	}
	if !ok {
		p.misses.Add(1)
	} else {
		p.statTrust.noteStatPresent(id)
	}
	p.latMu.Lock()
	p.latency.add(rtt)
	p.latMu.Unlock()
	return ok, nil
}

const (
	defaultStatPipelineLimit = 64
	statSequentialBatchSize  = 8

	// prefetchStatPipelineLimit caps a background STAT batch. Live evidence
	// (Frugal, 2026-12-06) shows a provider that serves pipelined STATs one
	// after another at ~0.6-0.7s each, so a 64-deep batch holds its
	// connection ~45s. At 16 deep a prefetch holder releases it within ~10s.
	prefetchStatPipelineLimit = 16
	// liveStatPipelineLimit keeps viewer-facing STAT batches shallow, so a
	// serial provider answers each one in a few round trips and live checks
	// spread over more connections (see liveStatFanout in fetcher.go).
	liveStatPipelineLimit = 4
	// liveStatTogetherLimit is the viewer-facing STAT depth on a provider
	// shown to answer a pipelined batch together (statPipeGate): a deeper
	// batch there costs about one round trip, not one per command.
	liveStatTogetherLimit = 16
)

// statDepth is the pipeline depth for one STAT batch at prio, given the
// pool's learned limit (defaultStatPipelineLimit, lowered by mid-batch
// stalls) and whether the provider answers pipelined STATs together. A
// learned limit of 1 stays 1: the sequential path.
func statDepth(prio core.Priority, learned int, together bool) int {
	switch prio {
	case core.PriorityPrefetch:
		return max(1, min(learned, prefetchStatPipelineLimit))
	case core.PriorityLive, core.PriorityReadahead:
		if together {
			return max(1, min(learned, liveStatTogetherLimit))
		}
		return max(1, min(learned, liveStatPipelineLimit))
	}
	return max(1, learned)
}

// A transport drop before the first reply needs a sequential check before
// it can be attributed to a provider outage or to pipelining.
var errRetryStatSequential = errors.New("nntp: retry STAT batch sequentially")

// isStatPipelineStallOrDrop reports whether a mid-batch STAT pipeline error is
// a real pipeline stall or transport drop (EOF, timeout, broken socket) rather
// than a genuine service/auth/protocol error.
func isStatPipelineStallOrDrop(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrServiceUnavailable) || errors.Is(err, ErrAuthFailed) {
		return false
	}
	var pe *ProtocolError
	if errors.As(err, &pe) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, ErrConnBroken) {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	return isNetworkError(err)
}

func (p *pool) statSequential(ctx context.Context, prio core.Priority, ids []string, result map[string]bool, attempts int) (time.Duration, error) {
	var rtt time.Duration
	for len(ids) > 0 {
		err := p.withConn(ctx, prio, true, attempts, func(ctx context.Context, c *Conn) error {
			started := time.Now()
			defer func() {
				p.statBatches.Add(1)
				p.statBatchTime.Add(int64(time.Since(started)))
			}()
			// Choose the size once per acquisition. With no separate live
			// slot, a queued BODY waits at most one eight-command batch.
			n := len(ids)
			if prio != core.PriorityPrefetch || p.sem.stats().Size == 1 {
				n = min(n, statSequentialBatchSize)
			}
			for range n {
				if err := ctx.Err(); err != nil {
					return err
				}
				id := ids[0]
				present, err := c.Stat(ctx, id)
				if err != nil {
					return err
				}
				p.brk.commandCompleted()
				result[id] = present
				rtt = c.lastRTT
				ids = ids[1:]
				if c.recoveryProbe != 0 {
					// The breaker probe completed on its first reply; go back
					// through the pool before sending more on this connection.
					return nil
				}
			}
			return nil
		})
		if err != nil {
			return 0, err
		}
	}
	return rtt, nil
}

// statSlotPriority reserves live slots for playback while keeping the
// caller's context for command deadlines and routing.
func statSlotPriority(prio core.Priority) core.Priority {
	if prio == core.PriorityLive {
		return core.PriorityReadahead
	}
	return prio
}

func (p *pool) statMany(ctx context.Context, ids []string) (map[string]bool, error) {
	result := make(map[string]bool, len(ids))
	if len(ids) == 0 {
		return result, nil
	}
	statStart := debuggate.Start(ctx, p.log)
	prio := commandPriority(ctx)
	slotPrio := statSlotPriority(prio)
	var rtt time.Duration
	remaining := ids
	for len(remaining) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		batch := p.statLimiter.begin(len(remaining))
		limit := statDepth(prio, batch.limit, p.statPipe.together())
		if limit == 1 {
			var err error
			n := len(remaining)
			if prio != core.PriorityPrefetch {
				n = min(n, statSequentialBatchSize)
			}
			rtt, err = p.statSequential(ctx, slotPrio, remaining[:n], result, 2)
			p.statLimiter.finish(batch, err == nil, false)
			if err != nil {
				return nil, err
			}
			remaining = remaining[n:]
			continue
		}

		n := min(limit, len(remaining))
		sub := remaining[:n]
		rest := remaining[n:]
		var stalled, probeStalled, clean bool
		var stallKind string
		var received int
		err := p.withConn(ctx, slotPrio, true, 2, func(ctx context.Context, c *Conn) error {
			started := time.Now()
			if c.recoveryProbe != 0 {
				// Try one STAT before pipelining on an unproven connection.
				present, err := c.Stat(ctx, sub[0])
				p.statBatches.Add(1)
				p.statBatchTime.Add(int64(time.Since(started)))
				if err == nil {
					result[sub[0]] = present
					rtt = c.lastRTT
					rest = remaining[1:]
				}
				return err
			}

			partial, e := c.StatMany(ctx, sub)
			if e != nil && len(partial) > 0 {
				p.brk.commandCompleted()
			}
			p.statBatches.Add(1)
			p.statBatchTime.Add(int64(time.Since(started)))
			if e == nil {
				for k, v := range partial {
					result[k] = v
				}
				rtt = c.lastRTT
				clean = len(sub) > 1
				if clean {
					p.statPipe.note(c.lastStatFirst, c.lastRTT)
				}
				return nil
			}
			if len(sub) <= 1 || ctxErr(ctx) != nil || !isStatPipelineStallOrDrop(e) {
				return e
			}
			probeStalled = batch.probe
			if len(partial) == 0 {
				return errors.Join(errRetryStatSequential, e)
			}
			// If the server answered at least one pipelined STAT before
			// stalling or dropping mid-batch, the provider is alive but does
			// not reliably handle this STAT pipeline depth. Preserve the partial
			// replies, lower the depth for this provider, and
			// finish the remaining IDs on a fresh connection without tripping
			// the circuit breaker.
			for k, v := range partial {
				result[k] = v
			}
			var unchecked []string
			for _, id := range sub {
				if _, done := partial[id]; !done {
					unchecked = append(unchecked, id)
				}
			}
			remaining = append(unchecked, rest...)
			stalled = true
			stallKind = logredact.ErrorKind(e)
			received = len(partial)
			return nil
		})
		if batch.probe || stalled || clean {
			before, after := p.statLimiter.finish(batch, clean && !probeStalled, stalled || probeStalled)
			switch {
			case after < before:
				p.log.Info("usenet: STAT pipeline stalled mid-batch; stepping down STAT pipeline limit",
					"from", before, "to", after, "received", received, "batch_size", n, "outcome", stallKind)
			case after > before:
				p.log.Info("usenet: STAT pipeline limit recovered after probe", "from", before, "to", after)
			}
		}
		if errors.Is(err, errRetryStatSequential) {
			rtt, err = p.statSequential(ctx, slotPrio, sub, result, 1)
		}
		if err != nil {
			return nil, err
		}
		if !stalled {
			remaining = rest
		}
	}
	var missing int
	for id, ok := range result {
		if !ok {
			if !statStart.IsZero() {
				missing++
			}
			p.misses.Add(1)
		} else {
			p.statTrust.noteStatPresent(id)
		}
	}
	if !statStart.IsZero() {
		p.log.Debug("usenet: stat batch", "batch_size", len(ids),
			"found", len(result)-missing, "missing", missing, "duration", time.Since(statStart))
	}
	p.latMu.Lock()
	p.latency.add(rtt)
	p.latMu.Unlock()
	return result, nil
}

// authProbe tries one login on a provider disabled by an authentication
// failure. Success re-enables it; another rejection doubles the delay to
// the next probe; any other error retries after the minimum delay.
func (p *pool) authProbe() {
	defer p.wg.Done()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if debuggate.Enabled(ctx, p.log) {
		p.log.Debug("usenet: starting auth recovery probe")
	}
	go func() {
		select {
		case <-p.stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	// Idle sockets in an auth-locked pool cannot serve callers. Drop them
	// so the login probe can reserve a socket even at a cap of one.
	p.discardIdle()
	c, err := p.dialAuthProbe(ctx)
	switch {
	case err == nil:
		p.dials.Add(1)
		p.brk.authRecovered()
		p.log.Info("usenet: provider accepted credentials again; re-enabled")

		go p.finishClose(c, true)
	case ctx.Err() != nil:
		p.brk.authProbeInconclusive(err)
	case errors.Is(err, ErrAuthFailed):
		p.errs.Add(1)
		d := p.brk.authFailure(err)
		p.log.Warn("usenet: provider still rejects credentials", "outcome", logredact.ErrorKind(err), "retry_in", d)
	default:
		p.brk.authProbeInconclusive(err)
		if debuggate.Enabled(context.Background(), p.log) {
			p.log.Debug("usenet: auth probe could not reach provider", "outcome", logredact.ErrorKind(err))
		}
	}
}

// The auth probe uses a transient socket outside the pool's live count,
// but shares the handshake cap with pooled dials.
func (p *pool) dialAuthProbe(ctx context.Context) (*Conn, error) {
	p.mu.Lock()
	for !p.closed && p.handshakesLocked() >= maxPoolHandshakes {
		if err := p.waitDialSlotLocked(ctx, false, false, 0); err != nil {
			p.mu.Unlock()
			return nil, err
		}
	}
	if p.closed {
		p.mu.Unlock()
		return nil, ErrPoolClosed
	}
	p.limit.authDialing++
	p.mu.Unlock()
	policy := socketDialPolicy{opened: new(atomic.Bool)}
	c, err := p.dialWithDiagnostics(ctx, "usenet: auth recovery probe dialed", true, policy)
	p.mu.Lock()
	p.limit.authDialing--
	switch {
	case c != nil:
		// The caller only closes it: keep it counted until that finishes.
		p.limit.closing++
	case policy.admitted(err):
		p.noteCloseLocked(1)
	}
	p.signalDialLocked()
	p.mu.Unlock()
	return c, err
}

// warm opens and authenticates one connection and returns it to the idle pool.
func (p *pool) warm(ctx context.Context, n int) error {
	// Multiple concurrent health checks may all request a warm pool. Serialize
	// each provider's warming pass so they share the same bounded idle set.
	p.warmMu.Lock()
	defer p.warmMu.Unlock()
	return p.warmLocked(ctx, n, false)
}

func (p *pool) warmLocked(ctx context.Context, n int, opportunistic bool) error {
	// Reserve the first slot normally and take only immediately available
	// siblings. A capacity refusal during checkout must never wait while a
	// sibling is holding the remaining slot.
	n = min(n, 4, p.target(), p.sem.stats().Size)
	if n <= 0 {
		return nil
	}
	prio := commandPriority(ctx)
	if opportunistic {
		if ctx.Err() != nil || !p.sem.TryAcquire(prio) {
			return ctx.Err()
		}
	} else if err := p.sem.Acquire(ctx, prio); err != nil {
		return err
	}
	slots := 1
	for slots < n && p.sem.TryAcquire(prio) {
		slots++
	}
	type acquired struct {
		c   *Conn
		err error
	}
	ready := make(chan acquired, slots)
	for i := 0; i < slots; i++ {
		go func() {
			c, _, err := p.checkout(ctx, prio, false)
			if err != nil {
				p.sem.Release(prio)
				ready <- acquired{err: err}
				return
			}
			if c != nil && c.recoveryProbe != 0 {
				// put would release the recovery probe on a socket that has
				// not run a command yet; hold it until one succeeds.
				if cmdErr := p.firstCommand(ctx, c); cmdErr != nil {
					_ = c.Close()
					if ctxErr(ctx) == nil {
						p.errs.Add(1)
						// Cooldown recorded and reservation released atomically,
						// before put frees the slot for another dial.
						p.brk.connFailureProbe(c.recoveryProbe, cmdErr)
					}
					p.put(c, prio) // discards the socket; releases the probe if still held
					ready <- acquired{err: cmdErr}
					return
				}
				p.brk.connectOK(c.recoveryProbe)
				c.recoveryProbe = 0
			}
			ready <- acquired{c: c}
		}()
	}
	var first, limit error
	var warmed []*Conn
	for i := 0; i < slots; i++ {
		got := <-ready
		switch {
		case got.c != nil:
			warmed = append(warmed, got.c)
		case errors.Is(got.err, errAtLimit):
			limit = got.err
		case first == nil:
			first = got.err
		}
	}
	for _, c := range warmed {
		p.put(c, prio)
	}
	if first == nil && len(warmed) == 0 {
		return limit
	}
	return first
}

// commandFailed finishes a recovery probe before its socket can go back to the
// pool. An article miss proves the connection. Cancellation and local input
// errors discard an unproven socket without penalizing the provider.
func (p *pool) commandFailed(c *Conn, err error, reused bool, ctx context.Context) error {
	probe := c.recoveryProbe
	if probe != 0 {
		if refusal := p.recordAccountCooldown(err); refusal != nil {
			p.reportThrottleImpact(ctx, refusal)
			_ = c.Close()
			p.brk.releaseProbe(probe)
			return refusal
		}
	}
	if probe == 0 {
		return p.failed(err, reused, ctx)
	}
	if ctxErr(ctx) == nil && errors.Is(err, ErrNoSuchArticle) {
		p.misses.Add(1)
		p.brk.connectOK(probe)
		c.recoveryProbe = 0
		return err
	}
	_ = c.Close()
	if cause := ctxErr(ctx); cause != nil {
		return cause
	}
	if isBodyDrainError(err) {
		p.brk.releaseProbe(probe)
		return err
	}
	if !errors.Is(err, ErrInvalidMessageID) && !errors.Is(err, core.ErrBudgetExhausted) && !errors.Is(err, ErrArticleDecodeLimit) {
		p.errs.Add(1)
		p.brk.connFailureProbe(probe, err)
	}
	return err
}

// failed classifies and records an error from a request on this pool.
func (p *pool) failed(err error, reused bool, ctx context.Context) error {
	if refusal := p.recordAccountCooldown(err); refusal != nil {
		p.reportThrottleImpact(ctx, refusal)
		return refusal
	}
	switch {
	case ctxErr(ctx) != nil:
		return ctxErr(ctx)
	case errors.Is(err, ErrNoSuchArticle):
		// A 430 is a completed command: the connect path works. It must
		// not clear a cooldown earned by failed BODY commands.
		p.misses.Add(1)
		p.brk.connectOK(0)
	case errors.Is(err, ErrInvalidMessageID), errors.Is(err, core.ErrBudgetExhausted), errors.Is(err, ErrArticleDecodeLimit), isBodyDrainError(err):
	default:
		p.errs.Add(1)
		switch {
		case isNetworkError(err):
			if reused && !isTimeoutError(err) {
				// A peer can close idle sockets without being unavailable.
				// Retire confirmed closes before the fresh retry checks capacity.
				p.discardClosedIdle()
				return fmt.Errorf("%w: %w", errStaleReuse, err)
			}
			capacity := 0
			if p.sem != nil {
				capacity = p.sem.stats().Size
			}
			p.brk.commandSocketFailure(err, capacity)
		case errors.Is(err, ErrServiceUnavailable):
			p.brk.commandFailure(err)
		default:
			p.brk.noteError(err)
		}
		if errors.Is(err, ErrCorrupt) {
			p.log.Warn("usenet: corrupt article", "outcome", logredact.ErrorKind(err))
		}
	}
	return err
}

// ProviderStats is a snapshot of one provider for the admin dashboard.
type ProviderStats struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Host     string `json:"host"`
	Priority int    `json:"priority"`
	Backfill bool   `json:"backfill"`

	// State is StateOK, StateBackoff or StateAuthFail.
	State        string    `json:"state"`
	BackoffUntil time.Time `json:"backoffUntil,omitempty"`
	LastError    string    `json:"lastError,omitempty"`
	LastErrorAt  time.Time `json:"lastErrorAt,omitempty"`

	// MaxConnections is the effective limit; it drops below
	// ConfiguredConnections (or NodeShare) when the server refuses more.
	MaxConnections        int `json:"maxConnections"`
	ConfiguredConnections int `json:"configuredConnections"`
	LiveConnections       int `json:"liveConnections"`   // open sockets
	ActiveConnections     int `json:"activeConnections"` // slots in use
	IdleConnections       int `json:"idleConnections"`
	// MinIdle is the configured warm floor (0 = none for this pool);
	// WarmIdleConnections is how much of it is currently held idle.
	MinIdle             int   `json:"minIdle"`
	WarmIdleConnections int   `json:"warmIdleConnections"`
	BackgroundRedials   int64 `json:"backgroundRedials"` // floor janitor dials
	RedialFailures      int64 `json:"redialFailures"`
	PrefetchActive      int   `json:"prefetchActive"`
	WaitingLive         int   `json:"waitingLive"`
	WaitingReadahead    int   `json:"waitingReadahead"`
	WaitingPrefetch     int   `json:"waitingPrefetch"`
	// NodeShare is this node's part of ConfiguredConnections when the
	// account's connections are divided among cluster nodes (0 otherwise).
	NodeShare int `json:"nodeShare,omitempty"`
	// LimitLearned reports that the server's own connection limit holds
	// MaxConnections below the configured count (or NodeShare). ServerLimit
	// is the limit the server stated, when it did; without one the pool
	// widens back one connection at a time while requests succeed.
	LimitLearned     bool  `json:"limitLearned,omitempty"`
	ServerLimit      int   `json:"serverLimit,omitempty"`
	LimitRefusals    int64 `json:"limitRefusals"`    // dials refused as over the limit
	TeardownRefusals int64 `json:"teardownRefusals"` // refusals retried as server teardown

	Bytes              int64   `json:"bytes"` // received off the wire
	Articles           int64   `json:"articles"`
	Misses             int64   `json:"misses"`
	BodyMisses         int64   `json:"bodyMisses"`              // BODY responses unavailable on this provider
	BodyTakedowns      int64   `json:"bodyTakedowns"`           // subset of BodyMisses with status 451
	StatVerified       int64   `json:"statVerified"`            // STAT-223 articles later checked by BODY
	StatFalsePositives int64   `json:"statFalsePositives"`      // STAT-223 articles whose BODY failed
	StatUntrusted      bool    `json:"statUntrusted,omitempty"` // STAT-223 is verified with BODY before trusting
	StatFailureRate    float64 `json:"statFailureRate,omitempty"`
	BackfillSaves      int64   `json:"backfillSaves"` // body fetches saved after earlier provider misses
	// Spillovers are requests served by this provider because every
	// higher-priority provider was saturated (never counted on backfill).
	Spillovers int64 `json:"spillovers"`
	Errors     int64 `json:"errors"`
	Dials      int64 `json:"dials"`

	AvgLatency       time.Duration `json:"avgLatency"`                 // command round trip (EWMA)
	AvgFetchTime     time.Duration `json:"avgFetchTime"`               // whole article (EWMA)
	AvgFirstByteTime time.Duration `json:"avgFirstByteTime,omitempty"` // unpipelined BODY until its body data starts (EWMA)
	TCPDialTime      time.Duration `json:"tcpDialTime"`
	TLSHandshakeTime time.Duration `json:"tlsHandshakeTime"`
	GreetingTime     time.Duration `json:"greetingTime"`
	AuthTime         time.Duration `json:"authTime"`
	BODYBatches      int64         `json:"bodyBatches"`
	BODYPipelined    int64         `json:"bodyPipelined"`
	STATBatches      int64         `json:"statBatches"`
	STATBatchTime    time.Duration `json:"statBatchTime"`

	// LiveFetchP50 is the median of recent live article fetches, the basis
	// of the head-of-line hedge delay. Hedges* count duplicate fetches this
	// provider served for a stalled live fetch on another connection: wins
	// reached the viewer first, losses did not; HedgeWastedBytes are bytes
	// read for the losing side of those races.
	LiveFetchP50     time.Duration `json:"liveFetchP50"`
	Hedges           int64         `json:"hedges"`
	HedgeWins        int64         `json:"hedgeWins"`
	HedgeLosses      int64         `json:"hedgeLosses"`
	HedgeWastedBytes int64         `json:"hedgeWastedBytes"`
}

func (p *pool) stats() ProviderStats {
	st := ProviderStats{
		ID: p.cfg.ID, Name: p.cfg.Name, Host: p.cfg.Host,
		Priority: p.cfg.Priority, Backfill: p.cfg.Backfill,
	}
	state, until, lastErr, lastAt := p.brk.state()
	st.State = state
	if state == StateBackoff {
		st.BackoffUntil = until
	}
	if state != StateOK && lastErr != nil {
		st.LastError, st.LastErrorAt = lastErr.Error(), lastAt
	}
	ss := p.sem.stats()
	st.MaxConnections = ss.Size
	st.ConfiguredConnections = p.size
	st.ActiveConnections = ss.InUse
	st.PrefetchActive = ss.Prefetching
	st.WaitingLive = ss.Waiting[core.PriorityLive]
	st.WaitingReadahead = ss.Waiting[core.PriorityReadahead]
	st.WaitingPrefetch = ss.Waiting[core.PriorityPrefetch]
	p.bodyMu.Lock()
	st.WaitingLive += len(p.bodyQueue[core.PriorityLive])
	st.WaitingReadahead += len(p.bodyQueue[core.PriorityReadahead])
	st.WaitingPrefetch += len(p.bodyQueue[core.PriorityPrefetch])
	p.bodyMu.Unlock()
	st.MinIdle = p.idleFloor()
	p.mu.Lock()
	if p.share > 0 {
		st.NodeShare = p.targetLocked()
	}
	st.LimitLearned = p.limitedLocked()
	st.ServerLimit = p.limit.stated
	st.LiveConnections = p.live
	st.IdleConnections = len(p.idle)
	if p.closed {
		st.State = StateClosed
	}
	p.mu.Unlock()
	st.WarmIdleConnections = min(st.IdleConnections, st.MinIdle)
	st.BackgroundRedials = p.bgRedials.Load()
	st.RedialFailures = p.redialFails.Load()
	st.Bytes = p.bytes.Load()
	st.Articles = p.articles.Load()
	st.Misses = p.misses.Load()
	st.BackfillSaves = p.backfillSaves.Load()
	st.Spillovers = p.spillovers.Load()
	st.LimitRefusals = p.limitRefusals.Load()
	st.TeardownRefusals = p.teardownRefusals.Load()
	st.BodyMisses = p.bodyMisses.Load()
	st.BodyTakedowns = p.bodyTakedowns.Load()
	st.StatVerified, st.StatFalsePositives, st.StatUntrusted, st.StatFailureRate = p.statTrust.snapshot()
	st.Errors = p.errs.Load()
	st.Dials = p.dials.Load()
	st.TCPDialTime = time.Duration(p.tcpTime.Load())
	st.TLSHandshakeTime = time.Duration(p.tlsTime.Load())
	st.GreetingTime = time.Duration(p.greetingTime.Load())
	st.AuthTime = time.Duration(p.authTime.Load())
	st.BODYBatches = p.bodyBatches.Load()
	st.BODYPipelined = p.bodyPipelined.Load()
	st.STATBatches = p.statBatches.Load()
	st.STATBatchTime = time.Duration(p.statBatchTime.Load())
	p.latMu.Lock()
	st.AvgLatency = time.Duration(p.latency.v)
	st.AvgFetchTime = time.Duration(p.fetching.v)
	st.AvgFirstByteTime = time.Duration(p.firstByte.v)
	st.LiveFetchP50, _ = p.liveLat.median()
	p.latMu.Unlock()
	st.Hedges = p.hedges.Load()
	st.HedgeWins = p.hedgeWins.Load()
	st.HedgeLosses = p.hedgeLosses.Load()
	st.HedgeWastedBytes = p.hedgeWaste.Load()
	return st
}

// avgFetch is the whole-article fetch time EWMA (0 until measured).
func (p *pool) avgFetch() time.Duration {
	p.latMu.Lock()
	defer p.latMu.Unlock()
	return time.Duration(p.fetching.v)
}

// idleFloor is how many live connections the janitor keeps warm for this
// pool: zero for backfill pools, when the floor is disabled, or when
// keepalive pings are off (unpinged connections would go stale anyway).
// It never exceeds the pool's effective (possibly server-limited) size.
func (p *pool) idleFloor() int {
	m := int(p.minIdle.Load())
	if p.cfg.Backfill || m < 0 || p.o.KeepAlive <= 0 {
		return 0
	}
	return min(p.target(), p.sem.stats().Size, m)
}

// targetLocked is the connection count this pool aims for: the configured
// size, or this node's share of it in a cluster. p.mu must be held.
func (p *pool) targetLocked() int {
	if p.share > 0 && p.share < p.size {
		return p.share
	}
	return p.size
}

func (p *pool) target() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.targetLocked()
}

// setShare sets this node's share of the configured connections (0 = all
// of them). Shrinking is graceful: requests holding connections finish
// (their connections close when returned while the pool is above its new
// target) and idle connections beyond the target close now. Growing lets
// waiting requests take the new slots at once. It reports whether the
// target changed.
func (p *pool) setShare(n int) bool {
	n = max(n, 0)
	p.mu.Lock()
	if p.closed || p.share == n {
		p.mu.Unlock()
		return false
	}
	before := p.targetLocked()
	p.share = n
	target := p.targetLocked()
	keep := p.effectiveLocked()
	var drop []*Conn
	for p.live > keep && len(p.idle) > 0 {
		drop = append(drop, p.idle[0]) // least recently used first
		p.idle[0] = nil
		p.idle = p.idle[1:]
		p.live--
		p.limit.closing++
	}
	p.mu.Unlock()
	for _, c := range drop {
		go p.finishClose(c, true)
	}
	if before == target {
		return false
	}
	// A learned server limit still applies under the new target.
	p.applySize()
	p.wakeBodyWorkers()
	p.log.Info("usenet: connection share changed", "configured", p.size, "from", before, "to", target, "closed_idle", len(drop))
	return true
}
