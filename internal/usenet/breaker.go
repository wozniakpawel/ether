package usenet

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Provider states reported in statistics.
const (
	StateOK       = "ok"
	StateBackoff  = "backoff"     // connection failures; retrying after a delay
	StateAuthFail = "auth_failed" // disabled; re-probed after a growing backoff or on a settings change
	StateClosed   = "closed"
)

// breaker is a per-provider circuit breaker. Authentication failures open it
// until a single background probe (see pool.authProbe) logs in again; probes
// run after authMin, doubling per failed probe up to authMax, so a provider
// whose auth service has a transient outage heals by itself while bad
// credentials cost one login attempt per backoff. A new pool (created when
// settings change) starts closed.
// Two ladders share one reported backoff. Connect failures (dial, TLS,
// greeting, transport-level handshake) pause new dials only: sockets that
// already authenticated stay usable. Explicit service failures and a streak of failed command sockets pause
// the provider entirely, idle sockets included. A successful dial followed by any completed command — STAT, or
// even a 430 — resets the connect ladder, so a health check can dial
// concurrently again. A BODY success resets the command ladder. A provider that
// others stand in for may get no BODY for days, so a keepalive that is answered
// after the backoff resets it too, but not one after another: a provider whose
// DATE works and whose BODY does not stays tripped (see answered). The
// first open of either ladder stays at minBackoff (1s). A successful login
// alone does not reset either ladder. After a simultaneous-IP refusal,
// only a completed recovery probe resets the connect ladder. Commands on
// existing connections can still reset the command ladder.
type tripCause uint8

const (
	tripNone tripCause = iota
	tripConnect
	tripCommand
	tripCommandSocket // recorded after failures on multiple command sockets
	tripDial          // a connect failure of one dial, which had an ID if it began after the trip
)

const minCommandSocketFailures = 3

type breaker struct {
	mu            sync.Mutex
	now           func() time.Time
	minBackoff    time.Duration
	maxBackoff    time.Duration
	failThreshold int

	authMin, authMax time.Duration
	onChange         func()
	onTransition     func(prevState, curState string, backoff, outageDur time.Duration, err error)
	hasHealthy       func() bool

	changed      chan struct{}
	networkProbe uint64 // ID of the one dial testing an expired connect backoff; 0 when none
	probeSeq     uint64 // last probe ID handed out; IDs are never reused
	cause        tripCause

	connectFailures     int
	connectUntil        time.Time
	connectIPLocked     bool // only a fresh recovery probe can clear an IP refusal
	commandFailures     int
	commandUntil        time.Time
	answeredAt          time.Time     // a DATE ended the command failures, and no BODY has succeeded since
	answerWait          time.Duration // how long the next DATE waits after one that was wrong
	answerFrom          time.Time     // from when a DATE may end the command failures again
	rateUntil           time.Time
	rateBackoff         time.Duration
	rateDelayStated     bool
	rateRecovered       time.Time
	onThrottleRecovered func(time.Time)
	rateName            string
	socketFailures      int // retired command sockets since the last valid response

	authErr   error
	authFails int       // consecutive failed logins (initial failure + probes)
	authUntil time.Time // next auth probe is due
	probing   bool      // an auth probe is in flight
	outageAt  time.Time
	lastErr   error
	lastAt    time.Time
}

func newBreaker(minB, maxB time.Duration, threshold int, now func() time.Time) *breaker {
	if threshold < 1 {
		threshold = 1
	}
	return &breaker{now: now, minBackoff: minB, maxBackoff: maxB, failThreshold: threshold,
		authMin: DefaultAuthRetryMin, authMax: DefaultAuthRetryMax, changed: make(chan struct{})}
}

func (b *breaker) connectTrippedLocked() bool {
	if b.connectFailures >= b.failThreshold {
		return true
	}
	return b.connectFailures > 0 && (b.hasHealthy == nil || !b.hasHealthy())
}

