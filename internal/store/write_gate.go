package store

import (
	"bytes"
	"container/list"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	"github.com/braedonsaunders/ether/internal/debuggate"
)

// SQLite has one writer. Left to SQLite, connections that want to write at
// the same moment poll the lock with growing sleeps (up to 100 ms each), so
// a waiter can sleep well past the moment the lock came free, and a burst of
// writers starves whoever arrived first. writeGate makes this process's
// writers to one database file take turns in Go instead: a writer waits
// on a channel and runs as soon as the previous one finishes. Reads never
// wait on it. Another process writing the same file is still handled by
// SQLite's busy_timeout.
//
// A writer takes its turn before it takes a connection from the read/write
// pool (see sqliteConns), so the writers queued here hold no connection.
// The exception is a caller that pinned a connection (sql.Conn) and has
// already run something on it: its connection-local state has to stay with
// the write, so it waits with that one connection.
type writeGate struct {
	// path is the database file the gate belongs to.
	path string
	slot chan struct{}
	// clients counts requests waiting for a page of this database, and
	// longRead is the turn of Ether's own long reads (LongRead).
	clients  atomic.Pointer[CatalogueReadGate]
	longRead chan struct{}
	// The slot stays reserved during handoff. Waiters of the same
	// priority run in arrival order.
	foreground, background list.List
	foregroundSequence     uint64
	foregroundThrough      uint64
	// bg is the admission slots for background chunk writers (see
	// BackgroundWrite). Nil on a gate built without them: no limit.
	bg chan struct{}
	// pausedUntil, while a maintenance rewrite holds the gate (pause),
	// is how long a writer waits for it instead of writeGateWait.
	pausedUntil     time.Time
	pauseForeground func()
	// limit, when set, stands in for writeGateWait (LimitWriterWait).
	limit time.Duration
	// maintRefs counts maintenance holds (MaintenanceHold, migration):
	// startup work that writes through the gate itself in many steps.
	// While any hold is active, other writers queue until maintUntil
	// instead of failing at writeGateWait. Unlike pausedUntil it is not
	// cleared by a holder's release, only when the last hold ends.
	maintRefs          int
	maintUntil         time.Time
	mu                 sync.Mutex
	holder             string
	started            time.Time
	watchdog           *time.Timer
	ioErrors           int64
	lastIOError        *sqliteIOError
	nextUpgradeScratch time.Time
	// online is the upgrade work this database file's last open left for
	// after the server listens; nil when there is none (see online_upgrade.go).
	online atomic.Pointer[onlineUpgrade]
	// snapshot is the copy of the database from before an online upgrade
	// while it is still being written (see premigrate_online.go).
	snapshot atomic.Pointer[fencedSnapshot]
	// work counts the pages each statement reads while a test accounts for
	// the work an open does (see sqlite_work.go).
	work atomic.Pointer[sqliteWork]
	// orphans is the pool whose online work drains commit work that a
	// connection without it left queued (see serveOrphans).
	orphans atomic.Pointer[weak.Pointer[sql.DB]]
	// capture is an online move's change capture while it is on: every
	// connection installs it before it writes (online_move_capture.go).
	// captureLost says why the last one stopped recording.
	capture     atomic.Pointer[moveCapture]
	captureLost atomic.Pointer[string]
	// converting is set while a goroutine gives idle connections the
	// current capture; captureAgain asks it for one more pass.
	converting, captureAgain atomic.Bool
	// captureInTurn counts connections that installed the capture inside
	// a write turn, for want of an idle one that had it.
	captureInTurn atomic.Int64

	// The WAL budget of chunk writers (see wal_hold.go). holderChunk says
	// the holder's turn is a chunk's: its end measures the WAL. walFile is
	// the WAL of the file SQLite opened, set by every connection that opens
	// it (walPath). walTruncated says the holder's turn truncated the WAL,
	// so its end knows the size without a measure. walHold is
	// set while chunk turns are held and walHolds counts the holds so far;
	// walHolding mirrors walHold for callers without mu. walEvents counts
	// the events that can let a held WAL be truncated and walKick wakes
	// the reclaimer for one. The reclaimer runs while reclaiming is set.
	// walMeasure, when a test sets it, measures the WAL in place of
	// measureWAL; it is nil otherwise.
	holderChunk  bool
	walFile      atomic.Pointer[string]
	walMeasure   atomic.Pointer[func(path string) (int64, error)]
	walTruncated bool
	walBudget    atomic.Int64
	walHold      *walHold
	walHolds     int
	walHolding   atomic.Bool
	walEvents    atomic.Int64
	walKick      chan struct{}
	// searchWritten tells the merging of search tables that a writer has finished. The
	// merging sets it while it runs (KeepSearchMerged).
	searchWritten atomic.Pointer[chan struct{}]
	reclaiming    bool
	// What a truncate would still have to write under the writer's turn
	// (noteCheckpoint), guarded by mu: walCopied is how many frames of the WAL
	// were in the database file at the last look, walUnsynced how many of them
	// may not be on the disk, walTailRefusals how often in a row a truncate
	// gave way to a commit that came after the copy, walTailSince since when,
	// walTailLast the end of the last attempt or copy.
	// walSalt tells one beginning of the WAL from the next.
	// walWritten is the most that a truncate has written under a turn.
	walCopied, walUnsynced, walTailRefusals int
	walSinceSync                            int   // the part of walUnsynced copied since the last sync began (syncCopied)
	walTailCopy                             bool  // a copy has carried the row on since the last attempt
	walTailAllow                            int64 // what the last truncates have taught (truncatedWAL)
	walReaderNext                           time.Time
	walReaderPause                          time.Duration
	walTailSince, walTailLast               time.Time
	walSalt                                 [8]byte
	synced                                  syncedFile
	walWritten                              int64
	// walReporter hears of holds a reader keeps going (SetWALHoldReporter).
	walReporter atomic.Pointer[func(WALHoldReport)]
	// watching reports whether somebody is watching something (SetViewers).
	watching     atomic.Pointer[func() bool]
	walLongReads map[chan struct{}]string // guarded by mu
	walReadEnded time.Time                // when the last announced read ended, guarded by mu
	// indexBuilds counts the index builds of online work (buildIndexTurn).
	indexBuilds indexBuildCounts
	// idlePasses counts the times in a row the waiting index build was
	// passed over (withSQLiteIdleWriter).
	idlePasses int
	// swaps is what the online index swaps of this database share
	// (sqlite_table_swap.go).
	swaps swapRegistry

	// schemaChanged is when online work last committed a change of the
	// schema, and schemaCommits how many it has (schema_group.go).
	schemaChanged, schemaCommits atomic.Int64
	// holderIndexBuild says the holder's turn serves an online index build.
	holderIndexBuild bool
	// bgHeld, while background writers are held (holdBackground), is
	// closed when the last hold ends; bgHolds counts the holds and
	// bgWaits the writers that waited for one.
	bgHeld  chan struct{}
	bgHolds int
	bgWaits atomic.Int64
	// giving is the holder's run when it gives way to saves
	// (writer_give_way.go). gaveWay counts those that did since the log last
	// said so. Guarded by mu.
	giving        *givingTurn
	gaveWay       int
	gaveWayLogged time.Time
}

