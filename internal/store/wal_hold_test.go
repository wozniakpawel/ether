package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Background chunks that commit back to back, with a reader reading all the
// while, keep the WAL within its budget plus one chunk: a chunk that leaves
// the WAL over budget holds the next background turn until the WAL has been
// truncated. A reader on an older snapshot holds the background turns, not
// foreground writes or reads. The test measures WAL sizes only, never time.
func TestBackgroundChunksKeepWALWithinBudget(t *testing.T) {
	const (
		budget = 1 << 20
		rows   = 32 // one page each
	)
	ctx := context.Background()
	db, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	gate := gateOfDB(ctx, db)
	if gate == nil || gate.walPath() == "" {
		t.Fatalf("database file has no writer gate, or no WAL name (%q)", gate.walPath())
	}
	// After the deferred close: a hold the last chunk began ends here.
	t.Cleanup(func() { awaitReclaimerExit(gate) })
	gate.walBudget.Store(budget)
	walSize := func() int64 { return measuredWAL(t, gate) }
	var pageSize int64
	if err := db.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&pageSize); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE wal_chunks(id INTEGER PRIMARY KEY, v BLOB NOT NULL)`); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var starts []int64 // the WAL at the start of each background turn
	var peak int64     // the largest WAL seen
	observe := func(size int64) {
		mu.Lock()
		peak = max(peak, size)
		mu.Unlock()
	}
	chunk := func() error {
		err := RunChunkTx(ctx, db, func(tx *sql.Tx) error {
			size := walSize()
			mu.Lock()
			starts = append(starts, size)
			mu.Unlock()
			_, err := tx.ExecContext(ctx, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?)
				INSERT INTO wal_chunks(v) SELECT zeroblob(3000) FROM n`, rows)
			return err
		})
		observe(walSize())
		return err
	}
	// One chunk alone measures what a chunk adds. A later chunk may also
	// write a few more interior and pointer-map pages of a larger table.
	before := walSize()
	if err := chunk(); err != nil {
		t.Fatal(err)
	}
	bound := int64(budget) + walSize() - before + 8*(pageSize+24)

	// Back to back: three background writers, with a reader that never
	// stops, so there is never a gap for a checkpoint between chunks.
	const writers, perWriter = 3, 40
	stop := make(chan struct{})
	readerDone := make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				readerDone <- nil
				return
			default:
			}
			var n int
			if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM wal_chunks`).Scan(&n); err != nil {
				readerDone <- err
				return
			}
			observe(walSize())
		}
	}()
	errs := make(chan error, writers)
	for range writers {
		go func() {
			for range perWriter {
				if err := chunk(); err != nil {
					errs <- err
					return
				}
			}
			errs <- nil
		}()
	}
	for range writers {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	if err := <-readerDone; err != nil {
		t.Fatal(err)
	}
	if written := int64(writers*perWriter*rows) * pageSize; written < 8*budget {
		t.Fatalf("the chunks wrote %d bytes, too little to test a %d-byte budget", written, budget)
	}
	// Let a hold the last chunk began end before the next phase.
	if held := walHoldOf(gate); held != nil {
		<-held
	}

	// A reader on a snapshot the WAL still holds keeps it from being
	// truncated: chunks run until the WAL is over budget, then background
	// turns are held. The phase starts from an empty WAL, so the reader's
	// snapshot is in the WAL.
	if err := CheckpointFull(ctx, db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO wal_chunks(v) VALUES (zeroblob(10))`); err != nil {
		t.Fatal(err)
	}
	reader, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if _, err := reader.ExecContext(ctx, `BEGIN`); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM wal_chunks`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	// The reader keeps the WAL from starting again, so every chunk makes
	// it longer: a measure that does not grow is broken, and nothing in
	// this phase could be held.
	last := walSize()
	for i := 0; walHoldOf(gate) == nil; i++ {
		size := walSize()
		if i > 0 && size <= last {
			t.Fatalf("the WAL %s measures %d bytes after chunk %d, %d before it: its size is not measured", gate.walPath(), size, i, last)
		}
		if size > budget {
			t.Fatalf("WAL of %d bytes after %d chunks, over its %d-byte budget, and background turns are not held", size, i, budget)
		}
		last = size
		if err := chunk(); err != nil {
			t.Fatal(err)
		}
	}
	held := walHoldOf(gate)
	// Foreground writes and reads do not wait for the WAL: the reader
	// still pins it, so neither could finish if they did.
	if _, err := db.ExecContext(ctx, `INSERT INTO wal_chunks(v) VALUES (zeroblob(10))`); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM wal_chunks`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	// The next background chunk waits for the reader and the truncate:
	// it must start with the WAL within budget.
	queued := make(chan error, 1)
	go func() { queued <- chunk() }()
	if _, err := reader.ExecContext(ctx, `ROLLBACK`); err != nil {
		t.Fatal(err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-queued; err != nil {
		t.Fatal(err)
	}
	<-held

	mu.Lock()
	defer mu.Unlock()
	for i, size := range starts {
		if size > budget {
			t.Errorf("background chunk %d started with a %d-byte WAL, over the %d-byte budget", i, size, budget)
		}
	}
	if peak > bound {
		t.Errorf("WAL reached %d bytes; budget %d plus one chunk is %d", peak, budget, bound)
	}
}

// measuredWAL is the size of gate's WAL. A measure that fails fails the
// test with the WAL's name and the error; it is safe in any goroutine.
func measuredWAL(t testing.TB, gate *writeGate) int64 {
	t.Helper()
	size, err := gate.walSize()
	if err != nil {
		t.Errorf("the WAL %q is not measured: %v", gate.walPath(), err)
	}
	return size
}

// walHoldOf is closed when the gate's hold on chunk turns ends, nil when
// there is no hold.
func walHoldOf(g *writeGate) chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.walHold == nil {
		return nil
	}
	return g.walHold.done
}

