package app

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// The first clients after a start have the disk to themselves for
// upgradeHeadStart, and then until no page has been built for settledAfter,
// but not beyond settleLimit. An unfinished upgrade, rebuilds of stored
// recommendations and their statistics wait for that. They read whole tables
// and indexes, and on a slow disk with nothing cached that took the first
// Home past the 15 seconds Plex on Fire TV waits for it.
const (
	upgradeHeadStart = 45 * time.Second
	settledAfter     = 3 * time.Second
	settleLimit      = 5 * time.Minute
)

// awaitSettled returns when the start has settled, or with ctx's error.
func awaitSettled(ctx context.Context, busy func() bool) error {
	start := time.Now()
	lastBusy := start.Add(-settledAfter)
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case now := <-tick.C:
			if busy() {
				lastBusy = now
			}
			since := now.Sub(start)
			if since >= settleLimit || since >= upgradeHeadStart && now.Sub(lastBusy) >= settledAfter {
				return nil
			}
		}
	}
}

// whenSettled makes a background job wait until the start has settled and the
// copy from before an upgrade is written. It is
// for jobs that read much and that no page, search or playback waits for.
func (a *App) whenSettled(job func(context.Context)) func(context.Context) {
	return func(ctx context.Context) {
		if a.settled != nil {
			select {
			case <-a.settled:
			case <-ctx.Done():
				return
			}
		}
		job(ctx)
	}
}

// afterSnapshot makes a background job that reads or writes much, and that no
// page, search or playback waits for, begin after the copy of the database
// from before an upgrade. Without one it begins at once.
func (a *App) afterSnapshot(job func(context.Context)) func(context.Context) {
	return func(ctx context.Context) {
		if a.awaitSnapshot(ctx) == nil {
			job(ctx)
		}
	}
}

