package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/atomicfile"
	"github.com/braedonsaunders/ether/internal/store"
)

// A database file from before v0.3.6 does not get smaller by itself when much of
// it is emptied, as by an update that needs less. It has to be written anew once
// (store.CompactWhenIdle), and nightly maintenance tries that while nobody plays
// (maybeAutoCompact). The owner sees under Maintenance > Database how much smaller
// the file could be and what it waits for.
const (
	shrinkLook     = time.Hour // the free space inside changes slowly
	shrinkSuffix   = ".shrink-attempts"
	shrinkBusyDays = 3
)

// databaseShrink is why a file is larger than what is in it.
type databaseShrink struct {
	// State is "waiting" for the night, "disk" or "temp" for free space on the
	// database's drive or in the temporary folder, or "busy" when the server was
	// in use at each attempt.
	State            string `json:"state"`
	ReclaimableBytes int64  `json:"reclaimableBytes"`
	NeedBytes        int64  `json:"needBytes,omitempty"`
	Days             int    `json:"days,omitempty"`
}

// shrinkAttempts are the days on which an attempt was stopped, kept beside the
// database until one is not.
type shrinkAttempts struct {
	Days []string `json:"days"`
}

func (a *App) shrinkAttemptsPath() string {
	return filepath.Join(a.opts.DataDir, "ether.db") + shrinkSuffix
}

func (a *App) readShrinkAttempts() (attempts shrinkAttempts) {
	if data, err := os.ReadFile(a.shrinkAttemptsPath()); err == nil {
		_ = json.Unmarshal(data, &attempts)
	}
	return attempts
}

// noteShrinkAttempt records how an attempt ended.
func (a *App) noteShrinkAttempt(err error, now time.Time) {
	if !errors.Is(err, store.ErrCompactForeground) {
		if err == nil {
			a.shrink.Store(nil)
			_ = os.Remove(a.shrinkAttemptsPath())
		}
		return
	}
	attempts := a.readShrinkAttempts()
	day := now.Format(time.DateOnly)
	if slices.Contains(attempts.Days, day) {
		return
	}
	attempts.Days = append(attempts.Days, day)
	if data, err := json.Marshal(attempts); err == nil {
		if err := atomicfile.Write(a.shrinkAttemptsPath(), data, 0o600); err != nil {
			a.log.Warn("database: could not note an attempt to shrink the file", "err", err)
		}
	}
}

// worthShrinking reports whether an old file has enough free space inside.
func worthShrinking(plan store.CompactPlan) bool {
	return plan.Supported && !plan.Incremental && (plan.ReclaimableBytes >= autoCompactMinBytes ||
		plan.ReclaimableBytes >= autoCompactSmallMinBytes && plan.ReclaimableBytes*autoCompactSmallMinDenom >= plan.DatabaseBytes)
}

func describeShrink(plan store.CompactPlan, days int) *databaseShrink {
	if !worthShrinking(plan) {
		return nil
	}
	shrink := &databaseShrink{State: "waiting", ReclaimableBytes: plan.ReclaimableBytes}
	switch {
	case plan.Blocked == "disk":
		shrink.State, shrink.NeedBytes = "disk", plan.NeedBytes
	case plan.Blocked == "temp":
		shrink.State, shrink.NeedBytes = "temp", plan.TempNeedBytes
	case days >= shrinkBusyDays:
		shrink.State, shrink.Days = "busy", days
	}
	return shrink
}

// watchShrink keeps the state current until the file gives back free space by
// itself.
func (a *App) watchShrink(ctx context.Context) {
	if a.db == nil || store.DialectOf(a.db) != store.SQLite {
		return
	}
	tick := time.NewTicker(shrinkLook)
	defer tick.Stop()
	for {
		switch plan, err := store.PlanCompact(ctx, a.db); {
		case err != nil:
			a.log.Debug("database: could not tell how much smaller the file could be", "err", err)
		case plan.Incremental:
			a.shrink.Store(nil)
			return
		default:
			a.shrink.Store(describeShrink(plan, len(a.readShrinkAttempts().Days)))
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
