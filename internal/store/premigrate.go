package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/atomicfile"
	"github.com/braedonsaunders/ether/internal/hoststat"
	"github.com/braedonsaunders/ether/internal/livestat"
	"modernc.org/sqlite"
)

// PreMigrateSuffix names the snapshot taken next to a SQLite database before
// pending migrations change its schema (ether.db.pre-migrate.bak). Only the
// newest snapshot is kept (PreMigrateKeep = 1); numbered leftovers from earlier
// releases (.pre-migrate.bak.1, .pre-migrate.bak.2) are removed immediately,
// and the snapshot itself is retired once the migrated database has run cleanly
// for PreMigrateMaxAge. Scheduled backups cover older states. Files the caller
// supplies (the settings and credential key that match the database) are stored
// alongside it in a directory named after it plus PreMigrateFilesSuffix.
//
// PostgreSQL databases get no pre-migrate snapshot; scheduled and manual
// backups (internal/backup) are their only copies.
const (
	PreMigrateSuffix      = ".pre-migrate.bak"
	PreMigrateFilesSuffix = ".files"
	PreMigrateKeep        = 1
	PreMigrateMaxAge      = 7 * 24 * time.Hour
	PreMigrateOlderMaxAge = PreMigrateMaxAge
)

// SnapshotFile is a file stored alongside a pre-migrate snapshot. Name is a
// plain file name; Data is captured by the caller before anything could
// rewrite it.
type SnapshotFile struct {
	Name string
	Data []byte
}

// preMigrateGen names generation n (0 = newest) of the snapshot at dst.
func preMigrateGen(dst string, n int) string {
	if n == 0 {
		return dst
	}
	return fmt.Sprintf("%s.%d", dst, n)
}

func isPreMigrateDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// removeOlderPreMigrate deletes numbered generations (.pre-migrate.bak.1, .2,
// and their .files companions) left by earlier retention policies.
func removeOlderPreMigrate(dst string) {
	dir := filepath.Dir(dst)
	prefix := filepath.Base(dst) + "."
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		rest, ok := strings.CutPrefix(e.Name(), prefix)
		if !ok {
			continue
		}
		rest = strings.TrimSuffix(rest, PreMigrateFilesSuffix)
		if isPreMigrateDigits(rest) {
			_ = os.RemoveAll(filepath.Join(dir, e.Name()))
		}
	}
}

// sweepPreMigrate removes numbered .pre-migrate.bak.* leftovers from earlier
// releases and retires the single .pre-migrate.bak snapshot once the migrated
// database has run cleanly for PreMigrateMaxAge. Call only after quick_check
// passes. Snapshots marked .incomplete
// or needed after rolling back to an older binary (SchemaAhead) are kept.
func sweepPreMigrate(ctx context.Context, db *sql.DB, path string, now time.Time) {
	if path == "" || path == ":memory:" {
		return
	}
	dst := path + PreMigrateSuffix
	removeOlderPreMigrate(dst)
	st, err := os.Stat(dst)
	if err != nil || now.Sub(st.ModTime()) <= PreMigrateMaxAge {
		return
	}
	if _, err := os.Stat(dst + preMigrateIncomplete); !errors.Is(err, fs.ErrNotExist) {
		return
	}
	if db != nil {
		if ahead, err := SchemaAhead(ctx, db); err != nil || len(ahead) > 0 {
			return
		}
	}
	if err := os.Remove(dst); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return
	}
	_ = os.RemoveAll(dst + PreMigrateFilesSuffix)
	storeLog().Info("store: retired pre-migrate snapshot", "path", dst, "age", now.Sub(st.ModTime()).Round(time.Hour))
}

