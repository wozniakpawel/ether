package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"regexp"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestIsUnavailableAndPermanent(t *testing.T) {
	cases := []struct {
		err         error
		unavailable bool
		permanent   bool
	}{
		{nil, false, false},
		{errors.New("syntax error"), false, false},
		{context.DeadlineExceeded, true, false},
		{fmt.Errorf("exec: %w", syscall.ECONNREFUSED), true, false},
		{&net.OpError{Op: "dial", Err: errors.New("no route")}, true, false},
		{io.ErrUnexpectedEOF, true, false},
		{&pgconn.PgError{Code: "08006"}, true, false},
		{&pgconn.PgError{Code: "57P01"}, true, false},
		{&pgconn.PgError{Code: "23505"}, false, false}, // unique violation
		{&pgconn.PgError{Code: "28P01"}, false, true},  // bad password
		{fmt.Errorf("connect: %w", &pgconn.PgError{Code: "3D000"}), false, true},
	}
	for i, c := range cases {
		if got := IsUnavailable(c.err); got != c.unavailable {
			t.Errorf("%d: IsUnavailable(%v) = %v", i, c.err, got)
		}
		if got := IsPermanent(c.err); got != c.permanent {
			t.Errorf("%d: IsPermanent(%v) = %v", i, c.err, got)
		}
	}
}

func TestAvailabilityTransitions(t *testing.T) {
	a := NewAvailability(nil)
	var seen []bool
	unsub := a.Subscribe(func(up bool) { seen = append(seen, up) })
	defer unsub()
	select {
	case <-a.Up():
	default:
		t.Fatal("new tracker should be available")
	}
	if a.Report(errors.New("bad sql")) || a.Down() {
		t.Fatal("a statement error is not an outage")
	}
	if !a.Report(syscall.ECONNREFUSED) || !a.Down() {
		t.Fatal("connection refused should mark the database down")
	}
	up := a.Up()
	select {
	case <-up:
		t.Fatal("Up closed while down")
	default:
	}
	st := a.State()
	if st.Reachable || st.DownSince.IsZero() || st.LastError == "" {
		t.Fatalf("state %+v", st)
	}
	a.Report(nil)
	select {
	case <-up:
	default:
		t.Fatal("Up not closed on recovery")
	}
	if len(seen) != 2 || seen[0] || !seen[1] {
		t.Fatalf("transitions %v", seen)
	}
	var nilA *Availability
	nilA.Fail(syscall.ECONNREFUSED)
	if nilA.Down() || !nilA.State().Reachable {
		t.Fatal("nil tracker must be always available")
	}
}

// fakeDB is a write target the test can take down.
type fakeDB struct {
	mu     sync.Mutex
	down   bool
	hang   bool // block until ctx ends (a black-holed connection)
	writes []string
	reject map[string]bool
}

func (f *fakeDB) apply(ctx context.Context, key string, v int) error {
	f.mu.Lock()
	down, hang := f.down, f.hang
	f.mu.Unlock()
	if hang {
		<-ctx.Done()
		return ctx.Err()
	}
	if down {
		return fmt.Errorf("dial: %w", syscall.ECONNREFUSED)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.reject[key] {
		return errors.New("constraint violated")
	}
	f.writes = append(f.writes, fmt.Sprintf("%s=%d", key, v))
	return nil
}

func (f *fakeDB) set(down, hang bool) {
	f.mu.Lock()
	f.down, f.hang = down, hang
	f.mu.Unlock()
}

func (f *fakeDB) got() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.writes...)
}

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

var heldWritesLogged = regexp.MustCompile(`msg="store: database reachable; held writes written"[^\n]* writes=1 `)

