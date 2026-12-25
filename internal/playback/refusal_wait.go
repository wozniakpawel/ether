package playback

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
)

// A server that asks Ether to come back at a named time still has the film.
// Another copy is looked for at once, but when there is none the film goes on
// from the player's buffer and the read is made again after that time. An
// encoder's input gives up after 30 seconds of silence, so the wait is
// shorter.
const (
	maxRefusalWait  = core.PlayerRefusalWait
	maxRefusalTries = 3
)

// refusalWait bounds the waits of one response. Bytes that arrive start it
// anew.
type refusalWait struct {
	waited time.Duration
	tries  int
}

func (w *refusalWait) progress() { *w = refusalWait{} }

// allows returns how long to wait before the source may be read again.
func (w *refusalWait) allows(now time.Time, err error) (time.Duration, bool) {
	until := core.SourceRetryAt(err)
	if until.IsZero() || !errors.Is(err, debrid.ErrRateLimited) || errors.Is(err, debrid.ErrProviderMediaRefused) || permanentSourceFailure(err) {
		return 0, false
	}
	wait := max(0, until.Sub(now))
	if w.tries >= maxRefusalTries || w.waited+wait > maxRefusalWait {
		return 0, false
	}
	return wait, true
}

// outlast waits until g may be read again. It returns false when the viewer
// has left or another copy has taken over.
func (m *Manager) outlast(ctx context.Context, s *session, g *generation, w *refusalWait, wait time.Duration) bool {
	defer core.SourceWaits(ctx)()
	w.waited += wait
	w.tries++
	timer := time.NewTimer(wait)
	defer timer.Stop()
	var stopped, retired <-chan struct{}
	if s.stopCtx != nil {
		stopped = s.stopCtx.Done()
	}
	if g.ctx != nil {
		retired = g.ctx.Done()
	}
	select {
	case <-timer.C:
	case <-ctx.Done():
		return false
	case <-stopped:
		return false
	case <-retired:
		return false
	}
	// The search for another copy may take longer than the wait.
	for g.backgroundFailover.Load() {
		if err := sleepWithin(ctx, retired, 50*time.Millisecond); err != nil {
			return false
		}
	}
	if s.isClosed() || s.current() != g || ctx.Err() != nil {
		return false
	}
	g.mu.Lock()
	if errors.Is(g.readFailure, debrid.ErrRateLimited) {
		g.readFailure = nil // it is over; the next failure speaks for itself
	}
	g.mu.Unlock()
	return true
}

func sleepWithin(ctx context.Context, retired <-chan struct{}, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-retired:
		return errRetired
	}
}

// noteRefusalWait tells the owner why the film is quiet.
func (m *Manager) noteRefusalWait(s *session, g *generation, err error, wait time.Duration) {
	m.log.Info("no other copy; waiting for the source", "session", s.id, "release", g.releaseID(), "wait_ms", wait.Milliseconds(), "err", err)
}

// copyEncoderInput is copyFrom for an encoder. A refusal with a near end does
// not end the response: the search for another copy runs beside it, and
// without one the encoder gets its next bytes after the wait.
func (m *Manager) copyEncoderInput(ctx context.Context, w writerTo, g *generation, start, length int64) (written int64, rerr, werr error) {
	s := g.sess
	var refusals refusalWait
	for {
		n, rerr, werr := w(ctx, g, start+written, length-written)
		written += n
		if n > 0 {
			refusals.progress()
		}
		if rerr == nil || werr != nil || ctx.Err() != nil {
			return written, rerr, werr
		}
		wait, ok := refusals.allows(m.now(), rerr)
		if !ok || !s.isRegistered() || s.caps.BroadcastBitrateKbps > 0 {
			m.noteEncoderReadFailure(ctx, g, start+written, rerr)
			return written, rerr, nil
		}
		g.noteReadFailure(rerr)
		m.noteRefusalWait(s, g, rerr, wait)
		m.backgroundFailover(s, g, g.timeMapSnapshot().TimeAt(start+written))
		if !m.outlast(ctx, s, g, &refusals, wait) {
			return written, rerr, nil
		}
	}
}

// writerTo copies length bytes of g's source from off.
type writerTo func(ctx context.Context, g *generation, off, length int64) (written int64, rerr, werr error)