// queueWaitLocked is how long a new writer waits for the gate: the plain
// busy wait, or until a pause/maintenance deadline when one runs longer.
func (g *writeGate) queueWaitLocked() time.Duration {
	wait := writeGateWait
	if g.limit > 0 {
		wait = g.limit
	}
	wait = max(wait, time.Until(g.pausedUntil))
	if g.maintRefs > 0 {
		wait = max(wait, time.Until(g.maintUntil))
	}
	return wait
}

// queueRemainingLocked is how much longer a writer whose wait just
// elapsed keeps queueing because a pause or maintenance hold is still
// running; zero once neither deadline is in the future.
func (g *writeGate) queueRemainingLocked() time.Duration {
	rem := time.Until(g.pausedUntil)
	if g.maintRefs > 0 {
		rem = max(rem, time.Until(g.maintUntil))
	}
	return rem
}

func (g *writeGate) beginMaintenance(until time.Time) {
	if g == nil {
		return
	}
	// No hold on chunk turns in maintenance mode (see wal_hold.go): the
	// work that holds the gate here checkpoints by itself.
	var size int64
	var sizeErr error
	if g.walHolding.Load() {
		size, sizeErr = g.walSize()
	}
	g.mu.Lock()
	g.maintRefs++
	if until.After(g.maintUntil) {
		g.maintUntil = until
	}
	var report func()
	if g.walHold != nil {
		report = g.endHoldLocked(size, sizeErr)
	}
	g.mu.Unlock()
	if report != nil {
		report()
	}
}

func (g *writeGate) extendMaintenance(until time.Time) {
	if g == nil {
		return
	}
	g.mu.Lock()
	if g.maintRefs > 0 && until.After(g.maintUntil) {
		g.maintUntil = until
	}
	g.mu.Unlock()
}

func (g *writeGate) endMaintenance() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.maintRefs--
	if g.maintRefs <= 0 {
		g.maintRefs, g.maintUntil = 0, time.Time{}
	}
	g.mu.Unlock()
}

// writeGateWait matches busy_timeout: a writer that waits longer fails the
// way SQLite would have.
const writeGateWait = 10 * time.Second

var errWriteGateTimeout = errors.New("database is locked (waited 10s for this process's other writer)")

// IsWriteContention recognises writer contention and deadlines for callers
// whose operation is already scoped to a write.
func IsWriteContention(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || IsDatabaseWriteContention(err)
}

var errWriterWait = errors.New("waiting for a database writer")

