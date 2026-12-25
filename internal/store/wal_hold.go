package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
	"weak"
)

// The WAL budget of chunk writers.
//
// SQLite can start its WAL again from the top only once every frame has been
// copied into the database file and no reader still reads from the WAL. When
// background chunks commit one after another there is never such a moment:
// the copy runs behind the next chunk, and a reader that began before the
// copy ended still holds the WAL. A checkpoint that tried after each chunk
// gave up and the next chunk was admitted all the same, so the file grew by
// everything written (689 MB and 1,074 MB against a 64 MiB budget during an
// online upgrade of a 497k-title library, in chunks of at most 0.61 s).
//
// Who is held. Only a writer that asks to be: RunChunkTx runs one chunk of
// a long run of them, and the online work queue runs every step with it (a
// schema backfill, a repair batch, a plugin shelf step). Such a writer stops
// between chunks holding nothing, so it can wait as long as a reader takes.
// A bulk writer that waits between its batches (WaitWALBudget) waits for
// the same hold, and begins one when it finds the WAL over its budget.
// No other writer is ever held, background ones included (RunBackgroundTx,
// WithSQLiteBackgroundWriter, WithBackgroundDB): a notification, an audit
// entry, a short guide batch or a title refresh writes a few rows, and it may hold
// a lock or a slot that a request is waiting for.
//
// How. The release that ends a chunk's turn measures the WAL. Over the
// budget, the gate holds chunk turns: a chunk waits to start, with no
// admission slot, no place in the writer queue and no connection, while
// every other writer and every reader goes on as before. The gate's
// reclaimer copies the WAL (PASSIVE, outside the gate, so it never waits on
// a writer or makes one wait), then takes the writer fence without queueing
// and truncates the WAL (tryReclaimWAL). The release of that fence finds the
// WAL within budget and chunks start again.
//
// When there is no hold. A hold exists only while something in this process
// can end it. Under the pre-migrate snapshot fence nothing checkpoints, so
// checkpoint holds cannot start. Over budget, bulk writers and background
// chunks wait for the copy itself instead.
// While the gate is in maintenance mode the open path writes the WAL back
// itself (CheckpointBulkWrite after an offline chunk, CheckpointFull at the
// end, which fails the open if another checkpoint is running), so no hold
// begins there either, and one that is running ends when maintenance begins.
// Migrations before the server listens are not chunks.
//
// What ends a hold. Nothing here polls and nothing sleeps. The reclaimer
// tries once when the hold begins and again after each event that could have
// removed what stopped it:
//
//   - a writer's release (it held the fence, or added frames to copy)
//   - a connection coming back to the read/write pool, or to a read-only
//     pool of the same file (a reader on an older snapshot has ended)
//   - the end of an announced long read (BeginLongRead)
//   - the snapshot fence coming down, and the pool closing
//
// Its own work is not an event: an attempt that is refused, or fails, waits
// for somebody else. Between attempts it holds no connection.
//
// A reader that ends without any of these (another process, a connection
// opened on the file outside the store's pools) is covered by the runtime
// checkpointer, RunCheckpointer, which every server runs once a second: its
// pass returns a pool connection, which is an event, and truncates a WAL
// over journalSizeLimit itself. That loop is the only clock the hold relies
// on. A process that runs chunks without it (a test, an offline tool) has
// its own readers covered by the events above and no others to wait for.

// errWALHeld is the gate's answer to a chunk while chunk turns are held.
// RunChunkTx is the only caller that can receive it, and never returns it.
var errWALHeld = errors.New("store: the WAL is over its budget")

type sqliteChunkWriterKey struct{}