func TestOutboxLogsOnlyHeldWrites(t *testing.T) {
	for _, tc := range []struct {
		name     string
		down     bool
		firstErr error
		wantLogs int
	}{
		{name: "healthy enqueue"},
		{name: "known outage", down: true, wantLogs: 1},
		{name: "writer blocked", firstErr: ErrWriteGateBusy, wantLogs: 1},
		{name: "connection lost", firstErr: syscall.ECONNREFUSED, wantLogs: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			avail := NewAvailability(nil)
			if tc.down {
				avail.Fail(syscall.ECONNREFUSED)
			}
			firstErr := tc.firstErr
			ob := NewOutbox(OutboxOptions[string, int]{
				Logger:       slog.New(slog.NewTextHandler(&logs, nil)),
				Availability: avail,
				MinBackoff:   time.Millisecond,
				Apply: func(context.Context, string, int) error {
					err := firstErr
					firstErr = nil
					return err
				},
			})
			ob.Enqueue("queue", 1)
			if tc.down {
				avail.OK()
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := ob.Close(ctx); err != nil {
				t.Fatal(err)
			}
			if got := len(heldWritesLogged.FindAll(logs.Bytes(), -1)); got != tc.wantLogs {
				t.Fatalf("got %d recovery logs, want %d. Logs: %s", got, tc.wantLogs, &logs)
			}
			if tc.wantLogs == 0 && logs.Len() > 0 {
				t.Fatalf("healthy enqueue produced logs: %s", &logs)
			}
		})
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestOutboxHoldsWritesThroughAnOutage(t *testing.T) {
	db := &fakeDB{}
	avail := NewAvailability(nil)
	ob := NewOutbox(OutboxOptions[string, int]{
		Name: "test", Apply: db.apply, Availability: avail, Logger: quietLog(),
		Timeout: 100 * time.Millisecond, MinBackoff: 20 * time.Millisecond, MaxBackoff: 50 * time.Millisecond,
	})
	defer ob.Close(context.Background())
	ctx := context.Background()

	if q, err := ob.Write(ctx, "a", 1); q || err != nil {
		t.Fatalf("healthy write: queued=%v err=%v", q, err)
	}
	// A black-holed database costs the first caller at most Timeout.
	db.set(false, true)
	if q, err := ob.Write(ctx, "a", 2); !q || err != nil {
		t.Fatalf("outage write: queued=%v err=%v", q, err)
	}
	if !avail.Down() {
		t.Fatal("timeout should mark the database down")
	}
	// Later writes queue without trying; newest value per key wins.
	for i := 3; i <= 5; i++ {
		if q, _ := ob.Write(ctx, "a", i); !q {
			t.Fatal("write while down was not queued")
		}
	}
	_, _ = ob.Write(ctx, "b", 1)
	if ob.Depth() != 2 {
		t.Fatalf("depth %d, want 2", ob.Depth())
	}
	st := ob.Status()
	if st.Depth != 2 || st.Oldest.IsZero() || st.LastError == "" {
		t.Fatalf("status %+v", st)
	}
	db.set(true, false) // refused: still down, retried with backoff
	time.Sleep(80 * time.Millisecond)
	if len(db.got()) != 1 {
		t.Fatalf("wrote while down: %v", db.got())
	}
	db.set(false, false)
	waitFor(t, "replay", func() bool { return ob.Depth() == 0 })
	got := db.got()
	if len(got) != 3 || got[1] != "a=5" || got[2] != "b=1" {
		t.Fatalf("writes %v, want [a=1 a=5 b=1]", got)
	}
	if avail.Down() {
		t.Fatal("replay should mark the database reachable")
	}
}

func TestOutboxMergeCapAndRejects(t *testing.T) {
	db := &fakeDB{reject: map[string]bool{"bad": true}}
	avail := NewAvailability(nil)
	ob := NewOutbox(OutboxOptions[string, int]{
		Name: "test", Apply: db.apply, Availability: avail, Logger: quietLog(), Cap: 3,
		Merge:   func(old, new int) int { return old + new },
		Timeout: 100 * time.Millisecond, MinBackoff: 10 * time.Millisecond, MaxBackoff: 20 * time.Millisecond,
	})
	ctx := context.Background()
	if _, err := ob.Write(ctx, "bad", 1); err == nil {
		t.Fatal("a rejected healthy write must return its error")
	}
	db.set(true, false)
	_, _ = ob.Write(ctx, "a", 1)
	_, _ = ob.Write(ctx, "a", 2) // merged: 3
	_, _ = ob.Write(ctx, "bad", 1)
	_, _ = ob.Write(ctx, "c", 1)
	_, _ = ob.Write(ctx, "d", 1) // full: drops "a", the oldest
	if st := ob.Status(); st.Depth != 3 || st.Dropped != 1 {
		t.Fatalf("status %+v", st)
	}
	db.set(false, false)
	waitFor(t, "replay", func() bool { return ob.Depth() == 0 })
	got := db.got()
	if len(got) != 2 || got[0] != "c=1" || got[1] != "d=1" {
		t.Fatalf("writes %v (rejected write must be dropped, oldest evicted)", got)
	}
	// Merge with a pending value.
	db.set(true, false)
	_, _ = ob.Write(ctx, "m", 1)
	_, _ = ob.Write(ctx, "m", 2)
	db.set(false, false)
	// Close replays what is left even if the loop has not yet.
	if err := ob.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := db.got(); got[len(got)-1] != "m=3" {
		t.Fatalf("merged write %v", got)
	}
}

func TestOutboxCloseReportsLostWrites(t *testing.T) {
	db := &fakeDB{}
	ob := NewOutbox(OutboxOptions[string, int]{Name: "test", Apply: db.apply, Logger: quietLog(),
		Timeout: 50 * time.Millisecond, MinBackoff: time.Hour, MaxBackoff: time.Hour})
	db.set(true, false)
	_, _ = ob.Write(context.Background(), "a", 1)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := ob.Close(ctx); err == nil {
		t.Fatal("Close should report writes it could not make")
	}
	if _, err := ob.Write(context.Background(), "b", 1); err == nil {
		t.Fatal("a write after Close cannot be queued")
	}
}

// A direct write that fails after a later write for the same key was
// queued (the database was marked down meanwhile) must not replace that
// newer value with its older one.
func TestOutboxFailedDirectWriteDoesNotOverwriteNewerQueued(t *testing.T) {
	avail := NewAvailability(nil)
	var mu sync.Mutex
	db := map[string]int{}
	inFlight := make(chan struct{})
	release := make(chan struct{})
	replayInFlight := make(chan struct{})
	releaseReplay := make(chan struct{})
	stopDirect := sync.OnceFunc(func() { close(release) })
	stopReplay := sync.OnceFunc(func() { close(releaseReplay) })
	var firstDirect, firstReplay, reachable atomic.Bool
	done := make(chan struct{})
	ob := NewOutbox(OutboxOptions[string, int]{
		Name: "t", Availability: avail, Timeout: time.Minute,
		MinBackoff: time.Millisecond, MaxBackoff: time.Millisecond,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Apply: func(ctx context.Context, k string, v int) error {
			if v == 1 && firstDirect.CompareAndSwap(false, true) {
				close(inFlight)
				select {
				case <-release:
					return syscall.ECONNREFUSED
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			// Connection attempts use the transport's state. The outbox's
			// availability observation may lag behind an actual recovery.
			if !reachable.Load() {
				if firstReplay.CompareAndSwap(false, true) {
					close(replayInFlight)
					select {
					case <-releaseReplay:
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				return syscall.ECONNREFUSED
			}
			mu.Lock()
			db[k] = v
			mu.Unlock()
			return nil
		},
	})
	t.Cleanup(func() {
		stopDirect()
		stopReplay()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		select {
		case <-done:
		case <-ctx.Done():
			t.Error("direct write did not finish during cleanup")
		}
		if err := ob.Close(ctx); err != nil {
			t.Errorf("close outbox: %v", err)
		}
	})
	await := func(done <-chan struct{}, failure string) {
		t.Helper()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal(failure)
		}
	}

	go func() {
		defer close(done)
		if queued, err := ob.Write(context.Background(), "k", 1); !queued || err != nil {
			t.Errorf("first write: queued=%v err=%v", queued, err)
		}
	}()
	await(inFlight, "first write did not start directly")
	avail.Fail(syscall.ECONNREFUSED) // another writer saw the outage
	if queued, err := ob.Write(context.Background(), "k", 2); !queued || err != nil {
		t.Fatalf("second write: queued=%v err=%v", queued, err)
	}
	await(replayInFlight, "queued write did not start a replay during the outage")
	stopDirect()
	await(done, "first write did not return after the outage")

	// Deliver the first replay failure after the recovery notification. A
	// retry still has to reach the recovered transport and write value 2.
	reachable.Store(true)
	avail.OK()
	stopReplay()
	if idle := ob.Idle(); idle != nil {
		await(idle, "held write not replayed")
	}
	mu.Lock()
	defer mu.Unlock()
	if db["k"] != 2 {
		t.Fatalf("replayed value %d, want the newer 2", db["k"])
	}
}

// A direct write that fails only after a newer value for its key was queued
// and already replayed must not be queued (and replayed) on top of it.
func TestOutboxFailedDirectWriteAfterNewerReplayIsDropped(t *testing.T) {
	avail := NewAvailability(nil)
	var mu sync.Mutex
	db := map[string]int{}
	writes := 0
	inFlight := make(chan struct{})
	release := make(chan struct{})
	var blocked atomic.Bool
	ob := NewOutbox(OutboxOptions[string, int]{
		Name: "t", Availability: avail, Timeout: time.Minute,
		MinBackoff: time.Millisecond, MaxBackoff: time.Millisecond,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Apply: func(ctx context.Context, k string, v int) error {
			if v == 1 && blocked.CompareAndSwap(false, true) {
				close(inFlight)
				<-release
				return syscall.ECONNREFUSED
			}
			if avail.Down() {
				return syscall.ECONNREFUSED
			}
			mu.Lock()
			db[k] = v
			writes++
			mu.Unlock()
			return nil
		},
	})
	defer ob.Close(context.Background())

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = ob.Write(context.Background(), "k", 1)
	}()
	<-inFlight
	avail.Fail(syscall.ECONNREFUSED)
	if queued, err := ob.Write(context.Background(), "k", 2); !queued || err != nil {
		t.Fatalf("second write: queued=%v err=%v", queued, err)
	}
	avail.OK() // 2 is replayed while 1 is still in flight
	deadline := time.Now().Add(time.Minute)
	for ob.Depth() > 0 {
		if time.Now().After(deadline) {
			t.Fatal("held write not replayed")
		}
		time.Sleep(time.Millisecond)
	}
	close(release) // 1 now fails as unavailable
	<-done
	avail.OK()
	time.Sleep(50 * time.Millisecond) // give any wrongly queued replay time to run
	mu.Lock()
	defer mu.Unlock()
	if db["k"] != 2 || ob.Depth() != 0 {
		t.Fatalf("value %d (depth %d), want 2: the stale write was replayed over the newer one", db["k"], ob.Depth())
	}
}

// A newer Write that applies directly while an older direct write for the
// same key is still in flight wins: the older one failing afterwards is
// dropped, not queued over it.
func TestOutboxFailedDirectWriteAfterNewerDirectApplyIsDropped(t *testing.T) {
	avail := NewAvailability(nil)
	var mu sync.Mutex
	db := map[string]int{}
	inFlight := make(chan struct{})
	release := make(chan struct{})
	var blocked atomic.Bool
	ob := NewOutbox(OutboxOptions[string, int]{
		Name: "t", Availability: avail, Timeout: time.Minute,
		MinBackoff: time.Millisecond, MaxBackoff: time.Millisecond,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Apply: func(ctx context.Context, k string, v int) error {
			if v == 1 && blocked.CompareAndSwap(false, true) {
				close(inFlight)
				<-release
				return syscall.ECONNREFUSED
			}
			if avail.Down() {
				return syscall.ECONNREFUSED
			}
			mu.Lock()
			db[k] = v
			mu.Unlock()
			return nil
		},
	})
	defer ob.Close(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = ob.Write(context.Background(), "k", 1)
	}()
	<-inFlight
	if queued, err := ob.Write(context.Background(), "k", 2); queued || err != nil {
		t.Fatalf("second write: queued=%v err=%v", queued, err)
	}
	close(release)
	<-done
	avail.OK()
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if db["k"] != 2 || ob.Depth() != 0 {
		t.Fatalf("value %d (depth %d), want 2", db["k"], ob.Depth())
	}
}

// A direct write that fails as unavailable after Close ran meanwhile is
// reported as failed, not queued for a replay loop that no longer exists.
func TestOutboxWriteFailingAfterCloseIsNotQueued(t *testing.T) {
	inFlight := make(chan struct{})
	release := make(chan struct{})
	ob := NewOutbox(OutboxOptions[string, int]{
		Name: "t", Availability: NewAvailability(nil), Timeout: time.Minute,
		MinBackoff: time.Millisecond, MaxBackoff: time.Millisecond,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Apply: func(ctx context.Context, k string, v int) error {
			close(inFlight)
			<-release
			return syscall.ECONNREFUSED
		},
	})
	type result struct {
		queued bool
		err    error
	}
	res := make(chan result, 1)
	go func() {
		q, err := ob.Write(context.Background(), "k", 1)
		res <- result{q, err}
	}()
	<-inFlight
	if err := ob.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	close(release)
	r := <-res
	if r.queued || r.err == nil || ob.Depth() != 0 {
		t.Fatalf("after Close: queued=%v err=%v depth=%d; want the write reported failed", r.queued, r.err, ob.Depth())
	}
}

// An outbox write that finds every database slot taken waits without a pool
// connection and, past its timeout, is held as contention (not an outage)
// and written once a slot frees.
func TestOutboxWriteWaitsForASlotWithoutTheDatabase(t *testing.T) {
	db := &fakeDB{}
	slots := make(chan struct{}, 1)
	avail := NewAvailability(nil)
	ob := NewOutbox(OutboxOptions[string, int]{
		Name: "test", writeSlots: slots, Apply: db.apply, Availability: avail, Logger: quietLog(),
		Timeout: 50 * time.Millisecond, MinBackoff: 20 * time.Millisecond, MaxBackoff: 50 * time.Millisecond,
	})
	defer ob.Close(context.Background())
	for range cap(slots) {
		slots <- struct{}{}
	}
	held := true
	release := func() {
		if held {
			held = false
			for range cap(slots) {
				<-slots
			}
		}
	}
	defer release()

	if q, err := ob.Write(context.Background(), "a", 1); !q || err != nil {
		t.Fatalf("write with no free slot: queued=%v err=%v", q, err)
	}
	if got := db.got(); len(got) != 0 {
		t.Fatalf("wrote without a slot: %v", got)
	}
	if avail.Down() {
		t.Fatal("waiting for a slot marked the database down")
	}
	release()
	waitFor(t, "replay", func() bool { return ob.Depth() == 0 })
	if got := db.got(); len(got) != 1 || got[0] != "a=1" {
		t.Fatalf("writes %v, want [a=1]", got)
	}
}

func TestNestedOutboxApplySharesWriteSlot(t *testing.T) {
	slots := make(chan struct{}, 1)
	inner := NewOutbox(OutboxOptions[string, int]{
		Name: "inner", writeSlots: slots, Apply: (&fakeDB{}).apply, Logger: quietLog(),
	})
	outer := NewOutbox(OutboxOptions[string, int]{
		Name: "outer", writeSlots: slots, Apply: inner.apply, Logger: quietLog(),
	})
	defer inner.Close(t.Context())
	defer outer.Close(t.Context())
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := outer.apply(ctx, "a", 1); err != nil {
		t.Fatal(err)
	}
	if len(slots) != 0 {
		t.Fatal("nested Apply leaked its write slot")
	}
	cancel()
	if err := outer.apply(ctx, "a", 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Apply: %v", err)
	}
}

func TestOutboxCloseWhileReplayWaitsForSlot(t *testing.T) {
	slots := make(chan struct{}, 1)
	slots <- struct{}{}
	db := &fakeDB{}
	avail := NewAvailability(nil)
	ob := NewOutbox(OutboxOptions[string, int]{
		Name: "blocked replay", writeSlots: slots, Apply: db.apply, Availability: avail,
		Logger: quietLog(), Timeout: 25 * time.Millisecond, MinBackoff: time.Millisecond,
	})
	if !ob.Enqueue("a", 1) {
		t.Fatal("could not enqueue")
	}
	waitFor(t, "replay slot contention", func() bool {
		ob.mu.Lock()
		defer ob.mu.Unlock()
		return ob.lastErr != ""
	})
	if avail.Down() || ob.Depth() != 1 || len(db.got()) != 0 {
		t.Fatal("replay slot contention lost the write or marked the database down")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Millisecond)
	defer cancel()
	if err := ob.Close(ctx); !errors.Is(err, errOutboxLost) {
		t.Fatalf("close should report its unsaved write: %v", err)
	}
	if ob.Depth() != 1 || len(db.got()) != 0 || len(slots) != 1 {
		t.Fatal("close changed the queued write or the held slot")
	}
}

// Settled signals when one key's queued write has left the queue.
func TestOutboxSettledSignalsTheKeysWrite(t *testing.T) {
	writing, release := make(chan string), make(chan struct{})
	ob := NewOutbox(OutboxOptions[string, int]{Name: "settled", Apply: func(_ context.Context, key string, _ int) error {
		writing <- key
		<-release
		return nil
	}})
	t.Cleanup(func() { _ = ob.Close(context.Background()) })
	if ob.Settled("a") != nil {
		t.Fatal("a signal for a key without a write")
	}
	ob.Enqueue("a", 1)
	ob.Enqueue("b", 2)
	if key := <-writing; key != "a" {
		t.Fatalf("writing %q first", key)
	}
	a, b := ob.Settled("a"), ob.Settled("b")
	if a == nil || b == nil {
		t.Fatal("no signal for a queued write")
	}
	select {
	case <-a:
		t.Fatal("signalled while the write was still running")
	default:
	}
	release <- struct{}{}
	<-a
	select {
	case <-b:
		t.Fatal("another key's write signalled this one")
	default:
	}
	if key := <-writing; key != "b" {
		t.Fatalf("writing %q second", key)
	}
	release <- struct{}{}
	<-b
	if ob.Settled("a") != nil || ob.Settled("b") != nil {
		t.Fatal("a signal for a written key")
	}
}
