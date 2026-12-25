package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// A new server syncs as soon as setup is done, steps aside for playback, tries
// again after a failure, and stops once a sync has finished.
func TestFirstSyncRunsUntilItHasFinishedOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var events []string
		event := func(what string) {
			events = append(events, fmt.Sprint(what, " ", time.Since(start).Round(time.Second)))
		}
		at := func(d time.Duration) bool { return time.Since(start) >= d }
		tries := 0
		sync := firstSync{
			log:    slog.New(slog.DiscardHandler),
			ready:  func() bool { return at(time.Minute) },
			key:    func() string { return "key" },
			synced: func(context.Context) (bool, error) { return false, nil },
			streams: func(context.Context) int {
				if at(5*time.Minute) && !at(20*time.Minute) {
					return 1
				}
				return 0
			},
			sync: func(ctx context.Context) error {
				tries++
				event("begins")
				switch tries {
				case 1: // somebody plays a film meanwhile
					<-ctx.Done()
					event("steps aside")
					return ctx.Err()
				case 2:
					time.Sleep(time.Minute)
					return errors.New("network down")
				}
				time.Sleep(time.Hour)
				return nil
			},
		}
		if !sync.run(t.Context()) {
			t.Error("no sync finished")
		}
		event("done")
		want := "begins 1m0s, steps aside 5m0s, begins 20m0s, begins 36m0s, done 1h36m0s"
		if got := strings.Join(events, ", "); got != want {
			t.Errorf("got  %s\nwant %s", got, want)
		}
	})
}

func TestFirstSyncLeavesAServerThatHasSyncedAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sync := firstSync{
			log: slog.New(slog.DiscardHandler), ready: func() bool { return true }, key: func() string { return "key" }, streams: func(context.Context) int { return 0 },
			synced: func(context.Context) (bool, error) { return true, nil },
			sync:   func(context.Context) error { t.Error("synced again"); return nil },
		}
		if sync.run(t.Context()) {
			t.Error("reported a sync")
		}
		sync.ready = func() bool { return false }
		sync.synced = func(context.Context) (bool, error) {
			t.Error("asked the database before setup was done")
			return false, nil
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
		defer cancel()
		if sync.run(ctx) {
			t.Error("synced before setup was done")
		}
	})
}

// A sync that can't succeed is tried less and less often, and at once with another key.
func TestFirstSyncRestsLongerAfterEachFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var tries []string
		sync := firstSync{
			log: slog.New(slog.DiscardHandler), ready: func() bool { return true }, streams: func(context.Context) int { return 0 },
			synced: func(context.Context) (bool, error) { return false, nil },
			key: func() string {
				if time.Since(start) < 16*time.Hour {
					return "refused"
				}
				return "another"
			},
			sync: func(context.Context) error {
				tries = append(tries, time.Since(start).Round(time.Minute).String())
				if time.Since(start) > 16*time.Hour+10*time.Minute {
					return nil
				}
				return errors.New("key refused")
			},
		}
		if !sync.run(t.Context()) {
			t.Error("no sync finished")
		}
		const want = "0s 15m0s 1h15m0s 7h15m0s 13h15m0s 16h0m0s 16h15m0s"
		if got := strings.Join(tries, " "); got != want {
			t.Errorf("tried at %s, want %s", got, want)
		}
	})
}