// RunChunkTx runs one chunk of a long run of background writes, and keeps
// the run within the WAL budget. It is RunBackgroundTx with two differences:
// the chunk does not start while the WAL is over its budget, and the end of
// its writer turn measures the WAL for the next chunk.
//
// The wait holds nothing: no admission slot, no place in the writer queue
// and no connection. It ends when the WAL has been truncated, which a long
// read (the integrity check, a backup) puts off for as long as it runs. So
// call it only between chunks, with no lock held that a request or another
// writer needs, and never for a write that somebody waits on. On PostgreSQL
// and in-memory databases it is RunBackgroundTx.
func RunChunkTx(ctx context.Context, db *sql.DB, write func(*sql.Tx) error) error {
	return runChunkTxOn(ctx, db, db, write)
}

// chunkBeginner begins a chunk's transaction: a pool, or the one connection
// of it that a side file is attached to.
type chunkBeginner interface {
	BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
}

func runChunkTxOn(ctx context.Context, db *sql.DB, on chunkBeginner, write func(*sql.Tx) error) error {
	gate := gateOfDB(ctx, db)
	begin := context.WithValue(WithSQLiteBackgroundWriter(ctx), sqliteChunkWriterKey{}, true)
	for {
		if QueryStatsFrom(ctx) == nil {
			if err := gate.waitSnapshotWAL(ctx); err != nil {
				return err
			}
		}
		if err := gate.awaitWAL(ctx); err != nil {
			return err
		}
		release, err := BackgroundWrite(ctx, db)
		if err != nil {
			return err
		}
		tx, err := on.BeginTx(begin, nil)
		if errors.Is(err, errWALHeld) {
			// The WAL went over its budget after the wait above. Give the
			// slot back before waiting again.
			release()
			continue
		}
		if err != nil {
			release()
			return err
		}
		return func() error {
			defer release()
			defer tx.Rollback()
			changed, committed := gate.watchSchema(ctx, tx)
			if err := write(tx); err != nil {
				return err
			}
			if err := changed(); err != nil {
				return err
			}
			if err := tx.Commit(); err != nil {
				return err
			}
			committed()
			return nil
		}()
	}
}

// waitSnapshotWAL pauses only between bulk turns, before taking a slot or
// connection. A checkpoint cannot end the wait while the copy is fenced.
func (g *writeGate) waitSnapshotWAL(ctx context.Context) error {
	if g == nil {
		return nil
	}
	f := g.snapshot.Load()
	if f == nil {
		return nil
	}
	done := f.copying.Load()
	if done == nil {
		return nil
	}
	if size, err := g.walSize(); err == nil && size <= g.walBudget.Load() {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-*done:
		if g.snapshot.Load() == f {
			// Shutdown stopped the copy before releasing the fence. Stop
			// this batch even if its own worker has yet to be cancelled.
			return context.Canceled
		}
		// Let the usual reclaimer deal with the WAL before more bulk
		// writes can append. The copy could not do this while fenced.
		g.holdForBulkWrite()
		return ctx.Err()
	}
}

// walHold is one stretch of time during which chunk turns are held.
type walHold struct {
	done  chan struct{} // closed when chunk turns resume
	seq   int           // which hold of this gate, to pair its log lines
	began time.Time
	// events is the gate's walEvents when the hold began.
	events int64

	// The fields below are guarded by the gate's mu.
	waiting  int // chunk writers waiting now
	writers  int // the most that waited at once
	attempts int // the reclaimer's attempts
	// settled is walEvents as the last finished attempt began, -1 before
	// the first has finished. While it equals walEvents the reclaimer has
	// tried after everything that has happened, and waits.
	settled int64
	failed  bool // a failed attempt has been logged
	// reported: the hold was reported as kept by a reader
	// (reportStuckHold), so its end is reported too.
	reported, readerAlert bool
	// copied is how far into the WAL the copy came at the last refused attempt,
	// advanced when it last came further. One reader keeps it at the same frame.
	copied   int
	advanced time.Time
	overrun  bool // the hold was logged as kept by commits
}

// walPath is the WAL of the file SQLite opened on this gate, "" until a
// connection has opened it.
func (g *writeGate) walPath() string {
	if g == nil {
		return ""
	}
	if wal := g.walFile.Load(); wal != nil {
		return *wal
	}
	return ""
}