// The tests below hold chunk turns on purpose and check what a hold may and
// may not keep. Every wait is for a state of the gate; none is for time.

const holdBudget = 1 << 20

// holdRows writes about 2.4 MiB of pages, more than holdBudget.
const holdRows = `INSERT INTO hold_rows(v) WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<600) SELECT zeroblob(3000) FROM n`

// holdState reads the gate's hold: whether chunk turns are held, how many
// chunk writers wait for the WAL, and whether the reclaimer has tried after
// every event so far, so that it waits for the next one.
func holdState(g *writeGate) (held bool, waiting int, settled bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.walHold == nil {
		return false, 0, false
	}
	return true, g.walHold.waiting, g.walHold.settled == g.walEvents.Load()
}

func holdCount(g *writeGate) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.walHolds
}

// awaitHold waits until the hold that has begun has waiting chunk writers
// and the reclaimer waits for an event. Without a hold there is nothing to
// wait for: it fails at once, as it does if the hold ends meanwhile.
func awaitHold(t *testing.T, g *writeGate, waiting int) {
	t.Helper()
	hold := walHoldOf(g)
	if hold == nil {
		t.Fatalf("chunk turns are not held, with a WAL of %d bytes and a %d-byte budget", measuredWAL(t, g), g.walBudget.Load())
	}
	for {
		if held, n, settled := holdState(g); held && n == waiting && settled {
			return
		}
		select {
		case <-hold:
			t.Fatalf("the hold ended before %d chunk writers waited for it", waiting)
		default:
		}
		runtime.Gosched()
	}
}

// awaitReclaimerExit returns once the gate has no hold and its reclaimer
// has exited. Call it after the gate's pools have closed, which ends the
// hold: a hold the test left running then ends, and logs, before the next
// test begins, not during it.
func awaitReclaimerExit(g *writeGate) {
	g.mu.Lock()
	for g.reclaiming || g.walHold != nil {
		g.mu.Unlock()
		runtime.Gosched()
		g.mu.Lock()
	}
	g.mu.Unlock()
}

// openHoldDB opens a database with a hold_rows table, a WAL budget of
// holdBudget and an empty WAL followed by one commit, so that a reader that
// begins now reads a snapshot in the WAL.
func openHoldDB(t *testing.T) (*sql.DB, *writeGate, string) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	db, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	gate := gateOfDB(ctx, db)
	t.Cleanup(func() {
		db.Close()
		awaitReclaimerExit(gate)
	})
	gate.walBudget.Store(holdBudget)
	if _, err := db.ExecContext(ctx, `CREATE TABLE hold_rows(id INTEGER PRIMARY KEY, v BLOB NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if err := CheckpointFull(ctx, db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO hold_rows(v) VALUES (zeroblob(10))`); err != nil {
		t.Fatal(err)
	}
	return db, gate, filepath.Join(dir, "ether.db")
}

