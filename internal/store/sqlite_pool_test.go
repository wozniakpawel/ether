package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// poolTestGuard only ends a run that hangs. Nothing here passes or fails by
// how long it took.
const poolTestGuard = 2 * time.Minute

// reach waits for the test's other goroutines to get somewhere.
func reach(ctx context.Context, t *testing.T, what string, there func() bool) {
	t.Helper()
	for !there() {
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for %s: %v", what, ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
}

// poolState is how many of the pool's connections a caller holds and how
// many callers wait for one.
func poolState(p *sqliteConns) (held, waiting int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.live - len(p.idle), p.waiting.Len()
}

func writersQueued(gate *writeGate) (foreground, background int) {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	return gate.foreground.Len(), gate.background.Len()
}

// The beta 8 stall. database/sql took a connection out of the pool before
// the driver could queue a writer at the gate, so each queued writer held
// one: with as many writers queued as the pool had connections, no read could
// run. Now a writer takes its turn first. With more writers queued than the
// pool has connections, every connection but the active writer's still serves
// a read, and a foreground write that arrives last runs before the queued
// background ones.
func TestQueuedWritersLeaveTheConnectionsToReads(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), poolTestGuard)
	defer cancel()
	db, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	pool, gate := sqlitePoolOf(db), gateOfDB(ctx, db)
	if pool == nil || gate == nil {
		t.Fatal("the database file has no connection pool or write gate of its own")
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE writer_turns(id INTEGER PRIMARY KEY AUTOINCREMENT, who TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	const insert = `INSERT INTO writer_turns(who) VALUES(?)`

	holder, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback()
	if _, err := holder.ExecContext(ctx, insert, "holder"); err != nil {
		t.Fatal(err)
	}

	// A failed run still ends: the reads let go, the queued writers give up
	// with the context, and only then is the database closed.
	var writers, readers sync.WaitGroup
	finish := make(chan struct{})
	finishReads := sync.OnceFunc(func() { close(finish) })
	defer func() {
		readers.Wait()
		writers.Wait()
	}()
	defer cancel()
	defer finishReads()

	// Every way a write reaches the gate, queued behind the holder.
	background := WithSQLiteBackgroundWriter(ctx)
	inTx := func(begin func(context.Context, *sql.TxOptions) (*sql.Tx, error)) error {
		tx, err := begin(background, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(background, insert, "background"); err != nil {
			return err
		}
		return tx.Commit()
	}
	writes := []func() error{
		// One statement outside a transaction.
		func() error {
			_, err := db.ExecContext(background, insert, "background")
			return err
		},
		// A transaction.
		func() error { return inTx(db.BeginTx) },
		// A pinned connection whose first statement is the write.
		func() error {
			conn, err := db.Conn(background)
			if err != nil {
				return err
			}
			defer conn.Close()
			_, err = conn.ExecContext(background, insert, "background")
			return err
		},
		// A pinned connection whose first use is a write transaction.
		func() error {
			conn, err := db.Conn(background)
			if err != nil {
				return err
			}
			defer conn.Close()
			return inTx(conn.BeginTx)
		},
	}
	// A batch. The gate lets backgroundWriters of them queue at a time.
	batch := func() error {
		return RunBackgroundTx(ctx, db, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, insert, "background")
			return err
		})
	}
	queued := pool.capacity + 4
	wrote := make(chan error, queued+1)
	for i := range queued {
		write := batch
		if i >= backgroundWriters {
			write = writes[i%len(writes)]
		}
		writers.Go(func() { wrote <- write() })
	}
	noneWrote := func() {
		t.Helper()
		select {
		case err := <-wrote:
			t.Fatalf("a writer ended while another held the turn: %v", err)
		default:
		}
	}
	reach(ctx, t, "every background writer to queue at the gate", func() bool {
		noneWrote()
		_, waiting := writersQueued(gate)
		return waiting == queued
	})
	if held, _ := poolState(pool); held != 1 {
		t.Fatalf("%d writers wait for their turn and %d connections are held, want only the active writer's", queued, held)
	}

	// The reads take every other connection and hold them all at once.
	reads := pool.capacity - 1
	reading := make(chan error, reads)
	for range reads {
		readers.Go(func() {
			rows, err := db.QueryContext(ctx, `SELECT count(*) FROM writer_turns`)
			if err != nil {
				reading <- err
				return
			}
			defer rows.Close()
			if !rows.Next() {
				reading <- fmt.Errorf("the read returned no row: %v", rows.Err())
				return
			}
			reading <- nil
			<-finish
		})
	}
	for range reads {
		select {
		case err := <-reading:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatalf("the reads got no connection while %d writers queued: %v", queued, ctx.Err())
		}
	}
	if held, waiting := poolState(pool); held != pool.capacity || waiting != 0 {
		t.Fatalf("held=%d waiting=%d with the active writer and %d reads at work, want %d and 0", held, waiting, reads, pool.capacity)
	}
	noneWrote()
	finishReads()
	readers.Wait()

	// A foreground write (a sign-in) arrives after all of them. It keeps its
	// place however long this machine takes to get to it: a plain write
	// gives up after ten seconds, which is the gate's rule and not this test's.
	foreground := WithSQLiteWriterTurn(ctx)
	writers.Go(func() {
		_, err := db.ExecContext(foreground, insert, "foreground")
		wrote <- err
	})
	reach(ctx, t, "the foreground writer to queue at the gate", func() bool {
		noneWrote()
		waiting, _ := writersQueued(gate)
		return waiting == 1
	})
	if err := holder.Commit(); err != nil {
		t.Fatal(err)
	}
	writers.Wait()
	close(wrote)
	for err := range wrote {
		if err != nil {
			t.Fatal(err)
		}
	}

	rows, err := db.QueryContext(ctx, `SELECT who FROM writer_turns ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var order []string
	for rows.Next() {
		var who string
		if err := rows.Scan(&who); err != nil {
			t.Fatal(err)
		}
		order = append(order, who)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		t.Fatal(err)
	}
	if len(order) != queued+2 {
		t.Fatalf("%d writes recorded, want %d: %v", len(order), queued+2, order)
	}
	if order[0] != "holder" || order[1] != "foreground" {
		t.Fatalf("the writers ran in the order %v, want the foreground write straight after the active writer", order)
	}
	if held, waiting := poolState(pool); held != 0 || waiting != 0 {
		t.Fatalf("held=%d waiting=%d once every writer and read has finished, want none", held, waiting)
	}
}

// A pinned connection is one SQLite connection from its first statement to
// its close. What it set up there (a TEMP table, a PRAGMA) is there for its
// next statement, and no other checkout runs on it meanwhile. That is why a
// pinned connection which has already run something waits for the writer's
// turn with its connection: the connection cannot go back to the pool.
func TestPinnedConnectionKeepsItsConnection(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), poolTestGuard)
	defer cancel()
	db, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	pool := sqlitePoolOf(db)
	if pool == nil {
		t.Fatal("the database file has no connection pool of its own")
	}
	pinned, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer pinned.Close()
	if held, _ := poolState(pool); held != 0 {
		t.Fatalf("a checkout that has run nothing holds %d connections", held)
	}
	// Its first statement is a write: the turn first, then the connection.
	if _, err := pinned.ExecContext(ctx, `CREATE TEMP TABLE pinned_state(v INTEGER)`); err != nil {
		t.Fatal(err)
	}
	if held, _ := poolState(pool); held != 1 {
		t.Fatalf("the pinned connection holds %d connections after its first statement, want 1", held)
	}
	other, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	var seen int
	if err := other.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_temp_master WHERE name='pinned_state'`).Scan(&seen); err != nil || seen != 0 {
		t.Fatalf("another checkout sees %d of the pinned connection's TEMP tables (%v), want none", seen, err)
	}
	if _, err := pinned.ExecContext(ctx, `INSERT INTO pinned_state VALUES(7)`); err != nil {
		t.Fatal(err)
	}
	tx, err := pinned.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE pinned_state SET v=v+1`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var v int
	if err := pinned.QueryRowContext(ctx, `SELECT v FROM pinned_state`).Scan(&v); err != nil || v != 8 {
		t.Fatalf("v=%d (%v), want the 8 this connection wrote", v, err)
	}
	if _, err := pinned.ExecContext(ctx, `DROP TABLE pinned_state`); err != nil {
		t.Fatal(err)
	}
	if held, _ := poolState(pool); held != 2 {
		t.Fatalf("%d connections held by the two pinned connections, want 2", held)
	}
	if err := errors.Join(other.Close(), pinned.Close()); err != nil {
		t.Fatal(err)
	}
	if held, _ := poolState(pool); held != 0 {
		t.Fatalf("%d connections held after both pinned connections closed", held)
	}
}

// A write prepared on the database has no connection to be prepared on: it
// is prepared, from the connection's statement cache, each time it runs,
// after its turn. Until then it holds no connection either.
func TestPreparedWriteTakesItsTurnEachTimeItRuns(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), poolTestGuard)
	defer cancel()
	db, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	pool, gate := sqlitePoolOf(db), gateOfDB(ctx, db)
	if pool == nil || gate == nil {
		t.Fatal("the database file has no connection pool or write gate of its own")
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE prepared_writes(id INTEGER PRIMARY KEY, v TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	insert, err := db.PrepareContext(ctx, `INSERT INTO prepared_writes(v) VALUES(?) RETURNING id`)
	if err != nil {
		t.Fatal(err)
	}
	defer insert.Close()
	update, err := db.PrepareContext(ctx, `UPDATE prepared_writes SET v=? WHERE id=?`)
	if err != nil {
		t.Fatal(err)
	}
	defer update.Close()
	for want := int64(1); want <= 3; want++ {
		var id int64
		if err := insert.QueryRowContext(ctx, "new").Scan(&id); err != nil || id != want {
			t.Fatalf("insert %d returned id %d (%v)", want, id, err)
		}
	}
	res, err := update.ExecContext(ctx, "changed", 2)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("the prepared update changed %d rows (%v), want 1", n, err)
	}

	holder, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback()
	done := make(chan error, 1)
	go func() {
		// It waits for its turn however long this machine takes.
		_, err := update.ExecContext(WithSQLiteWriterTurn(ctx), "queued", 3)
		done <- err
	}()
	reach(ctx, t, "the prepared write to queue at the gate", func() bool {
		select {
		case err := <-done:
			t.Fatalf("the prepared write ended while another writer held the turn: %v", err)
		default:
		}
		waiting, _ := writersQueued(gate)
		return waiting == 1
	})
	if held, _ := poolState(pool); held != 1 {
		t.Fatalf("%d connections held while the prepared write waits for its turn, want only the active writer's", held)
	}
	if err := holder.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatalf("the prepared write never ran: %v", ctx.Err())
	}
	var changed, queuedRow string
	if err := db.QueryRowContext(ctx, `SELECT (SELECT v FROM prepared_writes WHERE id=2), (SELECT v FROM prepared_writes WHERE id=3)`).Scan(&changed, &queuedRow); err != nil {
		t.Fatal(err)
	}
	if changed != "changed" || queuedRow != "queued" {
		t.Fatalf("rows 2 and 3 read %q and %q, want what the prepared update wrote", changed, queuedRow)
	}
}

// database/sql lets a statement prepared on a pinned connection be closed
// after that connection. By then the SQLite connection may be running another
// checkout's statement, and SQLite's handle takes one caller at a time, so
// the statement is left for the connection's next holder to finalize.
func TestStatementClosedAfterItsPinnedConnection(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), poolTestGuard)
	defer cancel()
	db, err := sql.Open("sqlite-cached", filepath.Join(t.TempDir(), "late.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	stmt, err := conn.PrepareContext(ctx, `SELECT 41 + ?`)
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	var got int
	if err := stmt.QueryRowContext(ctx, 1).Scan(&got); err != nil || got != 42 {
		t.Fatalf("the pinned statement returned %d (%v)", got, err)
	}
	var native *sqliteConn
	if err := conn.Raw(func(dc any) error {
		native = dc.(*stmtConn).sqliteConn
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if native == nil {
		t.Fatal("the pinned connection ran a statement and has no SQLite connection")
	}
	late := func() int {
		native.lateMu.Lock()
		defer native.lateMu.Unlock()
		return len(native.late)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if err := stmt.Close(); err != nil {
		t.Fatal(err)
	}
	if n := late(); n != 1 {
		t.Fatalf("%d statements left for the connection's next holder, want the one closed after its checkout", n)
	}
	// The next checkout gets the same connection and finalizes it first.
	if err := db.QueryRowContext(ctx, `SELECT 7`).Scan(&got); err != nil || got != 7 {
		t.Fatalf("the next checkout read %d (%v)", got, err)
	}
	if n := late(); n != 0 || native.hasLate.Load() {
		t.Fatalf("%d statements still wait to be finalized after the connection's next use", n)
	}
}

// poolTestConn stands in for a SQLite connection where a test only follows
// who holds it and whether it was closed.
type poolTestConn struct {
	driver.Conn
	closed *atomic.Int32
}

func (c poolTestConn) Close() error {
	c.closed.Add(1)
	return nil
}

func newTestConns(capacity int) (pool *sqliteConns, closed *atomic.Int32) {
	closed = new(atomic.Int32)
	open := func(context.Context) (*sqliteConn, error) {
		return &sqliteConn{inner: poolTestConn{closed: closed}, sessionReady: true}, nil
	}
	return newSQLiteConns(open, nil, capacity), closed
}

type heldCloseSQLiteConn struct {
	driver.Conn
	entered chan struct{}
	release chan struct{}
	done    chan struct{}
}

func (c heldCloseSQLiteConn) Close() error {
	close(c.entered)
	<-c.release
	close(c.done)
	return nil
}

func TestAbandonedSQLiteWriterKeepsTurnUntilNativeClose(t *testing.T) {
	ctx := t.Context()
	gate := &writeGate{slot: make(chan struct{}, 1)}
	if err := gate.acquire(ctx); err != nil {
		t.Fatal(err)
	}
	inner := heldCloseSQLiteConn{entered: make(chan struct{}), release: make(chan struct{}), done: make(chan struct{})}
	conn := &sqliteConn{inner: inner, gate: gate, backgroundRetire: true}
	conn.discarded.Store(true)
	pool := &sqliteConns{gate: gate, live: 1}
	checkout := &stmtConn{sqliteConn: conn, pool: pool, inTx: true, txOpen: true, txGate: gate}
	closed := make(chan error, 1)
	go func() { closed <- checkout.Close() }()
	<-inner.entered
	if err := gate.acquire(context.WithValue(ctx, noSQLiteWriterWaitKey{}, true)); !errors.Is(err, errWriterWait) {
		if err == nil {
			gate.release()
		}
		t.Errorf("next writer during native close: got %v, want %v", err, errWriterWait)
	}
	close(inner.release)
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	<-inner.done
	if held, _ := poolState(pool); held != 0 {
		t.Fatalf("abandoned connection still counts as held: %d", held)
	}
	if err := gate.acquire(ctx); err != nil {
		t.Fatalf("next writer after native close: %v", err)
	}
	gate.release()
}

// The writer whose turn it is gets the next connection, ahead of a caller
// that has waited longer: the gate lets no other writer run until that one
// has. A request that waits for a connection sees the wait as pool acquire.
func TestConnectionGoesFirstToTheWriterWhoseTurnItIs(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), poolTestGuard)
	defer cancel()
	pool, _ := newTestConns(1)
	only, err := pool.take(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan string, 2)
	var takers sync.WaitGroup
	defer takers.Wait()
	defer cancel()
	take := func(ctx context.Context, name string, writer bool) {
		takers.Go(func() {
			conn, err := pool.take(ctx, writer)
			if err != nil {
				served <- name + ": " + err.Error()
				return
			}
			served <- name
			_ = pool.put(conn, true)
		})
	}
	request, trace := WithQueryStats(ctx)
	take(request, "read", false)
	reach(ctx, t, "the read to wait for a connection", func() bool { return trace.WaitTimes().PoolAcquire > 0 })
	take(ctx, "writer", true)
	reach(ctx, t, "the writer to wait for a connection", func() bool {
		_, waiting := poolState(pool)
		return waiting == 2
	})
	if err := pool.put(only, true); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"writer", "read"} {
		select {
		case got := <-served:
			if got != want {
				t.Fatalf("the connection went to %q, want %q", got, want)
			}
		case <-ctx.Done():
			t.Fatalf("%q got no connection: %v", want, ctx.Err())
		}
	}
	takers.Wait()
	if held, waiting := poolState(pool); held != 0 || waiting != 0 {
		t.Fatalf("held=%d waiting=%d after both callers gave the connection back", held, waiting)
	}
	if pool.waited.Load() <= 0 {
		t.Fatal("the pool did not count the wait for a connection")
	}
}

// A caller that stops waiting leaves the queue, and the connection it waited
// for serves the next caller.
func TestConnectionWaiterLeavesWithItsContext(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), poolTestGuard)
	defer cancel()
	pool, _ := newTestConns(1)
	only, err := pool.take(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	request, giveUp := context.WithCancel(ctx)
	defer giveUp()
	left := make(chan error, 1)
	go func() {
		_, err := pool.take(request, false)
		left <- err
	}()
	reach(ctx, t, "the caller to wait for a connection", func() bool {
		_, waiting := poolState(pool)
		return waiting == 1
	})
	giveUp()
	select {
	case err := <-left:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("take returned %v, want the caller's context error", err)
		}
	case <-ctx.Done():
		t.Fatalf("the caller kept waiting after its context ended: %v", ctx.Err())
	}
	if held, waiting := poolState(pool); held != 1 || waiting != 0 {
		t.Fatalf("held=%d waiting=%d after the caller left, want 1 and 0", held, waiting)
	}
	if err := pool.put(only, true); err != nil {
		t.Fatal(err)
	}
	again, err := pool.take(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if again != only {
		t.Fatal("the pool opened another connection instead of handing out the idle one")
	}
	if err := pool.put(again, true); err != nil {
		t.Fatal(err)
	}
}

// A new connection reads the schema first, which takes seconds on a cold disk. Whoever
// waits for it gets one that comes back meanwhile, and the new one serves the next.
func TestConnectionThatComesBackIsNotKeptFromAWaiter(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), poolTestGuard)
	defer cancel()
	pool, _ := newTestConns(3)
	first, err := pool.take(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	quick, disk := pool.open, make(chan struct{})
	pool.open = func(ctx context.Context) (*sqliteConn, error) {
		select {
		case <-disk:
			return quick(ctx)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	type taken struct {
		conn *sqliteConn
		err  error
	}
	next := make(chan taken, 1)
	go func() {
		conn, err := pool.take(ctx, false)
		next <- taken{conn, err}
	}()
	reach(ctx, t, "the caller to wait for a connection", func() bool {
		_, waiting := poolState(pool)
		return waiting == 1
	})
	if err := pool.put(first, true); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-next:
		if got.err != nil || got.conn != first {
			t.Fatalf("the caller got %p, %v, want the one that came back", got.conn, got.err)
		}
	case <-ctx.Done():
		t.Fatal("the caller waited for the disk although a connection was free")
	}
	close(disk)
	reach(ctx, t, "the new connection to be ready", func() bool {
		pool.mu.Lock()
		defer pool.mu.Unlock()
		return pool.live == 2 && len(pool.idle) == 1
	})
	if err := pool.put(first, true); err != nil {
		t.Fatal(err)
	}
}

// Whoever closes the database may replace its file next, which Windows refuses while
// it is open. One on a disk that no longer answers is not waited for without end.
func TestCloseWaitsForAConnectionBeingOpened(t *testing.T) {
	for _, tc := range []struct {
		name  string
		takes time.Duration
		ended bool
	}{{"ends when it is told to", time.Second, true}, {"hangs", time.Hour, false}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				pool, closed := newTestConns(2)
				first, err := pool.take(t.Context(), false)
				if err != nil {
					t.Fatal(err)
				}
				quick := pool.open
				pool.open = func(ctx context.Context) (*sqliteConn, error) {
					<-ctx.Done()
					time.Sleep(tc.takes)
					return quick(ctx)
				}
				refused := make(chan error, 1)
				go func() {
					_, err := pool.take(t.Context(), false)
					refused <- err
				}()
				synctest.Wait()
				if err := pool.close(); err != nil {
					t.Fatal(err)
				}
				if ended := closed.Load() == 1; ended != tc.ended {
					t.Fatalf("the connection being opened was closed when close returned: %t, want %t", ended, tc.ended)
				}
				if err := <-refused; !errors.Is(err, errSQLiteClosed) {
					t.Fatalf("the caller got %v", err)
				}
				if err := pool.put(first, true); err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Hour) // the disk answers after all
			})
		})
	}
}

// A connection that is closed instead of kept leaves its place to a caller
// waiting for one, which opens a new connection there.
func TestWaiterOpensAConnectionInAClosedOnesPlace(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), poolTestGuard)
	defer cancel()
	pool, closed := newTestConns(1)
	faulted, err := pool.take(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	type taken struct {
		conn *sqliteConn
		err  error
	}
	next := make(chan taken, 1)
	go func() {
		conn, err := pool.take(ctx, false)
		next <- taken{conn, err}
	}()
	reach(ctx, t, "the caller to wait for a connection", func() bool {
		_, waiting := poolState(pool)
		return waiting == 1
	})
	if err := pool.put(faulted, false); err != nil {
		t.Fatal(err)
	}
	if n := closed.Load(); n != 1 {
		t.Fatalf("%d connections closed, want the one that was not kept", n)
	}
	select {
	case got := <-next:
		if got.err != nil {
			t.Fatal(got.err)
		}
		if got.conn == faulted {
			t.Fatal("the closed connection was handed to the next caller")
		}
		if held, waiting := poolState(pool); held != 1 || waiting != 0 {
			t.Fatalf("held=%d waiting=%d, want the one new connection", held, waiting)
		}
		if err := pool.put(got.conn, true); err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatalf("the waiting caller got no connection: %v", ctx.Err())
	}
}

// Closing the pool fails the callers waiting for a connection the way a
// closed database does, closes the idle connections before it returns, and
// closes a connection still in use when its holder gives it back.
func TestClosingThePoolClosesItsConnections(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), poolTestGuard)
	defer cancel()

	// Callers match a closed database by its text.
	closedDB, err := sql.Open("sqlite-cached", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := closedDB.Close(); err != nil {
		t.Fatal(err)
	}
	if want := closedDB.PingContext(ctx); want == nil || want.Error() != errSQLiteClosed.Error() {
		t.Fatalf("the pool's closed error reads %q, database/sql's reads %v", errSQLiteClosed, want)
	}

	quiet, closed := newTestConns(2)
	idle, err := quiet.take(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := quiet.put(idle, true); err != nil {
		t.Fatal(err)
	}
	if err := quiet.close(); err != nil {
		t.Fatal(err)
	}
	if n := closed.Load(); n != 1 {
		t.Fatalf("%d connections closed when the pool closed, want its idle one", n)
	}

	busy, closed := newTestConns(1)
	inUse, err := busy.take(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	waiter := make(chan error, 1)
	go func() {
		_, err := busy.take(ctx, false)
		waiter <- err
	}()
	reach(ctx, t, "the caller to wait for a connection", func() bool {
		_, waiting := poolState(busy)
		return waiting == 1
	})
	if err := busy.close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-waiter:
		if !errors.Is(err, errSQLiteClosed) {
			t.Fatalf("the waiting caller got %v, want the closed database's error", err)
		}
	case <-ctx.Done():
		t.Fatalf("the caller kept waiting on a closed pool: %v", ctx.Err())
	}
	if n := closed.Load(); n != 0 {
		t.Fatalf("%d connections closed while one was still in use, want none yet", n)
	}
	if err := busy.put(inUse, true); err != nil {
		t.Fatal(err)
	}
	if n := closed.Load(); n != 1 {
		t.Fatalf("%d connections closed after the last holder gave its connection back, want 1", n)
	}
	if _, err := busy.take(ctx, false); !errors.Is(err, errSQLiteClosed) {
		t.Fatalf("take on a closed pool returned %v", err)
	}
	if held, waiting := poolState(busy); held != 0 || waiting != 0 {
		t.Fatalf("held=%d waiting=%d on a closed pool", held, waiting)
	}
}
