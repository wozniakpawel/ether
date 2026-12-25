package sessions

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/subtitles"
)

const (
	earlyStartupPending int32 = iota
	earlyStartupOpened
	earlyStartupAborted
)

// earlyStartupSubtitle is the startup subtitle worker begun right after Open,
// beside StartStream. Its lookup (and download) runs at once; it publishes
// nothing until the wait point after StartStream opens its gate, so the
// stream start never sees a sidecar it would not have seen before.
type earlyStartupSubtitle struct {
	sessionID string
	revision  string
	playID    string
	identity  *int
	viewer    int64
	protocol  frontend.Protocol
	started   time.Time
	requested time.Time
	deadline  time.Time
	searching atomic.Pointer[time.Time] // when its search began, if there is one

	// Set under b.mu when the worker is admitted, before it runs.
	session *brokerSession
	epoch   uint64
	cancel  context.CancelFunc

	result chan struct{}
	gate   chan struct{}
	state  atomic.Int32
	parked atomic.Bool // the worker waits at the gate with what it has found

	logOnce    sync.Once
	stopMu     sync.Mutex
	stopOrphan func() bool
}

// StartPreferredSubtitle begins the startup subtitle worker before the
// session's format is known. The play request must reach
// PreferredSubtitleAtStart (or Stop the session); if ctx ends first, the
// early worker is abandoned without publishing anything.
func (b *Broker) StartPreferredSubtitle(ctx context.Context, a frontend.SessionAccess, id, revision string, requested time.Time) bool {
	if ctx.Err() != nil || a.Viewer == nil || a.Device.ID == "" || revision == "" || b.deps.OpenSubtitle == nil {
		return false
	}
	b.mu.Lock()
	live := b.sessions[id]
	var s brokerSession
	// The same session checks as the wait point, except the format that
	// StartStream has not set yet. The wait point rechecks all of them.
	if live != nil && !live.live && !live.queued && live.listsSubtitlesAtStart() && (live.startupEarly == nil || live.startupEarly.state.Load() != earlyStartupPending) &&
		live.public.ViewerID == a.Viewer.ID && live.public.Device.ID == a.Device.ID && live.public.Protocol == a.Protocol {
		s = *live
	}
	b.mu.Unlock()
	if s.autoSubtitleIdentity == nil {
		return false
	}
	early := &earlyStartupSubtitle{
		sessionID: id, revision: revision, playID: s.playID, identity: s.autoSubtitleIdentity,
		viewer: a.Viewer.ID, protocol: a.Protocol, started: time.Now(), requested: requested,
		result: make(chan struct{}, 1), gate: make(chan struct{}),
	}
	if opened := frontend.StartupSourceOpenedAt(ctx); !requested.IsZero() && !opened.IsZero() {
		early.deadline = frontend.StartupTrackDeadline(requested, opened)
	}
	if !b.startSubtitleWork(&s, a, revision, early.result, early) {
		return false
	}
	stop := context.AfterFunc(ctx, func() { b.abortEarlyStartup(early) })
	early.stopMu.Lock()
	if early.state.Load() != earlyStartupPending {
		early.stopMu.Unlock()
		stop()
	} else {
		early.stopOrphan = stop
		early.stopMu.Unlock()
	}
	if b.deps.Logger != nil {
		sinceRequest := int64(-1)
		if !requested.IsZero() {
			sinceRequest = early.started.Sub(requested).Milliseconds()
		}
		b.deps.Logger.Info("startup subtitle early start", "viewer", a.Viewer.ID, "protocol", a.Protocol, "since_request_ms", sinceRequest)
	}
	return true
}

