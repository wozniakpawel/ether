package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// restingLibrary opens, as a server does, a database whose upgrade has an
// index pages wait for, another index and a backfill left, beside a table
// copy an earlier run did not finish and work that is no part of an upgrade.
func restingLibrary(t *testing.T, ran *[]string) (*sql.DB, string) {
	t.Helper()
	onlineTestRegistry(t)
	path := releasedDatabase(t, `
		CREATE TABLE rest_pages(id INTEGER PRIMARY KEY, v TEXT);
		CREATE TABLE rest_other(id INTEGER PRIMARY KEY, v TEXT);
		INSERT INTO rest_pages VALUES(1,'a'),(2,'b');
		INSERT INTO rest_other VALUES(1,'a'),(2,'b');`)
	first := migrationVersion{"rest_first", 1}
	Register("rest_first", 1, `CREATE INDEX rest_pages_v ON rest_pages(v);`)
	Register("rest_other", 1, `CREATE INDEX rest_other_v ON rest_other(v);`)
	Register("rest_fill", 1, "")
	RegisterSQLiteChunks("rest_fill", 1, func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		if cursor == "" {
			return "fill", false, nil
		}
		_, err := tx.ExecContext(ctx, `UPDATE rest_other SET v='filled'`)
		return "", err == nil, err
	})
	RegisterOnlineFirst(first.component, first.version)
	t.Cleanup(func() { delete(onlineFirst, first) })
	db := mustOpenOnline(t, path)
	note := func(name string) onlineUnit {
		return func(context.Context, *sql.DB) (bool, error) {
			*ran = append(*ran, name)
			return true, nil
		}
	}
	submitOnlineTurn(db, swapLeftovers+" rest_other", note("table copy"))
	submitOnlineTurn(db, deferredIndexWork+"rest", note("deferred indexes"))
	submitOnlineTurn(db, "rest daily work", note("daily work"))
	return db, path
}

func TestRestingUpgradeRunsOnlyWhatPagesWaitFor(t *testing.T) {
	ctx := t.Context()
	var ran []string
	db, _ := restingLibrary(t, &ran)
	goOn := RestOnlineUpgrade(ctx, db)
	if !resumeOnlineSources(ctx, db, func(name string, err error) { t.Errorf("%s: %v", name, err) }) {
		t.Fatal("the unfinished work was not queued")
	}
	turns := func() {
		t.Helper()
		for {
			key, err := onlineTurn(db, time.Now())
			if err != nil {
				t.Fatalf("%s: %v", key, err)
			}
			if key == "" {
				return
			}
		}
	}
	turns()
	wantApplied(t, db, "rest_first", 1, true)
	wantApplied(t, db, "rest_other", 1, false)
	wantApplied(t, db, "rest_fill", 1, false)
	if got := indexSQL(t, db, "rest_other_v"); got != "" {
		t.Errorf("the first step took another index along: %s", got)
	}
	if !slices.Equal(ran, []string{"daily work"}) {
		t.Errorf("ran %q beside the resting upgrade, want only the daily work", ran)
	}

	goOn()
	turns()
	wantApplied(t, db, "rest_other", 1, true)
	wantApplied(t, db, "rest_fill", 1, true)
	slices.Sort(ran)
	if !slices.Equal(ran, []string{"daily work", "deferred indexes", "table copy"}) {
		t.Errorf("after the rest ran %q", ran)
	}
	if status := OnlineUpgrade(ctx, db); status.Pending() {
		t.Errorf("the upgrade is unfinished after its rest: %+v", status)
	}
}