func (b *breaker) reportedLocked() (string, string) {
	var errText string
	if b.lastErr != nil {
		errText = b.lastErr.Error()
	}
	switch {
	case b.authErr != nil:
		return StateAuthFail, errText
	case b.now().Before(b.blockedUntil()) || b.connectTrippedLocked() || b.commandFailures >= b.failThreshold:
		return StateBackoff, errText
	default:
		return StateOK, errText
	}
}

// authDisabled reports a credential lockout. That refuses every socket.
func (b *breaker) authDisabled() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.authErr != nil {
		return fmt.Errorf("%w: %v", ErrProviderDisabled, b.authErr)
	}
	return nil
}

// idleAllowed reports whether an already-authenticated socket may be used.
// Command backoff means those sockets are the failing ones. Connect backoff
// does not: only new dials wait.
func (b *breaker) idleAllowed() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.now().Before(b.rateUntil) {
		return b.accountCooldownLocked()
	}
	if b.authErr != nil {
		return fmt.Errorf("%w: %v", ErrProviderDisabled, b.authErr)
	}
	if now := b.now(); now.Before(b.commandUntil) {
		return fmt.Errorf("%w for %s: %v", ErrProviderBackoff, b.commandUntil.Sub(now).Round(time.Millisecond), b.lastErr)
	}
	return nil
}

// allow returns nil if a new dial may be attempted now.
func (b *breaker) allow() error {
	_, err := b.allowWithWake()
	return err
}

// allowWithWake checks admission and subscribes to changes under the same lock.
func (b *breaker) allowWithWake() (<-chan struct{}, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.now().Before(b.rateUntil) {
		return nil, b.accountCooldownLocked()
	}
	if b.authErr != nil {
		return nil, fmt.Errorf("%w: %v", ErrProviderDisabled, b.authErr)
	}
	if until := b.blockedUntil(); b.now().Before(until) {
		return nil, fmt.Errorf("%w for %s: %v", ErrProviderBackoff, until.Sub(b.now()).Round(time.Millisecond), b.lastErr)
	}
	return b.changed, nil
}

// admit reserves a single half-open dial after a connect backoff and returns
// its non-zero probe ID; 0 means no probe is needed. Only the holder of that
// ID may finish the reservation (releaseProbe, connFailureProbe), so a socket
// from an earlier probe can never release a newer one. Command failures do
// not serialize dials once their window has passed: a STAT health check must
// be able to fan out. allow remains a read-only check.
func (b *breaker) admit() (uint64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.now().Before(b.rateUntil) {
		return 0, b.accountCooldownLocked()
	}
	if b.authErr != nil {
		return 0, fmt.Errorf("%w: %v", ErrProviderDisabled, b.authErr)
	}
	if b.now().Before(b.blockedUntil()) || b.networkProbe != 0 {
		return 0, ErrProviderBackoff
	}
	if b.connectFailures >= b.failThreshold {
		b.probeSeq++
		b.networkProbe = b.probeSeq
		return b.networkProbe, nil
	}
	return 0, nil
}

// releaseProbe ends the reservation id. It is a no-op when id is not the
// current reservation (already cleared by connectOK, or superseded).
func (b *breaker) releaseProbe(id uint64) {
	if id == 0 {
		return
	}
	b.mu.Lock()
	b.releaseProbeLocked(id)
	b.mu.Unlock()
}

func (b *breaker) releaseProbeLocked(id uint64) {
	if id != 0 && b.networkProbe == id {
		b.networkProbe = 0
		b.signalLocked()
	}
}

// connFailureProbe records a failed dial, TLS handshake, greeting, or
// transport setup. Established sockets are not at fault. It releases the
// dial's reservation, if it had one, under the same lock hold, cooldown first,
// so no other dial is admitted between them. Simultaneous-IP capacity refusals
// open the connect window immediately rather than spending a second login
// handshake against an IP-locked account.
func (b *breaker) connFailureProbe(id uint64, err error) time.Duration {
	return b.open(&b.connectFailures, &b.connectUntil, tripDial, err, isIPLimitErr(err), id, 0)
}

