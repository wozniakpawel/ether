package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/startup"
	"github.com/braedonsaunders/ether/internal/store"
)

// databaseHealth is shared-database connectivity as the owner UI shows
// it: GET /ether/api/cluster/ (field "database") and
// GET /ether/api/status/database.
type databaseHealth struct {
	Engine string `json:"engine,omitempty"`
	// Clustered is false on a standalone (SQLite) server, which reports
	// nothing else.
	Clustered bool `json:"clustered"`
	// State is "ok", "degraded" (unreachable; writes are being held) or
	// "recovering" (reachable again; held writes are being written).
	State     string     `json:"state"`
	Reachable bool       `json:"reachable"`
	DownSince *time.Time `json:"downSince,omitempty"`
	LastError string     `json:"lastError,omitempty"`
	// LastHeartbeat is this node's last successful cluster heartbeat.
	LastHeartbeat *time.Time `json:"lastHeartbeat,omitempty"`
	// Held is the number of writes (watch progress, resume points, play
	// records) kept in memory until the database answers; Dropped counts
	// writes discarded because an outbox was full.
	Held     int                  `json:"held"`
	Dropped  int64                `json:"dropped,omitempty"`
	Outboxes []store.OutboxStatus `json:"outboxes,omitempty"`
	// Message is a one-line summary for the owner.
	Message string `json:"message,omitempty"`
	// Integrity is the last SQLite check for damage in this process.
	// Checks run during maintenance, on demand, or after a restore.
	Integrity *store.Integrity `json:"integrity,omitempty"`
	// Check is set while a database check runs (the console's or the
	// maintenance task's) and after one that could not run. A check that ran
	// leaves its result in Integrity.
	Check  *databaseCheck      `json:"check,omitempty"`
	SQLite *store.SQLiteHealth `json:"sqlite,omitempty"`
	// Upgrade is set while an upgrade is finishing after the server started
	// listening. The server answers every request meanwhile.
	Upgrade *databaseUpgrade `json:"upgrade,omitempty"`
	// Shrink is set while an old SQLite file is larger than what is in it.
	Shrink *databaseShrink `json:"shrink,omitempty"`
	// IndexRepair is set while Ether rebuilds indexes of its own that the
	// database lacks (repairMissingIndexes).
	IndexRepair *databaseIndexRepair `json:"indexRepair,omitempty"`
}

// databaseIndexRepair names the indexes being rebuilt: Missing is how many
// are left, Rebuilding the one being built now ("" between builds), Queued
// set when the rebuild found other index or schema work holding the
// database's index-build session (PostgreSQL builds one index at a time,
// perhaps on another node) and waits for its release, Failed "name: cause"
// of an index whose build failed, which the next database check tries
// again.
type databaseIndexRepair struct {
	Missing    int    `json:"missing"`
	Rebuilding string `json:"rebuilding,omitempty"`
	Queued     bool   `json:"queued,omitempty"`
	Failed     string `json:"failed,omitempty"`
}

func (a *App) databaseIndexRepair() *databaseIndexRepair {
	// Memory only: the passes keep it current.
	status := store.IndexRepair(a.db)
	if !status.Pending() {
		return nil
	}
	return &databaseIndexRepair{Missing: len(status.Missing), Rebuilding: status.Rebuilding, Queued: status.Queued, Failed: status.Failed}
}

// repairMissingIndexes rebuilds, as background work, the indexes Ether
// expects that the database lacks, such as ones an owner dropped as unused
// (store.RepairMissingIndexes). Nothing runs it on a timer: it runs once the
// upgrade work after start is done, in the database maintenance task and in
// the owner's database check. A call while a pass runs makes that pass run
// once more.
func (a *App) repairMissingIndexes() {
	a.runIndexRepair(store.RepairMissingIndexes)
}

// resumeIndexRepair runs the repair pass that stopped queued behind another
// holder of the index-build session, if one did (store.ResumeIndexRepair).
func (a *App) resumeIndexRepair() {
	a.runIndexRepair(store.ResumeIndexRepair)
}

func (a *App) runIndexRepair(pass func(context.Context, *sql.DB, *slog.Logger) (int, error)) {
	if a.db == nil {
		return
	}
	a.background.Start(func(ctx context.Context) {
		n, err := pass(ctx, a.db, a.log.With("component", "database"))
		if err != nil && ctx.Err() == nil {
			a.log.Warn("database: could not rebuild every missing index", "err", err)
		}
		if n != 0 || err != nil {
			a.publishDashboard()
		}
	})
}

// indexBuildReleasedTopic tells the nodes of a cluster that one of them
// released the index-build session of their database. The payload is the
// sender's node ID.
const indexBuildReleasedTopic = "database:index-build-released"