func (a *App) awaitSnapshot(ctx context.Context) error {
	if a.db == nil {
		return ctx.Err()
	}
	select {
	case <-store.UpgradeSnapshotGone(ctx, a.db):
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

// settleStart closes a.settled once the start has settled and the copy from
// before an upgrade is written. Until the start has settled it holds an
// unfinished upgrade back, except for the small steps pages wait for.
func (a *App) settleStart(ctx context.Context, background *backgroundGroup) {
	if a.db == nil || store.DialectOf(a.db) != store.SQLite || a.opts.fixtureFakeClock {
		return
	}
	goOn := store.RestOnlineUpgrade(ctx, a.db)
	background.run(ctx, "settle start", func(ctx context.Context) {
		if awaitSettled(ctx, a.sqliteReadGate.ClientBusy) == nil {
			a.startSettled(ctx, goOn)
		}
	})
}

// startSettled lets an unfinished upgrade go on, the copy from before it first,
// and closes a.settled once that copy is over.
func (a *App) startSettled(ctx context.Context, goOn func()) {
	goOn()
	if a.settled != nil && a.awaitSnapshot(ctx) == nil {
		close(a.settled)
	}
}

// Give serving upgrade work its own cancellation so it can yield before
// the rest of shutdown waits for HTTP, clients or component joins.
func (a *App) startUpgradeWorkers(ctx context.Context, background *backgroundGroup) context.CancelFunc {
	ctx, stop := context.WithCancel(ctx)
	a.watchStop.mu.Lock()
	if a.watchStop.stopping {
		stop()
	} else {
		a.watchStop.stopUpgrade = stop
	}
	a.watchStop.mu.Unlock()
	a.settleStart(ctx, background)
	background.run(ctx, "upgrade work", a.runUpgradeWork)
	background.run(ctx, "online work", a.serveOnlineWork)
	return stop
}

// runUpgradeWork is owned by the server's shutdown group. A separate
// sampler keeps session enumeration out of the SQLite page-cache callback.
//
// It finishes what an upgrade left for after listening: the copy of the
// database from before the upgrade (backfills wait for it), then it hands the
// client sort indexes to the online work queue once the catalogue can take
// them, reports the end of the online upgrade, rebuilds the indexes the
// database lacks once nothing of the upgrade is left (on every start), and
// runs the integrity check once the server is quiet. Every backfill and index build is online work
// (serveOnlineWork): none of it waits for a quiet server, and no client
// interrupts it.
func (a *App) runUpgradeWork(ctx context.Context) {
	if a.db == nil || store.DialectOf(a.db) != store.SQLite {
		return
	}
	path := filepath.Join(a.opts.DataDir, "ether.db")
	if store.UpgradeSnapshotPending(ctx, a.db) {
		// It begins after upgradeHeadStart, and the rest of the upgrade
		// cannot start before it is done. It gives way to page requests
		// and to Ether's own long reads, which are over sooner.
		// A copy that cannot be written is given up and logged, and the
		// upgrade goes on without it: so does the rest of this work, the
		// start's missing-index pass included. Only a server that is
		// stopping leaves it for the next start.
		if err := store.FinishUpgradeSnapshotBeside(ctx, a.db, func() bool {
			return a.sqliteReadGate.ClientBusy() || store.LongReadRunning(ctx, a.db)
		}); err != nil && ctx.Err() != nil {
			return
		}
	}
	upgrading := store.OnlineUpgrade(ctx, a.db).Pending()
	if !upgrading && a.availability != nil {
		a.availability.WakeSeasonRevisits()
	}
	scan := store.MigrationScanPending(path)
	repaired := false
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	idle := 0
	problem := ""
	lastProgress := time.Now()
	var lastSpaceError string
	for {
		if upgrading {
			status := store.OnlineUpgrade(ctx, a.db)
			problem = a.reportUpgradeProblem(problem, upgradeProblem(status, store.OnlineTableSwaps(ctx, a.db)))
			if status.Pending() && time.Since(lastProgress) >= 30*time.Second {
				lastProgress = time.Now()
				a.publishDashboard()
			}
		}
		if upgrading && !store.OnlineUpgrade(ctx, a.db).Pending() {
			upgrading = false
			problem = a.reportUpgradeProblem(problem, "")
			store.DropKeptIndexStats(path)
			a.log.Info("database: the upgrade finished in the background", "steps", store.OnlineUpgrade(ctx, a.db).Steps)
			// The console drops its progress line now rather than at its next poll.
			a.publishDashboard()
			// New tables and indexes are planned with real statistics from
			// the next maintenance pass rather than from defaults.
			a.catalog.WakePlannerStats()
			if a.availability != nil {
				a.availability.WakeSeasonRevisits()
			}
		}
		if err := a.catalog.LoadTitleIndexes(ctx); err != nil && ctx.Err() == nil {
			a.log.Warn("catalog: read the title indexes", "err", err)
		}
		if !repaired && !upgrading && !a.upgradeSpacePending.Load() {
			// The schema is the one this release describes: the indexes
			// the database should have and lacks are rebuilt, on every
			// start, as on PostgreSQL (runDeferredPostgresIndexes).
			repaired = true
			a.repairMissingIndexes()
		}
		if !upgrading && !scan && !a.upgradeSpacePending.Load() {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if store.OnlineUpgrade(ctx, a.db).Pending() {
			idle = 0
			continue
		}
		if a.upgradeSpacePending.Load() {
			idle = 0
			if err := a.releaseUpgradeSpace(ctx, path); err != nil && ctx.Err() == nil {
				if detail := err.Error(); detail != lastSpaceError {
					a.log.Warn("database: will retry returning space after the upgrade", "err", err)
					lastSpaceError = detail
				}
			} else {
				lastSpaceError = ""
			}
			continue
		}
		if !scan {
			continue
		}
		// Once the upgrade is complete, wait for thirty quiet seconds before
		// opening a full-file read snapshot.
		if a.sqliteReadGate.ClientBusy() || a.activeSessionCount() > 0 {
			idle = 0
			continue
		}
		if idle++; idle < 30 {
			continue
		}
		idle = 0
		// One try. A check that does not finish, or gave way to maintenance,
		// is left to the nightly one: the marker stays until a check passes.
		if !a.checkDue(ctx, time.Now()) || !store.MigrationScanPending(path) {
			scan = false
			continue
		}
		check := a.startCheckRun(ctx)
		if check == nil {
			continue
		}
		a.upgradeCheck.Store(true)
		result, err := a.checkUpgrade(check.ctx)
		gaveWay := check.ctx.Err() != nil
		a.upgradeCheck.Store(false)
		check.end()
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, errIntegrityDeferred) {
			continue
		}
		if err != nil && !gaveWay && !errors.Is(err, store.ErrCheckUnfinished) && !errors.Is(err, store.ErrCheckNotBegun) {
			a.log.Warn("database: the check after the upgrade could not run; maintenance checks at night", "err", err)
		}
		a.publishDashboard()
		scan = false
		if err == nil && !result.OK {
			return
		}
	}
}

// serveOnlineWork runs size-proportional writes (derived-table backfills,
// row upgrades) once the front door is open. Nothing submitted earlier ran.
func (a *App) serveOnlineWork(ctx context.Context) {
	if a.db == nil {
		return
	}
	store.SetViewers(ctx, a.db, func() bool { return a.activeSessionCount() > 0 })
	store.ServeOnlineWork(ctx, a.db, func(work string, err error) {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, store.ErrWriteGateBusy) {
			a.log.Warn("database: will retry online work", "work", work, "err", err)
			// A step of an upgrade that fails shows in the console now.
			a.publishDashboard()
		}
	})
}

// checkUpgrade is the check after an upgrade. It pauses while a client waits or
// somebody watches, within the time every check has.
func (a *App) checkUpgrade(ctx context.Context) (store.Integrity, error) {
	if a.databaseIntegrityDeferred(ctx) {
		return store.Integrity{}, errIntegrityDeferred
	}
	scan, cancel := context.WithCancel(ctx)
	var playing atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(250 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-scan.Done():
				return
			case <-tick.C:
				playing.Store(a.activeSessionCount() > 0)
			}
		}
	}()
	defer func() { cancel(); <-done }()
	return a.runCheck(scan, func() bool { return playing.Load() || a.sqliteReadGate.ClientBusy() })
}

// upgradeProblem says why the online upgrade is not getting anywhere, "" when
// it is: no turn of its work has succeeded for a long time (store's
// upgradeStallAfter), or a table's rebuild keeps starting over because
// something changes the table under it.
func upgradeProblem(status store.OnlineUpgradeStatus, swaps []store.TableSwapStats) string {
	if status.Stalled > 0 {
		return fmt.Sprintf("the database upgrade has made no progress for %s (%d of %d steps done)", status.Stalled.Round(time.Minute), status.Done, status.Steps)
	}
	for _, swap := range swaps {
		if swap.Restarts >= store.SwapRestartsProblem {
			return fmt.Sprintf("the database upgrade's rebuild of %s has started over %d times", swap.Table, swap.Restarts)
		}
	}
	return ""
}

// reportUpgradeProblem logs and raises a problem when it begins or changes,
// clears it when it ends, and returns the problem now reported.
func (a *App) reportUpgradeProblem(reported, problem string) string {
	if problem == reported {
		return reported
	}
	if problem != "" {
		a.log.Warn("database: "+problem, "component", "database_upgrade")
		a.observeSystemHealth("database_upgrade", "degraded", problem)
	} else {
		a.observeSystemHealth("database_upgrade", "ok", "the database upgrade is making progress")
	}
	return problem
}