// connectOK resets the connect ladder. A completed command (STAT, including
// 430, or BODY) proves the path that a probe dial just opened. It does not
// forgive command failures on sockets that were already up. A nonzero ID
// may only complete its own reservation.
func (b *breaker) connectOK(probeID uint64) {
	var notify bool
	var trans bool
	var prevState, curState string
	var outageDur time.Duration
	defer func() {
		if trans && b.onTransition != nil {
			b.onTransition(prevState, curState, 0, outageDur, nil)
		}
		if notify {
			b.onChange()
		}
	}()
	b.mu.Lock()
	defer b.mu.Unlock()
	b.socketFailures = 0
	if (probeID != 0 && b.networkProbe != probeID) || (probeID == 0 && b.connectIPLocked) {
		return
	}
	var prevErr string
	prevState, prevErr = b.reportedLocked()
	b.connectFailures = 0
	b.connectUntil = time.Time{}
	b.connectIPLocked = false
	b.networkProbe = 0
	if b.cause == tripConnect {
		b.cause = tripNone
	}
	b.signalLocked()
	if b.commandFailures == 0 && b.authErr == nil {
		b.lastErr = nil
		b.lastAt = time.Time{}
	}
	var curErr string
	curState, curErr = b.reportedLocked()
	if prevState != StateOK && curState == StateOK {
		trans = true
		if !b.outageAt.IsZero() {
			outageDur = max(time.Duration(0), b.now().Sub(b.outageAt))
			b.outageAt = time.Time{}
		}
	}
	notify = b.onChange != nil && (curState != prevState || curErr != prevErr)
}

const (
	answerWaitMin = 10 * time.Minute
	answerWaitMax = 24 * time.Hour
)

// answered records a keepalive that the provider answered. After a backoff it
// ends the command failures: the service that refused them is back. If commands
// fail again before a BODY succeeds, the answer was wrong, and the next one has
// to wait, twice as long each time.
func (b *breaker) answered() {
	var trans bool
	var prevState, curState string
	var outageDur time.Duration
	var notify bool
	defer func() {
		if trans && b.onTransition != nil {
			b.onTransition(prevState, curState, 0, outageDur, nil)
		}
		if notify {
			b.onChange()
		}
	}()
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	if b.commandFailures < b.failThreshold || now.Before(b.commandUntil) || now.Before(b.answerFrom) {
		return
	}
	var prevErr string
	prevState, prevErr = b.reportedLocked()
	b.commandFailures = 0
	b.commandUntil = time.Time{}
	b.answeredAt = now
	if b.cause == tripCommand {
		b.cause = tripNone
	}
	b.signalLocked()
	if b.connectFailures == 0 && b.authErr == nil {
		b.lastErr = nil
		b.lastAt = time.Time{}
	}
	var curErr string
	curState, curErr = b.reportedLocked()
	if prevState != StateOK && curState == StateOK {
		trans = true
		if !b.outageAt.IsZero() {
			outageDur = max(time.Duration(0), now.Sub(b.outageAt))
			b.outageAt = time.Time{}
		}
	}
	notify = b.onChange != nil && (curState != prevState || curErr != prevErr)
}

// success resets the command ladder after a BODY that actually returned an
// article. The exchange also proves the provider is reachable, so the
// connect ladder clears with it.
func (b *breaker) success() {
	b.bodyOK(0)
}

