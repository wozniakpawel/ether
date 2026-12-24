package subtitles

import (
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// How soon the next play may try again depends on how the last attempt ended.
func TestAutomaticBudgetRetriesAfterEachOutcome(t *testing.T) {
	const short, long = 5 * time.Minute, 6 * time.Hour
	for status, wait := range map[string]time.Duration{
		"error": short, "quota": short, "cancelled": short, "": short, // "" is a crash
		"no_match": long, "attached": long,
	} {
		t.Run(status, func(t *testing.T) {
			ctx, b, now, key := t.Context(), NewAutomaticBudget(store.OpenTest(t)), time.Now(), core.MovieKey(10)
			for n := range 5 {
				a, ok, err := b.Begin(ctx, 1, key, "pl", now)
				if err != nil || !ok {
					t.Fatal("attempt", n, ok, err)
				}
				if ok, err = b.Spend(ctx, a, now, true); err != nil || !ok {
					t.Fatal("download", n, ok, err)
				}
				if ok, err = b.Spend(ctx, a, now, true); err != nil || ok {
					t.Fatal("spent twice", ok, err)
				}
				if status != "" {
					if err = b.Finish(ctx, a, status); err != nil {
						t.Fatal(err)
					}
				}
				early := now.Add(wait - time.Second)
				if _, ok, err = b.Begin(ctx, 1, key, "pl", early); err != nil || ok || b.canStartPreparedDownload(ctx, 1, key, "pl", early, true) {
					t.Fatal("too early", ok, err)
				}
				now = now.Add(wait)
				if !b.canStartPreparedDownload(ctx, 1, key, "pl", now, true) {
					t.Fatal("still blocked after", wait)
				}
			}
		})
	}
}

// PostgreSQL reads a CASE of bare parameters as text, which it cannot compare
// with retry_at.
func TestAutomaticBudgetTypesItsTimes(t *testing.T) {
	if sql := automaticBlocked("a"); strings.Count(sql, "CAST(? AS BIGINT)") != strings.Count(sql, "?") {
		t.Fatal(sql)
	}
}

// Rows that blocked for good, or for a day, need no repair by hand.
func TestAutomaticBudgetFreesOldFailures(t *testing.T) {
	ctx, db, now := t.Context(), store.OpenTest(t), time.Now()
	b := NewAutomaticBudget(db)
	for i, row := range []struct {
		language, status string
		spent            int
		retryAt          time.Time
	}{
		{"pl", "error", 1, now.Add(-30 * 24 * time.Hour)},
		{"pl", "error", 1, now.Add(5 * time.Hour)}, // failed an hour ago
		{"pl", "error", -1, now.Add(23 * time.Hour)},
		{"pl", "reserved", 1, now.Add(-time.Hour)},
		{"pl", "quota", 1, now.Add(-time.Hour)},
		{"", "cancelled", 1, now.Add(-time.Hour)},
	} {
		key := core.MovieKey(int64(i + 1))
		if _, err := db.ExecContext(ctx, `INSERT INTO subtitles_auto_attempts(viewer_id,rating_key,language,token,retry_at,spent,status) VALUES(4,?,?,'old',?,?,?)`,
			int64(key), row.language, row.retryAt.UnixMilli(), row.spent, row.status); err != nil {
			t.Fatal(err)
		}
		if !b.canStartPreparedDownload(ctx, 4, key, "pl", now, true) {
			t.Errorf("%+v still refuses an offer", row)
		}
		a, ok, err := b.Begin(ctx, 4, key, "pl", now)
		if err != nil || !ok {
			t.Errorf("%+v still blocks: %v", row, err)
			continue
		}
		if ok, err = b.Spend(ctx, a, now, true); err != nil || !ok {
			t.Errorf("%+v refuses the download: %v", row, err)
		}
	}
}

// A refused file is asked for again on a play a few minutes later.
func TestAutomaticFailedDownloadIsRetriedOnTheNextPlay(t *testing.T) {
	var refused atomic.Bool
	refused.Store(true)
	got := runAutomaticDownload(t, 0, func(w http.ResponseWriter, _ *http.Request) {
		if refused.Load() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = io.WriteString(w, "1\n00:00:01,000 --> 00:00:02,000\nRaz\n")
	})
	if got.err == nil || got.attached["pl"] != "" {
		t.Fatal("the first play should fail", got.err)
	}
	refused.Store(false)
	if err := got.play(t.Context()); err != nil || got.attached["pl"] != "" || got.links.Load() != 2 {
		t.Fatal("retried at once", err, got.links.Load())
	}
	got.later = 5 * time.Minute
	if err := got.play(t.Context()); err != nil || got.attached["pl"] == "" || got.links.Load() != 3 {
		t.Fatalf("not retried: %v, links %d\n%s", err, got.links.Load(), got.log.String())
	}
}