// awaitGate holds the worker until the wait point opens the gate: with a found
// track, or with something that may still come while the stream starts.
// A parked worker does no I/O, so it gives its worker slot back meanwhile:
// other sessions' workers start as they did before early starts existed.
func (e *earlyStartupSubtitle) awaitGate(b *Broker, outcome string) func(context.Context) error {
	return func(ctx context.Context) error {
		e.parked.Store(true)
		e.finished(b, outcome)
		select {
		case <-e.gate:
			return nil
		default:
		}
		b.mu.Lock()
		b.autoSubtitleRunning--
		b.mu.Unlock()
		defer func() {
			b.mu.Lock()
			b.autoSubtitleRunning++
			b.mu.Unlock()
		}()
		select {
		case <-e.gate:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// searchDeadline gives a search that began late its time. A worker that still
// reads whether this viewer wants a subtitle at all gets none.
func (e *earlyStartupSubtitle) searchDeadline(deadline time.Time) time.Time {
	if e == nil || deadline.IsZero() {
		return deadline
	}
	if began := e.searching.Load(); began != nil {
		return subtitles.StartupSearchDeadline(deadline, e.requested, *began)
	}
	return deadline
}

func (e *earlyStartupSubtitle) finished(b *Broker, outcome string) {
	e.logOnce.Do(func() {
		if b.deps.Logger != nil {
			b.deps.Logger.Info("startup subtitle early work finished", "viewer", e.viewer, "protocol", e.protocol, "duration_ms", time.Since(e.started).Milliseconds(), "outcome", outcome)
		}
	})
}

func (e *earlyStartupSubtitle) stopWatching() {
	e.stopMu.Lock()
	stop := e.stopOrphan
	e.stopOrphan = nil
	e.stopMu.Unlock()
	if stop != nil {
		stop()
	}
}

// abortEarlyStartup cancels an early worker whose gate was never opened. It
// publishes nothing; a worker past the gate is left alone. The record stays
// on the session so a later wait point still waits for the worker to leave
// before it starts a fresh one.
func (b *Broker) abortEarlyStartup(e *earlyStartupSubtitle) bool {
	if e == nil || !e.state.CompareAndSwap(earlyStartupPending, earlyStartupAborted) {
		return false
	}
	e.cancel()
	e.stopWatching()
	return true
}

// abandonEarlyStartup aborts an early worker that no wait point claimed.
// Playing telemetry means the play response has already left.
func (b *Broker) abandonEarlyStartup(id string) {
	b.mu.Lock()
	var early *earlyStartupSubtitle
	if live := b.sessions[id]; live != nil {
		early = live.startupEarly
	}
	b.mu.Unlock()
	b.abortEarlyStartup(early)
}

// takeEarlyStartup detaches the session's early worker for the wait point.
func (b *Broker) takeEarlyStartup(id string) *earlyStartupSubtitle {
	b.mu.Lock()
	defer b.mu.Unlock()
	live := b.sessions[id]
	if live == nil {
		return nil
	}
	early := live.startupEarly
	live.startupEarly = nil
	return early
}

// openEarlyStartup lets the early worker publish, with the startup state the
// late worker would have set when it started here.
func (b *Broker) openEarlyStartup(e *earlyStartupSubtitle, s *brokerSession, revision string) bool {
	if e.revision != revision || e.identity != s.autoSubtitleIdentity || e.playID != s.playID {
		return false
	}
	epoch := b.subtitleSourceEpoch(s.playID)
	b.mu.Lock()
	defer b.mu.Unlock()
	live := b.sessions[e.sessionID]
	if live == nil || live != e.session || epoch == 0 || e.epoch != epoch || live.autoSubtitleIdentity != e.identity || live.playID != e.playID || !live.listsSubtitlesAtStart() ||
		!e.state.CompareAndSwap(earlyStartupPending, earlyStartupOpened) {
		return false
	}
	live.subtitleStartEpoch = epoch
	live.startupSubtitle, live.startupMissed = nil, false
	close(e.gate)
	return true
}

func (b *Broker) logStartupWait(a frontend.SessionAccess, started time.Time, early bool, outcome string) {
	if b.deps.Logger != nil {
		b.deps.Logger.Info("startup subtitle wait", "viewer", a.Viewer.ID, "protocol", a.Protocol, "wait_ms", time.Since(started).Milliseconds(), "early", early, "outcome", outcome)
	}
}

func startupWaitOutcome(ok bool) string {
	if ok {
		return "track"
	}
	return "none"
}

var _ frontend.StartupSubtitleStarter = (*Broker)(nil)
