package playback

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/braedonsaunders/ether/internal/core"
)

// startupLead is the copy a Play has chosen. Once its time alone is over it goes
// on for as long as it arrives, and the next copies are tried beside it.
type startupLead struct {
	alone       context.Context // ends its time alone earlier, may be nil
	once        sync.Once
	slow        chan struct{}
	interrupted atomic.Bool
}

type startupLeadKey struct{}

// watch acts when the lead's time alone is over: at its limit, or when alone
// ends. A copy that does not arrive ends there.
func (l *startupLead) watch(a *startupAttempt, attempt context.Context, cancel context.CancelCauseFunc, limit context.Context) (stop func()) {
	over := func(cause error, wait bool) {
		if attempt.Err() != nil {
			return
		}
		if wait && a.arriving() {
			l.once.Do(func() { close(l.slow) })
			return
		}
		cancel(cause)
	}
	stops := []func() bool{context.AfterFunc(limit, func() { over(context.Cause(limit), true) })}
	if l.alone != nil {
		stops = append(stops, context.AfterFunc(l.alone, func() {
			// Canceled: the next copy is open already.
			timeout := errors.Is(l.alone.Err(), context.DeadlineExceeded)
			if !timeout || !a.arriving() {
				l.interrupted.Store(attempt.Err() == nil)
			}
			over(l.alone.Err(), timeout)
		}))
	}
	return func() {
		for _, stop := range stops {
			stop()
		}
	}
}

// openLead opens the chosen copy. beside opens the next ones and may be nil. out
// is what beside found, when the lead has not become the copy that plays.
func (m *Manager) openLead(ctx context.Context, s *session, res *core.Resolution, fallback func(int64) core.MediaInfo, cached *probeCache,
	alone context.Context, beside func(context.Context) initialRaceOutcome) (g *generation, out *initialRaceOutcome, interrupted bool, err error) {
	lead := &startupLead{alone: alone, slow: make(chan struct{})}
	leadCtx, cancelLead := context.WithCancel(context.WithValue(ctx, startupLeadKey{}, lead))
	defer cancelLead()
	type result struct {
		g   *generation
		err error
	}
	open := func() (r result) {
		r.g, r.err = m.openInitialGeneration(leadCtx, s, res, fallback, cached)
		if interrupted = lead.interrupted.Load(); interrupted && r.err != nil {
			r.err = fmt.Errorf("%w: %w", context.DeadlineExceeded, r.err)
		}
		return r
	}
	if beside == nil {
		r := open()
		return r.g, nil, interrupted, r.err
	}
	opened := make(chan result, 1)
	go func() { opened <- open() }()
	select {
	case r := <-opened:
		return r.g, nil, interrupted, r.err
	case <-lead.slow:
	}
	m.log.InfoContext(ctx, "the chosen copy arrives slowly; trying the next beside it", "session", s.id, "release", res.Release.ID)
	besideCtx, cancelBeside := context.WithCancel(ctx)
	defer cancelBeside()
	raced := make(chan initialRaceOutcome, 1)
	go func() { raced <- beside(besideCtx) }()
	var r result
	var race initialRaceOutcome
	select {
	case r = <-opened:
		if r.err == nil {
			cancelBeside()
		}
		race = <-raced
	case race = <-raced:
		if race.g != nil {
			cancelLead()
		}
		r = <-opened
	}
	if r.err == nil && race.g != nil {
		// Both are open: the one chosen first plays.
		m.dropGeneration(race.g)
		race.g = nil
	}
	if r.err == nil {
		m.dropRace(&race)
		return r.g, nil, interrupted, nil
	}
	if race.g != nil {
		r.err = errStartupArriving
	}
	return nil, &race, interrupted, r.err
}

// dropRace closes what a race has open that nobody takes.
func (m *Manager) dropRace(out *initialRaceOutcome) {
	if out == nil {
		return
	}
	if out.g != nil {
		m.dropGeneration(out.g)
	}
	if out.fallbackGen != nil {
		m.dropGeneration(out.fallbackGen)
	}
	out.g, out.fallbackGen = nil, nil
}
