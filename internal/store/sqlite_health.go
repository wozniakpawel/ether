package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/perftrace"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

type sqliteIOError struct {
	Code int       `json:"code"`
	At   time.Time `json:"at"`
}

type sqliteHealthProbe struct {
	started     time.Time
	done        bool
	failed      bool
	timedOut    bool
	unavailable bool
}

// SQLiteHealth is an in-memory snapshot. Taking it never opens a connection
// or waits for SQLite, even when the probe is stuck inside a filesystem call.
type SQLiteHealth struct {
	State             string         `json:"state"`
	Writer            string         `json:"writer,omitempty"`
	WriterHeldSeconds int64          `json:"writerHeldSeconds,omitempty"`
	IOErrors          int64          `json:"ioErrors"`
	LastIOError       *sqliteIOError `json:"lastIOError,omitempty"`
	Probe             string         `json:"probe"`
}

type SQLiteMonitor struct {
	gate  *writeGate
	probe atomic.Pointer[sqliteHealthProbe]
}

const (
	sqliteProbeTimeout = time.Second
	sqliteProbePeriod  = 5 * time.Second
	sqliteIOQuiet      = time.Minute
)

// MonitorSQLite probes the schema on a single read-only connection. At most
// one probe can be stuck in the driver. A stuck probe publishes its start
// before entering SQLite so Snapshot can diagnose it without a new query.
func MonitorSQLite(path string) (*SQLiteMonitor, context.CancelFunc) {
	uri := sqliteReadDSN(path, "250")
	m := &SQLiteMonitor{gate: gateFor(uri)}
	ctx, cancel := context.WithCancel(context.Background())
	go m.run(perftrace.WithOrigin(ctx, "sqlite health probe"), path)
	return m, cancel
}

// OpenSQLiteReader opens a separate read-only pool for interactive reads.
func OpenSQLiteReader(path string, connections int) (*sql.DB, error) {
	dsn := sqliteFileURI(path) + "?mode=ro&cache=private"
	return openSQLitePool(dsn, connections, true, "busy_timeout(250)", "query_only(1)"), nil
}

// OpenSQLitePlanReader opens a read-only pool for planning the statements a
// request recorded (EXPLAIN QUERY PLAN) on a copy of its database: the
// route sweep's plan clone, the plan audit's database.
//
// Commit work reads the TEMP queue tables of the connection it runs on
// (SQLiteCommitWork), so its statements can be planned only on a connection
// that has those tables. Every connection of this pool runs each registered
// work's Setup before query_only goes on, and holds its TEMP tables in
// memory, as a writer connection does.
func OpenSQLitePlanReader(path string, connections int) (*sql.DB, error) {
	connector := &sqlitePoolConnector{
		dsn:      sqliteFileURI(path) + "?mode=ro&cache=private",
		pragmas:  []string{"busy_timeout(10000)", "temp_store(MEMORY)"},
		readOnly: true,
		plans:    true,
	}
	return openSQLiteConnector(connector, connections), nil
}

// PrimeSQLiteReaders loads the schema and planner statistics before the
// listener starts. The connections open side by side and each checkout is
// held until all are prepared, so the pool opens distinct connections. No
// catalogue rows are read.
func PrimeSQLiteReaders(ctx context.Context, db *sql.DB, count int) error {
	return withSQLiteReaders(ctx, db, count, func(conn *sql.Conn) error {
		stmt, err := conn.PrepareContext(ctx, "SELECT name FROM main.sqlite_schema LIMIT 1")
		if err != nil {
			return err
		}
		return stmt.Close()
	})
}

// sqliteKeepEvery is well inside sqliteConnIdleTime.
const sqliteKeepEvery = 2 * time.Minute

// KeepSQLiteReaders keeps count connections of a reader pool open while nobody asks,
// until ctx ends. A new connection has to read the schema and the planner statistics
// before its first statement: 25 ms, but two seconds once the file has left the memory
// of the system, at the very moment somebody comes back. The schema costs 8 MB a
// connection. The pages it had read are given back.
func KeepSQLiteReaders(ctx context.Context, db *sql.DB, count int) {
	tick := time.NewTicker(sqliteKeepEvery)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
		case <-ctx.Done():
			return
		}
		_ = freshenSQLiteReaders(ctx, db, count)
	}
}