func (b *breaker) bodyOK(probeID uint64) {
	var notify bool
	var trans bool
	var prevState, curState string
	var outageDur time.Duration
	var recoveredAt time.Time
	defer func() {
		if !recoveredAt.IsZero() && b.onThrottleRecovered != nil {
			b.onThrottleRecovered(recoveredAt)
		}
		if trans && b.onTransition != nil {
			b.onTransition(prevState, curState, 0, outageDur, nil)
		}
		if notify {
			b.onChange()
		}
	}()
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	if !b.rateUntil.IsZero() && !now.Before(b.rateUntil) && b.rateUntil.After(b.rateRecovered) {
		b.rateRecovered = now
		b.rateBackoff = 0
		recoveredAt = now
	}
	var prevErr string
	prevState, prevErr = b.reportedLocked()
	b.commandFailures = 0
	b.commandUntil = time.Time{}
	b.answeredAt, b.answerWait, b.answerFrom = time.Time{}, 0, time.Time{}
	b.socketFailures = 0
	if (probeID == 0 && !b.connectIPLocked) || (probeID != 0 && b.networkProbe == probeID) {
		b.connectFailures = 0
		b.connectUntil = time.Time{}
		b.connectIPLocked = false
		b.networkProbe = 0
		b.cause = tripNone
	} else if b.cause == tripCommand {
		b.cause = tripConnect
	}
	b.signalLocked()
	if b.connectFailures == 0 && b.authErr == nil {
		b.lastErr = nil
		b.lastAt = time.Time{}
	}
	var curErr string
	curState, curErr = b.reportedLocked()
	if prevState != StateOK && curState == StateOK {
		trans = true
		if !b.outageAt.IsZero() {
			outageDur = max(time.Duration(0), b.now().Sub(b.outageAt))
			b.outageAt = time.Time{}
		}
	}
	notify = b.onChange != nil && (curState != prevState || curErr != prevErr)
}

// cappedDouble doubles d, clamped to [lo, hi].
func cappedDouble(d, lo, hi time.Duration) time.Duration {
	// lo>hi or d already past the cap collapses to hi; d>hi/2 returns hi before doubling, so d*2 cannot overflow.
	if lo > hi || d > hi/2 {
		return hi
	}
	return min(max(d*2, lo), hi)
}

// connLimitFailure records a connection-limit refusal after retries left zero
// established sockets on the pool, opening connect backoff immediately.
func (b *breaker) connLimitFailure(probeID uint64, err error) time.Duration {
	return b.open(&b.connectFailures, &b.connectUntil, tripConnect, err, true, probeID, 0)
}

// commandFailure records a failure of a command on a socket that was
// already up: BODY 502, a reset, or a timeout.
func (b *breaker) commandFailure(err error) time.Duration {
	return b.open(&b.commandFailures, &b.commandUntil, tripCommand, err, false, 0, 0)
}

func (b *breaker) commandSocketFailure(err error, capacity int) {
	// One bad connection says little about the pool. Large pools need
	// broader evidence, while even a one-slot pool can try replacements.
	required := max(minCommandSocketFailures, min(8, (capacity+3)/4))
	b.open(&b.commandFailures, &b.commandUntil, tripCommandSocket, err, true, 0, required)
}

// commandCompleted ends a command socket failure streak without clearing backoff.
func (b *breaker) commandCompleted() {
	b.mu.Lock()
	b.socketFailures = 0
	b.mu.Unlock()
}

func (b *breaker) open(failures *int, until *time.Time, cause tripCause, err error, immediate bool, probeID uint64, socketThreshold int) time.Duration {
	var notify bool
	var trans bool
	var prevState, curState string
	var backoff time.Duration
	defer func() {
		if trans && b.onTransition != nil {
			b.onTransition(prevState, curState, backoff, 0, err)
		}
		if notify {
			b.onChange()
		}
	}()
	b.mu.Lock()
	defer b.mu.Unlock()
	if probeID != 0 && b.networkProbe != probeID {
		return 0
	}
	if !core.SourceRetryAt(err).IsZero() {
		b.releaseProbeLocked(probeID)
		return 0
	}
	var prevErr string
	prevState, prevErr = b.reportedLocked()
	// Runs under the same lock hold, after the cooldown is recorded below.
	defer b.releaseProbeLocked(probeID)
	defer func() {
		var curErr string
		curState, curErr = b.reportedLocked()
		notify = b.onChange != nil && (curState != prevState || curErr != prevErr)
		if curState == StateBackoff && prevState != StateBackoff {
			trans = true
			if b.outageAt.IsZero() {
				b.outageAt = b.now()
			}
		}
	}()
	if cause == tripCommandSocket {
		b.lastErr, b.lastAt = err, b.now()
		b.socketFailures = min(b.socketFailures+1, socketThreshold)
		if b.socketFailures < socketThreshold {
			return 0
		}
		cause = tripCommand
	} else {
		b.socketFailures = 0
	}
	// Whatever was under way when the backoff began fails with it. That is one
	// outage, however many dials and commands there were.
	underWay := probeID == 0 && b.now().Before(*until)
	if cause == tripDial {
		// Since the trip, admit has given every dial an ID.
		cause = tripConnect
		underWay = probeID == 0 && *failures >= b.failThreshold
	}
	if underWay {
		b.lastErr, b.lastAt = err, b.now()
		b.connectIPLocked = b.connectIPLocked || cause == tripConnect && isIPLimitErr(err)
		return 0
	}
	*failures++
	if immediate && *failures < b.failThreshold {
		*failures = b.failThreshold
	}
	b.lastErr, b.lastAt = err, b.now()
	if *failures < b.failThreshold {
		return 0
	}
	if cause == tripCommand && !b.answeredAt.IsZero() {
		b.answeredAt = time.Time{}
		b.answerWait = cappedDouble(b.answerWait, answerWaitMin, answerWaitMax)
		b.answerFrom = b.now().Add(b.answerWait)
	}
	d := b.minBackoff
	for i := b.failThreshold; i < *failures && d < b.maxBackoff; i++ {
		d = cappedDouble(d, b.minBackoff, b.maxBackoff)
	}
	d = min(d, b.maxBackoff)
	backoff = d
	*until = b.now().Add(d)
	if cause == tripConnect && isIPLimitErr(err) {
		b.connectIPLocked = true
	}
	b.cause = cause
	b.signalLocked()
	return d
}