// openedFile records the file a connection of this gate opened, as SQLite
// names it (sqliteMainFile). Every connection does, so the WAL measured is
// always the one SQLite writes.
func (g *writeGate) openedFile(file string) {
	if g == nil || file == "" {
		return
	}
	wal := walFileOf(file)
	if current := g.walFile.Load(); current == nil || *current != wal {
		g.walFile.Store(&wal)
	}
}

// errWALUnnamed is the measure of a gate on which no connection has opened
// the file yet.
var errWALUnnamed = errors.New("store: no connection has opened the database, so its write-ahead log has no name yet")

// walSize is the size of the WAL file (measureWAL): 0 when there is none,
// an error when it is there and cannot be measured. A WAL that cannot be
// measured is over budget: chunk turns stop until it is truncated.
func (g *writeGate) walSize() (int64, error) {
	if g == nil {
		return 0, nil
	}
	wal := g.walPath()
	if wal == "" {
		return 0, errWALUnnamed
	}
	if measure := g.walMeasure.Load(); measure != nil {
		return (*measure)(wal)
	}
	return measureWAL(wal)
}

// truncatedWAL tells the end of the holder's turn that the turn truncated
// the WAL, which is then empty whether or not it can be measured. written is
// what it wrote or synced meanwhile.
func (g *writeGate) truncatedWAL(written int64) {
	g.mu.Lock()
	g.walTruncated = true
	g.walCopied, g.walUnsynced, g.walSinceSync, g.walTailRefusals = 0, 0, 0, 0
	g.walWritten = max(g.walWritten, written)
	if written > 2*maxReclaimTail {
		g.walTailAllow = min(written/2, reclaimTailMost)
	}
	g.mu.Unlock()
}

// reclaimableLocked reports whether this process can truncate the WAL at
// all. Under the pre-migrate snapshot fence nothing checkpoints. In
// maintenance mode the open path checkpoints by itself and its last
// checkpoint must not find another one running.
func (g *writeGate) reclaimableLocked() bool {
	return g.maintRefs == 0 && !g.snapshotFenced()
}

// settleWALLocked applies the WAL size measured at the end of a turn. A
// chunk that left the WAL over its budget begins a hold. Any turn that finds
// it within budget again, or finds that nothing here could truncate it, ends
// one. A WAL that could not be measured (sizeErr) is over its budget: the
// hold that follows ends with a truncate, which leaves it empty. report,
// when not nil, logs the change once mu is released.
func (g *writeGate) settleWALLocked(size int64, sizeErr error, chunk bool) (report func()) {
	over := (sizeErr != nil || size > g.walBudget.Load()) && g.reclaimableLocked()
	switch {
	case over && chunk && g.walHold == nil:
		return g.beginHoldLocked(size, sizeErr)
	case !over && g.walHold != nil:
		return g.endHoldLocked(size, sizeErr)
	}
	return nil
}

// beginHoldLocked holds chunk turns and starts the reclaimer. A chunk that
// already queues for a turn leaves the queue to wait for the WAL instead: it
// gives back its admission slot on the way (RunChunkTx).
func (g *writeGate) beginHoldLocked(size int64, sizeErr error) (report func()) {
	g.walHolds++
	hold := &walHold{done: make(chan struct{}), seq: g.walHolds, began: time.Now(), events: g.walEvents.Load(), settled: -1}
	g.walHold = hold
	g.walHolding.Store(true)
	queued := 0
	for entry := g.background.Front(); entry != nil; {
		next := entry.Next()
		if waiter := entry.Value.(writerWaiter); waiter.held != nil {
			g.background.Remove(entry)
			close(waiter.held)
			queued++
		}
		entry = next
	}
	if !g.reclaiming {
		g.reclaiming = true
		go g.reclaimWAL()
	}
	budget := g.walBudget.Load()
	return func() {
		storeLog().Info("store: the write-ahead log is over its budget; background chunk writers wait until it is truncated",
			"wal", g.walPath(), "hold", hold.seq, "wal_bytes", walLogValue(size, sizeErr), "budget_bytes", budget, "writers", queued)
	}
}

