package store

import (
	"context"
	"database/sql"
	"sync"
	"time"
)

const BackupRead = "a backup"

// A long read (the integrity check, a backup's VACUUM INTO) holds one SQLite
// read snapshot for its whole run. While it does, the checkpointer cannot
// copy frames past it and the WAL cannot restart, so a bulk writer running
// beside it grows the WAL without bound and every read searches a larger
// WAL index. Long reads therefore announce themselves: the end of one is an
// event for the WAL's reclaimer (wal_hold.go), so bulk writers held for the
// WAL (WaitWALBudget) start again as soon as it has been truncated.
// Interactive writes never wait here.
// BeginLongRead marks a read that holds one snapshot of the whole database,
// so upgrades and the WAL reclaimer can report what they are waiting for.
// The returned func ends it and wakes the reclaimer.
func BeginLongRead(db *sql.DB, reason string) func() {
	pool := sqlitePoolOf(db)
	if pool == nil || pool.gate == nil {
		return func() {}
	}
	gate := pool.gate
	done := make(chan struct{})
	gate.mu.Lock()
	if gate.walLongReads == nil {
		gate.walLongReads = make(map[chan struct{}]string)
	}
	gate.walLongReads[done] = reason
	gate.mu.Unlock()
	return sync.OnceFunc(func() {
		gate.mu.Lock()
		delete(gate.walLongReads, done)
		if len(gate.walLongReads) == 0 {
			gate.walReadEnded = time.Now()
		}
		close(done)
		gate.mu.Unlock()
		gate.kickReclaim()
	})
}

// LongReadHoldsWAL reports an announced read of the whole database (BeginLongRead), a
// backup's for example, which keeps the write-ahead log for as long as it takes.
func LongReadHoldsWAL(ctx context.Context, db *sql.DB) bool {
	gate := gateOfDB(ctx, db)
	if gate == nil {
		return false
	}
	gate.mu.Lock()
	defer gate.mu.Unlock()
	return len(gate.walLongReads) > 0
}

// longReadLocked returns one of the known readers, preferring a backup.
// The caller holds g.mu.
func (g *writeGate) longReadLocked() (wait chan struct{}, reason string) {
	for done, name := range g.walLongReads {
		wait, reason = done, name
		if reason == BackupRead {
			break
		}
	}
	return wait, reason
}

func (g *writeGate) awaitLongReads(ctx context.Context) error {
	for {
		g.mu.Lock()
		wait, _ := g.longReadLocked()
		g.mu.Unlock()
		if wait == nil {
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wait:
		}
	}
}

// WaitWALBudget is the bulk writers' back-pressure between batches. It
// returns at once within budget or in maintenance. Under the pre-migrate
// snapshot fence only background bulk writers wait for the copy to end.
// Once checkpoints are allowed again the WAL holds
// chunk turns, as the end of a chunk's turn over the budget does
// (wal_hold.go), and the writer waits for that hold to end. The gate's
// reclaimer copies and truncates the WAL after each event that could let it
// (a writer's turn ending, a connection coming back, an announced long read
// ending, the runtime checkpointer's pass), so nothing here polls, and
// nothing gives up after a fixed time: a reader that keeps the WAL for long
// is reported as what it is (SetWALHoldReporter) while the writer keeps
// waiting. Cancelling ctx returns its error. PostgreSQL returns at once.
func WaitWALBudget(ctx context.Context, db *sql.DB) error {
	if db == nil || DialectOf(db) == Postgres {
		return nil
	}
	gate := gateOfDB(ctx, db)
	if SQLiteBackgroundWriter(ctx) && QueryStatsFrom(ctx) == nil {
		if err := gate.waitSnapshotWAL(ctx); err != nil {
			return err
		}
	}
	if gate.holdForBulkWrite() {
		if err := gate.awaitWAL(ctx); err != nil {
			return ctx.Err()
		}
	}
	return nil
}
