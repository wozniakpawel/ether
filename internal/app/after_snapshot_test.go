package app

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

// copyingDatabase is a database whose copy from before an upgrade is still to
// be written, as a start leaves it where the filesystem cannot clone the file.
func copyingDatabase(t *testing.T) *sql.DB {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "ether.db") + store.PreMigrateSuffix + ".incomplete"
	if err := os.WriteFile(marker, []byte("copying pre-migrate snapshot\n1 1 1 1 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := serverStoreOptions(true)
	opts.DataDir, opts.Logger = dir, quietLog()
	if db, _, err = store.OpenWith(t.Context(), opts); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// A copy still to be written keeps the file open beyond the pool, and
		// Windows does not delete an open file.
		if err := store.FinishUpgradeSnapshot(context.Background(), db); err != nil {
			t.Error(err)
		}
		db.Close()
	})
	if !store.UpgradeSnapshotPending(t.Context(), db) {
		t.Fatal("the copy is not pending")
	}
	return db
}

// On an ordinary disk the copy and the catalogue sync each took three times as
// long beside the other, and nobody could sign in for 17 minutes.
func TestWorkThatStartsByItselfWaitsForTheCopy(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	a := &App{db: copyingDatabase(t)}

	stopped, stopIt := context.WithCancel(ctx)
	stopIt()
	a.afterSnapshot(func(context.Context) { t.Error("a stopping server began the job") })(stopped)

	began := make(chan bool, 1)
	go a.afterSnapshot(func(ctx context.Context) { began <- store.UpgradeSnapshotPending(ctx, a.db) })(ctx)
	// This copy is given up: the file is not the one the marker describes. The
	// job begins all the same.
	if err := store.FinishUpgradeSnapshot(ctx, a.db); err != nil {
		t.Fatal(err)
	}
	if beside := <-began; beside {
		t.Fatal("the job began beside the copy")
	}
	a.afterSnapshot(func(context.Context) { began <- false })(ctx)
	<-began
}

// What waits for the start to settle waits for the copy, which waits for the
// start alone.
func TestStartSettlesAfterTheCopy(t *testing.T) {
	db := copyingDatabase(t)
	a := &App{db: db, settled: make(chan struct{})}
	mayCopy, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		a.startSettled(t.Context(), func() { close(mayCopy) })
	}()
	<-mayCopy
	select {
	case <-a.settled:
		t.Fatal("the start had settled before the copy")
	default:
	}
	if err := store.FinishUpgradeSnapshot(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	<-a.settled
	<-done

	stopped, stop := context.WithCancel(t.Context())
	stop()
	b := &App{db: copyingDatabase(t), settled: make(chan struct{})}
	b.startSettled(stopped, func() {})
	select {
	case <-b.settled:
		t.Fatal("a stopping server settled")
	default:
	}
}

func TestMaintenanceBesideTheCopyIsOnlyWhatIsAskedFor(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	if err := cfg.Update(func(c *config.Config) error {
		c.Updates.MaintenanceStart, c.Updates.MaintenanceEnd = "00:00", "00:00"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	a := &App{db: copyingDatabase(t), cfg: cfg, log: quietLog(), cluster: cluster.NewSolo(cluster.Local{}, nil)}
	defer a.background.Close()
	later, due := time.Now().Add(time.Hour), time.Now().Add(-time.Minute)
	for id, next := range map[string]time.Time{"retention": later, "database": later, "vault": due} {
		if err := a.saveMaintenance(ctx, id, due.Add(-24*time.Hour), next, "", nil); err != nil {
			t.Fatal(err)
		}
	}
	ran := make(chan bool, 4)
	compact := func(db *sql.DB) func(context.Context) error {
		return func(ctx context.Context) error {
			ran <- store.UpgradeSnapshotPending(ctx, db)
			return nil
		}
	}
	a.vaultCompact = compact(a.db)
	done := make(chan struct{})
	go func() { defer close(done); a.runMaintenance(ctx) }()
	defer func() { stop(); <-done }()
	for { // the loop takes requests
		a.maintenance.mu.Lock()
		ready := a.maintenance.wake != nil
		a.maintenance.mu.Unlock()
		if ready {
			break
		}
		runtime.Gosched()
	}
	if err := store.FinishUpgradeSnapshot(ctx, a.db); err != nil {
		t.Fatal(err)
	}
	if beside := <-ran; beside {
		t.Fatal("work that was only due began beside the copy")
	}

	b := &App{db: copyingDatabase(t), cfg: cfg, log: quietLog(), cluster: a.cluster}
	defer b.background.Close()
	b.vaultCompact = compact(b.db)
	b.maintenance.request = &maintenanceRequest{id: "vault", confirmed: true}
	bdone := make(chan struct{})
	go func() { defer close(bdone); b.runMaintenance(ctx) }()
	defer func() { stop(); <-bdone }()
	if beside := <-ran; !beside {
		t.Fatal("what the owner asked for waited for the copy")
	}
}
