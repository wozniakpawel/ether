package transcode

import (
	"context"
	"sync"
	"time"
)

// Background analysis shares resources across all managers on the node.
// Viewer encoder reservations preempt it regardless of format or device.
var vaapiCalibration calibrationGate

// WaitForIdleAnalysis reserves the node's shared analysis slot. The returned
// context is canceled when a viewer reserves an encoder. Call finish after
// all analysis subprocesses have exited. It reports whether work was preempted
// or canceled (false). A canceled caller gets no reservation.
func WaitForIdleAnalysis(ctx context.Context) (run context.Context, finish func() bool) {
	return vaapiCalibration.waitIdle(ctx)
}

type (
	quietUntilKey    struct{}
	yieldsKey        struct{}
	besideViewersKey struct{}
)

// Checks for a server with no confirmed graphics card wait this long for a
// moment without viewers. Then they run beside them: someone may always be
// watching, and until then everything is converted on the processor.
const quietPatience = time.Minute

// waitQuietUntil limits the wait for a quiet moment in ctx.
func waitQuietUntil(ctx context.Context, until time.Time) context.Context {
	return context.WithValue(ctx, quietUntilKey{}, until)
}

// yieldToStarts lets a film or channel that starts end ctx's turn even beside
// viewers, for work that fills the graphics card.
func yieldToStarts(ctx context.Context) context.Context {
	return context.WithValue(ctx, yieldsKey{}, true)
}

// quietOverdue reports how long ctx may still wait for a quiet moment.
func quietOverdue(ctx context.Context) (left time.Duration, limited bool) {
	until, limited := ctx.Value(quietUntilKey{}).(time.Time)
	return time.Until(until), limited
}

// besideViewers marks checks that no longer wait for viewers. They run one at
// a time with pauses, at low priority, and get more time for an answer.
func besideViewers(ctx context.Context) bool { return ctx.Value(besideViewersKey{}) != nil }

const besideViewersPause = 250 * time.Millisecond

func hardwareTestLimit(ctx context.Context, limit time.Duration) time.Duration {
	if besideViewers(ctx) {
		return 4 * limit
	}
	return limit
}

type calibrationGate struct {
	mu           sync.Mutex
	changed      chan struct{}
	active       int
	cancel       context.CancelFunc
	drained      chan struct{}
	waitForDrain bool
}

func (g *calibrationGate) notifyLocked() {
	if g.changed != nil {
		close(g.changed)
		g.changed = nil
	}
}

func (g *calibrationGate) beginEncode() func() {
	g.mu.Lock()
	g.active++
	drained := g.drained
	waitForDrain := g.waitForDrain
	if g.cancel != nil {
		g.cancel()
	}
	g.mu.Unlock()
	// Existing exclusive analysis can require the subprocess to finish
	// draining. Capability checks always let the viewer go first.
	if drained != nil && waitForDrain {
		<-drained
	}
	return func() {
		g.mu.Lock()
		g.active--
		g.notifyLocked()
		g.mu.Unlock()
	}
}

func (g *calibrationGate) waitIdle(ctx context.Context) (context.Context, func() bool) {
	return g.waitIdleFor(ctx, true)
}

// A playback admission cancels capability checks immediately and can start
// its own work while the canceled child is being reaped. Such a check cannot
// publish a measurement after preemption. A ctx whose wait is over gets its
// turn beside the viewers instead, and an admission cancels that only if it yields.
func (g *calibrationGate) waitIdleFor(ctx context.Context, waitForDrain bool) (context.Context, func() bool) {
	g.mu.Lock()
	for ctx.Err() == nil {
		left, limited := quietOverdue(ctx)
		overdue := limited && left <= 0
		if (g.active == 0 || overdue) && g.drained == nil {
			run, cancel := context.WithCancel(ctx)
			g.cancel, g.drained = cancel, make(chan struct{})
			if overdue {
				run = context.WithValue(run, besideViewersKey{}, true)
				if ctx.Value(yieldsKey{}) == nil {
					g.cancel = nil
				}
			}
			g.waitForDrain = waitForDrain
			g.mu.Unlock()
			return run, func() bool {
				g.mu.Lock()
				completed := run.Err() == nil
				cancel()
				close(g.drained)
				g.cancel, g.drained = nil, nil
				g.notifyLocked()
				g.mu.Unlock()
				return completed
			}
		}
		if g.changed == nil {
			g.changed = make(chan struct{})
		}
		changed := g.changed
		g.mu.Unlock()
		var patience <-chan time.Time
		if limited && !overdue {
			patience = time.After(left)
		}
		select {
		case <-ctx.Done():
		case <-changed:
		case <-patience:
		}
		g.mu.Lock()
	}
	g.mu.Unlock()
	return nil, nil
}