// IsDatabaseWriteContention requires evidence from the database boundary.
// A bare deadline may come from an unrelated operation, such as a provider read.
func IsDatabaseWriteContention(err error) bool {
	if err == nil {
		return false
	}
	if err == errWriterWait {
		return true
	}
	switch e := err.(type) {
	case interface{ Unwrap() []error }:
		// The gate attaches its original deadline as a second cause.
		if slices.Contains(e.Unwrap(), errWriterWait) {
			return true
		}
		for _, cause := range e.Unwrap() {
			if !IsDatabaseWriteContention(cause) {
				return false
			}
		}
		return true
	case interface{ Unwrap() error }:
		return errors.Is(err, errWriterWait) || IsDatabaseWriteContention(e.Unwrap())
	}
	msg := err.Error()
	return err == errWriteGateTimeout || strings.Contains(msg, "database is locked") || strings.Contains(msg, "SQLITE_BUSY") || strings.Contains(msg, "SQLITE_LOCKED")
}

func writerWaitError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %w", errWriterWait, err)
	}
	return err
}

var (
	gatesMu sync.Mutex
	gates   = map[string]*writeGate{}
)

// gateFor returns the gate shared by every connection to the database a
// DSN names. In-memory databases are private to their connection and
// ungated.
func gateFor(dsn string) *writeGate {
	path := sqliteDSNFile(dsn)
	if path == "" {
		return nil
	}
	gatesMu.Lock()
	defer gatesMu.Unlock()
	g := gates[path]
	if g == nil {
		g = &writeGate{path: path, slot: make(chan struct{}, 1), longRead: make(chan struct{}, 1), bg: make(chan struct{}, backgroundWriters),
			walKick: make(chan struct{}, 1)}
		g.walBudget.Store(journalSizeLimit)
		gates[path] = g
	}
	return g
}

// lineageDomain names the gate's database for request lineage
// (lineage.go). Ungated in-memory databases share the empty name.
func (g *writeGate) lineageDomain() string {
	if g == nil {
		return ""
	}
	return "sqlite:" + g.path
}

// backgroundWriters bounds how many of the batch writers that call
// BackgroundWrite stand in the gate's background queue at once; the rest
// wait for a place in it. Neither wait holds a connection.
const backgroundWriters = 2

// SQLiteWAL reports whether readers and a write transaction can run in parallel.
func SQLiteWAL(ctx context.Context, db *sql.DB) (bool, error) {
	if db == nil || DialectOf(db) != SQLite {
		return false, nil
	}
	var mode string
	err := db.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode)
	return strings.EqualFold(mode, "wal"), err
}

// BackgroundWrite admits a background batch writer (a chunked plugin-item,
// payload or guide transaction) to queue at db's write gate. Call it before
// BeginTx and call the returned func once the transaction has ended.
// Foreground writers do not call it. On PostgreSQL and in-memory databases
// it admits at once.
func BackgroundWrite(ctx context.Context, db *sql.DB) (release func(), err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	g := gateOfDB(ctx, db)
	if g == nil || g.bg == nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return func() {}, nil
	}
	if err := g.admitBackground(ctx); err != nil {
		return nil, err
	}
	var once sync.Once
	return func() { once.Do(g.endBackground) }, nil
}

// RunBackgroundTx admits one batch, which then takes its turn at the gate
// and only after that a connection. The batch gives up its writer turn at
// commit or rollback. It never waits for the WAL: a long run of chunks that
// has to keep the WAL within its budget uses RunChunkTx.
func RunBackgroundTx(ctx context.Context, db *sql.DB, write func(*sql.Tx) error) error {
	release, err := BackgroundWrite(ctx, db)
	if err != nil {
		return err
	}
	defer release()
	return runBackgroundWriterTx(ctx, db, write)
}

// runBackgroundWriterTx takes a background writer turn. Ordinary callers
// must hold an admission slot first. Online move journal trim can run while
// ordinary writers are held and all admission slots are occupied.
func runBackgroundWriterTx(ctx context.Context, db *sql.DB, write func(*sql.Tx) error) error {
	tx, err := db.BeginTx(WithSQLiteBackgroundWriter(ctx), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := write(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (g *writeGate) admitBackground(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case g.bg <- struct{}{}:
		return nil
	default:
	}
	if finish := trackQueryWait(ctx, backgroundAdmission); finish != nil {
		defer finish()
	}
	select {
	case g.bg <- struct{}{}:
		return nil
	case <-ctx.Done():
		return writerWaitError(ctx.Err())
	}
}

func (g *writeGate) endBackground() { <-g.bg }

// holdBackground keeps every background writer (one whose context is
// marked WithSQLiteBackgroundWriter: catalogue syncs, folds, backfills,
// index builds) from taking a new writer turn until release. Foreground
// writers, the ones serving clients, are not held. A background
// transaction that already holds its turn finishes it.
func (g *writeGate) holdBackground() (release func()) {
	g.mu.Lock()
	if g.bgHolds == 0 {
		g.bgHeld = make(chan struct{})
	}
	g.bgHolds++
	g.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			if g.bgHolds--; g.bgHolds == 0 {
				close(g.bgHeld)
				g.bgHeld = nil
			}
			g.mu.Unlock()
		})
	}
}