// endHoldLocked lets chunk turns start again.
func (g *writeGate) endHoldLocked(size int64, sizeErr error) (report func()) {
	hold := g.walHold
	g.walHold = nil
	g.walHolding.Store(false)
	close(hold.done)
	writers, attempts := hold.writers, hold.attempts
	if hold.readerAlert {
		g.reportWALHold(WALHoldReport{WAL: g.walPath(), Bytes: size, Since: hold.began, Ended: true})
	}
	events := g.walEvents.Load() - hold.events
	return func() {
		storeLog().Info("store: background chunk writers resumed",
			"wal", g.walPath(), "hold", hold.seq, "wal_bytes", walLogValue(size, sizeErr), "writers", writers, "duration", time.Since(hold.began),
			"attempts", attempts, "events", events)
	}
}

// holdForBulkWrite measures the WAL for a bulk writer between its batches
// (WaitWALBudget). Over the budget, and when this process can truncate it,
// it holds chunk turns as the end of a chunk's turn does; within the
// budget it ends a hold, as any turn's end does. It reports whether chunk
// turns are held, which the writer then waits out (awaitWAL).
func (g *writeGate) holdForBulkWrite() bool {
	if g == nil || g.poolDB() == nil {
		// Without an open pool there is nothing to truncate the WAL with.
		return false
	}
	size, sizeErr := g.walSize()
	g.mu.Lock()
	report := g.settleWALLocked(size, sizeErr, true)
	held := g.walHold != nil
	g.mu.Unlock()
	if report != nil {
		report()
	}
	return held
}

// WALHoldReport tells the server that a reader keeps the WAL from being
// truncated, so background writers wait for it (Ended false), and then
// that they have started again (Ended true). Such a reader is one this
// process cannot name: another program, or a connection opened on the file
// outside the store (announced long reads are not reported).
type WALHoldReport struct {
	WAL   string
	Bytes int64
	Since time.Time
	Ended bool
}

// walHoldReportAfter is how long a hold lasts, its reclaimer refused all the
// while, before it is reported as kept by a reader. A hold usually ends
// within the runtime checkpointer's next pass; the report names what keeps
// one going, and the writers it holds keep waiting either way.
const walHoldReportAfter = 5 * time.Minute

// SetWALHoldReporter sets the function told about db's WAL holds that a
// reader keeps going (WALHoldReport). It runs on the store's goroutines and
// must not block or call back into the store. The returned func removes it.
// PostgreSQL and in-memory databases never report.
func SetWALHoldReporter(ctx context.Context, db *sql.DB, fn func(WALHoldReport)) (remove func()) {
	g := gateOfDB(ctx, db)
	if g == nil || fn == nil {
		return func() {}
	}
	next := &fn
	g.walReporter.Store(next)
	return func() { g.walReporter.CompareAndSwap(next, nil) }
}

func (g *writeGate) reportWALHold(r WALHoldReport) {
	if fn := g.walReporter.Load(); fn != nil {
		(*fn)(r)
	}
}