// pendingMigrations counts the migrations in ms a SQLite database has not
// applied yet. A database without schema_migrations is new (or empty) and
// reports none: there is nothing in it to protect.
func pendingMigrations(ctx context.Context, db *sql.DB, ms []migration) (int, error) {
	var tables int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='schema_migrations'`).Scan(&tables); err != nil {
		return 0, err
	}
	if tables == 0 {
		return 0, nil
	}
	rows, err := db.QueryContext(ctx, `SELECT component, version FROM schema_migrations`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	applied := map[string]bool{}
	for rows.Next() {
		var c string
		var v int
		if err := rows.Scan(&c, &v); err != nil {
			return 0, err
		}
		applied[fmt.Sprintf("%s/%d", c, v)] = true
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(applied) == 0 {
		return 0, nil
	}
	// A migration an online upgrade deferred has a progress row until it is
	// recorded. It continues an upgrade whose snapshot was already taken.
	begun, err := begunMigrations(ctx, db)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, m := range ms {
		key := fmt.Sprintf("%s/%d", m.component, m.version)
		if applied[key] || begun[key] {
			continue
		}
		if len(m.sqliteIndexes) != 0 {
			ready, err := sqliteIndexesReady(ctx, db, m.sqliteIndexes)
			if err != nil {
				return 0, err
			}
			if ready {
				continue
			}
		}
		n++
	}
	return n, nil
}

func begunMigrations(ctx context.Context, db *sql.DB) (map[string]bool, error) {
	var tables int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='schema_migration_progress'`).Scan(&tables); err != nil || tables == 0 {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT component, version FROM schema_migration_progress`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	begun := map[string]bool{}
	for rows.Next() {
		var c string
		var v int
		if err := rows.Scan(&c, &v); err != nil {
			return nil, err
		}
		begun[fmt.Sprintf("%s/%d", c, v)] = true
	}
	return begun, rows.Err()
}

// preMigrateIncomplete marks a snapshot whose migration run has not finished
// yet. While it exists the snapshot is not retaken: after a failed migration
// the database is partly migrated (each migration commits on its own), and
// the copy from before the upgrade is the one worth keeping.
const preMigrateIncomplete = ".incomplete"

// copyUpgradeSnapshot falls back to reading committed pages through SQLite,
// including the WAL. On small hosts copy in page order instead of rebuilding
// indexes with VACUUM INTO. Use the compact path when space is tight.
func copyUpgradeSnapshot(ctx context.Context, db *sql.DB, tmp string, compact bool) (string, error) {
	if compact || !hoststat.SmallMemoryHost() {
		_, err := db.ExecContext(ctx, `VACUUM INTO ?`, tmp)
		return "vacuum into", err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return "sqlite backup", err
	}
	defer conn.Close()
	return "sqlite backup", conn.Raw(func(raw any) (err error) {
		if wrapped, ok := raw.(*stmtConn); ok {
			native, err := wrapped.native(ctx)
			if err != nil {
				return err
			}
			raw = native.inner
		}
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
			if err := ctx.Err(); err != nil {
				return err
			}
			more, err := backup.Step(1024)
			if err != nil || !more {
				return err
			}
		}
	})
}

// snapshotBeforeMigrate writes a consistent copy of the SQLite database at
// path to path+PreMigrateSuffix when an existing database has migrations
// pending, so an upgrade whose migration goes wrong can be rolled back by
// hand. Companion files are stored next to it. Everything is written to temporary
// names first and renamed into place; all of it is owner-only like the
// database. It reports whether a snapshot was written. Callers treat errors as
// non-fatal and call verifyPreMigrate once Migrate succeeds.
func snapshotBeforeMigrate(ctx context.Context, db *sql.DB, path string, ms []migration, files []SnapshotFile, progress func(Progress)) (bool, error) {
	return snapshotBeforeUpgrade(ctx, db, path, ms, files, progress, nil)
}

// snapshotBeforeUpgrade is snapshotBeforeMigrate for a server that can finish
// the copy after it listens. With background set, a filesystem that cannot
// clone the file gets a fenced snapshot instead of a copy that takes as long
// as the database is large (see premigrate_online.go).
func snapshotBeforeUpgrade(ctx context.Context, db *sql.DB, path string, ms []migration, files []SnapshotFile, progress func(Progress), background *writeGate) (bool, error) {
	if background.snapshotFenced() {
		return false, nil // the copy from before this upgrade is still being written
	}
	pending, err := pendingMigrations(ctx, db, ms)
	if err != nil || pending == 0 {
		return false, err
	}
	dst := path + PreMigrateSuffix
	if _, err := os.Stat(dst + preMigrateIncomplete); err == nil {
		if _, err := os.Stat(dst); err == nil {
			return false, nil // keep the snapshot from before the failed run
		}
	}
	for _, f := range files {
		if f.Name == "" || filepath.Base(f.Name) != f.Name || f.Name == "." || f.Name == ".." {
			return false, fmt.Errorf("snapshot file name %q", f.Name)
		}
	}
	// Sweep numbered .pre-migrate.bak.* leftovers before VACUUM INTO needs space.
	removeOlderPreMigrate(dst)
	tmp := dst + ".tmp"
	tmpFiles := dst + PreMigrateFilesSuffix + ".tmp"
	cleanup := func() { os.Remove(tmp); os.RemoveAll(tmpFiles) }
	// Drop temporary files left by an interrupted snapshot.
	if err := os.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	if err := os.RemoveAll(tmpFiles); err != nil {
		return false, err
	}
	report(progress, Progress{Stage: StageSnapshot, Total: pending})
	start := time.Now()
	method, image, fastErr := copyCheckpointedSnapshot(ctx, db, path, tmp, background != nil)
	if fastErr == nil && image != "" {
		// The main file now is the database from before the upgrade, and
		// stays so while the fence keeps every checkpoint out. The marker
		// must be durable before the first migration writes.
		if err := stagePreMigrateFiles(tmpFiles, files); err != nil {
			cleanup()
			return false, err
		}
		mark := snapshotCopying + image + "\n"
		if err := atomicfile.Write(dst+preMigrateIncomplete, []byte(mark), 0o600); err != nil {
			cleanup()
			return false, err
		}
		background.snapshot.Store(newFencedSnapshot(path, mark))
		storeLog().Info("store: the pre-migrate snapshot will be copied in the background", "path", dst)
		return false, nil
	}
	if fastErr != nil {
		if err := ctx.Err(); err != nil {
			cleanup()
			return false, err
		}
		if err := os.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
			cleanup()
			return false, err
		}
		// Keep the previous low-space behavior for the SQLite fallback.
		// A reflink can succeed without needing to reclaim the old copy.
		compact := false
		if st, err := livestat.Stat(path); err == nil && snapshotVolumeShort(path, st.Size()) {
			compact = true
			_ = os.Remove(dst)
			_ = os.RemoveAll(dst + PreMigrateFilesSuffix)
		}
		// SQLite needs an absent or empty target. Create it with private
		// permissions since it holds the same credentials as the database.
		f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			cleanup()
			return false, err
		}
		if err := f.Close(); err != nil {
			cleanup()
			return false, err
		}
		method, err = copyUpgradeSnapshot(ctx, db, tmp, compact)
		if err != nil {
			cleanup()
			return false, fmt.Errorf("snapshot into %s: %w", tmp, errors.Join(fastErr, err))
		}
		storeLog().Debug("store: using SQLite for pre-migrate snapshot", "err", fastErr)
	}
	if _, err := publishPreMigrate(dst, files, false, nil); err != nil {
		return true, err
	}
	storeLog().Info("store: wrote pre-migrate snapshot",
		"path", dst, "method", method, "duration", time.Since(start))
	return true, nil
}

func stagePreMigrateFiles(tmpFiles string, files []SnapshotFile) error {
	if len(files) == 0 {
		return nil
	}
	if err := os.Mkdir(tmpFiles, 0o700); err != nil {
		return err
	}
	for _, sf := range files {
		if err := atomicfile.Write(filepath.Join(tmpFiles, sf.Name), sf.Data, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// publishPreMigrate moves a finished copy at dst+".tmp" into place with its
// companion files and writes the recovery marker. staged means the files
// were written when the copy began. It reports whether the snapshot itself
// was published.
func publishPreMigrate(dst string, files []SnapshotFile, staged bool, marker []byte) (bool, error) {
	tmp := dst + ".tmp"
	tmpFiles := dst + PreMigrateFilesSuffix + ".tmp"
	cleanup := func() { os.Remove(tmp); os.RemoveAll(tmpFiles) }
	// Cloning can preserve the source mtime. Both retention and the tier
	// migration use this timestamp to tell when the snapshot was taken.
	now := time.Now()
	if err := os.Chtimes(tmp, now, now); err != nil {
		cleanup()
		return false, err
	}
	f, err := os.OpenFile(tmp, os.O_WRONLY, 0)
	if err != nil {
		cleanup()
		return false, err
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		cleanup()
		return false, err
	}
	// A full quick_check reads the whole copy and would add another pass
	// over the database before startup. Keep the existing post-migration checks.
	hasFiles := len(files) > 0
	if staged {
		_, err := os.Stat(tmpFiles)
		hasFiles = err == nil
	} else if err := stagePreMigrateFiles(tmpFiles, files); err != nil {
		cleanup()
		return false, err
	}
	// Rotate: drop the oldest generation, shift the rest down by one.
	oldest := preMigrateGen(dst, PreMigrateKeep-1)
	if oldest != dst {
		if err := os.Remove(oldest); err != nil && !errors.Is(err, fs.ErrNotExist) {
			cleanup()
			return false, err
		}
	}
	if err := os.RemoveAll(oldest + PreMigrateFilesSuffix); err != nil {
		cleanup()
		return false, err
	}
	for n := PreMigrateKeep - 2; n >= 0; n-- {
		from, to := preMigrateGen(dst, n), preMigrateGen(dst, n+1)
		if err := os.Rename(from, to); err != nil && !errors.Is(err, fs.ErrNotExist) {
			cleanup()
			return false, err
		}
		if err := os.Rename(from+PreMigrateFilesSuffix, to+PreMigrateFilesSuffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
			cleanup()
			return false, err
		}
	}
	if err := os.Rename(tmp, dst); err != nil {
		cleanup()
		return false, err
	}
	if hasFiles {
		if err := os.Rename(tmpFiles, dst+PreMigrateFilesSuffix); err != nil {
			os.RemoveAll(tmpFiles)
			return true, err
		}
	}
	// Nothing has migrated yet, so a crash before this marker exists only
	// means the next start snapshots the same, still unmigrated database.
	// Publishing the marker also syncs the parent directory containing
	// both snapshot renames.
	if err := atomicfile.Write(dst+preMigrateIncomplete, marker, 0o600); err != nil {
		return true, err
	}
	return true, nil
}

// reopenAfterMigrationCheckpoint checks the main file after writing back the
// migration WAL. A check through SQLite before that point can see a healthy
// page 1 in the WAL even if the main file has a damaged header. Close the
// startup pool before reading the header so the raw file close cannot release
// SQLite's POSIX locks. The server still holds the data directory lock.
func reopenAfterMigrationCheckpoint(ctx context.Context, db *sql.DB, path string, open func() (*sql.DB, error)) (*sql.DB, error) {
	marker := path + PreMigrateSuffix + preMigrateIncomplete
	if _, err := os.Stat(marker); errors.Is(err, fs.ErrNotExist) {
		return db, nil
	} else if err != nil {
		db.Close()
		return nil, fmt.Errorf("read migration recovery marker: %w", err)
	}
	// While the snapshot is still being copied the main file must stay as
	// it was before the upgrade, so nothing is written back yet. The file's
	// header is checked by the next start, as on every start.
	if gateOfDB(ctx, db).snapshotFenced() {
		return db, nil
	}
	if err := CheckpointFull(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("finish writing the migrated database: %w", err)
	}
	if err := db.Close(); err != nil {
		return nil, fmt.Errorf("close migrated database: %w", err)
	}
	newDB, err := checkSQLiteStartupFile(path)
	if err != nil {
		return nil, err
	}
	if newDB {
		return nil, fmt.Errorf("database file is not a database: %s is missing or empty after migration", path)
	}
	return open()
}

// Keep the recovery marker through cancellation, shutdown and failed
// maintenance. An empty marker still denotes an interrupted upgrade.
const migrationScanPending = "awaiting full integrity check\n"

// deferMigrationScan runs after the full checkpoint and main-file header
// check. Restrict the startup check to the migration ledger. A whole-file
// quick_check can take hours on a large database on rotational storage.
func deferMigrationScan(ctx context.Context, db *sql.DB, path string) error {
	marker := path + PreMigrateSuffix + preMigrateIncomplete
	state, err := os.ReadFile(marker)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read migration recovery marker: %w", err)
	}
	var result string
	if err := db.QueryRowContext(ctx, `PRAGMA quick_check('schema_migrations')`).Scan(&result); err != nil {
		return fmt.Errorf("check migration ledger: %w", err)
	}
	if result != "ok" {
		return &CorruptionError{Integrity: Integrity{Checked: time.Now().UTC(), Findings: []string{result}}}
	}
	// The copier publishes the pending state once the snapshot exists.
	if string(state) == migrationScanPending || strings.HasPrefix(string(state), snapshotCopying) {
		return nil
	}
	return atomicfile.Write(marker, []byte(migrationScanPending), 0o600)
}

// Only release snapshots explicitly handed to maintenance by a successful
// startup. A partially applied migration still needs its original snapshot.
func finishMigrationScan(path string) {
	if MigrationScanPending(path) {
		finishPreMigrate(path)
	}
}

// verifyPreMigrate checks both a newly migrated database and a prior run
// interrupted before verification, even when no migrations remain pending.
func verifyPreMigrate(ctx context.Context, db *sql.DB, path string) error {
	marker := path + PreMigrateSuffix + preMigrateIncomplete
	if _, err := os.Stat(marker); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("read migration recovery marker: %w", err)
	}
	result, err := QuickCheck(ctx, db)
	if err != nil {
		return fmt.Errorf("check migrated database: %w", err)
	}
	if !result.OK {
		return &CorruptionError{Integrity: result}
	}
	finishPreMigrate(path)
	return nil
}

// finishPreMigrate clears the marker after a successful check.
func finishPreMigrate(path string) {
	_ = os.Remove(path + PreMigrateSuffix + preMigrateIncomplete)
}

// RetireUncheckedPreMigrate removes the copy from before a completed upgrade
// once it is older than PreMigrateMaxAge, although no full check of the database
// has finished since. The caller knows that none found damage.
func RetireUncheckedPreMigrate(ctx context.Context, db *sql.DB, path string, now time.Time) {
	st, err := os.Stat(path + PreMigrateSuffix)
	if err != nil || now.Sub(st.ModTime()) <= PreMigrateMaxAge || !MigrationScanPending(path) {
		return
	}
	storeLog().Warn("store: the copy from before the upgrade goes although no full check of the database has finished since; none found damage",
		"path", path+PreMigrateSuffix, "age", now.Sub(st.ModTime()).Round(time.Hour), "bytes", st.Size())
	finishPreMigrate(path)
	sweepPreMigrate(ctx, db, path, now)
}

// SchemaAhead lists the components this binary registers whose applied
// migrations in db go beyond the newest it knows ("auth 9 > 7"): the
// database was migrated by a newer Ether. Components this binary does not
// register (removed features, or added by a newer release) are ignored.
//
// It only informs. Migrations are additive, so an older binary keeps
// working on a newer schema; that is what lets the updater's crash-loop
// rollback restart the previous version and a cluster run mixed versions
// during a rolling update, and why Ether never refuses to start over it.
func SchemaAhead(ctx context.Context, db *sql.DB) ([]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT component, MAX(version) FROM schema_migrations GROUP BY component ORDER BY component`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	known := KnownMigrations()
	var out []string
	for rows.Next() {
		var c string
		var v int
		if err := rows.Scan(&c, &v); err != nil {
			return nil, err
		}
		if k, ok := known[c]; ok && v > k {
			out = append(out, fmt.Sprintf("%s %d > %d", c, v, k))
		}
	}
	return out, rows.Err()
}

// warnSchemaAhead logs SchemaAhead's findings with the newest pre-migrate
// snapshot, if there is one.
func warnSchemaAhead(ctx context.Context, db *sql.DB, log *slog.Logger, snapshot string) {
	ahead, err := SchemaAhead(ctx, db)
	if err != nil || len(ahead) == 0 {
		return
	}
	attrs := []any{"components", ahead}
	if snapshot != "" {
		if _, err := os.Stat(snapshot); err == nil {
			attrs = append(attrs, "snapshot", snapshot)
		}
	}
	log.Warn("store: this database was migrated by a newer Ether; this version keeps running on it because migrations only add, "+
		"but if something misbehaves, upgrade again or restore a backup or the pre-migrate snapshot taken before that upgrade", attrs...)
}