// backgroundHoldExemptKey marks the background writes of the work that
// took a hold (the online move trimming its journal): they pass it.
type backgroundHoldExemptKey struct{}

func passBackgroundHold(ctx context.Context) context.Context {
	return context.WithValue(ctx, backgroundHoldExemptKey{}, true)
}

// waitBackgroundHold waits while background writers are held, holding
// nothing.
func (g *writeGate) waitBackgroundHold(ctx context.Context) error {
	if ctx.Value(backgroundHoldExemptKey{}) != nil {
		return nil
	}
	g.mu.Lock()
	held := g.bgHeld
	g.mu.Unlock()
	if held == nil {
		return nil
	}
	g.bgWaits.Add(1)
	censusBackgroundHoldWait(ctx)
	if finish := trackQueryWait(ctx, backgroundAdmission); finish != nil {
		defer finish()
	}
	select {
	case <-held:
		return nil
	case <-ctx.Done():
		return writerWaitError(ctx.Err())
	}
}

// HoldBackgroundWriters holds db's background writers (holdBackground)
// until release. On PostgreSQL and in-memory databases it holds nothing.
func HoldBackgroundWriters(ctx context.Context, db *sql.DB) (release func()) {
	g := gateOfDB(ctx, db)
	if g == nil {
		return func() {}
	}
	return g.holdBackground()
}

// LimitWriterWait makes a plain writer of db give up after limit instead of
// writeGateWait, so a test of what outlasts that wait needs no ten seconds.
// restore undoes it.
func LimitWriterWait(ctx context.Context, db *sql.DB, limit time.Duration) (restore func()) {
	g := gateOfDB(ctx, db)
	if g == nil {
		return func() {}
	}
	set := func(d time.Duration) {
		g.mu.Lock()
		g.limit = d
		g.mu.Unlock()
	}
	set(limit)
	return func() { set(0) }
}

// BackgroundSection readies a bounded run of background writes made while
// holding a lock that client work also takes (pluginitems' per-kind
// mutex). Call it before taking the lock: it waits, holding nothing, while
// background writers are held, and returns a context whose writes pass a
// hold that begins later. A held writer parked inside such a lock would
// park every client waiting on the lock until the hold ends; a section is
// one bounded unit, so a hold that begins during it still drains what it
// holds once the section ends. A context not marked
// WithSQLiteBackgroundWriter, or a database without a write gate, comes
// back unchanged.
func BackgroundSection(ctx context.Context, db *sql.DB) (context.Context, error) {
	if !SQLiteBackgroundWriter(ctx) || ctx.Value(backgroundHoldExemptKey{}) != nil {
		return ctx, nil
	}
	g := gateOfDB(ctx, db)
	if g == nil {
		return ctx, nil
	}
	if err := g.waitBackgroundHold(ctx); err != nil {
		return ctx, err
	}
	return passBackgroundHold(ctx), nil
}

// BackgroundHoldWaits counts the background writers of db that waited for
// a hold (HoldBackgroundWriters) so far.
func BackgroundHoldWaits(ctx context.Context, db *sql.DB) int64 {
	if g := gateOfDB(ctx, db); g != nil {
		return g.bgWaits.Load()
	}
	return 0
}

// ErrWriteGateBusy is the error of a write run under
// WithoutSQLiteWriterWait while this process's other writer holds the
// gate: the write did not queue. A write that queued and reached its
// deadline matches it too, together with context.DeadlineExceeded.
var ErrWriteGateBusy = errWriterWait

type noSQLiteWriterWaitKey struct{}

// WithoutSQLiteWriterWait makes this context fail immediately when this
// process already holds the SQLite writer gate. PostgreSQL is unaffected.
func WithoutSQLiteWriterWait(ctx context.Context) context.Context {
	return context.WithValue(ctx, noSQLiteWriterWaitKey{}, true)
}

type sqliteWriterTurnKey struct{}

// WithSQLiteWriterTurn keeps an independent background write in the
// queue until it gets a turn or its owner cancels. SQLite still enforces its
// native busy timeout for contention from other processes.
func WithSQLiteWriterTurn(ctx context.Context) context.Context {
	return context.WithValue(ctx, sqliteWriterTurnKey{}, true)
}

type sqliteBackgroundWriterKey struct{}

// WithSQLiteBackgroundWriter queues a transaction behind foreground
// writers without interrupting the transaction holding the slot.
func WithSQLiteBackgroundWriter(ctx context.Context) context.Context {
	return WithSQLiteWriterTurn(context.WithValue(ctx, sqliteBackgroundWriterKey{}, true))
}

// SQLiteBackgroundWriter reports whether ctx was marked by
// WithSQLiteBackgroundWriter.
func SQLiteBackgroundWriter(ctx context.Context) bool {
	return ctx.Value(sqliteBackgroundWriterKey{}) != nil
}

type sqliteIdleWriterKey struct{}

