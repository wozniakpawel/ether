package subtitles

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestAutomaticBudgetConcurrentRestartAndEpisodeIsolation(t *testing.T) {
	db := store.OpenTest(t)
	ctx := context.Background()
	now := time.Now()
	key := core.EpisodeKey(1, 1, 1)
	var winners atomic.Int32
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Independent objects represent workers sharing the same cluster database.
			b := NewAutomaticBudget(db)
			a, ok, err := b.Begin(ctx, 1, key, "de", now)
			if err != nil {
				t.Error(err)
				return
			}
			if !ok {
				return
			}
			ok, err = b.Spend(ctx, a, now, true)
			if err != nil || !ok {
				t.Errorf("spend: %v %v", ok, err)
				return
			}
			winners.Add(1)
			if ok, err := b.Spend(ctx, a, now, true); err != nil || ok {
				t.Errorf("duplicate permission: %v %v", ok, err)
			}
			// Simulate lost HTTP response/crash: never finish or release this attempt.
		}()
	}
	wg.Wait()
	if winners.Load() != 1 {
		t.Fatalf("downloads=%d", winners.Load())
	}
	b := NewAutomaticBudget(db)
	// The file may have been counted: one more request a day later, then none.
	if _, ok, err := b.Begin(ctx, 1, key, "de", now.Add(23*time.Hour)); err != nil || ok {
		t.Fatalf("restart/failover refunded: %v %v", ok, err)
	}
	last, ok, err := b.Begin(ctx, 1, key, "de", now.Add(24*time.Hour))
	if err != nil || !ok {
		t.Fatalf("no further attempt after a day: %v %v", ok, err)
	}
	if ok, err := b.Spend(ctx, last, now.Add(24*time.Hour), true); err != nil || !ok {
		t.Fatalf("further request: %v %v", ok, err)
	}
	if _, ok, err := b.Begin(ctx, 1, key, "de", now.Add(365*24*time.Hour)); err != nil || ok {
		t.Fatalf("a third request: %v %v", ok, err)
	}
	for _, pair := range []struct {
		viewer int64
		key    core.RatingKey
	}{{2, key}, {1, core.EpisodeKey(1, 1, 2)}} {
		if _, ok, err := b.Begin(ctx, pair.viewer, pair.key, "de", now); err != nil || !ok {
			t.Fatalf("scope: %v %v", ok, err)
		}
	}
}

func TestAutomaticBudgetExpiryPauseAndFencing(t *testing.T) {
	db := store.OpenTest(t)
	b := NewAutomaticBudget(db)
	ctx := context.Background()
	now := time.Now()
	key := core.MovieKey(10)
	old, ok, err := b.Begin(ctx, 1, key, "de", now)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if err = b.Finish(ctx, old, "no_match"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err = b.Begin(ctx, 1, key, "de", now.Add(time.Hour)); err != nil || ok {
		t.Fatal("negative retry", ok, err)
	}
	next, ok, err := b.Begin(ctx, 1, key, "de", now.Add(6*time.Hour))
	if err != nil || !ok {
		t.Fatal("expiry", ok, err)
	}
	if ok, err = b.Spend(ctx, old, now.Add(6*time.Hour), true); err != nil || ok {
		t.Fatal("stale spend", ok, err)
	}
	if err = b.Finish(ctx, old, "error"); err != nil {
		t.Fatal(err)
	}
	status, err := b.Status(ctx, 1, key, "de")
	if err != nil || status.Status != "searching" {
		t.Fatal(status, err)
	}
	if err = b.Pause(ctx, now.Add(8*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err = b.Pause(ctx, now.Add(7*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if ok, err = b.Spend(ctx, next, now.Add(7*time.Hour), true); err != nil || ok {
		t.Fatal("pause shortened", ok, err)
	}
	if paused, err := b.openSubtitlesPaused(ctx, now.Add(7*time.Hour)); err != nil || !paused {
		t.Fatal("provider pause", paused, err)
	}
	alternate, ok, err := b.Begin(ctx, 1, key, "fr", now.Add(7*time.Hour))
	if err != nil || !ok {
		t.Fatal("reserve alternate language", ok, err)
	}
	if ok, err = b.Spend(ctx, alternate, now.Add(7*time.Hour), false); err != nil || !ok {
		t.Fatal("OpenSubtitles pause blocked another provider", ok, err)
	}
	if ok, err = b.Spend(ctx, next, now.Add(8*time.Hour), true); err != nil || !ok {
		t.Fatal("pause expiry", ok, err)
	}
	if err = b.Finish(ctx, next, "error"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err = b.Begin(ctx, 1, key, "de", now.Add(24*time.Hour)); err != nil || ok {
		t.Fatal("error refunded", ok, err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, ok, err = b.Begin(cancelled, 3, key, "de", now); err == nil || ok {
		t.Fatal("cancelled admission", ok, err)
	}
	if _, ok, err = NewAutomaticBudget(nil).Begin(ctx, 1, key, "de", now); err == nil || ok {
		t.Fatal("missing store", ok, err)
	}
	if _, ok, err = b.Begin(ctx, 1, core.ShowKey(10), "de", now); err == nil || ok {
		t.Fatal("series admitted", ok, err)
	}
}

func TestAutomaticBudgetMergePreservesSpentAndFencesSearch(t *testing.T) {
	db := store.OpenTest(t)
	b := NewAutomaticBudget(db)
	ctx := context.Background()
	now := time.Now()
	key := core.MovieKey(1)
	a, _, _ := b.Begin(ctx, 1, key, "de", now)
	if ok, err := b.Spend(ctx, a, now, true); err != nil || !ok {
		t.Fatal(ok, err)
	}
	other, _, _ := b.Begin(ctx, 2, key, "de", now)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = mergeAutomaticBudget(ctx, tx, 1, 2); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if ok, err := b.Spend(ctx, other, now, true); err != nil || ok {
		t.Fatal("merge lost spent bit", ok, err)
	}
	if _, ok, err := b.Begin(ctx, 2, key, "de", now.Add(24*time.Hour)); err != nil || ok {
		t.Fatal("merge refunded", ok, err)
	}
}

func TestAutomaticBudgetMigrationPreservesLegacySpends(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(store.WithMigrationCeiling(ctx, map[string]int{"subtitles_auto": 1}), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	key, now := core.MovieKey(10), time.Now()
	if _, err := db.ExecContext(ctx, `INSERT INTO subtitles_auto_attempts (viewer_id,rating_key,token,retry_at,spent,status)
 VALUES (1,?,'old',?,1,'reserved'), (2,?,'old',?,0,'no_match')`, int64(key), now.UnixMilli(), int64(key), now.Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	budget := NewAutomaticBudget(db)
	if _, ok, err := budget.Begin(ctx, 1, key, "hu", now.Add(24*time.Hour)); err != nil || ok {
		t.Fatal("legacy spend was refunded", ok, err)
	}
	if _, ok, err := budget.Begin(ctx, 2, key, "hu", now); err != nil || ok {
		t.Fatal("legacy backoff was lost", ok, err)
	}
	if _, ok, err := budget.Begin(ctx, 2, key, "hu", now.Add(time.Hour)); err != nil || !ok {
		t.Fatal("legacy backoff did not expire", ok, err)
	}
}