// reportStuckHold reports hold, once, after an attempt to truncate the WAL
// was refused and the hold has lasted walHoldReportAfter. Announced reads
// are named in the log. Unannounced reads also raise a database problem.
//
// The copy, which came as far as frame copied, stops at a reader's snapshot, but also
// before everything that was committed while it ran. If it comes further from one
// attempt to the next, there is no reader to look for: there are too many commits.
func (g *writeGate) reportStuckHold(hold *walHold, copied int, size int64, sizeErr error) {
	g.mu.Lock()
	if hold.copied > 0 && copied > hold.copied {
		hold.advanced = time.Now()
	}
	hold.copied = copied
	if g.walHold != hold || hold.reported || time.Since(hold.began) < walHoldReportAfter {
		g.mu.Unlock()
		return
	}
	started := hold.began
	_, reader := g.longReadLocked()
	if reader == "" && time.Since(hold.advanced) < reclaimTailWait {
		told := hold.overrun
		hold.overrun = true
		g.mu.Unlock()
		if !told {
			storeLog().Warn("store: commits during every copy keep the write-ahead log from being truncated; background writers keep waiting for it",
				"wal", g.walPath(), "hold", hold.seq, "wal_bytes", walLogValue(size, sizeErr), "since", started)
		}
		return
	}
	hold.reported = true
	if reader == "" {
		reader = "an unannounced reader"
		hold.readerAlert = true
		g.reportWALHold(WALHoldReport{WAL: g.walPath(), Bytes: size, Since: started})
	}
	g.mu.Unlock()
	storeLog().Warn("store: a reader has kept the write-ahead log from being truncated; background writers keep waiting for it",
		"wal", g.walPath(), "hold", hold.seq, "wal_bytes", walLogValue(size, sizeErr), "since", started, "reader", reader)
}

// endHold ends hold outside a writer's turn: the reclaimer found the WAL
// within budget, or found that it cannot truncate it. A hold that has ended
// already, or a later one, is left alone.
func (g *writeGate) endHold(hold *walHold) {
	size, sizeErr := g.walSize()
	g.mu.Lock()
	var report func()
	if g.walHold == hold {
		report = g.endHoldLocked(size, sizeErr)
	}
	g.mu.Unlock()
	if report != nil {
		report()
	}
}

// awaitWAL returns once chunk turns are not held, or with ctx's error. The
// caller holds nothing.
func (g *writeGate) awaitWAL(ctx context.Context) error {
	if g == nil {
		return nil
	}
	for g.walHolding.Load() {
		g.mu.Lock()
		hold := g.walHold
		if hold == nil {
			g.mu.Unlock()
			return nil
		}
		hold.waiting++
		hold.writers = max(hold.writers, hold.waiting)
		g.mu.Unlock()
		var err error
		select {
		case <-hold.done:
		case <-ctx.Done():
			err = writerWaitError(ctx.Err())
		}
		g.mu.Lock()
		hold.waiting--
		g.mu.Unlock()
		if err != nil {
			return err
		}
	}
	return nil
}

// kickReclaim tells the reclaimer that something has happened which may let
// it truncate the WAL. It never blocks, and costs one atomic load while no
// hold is active.
func (g *writeGate) kickReclaim() {
	if g == nil || !g.walHolding.Load() {
		return
	}
	g.walEvents.Add(1)
	select {
	case g.walKick <- struct{}{}:
	default:
	}
}

// reclaimWAL runs while chunk turns are held. It takes a connection for one
// attempt at a time and gives it back without a word to itself, so nothing
// it does counts as an event: after an attempt it waits for somebody else.
func (g *writeGate) reclaimWAL() {
	ctx := context.Background()
	for {
		g.mu.Lock()
		hold := g.walHold
		if hold == nil {
			g.reclaiming = false
			g.mu.Unlock()
			return
		}
		// An event from here on is one this attempt may have missed.
		seen := g.walEvents.Load()
		reclaimable := g.reclaimableLocked()
		if reclaimable {
			hold.attempts++
		}
		g.mu.Unlock()
		if !reclaimable {
			// Nothing here can truncate the WAL now, so nothing waits.
			g.endHold(hold)
			continue
		}
		g.attempted(hold, seen, g.reclaimOnce(ctx, hold))
		// walKick only wakes. walEvents says whether there is a reason to
		// try again, so a word left over from before this attempt began
		// does not run another.
		for waiting := true; waiting && g.walEvents.Load() == seen; {
			select {
			case <-hold.done:
				waiting = false
			case <-g.walKick:
			}
		}
	}
}