// authFailure disables the provider after a rejected login and returns the
// delay until the next probe. Failures reported while already disabled and
// not probing (concurrent dials racing the first one) do not grow the
// backoff.
func (b *breaker) authFailure(err error) time.Duration {
	return b.authFailureProbe(0, err)
}

func (b *breaker) authFailureProbe(probeID uint64, err error) time.Duration {
	var notify bool
	var trans bool
	var prevState, curState string
	var backoff time.Duration
	defer func() {
		if trans && b.onTransition != nil {
			b.onTransition(prevState, curState, backoff, 0, err)
		}
		if notify {
			b.onChange()
		}
	}()
	b.mu.Lock()
	defer b.mu.Unlock()
	if probeID != 0 && b.networkProbe != probeID {
		return 0
	}
	defer b.releaseProbeLocked(probeID)
	var prevErr string
	prevState, prevErr = b.reportedLocked()
	defer func() {
		var curErr string
		curState, curErr = b.reportedLocked()
		notify = b.onChange != nil && (curState != prevState || curErr != prevErr)
		if curState == StateAuthFail && prevState != StateAuthFail {
			trans = true
			if b.outageAt.IsZero() {
				b.outageAt = b.now()
			}
		}
	}()
	now := b.now()
	b.lastErr, b.lastAt = err, now
	if b.authErr != nil && !b.probing {
		return max(b.authUntil.Sub(now), 0)
	}
	b.probing = false
	b.authErr = err
	b.socketFailures = 0
	b.authFails++
	d := b.authMin
	for i := 1; i < b.authFails && d < b.authMax; i++ {
		d = cappedDouble(d, b.authMin, b.authMax)
	}
	d = min(d, b.maxMax())
	backoff = d
	b.authUntil = now.Add(d)
	b.signalLocked()
	return d
}

func (b *breaker) maxMax() time.Duration {
	return b.authMax
}

// authProbeDue reports whether an auth-disabled provider is due a login
// probe, and if so claims it so only one runs at a time.
func (b *breaker) authProbeDue() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.authErr == nil || b.probing || b.now().Before(b.authUntil) {
		return false
	}
	b.probing = true
	return true
}

