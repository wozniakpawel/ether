package store

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestGivingReadIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		r := &givingRead{ctx: t.Context(), start: start, since: start, busy: func() bool { return true }}
		for worked := time.Duration(0); worked < giveWayAfter; worked += giveWayEvery {
			if err := r.giveWay(); err != nil || r.waited != 0 {
				t.Fatalf("paused after %v of work: %v, %v", worked, r.waited, err)
			}
			time.Sleep(giveWayEvery)
		}
		for r.waited < giveWayTotal {
			before := r.waited
			if err := r.giveWay(); err != nil || r.waited == before || r.waited-before > giveWayPause {
				t.Fatalf("one pause took %v: %v", r.waited-before, err)
			}
			time.Sleep(giveWayEvery)
		}
		end := time.Now()
		time.Sleep(giveWayEvery)
		if err := r.giveWay(); err != nil || time.Since(end) != giveWayEvery {
			t.Fatalf("still pausing after %v: %v", r.waited, err)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithTimeout(t.Context(), giveWayAfter+giveWayPoll/2)
		defer stop()
		now := time.Now()
		r := &givingRead{ctx: ctx, start: now, since: now, busy: func() bool { return true }}
		time.Sleep(giveWayAfter)
		if err := r.giveWay(); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("a stop did not end the pause: %v", err)
		}
	})
}

func TestLongReadsTakeTurnsAndGiveWay(t *testing.T) {
	db, _, err := OpenWith(t.Context(), Options{DataDir: t.TempDir(), Logger: storeLog()})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	clients := NewCatalogueReadGate(db, db)
	ctx := t.Context()
	giveWay, id, done, err := LongRead(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if !LongReadRunning(ctx, db) {
		t.Fatal("the read does not count as running")
	}
	waiting, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, _, err := LongRead(waiting, db); !errors.Is(err, context.Canceled) {
		t.Fatalf("a second read did not wait its turn: %v", err)
	}
	// A client waits for this one, so it takes no turn and does not pause.
	_, urgent, urgentDone, err := LongRead(WithClientWaiting(ctx, func() bool { return true }), db)
	if err != nil {
		t.Fatal(err)
	}
	served := clients.ClientRequest()
	if r, _ := givingReads.Load(id); !r.(*givingRead).busy() {
		t.Fatal("the read does not see the client")
	}
	if r, _ := givingReads.Load(urgent); r.(*givingRead).busy() {
		t.Fatal("a read a client waits for gives way")
	}
	urgentDone()
	served()

	var n, sum int
	if err := db.QueryRowContext(ctx, `WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x<1000)
		SELECT COUNT(*), SUM(x) FROM c WHERE `+giveWay, id).Scan(&n, &sum); err != nil || n != 1000 || sum != 500500 {
		t.Fatalf("read %d rows, sum %d: %v", n, sum, err)
	}
	done()
	done()
	if LongReadRunning(ctx, db) {
		t.Fatal("the read still runs")
	}
	if _, _, next, err := LongRead(ctx, db); err != nil {
		t.Fatal(err)
	} else {
		next()
	}
}

// A step of background work waits for clients, but it does not wait for ever.
func TestGiveWayIsBounded(t *testing.T) {
	db, _, err := OpenWith(t.Context(), Options{DataDir: t.TempDir(), Logger: storeLog()})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	clients := NewCatalogueReadGate(db, db)
	if err := GiveWay(t.Context(), db, time.Hour); err != nil {
		t.Fatalf("without clients: %v", err)
	}
	defer clients.ClientRequest()()
	if err := GiveWay(t.Context(), db, 2*giveWayPoll); err != nil {
		t.Fatalf("beside a client: %v", err)
	}
	stopped, stop := context.WithCancel(t.Context())
	stop()
	if err := GiveWay(stopped, db, time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatalf("a stop did not end the wait: %v", err)
	}
}
