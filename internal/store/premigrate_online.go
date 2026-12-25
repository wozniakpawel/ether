package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"modernc.org/sqlite"

	"github.com/braedonsaunders/ether/internal/datafs"
	"github.com/braedonsaunders/ether/internal/livestat"
)

// The fenced pre-migrate snapshot.
//
// A snapshot from before an upgrade used to be a copy made before the first
// migration: 55 seconds for a 9.6 GB database, in proportion to its size, all
// of it before the server listened. Where the filesystem can clone the file
// that copy is still taken at once, because a clone costs nothing. Elsewhere
// an online upgrade fences the file instead:
//
//  1. The open checkpoints the WAL into the main file and, holding the
//     exclusive lock, records what that file looks like in the recovery
//     marker. The main file is now the whole database from before the
//     upgrade.
//  2. From then on nothing in this process checkpoints (walCheckpoint
//     refuses while the fence is up) and one extra connection stays open so
//     that closing the pool cannot checkpoint either. Migrations and every
//     later write live in the WAL; the main file does not change.
//  3. After the server listens, FinishUpgradeSnapshot copies the main file
//     through a read-only connection that ignores the WAL, verifies that
//     the file still matches the marker, publishes the copy as the
//     pre-migrate snapshot and takes the fence down.
//
// The fence survives a crash and a restart: the marker is durable before
// the first migration writes, a start that finds it puts the fence back
// before it opens the pool, and the copy starts again. Upgrade backfills
// and index builds wait for the copy. Other bulk work yields between
// batches once the WAL crosses its budget. Clients can keep writing.
//
// What it cannot survive is another program checkpointing the file first: an
// older Ether started on the database before the copy finished, or a tool.
// The copier notices that the file no longer matches the marker and gives the
// snapshot up with a warning, as a snapshot that could not be written always
// has. The older version keeps running on the upgraded schema, as it does
// after any upgrade.
const snapshotCopying = "copying pre-migrate snapshot\n"

type fencedSnapshot struct {
	path    string
	mark    string
	copying atomic.Pointer[chan struct{}] // the serving copier's completion signal
	gone    chan struct{}                 // closed when the fence comes down
	mu      sync.Mutex                    // one copier
	hold    *sql.DB
}

func newFencedSnapshot(path, mark string) *fencedSnapshot {
	return &fencedSnapshot{path: path, mark: mark, gone: make(chan struct{})}
}

func (g *writeGate) snapshotFenced() bool {
	return g != nil && g.snapshot.Load() != nil
}

var errSnapshotImageLost = errors.New("the database file changed before the copy from before the upgrade was complete")