// attempted records the end of an attempt that began with seen events, and
// logs the first of a hold's attempts that failed. An attempt that was
// refused (a reader, a writer's turn, another checkpoint) has not failed,
// and neither has one whose database was closed under it.
func (g *writeGate) attempted(hold *walHold, seen int64, err error) {
	g.mu.Lock()
	first := err != nil && !hold.failed && !strings.Contains(err.Error(), "database is closed")
	if first {
		hold.failed = true
	}
	g.mu.Unlock()
	if first {
		storeLog().Warn("store: could not truncate the write-ahead log; background chunk writers keep waiting and the next try follows the next writer or reader",
			"wal", g.walPath(), "hold", hold.seq, "wal_bytes", walLogValue(g.walSize()), "err", err)
	}
	// Last, so that a settled attempt has nothing left to do or to say.
	g.mu.Lock()
	hold.settled = seen
	g.mu.Unlock()
}

// reclaimOnce takes one attempt at a WAL within budget: copy every frame,
// then truncate under the writer fence. A reader on an older snapshot, a
// writer's turn or another checkpoint stops it without waiting.
func (g *writeGate) reclaimOnce(ctx context.Context, hold *walHold) error {
	size, sizeErr := g.walSize()
	if sizeErr == nil && size <= g.walBudget.Load() {
		// Truncated by someone else (the runtime checkpointer, another
		// process), or the file is gone. A WAL that cannot be measured
		// is truncated below, which tells the end of the fence's turn
		// that it is empty.
		g.endHold(hold)
		return nil
	}
	db := g.poolDB()
	if db == nil {
		// No pool is open on the file: there is no writer here to hold,
		// and the reclaimer has no connection to keep.
		g.endHold(hold)
		return nil
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	// This connection goes back to the pool without a word to the
	// reclaimer: its own work is not a reader ending.
	if err := conn.Raw(func(dc any) error {
		if c, ok := dc.(*stmtConn); ok {
			c.quiet = true
		}
		return nil
	}); err != nil {
		return err
	}
	var pageSize int64
	if err := conn.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&pageSize); err != nil {
		return err
	}
	frameBytes := pageSize + walFrameHeaderBytes
	held, over := context.WithCancel(ctx) // ends with the hold
	defer over()
	go func() {
		select {
		case <-hold.done:
			over()
		case <-held.Done():
		}
	}()
	// A large copy lets commits in, which the next one copies, and that one is short.
	// They follow each other at once: a quiet moment may be over soon.
	for round := 1; ; round++ {
		busy, frames, copied, err := walCheckpoint(ctx, conn, "PASSIVE")
		if err != nil {
			return err
		}
		if busy == 0 && frames <= 0 {
			// The WAL has no active frames, and the file still has the space of an
			// earlier use. Cut it, or it is over the budget again at the next look.
			_, _, err := tryReclaimWAL(ctx, conn, frameBytes, 0, nil)
			g.endHold(hold)
			return err
		}
		if busy != 0 {
			return nil
		}
		wait := g.readerWait(copied < frames)
		if copied < frames && wait == 0 {
			g.reportStuckHold(hold, copied, size, sizeErr)
			return nil
		}
		synced := g.syncCopied()
		// The fence's release measures the truncated WAL and ends the hold.
		var line context.Context
		if copied == frames {
			line = held
		}
		done, blocked, err := tryReclaimWAL(ctx, conn, frameBytes, wait, line)
		if blocked {
			if copied == frames {
				g.readerRefused()
			}
			g.reportStuckHold(hold, copied, size, sizeErr)
		}
		if done || blocked || err != nil || !synced || round == reclaimRounds {
			return err
		}
	}
}

// reclaimRounds is how often one attempt copies and syncs before it waits for the next
// event. Each round has only what came during the last one.
const reclaimRounds = 8

// poolDB is an open read/write pool on the gate's file.
func (g *writeGate) poolDB() *sql.DB {
	var found *sql.DB
	sqlitePools.Range(func(key, value any) bool {
		if p := value.(*sqliteConns); p.gate == g && !p.isClosed() {
			found = key.(weak.Pointer[sql.DB]).Value()
		}
		return found == nil
	})
	return found
}