// watchIndexBuildReleases resumes a queued missing-index repair each time
// the index-build session is released: by this node
// (store.OnIndexBuildReleased), or by another node of the cluster, which
// says so on the cluster bus. A holder that is in the middle of an upgrade
// to a newer release tells too, so this node resumes with its own view of
// the schema, whatever the holder's. After the bus reconnects, releases may
// have been missed: that counts as one. A node whose repair failed to build
// an index resumes too, so an index the leader's maintenance has built
// since leaves its list (store.ResumeIndexRepair).
//
// It also tells the cluster once when it starts: this node's open held the
// migration lock, which is the index-build session's lock too, and while
// it waited for it, builders of other nodes handed the session back to it
// (store.TryPostgresIndexBuild). Neither says so where it happens: the open
// runs before the bus. The returned func stops it.
func (a *App) watchIndexBuildReleases() (stop func()) {
	if a.db == nil {
		return func() {}
	}
	self := ""
	if a.cluster != nil {
		self = a.cluster.Self().ID
	}
	released := func() {
		if store.NoteIndexBuildReleased(a.db) {
			a.resumeIndexRepair()
		}
	}
	announce := func() {
		if a.cluster == nil || !a.clustered() {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := a.cluster.Publish(ctx, indexBuildReleasedTopic, []byte(self)); err != nil {
			a.log.Debug("database: could not tell the cluster the index-build session is free", "err", err)
		}
	}
	store.OnIndexBuildReleased(a.db, func(resume bool) {
		if resume {
			a.resumeIndexRepair()
		}
		announce()
	})
	stops := []func(){func() { store.OnIndexBuildReleased(a.db, nil) }}
	if a.cluster != nil {
		stops = append(stops,
			a.cluster.Subscribe(indexBuildReleasedTopic, func(sender []byte) {
				// This node's own releases are noted where they happen.
				if string(sender) != self {
					released()
				}
			}),
			a.cluster.Subscribe(cluster.TopicResync, func([]byte) { released() }))
		go announce()
	}
	return func() {
		for _, stop := range stops {
			stop()
		}
	}
}

// databaseUpgrade is how far the part of an upgrade that finishes after the
// server listens has come: Done of its Steps are complete. Both are zero
// while only the copy of the database from before the upgrade is written.
type databaseUpgrade struct {
	Steps int `json:"steps"`
	Done  int `json:"done"`
	// Failed lists the steps that failed at their last attempt, one
	// "component/version: cause" each. The server keeps trying them, and the
	// upgrade does not finish while one is listed.
	Failed []string `json:"failed,omitempty"`
	// IndexMismatch is a failure of online work, separate from Integrity.
	IndexMismatch string `json:"indexMismatch,omitempty"`
	// Step is what the upgrade is doing now, when it is doing something.
	Step *databaseUpgradeStep `json:"step,omitempty"`
	// LongestEstimate is the pending step with the longest usable estimate.
	LongestEstimate *databaseUpgradeStep `json:"longestEstimate,omitempty"`
}

// databaseUpgradeStep is what the upgrade is doing now. Activity is
// "snapshot" (copying the database from before the upgrade), "index"
// (building, or waiting for, Index), "index_drop" (removing Index),
// "table_rebuild" (copying Table beside itself with its new indexes),
// "backfill" (rewriting stored rows in chunks), "migration" or "repair".
// Migration is the step, "component/version".
type databaseUpgradeStep struct {
	Activity       string `json:"activity"`
	Migration      string `json:"migration,omitempty"`
	Index          string `json:"index,omitempty"`
	Table          string `json:"table,omitempty"`
	ElapsedSeconds int64  `json:"elapsedSeconds,omitempty"`
	WaitingWAL     bool   `json:"waitingWAL,omitempty"`
	// WaitingViewersUntil is set while the index waits until nobody is watching:
	// it is built then at the latest.
	WaitingViewersUntil *time.Time                 `json:"waitingViewersUntil,omitempty"`
	Progress            *store.UpgradeStepProgress `json:"progress,omitempty"`
}

// databaseCheck describes a deferred or running check, or the last check
// that could not run.
type databaseCheck struct {
	State    string `json:"state,omitempty"`
	Error    string `json:"error,omitempty"`
	Deferred bool   `json:"deferred,omitempty"`
}

var errIntegrityDeferred = errors.New("database check deferred until the SQLite upgrade finishes")

// A full SQLite integrity reader pins a snapshot. Upgrade chunks can hit
// their WAL hold before the scan reaches its own WAL-growth cutoff.
func (a *App) databaseIntegrityDeferred(ctx context.Context) bool {
	return a.db != nil && store.DialectOf(a.db) == store.SQLite &&
		(a.upgradeSpacePending.Load() || store.OnlineUpgrade(ctx, a.db).Pending())
}

func (a *App) databaseUpgrade() *databaseUpgrade {
	// The progress is counted in memory; this reads no rows.
	status := store.UpgradeProgress(context.Background(), a.db)
	if !status.Pending() {
		return nil
	}
	upgrade := &databaseUpgrade{Steps: status.Steps, Done: status.Done, Failed: status.Failed, IndexMismatch: status.IndexMismatch}
	switch {
	case status.WaitingRead == store.BackupRead:
		upgrade.Step = &databaseUpgradeStep{Activity: "waiting_backup"}
	case status.WaitingRead != "":
		upgrade.Step = &databaseUpgradeStep{Activity: "waiting_read"}
	case status.Snapshot:
		upgrade.Step = &databaseUpgradeStep{Activity: "snapshot"}
	default:
		upgrade.Step = describeDatabaseUpgradeStep(status.Step)
		upgrade.LongestEstimate = describeDatabaseUpgradeStep(status.LongestEstimate)
	}
	return upgrade
}

func describeDatabaseUpgradeStep(step store.UpgradeStep) *databaseUpgradeStep {
	if step.Activity == "" {
		return nil
	}
	var elapsed int64
	if !step.Started.IsZero() {
		elapsed = int64(time.Since(step.Started) / time.Second)
	}
	var until *time.Time
	if !step.ViewersUntil.IsZero() {
		until = &step.ViewersUntil
	}
	return &databaseUpgradeStep{WaitingViewersUntil: until, Activity: step.Activity, Migration: step.Migration,
		Index: step.Index, Table: step.Table, ElapsedSeconds: elapsed,
		WaitingWAL: step.WaitingWAL, Progress: step.Progress}
}

func (a *App) databaseHealth() databaseHealth {
	if a.dbAvail == nil {
		h := databaseHealth{Engine: "sqlite", State: "ok", Reachable: true, Integrity: a.integrity.Load(), Check: a.databaseCheckState(), Shrink: a.shrink.Load(), SQLite: a.sqliteHealth(), Upgrade: a.databaseUpgrade(), IndexRepair: a.databaseIndexRepair()}
		if h.SQLite != nil {
			h.State, h.Reachable = h.SQLite.State, h.SQLite.State == "ok"
		}
		if h.Integrity != nil && !h.Integrity.OK {
			h.State = "degraded"
		}
		return h
	}
	h := databaseHealth{Engine: "postgres", Clustered: a.clustered(), Check: a.databaseCheckState(), Upgrade: a.databaseUpgrade(), IndexRepair: a.databaseIndexRepair()}
	av := a.dbAvail.State()
	h.Reachable, h.LastError = av.Reachable, av.LastError
	if !av.DownSince.IsZero() {
		t := av.DownSince
		h.DownSince = &t
	}
	if pg, ok := a.cluster.(*cluster.Postgres); ok {
		if t := pg.Health().LastHeartbeat; !t.IsZero() {
			h.LastHeartbeat = &t
		}
	}
	add := func(st store.OutboxStatus, ok bool) {
		if !ok {
			return
		}
		h.Outboxes = append(h.Outboxes, st)
		h.Held += st.Depth
		h.Dropped += st.Dropped
	}
	if a.state != nil {
		add(a.state.OutboxStatus())
	}
	if a.playback != nil {
		add(a.playback.ResumeOutboxStatus())
	}
	if a.stats != nil {
		add(a.stats.OutboxStatus())
	}
	switch {
	case !h.Reachable:
		h.State = "degraded"
		h.Message = fmt.Sprintf("Database unreachable since %s — active streams continue and progress is being held (%d pending).",
			h.DownSince.Local().Format("15:04:05"), h.Held)
	case h.Held > 0:
		h.State = "recovering"
		h.Message = fmt.Sprintf("Database reachable again — writing %d held updates.", h.Held)
	default:
		h.State = "ok"
	}
	return h
}

func (a *App) sqliteHealth() *store.SQLiteHealth {
	if a.sqliteMonitor == nil {
		return nil
	}
	h := a.sqliteMonitor.Snapshot()
	return &h
}

func (a *App) sqliteLiveness() *store.SQLiteHealth {
	if a.sqliteMonitor == nil {
		return nil
	}
	h := a.sqliteMonitor.Liveness()
	return &h
}

func (a *App) databaseStatus(context.Context) any { return a.databaseHealth() }

// storageStatus is the playback data folder's filesystem and whether cache
// cleanup trusts it (#305): GET /ether/api/status/storage, and the
// "storage" dashboard section.
func (a *App) storageStatus(context.Context) any {
	if a.playback == nil {
		return nil
	}
	if fs, ok := a.playback.PayloadFilesystem(); ok {
		return fs
	}
	return nil
}

// checkDatabase is POST /ether/api/status/database/check. It starts the
// check the database maintenance task runs, PRAGMA quick_check over the
// background pool, as background work, and answers at once with the check
// "running". The check has no deadline: on a database of many gigabytes it
// takes minutes, as it does in maintenance. Its result replaces Integrity
// when it is done, and the console sees it in GET /ether/api/status/database.
//
// One check runs at a time. A click while one runs, the maintenance task's
// or the upgrade's included, joins it. A check that could not run (the
// server stopped, the database closed) never changes the last result; it is
// reported in Check instead. quick_check is a read: requests keep reading
// and writing meanwhile.
func (a *App) checkDatabase(ctx context.Context) (any, error) {
	if a.db == nil {
		return nil, fmt.Errorf("database is not available")
	}
	if a.databaseIntegrityDeferred(ctx) {
		health := a.databaseHealth()
		// The upgrade can finish while building the status. This request
		// still deferred instead of starting a check.
		health.Check = &databaseCheck{Deferred: true}
		return health, nil
	}
	if a.upgradeCheck.Load() {
		// The check after an upgrade waits for a quiet server. This one starts
		// now and settles that one too.
		a.endCheckRun(ctx)
	}
	if run := a.startCheckRun(context.WithoutCancel(ctx)); run != nil {
		a.integrityCheckFailed.Store(nil)
		if !a.background.Start(func(ctx context.Context) {
			defer context.AfterFunc(ctx, func() { run.cancel(nil) })()
			a.runDatabaseCheck(run)
		}) {
			run.end()
			return nil, context.Canceled
		}
		a.publishDashboard()
	}
	return a.databaseHealth(), nil
}

// runDatabaseCheck is the console's database check, and ends run.
func (a *App) runDatabaseCheck(run *checkRun) {
	defer a.publishDashboard()
	defer run.end()
	ctx := run.ctx
	if a.databaseIntegrityDeferred(ctx) {
		return
	}
	// The owner's wish also wakes the automatic check, if it rests.
	if h := a.checkHistory(ctx); h.tries != 0 {
		h.tries = 0
		a.saveCheckHistory(ctx, h)
	}
	res, err := a.runCheck(ctx, nil)
	switch {
	case errors.Is(err, store.ErrCheckUnfinished), errors.Is(err, store.ErrCheckNotBegun):
	case ctx.Err() != nil && err != nil:
		// The server stops, or maintenance took over and checks itself.
	case err != nil:
		a.log.Warn("database check could not run", "err", err)
		cause := err.Error()
		a.integrityCheckFailed.Store(&cause)
	case res.OK:
		// The owner's check also looks for indexes the database lacks.
		a.repairMissingIndexes()
	}
}

// databaseCheckState is the Check of the database status.
func (a *App) databaseCheckState() *databaseCheck {
	if a.databaseIntegrityDeferred(context.Background()) {
		return &databaseCheck{Deferred: true}
	}
	if a.integrityChecking.Load() {
		return &databaseCheck{State: "running"}
	}
	if cause := a.integrityCheckFailed.Load(); cause != nil {
		return &databaseCheck{State: "failed", Error: *cause}
	}
	return nil
}

// A separate heartbeat keeps outage handling independent of pool saturation
// and of cluster leadership. The SQL pools reconnect on normal use.
func (a *App) startDatabaseMonitor(ctx context.Context, rawURL string) error {
	db, err := store.OpenPostgresMonitor(rawURL)
	if err != nil {
		return err
	}
	availability := store.NewProbedAvailability()
	a.dbAvail = availability
	outage := startup.NewDatabaseOutage()
	a.dbOutage = outage
	front := a.opts.front
	if front != nil {
		front.dbOutage.Store(outage)
	}
	monitorCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	a.closers = append(a.closers, func() {
		stop()
		<-done
		if front != nil {
			front.dbOutage.CompareAndSwap(outage, nil)
		}
	})
	go func() {
		defer close(done)
		defer db.Close()
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		const failuresBeforeOutage = 3
		failures := 0
		for monitorCtx.Err() == nil {
			check, cancel := context.WithTimeout(monitorCtx, time.Second)
			err := db.PingContext(check)
			cancel()
			if monitorCtx.Err() != nil {
				return
			}
			if err == nil {
				failures = 0
				outage.SetReachable(true)
				availability.OK()
			} else {
				failures++
				if failures >= failuresBeforeOutage {
					outage.SetReachable(false)
					availability.Fail(err)
				}
			}
			select {
			case <-monitorCtx.Done():
				return
			case <-tick.C:
			}
		}
	}()
	return nil
}