// idlePromoteAfter is how many times in a row a waiting index build gives
// its turn to a foreground writer. The next turn is the build's: on a
// server that always has a writer waiting it would never come otherwise
// (#1744). Only a table that cannot be rebuilt beside itself is built this
// way (sqlite_table_swap.go).
const idlePromoteAfter = 20

// withSQLiteIdleWriter marks a background writer that is admitted only while
// no foreground writer waits: an index build, which holds the writer for its
// whole statement and is never interrupted. A foreground writer that is
// waiting when the turn is handed on always goes first, and one that arrives
// during the build waits for the build's commit.
func withSQLiteIdleWriter(ctx context.Context) context.Context {
	return context.WithValue(ctx, sqliteIdleWriterKey{}, true)
}

type sqliteIndexBuildKey struct{}

// withSQLiteIndexBuild identifies a build's writer turn for the census.
// It keeps the usual queue policy for in-place builds and table copies.
func withSQLiteIndexBuild(ctx context.Context) context.Context {
	return context.WithValue(ctx, sqliteIndexBuildKey{}, true)
}

type writerWaiter struct {
	ready    chan struct{}
	sequence uint64
	// held is closed, instead of ready, when a chunk under the WAL budget
	// loses its place in the queue to a hold. Nil for every other writer.
	held chan struct{}
	// idle is a background writer that the handoff passes over while a
	// foreground writer waits (withSQLiteIdleWriter).
	idle bool
	// givesWay: this writer lets saves go first itself (writer_give_way.go).
	givesWay bool
	// origin is the census origin of a foreground writer, set only while a
	// census runs (see census.go).
	origin string
}

// takeSlotLocked reserves a free gate. release hands the existing slot
// directly to a waiter before unlocking, so a new arrival cannot barge.
func (g *writeGate) takeSlotLocked() bool {
	select {
	case g.slot <- struct{}{}:
		return true
	default:
		return false
	}
}

func (g *writeGate) tryAcquire() bool {
	g.mu.Lock()
	taken := g.takeSlotLocked()
	g.mu.Unlock()
	if taken {
		g.held(false)
		g.mu.Lock()
		g.holder = "wal truncate" // its only caller, all of it in this package
		g.mu.Unlock()
	}
	return taken
}

func (g *writeGate) acquire(ctx context.Context) (err error) {
	if err := ctx.Err(); err != nil {
		return writerWaitError(err)
	}
	lowPriority := ctx.Value(sqliteBackgroundWriterKey{}) != nil
	switch {
	case lowPriority && QueryStatsFrom(ctx) != nil:
		// A request waits on this write: it is a client's, whatever its
		// context says. The census fails it (see RequestBackgroundTurns),
		// and a hold on background writers does not park it.
		censusRequestBackgroundTurn(ctx)
	case lowPriority:
		if ctx.Value(bulkMaintenanceWriterKey{}) != nil {
			if err := g.waitSnapshotWAL(ctx); err != nil {
				return writerWaitError(err)
			}
		}
		if err := g.waitBackgroundHold(ctx); err != nil {
			return err
		}
	}
	// The wait for a turn starts here: time held by a hold is not queueing.
	start := time.Now()
	// While the WAL is over its budget a chunk gets no turn and no place
	// in the queue: its caller waits for the WAL holding nothing (see
	// wal_hold.go).
	chunk := lowPriority && ctx.Value(sqliteChunkWriterKey{}) != nil
	idle := lowPriority && ctx.Value(sqliteIdleWriterKey{}) != nil
	indexBuild := idle || (lowPriority && ctx.Value(sqliteIndexBuildKey{}) != nil)
	g.mu.Lock()
	if chunk && g.walHold != nil {
		g.mu.Unlock()
		return errWALHeld
	}
	if g.takeSlotLocked() {
		// A free slot means no writer waits, foreground or background.
		g.mu.Unlock()
		g.held(chunk)
		g.holdIndexBuild(ctx, lowPriority, indexBuild)
		g.beginGivingTurn(ctx)
		return nil
	}
	if ctx.Value(noSQLiteWriterWaitKey{}) != nil {
		g.mu.Unlock()
		return errWriterWait
	}
	queue := &g.foreground
	if lowPriority {
		queue = &g.background
	}
	waiter := writerWaiter{ready: make(chan struct{}), idle: idle, givesWay: givesWay(ctx)}
	if chunk {
		waiter.held = make(chan struct{})
	}
	if !lowPriority {
		g.foregroundSequence++
		waiter.sequence = g.foregroundSequence
		waiter.origin = censusOriginOf(ctx)
	}
	entry := queue.PushBack(waiter)
	g.watchGivingTurnLocked()
	prior, priorStart := g.holder, g.started
	wait := g.queueWaitLocked()
	behindBuild := g.holderIndexBuild
	interrupt := g.pauseForeground
	g.mu.Unlock()
	if interrupt != nil && !lowPriority {
		interrupt()
	}
	if behindBuild {
		// A background writer waiting behind the build is the order the
		// gate wants; it is counted apart from a client queued there.
		if lowPriority {
			censusBackgroundBehindBuild(ctx)
		} else {
			censusQueuedBehindBuild(ctx)
		}
	}
	defer func() {
		if err == nil {
			return
		}
		g.mu.Lock()
		select {
		case <-waiter.ready:
			// Cancellation raced with handoff. Pass the reservation on.
			g.handoffLocked()
		default:
			queue.Remove(entry)
		}
		g.mu.Unlock()
	}()
	censusWriterWait(ctx)
	if finish := trackQueryWait(ctx, writerGate); finish != nil {
		defer finish()
	}
	var deadline <-chan time.Time
	var timer *time.Timer
	if ctx.Value(sqliteWriterTurnKey{}) == nil {
		timer = time.NewTimer(wait)
		defer timer.Stop()
		deadline = timer.C
	}
	for {
		select {
		case <-waiter.ready:
			if err := ctx.Err(); err != nil {
				return writerWaitError(err)
			}
			g.held(chunk)
			g.holdIndexBuild(ctx, lowPriority, indexBuild)
			g.beginGivingTurn(ctx)
			wait := time.Since(start)
			args := []any{"wait", wait}
			if prior != "" && !priorStart.IsZero() {
				args = append(args, "holder_at_start", prior, "holder_age_at_start", max(0, start.Sub(priorStart)))
			}
			if wait >= time.Second {
				storeLog().Warn("sqlite writer waited", args...)
			} else if wait >= 20*time.Millisecond {
				if debuggate.Enabled(ctx, slog.Default()) {
					storeLog().DebugContext(ctx, "sqlite writer waited", args...)
				} else {
					storeLog().DebugContext(ctx, "sqlite writer waited", "wait", wait)
				}
			}
			return nil
		case <-waiter.held:
			// The hold took this chunk out of the queue, so the cleanup
			// above finds nothing left to remove.
			return errWALHeld
		case <-ctx.Done():
			g.logHolder(time.Since(start))
			return writerWaitError(ctx.Err())
		case <-deadline:
			g.mu.Lock()
			rem := g.queueRemainingLocked()
			g.mu.Unlock()
			if rem > 0 {
				timer.Reset(rem)
				continue
			}
			g.logHolder(time.Since(start))
			return errWriteGateTimeout
		}
	}
}

