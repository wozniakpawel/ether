package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Giving way to a save.
//
// SQLite has one writer. How long a write of the catalogue holds it depends on
// the disk: a few titles whose index pages are not cached took 49 s on a slow
// one, and a sign-in that waited behind them failed after ten. No number of rows
// is right for every disk, so such a write is measured by time instead. Once it
// has held on for its patience and somebody's save waits, it is rolled back, the
// save goes first, and it runs again. The pages it has read are cached by then
// and each run has twice the patience of the last, so it gets further every time.
//
// It keeps its rank in the queue: a page may be waiting for this very title. Two
// writes that both give way do not interrupt each other.
const (
	writerPatience     = 250 * time.Millisecond
	writerPatienceMost = 2 * time.Second
	// writerGiveWays keeps a write from starting over for ever on a server
	// where somebody always saves. The last run ends however long it takes.
	writerGiveWays = 30
	// writerGiveWayLog is how often the log says that writes give way.
	writerGiveWayLog = time.Minute
)

var errGaveWay = errors.New("gave way to a waiting save")

type givingTurnKey struct{}

// givingTurn is one run of a write that gives way. The gate holds it while the
// run has the writer; timer is guarded by the gate's mu.
type givingTurn struct {
	patience time.Duration
	cancel   context.CancelCauseFunc
	timer    *time.Timer
}

func givesWay(ctx context.Context) bool { return ctx.Value(givingTurnKey{}) != nil }

// GiveWayToSaves runs write, one transaction of the catalogue on db, so that
// nobody who saves something waits long behind it. write runs again from the
// beginning after it gave way, so it must not keep what a run rolled back did.
// On PostgreSQL, where writers do not queue behind each other, it runs once.
func GiveWayToSaves(ctx context.Context, db *sql.DB, write func(context.Context) error) error {
	if givesWay(ctx) || gateOfDB(ctx, db) == nil {
		return write(ctx)
	}
	patience := writerPatience
	for range writerGiveWays {
		run, cancel := context.WithCancelCause(ctx)
		err := write(context.WithValue(run, givingTurnKey{}, &givingTurn{patience: patience, cancel: cancel}))
		gaveWay := errors.Is(context.Cause(run), errGaveWay)
		cancel(nil)
		if err == nil || !gaveWay || ctx.Err() != nil {
			return err
		}
		patience = min(2*patience, writerPatienceMost)
	}
	return write(ctx)
}

// beginGivingTurn notes that the turn just taken gives way.
func (g *writeGate) beginGivingTurn(ctx context.Context) {
	turn, _ := ctx.Value(givingTurnKey{}).(*givingTurn)
	if turn == nil {
		return
	}
	g.mu.Lock()
	g.giving = turn
	g.watchGivingTurnLocked()
	g.mu.Unlock()
}

// saveWaitsLocked reports a queued writer that is a save: neither background
// work nor a write that gives way itself.
func (g *writeGate) saveWaitsLocked() bool {
	for e := g.foreground.Front(); e != nil; e = e.Next() {
		if !e.Value.(writerWaiter).givesWay {
			return true
		}
	}
	return false
}

// watchGivingTurnLocked ends the turn, if it gives way, once its patience is
// over and a save waits. It runs when either begins.
func (g *writeGate) watchGivingTurnLocked() {
	turn := g.giving
	if turn == nil || turn.timer != nil || !g.saveWaitsLocked() {
		return
	}
	turn.timer = time.AfterFunc(max(0, turn.patience-time.Since(g.started)), func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		turn.timer = nil
		if g.giving != turn || !g.saveWaitsLocked() {
			return
		}
		turn.cancel(errGaveWay)
		g.gaveWay++
		if now := time.Now(); now.Sub(g.gaveWayLogged) >= writerGiveWayLog {
			storeLog().Info("sqlite: catalogue writes give way to saves", "holder", g.holder, "held", now.Sub(g.started), "times", g.gaveWay)
			g.gaveWay, g.gaveWayLogged = 0, now
		}
	})
}

func (g *writeGate) endGivingTurnLocked() {
	if turn := g.giving; turn != nil {
		if turn.timer != nil {
			turn.timer.Stop()
			turn.timer = nil
		}
		g.giving = nil
	}
}
