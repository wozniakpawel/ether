package frontend

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type homeBuildKey struct{}

// WithHomeResponseBudget marks routes with a separate HTTP response budget.
func WithHomeResponseBudget(ctx context.Context, budget time.Duration) context.Context {
	return context.WithValue(ctx, homeBuildKey{}, time.Now().Add(budget))
}

func HasHomeResponseBudget(ctx context.Context) bool {
	_, enabled := ctx.Value(homeBuildKey{}).(time.Time)
	return enabled
}

// HomeResponseCutoff leaves room for the protocol handler to write its partial.
func HomeResponseCutoff(ctx context.Context) (<-chan time.Time, func()) {
	deadline, ok := ctx.Deadline()
	if response, marked := ctx.Value(homeBuildKey{}).(time.Time); marked && (!ok || response.Before(deadline)) {
		deadline, ok = response, true
	}
	if !ok {
		return nil, func() {}
	}
	timer := time.NewTimer(time.Until(deadline) - 100*time.Millisecond)
	return timer.C, func() { timer.Stop() }
}

var errHomeBuildCeiling = errors.New("home build safety limit reached")

type homeBuildStageKey struct{}

type homeTurnKey struct{}

// WithHomeTurn marks the work of a build that has no place yet.
func WithHomeTurn(ctx context.Context, turn *HomeTurn) context.Context {
	return context.WithValue(ctx, homeTurnKey{}, turn)
}

// StartHomeBuild bounds how many builds run across protocols, people apart from
// refreshes (HomeTurn). The ceiling starts after admission, and the place follows
// actual build exit.
func StartHomeBuild(ctx context.Context, turn *HomeTurn, warn func(string)) (context.Context, func(), bool) {
	if !homeTurns.enter(ctx, turn) {
		return ctx, func() {}, false
	}
	ctx, cancel := context.WithTimeoutCause(ctx, 5*time.Minute, errHomeBuildCeiling)
	stage := &atomic.Pointer[string]{}
	initial := "preparing home"
	stage.Store(&initial)
	stopWarning := context.AfterFunc(ctx, func() {
		if context.Cause(ctx) == errHomeBuildCeiling {
			warn(*stage.Load())
		}
	})
	return context.WithValue(WithHomeTurn(ctx, turn), homeBuildStageKey{}, stage), func() {
		if context.Cause(ctx) != errHomeBuildCeiling {
			stopWarning()
		}
		cancel()
		homeTurns.leave(turn)
	}, true
}

// WaitForHomeBuild runs wait, which waits for the build of another turn. A
// build in ctx hands its place over meanwhile: pages that all held one would
// otherwise keep the builds they wait for from starting. The other build is
// then as urgent as the one that waits; without a build in ctx a person waits.
func WaitForHomeBuild(ctx context.Context, other *HomeTurn, wait func()) {
	turn, ok := ctx.Value(homeTurnKey{}).(*HomeTurn)
	if !ok {
		left := other.Awaited()
		wait()
		left(ctx)
		return
	}
	turn.waitsFor(other)
	// A second wait in the same build finds its place handed over already.
	if FullHomeBuild(ctx) && homeTurns.leave(turn) {
		// The caller gives the place back when it ends, so it has to have one.
		defer homeTurns.enter(context.WithoutCancel(ctx), turn)
	}
	wait()
}

func SetHomeBuildStage(ctx context.Context, row string) {
	if stage, ok := ctx.Value(homeBuildStageKey{}).(*atomic.Pointer[string]); ok {
		stage.Store(&row)
	}
}

func FullHomeBuild(ctx context.Context) bool {
	return ctx.Value(homeBuildStageKey{}) != nil
}

// HomeWork observes the unfinished inputs of a page.
type HomeWork struct{ pending, later atomic.Int32 }

func (w *HomeWork) Observe(ctx context.Context) context.Context {
	return core.WithHomeWorkLater(WithFullHomeWorkPending(ctx, func() { w.pending.Add(1) }), func() { w.later.Add(1) })
}

// Pending reports whether anything is unfinished.
func (w *HomeWork) Pending() bool { return w.pending.Load() > 0 }

// Awaited reports whether some of it may be done while the page is waited for.
func (w *HomeWork) Awaited() bool { return w.pending.Load() > w.later.Load() }

// Report passes on to ctx what was observed.
func (w *HomeWork) Report(ctx context.Context) {
	switch {
	case w.Awaited():
		ReportHomeWorkPending(ctx)
	case w.Pending():
		core.ReportHomeWorkLater(ctx)
	}
}

// WithFullHomeWorkPending observes unfinished inputs without selecting the
// foreground's ready-only personalization path.
func WithFullHomeWorkPending(ctx context.Context, pending func()) context.Context {
	return core.WithHomePageWorkPending(ctx, pending)
}
