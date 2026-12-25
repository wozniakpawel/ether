package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"sync"
	"sync/atomic"
	"time"

	"modernc.org/sqlite"
)

// A statement that reads for minutes cannot be paused from outside, and one
// that is cancelled for a client starts over. Ether's own long reads
// therefore call ether_give_way for each row: it pauses the statement while a
// client waits for a page.
const (
	giveWayEvery = 20 * time.Millisecond // work between two looks at the clients
	giveWayPause = time.Second           // longest pause at one look
	giveWayTotal = 2 * time.Minute       // longest pause of one statement
	// giveWayAfter is what a statement may work before it gives way: where
	// the disk is quick, most are done by then and disturb nobody.
	giveWayAfter = 500 * time.Millisecond
	giveWayPoll  = 10 * time.Millisecond
)

type givingRead struct {
	ctx    context.Context
	busy   func() bool
	start  time.Time
	since  time.Time
	waited time.Duration
}

var (
	givingReads  sync.Map // int64 -> *givingRead
	givingReadID atomic.Int64
)

func init() {
	sqlite.MustRegisterScalarFunction("ether_give_way", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		id, _ := args[0].(int64)
		if r, ok := givingReads.Load(id); ok {
			if err := r.(*givingRead).giveWay(); err != nil {
				return nil, err
			}
		}
		return int64(1), nil
	})
}

func (r *givingRead) giveWay() error {
	now := time.Now()
	if now.Sub(r.since) < giveWayEvery {
		return nil
	}
	if now.Sub(r.start)-r.waited >= giveWayAfter && r.waited < giveWayTotal && r.busy() {
		end := now.Add(min(giveWayPause, giveWayTotal-r.waited))
		poll := time.NewTicker(giveWayPoll)
		defer poll.Stop()
		for r.busy() && time.Now().Before(end) {
			select {
			case <-r.ctx.Done():
				return r.ctx.Err()
			case <-poll.C:
			}
		}
		r.waited += time.Since(now)
	}
	r.since = time.Now()
	return nil
}

type clientWaitsKey struct{}

// WithClientWaiting marks work a client may come to wait for. While waiting
// reports true, its long reads give way to nobody.
func WithClientWaiting(ctx context.Context, waiting func() bool) context.Context {
	return context.WithValue(ctx, clientWaitsKey{}, waiting)
}

// GiveWayCondition is the condition a long read evaluates for every row. It
// takes LongRead's id, and on PostgreSQL it is always true.
func GiveWayCondition(d Dialect) string {
	if d == Postgres {
		return "CAST(? AS BIGINT) IS NOT NULL"
	}
	return "ether_give_way(?)=1"
}

// LongRead lets one of Ether's own long reads of db give way to clients.
// giveWay is GiveWayCondition and id its argument; done ends the read. Long
// reads of a database run one at a time, except those a client waits for.
func LongRead(ctx context.Context, db *sql.DB) (giveWay string, id int64, done func(), err error) {
	condition := GiveWayCondition(DialectOf(db))
	if DialectOf(db) == Postgres {
		return condition, 0, func() {}, nil
	}
	gate := gateOfDB(ctx, db)
	if gate == nil {
		return condition, 0, func() {}, ctx.Err()
	}
	urgent, _ := ctx.Value(clientWaitsKey{}).(func() bool)
	if urgent == nil {
		urgent = func() bool { return false }
	}
	release := func() {}
	poll := time.NewTicker(giveWayPoll)
	defer poll.Stop()
	for held := false; !held && !urgent(); {
		select {
		case gate.longRead <- struct{}{}:
			held = true
			release = func() { <-gate.longRead }
		case <-ctx.Done():
			return "", 0, nil, ctx.Err()
		case <-poll.C:
		}
	}
	// A paused read keeps its snapshot, and with it the WAL.
	endRead := BeginLongRead(db, "one of Ether's own long reads")
	id = givingReadID.Add(1)
	now := time.Now()
	givingReads.Store(id, &givingRead{ctx: ctx, start: now, since: now, busy: func() bool {
		return gate.clients.Load().ClientBusy() && !urgent()
	}})
	return condition, id, sync.OnceFunc(func() {
		givingReads.Delete(id)
		endRead()
		release()
	}), nil
}

// LongReadRunning reports whether one of Ether's own long reads of db runs.
func LongReadRunning(ctx context.Context, db *sql.DB) bool {
	gate := gateOfDB(ctx, db)
	return gate != nil && len(gate.longRead) > 0
}

// GiveWay waits while a client waits for a page, but not longer than limit.
// Background work that goes on in small steps calls it before each of them.
func GiveWay(ctx context.Context, db *sql.DB, limit time.Duration) error {
	gate := gateOfDB(ctx, db)
	if gate == nil {
		return ctx.Err()
	}
	end := time.Now().Add(limit)
	for gate.clients.Load().ClientBusy() && time.Now().Before(end) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(giveWayPoll):
		}
	}
	return ctx.Err()
}