// authRecovered re-enables the provider after a successful login probe.
func (b *breaker) authRecovered() {
	var notify bool
	var trans bool
	var prevState, curState string
	var outageDur time.Duration
	defer func() {
		if trans && b.onTransition != nil {
			b.onTransition(prevState, curState, 0, outageDur, nil)
		}
		if notify {
			b.onChange()
		}
	}()
	b.mu.Lock()
	defer b.mu.Unlock()
	var prevErr string
	prevState, prevErr = b.reportedLocked()
	b.authErr, b.authFails, b.authUntil, b.probing = nil, 0, time.Time{}, false
	b.signalLocked()
	if b.commandFailures == 0 && b.authErr == nil {
		b.lastErr = nil
		b.lastAt = time.Time{}
	}
	var curErr string
	curState, curErr = b.reportedLocked()
	if prevState != StateOK && curState == StateOK {
		trans = true
		if !b.outageAt.IsZero() {
			outageDur = max(time.Duration(0), b.now().Sub(b.outageAt))
			b.outageAt = time.Time{}
		}
	}
	notify = b.onChange != nil && (curState != prevState || curErr != prevErr)
}

// authProbeInconclusive ends a probe that failed for a reason other than
// the credentials (e.g. the network is down); it is retried after authMin
// without growing the backoff.
func (b *breaker) authProbeInconclusive(err error) {
	b.mu.Lock()
	b.probing = false
	b.authUntil = b.now().Add(b.authMin)
	b.lastErr, b.lastAt = err, b.now()
	b.mu.Unlock()
}

// noteError records a non-tripping error for statistics.
func (b *breaker) noteError(err error) {
	b.mu.Lock()
	b.socketFailures = 0
	b.lastErr, b.lastAt = err, b.now()
	b.mu.Unlock()
}

func (b *breaker) state() (state string, until time.Time, lastErr error, lastAt time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case b.authErr != nil:
		return StateAuthFail, b.authUntil, b.lastErr, b.lastAt
	case b.now().Before(b.blockedUntil()) || b.connectTrippedLocked() || b.commandFailures >= b.failThreshold:
		state = StateBackoff
	default:
		state = StateOK
	}
	return state, b.blockedUntil(), b.lastErr, b.lastAt
}

func (b *breaker) blockedUntil() time.Time {
	until := b.connectUntil
	if b.rateUntil.After(until) {
		until = b.rateUntil
	}
	if b.commandUntil.After(until) {
		until = b.commandUntil
	}
	return until
}

// signalLocked wakes requests whose last usable provider is recovering.
func (b *breaker) signalLocked() {
	close(b.changed)
	b.changed = make(chan struct{})
}

func (b *breaker) recoveryDelay() (time.Duration, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.authErr != nil || ((b.commandFailures >= b.failThreshold || b.connectFailures >= b.failThreshold) && isTimeoutError(b.lastErr)) {
		return 0, false
	}
	return max(0, b.blockedUntil().Sub(b.now())), true
}

// backoffWait reports whether this breaker currently permits serving (given
// whether the pool holds an already-authenticated idle socket), or the next
// wakeup channel / timer needed to observe recovery.
func (b *breaker) backoffWait(hasIdle bool) (ready, disabled, hasTimer bool, wait time.Duration, ch <-chan struct{}) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.authErr != nil {
		return false, true, false, 0, nil
	}
	now := b.now()
	if now.Before(b.rateUntil) {
		return false, false, true, b.rateUntil.Sub(now), b.changed
	}
	if now.Before(b.commandUntil) {
		return false, false, true, b.commandUntil.Sub(now), b.changed
	}
	if hasIdle {
		return true, false, false, 0, nil
	}
	if now.Before(b.connectUntil) {
		return false, false, true, b.connectUntil.Sub(now), b.changed
	}
	if b.networkProbe != 0 {
		return false, false, false, 0, b.changed
	}
	return true, false, false, 0, nil
}

// waitReady does not claim a probe. The connection admission path still grants
// exactly one half-open probe; peers sleep again until it completes.
func (b *breaker) waitReady(ctx context.Context) error {
	for {
		b.mu.Lock()
		if b.authErr != nil {
			err := b.authErr
			b.mu.Unlock()
			return fmt.Errorf("%w: %v", ErrProviderDisabled, err)
		}
		wait := b.blockedUntil().Sub(b.now())
		ch := b.changed
		b.mu.Unlock()
		if wait <= 0 {
			return nil
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctxErr(ctx)
		case <-ch:
			t.Stop()
		case <-t.C:
			return nil
		}
	}
}

func (b *breaker) connectFailCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.connectFailures
}