// handoffLocked runs after a release or a canceled reservation.
func (g *writeGate) handoffLocked() {
	var next *list.Element
	queue := &g.foreground
	if g.background.Len() == 0 {
		g.foregroundThrough = 0
	} else {
		// Only the foreground writers already waiting at the start of
		// this round go ahead of the next background writer.
		if g.foregroundThrough == 0 && g.foreground.Len() > 0 {
			g.foregroundThrough = g.foreground.Back().Value.(writerWaiter).sequence
		}
		first := g.foreground.Front()
		if first == nil || first.Value.(writerWaiter).sequence > g.foregroundThrough {
			// The background's turn. An index build is passed over while
			// any foreground writer waits, idlePromoteAfter times at most;
			// without another background writer the turn goes to the
			// foreground.
			for e := g.background.Front(); e != nil; e = e.Next() {
				idle := e.Value.(writerWaiter).idle
				if !idle || g.foreground.Len() == 0 || g.idlePasses >= idlePromoteAfter {
					if idle {
						if g.foreground.Len() != 0 {
							g.indexBuilds.promoted.Add(1)
						}
						g.idlePasses = 0
					}
					queue, next = &g.background, e
					g.foregroundThrough = 0
					break
				}
				// An index build gives way to the foreground writer
				// that waits: count it, and who took the turn.
				g.idlePasses++
				g.indexBuilds.passedOver.Add(1)
				censusPassedOver(g.foreground.Front().Value.(writerWaiter).origin)
			}
		}
	}
	if next == nil {
		next = queue.Front()
	}
	if next != nil {
		waiter := queue.Remove(next).(writerWaiter)
		close(waiter.ready)
		return
	}
	<-g.slot
}

// pause takes the gate for a whole-database rewrite (Compact) that SQLite
// runs under its own write lock: this process's writers then queue on the
// gate, in order, for up to until, instead of failing on busy_timeout
// after 10 s. release ends the pause.
func (g *writeGate) pause(ctx context.Context, until time.Time, foreground func()) (release func(), err error) {
	if err := g.acquire(WithSQLiteWriterTurn(ctx)); err != nil {
		return nil, err
	}
	g.mu.Lock()
	g.pausedUntil = until
	g.pauseForeground = foreground
	waiting := g.foreground.Len() != 0
	g.mu.Unlock()
	if waiting && foreground != nil {
		foreground()
	}
	return func() {
		g.mu.Lock()
		g.pausedUntil = time.Time{}
		g.pauseForeground = nil
		g.mu.Unlock()
		g.release()
	}, nil
}

