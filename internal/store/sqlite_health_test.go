package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"modernc.org/sqlite"
)

func TestSQLiteHealthReadsPastHeldWriter(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test # database.db")
	db, err := OpenPath(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, "CREATE TABLE probe_test (n INTEGER)"); err != nil {
		t.Fatal(err)
	}
	writer, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	if _, err := writer.ExecContext(ctx, "INSERT INTO probe_test VALUES (42)"); err != nil {
		t.Fatal(err)
	}
	reader, err := OpenSQLiteReader(path, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	var count int
	if err := reader.QueryRowContext(ctx, "SELECT count(*) FROM probe_test").Scan(&count); err != nil || count != 0 {
		t.Fatalf("reader saw %d uncommitted rows, err=%v", count, err)
	}
	gate := gateFor(sqliteFileURI(path))
	gate.mu.Lock()
	gate.started = time.Now().Add(-2 * writerStallThreshold)
	gate.mu.Unlock()
	m := &SQLiteMonitor{gate: gate}
	if h := m.Snapshot(); h.State != "degraded" || h.Writer == "" {
		t.Fatalf("stalled writer missing from health: %+v", h)
	}
	if err := writer.Rollback(); err != nil {
		t.Fatal(err)
	}
	m.probe.Store(&sqliteHealthProbe{started: time.Now().Add(-2 * sqliteProbeTimeout)})
	if h := m.Snapshot(); h.State != "degraded" || h.Probe != "timed out" {
		t.Fatalf("stalled reader missing from health: %+v", h)
	}
}

func TestSQLiteFileURIRelativePath(t *testing.T) {
	const want = "file:config%20%3F/ether.db"
	if got := sqliteFileURI("config ?/ether.db"); got != want {
		t.Fatalf("relative SQLite URI = %q, want %q", got, want)
	}
}

// The readers kept ready have the schema of now, so the first statement of whoever comes
// back reads no page of it.
func TestKeptSQLiteReadersHaveTheSchema(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ether.db")
	db, err := OpenPath(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	readers, err := OpenSQLiteReader(path, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer readers.Close()
	pages := func() (read int) {
		conn, err := readers.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if err := conn.Raw(func(c any) error {
			status := c.(*stmtConn).inner.(sqlite.DBStatus)
			_, _, err := status.Status(sqlite.DBStatusCacheMiss, true)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM kept").Scan(new(int)); err != nil {
			t.Fatal(err)
		}
		_ = conn.Raw(func(c any) error {
			read, _, err = c.(*stmtConn).inner.(sqlite.DBStatus).Status(sqlite.DBStatusCacheMiss, true)
			return err
		})
		return read
	}
	if _, err := db.ExecContext(ctx, "CREATE TABLE kept(id INTEGER PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	cold := pages()
	if err := freshenSQLiteReaders(ctx, readers, 2); err != nil {
		t.Fatal(err)
	}
	if open := readers.Stats().OpenConnections; open != 2 {
		t.Errorf("%d connections are open, want 2", open)
	}
	if _, err := db.ExecContext(ctx, "CREATE TABLE another(id INTEGER PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	if err := freshenSQLiteReaders(ctx, readers, 2); err != nil {
		t.Fatal(err)
	}
	if kept := pages(); kept > 3 || kept >= cold {
		t.Errorf("%d pages read on a kept connection, %d on a new one", kept, cold)
	}
}