func holdChunk(ctx context.Context, db *sql.DB) error {
	return RunChunkTx(ctx, db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO hold_rows(v) WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<32) SELECT zeroblob(3000) FROM n`)
		return err
	})
}

// holdBehind runs chunks until chunk turns are held. Nothing checkpoints
// before a hold begins, so every chunk makes the WAL longer, and the chunk
// that takes it over the budget begins the hold as its turn ends. It fails
// at the first chunk that breaks either.
func holdBehind(t *testing.T, db *sql.DB, gate *writeGate) {
	t.Helper()
	budget := gate.walBudget.Load()
	last := measuredWAL(t, gate)
	for i := 1; ; i++ {
		if err := holdChunk(context.Background(), db); err != nil {
			t.Fatal(err)
		}
		if held, _, _ := holdState(gate); held {
			return
		}
		size := measuredWAL(t, gate)
		if size <= last {
			t.Fatalf("the WAL %s measures %d bytes after chunk %d, %d before it: its size is not measured", gate.walPath(), size, i, last)
		}
		if size > budget {
			t.Fatalf("chunk %d left a WAL of %d bytes, over the %d-byte budget, and chunk turns are not held", i, size, budget)
		}
		last = size
	}
}

// pinSnapshot begins a read on a connection of the read/write pool that
// keeps the WAL from being truncated until end is called.
func pinSnapshot(t *testing.T, db *sql.DB) (end func()) {
	t.Helper()
	ctx := context.Background()
	reader, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reader.ExecContext(ctx, `BEGIN`); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM hold_rows`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return func() {
		if _, err := reader.ExecContext(ctx, `ROLLBACK`); err != nil {
			t.Fatal(err)
		}
		if err := reader.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// pinOutside begins a read on a connection outside the store's pools, as
// the integrity check and another process do.
func pinOutside(t *testing.T, path string) (end func()) {
	t.Helper()
	outside, err := sql.Open("sqlite", integrityReaderDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	outside.SetMaxOpenConns(1)
	rows, err := outside.QueryContext(context.Background(), `SELECT id FROM hold_rows`)
	if err != nil {
		t.Fatal(err)
	}
	if !rows.Next() {
		t.Fatal("no row to hold a snapshot on")
	}
	return func() {
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		if err := outside.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func swapMigrations(t *testing.T, ms ...migration) {
	t.Helper()
	regMu.Lock()
	saved := migrations
	migrations = append([]migration(nil), ms...)
	regMu.Unlock()
	t.Cleanup(func() { regMu.Lock(); migrations = saved; regMu.Unlock() })
}

func addMigrations(ms ...migration) {
	regMu.Lock()
	migrations = append(migrations, ms...)
	regMu.Unlock()
}

// holdLibrary makes a database at dir to upgrade: a hold_rows table with
// one row, closed. Its file is not 0600, which the darwin clone refuses; no
// filesystem of ext4, NTFS or most NAS volumes can clone it at all. So an
// online upgrade of it is fenced, wherever the filesystem cannot clone.
func holdLibrary(t *testing.T) (dir string, gate *writeGate) {
	t.Helper()
	ctx := context.Background()
	dir = t.TempDir()
	path := filepath.Join(dir, "ether.db")
	swapMigrations(t, migration{component: "hold", version: 1, registered: true,
		sql: `CREATE TABLE hold_rows(id INTEGER PRIMARY KEY, v BLOB NOT NULL)`})
	db, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO hold_rows(v) VALUES (zeroblob(10))`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o700); err != nil {
		t.Fatal(err)
	}
	gate = gateFor(sqliteFileURI(path))
	gate.walBudget.Store(holdBudget)
	// After the test's own deferred closes of the databases it opens.
	t.Cleanup(func() { awaitReclaimerExit(gate) })
	return dir, gate
}

func openAsServer(ctx context.Context, dir string, online bool) (*sql.DB, error) {
	db, _, err := OpenWith(ctx, Options{DataDir: dir, OnlineUpgrade: online, DeferMigrationScan: online,
		DeferPlannerStats: true, Logger: quietLog()})
	return db, err
}

type snapshotWaitContext struct {
	context.Context
	entered func()
}

func (c snapshotWaitContext) Done() <-chan struct{} {
	c.entered()
	return c.Context.Done()
}

// bulkWaitContext reports a writer that stands in the snapshot wait. The
// database asks a context for Done earlier too, and a copy that ends before the
// writer has reached the wait doesn't stop it. A call from the wait itself comes
// after the writer has the signal that ends it.
type bulkWaitContext struct {
	context.Context
	entered func()
}

func (c bulkWaitContext) Done() <-chan struct{} {
	calls := make([]uintptr, 8)
	frames := runtime.CallersFrames(calls[:runtime.Callers(2, calls)])
	for {
		frame, more := frames.Next()
		if strings.HasSuffix(frame.Function, ".(*writeGate).waitSnapshotWAL") {
			c.entered()
		}
		if !more {
			return c.Context.Done()
		}
	}
}

func TestSnapshotWALPausesBulkWriters(t *testing.T) {
	for _, outcome := range []string{"publish", "copy fails", "stop and restart"} {
		t.Run(outcome, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			dir, gate := holdLibrary(t)
			addMigrations(migration{component: "hold", version: 2, registered: true,
				sql: `CREATE TABLE small_upgrade(id INTEGER PRIMARY KEY)`})
			db, err := openAsServer(ctx, dir, true)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if !UpgradeSnapshotPending(ctx, db) {
				t.Fatal("fixture did not install the snapshot fence")
			}
			if size := measuredWAL(t, gate); size > holdBudget {
				t.Fatalf("WAL already exceeds the budget: %d bytes", size)
			}
			if err := WaitWALBudget(WithSQLiteBackgroundWriter(ctx), db); err != nil {
				t.Fatalf("background bulk writer paused under budget: %v", err)
			}
			if _, err := db.ExecContext(ctx, holdRows); err != nil {
				t.Fatal(err)
			}
			if size := measuredWAL(t, gate); size <= holdBudget {
				t.Fatalf("fixture did not exceed the budget: %d bytes", size)
			}
			if err := WaitWALBudget(WithSQLiteBackgroundWriter(ctx), db); err != nil {
				t.Fatalf("background writer waited before the copy started: %v", err)
			}
			if _, err := db.ExecContext(BulkMaintenanceWrite(ctx), `INSERT INTO small_upgrade VALUES (0)`); err != nil {
				t.Fatalf("maintenance waited before the copy started: %v", err)
			}
			if outcome == "copy fails" {
				// The copy cannot remove or replace this nonempty directory.
				tmp := filepath.Join(dir, "ether.db"+PreMigrateSuffix+".tmp")
				if err := os.MkdirAll(filepath.Join(tmp, "obstruction"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			// Pause the real copier on entry to SQLite after it has published
			// the wait signal. Its context is independent of the writers'.
			copyCtx, cancelCopy := context.WithCancel(ctx)
			defer cancelCopy()
			copyStarted, releaseCopy := make(chan struct{}), make(chan struct{})
			unblockCopy := sync.OnceFunc(func() { close(releaseCopy) })
			defer unblockCopy()
			copyResult := make(chan error, 1)
			copyWait := snapshotWaitContext{copyCtx, sync.OnceFunc(func() {
				close(copyStarted)
				<-releaseCopy
			})}
			go func() { copyResult <- FinishUpgradeSnapshot(copyWait, db) }()
			select {
			case <-copyStarted:
				if gate.snapshot.Load().copying.Load() == nil {
					t.Fatal("copier has not published its wait signal")
				}
			case err := <-copyResult:
				t.Fatalf("copy returned before writers could observe it: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}

			// Both entry points must wait before they can take a writer turn.
			start := func(run func(context.Context) error) <-chan error {
				t.Helper()
				entered, result := make(chan struct{}), make(chan error, 1)
				wait := bulkWaitContext{ctx, sync.OnceFunc(func() { close(entered) })}
				go func() { result <- run(wait) }()
				select {
				case <-entered:
				case err := <-result:
					t.Fatalf("background writer did not wait: %v", err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				return result
			}
			bulk := start(func(ctx context.Context) error { return WaitWALBudget(WithSQLiteBackgroundWriter(ctx), db) })
			chunk := start(func(ctx context.Context) error {
				return RunChunkTx(ctx, db, func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `INSERT INTO small_upgrade VALUES (2)`)
					return err
				})
			})
			cleanup := start(func(ctx context.Context) error {
				_, err := db.ExecContext(BulkMaintenanceWrite(ctx), `DELETE FROM small_upgrade WHERE id=0`)
				return err
			})
			if err := WaitWALBudget(ctx, db); err != nil {
				t.Fatalf("foreground writer paused: %v", err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO small_upgrade VALUES (1)`); err != nil {
				t.Fatalf("foreground write while both background writers wait: %v", err)
			}
			before := measuredWAL(t, gate)
			if n := holdCount(gate); n != 0 {
				t.Fatalf("%d checkpoint holds began before the fence came down", n)
			}
			for _, result := range []<-chan error{bulk, chunk, cleanup} {
				select {
				case err := <-result:
					t.Fatalf("background writer returned before the copy ended: %v", err)
				default:
				}
			}

			var wantErr error
			if outcome == "stop and restart" {
				cancelCopy()
				wantErr = context.Canceled
			}
			unblockCopy()
			select {
			case err := <-copyResult:
				if !errors.Is(err, wantErr) {
					t.Fatalf("snapshot copy returned %v, wanted %v", err, wantErr)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			for _, result := range []<-chan error{bulk, chunk, cleanup} {
				select {
				case err := <-result:
					if !errors.Is(err, wantErr) {
						t.Fatalf("background writer returned %v, wanted %v", err, wantErr)
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			checkDB, wantSum := db, 3
			if wantErr != nil {
				if ctx.Err() != nil || !UpgradeSnapshotPending(ctx, db) || measuredWAL(t, gate) != before {
					t.Fatal("cancelling only the copier must preserve the fence and stop waiting bulk writes")
				}
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
				reopened, err := openAsServer(ctx, dir, true)
				if err != nil {
					t.Fatal(err)
				}
				defer reopened.Close()
				if err := FinishUpgradeSnapshot(ctx, reopened); err != nil {
					t.Fatal(err)
				}
				if err := WaitWALBudget(WithSQLiteBackgroundWriter(ctx), reopened); err != nil {
					t.Fatal(err)
				}
				checkDB, wantSum = reopened, 1
			}
			if UpgradeSnapshotPending(ctx, checkDB) {
				t.Fatal("snapshot fence remains after the copy ended")
			}
			if after := measuredWAL(t, gate); after >= before || after > holdBudget {
				t.Fatalf("WAL should shrink below budget: before=%d after=%d", before, after)
			}
			var rows, sum int
			if err := checkDB.QueryRowContext(ctx, `SELECT COUNT(*), SUM(id) FROM small_upgrade`).Scan(&rows, &sum); err != nil || rows != 2 || sum != wantSum {
				t.Fatalf("rows = %d, sum = %d, want 2 rows and sum %d: %v", rows, sum, wantSum, err)
			}
		})
	}
}

// Under the pre-migrate snapshot fence nothing checkpoints, so no hold may
// begin: nothing could end it before the fence comes down, and the fence
// comes down only after the open returns. A server whose migrations, or
// the WAL a restart finds, are over the budget still starts.
func TestWALHoldNeverUnderSnapshotFence(t *testing.T) {
	ctx := context.Background()
	t.Run("chunk under the fence", func(t *testing.T) {
		db, gate, _ := openHoldDB(t)
		gate.snapshot.Store(&fencedSnapshot{})
		defer gate.snapshot.Store(nil)
		if err := RunChunkTx(ctx, db, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, holdRows)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if size := measuredWAL(t, gate); size <= holdBudget {
			t.Fatalf("WAL %s of %d bytes is within the %d-byte budget; the test proves nothing", gate.walPath(), size, holdBudget)
		}
		if n := holdCount(gate); n != 0 {
			t.Fatalf("%d holds began under the fence", n)
		}
	})
	t.Run("migrations of a fenced upgrade", func(t *testing.T) {
		dir, gate := holdLibrary(t)
		addMigrations(
			migration{component: "hold", version: 2, registered: true, sql: holdRows},
			migration{component: "hold", version: 3, registered: true, sql: `CREATE TABLE hold_later(id INTEGER PRIMARY KEY)`},
		)
		db, err := openAsServer(ctx, dir, true)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if !UpgradeSnapshotPending(ctx, db) {
			t.Skip("the filesystem cloned the database file; the upgrade was not fenced")
		}
		if size := measuredWAL(t, gate); size <= holdBudget {
			t.Fatalf("WAL %s of %d bytes is within the %d-byte budget; the test proves nothing", gate.walPath(), size, holdBudget)
		}
		if n := holdCount(gate); n != 0 {
			t.Fatalf("%d holds began during the open", n)
		}
		if err := FinishUpgradeSnapshot(ctx, db); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("restart during the fenced copy", func(t *testing.T) {
		dir, gate := holdLibrary(t)
		addMigrations(migration{component: "hold", version: 2, registered: true,
			sql: `CREATE INDEX hold_rows_v ON hold_rows(v)`})
		first, err := openAsServer(ctx, dir, true)
		if err != nil {
			t.Fatal(err)
		}
		if !UpgradeSnapshotPending(ctx, first) {
			first.Close()
			t.Skip("the filesystem cloned the database file; the upgrade was not fenced")
		}
		// Clients write while the copy is written, and the server stops
		// before it is done. The fence's own connection keeps the WAL.
		if _, err := first.ExecContext(ctx, holdRows); err != nil {
			t.Fatal(err)
		}
		if err := first.Close(); err != nil {
			t.Fatal(err)
		}
		if size := measuredWAL(t, gate); size <= holdBudget {
			t.Fatalf("WAL %s of %d bytes is within the %d-byte budget; the test proves nothing", gate.walPath(), size, holdBudget)
		}
		db, err := openAsServer(ctx, dir, true)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if n := holdCount(gate); n != 0 {
			t.Fatalf("%d holds began", n)
		}
		if err := FinishUpgradeSnapshot(ctx, db); err != nil {
			t.Fatal(err)
		}
	})
}

// The open path writes the migrated WAL back itself (CheckpointFull), which
// fails the open if another checkpoint runs, so no reclaimer may start
// there: migrations are not chunks, and no hold begins in maintenance mode.
// One that is running ends when maintenance begins.
func TestWALHoldNeverInOpenOrMaintenance(t *testing.T) {
	ctx := context.Background()
	t.Run("open with migrations over the budget", func(t *testing.T) {
		dir, gate := holdLibrary(t)
		addMigrations(migration{component: "hold", version: 2, registered: true, sql: holdRows})
		db, err := openAsServer(ctx, dir, false)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if n := holdCount(gate); n != 0 {
			t.Fatalf("%d holds began during the open", n)
		}
	})
	t.Run("chunk in maintenance mode", func(t *testing.T) {
		db, gate, _ := openHoldDB(t)
		gate.beginMaintenance(time.Now().Add(time.Hour))
		defer gate.endMaintenance()
		if err := RunChunkTx(ctx, db, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, holdRows)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if size := measuredWAL(t, gate); size <= holdBudget {
			t.Fatalf("WAL %s of %d bytes is within the %d-byte budget; the test proves nothing", gate.walPath(), size, holdBudget)
		}
		if n := holdCount(gate); n != 0 {
			t.Fatalf("%d holds began in maintenance mode", n)
		}
	})
	t.Run("maintenance ends a running hold", func(t *testing.T) {
		db, gate, _ := openHoldDB(t)
		end := pinSnapshot(t, db)
		defer end()
		holdBehind(t, db, gate)
		queued := make(chan error, 1)
		go func() { queued <- holdChunk(ctx, db) }()
		awaitHold(t, gate, 1)
		gate.beginMaintenance(time.Now().Add(time.Hour))
		defer gate.endMaintenance()
		if err := <-queued; err != nil {
			t.Fatal(err)
		}
		if held, _, _ := holdState(gate); held {
			t.Fatal("chunk turns are held in maintenance mode")
		}
		gate.mu.Lock()
		for gate.reclaiming {
			gate.mu.Unlock()
			runtime.Gosched()
			gate.mu.Lock()
		}
		gate.mu.Unlock()
	})
}

// A chunk that waits for the WAL holds no admission slot and no place in
// the writer queue, so other background writers are admitted and go on.
func TestWALHoldKeepsNoAdmissionSlot(t *testing.T) {
	ctx := context.Background()
	t.Run("waiting chunks", func(t *testing.T) {
		db, gate, _ := openHoldDB(t)
		end := pinSnapshot(t, db)
		holdBehind(t, db, gate)
		parked := make(chan error, backgroundWriters)
		for range backgroundWriters {
			go func() { parked <- holdChunk(ctx, db) }()
		}
		awaitHold(t, gate, backgroundWriters)
		gate.mu.Lock()
		slots, queued := len(gate.bg), gate.background.Len()
		gate.mu.Unlock()
		if slots != 0 || queued != 0 {
			t.Fatalf("%d chunks wait for the WAL holding %d admission slots and %d places in the writer queue",
				backgroundWriters, slots, queued)
		}
		// Every slot is free: this would wait for the hold otherwise.
		for range backgroundWriters {
			if err := RunBackgroundTx(ctx, db, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `INSERT INTO hold_rows(v) VALUES (zeroblob(10))`)
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
		if held, _, _ := holdState(gate); !held {
			t.Fatal("a small background writer ended the hold; the test proves nothing")
		}
		end()
		for range backgroundWriters {
			if err := <-parked; err != nil {
				t.Fatal(err)
			}
		}
	})
	t.Run("a chunk queued when the hold begins", func(t *testing.T) {
		db, gate, _ := openHoldDB(t)
		end := pinSnapshot(t, db)
		proceed := make(chan struct{})
		first := make(chan error, 1)
		go func() {
			first <- RunChunkTx(ctx, db, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, holdRows); err != nil {
					return err
				}
				<-proceed
				return nil
			})
		}()
		// The first chunk has its turn; the second is admitted and queues.
		for {
			gate.mu.Lock()
			turn := gate.holderChunk
			gate.mu.Unlock()
			if turn {
				break
			}
			runtime.Gosched()
		}
		second := make(chan error, 1)
		go func() { second <- holdChunk(ctx, db) }()
		for {
			gate.mu.Lock()
			queued, slots := gate.background.Len(), len(gate.bg)
			gate.mu.Unlock()
			if queued == 1 && slots == 2 {
				break
			}
			runtime.Gosched()
		}
		// The first chunk's release leaves the WAL over budget: the hold
		// begins and takes the second out of the queue.
		close(proceed)
		if err := <-first; err != nil {
			t.Fatal(err)
		}
		if size := measuredWAL(t, gate); size <= holdBudget {
			t.Fatalf("the first chunk left a WAL %s of %d bytes, within the %d-byte budget: its size is not measured", gate.walPath(), size, holdBudget)
		}
		awaitHold(t, gate, 1)
		gate.mu.Lock()
		slots, queued := len(gate.bg), gate.background.Len()
		gate.mu.Unlock()
		if slots != 0 || queued != 0 {
			t.Fatalf("the chunk that waits for the WAL keeps %d admission slots and %d places in the writer queue", slots, queued)
		}
		end()
		if err := <-second; err != nil {
			t.Fatal(err)
		}
	})
}

// A reader on a read-only pool of the file ends with an event. A reader
// outside every pool of this process ends without one: the runtime
// checkpointer's next pass is what ends that hold.
func TestWALHoldEndsAfterReadersOutsidePool(t *testing.T) {
	ctx := context.Background()
	t.Run("read-only pool", func(t *testing.T) {
		db, gate, path := openHoldDB(t)
		ro, err := OpenSQLiteReader(path, 1)
		if err != nil {
			t.Fatal(err)
		}
		defer ro.Close()
		rows, err := ro.QueryContext(ctx, `SELECT id FROM hold_rows`)
		if err != nil {
			t.Fatal(err)
		}
		if !rows.Next() {
			t.Fatal("no row to hold a snapshot on")
		}
		holdBehind(t, db, gate)
		queued := make(chan error, 1)
		go func() { queued <- holdChunk(ctx, db) }()
		awaitHold(t, gate, 1)
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		if err := <-queued; err != nil {
			t.Fatal(err)
		}
	})
	t.Run("runtime checkpointer", func(t *testing.T) {
		db, gate, path := openHoldDB(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		end := sync.OnceFunc(pinOutside(t, path))
		defer end()
		holdBehind(t, db, gate)
		queued := make(chan error, 1)
		go func() {
			queued <- RunChunkTx(ctx, db, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `INSERT INTO hold_rows(id,v) VALUES (10001,x'abcd')`)
				return err
			})
		}()
		awaitHold(t, gate, 1)
		// Foreground writes still commit while the chunk waits for the
		// WAL. Let the reclaimer settle after that writer's event.
		if _, err := db.ExecContext(ctx, `INSERT INTO hold_rows(id,v) VALUES (10000,x'cafe')`); err != nil {
			t.Fatal(err)
		}
		awaitHold(t, gate, 1)
		end()
		// Nothing has happened that the reclaimer hears of.
		if held, n, settled := holdState(gate); !held || n != 1 || !settled {
			t.Fatalf("after the reader ended: held=%v waiting=%d settled=%v", held, n, settled)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			RunCheckpointer(ctx, db, nil, func(err error) { t.Errorf("runtime checkpoint: %v", err) })
		}()
		defer func() { cancel(); <-done }()
		if err := <-queued; err != nil {
			t.Fatal(err)
		}
		if held, _, _ := holdState(gate); held {
			t.Fatal("the chunk finished with the WAL hold still in place")
		}
		if size := measuredWAL(t, gate); size > holdBudget {
			t.Fatalf("WAL after the queued chunk committed: %d bytes, budget %d", size, holdBudget)
		}
		if got := onlineCount(t, db, `SELECT COUNT(*) FROM hold_rows WHERE (id=10000 AND v=x'cafe') OR (id=10001 AND v=x'abcd')`); got != 2 {
			t.Fatalf("read back %d of the 2 writes across the WAL hold", got)
		}
	})
}

// walLogCount counts the WAL hold's log records by message and by the WAL
// they name, so that a test counts only its own gate's lines: the default
// logger is process-wide, and a hold of another database may log while
// this test runs.
type walLogCount struct {
	mu   sync.Mutex
	recs []walLogRecord
}

type walLogRecord struct{ msg, wal, reader string }

func (h *walLogCount) Enabled(_ context.Context, level slog.Level) bool {
	return level >= slog.LevelInfo
}
func (h *walLogCount) Handle(_ context.Context, r slog.Record) error {
	rec := walLogRecord{msg: r.Message}
	r.Attrs(func(a slog.Attr) bool {
		switch a.Key {
		case "wal":
			rec.wal = a.Value.String()
		case "reader":
			rec.reader = a.Value.String()
		}
		return true
	})
	h.mu.Lock()
	h.recs = append(h.recs, rec)
	h.mu.Unlock()
	return nil
}
func (h *walLogCount) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *walLogCount) WithGroup(string) slog.Handler      { return h }

// count counts the lines with the prefix that gate logged.
func (h *walLogCount) count(gate *writeGate, prefix string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, rec := range h.recs {
		if rec.wal == gate.walPath() && strings.HasPrefix(rec.msg, prefix) {
			n++
		}
	}
	return n
}

func countLogs(t *testing.T) *walLogCount {
	h := &walLogCount{}
	prev := slog.Default()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return h
}

func TestWALHoldWarningNamesAnAnnouncedBackup(t *testing.T) {
	logs := countLogs(t)
	db, gate, _ := openHoldDB(t)
	endRead := BeginLongRead(db, BackupRead)
	defer endRead()
	defer pinSnapshot(t, db)()
	holdBehind(t, db, gate)
	awaitHold(t, gate, 0)
	gate.mu.Lock()
	hold := gate.walHold
	hold.began = time.Now().Add(-walHoldReportAfter)
	gate.mu.Unlock()
	for range 2 {
		gate.reportStuckHold(hold, hold.copied, measuredWAL(t, gate), nil)
	}
	if got := logs.count(gate, "store: a reader has kept"); got != 1 {
		t.Fatalf("got %d reader warnings, want 1", got)
	}
	logs.mu.Lock()
	defer logs.mu.Unlock()
	for _, rec := range logs.recs {
		if rec.wal == gate.walPath() && strings.HasPrefix(rec.msg, "store: a reader has kept") && rec.reader != BackupRead {
			t.Fatalf("warning reader = %q, want %q", rec.reader, BackupRead)
		}
	}
}

// Copies that come further each time are not stopped by a reader. The log says so, and
// nobody is told to look for one. Copies that end at the same frame are.
func TestCommitsDuringEveryCopyAreNoReader(t *testing.T) {
	logs := countLogs(t)
	db, gate, _ := openHoldDB(t)
	reports := make(chan WALHoldReport, 4)
	defer SetWALHoldReporter(t.Context(), db, func(r WALHoldReport) { reports <- r })()
	defer pinSnapshot(t, db)()
	holdBehind(t, db, gate)
	awaitHold(t, gate, 0)
	gate.mu.Lock()
	hold := gate.walHold
	hold.began, hold.copied, hold.advanced = time.Now().Add(-walHoldReportAfter), 50, time.Time{}
	gate.mu.Unlock()
	const commits, reader = "store: commits during every copy", "store: a reader has kept"
	for _, copied := range []int{100, 200, 300, 300} {
		gate.reportStuckHold(hold, copied, measuredWAL(t, gate), nil)
	}
	if n, m := logs.count(gate, commits), logs.count(gate, reader); n != 1 || m != 0 || len(reports) != 0 {
		t.Fatalf("%d lines about commits, %d about a reader, %d reports", n, m, len(reports))
	}
	gate.mu.Lock()
	hold.advanced = hold.advanced.Add(-reclaimTailWait)
	gate.mu.Unlock()
	gate.reportStuckHold(hold, 300, measuredWAL(t, gate), nil)
	if n := logs.count(gate, reader); n != 1 || len(reports) != 1 {
		t.Fatalf("a reader keeps it: %d lines, %d reports", n, len(reports))
	}
}

type failingCheckpointConn struct {
	driver.Conn
	attempts *atomic.Int64
}

var errCheckpointDisk = errors.New("database or disk is full (injected)")

func (c failingCheckpointConn) Prepare(query string) (driver.Stmt, error) {
	if strings.Contains(query, "wal_checkpoint(PASSIVE)") {
		c.attempts.Add(1)
		return nil, errCheckpointDisk
	}
	return c.Conn.Prepare(query)
}

// A checkpoint that fails (a full disk, an I/O error) is no event: the
// reclaimer tries once for each event from somebody else, and the first
// failure of a hold is logged once. A hold logs one line as it begins.
func TestWALHoldFailedReclaimWaitsForAnEvent(t *testing.T) {
	logs := countLogs(t)
	db, gate, _ := openHoldDB(t)
	pool := sqlitePoolOf(db)
	var attempts atomic.Int64
	open := pool.open
	pool.open = func(ctx context.Context) (*sqliteConn, error) {
		sc, err := open(ctx)
		if err == nil {
			sc.inner = failingCheckpointConn{Conn: sc.inner, attempts: &attempts}
		}
		return sc, err
	}
	pool.closeIdle()
	holdBehind(t, db, gate)
	awaitHold(t, gate, 0)
	// Settled: it waits, so it did not wake itself.
	before := attempts.Load()
	if before == 0 {
		t.Fatal("the reclaimer never tried")
	}
	const events = 5
	for i := range events {
		gate.kickReclaim()
		for {
			if _, _, settled := holdState(gate); settled {
				break
			}
			runtime.Gosched()
		}
		if got := attempts.Load(); got != before+int64(i)+1 {
			t.Fatalf("%d attempts after %d events, want %d", got, i+1, before+int64(i)+1)
		}
	}
	if n := logs.count(gate, "store: the write-ahead log is over its budget"); n != 1 {
		t.Errorf("%d lines for the hold beginning, want 1", n)
	}
	if n := logs.count(gate, "store: could not truncate the write-ahead log"); n != 1 {
		t.Errorf("%d lines for %d failed attempts, want 1", n, attempts.Load())
	}
}

// Closing the pool ends the hold and the reclaimer, which then holds no
// connection, even while a reader outside the pool still keeps the WAL.
// The hold logs one line as it ends.
func TestWALHoldEndsWithItsPool(t *testing.T) {
	logs := countLogs(t)
	db, gate, path := openHoldDB(t)
	pool := sqlitePoolOf(db)
	end := pinOutside(t, path)
	defer end()
	holdBehind(t, db, gate)
	awaitHold(t, gate, 0)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	gate.mu.Lock()
	for gate.reclaiming {
		gate.mu.Unlock()
		runtime.Gosched()
		gate.mu.Lock()
	}
	held := gate.walHold != nil
	gate.mu.Unlock()
	pool.mu.Lock()
	live := pool.live
	pool.mu.Unlock()
	if held || live != 0 {
		t.Fatalf("after the pool closed: held=%v, %d connections open", held, live)
	}
	if n := logs.count(gate, "store: background chunk writers resumed"); n != 1 {
		t.Errorf("%d lines for the hold ending, want 1", n)
	}
}
