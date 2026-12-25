package store

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"testing"
	"time"
)

// Whoever saves waits for a truncate, so it has nothing left to write or sync. A
// copy that a commit overtook, or that a reader cut short, has written its pages and
// not synced them, and a truncate would do that under the writer's turn. It gives
// way, and the next copy syncs them with nobody waiting.
func TestTruncateLeavesNothingToWriteWhileWritersWait(t *testing.T) {
	ctx := t.Context()
	db, gate, _ := openHoldDB(t)
	exec := func(query string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var pageSize int64
	if err := conn.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&pageSize); err != nil {
		t.Fatal(err)
	}
	frameBytes := pageSize + walFrameHeaderBytes
	passive := func() (frames, copied int) {
		t.Helper()
		busy, frames, copied, err := walCheckpoint(ctx, conn, "PASSIVE")
		if err != nil || busy != 0 {
			t.Fatalf("copy: busy=%d err=%v", busy, err)
		}
		return frames, copied
	}
	truncate := func(want bool) {
		t.Helper()
		done, blocked, err := tryReclaimWAL(ctx, conn, frameBytes, 0, nil)
		if err != nil || blocked || done != want || (measuredWAL(t, gate) == 0) != want {
			t.Fatalf("truncated %v, blocked %v, %v, WAL of %d bytes; want truncated %v", done, blocked, err, measuredWAL(t, gate), want)
		}
	}
	unsynced := func() int64 {
		gate.mu.Lock()
		defer gate.mu.Unlock()
		return int64(gate.walUnsynced) * frameBytes
	}

	// A large copy that ends before the end of the WAL, as when somebody has
	// committed meanwhile: two megabytes are in the file and not on the disk, and
	// what is left to copy is small. That stays refused, however often it is tried.
	exec(holdRows)
	unpin := pinSnapshot(t, db)
	exec(`INSERT INTO hold_rows(v) VALUES (x'cafe')`)
	if frames, copied := passive(); copied == 0 || copied >= frames || int64(frames-copied)*frameBytes > maxReclaimTail {
		t.Fatalf("copied %d of %d frames, want all but a short tail", copied, frames)
	}
	unpin()
	if unsynced() <= maxReclaimTail {
		t.Fatalf("%d bytes are not synced; the test proves nothing", unsynced())
	}
	for range reclaimTailTries + 5 {
		truncate(false)
	}
	// The next copy reaches the end and syncs all of it, outside the turn.
	passive()
	if unsynced() != 0 {
		t.Fatalf("%d bytes are not synced after a complete copy", unsynced())
	}
	truncate(true)
	if gate.walWritten != 0 {
		t.Fatalf("a truncate wrote %d bytes while writers waited", gate.walWritten)
	}

	// Somebody saves after every single copy. After reclaimTailTries of them the
	// truncate takes the one short commit along: background work is not held for
	// good. A large one it never takes.
	for range reclaimTailTries {
		exec(`INSERT INTO hold_rows(v) VALUES (x'cafe')`)
		keep := pinSnapshot(t, db) // else the commit after the copy would begin the WAL again
		passive()
		exec(`INSERT INTO hold_rows(v) VALUES (x'cafe')`)
		truncate(false)
		keep()
	}
	keep := pinSnapshot(t, db)
	passive()
	exec(holdRows)
	keep()
	truncate(false)
	keep = pinSnapshot(t, db)
	passive()
	exec(`INSERT INTO hold_rows(v) VALUES (x'beef')`)
	keep()
	truncate(true)
	if gate.walWritten == 0 || gate.walWritten > maxReclaimTail {
		t.Fatalf("the truncate wrote %d bytes, want one short commit", gate.walWritten)
	}

	// What no copy could sync counts until Ether has synced it itself.
	short := `INSERT INTO hold_rows(v) VALUES (x'f00d')`
	overtaken := func(query string) {
		t.Helper()
		exec(query)
		unpin := pinSnapshot(t, db)
		exec(short)
		passive()
		unpin()
	}
	later := func(d time.Duration, last bool) {
		gate.mu.Lock()
		defer gate.mu.Unlock()
		if gate.walTailSince = gate.walTailSince.Add(-d); last {
			gate.walTailLast = gate.walTailLast.Add(-d)
		}
	}
	overtaken(holdRows)
	for range reclaimTailTries + 5 {
		truncate(false)
		unpin := pinSnapshot(t, db)
		exec(short)
		passive()
		unpin()
	}
	if unsynced() <= maxReclaimTail {
		t.Fatalf("%d bytes count as not synced; the test proves nothing", unsynced())
	}
	// A copy may take longer than the pause that ends a row of refusals.
	since := gate.walTailSince
	unpin = pinSnapshot(t, db)
	exec(short)
	passive()
	unpin()
	gate.mu.Lock()
	gate.walTailLast, gate.walTailCopy = gate.walTailLast.Add(-2*reclaimTailPause), false // the last attempt was before the copy
	gate.mu.Unlock()
	gate.noteCheckpoint(gate.walCopied+1, gate.walCopied, gate.walTailLast.Add(reclaimTailPause/2))
	truncate(false)
	if !gate.walTailSince.Equal(since) {
		t.Fatal("a long copy ended the row of refusals")
	}
	later(reclaimTailWait, false)
	overtaken(holdRows) // much that the system may not have written yet
	truncate(false)
	gate.synced.fault = func() error { return errors.New("the disk refuses") }
	if gate.syncCopied() || unsynced() <= maxReclaimTail {
		t.Fatalf("a sync that failed left %d bytes to count", unsynced())
	}
	gate.synced.fault = nil
	if !gate.syncCopied() || unsynced() != 0 {
		t.Fatalf("%d bytes are not synced after the sync", unsynced())
	}
	truncate(true)

	// A refusal of long ago doesn't count, whether the WAL has begun again since or
	// not, and a WAL that has is known by its header, also when more of it is copied
	// than of the one before.
	overtaken(short)
	truncate(false)
	later(time.Hour, true)
	overtaken(holdRows)
	truncate(false)
	later(reclaimTailWait, false)
	passive()
	exec(short) // begins the WAL again
	passive()
	overtaken(holdRows)
	truncate(false)
	passive()
	before := gate.walCopied
	overtaken(holdRows + `;` + holdRows)
	if gate.walCopied <= before || gate.walUnsynced != gate.walCopied {
		t.Fatalf("%d frames of a new WAL copied, %d before, %d count as not synced", gate.walCopied, before, gate.walUnsynced)
	}
	passive()
	truncate(true)

	var found int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM hold_rows WHERE v IN (x'cafe',x'beef')`).Scan(&found); err != nil || found != 2*reclaimTailTries+2 {
		t.Fatalf("%d short commits in the database, %v; want %d", found, err, 2*reclaimTailTries+2)
	}
}

// Bulk writers and the steps of an update wait for the truncate. It comes, whatever is
// written meanwhile. The clock is held: a round moves it on by as much as it says.
func TestTruncateComesWhoeverWrites(t *testing.T) {
	const megabyte = `INSERT INTO hold_rows(v) WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<300) SELECT zeroblob(3000) FROM n`
	const small = `INSERT INTO hold_rows(v) VALUES (x'cafe')`
	for _, tc := range []struct {
		name, during string // what is committed during every copy
		round        time.Duration
		unsyncable   bool
		first, later time.Duration // the longest that the first hold and each later one may last
		least        time.Duration
	}{
		{name: "a megabyte during every copy", during: megabyte, round: 5 * time.Second, first: 2 * time.Minute, later: 30 * time.Second, least: reclaimTailWait},
		{name: "a small save every 3 seconds, and a slow sync", during: small, round: 3 * time.Second, first: 20 * time.Second, later: 20 * time.Second},
		{name: "a disk that can't be synced", during: megabyte, round: 5 * time.Second, unsyncable: true, first: 13 * time.Minute, later: 13 * time.Minute, least: reclaimTailEnd},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db, gate, _ := openHoldDB(t)
			exec := func(query string) {
				t.Helper()
				if _, err := db.ExecContext(ctx, query); err != nil {
					t.Fatal(err)
				}
			}
			conn, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			var pageSize int64
			if err := conn.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&pageSize); err != nil {
				t.Fatal(err)
			}
			if tc.unsyncable {
				gate.synced.fault = func() error { return errors.New("the disk refuses") }
			}
			for hold := range 4 {
				exec(holdRows)
				held, most, began := time.Duration(0), tc.first, time.Now()
				if hold > 0 {
					most = tc.later
				}
				for {
					unpin := pinSnapshot(t, db) // what follows is not in the copy
					exec(tc.during)
					if _, _, _, err := walCheckpoint(ctx, conn, "PASSIVE"); err != nil {
						t.Fatal(err)
					}
					unpin()
					gate.syncCopied()
					done, _, err := tryReclaimWAL(ctx, conn, pageSize+walFrameHeaderBytes, 0, nil)
					if err != nil {
						t.Fatal(err)
					}
					if done {
						break
					}
					if held += tc.round; held > most {
						t.Fatalf("hold %d still lasts after %s", hold+1, held)
					}
					gate.mu.Lock()
					gate.walTailSince = gate.walTailSince.Add(-tc.round)
					gate.mu.Unlock()
				}
				if hold == 0 && held+time.Since(began) < tc.least { // the real seconds count as well
					t.Fatalf("a megabyte was written with everybody waiting after only %s", held)
				}
				t.Logf("hold %d: %s, wrote %d KB with everybody waiting", hold+1, held, gate.walWritten>>10)
			}
			if !tc.unsyncable && gate.walWritten > reclaimTailMost {
				t.Fatalf("a truncate wrote %d bytes with everybody waiting", gate.walWritten)
			}
		})
	}

	// Whoever writes in long turns, one after the other, always has the turn when the
	// truncate asks for it.
	t.Run("turns without a gap", func(t *testing.T) {
		ctx := t.Context()
		db, gate, _ := openHoldDB(t)
		if _, err := db.ExecContext(ctx, small); err != nil {
			t.Fatal(err)
		}
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if _, _, _, err := walCheckpoint(ctx, conn, "PASSIVE"); err != nil {
			t.Fatal(err)
		}
		turn, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := turn.ExecContext(ctx, small); err != nil {
			t.Fatal(err)
		}
		for range 3 {
			if done, _, err := tryReclaimWAL(ctx, conn, 4096+walFrameHeaderBytes, 0, nil); done || err != nil {
				t.Fatalf("truncated %v beside a turn, %v", done, err)
			}
		}
		gate.mu.Lock()
		if gate.walTailRefusals != 3 {
			t.Errorf("%d of 3 attempts without the turn count as refused", gate.walTailRefusals)
		}
		gate.walTailSince = gate.walTailSince.Add(-reclaimTailWait)
		gate.mu.Unlock()
		go func() { // the turn ends once the truncate stands in the line
			for waits := 0; waits == 0; time.Sleep(time.Millisecond) {
				gate.mu.Lock()
				waits = gate.foreground.Len()
				gate.mu.Unlock()
			}
			_ = turn.Commit()
		}()
		if done, _, err := tryReclaimWAL(ctx, conn, 4096+walFrameHeaderBytes, 0, ctx); !done || err != nil {
			t.Fatalf("not truncated after the turn it waited for: %v", err)
		}

		// A place in the line is given up when the hold ends, and only the reclaimer
		// takes one.
		if turn, err = db.BeginTx(ctx, nil); err != nil {
			t.Fatal(err)
		}
		defer turn.Rollback()
		gate.mu.Lock()
		gate.walTailRefusals, gate.walTailSince, gate.walTailLast = 1, time.Now().Add(-reclaimTailWait), time.Now()
		gate.mu.Unlock()
		if done, _, err := tryReclaimWAL(ctx, conn, 4096+walFrameHeaderBytes, 0, nil); done || err != nil {
			t.Fatalf("the checkpointer: truncated %v, %v", done, err)
		}
		held, over := context.WithCancel(ctx)
		go func() {
			for waits := 0; waits == 0; time.Sleep(time.Millisecond) {
				gate.mu.Lock()
				waits = gate.foreground.Len()
				gate.mu.Unlock()
			}
			over()
		}()
		if done, _, err := tryReclaimWAL(ctx, conn, 4096+walFrameHeaderBytes, 0, held); done || err != nil || gate.foreground.Len() != 0 {
			t.Fatalf("after the hold ended: truncated %v, %v, %d in the line", done, err, gate.foreground.Len())
		}
	})

	// A bulk writer that doesn't wait for the hold, half a gigabyte during one copy: that
	// is not taken along, with everybody waiting for minutes.
	t.Run("more than anybody saves", func(t *testing.T) {
		db, gate, _ := openHoldDB(t)
		if _, err := db.ExecContext(t.Context(), small); err != nil {
			t.Fatal(err)
		}
		const frame, frames = 4096 + walFrameHeaderBytes, 512 << 20 / 4096
		for _, refused := range []time.Duration{0, time.Minute, reclaimTailEnd, 24 * time.Hour} {
			gate.walTailSince, gate.walTailLast, gate.walTailRefusals = time.Now().Add(-refused), time.Now(), 1000
			if _, refuse := gate.truncateLeavesWork(frames, frame); !refuse {
				t.Fatalf("half a gigabyte goes along after %s", refused)
			}
		}
		if _, refuse := gate.truncateLeavesWork(reclaimTailLast/frame, frame); refuse {
			t.Fatal("what a save can bring never goes along")
		}
	})

	// The reclaimer and the checkpointer both sync, and a copy adds pages during the
	// second sync: they may not be on the disk.
	t.Run("two at once", func(t *testing.T) {
		db, gate, _ := openHoldDB(t)
		if _, err := db.ExecContext(t.Context(), small); err != nil {
			t.Fatal(err)
		}
		copied := func(frames int) { gate.noteCheckpoint(gate.walCopied+frames+1, gate.walCopied+frames, time.Now()) }
		copied(1000)
		syncs, begun, goOn := 0, make(chan struct{}), make(chan struct{})
		gate.synced.fault = func() error {
			if syncs++; syncs == 1 {
				close(begun)
				<-goOn
			} else {
				copied(30)
			}
			return nil
		}
		var both sync.WaitGroup
		both.Go(func() { gate.syncCopied() })
		<-begun
		copied(500)
		both.Go(func() { gate.syncCopied() })
		close(goOn)
		both.Wait()
		if syncs != 2 || gate.walUnsynced != 30 {
			t.Fatalf("after %d syncs %d frames count as not synced, want the 30 copied during the last", syncs, gate.walUnsynced)
		}
	})

	t.Run("readers that follow one another", func(t *testing.T) {
		ctx := t.Context()
		db, gate, _ := openHoldDB(t)
		hold := &walHold{done: make(chan struct{}), began: time.Now(), settled: -1}
		gate.mu.Lock()
		gate.walHold, gate.reclaiming = hold, true // the test makes the attempts
		gate.mu.Unlock()
		defer func() {
			gate.mu.Lock()
			gate.reclaiming = false
			gate.mu.Unlock()
		}()
		next := func(query string) (unpin func()) {
			t.Helper()
			if _, err := db.ExecContext(ctx, query); err != nil {
				t.Fatal(err)
			}
			return pinSnapshot(t, db)
		}
		reader := next(holdRows)
		for range 3 {
			last := reader
			reader = next(small)
			if err := gate.reclaimOnce(ctx, hold); err != nil || measuredWAL(t, gate) == 0 {
				t.Fatalf("truncated beside a reader: %v", err)
			}
			last()
		}
		gate.mu.Lock()
		gate.walTailSince = gate.walTailSince.Add(-reclaimTailWait)
		gate.mu.Unlock()
		late := next(small)
		reader()
		go func() { // the last one ends while the truncate waits
			for holder := ""; holder != "wal truncate"; time.Sleep(time.Millisecond) {
				gate.mu.Lock()
				holder = gate.holder
				gate.mu.Unlock()
			}
			late()
		}()
		if err := gate.reclaimOnce(ctx, hold); err != nil || measuredWAL(t, gate) != 0 {
			t.Fatalf("not truncated once the readers had ended: %v, WAL of %d bytes", err, measuredWAL(t, gate))
		}
	})
}

// A bulk writer between batches (WaitWALBudget) waits only for a WAL over
// its budget that this process can truncate, and then only until it has
// been: it waits on the WAL hold's events, never on a clock, and never
// gives up. Every wait below is for a state of the gate.
func TestWALBudgetWaitsOnlyForWhatCanBeTruncated(t *testing.T) {
	ctx := context.Background()
	t.Run("within budget", func(t *testing.T) {
		db, gate, _ := openHoldDB(t)
		if err := WaitWALBudget(ctx, db); err != nil {
			t.Fatal(err)
		}
		if n := holdCount(gate); n != 0 {
			t.Fatalf("%d holds began for a WAL of %d bytes", n, measuredWAL(t, gate))
		}
	})
	t.Run("empty WAL with a reader", func(t *testing.T) {
		db, gate, path := openHoldDB(t)
		if err := CheckpointFull(ctx, db); err != nil {
			t.Fatal(err)
		}
		defer pinOutside(t, path)()
		defer BeginLongRead(db, "maintenance read")()
		if size := measuredWAL(t, gate); size != 0 {
			t.Fatalf("WAL still has %d bytes", size)
		}
		if err := WaitWALBudget(ctx, db); err != nil {
			t.Fatal(err)
		}
		if n := holdCount(gate); n != 0 {
			t.Fatalf("%d holds began for an empty WAL", n)
		}
	})
	// Beta 8 waited 15 minutes here and failed the sync: under the fence
	// every checkpoint reports busy, so nothing could ever be truncated.
	t.Run("under the snapshot fence", func(t *testing.T) {
		db, gate, _ := openHoldDB(t)
		if _, err := db.ExecContext(ctx, holdRows); err != nil {
			t.Fatal(err)
		}
		gate.snapshot.Store(&fencedSnapshot{})
		defer gate.snapshot.Store(nil)
		if size := measuredWAL(t, gate); size <= holdBudget {
			t.Fatalf("WAL of %d bytes is within the %d-byte budget; the test proves nothing", size, holdBudget)
		}
		if err := WaitWALBudget(ctx, db); err != nil {
			t.Fatal(err)
		}
		if n := holdCount(gate); n != 0 {
			t.Fatalf("%d holds began under the fence", n)
		}
	})
	t.Run("reader in the pool", func(t *testing.T) {
		db, gate, _ := openHoldDB(t)
		end := pinSnapshot(t, db)
		if _, err := db.ExecContext(ctx, holdRows); err != nil {
			t.Fatal(err)
		}
		waited := make(chan error, 1)
		go func() { waited <- WaitWALBudget(ctx, db) }()
		awaitBulkWriterHeld(t, gate, waited)
		end()
		if err := <-waited; err != nil {
			t.Fatal(err)
		}
		if size := measuredWAL(t, gate); size > holdBudget {
			t.Fatalf("the writer went on with a WAL of %d bytes", size)
		}
	})
	t.Run("announced long read", func(t *testing.T) {
		db, gate, path := openHoldDB(t)
		endRead := pinOutside(t, path)
		endLongRead := BeginLongRead(db, "integrity check")
		if _, err := db.ExecContext(ctx, holdRows); err != nil {
			t.Fatal(err)
		}
		waited := make(chan error, 1)
		go func() { waited <- WaitWALBudget(ctx, db) }()
		awaitBulkWriterHeld(t, gate, waited)
		endRead()
		// Its connection is outside the pool: the end of the long read
		// is the event.
		endLongRead()
		if err := <-waited; err != nil {
			t.Fatal(err)
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		db, gate, _ := openHoldDB(t)
		end := pinSnapshot(t, db)
		defer end()
		if _, err := db.ExecContext(ctx, holdRows); err != nil {
			t.Fatal(err)
		}
		cctx, cancel := context.WithCancel(ctx)
		waited := make(chan error, 1)
		go func() { waited <- WaitWALBudget(cctx, db) }()
		awaitBulkWriterHeld(t, gate, waited)
		cancel()
		if err := <-waited; err != context.Canceled {
			t.Fatalf("cancelled wait returned %v", err)
		}
	})
}

// awaitBulkWriterHeld waits until the bulk writer behind waited has begun a
// hold and waits for it, and the reclaimer waits for an event. It fails if
// the writer returns first.
func awaitBulkWriterHeld(t *testing.T, g *writeGate, waited chan error) {
	t.Helper()
	for walHoldOf(g) == nil {
		select {
		case err := <-waited:
			t.Fatalf("the writer went on (%v) with a WAL of %d bytes and a %d-byte budget", err, measuredWAL(t, g), g.walBudget.Load())
		default:
		}
		runtime.Gosched()
	}
	awaitHold(t, g, 1)
}

// A reader nothing here can name that keeps the WAL is reported once the
// hold has lasted walHoldReportAfter, and the hold's end is reported too.
// The writer waits throughout and fails nothing.
func TestWALHoldReportsReaderThatKeepsIt(t *testing.T) {
	ctx := context.Background()
	db, gate, path := openHoldDB(t)
	reports := make(chan WALHoldReport, 4)
	defer SetWALHoldReporter(ctx, db, func(r WALHoldReport) { reports <- r })()
	end := pinOutside(t, path)
	if _, err := db.ExecContext(ctx, holdRows); err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() { waited <- WaitWALBudget(ctx, db) }()
	awaitBulkWriterHeld(t, gate, waited)
	select {
	case r := <-reports:
		t.Fatalf("a new hold was reported: %+v", r)
	default:
	}
	// Move the hold's start walHoldReportAfter back: the next refused
	// attempt, after the runtime checkpointer's pass, reports it.
	gate.mu.Lock()
	gate.walHold.began = gate.walHold.began.Add(-walHoldReportAfter)
	gate.mu.Unlock()
	if err := checkpointPass(ctx, db); err != nil {
		t.Fatal(err)
	}
	r := <-reports
	if r.Ended || r.Bytes <= holdBudget {
		t.Fatalf("report %+v", r)
	}
	if held, n, _ := holdState(gate); !held || n != 1 {
		t.Fatalf("after the report: held=%v waiting=%d", held, n)
	}
	end()
	if err := checkpointPass(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := <-waited; err != nil {
		t.Fatal(err)
	}
	if r := <-reports; !r.Ended {
		t.Fatalf("end of the hold reported as %+v", r)
	}
}
