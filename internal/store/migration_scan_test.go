package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDeferredMigrationScanProtectsRollbackUntilMaintenance(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ether.db")
	db, err := OpenPath(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	marker := path + PreMigrateSuffix + preMigrateIncomplete
	if err := os.WriteFile(marker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	finishMigrationScan(path)
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("lost unfinished migration marker", err)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := deferMigrationScan(cancelled, db, path); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ledger check: %v", err)
	}
	if err := deferMigrationScan(t.Context(), db, path); err != nil {
		t.Fatal(err)
	}
	if err := Maintain(cancelled, db); err == nil {
		t.Fatal("cancelled maintenance succeeded")
	}
	if state, err := os.ReadFile(marker); err != nil || string(state) != migrationScanPending {
		t.Fatalf("pending marker %q: %v", state, err)
	}
	if err := Maintain(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("verified marker: %v", err)
	}
}

func TestUpgradeScanYieldsAndResumes(t *testing.T) {
	if upgradeThreadID() == 0 {
		t.Skip("no native thread ID")
	}
	path := filepath.Join(t.TempDir(), "ether.db")
	db, err := OpenPath(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	marker := path + PreMigrateSuffix + preMigrateIncomplete
	if err := os.WriteFile(marker, []byte(migrationScanPending), 0600); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	var once sync.Once
	var busy atomic.Bool
	busy.Store(true)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := CheckDatabase(ctx, db, CheckLimits{WALGrowth: activeWALLimit, Busy: func() bool { once.Do(func() { close(entered) }); return busy.Load() }})
		done <- err
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("scan did not yield: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if !MigrationScanPending(path) {
		t.Fatal("released recovery before scan finished")
	}
	var n int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM schema_migrations").Scan(&n); err != nil {
		t.Fatal(err)
	}
	busy.Store(false)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if MigrationScanPending(path) {
		t.Fatal("completed scan left marker")
	}
}

func TestUpgradeScanReleasesWALHold(t *testing.T) {
	if upgradeThreadID() == 0 {
		t.Skip("no native thread ID for pausing a WAL reader")
	}
	db, gate, path := openHoldDB(t)
	marker := path + PreMigrateSuffix + preMigrateIncomplete
	if err := os.WriteFile(marker, []byte(migrationScanPending), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	entered := make(chan struct{})
	var once sync.Once
	done := make(chan error, 1)
	go func() {
		_, err := CheckDatabase(ctx, db, CheckLimits{WALGrowth: activeWALLimit, Busy: func() bool {
			// Asked from the scan's own thread, not from the watch beside it, which
			// may ask before the scan has its snapshot.
			if _, scanning := scanThreads.Load(upgradeThreadID()); scanning {
				once.Do(func() { close(entered) })
			}
			return true // a client makes this scan pause with its snapshot pinned
		}})
		done <- err
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("scan exited before taking its snapshot: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	holdBehind(t, db, gate)
	if err := <-done; !errors.Is(err, ErrCheckUnfinished) || ctx.Err() != nil {
		t.Fatalf("scan did not yield its snapshot to the WAL hold: %v", err)
	}
	if err := holdChunk(ctx, db); err != nil {
		t.Fatalf("upgrade chunk did not resume after the integrity reader left: %v", err)
	}
	if !MigrationScanPending(path) {
		t.Fatal("interrupted integrity check cleared the retry marker")
	}
}