// snapshotImage describes the main database file: its size and modification
// time and three header fields a checkpoint of migrated pages changes.
func snapshotImage(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, st os.FileInfo) (string, error) {
	var cookie, pages, free int64
	for pragma, value := range map[string]*int64{"schema_version": &cookie, "page_count": &pages, "freelist_count": &free} {
		if err := q.QueryRowContext(ctx, `PRAGMA `+pragma).Scan(value); err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("%d %d %d %d %d", st.Size(), st.ModTime().UnixNano(), cookie, pages, free), nil
}

// fenceInterruptedSnapshot runs before the pool opens. A marker left by a
// start that did not finish its copy puts the fence back, so that nothing
// this process does can write to the main file first.
func fenceInterruptedSnapshot(path string) *writeGate {
	state, err := os.ReadFile(path + PreMigrateSuffix + preMigrateIncomplete)
	if err != nil || !strings.HasPrefix(string(state), snapshotCopying) {
		return nil
	}
	gate := gateFor(sqliteFileURI(path))
	if gate == nil {
		return nil
	}
	if gate.snapshot.Load() == nil {
		gate.snapshot.Store(newFencedSnapshot(path, string(state)))
	}
	return gate
}

// holdOpen keeps one connection to the fenced file open. SQLite checkpoints
// when the last connection to a database closes; with this one open, closing
// the pool during the copy leaves the WAL, and the main file, as they are.
func (f *fencedSnapshot) holdOpen(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.hold != nil {
		return nil
	}
	hold, err := sql.Open("sqlite", sqliteFileURI(f.path)+"?mode=rw&cache=private&_pragma=busy_timeout(10000)&_pragma=wal_autocheckpoint(0)")
	if err != nil {
		return err
	}
	hold.SetMaxOpenConns(1)
	var objects int
	if err := hold.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_schema`).Scan(&objects); err != nil {
		hold.Close()
		return err
	}
	f.hold = hold
	return nil
}

// copy writes the fenced main file to tmp and verifies, before and after,
// that it is still the file the marker describes.
func (f *fencedSnapshot) copy(ctx context.Context, tmp string, yield *snapshotYield) error {
	src, err := sql.Open("sqlite", sqliteFileURI(f.path)+"?mode=ro&immutable=1")
	if err != nil {
		return err
	}
	defer src.Close()
	src.SetMaxOpenConns(1)
	conn, err := src.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	want := strings.TrimSuffix(strings.TrimPrefix(f.mark, snapshotCopying), "\n")
	unchanged := func() error {
		st, err := livestat.Stat(f.path)
		if err != nil {
			return err
		}
		image, err := snapshotImage(ctx, conn, st)
		if err != nil {
			return err
		}
		if image != want {
			return errSnapshotImageLost
		}
		return nil
	}
	if err := unchanged(); err != nil {
		return err
	}
	file, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	err = conn.Raw(func(raw any) (err error) {
		source, ok := raw.(interface {
			NewBackup(string) (*sqlite.Backup, error)
		})
		if !ok {
			return fmt.Errorf("unexpected SQLite backup connection %T", raw)
		}
		backup, err := source.NewBackup(sqliteFileURI(tmp) + "?mode=rw&cache=private")
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, backup.Finish()) }()
		for {
			if err := yield.wait(ctx); err != nil {
				return err
			}
			start := time.Now()
			more, err := backup.Step(snapshotStepPages)
			yield.last = time.Since(start)
			if err != nil || !more {
				return err
			}
		}
	})
	if err != nil {
		return err
	}
	return unchanged()
}

// snapshotStepPages is how much the copy reads and writes before it looks for
// waiting clients again: 1 MiB of 4 KiB pages.
const snapshotStepPages = 256

const (
	// snapshotSlowStep tells a disk on which the copy is in a client's way. A
	// solid-state drive copies a step in a few milliseconds.
	snapshotSlowStep = 50 * time.Millisecond

	snapshotYieldPoll  = 50 * time.Millisecond
	snapshotYieldStep  = 2 * time.Second  // longest wait before one step
	snapshotYieldTotal = 30 * time.Minute // longest wait of one copy
)

// snapshotYield lets the copy step aside for clients. The copy can take all
// a slow disk has to give, and its idle I/O priority does nothing where the
// limit is a container's. Both bounds make it finish beside a client that
// never stops asking. Where the last step was quick it does not wait at all.
type snapshotYield struct {
	busy   func() bool   // nil: never
	slow   time.Duration // a step this long is slow
	last   time.Duration
	waited time.Duration
}

func (y *snapshotYield) wait(ctx context.Context) error {
	if err := ctx.Err(); err != nil || y.busy == nil || y.last < y.slow || y.waited >= snapshotYieldTotal || !y.busy() {
		return err
	}
	start := time.Now()
	defer func() { y.waited += time.Since(start) }()
	limit := time.NewTimer(min(snapshotYieldStep, snapshotYieldTotal-y.waited))
	defer limit.Stop()
	poll := time.NewTicker(snapshotYieldPoll)
	defer poll.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-limit.C:
			return nil
		case <-poll.C:
			if !y.busy() {
				return nil
			}
		}
	}
}

// UpgradeSnapshotPending reports whether the copy of db's file from before
// an online upgrade is still to be written.
func UpgradeSnapshotPending(ctx context.Context, db *sql.DB) bool {
	return gateOfDB(ctx, db).snapshotFenced()
}

// UpgradeSnapshotGone returns a channel that is closed once no copy of db's
// file from before an online upgrade is left to write: it is written, was
// given up, or none was needed. Work that starts by itself and writes or reads
// much begins only then. Beside the copy both take several times as long on an
// ordinary disk, and what clients want to store waits for both.
func UpgradeSnapshotGone(ctx context.Context, db *sql.DB) <-chan struct{} {
	if gate := gateOfDB(ctx, db); gate != nil {
		if f := gate.snapshot.Load(); f != nil {
			return f.gone
		}
	}
	return noSnapshot
}

var noSnapshot = func() chan struct{} {
	none := make(chan struct{})
	close(none)
	return none
}()

// FinishUpgradeSnapshot writes the pre-migrate snapshot an online upgrade
// fenced, publishes it and lets the upgrade's backfills start. A server calls
// it once it listens. A resting upgrade (RestOnlineUpgrade) copies when its
// rest ends. It returns ctx's error when interrupted, leaving the
// fence for the next start. Any other failure gives the snapshot up, as a
// snapshot that cannot be written never stopped an upgrade, and is logged.
func FinishUpgradeSnapshot(ctx context.Context, db *sql.DB) error {
	return FinishUpgradeSnapshotBeside(ctx, db, nil)
}

// FinishUpgradeSnapshotBeside is FinishUpgradeSnapshot for a server with
// clients: the copy pauses, within bounds, while busy reports one waiting.
func FinishUpgradeSnapshotBeside(ctx context.Context, db *sql.DB, busy func() bool) error {
	gate := gateOfDB(ctx, db)
	if !gate.snapshotFenced() {
		return nil
	}
	return finishFencedSnapshot(ctx, gate, db, []byte(migrationScanPending), &snapshotYield{busy: busy, slow: snapshotSlowStep})
}

func finishFencedSnapshot(ctx context.Context, gate *writeGate, db *sql.DB, marker []byte, yield *snapshotYield) error {
	f := gate.snapshot.Load()
	if f == nil {
		return nil
	}
	dst := f.path + PreMigrateSuffix
	tmp := dst + ".tmp"
	f.mu.Lock()
	defer f.mu.Unlock()
	if gate.snapshot.Load() != f {
		return nil
	}
	// An interrupted fence may be installed before the server listens.
	// No writer can depend on a copy that has yet to start.
	if db != nil {
		done := make(chan struct{})
		f.copying.Store(&done)
		defer func() {
			f.copying.Swap(nil)
			close(done)
		}()
		// Bulk writers already keep to the WAL budget. Nothing changes the
		// main file while it is fenced, however long the copy waits.
		if err := onlineWorkOf(db).awaitRested(ctx); err != nil {
			return err
		}
	}
	start := time.Now()
	_ = os.Remove(tmp)
	// A volume without room for a second copy gives up the snapshot of an
	// earlier upgrade first, as a copy made before listening always has.
	st, err := livestat.Stat(f.path)
	if err == nil {
		var budget int64
		if db != nil {
			budget = gate.walBudget.Load()
		}
		wal := gate.walPath()
		if wal == "" {
			wal = walFileOf(f.path)
		}
		var short bool
		short, err = fencedSnapshotSpace(tmp, wal, st.Size(), budget, datafs.Usage)
		if short {
			_ = os.Remove(dst)
			_ = os.RemoveAll(dst + PreMigrateFilesSuffix)
			_, err = fencedSnapshotSpace(tmp, wal, st.Size(), budget, datafs.Usage)
		}
	}
	if err == nil {
		RunUpgradeIO(func() { err = f.copy(ctx, tmp, yield) })
	}
	published := false
	if err == nil {
		published, err = publishPreMigrate(dst, nil, true, marker)
	}
	if err != nil && ctx.Err() != nil {
		_ = os.Remove(tmp)
		return ctx.Err()
	}
	if err != nil && !published {
		_ = os.Remove(tmp)
		_ = os.RemoveAll(dst + PreMigrateFilesSuffix + ".tmp")
		_ = os.Remove(dst + preMigrateIncomplete)
		storeLog().Warn("store: could not keep a copy of the database from before this upgrade; the upgrade continues without one",
			"path", dst, "err", err)
	} else {
		storeLog().Info("store: wrote pre-migrate snapshot", "path", dst, "method", "background copy", "duration", time.Since(start), "waited_for_clients", yield.waited)
	}
	gate.snapshot.Store(nil)
	close(f.gone)
	// Checkpoints may run again. No hold begins under the fence, so the
	// next chunk is what measures the WAL the copy left behind; this is for
	// a hold that the fence found already there (wal_hold.go).
	gate.kickReclaim()
	if f.hold != nil {
		_ = f.hold.Close()
		f.hold = nil
	}
	if db != nil {
		if p := gate.online.Load(); p != nil {
			p.resume(db)
		}
	}
	return nil
}
