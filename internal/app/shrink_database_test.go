package app

import (
	"errors"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestShrinkSaysWhatItWaitsFor(t *testing.T) {
	old := store.CompactPlan{Supported: true, DatabaseBytes: 40 << 30, ReclaimableBytes: 33 << 30, NeedBytes: 8 << 30, TempNeedBytes: 4 << 30, Ready: true}
	with := func(change func(*store.CompactPlan)) store.CompactPlan {
		p := old
		change(&p)
		return p
	}
	for name, tc := range map[string]struct {
		plan  store.CompactPlan
		days  int
		state string
		need  int64
	}{
		"room":               {old, 0, "waiting", 0},
		"two busy days":      {old, 2, "waiting", 0},
		"three busy days":    {old, 3, "busy", 0},
		"no room":            {with(func(p *store.CompactPlan) { p.Ready, p.Blocked = false, "disk" }), 5, "disk", 8 << 30},
		"no temporary room":  {with(func(p *store.CompactPlan) { p.Ready, p.Blocked = false, "temp" }), 0, "temp", 4 << 30},
		"gives back itself":  {with(func(p *store.CompactPlan) { p.Incremental = true }), 3, "", 0},
		"little to be saved": {with(func(p *store.CompactPlan) { p.ReclaimableBytes = 20 << 20 }), 3, "", 0},
		"PostgreSQL":         {store.CompactPlan{}, 0, "", 0},
	} {
		got := describeShrink(tc.plan, tc.days)
		if got == nil && tc.state == "" {
			continue
		}
		if got == nil || got.State != tc.state || got.NeedBytes != tc.need || got.ReclaimableBytes != old.ReclaimableBytes {
			t.Errorf("%s: %+v, want %q and %d", name, got, tc.state, tc.need)
		}
	}
}

// Only stopped attempts count, once a day, until one gets through.
func TestShrinkAttemptsCountDays(t *testing.T) {
	a := &App{opts: Options{DataDir: t.TempDir()}, log: slog.New(slog.DiscardHandler)}
	day := time.Date(2026, 12, 24, 3, 0, 0, 0, time.UTC)
	days := func(want int) {
		t.Helper()
		if got := len(a.readShrinkAttempts().Days); got != want {
			t.Fatalf("%d days, want %d", got, want)
		}
	}
	days(0)
	a.noteShrinkAttempt(store.ErrCompactForeground, day)
	a.noteShrinkAttempt(store.ErrCompactForeground, day.Add(time.Hour))
	days(1)
	a.noteShrinkAttempt(errors.New("disk busy"), day.AddDate(0, 0, 1))
	days(1)
	a.noteShrinkAttempt(store.ErrCompactForeground, day.AddDate(0, 0, 2))
	days(2)
	a.noteShrinkAttempt(nil, day.AddDate(0, 0, 3))
	days(0)
	if _, err := os.Stat(a.shrinkAttemptsPath()); !os.IsNotExist(err) {
		t.Fatalf("the note stays: %v", err)
	}
}