func freshenSQLiteReaders(ctx context.Context, db *sql.DB, count int) error {
	return withSQLiteReaders(ctx, db, count, func(conn *sql.Conn) error {
		// A statement that runs notices a schema that has changed since.
		var one int
		err := conn.QueryRowContext(ctx, "SELECT 1 FROM main.sqlite_schema LIMIT 1").Scan(&one)
		if err == nil {
			_, err = conn.ExecContext(ctx, "PRAGMA shrink_memory")
		}
		return err
	})
}

// withSQLiteReaders runs do on count connections at once.
func withSQLiteReaders(ctx context.Context, db *sql.DB, count int, do func(*sql.Conn) error) error {
	readers := make([]*sql.Conn, count)
	errs := make([]error, count)
	var wg sync.WaitGroup
	for i := range count {
		wg.Go(func() {
			conn, err := db.Conn(ctx)
			if err != nil {
				errs[i] = err
				return
			}
			readers[i] = conn
			errs[i] = do(conn)
		})
	}
	wg.Wait()
	for _, conn := range readers {
		if conn != nil {
			_ = conn.Close()
		}
	}
	return errors.Join(errs...)
}

func (m *SQLiteMonitor) run(ctx context.Context, path string) {
	db, err := OpenSQLiteReader(path, 1)
	if err != nil {
		m.probe.Store(&sqliteHealthProbe{done: true, failed: true, unavailable: true})
		return
	}
	defer db.Close()
	tick := time.NewTicker(sqliteProbePeriod)
	defer tick.Stop()
	for ctx.Err() == nil {
		start := time.Now()
		m.probe.Store(&sqliteHealthProbe{started: start})
		probe, cancel := context.WithTimeout(ctx, sqliteProbeTimeout)
		var one int
		err := db.QueryRowContext(probe, `SELECT 1 FROM sqlite_schema LIMIT 1`).Scan(&one)
		probeErr := probe.Err()
		cancel()
		m.probe.Store(&sqliteHealthProbe{
			started: start, done: true, failed: err != nil,
			timedOut:    err != nil && errors.Is(probeErr, context.DeadlineExceeded),
			unavailable: err != nil && probeErr == nil && !IsDatabaseWriteContention(err),
		})
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (m *SQLiteMonitor) Snapshot() SQLiteHealth {
	return m.snapshot(true)
}

// Liveness uses hard failures from the independent read-only probe. Writer
// stalls, transient busy or slow reads, and I/O errors on other connections
// are diagnostic signals, not evidence that the handler is unavailable.
func (m *SQLiteMonitor) Liveness() SQLiteHealth {
	return m.snapshot(false)
}

func (m *SQLiteMonitor) snapshot(diagnostics bool) SQLiteHealth {
	now := time.Now()
	h := SQLiteHealth{State: "ok", Probe: "checking"}
	m.gate.mu.Lock()
	h.Writer, h.IOErrors, h.LastIOError = m.gate.holder, m.gate.ioErrors, m.gate.lastIOError
	if started := m.gate.started; !started.IsZero() {
		age := now.Sub(started)
		h.WriterHeldSeconds = int64(age / time.Second)
		if diagnostics && age >= writerStallThreshold {
			h.State = "degraded"
		}
	}
	m.gate.mu.Unlock()
	if p := m.probe.Load(); p != nil {
		switch {
		case p.timedOut || !p.done && now.Sub(p.started) >= sqliteProbeTimeout:
			h.Probe = "timed out"
		case p.done && p.failed:
			h.Probe = "failed"
		case p.done:
			h.Probe = "ok"
		}
		if p.unavailable || diagnostics && (h.Probe == "failed" || h.Probe == "timed out") {
			h.State = "degraded"
		}
	}
	if diagnostics && h.LastIOError != nil && now.Sub(h.LastIOError.At) < sqliteIOQuiet {
		h.State = "degraded"
	}
	return h
}

func (g *writeGate) observeIO(err error) error {
	if g == nil || err == nil {
		return err
	}
	var se *sqlite.Error
	if errors.As(err, &se) && se.Code()&0xff == sqlite3.SQLITE_IOERR {
		g.mu.Lock()
		g.ioErrors++
		g.lastIOError = &sqliteIOError{Code: se.Code(), At: time.Now().UTC()}
		g.mu.Unlock()
	}
	return err
}

type ioRows struct {
	rowsExtras
	observe func(error) error
}

func (r ioRows) NextResultSet() error           { return r.observe(r.rowsExtras.NextResultSet()) }
func (r ioRows) Next(dest []driver.Value) error { return r.observe(r.Rows.Next(dest)) }
func (r ioRows) Close() error                   { return r.observe(r.Rows.Close()) }