// holdIndexBuild notes the class of the turn just taken: whether it is an
// index build's, for the writers that queue behind it, and for a census.
func (g *writeGate) holdIndexBuild(ctx context.Context, background, indexBuild bool) {
	if indexBuild {
		g.mu.Lock()
		g.holderIndexBuild = true
		g.mu.Unlock()
	}
	censusTurn(ctx, background, indexBuild)
}

func (g *writeGate) held(chunk bool) {
	var pcs [32]uintptr
	n := runtime.Callers(3, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	label := "unknown"
	for {
		frame, more := frames.Next()
		if strings.Contains(frame.Function, "/ether/internal/") && !strings.Contains(frame.Function, "/ether/internal/store.") {
			label = frame.Function
			break
		}
		if !more {
			break
		}
	}
	// runtime.Stack identifies the acquiring goroutine. Keep its call
	// frames as a fallback if database/sql hands rollback to another goroutine.
	var header [128]byte
	nHeader := runtime.Stack(header[:], false)
	id, _, _ := bytes.Cut(header[:nHeader], []byte(" ["))
	started := time.Now()
	g.mu.Lock()
	g.holder, g.started, g.holderChunk = label, started, chunk
	g.watchdog = time.AfterFunc(writerStallThreshold, func() {
		g.logStall(label, started, string(id), pcs[:n])
	})
	g.mu.Unlock()
}

const writerStallThreshold = 30 * time.Second

func (g *writeGate) logStall(holder string, started time.Time, goroutine string, callers []uintptr) {
	g.mu.Lock()
	active := !started.IsZero() && g.started == started
	g.mu.Unlock()
	if !active {
		return
	}
	duration := time.Since(started)
	var stack string
	for size := 64 << 10; size <= 4<<20; size *= 2 {
		buf := make([]byte, size)
		n := runtime.Stack(buf, true)
		for _, trace := range bytes.Split(buf[:n], []byte("\n\n")) {
			if bytes.HasPrefix(trace, []byte(goroutine+" [")) {
				stack = string(trace)
				break
			}
		}
		if stack != "" || n < size {
			break
		}
	}
	var acquired strings.Builder
	frames := runtime.CallersFrames(callers)
	for {
		frame, more := frames.Next()
		acquired.WriteString(frame.Function + "\n\t" + frame.File + ":" + strconv.Itoa(frame.Line) + "\n")
		if !more {
			break
		}
	}
	storeLog().Warn("sqlite writer stalled", "holder", holder, "duration", duration, "stack", stack, "acquired_at", acquired.String())
}

func (g *writeGate) logHolder(wait time.Duration) {
	if wait < time.Second {
		return
	}
	g.mu.Lock()
	label, started := g.holder, g.started
	g.mu.Unlock()
	if !started.IsZero() {
		storeLog().Warn("sqlite writer blocked", "wait", wait, "holder", label, "held", time.Since(started))
	}
}

// extendHeld lets a known long maintenance transaction (CreateIndexAnalyzed,
// analyzeFull) that already holds the gate keep in-process writers queued up
// to until, subject to each caller's own context deadline, instead of failing
// at writeGateWait (10 s). release clears pausedUntil when the holder finishes.
func (g *writeGate) extendHeld(until time.Time) {
	if g == nil {
		return
	}
	g.mu.Lock()
	if until.After(g.pausedUntil) {
		g.pausedUntil = until
	}
	g.mu.Unlock()
}

func (g *writeGate) release() { g.releaseTurn(true) }

// releaseTurn ends the holder's turn. After a chunk's turn, and after any
// turn while chunk turns are held, it measures the WAL before the next
// writer goes: a chunk that left it over its budget begins a hold, and a
// turn that finds it within budget again ends one (see wal_hold.go). wake
// tells the reclaimer that a writer has finished. The reclaimer's own
// fenced truncate passes false: its work is never its own event.
func (g *writeGate) releaseTurn(wake bool) {
	g.mu.Lock()
	chunk, holding, truncated := g.holderChunk, g.walHold != nil, g.walTruncated
	g.walTruncated = false
	g.mu.Unlock()
	// The holder still has the turn: no writer of this process adds to the
	// WAL between this measure and the handoff. A turn that truncated the
	// WAL left it empty, which a WAL that cannot be measured needs to know.
	var size int64
	var sizeErr error
	if chunk || holding {
		size, sizeErr = g.walSize()
		if sizeErr != nil && truncated {
			size, sizeErr = 0, nil
		}
	}
	g.mu.Lock()
	label, started := g.holder, g.started
	if g.watchdog != nil {
		g.watchdog.Stop()
		g.watchdog = nil
	}
	g.holder, g.started, g.holderChunk, g.holderIndexBuild = "", time.Time{}, false, false
	g.pausedUntil = time.Time{}
	g.endGivingTurnLocked()
	var report func()
	if chunk || holding {
		report = g.settleWALLocked(size, sizeErr, chunk)
	}
	// A hold that this release began needs no event: its reclaimer starts
	// with an attempt of its own.
	wake = wake && holding && g.walHold != nil
	g.handoffLocked()
	g.mu.Unlock()
	if report != nil {
		report()
	}
	if wake {
		g.kickReclaim()
	}
	if written := g.searchWritten.Load(); written != nil {
		select {
		case *written <- struct{}{}:
		default:
		}
	}
	if started.IsZero() {
		return
	}
	elapsed := time.Since(started)
	writeGateHolds.add(label, elapsed)
	if elapsed >= time.Second {
		storeLog().Warn("sqlite writer held", "holder", label, "duration", elapsed)
	} else if elapsed >= 50*time.Millisecond && debuggate.Enabled(context.Background(), slog.Default()) {
		storeLog().Debug("sqlite writer held", "holder", label, "duration", elapsed)
	}
}

// WriteGateHolds is how often and how long this process's SQLite writers
// held the write gate, for benchmarks (etherperf syncbench). Buckets count
// holds under 1, 5, 20, 100 and 1000 ms and over.
type WriteGateHolds struct {
	Holds   int64
	Held    time.Duration
	Max     time.Duration
	Buckets [6]int64
}

var writeGateHolds gateHoldStats

type gateHoldStats struct {
	mu sync.Mutex
	s  WriteGateHolds
	// samples, while a benchmark records them, is every hold's duration
	// by holder (RecordWriteGateHoldSamples).
	samples map[string][]time.Duration
}

var gateHoldBounds = [5]time.Duration{time.Millisecond, 5 * time.Millisecond, 20 * time.Millisecond, 100 * time.Millisecond, time.Second}

func (g *gateHoldStats) add(holder string, d time.Duration) {
	b := len(gateHoldBounds)
	for i, bound := range gateHoldBounds {
		if d < bound {
			b = i
			break
		}
	}
	g.mu.Lock()
	g.s.Holds++
	g.s.Held += d
	g.s.Max = max(g.s.Max, d)
	g.s.Buckets[b]++
	if g.samples != nil {
		g.samples[holder] = append(g.samples[holder], d)
	}
	g.mu.Unlock()
}

// RecordWriteGateHoldSamples starts (on) or stops keeping every hold's
// duration by holder, for benchmarks that report percentiles. Starting
// drops the samples kept so far.
func RecordWriteGateHoldSamples(on bool) {
	writeGateHolds.mu.Lock()
	writeGateHolds.samples = nil
	if on {
		writeGateHolds.samples = map[string][]time.Duration{}
	}
	writeGateHolds.mu.Unlock()
}

// WriteGateHoldSamples returns the holds recorded since
// RecordWriteGateHoldSamples, by holder (the function that took the turn).
func WriteGateHoldSamples() map[string][]time.Duration {
	writeGateHolds.mu.Lock()
	defer writeGateHolds.mu.Unlock()
	out := make(map[string][]time.Duration, len(writeGateHolds.samples))
	for k, v := range writeGateHolds.samples {
		out[k] = slices.Clone(v)
	}
	return out
}

// ResetWriteGateHolds starts the counts again.
func ResetWriteGateHolds() {
	writeGateHolds.mu.Lock()
	writeGateHolds.s = WriteGateHolds{}
	writeGateHolds.mu.Unlock()
}

// ReadWriteGateHolds returns the write-gate holds since the last reset.
func ReadWriteGateHolds() WriteGateHolds {
	writeGateHolds.mu.Lock()
	defer writeGateHolds.mu.Unlock()
	return writeGateHolds.s
}

// writes reports whether SQL takes SQLite's writer gate.
func writes(query string) bool {
	return classifySQL(query, false)&sqliteWriter != 0
}

// gatedTx is a write transaction. It runs the connection's queued commit
// work before it commits, and releases the gate when it ends.
type gatedTx struct {
	driver.Tx
	conn *stmtConn
	// ctx is the context the transaction began with; database/sql gives
	// Commit none.
	ctx context.Context
}

func (t gatedTx) Commit() error {
	defer t.conn.endTx()
	if err := t.conn.commitWork(t.ctx); err != nil {
		// The rows are not committed without their maintenance.
		_ = t.Tx.Rollback()
		return t.conn.observeIO(err)
	}
	return t.conn.txGate.observeIO(t.Tx.Commit())
}

func (t gatedTx) Rollback() error {
	defer t.conn.endTx()
	return t.conn.txGate.observeIO(t.Tx.Rollback())
}

// gatedRows releases the gate when a writing query's rows are closed
// (INSERT ... RETURNING).
type gatedRows struct {
	rowsExtras
	// release ends the query's turn; nil when it took none (only the
	// commit work keeps the rows here).
	release func()
	// finish runs the commit work the query queued; see beginWork.
	finish func(error) error
	once   sync.Once
}

func (r *gatedRows) Close() error {
	err := r.Rows.Close()
	r.once.Do(func() {
		if r.finish != nil {
			err = r.finish(err)
		}
		if r.release != nil {
			r.release()
		}
	})
	return err
}
