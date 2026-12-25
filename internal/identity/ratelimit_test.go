package identity

import (
	"context"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestLoginLimiterBuckets(t *testing.T) {
	db := store.OpenTest(t)
	now := time.Unix(1000, 0)
	l, err := NewLoginLimiter(db, time.Minute, 3, 2, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	ip := netip.MustParseAddr("192.0.2.1")
	check := func(id string, want bool) {
		t.Helper()
		got, err := l.Allow(ctx, id, ip)
		if err != nil || got != want {
			t.Fatalf("%s: got %v, %v; want %v", id, got, err, want)
		}
	}
	check("alice", true)
	check("alice", true)
	check("alice", false)
	// Even if either prior login succeeded, there is no success reset; attempts
	// for another username still encounter the exhausted IP bucket.
	check("bob", false)
	now = now.Add(time.Minute)
	check("bob", true)
	if ok, err := l.Allow(ctx, "alice", netip.MustParseAddr("192.0.2.2")); err != nil || !ok {
		t.Fatalf("other IP: %v %v", ok, err)
	}
	// Different bucket start times require waiting for both windows. Denied
	// attempts increase the count but must not slide either expiry forward.
	ip = netip.MustParseAddr("192.0.2.3")
	check("alice", true)
	check("alice", true)
	now = now.Add(10 * time.Second)
	check("bob", true)
	check("bob", false)
	allowed, retry, err := l.AllowWithRetry(ctx, "bob", ip)
	if err != nil || allowed || retry != time.Minute {
		t.Fatalf("later identity window: allowed=%v retry=%v err=%v", allowed, retry, err)
	}
	now = now.Add(50 * time.Second)
	allowed, retry, err = l.AllowWithRetry(ctx, "bob", ip)
	if err != nil || allowed || retry != 10*time.Second {
		t.Fatalf("remaining identity window: allowed=%v retry=%v err=%v", allowed, retry, err)
	}
	now = now.Add(10 * time.Second)
	allowed, retry, err = l.AllowWithRetry(ctx, "bob", ip)
	if err != nil || !allowed || retry != 0 {
		t.Fatalf("natural reset: allowed=%v retry=%v err=%v", allowed, retry, err)
	}
}

func TestLoginLimiterCleanupIsBounded(t *testing.T) {
	db := store.OpenTest(t)
	now := time.Unix(1000, 0)
	l, err := NewLoginLimiter(db, time.Minute, 100, 100, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, key := range []string{"a", "b", "c"} {
		if _, err = db.ExecContext(ctx, `INSERT INTO identity_rate_buckets(bucket_key,window_start,attempts) VALUES(?,?,?)`, key, now.Add(-time.Hour).UnixMilli(), 1); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = db.ExecContext(ctx, `INSERT INTO identity_rate_buckets(bucket_key,window_start,attempts) VALUES(?,?,?)`, "active", now.UnixMilli(), 1); err != nil {
		t.Fatal(err)
	}
	n, err := l.Cleanup(ctx, 2)
	if err != nil || n != 2 {
		t.Fatalf("cleanup: %d %v", n, err)
	}
	var count int
	if err = db.QueryRowContext(ctx, `SELECT count(*) FROM identity_rate_buckets`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("remaining: %d %v", count, err)
	}
}

func TestPollingLimitsAreIndependentOfLogin(t *testing.T) {
	db := store.OpenTest(t)
	now := time.Unix(1000, 0)
	ctx := context.Background()
	ip := netip.MustParseAddr("192.0.2.1")
	login, _ := NewLoginLimiter(db, 15*time.Minute, 30, 8, func() time.Time { return now })
	poll, _ := NewPollLimiter(db, time.Minute, 120, 60, func() time.Time { return now })
	// A complete ten-minute PIN flow, polling every two seconds, is admitted.
	for n := 0; n < 300; n++ {
		ok, err := poll.Allow(ctx, "opaque-handle", ip)
		if err != nil || !ok {
			t.Fatalf("poll %d: %v %v", n, ok, err)
		}
		now = now.Add(2 * time.Second)
	}
	for n := 0; n < 8; n++ {
		ok, err := login.Allow(ctx, "alice", ip)
		if err != nil || !ok {
			t.Fatalf("login %d: %v %v", n, ok, err)
		}
	}
	// A poll cleanup must not delete a still-valid longer login window.
	now = now.Add(2 * time.Minute)
	if _, err := poll.Cleanup(ctx, 100); err != nil {
		t.Fatal(err)
	}
	ok, err := login.Allow(ctx, "alice", ip)
	if err != nil || ok {
		t.Fatalf("login budget reset by polling: %v %v", ok, err)
	}
	// An abusive burst of the same polling handle is bounded.
	for n := 0; n < 60; n++ {
		ok, err = poll.Allow(ctx, "new-handle", ip)
		if err != nil || !ok {
			t.Fatalf("burst %d: %v %v", n, ok, err)
		}
	}
	ok, err = poll.Allow(ctx, "new-handle", ip)
	if err != nil || ok {
		t.Fatalf("poll abuse admitted: %v %v", ok, err)
	}
}

func TestLoginLimiterResetListClearAndLogOnce(t *testing.T) {
	db := store.OpenTest(t)
	now := time.Unix(2000, 0)
	ctx := WithRateLimitApp(context.Background(), "Jellyfin Android TV")
	ip := netip.MustParseAddr("198.51.100.10")
	login, err := NewLoginLimiter(db, 15*time.Minute, 4, 2, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	poll, err := NewPollLimiter(db, time.Minute, 10, 2, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}

	var events []RateLimitEvent
	login.SetOnLimited(func(ev RateLimitEvent) { events = append(events, ev) })

	// Two attempts for alice, then ResetIdentity clears alice+IP but preserves the IP count (2/4).
	for i := 0; i < 2; i++ {
		if ok, err := login.Allow(ctx, "alice", ip); err != nil || !ok {
			t.Fatalf("alice attempt %d: %v %v", i, ok, err)
		}
	}
	if err := login.ResetIdentity(ctx, "alice", ip); err != nil {
		t.Fatal(err)
	}
	// Alice can attempt again (IP count becomes 3/4, alice+IP becomes 1/2).
	if ok, err := login.Allow(ctx, "alice", ip); err != nil || !ok {
		t.Fatalf("alice after reset: %v %v", ok, err)
	}
	// Bob gets only 1 attempt before the IP bucket reaches 4/4 (proof IP count was not reset).
	if ok, err := login.Allow(ctx, "bob", ip); err != nil || !ok {
		t.Fatalf("bob attempt 1: %v %v", ok, err)
	}
	if ok, err := login.Allow(ctx, "bob", ip); err != nil || ok {
		t.Fatalf("bob attempt 2 should hit IP limit: %v %v", ok, err)
	}
	// Repeated rejections in the same window fire FirstInWin only once.
	for i := 0; i < 3; i++ {
		if ok, err := login.Allow(ctx, "bob", ip); err != nil || ok {
			t.Fatalf("repeat %d: %v %v", i, ok, err)
		}
	}
	firstCount := 0
	for _, ev := range events {
		if ev.FirstInWin {
			firstCount++
			if ev.App != "Jellyfin Android TV" || ev.Remaining != 15*time.Minute || ev.RemoteIP != ip.String() {
				t.Fatalf("unexpected first lockout event: %+v", ev)
			}
		}
	}
	if firstCount != 1 {
		t.Fatalf("FirstInWin count = %d, want 1 (events=%+v)", firstCount, events)
	}

	// Poll lockout with an opaque secret must not persist or return the secret.
	pollSecret := "super-secret-quickconnect-poll-token"
	for i := 0; i < 3; i++ {
		_, _ = poll.Allow(ctx, pollSecret, ip)
	}
	pollLockouts, err := poll.ListLockouts(ctx)
	if err != nil || len(pollLockouts) != 1 {
		t.Fatalf("poll lockouts: %+v %v", pollLockouts, err)
	}
	if pollLockouts[0].Identity != "" {
		t.Fatalf("poll lockout leaked secret identity: %q", pollLockouts[0].Identity)
	}

	// ListLockouts shows both the IP-wide and bob+IP locked buckets; clearing
	// only the IP bucket unblocks carol while bob remains locked until cleared.
	loginLockouts, err := login.ListLockouts(ctx)
	if err != nil || len(loginLockouts) != 2 {
		t.Fatalf("login lockouts: %+v %v", loginLockouts, err)
	}
	var ipKey string
	for _, lo := range loginLockouts {
		if lo.App != "Jellyfin Android TV" || lo.RemoteIP != ip.String() {
			t.Fatalf("unexpected lockout row: %+v", lo)
		}
		if lo.Scope == "ip" {
			ipKey = lo.Key
		}
	}
	if ipKey == "" {
		t.Fatalf("missing IP-wide lockout row in %+v", loginLockouts)
	}
	cleared, err := login.ClearLockout(ctx, ipKey)
	if err != nil || !cleared {
		t.Fatalf("ClearLockout: %v %v", cleared, err)
	}
	if ok, err := login.Allow(ctx, "carol", ip); err != nil || !ok {
		t.Fatalf("carol after ClearLockout(ip): %v %v", ok, err)
	}
	if ok, err := login.Allow(ctx, "bob", ip); err != nil || ok {
		t.Fatalf("bob should still be locked until bob+ip bucket is cleared: %v %v", ok, err)
	}
	if n, err := poll.ClearAll(ctx); err != nil || n == 0 {
		t.Fatalf("ClearAll poll: %d %v", n, err)
	}
	if left, err := poll.ListLockouts(ctx); err != nil || len(left) != 0 {
		t.Fatalf("poll lockouts after ClearAll: %+v %v", left, err)
	}
}

// An attempt that the database left undecided comes off the count, once, also when
// the database refuses that at first.
func TestRefundedPasswordAttemptDoesNotCount(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	now := time.Unix(9000, 0)
	l, err := NewLoginLimiter(db, 15*time.Minute, 100, 10, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	ip := netip.MustParseAddr("198.51.100.9")
	try := func(want bool) PasswordAttempt {
		t.Helper()
		attempt, ok, _, err := l.AdmitPassword(ctx, "alice", ip)
		if err != nil || ok != want {
			t.Fatalf("admitted %v, %v; want %v", ok, err, want)
		}
		return attempt
	}
	locked := func(refunds ...PasswordAttempt) {
		t.Helper()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, `UPDATE identity_rate_buckets SET app_name='held'`); err != nil {
			t.Fatal(err)
		}
		for _, attempt := range refunds {
			attempt.Refund(ctx)
		}
	}
	for range 30 {
		try(true).Refund(ctx)
	}
	for range 9 {
		try(true)
	}
	locked(try(true))
	last := try(true) // the tenth that counts
	try(false)
	// One from the last window takes nothing off the new one.
	now = now.Add(20 * time.Minute)
	for range 10 {
		try(true)
	}
	last.Refund(ctx)
	locked(last)
	try(false)
	// One that was refused can't be taken off.
	try(false).Refund(ctx)
	try(false)
}

// Eight people try to sign in while the database is locked and an attempt waits to
// come off. It still waits afterwards, once.
func TestWaitingRefundOutlastsALockedDatabase(t *testing.T) {
	db := store.OpenTest(t)
	l, err := NewLoginLimiter(db, 15*time.Minute, 100, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	attempt, _, _, err := l.AdmitPassword(t.Context(), "someone", netip.MustParseAddr("10.0.0.9"))
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE identity_rate_buckets SET app_name='held'`); err != nil {
		t.Fatal(err)
	}
	attempt.Refund(t.Context())
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			// PostgreSQL locks rows: whoever does not take the waiting one gets in.
			if _, ok, _, err := l.AdmitPassword(ctx, "person", netip.AddrFrom4([4]byte{10, 0, 0, byte(i + 1)})); store.DialectOf(db) == store.SQLite && (err == nil || ok) {
				t.Error("counted in a locked database")
			}
		})
	}
	wg.Wait()
	if waiting := l.takeRefunds(); len(waiting) != 1 {
		t.Fatalf("%d refunds wait, want 1", len(waiting))
	}
}

// Two sign-ins at once, or on two nodes: the one with the later clock may be the
// first to write. The other is counted in its window and comes off there, too.
func TestRefundFindsTheWindowItWasCountedIn(t *testing.T) {
	db := store.OpenTest(t)
	clock := time.Unix(1_800_000_000, 0)
	l, err := NewLoginLimiter(db, 15*time.Minute, 100, 100, func() time.Time { return clock })
	if err != nil {
		t.Fatal(err)
	}
	admit := func() PasswordAttempt {
		t.Helper()
		attempt, _, _, err := l.AdmitPassword(t.Context(), "anna", netip.MustParseAddr("10.0.0.1"))
		if err != nil {
			t.Fatal(err)
		}
		return attempt
	}
	counted := func(want int) {
		t.Helper()
		var n int
		if err := db.QueryRowContext(t.Context(), `SELECT COALESCE(SUM(attempts),0) FROM identity_rate_buckets`).Scan(&n); err != nil || n != want {
			t.Fatalf("%d attempts counted, %v, want %d", n, err, want)
		}
	}
	first := admit()
	clock = clock.Add(-time.Millisecond)
	second := admit()
	counted(6)
	second.Refund(t.Context())
	counted(3)
	clock = clock.Add(time.Hour)
	admit()
	first.Refund(t.Context()) // its window is over
	counted(3)
}

// Right after an outage a household signs in at once and its refunds wait. Taking
// them off and counting lock the same rows, in the same order.
func TestRefundsDoNotLockSignInsOut(t *testing.T) {
	db := store.OpenTest(t)
	var nodes [2]*LoginLimiter
	for i := range nodes {
		l, err := NewLoginLimiter(db, 15*time.Minute, 1_000_000, 1_000_000, nil)
		if err != nil {
			t.Fatal(err)
		}
		nodes[i] = l
	}
	names := []string{"anna", "ben", "carl", "dora"}
	ips := []netip.Addr{netip.MustParseAddr("10.0.0.1"), netip.MustParseAddr("10.0.0.2")}
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Go(func() {
			for i := range 60 {
				l := nodes[(w+i)%2]
				attempt, _, _, err := l.AdmitPassword(t.Context(), names[(w+i/2)%4], ips[(w*i)%2])
				if err != nil {
					t.Errorf("a sign-in failed: %v", err)
					return
				}
				if i%2 == 0 {
					attempt.Refund(t.Context())
				} else {
					l.keepRefunds([]PasswordAttempt{attempt})
				}
			}
		})
	}
	wg.Wait()
	// Once more with nobody beside them, then nothing is left on any counter.
	for _, l := range nodes {
		l.refund(t.Context(), l.takeRefunds())
		if waiting := l.takeRefunds(); len(waiting) != 0 {
			t.Fatalf("%d refunds still wait", len(waiting))
		}
	}
	var counted int
	if err := db.QueryRowContext(t.Context(), `SELECT COALESCE(SUM(attempts),0) FROM identity_rate_buckets`).Scan(&counted); err != nil || counted != 0 {
		t.Fatalf("%d attempts counted, %v; all were refunded", counted, err)
	}
}