func TestDrainDoesNotWaitForARestingUpgrade(t *testing.T) {
	var ran []string
	db, _ := restingLibrary(t, &ran)
	RestOnlineUpgrade(t.Context(), db)
	if err := FinishOnlineUpgrade(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	wantApplied(t, db, "rest_other", 1, true)
	wantApplied(t, db, "rest_fill", 1, true)
	if len(ran) != 3 {
		t.Errorf("drained %q, want all three", ran)
	}
}

func TestStopDuringTheRestLeavesTheUpgradeToTheNextStart(t *testing.T) {
	var ran []string
	db, path := restingLibrary(t, &ran)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	RestOnlineUpgrade(ctx, db)
	first := make(chan struct{})
	submitOnlineTurn(db, "rest reached", func(context.Context, *sql.DB) (bool, error) {
		close(first)
		return true, nil
	})
	served := make(chan struct{})
	go func() {
		defer close(served)
		ServeOnlineWork(ctx, db, func(name string, err error) { t.Errorf("%s: %v", name, err) })
	}()
	<-first
	stop()
	<-served // nothing calls the function that ends the rest
	wantApplied(t, db, "rest_other", 1, false)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	next := mustOpenOnline(t, path)
	if status := OnlineUpgrade(t.Context(), next); !status.Pending() || len(status.Failed) != 0 {
		t.Fatalf("the next start found %+v", status)
	}
	RestOnlineUpgrade(t.Context(), next)()
	if err := FinishOnlineUpgrade(t.Context(), next); err != nil {
		t.Fatal(err)
	}
	for _, component := range []string{"rest_first", "rest_other", "rest_fill"} {
		wantApplied(t, next, component, 1, true)
	}
}

// The copy from before the upgrade waits too. The file it copies does not
// change meanwhile, whatever clients write, and a stop leaves it to the next
// start.
func TestRestingUpgradeCopiesTheDatabaseFromBeforeIt(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	dir, gate := holdLibrary(t)
	path := filepath.Join(dir, "ether.db")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	addMigrations(migration{component: "hold", version: 2, registered: true,
		sql: `CREATE TABLE small_upgrade(id INTEGER PRIMARY KEY)`})
	var db *sql.DB
	for _, stop := range []bool{true, false} {
		if db, err = openAsServer(ctx, dir, true); err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if !UpgradeSnapshotPending(ctx, db) {
			t.Fatal("fixture did not install the snapshot fence")
		}
		goOn := RestOnlineUpgrade(ctx, db)
		copying, stopCopy := context.WithCancel(ctx)
		defer stopCopy()
		waiting := make(chan struct{})
		result := make(chan error, 1)
		var entered bool
		wait := snapshotWaitContext{copying, func() {
			if !entered {
				entered = true
				close(waiting)
			}
		}}
		go func() { result <- FinishUpgradeSnapshot(wait, db) }()
		select {
		case <-waiting:
		case err := <-result:
			t.Fatalf("the copy did not wait: %v", err)
		}
		if gate.snapshot.Load().copying.Load() == nil {
			t.Error("bulk writers do not keep to the budget while the copy waits")
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO hold_rows(v) VALUES (zeroblob(20))`); err != nil {
			t.Fatalf("a client's write while the copy waits: %v", err)
		}
		if now, err := os.ReadFile(path); err != nil || !slices.Equal(now, before) {
			// The upgrade's open checkpoints before the fence goes up.
			if !UpgradeSnapshotPending(ctx, db) || len(now) < len(before) {
				t.Fatalf("the fenced file changed: %v", err)
			}
			before = now
		}
		if stop {
			stopCopy()
			if err := <-result; !errors.Is(err, context.Canceled) {
				t.Fatalf("a stop during the rest returned %v", err)
			}
			if !UpgradeSnapshotPending(ctx, db) {
				t.Fatal("a stop during the rest gave the copy up")
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			continue
		}
		goOn()
		if err := <-result; err != nil {
			t.Fatal(err)
		}
	}
	if UpgradeSnapshotPending(ctx, db) {
		t.Fatal("the copy is still pending after the rest")
	}
	saved := rawSQLite(t, path+PreMigrateSuffix)
	defer saved.Close()
	if rows := onlineCount(t, saved, `SELECT COUNT(*) FROM hold_rows`); rows != 1 {
		t.Errorf("the copy holds %d rows, want the one from before the upgrade", rows)
	}
	if tableExists(t, saved, "small_upgrade") {
		t.Error("the copy holds a table of the upgrade")
	}
	if rows := onlineCount(t, db, `SELECT COUNT(*) FROM hold_rows`); rows != 3 {
		t.Errorf("the database holds %d rows, want the first and both clients'", rows)
	}
}

// A small backfill that is to be first runs while the upgrade rests, and later
// beside the indexes instead of after them.
func TestBackfillThatIsToBeFirstWaitsForNoIndex(t *testing.T) {
	for name, resting := range map[string]bool{"resting": true, "after the rest": false} {
		t.Run(name, func(t *testing.T) {
			var ran []string
			db, _ := restingLibrary(t, &ran)
			first := migrationVersion{"rest_fill", 1}
			RegisterOnlineFirst(first.component, first.version)
			t.Cleanup(func() { delete(onlineFirst, first) })
			if resting {
				RestOnlineUpgrade(t.Context(), db)
			}
			if !resumeOnlineSources(t.Context(), db, func(name string, err error) { t.Errorf("%s: %v", name, err) }) {
				t.Fatal("the unfinished work was not queued")
			}
			for range 100 {
				if done, err := Applied(t.Context(), db, "rest_fill", 1); err != nil {
					t.Fatal(err)
				} else if done {
					break
				}
				if key, err := onlineTurn(db, time.Now()); err != nil {
					t.Fatalf("%s: %v", key, err)
				}
			}
			wantApplied(t, db, "rest_fill", 1, true)
			wantApplied(t, db, "rest_other", 1, false)
		})
	}
}

func TestFirstInOrder(t *testing.T) {
	onlineTestRegistry(t)
	for _, m := range []string{"order_big", "order_base", "order_other", "order_small"} {
		Register(m, 1, "SELECT 1;")
	}
	RegisterAfterVersion("order_small", 1, "order_base", 1)
	first := migrationVersion{"order_small", 1}
	RegisterOnlineFirst(first.component, first.version)
	t.Cleanup(func() { delete(onlineFirst, first) })
	var got []string
	for _, m := range firstInOrder(pendingFor(t.Context())) {
		if strings.HasPrefix(m.component, "order_") {
			got = append(got, m.component)
		}
	}
	if want := []string{"order_base", "order_small", "order_big", "order_other"}; !slices.Equal(got, want) {
		t.Fatalf("order %v, want %v", got, want)
	}
}
