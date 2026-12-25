package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/backup"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
	"github.com/braedonsaunders/ether/internal/plugins/catalogue"
	"github.com/braedonsaunders/ether/internal/ratings"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/updater"
)

const maintenancePoll = 5 * time.Second

// A scheduled retention run may take retentionRunLimit however late it began, and
// up to retentionRunMost while the window is open: an update can leave millions of
// rows to delete. What is left goes the next night.
const (
	retentionRunLimit = 15 * time.Minute
	retentionRunMost  = time.Hour
)

func retentionLimit(now time.Time, cfg config.Updates) time.Duration {
	limit := retentionRunLimit
	if end := updater.MaintenanceWindowClose(now, cfg); !end.IsZero() {
		limit = max(limit, min(end.Sub(now), retentionRunMost))
	}
	return limit
}

func init() {
	store.Register("maintenance", 1, `
		CREATE TABLE maintenance_task (
			id TEXT PRIMARY KEY,
			last_run BIGINT NOT NULL,
			next_due BIGINT NOT NULL,
			failure TEXT NOT NULL
		);
	`)
	store.Register("maintenance", 2, `
		ALTER TABLE maintenance_task ADD COLUMN failure_code TEXT NOT NULL DEFAULT '';
		ALTER TABLE maintenance_task ADD COLUMN failure_provider TEXT NOT NULL DEFAULT '';
	`)
}

type maintenanceControl struct {
	mu             sync.Mutex
	running        string
	request        *maintenanceRequest
	wake           chan struct{}
	backupAlerts   backupAlerts
	backupAttempts backup.ScheduledAttempts
	// quiet holds the runs that found nothing due (errNothingDue): they
	// move the schedule here, in memory, and write nothing.
	quiet map[string]quietMaintenance
}

type quietMaintenance struct{ ran, next time.Time }

// errNothingDue is a task's report that it ran and found no work. The
// schedule moves on without a write: an idle server's scheduler does not
// rewrite its task rows every pass. A restart runs such a task once more.
var errNothingDue = errors.New("nothing was due")
var errIntegrityBusy = errors.New("a database integrity check is already running")

type maintenanceRequest struct {
	id        string
	confirmed bool
}

type maintenanceTask struct {
	id        string
	interval  time.Duration
	allowBusy bool
	run       func(context.Context) error
}

type maintenanceRow struct {
	ID              string     `json:"id"`
	LastRun         *time.Time `json:"lastRun,omitempty"`
	NextRun         *time.Time `json:"nextRun,omitempty"`
	Running         bool       `json:"running"`
	Queued          bool       `json:"queued,omitempty"`
	Failure         string     `json:"failure,omitempty"`
	FailureCode     string     `json:"failureCode,omitempty"`
	FailureProvider string     `json:"failureProvider,omitempty"`
	due             time.Time
}

const (
	collectionRefreshTask   = "collections"
	maintenanceFailureDelay = 15 * time.Minute
	maintenanceBusyAfter    = 3
)

func (task maintenanceTask) needsWindow() bool {
	return task.id != collectionRefreshTask
}

func (a *App) collectionRefresh() maintenanceTask {
	return maintenanceTask{collectionRefreshTask, 15 * time.Minute, false, func(ctx context.Context) error {
		var built int
		if updater.InMaintenanceWindow(time.Now(), a.cfg.Read().Updates) {
			built = a.collections.RunDue(ctx)
		} else {
			built = a.collections.RunDueRebuilds(ctx)
		}
		if err := ctx.Err(); err != nil || built > 0 {
			return err
		}
		return errNothingDue
	}}
}

func (a *App) maintenanceTasks(ctx context.Context) ([]maintenanceTask, error) {
	tasks := []maintenanceTask{
		{"retention", 24 * time.Hour, true, a.runPruners},
		{"database", 24 * time.Hour, false, a.maintainDatabase},
	}
	if a.cache != nil && a.cfg.OperatorPolicy().Allows(operatorpolicy.PersistentCache) {
		tasks = append(tasks, maintenanceTask{"media-cache", 24 * time.Hour, false, a.maintainMediaCache})
	}
	if a.collections != nil {
		tasks = append(tasks, a.collectionRefresh())
	}
	if a.catalog != nil && parityRunCatalogueWorkers() {
		tasks = append(tasks, maintenanceTask{"catalogue", a.catalog.MaintenanceInterval(), false, a.catalog.Maintain})
	}
	if a.backups != nil {
		v, err := a.backups.Settings(ctx)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, maintenanceTask{"backup", time.Duration(v.IntervalHours) * time.Hour, true, func(ctx context.Context) error {
			_, err := a.backups.Create(ctx)
			return err
		}})
	}
	if a.pluginsRT != nil && a.pluginsRT.mgr != nil {
		tasks = append(tasks, maintenanceTask{"plugin-updates", catalogue.DefaultRefreshInterval, false, func(ctx context.Context) error {
			err := a.pluginsRT.mgr.RefreshManifests(ctx)
			if ctx.Err() != nil || a.pluginsRT.cat == nil || !a.pluginsRT.cat.Configured() ||
				!a.cfg.OperatorPolicy().Allows(operatorpolicy.Marketplace) {
				return err
			}
			_, refreshErr := a.pluginsRT.cat.Refresh(ctx)
			return errors.Join(err, refreshErr)
		}})
	}
	if a.personalize != nil {
		tasks = append(tasks, maintenanceTask{"recommendations", 24 * time.Hour, false, a.personalize.TrainScheduled})
	}
	if a.vaultCompact != nil {
		tasks = append(tasks, maintenanceTask{"vault", 24 * time.Hour, false, a.vaultCompact})
	}
	if a.ratings != nil {
		tasks = append(tasks, maintenanceTask{"ratings", 15 * time.Minute, false, a.ratings.RefreshMissing})
	}
	return tasks, nil
}

func (a *App) maintainMediaCache(ctx context.Context) error {
	if err := a.cache.SweepContext(ctx); err != nil {
		return err
	}
	if a.mediaFiles != nil {
		return a.mediaFiles.SweepAllContext(ctx)
	}
	return nil
}

func (a *App) maintainDatabase(ctx context.Context) error {
	if a.databaseIntegrityDeferred(ctx) {
		return errIntegrityDeferred
	}
	replaces := a.endCheckRun(ctx)
	if !a.integrityChecking.CompareAndSwap(false, true) {
		return errIntegrityBusy
	}
	defer a.integrityChecking.Store(false)
	// Whether or not a write ends the rewrite, the statistics are still due.
	a.maybeAutoCompact(ctx)
	if err := store.Upkeep(ctx, store.BackgroundDB(a.db)); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if store.IsCorrupt(err) {
			a.recordIntegrity(store.Integrity{Findings: []string{err.Error()}, Checked: time.Now().UTC()})
		}
		return err
	}
	if asked, _ := ctx.Value(ownerAskedKey{}).(bool); asked || replaces || a.checkDue(ctx, time.Now()) {
		res, err := a.runCheck(ctx, nil)
		switch {
		case ctx.Err() != nil && err != nil:
			return ctx.Err()
		case errors.Is(err, store.ErrCheckUnfinished), errors.Is(err, store.ErrCheckNotBegun):
			// The rest of the maintenance is done, and the next night tries again.
		case err != nil:
			return fmt.Errorf("integrity check: %w", err)
		case !res.OK:
			return &store.CorruptionError{Integrity: res}
		}
	}
	a.retireUncheckedCopy(ctx)
	// Indexes the database lacks, such as ones an owner dropped as
	// unused, are rebuilt after the pass.
	a.repairMissingIndexes()
	return nil
}

func nextMaintenanceOpening(now time.Time, cfg config.Updates) time.Time {
	return updater.NextMaintenanceOpening(now, cfg)
}

func (task maintenanceTask) due(now, due time.Time, cfg config.Updates, active, quietest int) bool {
	if !task.needsWindow() {
		return !now.Before(due)
	}
	if now.Before(due) || !updater.InMaintenanceWindow(now, cfg) {
		return false
	}
	if active == 0 {
		return true
	}
	if !task.allowBusy || !task.overdue(now, due, cfg) {
		return false
	}
	// Prefer the lowest stream count observed this window. Near closing,
	// accept the current load so a brief earlier lull cannot starve retention.
	close := updater.MaintenanceWindowClose(now, cfg)
	return close.IsZero() || close.Sub(now) <= time.Minute ||
		(active <= quietest && close.Sub(now) <= 15*time.Minute)
}

// overdue is evaluated inside an open maintenance window.
func (task maintenanceTask) overdue(now, due time.Time, cfg config.Updates) bool {
	if task.id == "backup" && updater.MaintenanceWindowClose(now, cfg).IsZero() {
		// An always-open schedule has no closes to count.
		return !due.After(now.AddDate(0, 0, -maintenanceBusyAfter))
	}
	return updater.MaintenanceWindowEnds(due, now, cfg) >= maintenanceBusyAfter
}

func (a *App) maintenanceStreams(ctx context.Context) int {
	n := a.activeSessionCount()
	if a.clustered() && a.playback != nil {
		query, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		for _, session := range a.playback.RemoteSessions(query) {
			if core.SessionActiveStream(session) {
				n++
			}
		}
		if n == 0 {
			// The cluster registry can know about a reservation before its
			// first playback heartbeat. Fail closed if it cannot be read.
			if admitted, err := a.playback.Admitted(query); admitted || err != nil || query.Err() != nil {
				n = 1
			}
		}
	}
	return n
}

func (a *App) maintenanceRows(ctx context.Context, tasks []maintenanceTask, now time.Time) ([]maintenanceRow, error) {
	cfg := a.cfg.Read().Updates
	c := &a.maintenance
	c.mu.Lock()
	running := c.running
	queued := c.request
	c.mu.Unlock()
	rows := make([]maintenanceRow, 0, len(tasks))
	for _, task := range tasks {
		row := maintenanceRow{ID: task.id, Running: running == task.id, Queued: queued != nil && queued.id == task.id}
		var lastRun, due int64
		err := a.db.QueryRowContext(ctx, `SELECT last_run,next_due,failure,failure_code,failure_provider FROM maintenance_task WHERE id=?`, task.id).Scan(&lastRun, &due, &row.Failure, &row.FailureCode, &row.FailureProvider)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if lastRun != 0 {
			value := time.Unix(lastRun, 0)
			row.LastRun = &value
		}
		row.due = time.Unix(due, 0)
		if due == 0 {
			row.due = now
		}
		c.mu.Lock()
		quiet, ok := c.quiet[task.id]
		c.mu.Unlock()
		if ok && row.Failure == "" && (row.LastRun == nil || quiet.ran.After(*row.LastRun)) {
			row.LastRun, row.due = &quiet.ran, quiet.next
		}
		if task.id == "backup" {
			v, err := a.backups.Settings(ctx)
			if err != nil {
				return nil, err
			}
			if v.LastRun > 0 {
				value := time.Unix(v.LastRun, 0)
				if row.LastRun == nil || value.After(*row.LastRun) {
					row.LastRun = &value
				}
				if row.Failure == "" {
					row.due = value.Add(task.interval)
				} else {
					row.due = maxTime(row.due, value.Add(task.interval))
				}
			}
		}
		if task.interval > 0 && !row.Running && !row.Queued {
			next := maxTime(now, row.due)
			if task.needsWindow() {
				next = nextMaintenanceOpening(next, cfg)
			}
			row.NextRun = &next
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func (a *App) maintenanceStatus(ctx context.Context) (any, error) {
	tasks, err := a.maintenanceTasks(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := a.maintenanceRows(ctx, tasks, time.Now())
	if err != nil {
		return nil, err
	}
	return map[string]any{"tasks": rows, "canRun": a.cluster.IsLeader()}, nil
}

func (a *App) requestMaintenance(ctx context.Context, id string, confirmed bool) (any, error) {
	tasks, err := a.maintenanceTasks(ctx)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(tasks, func(t maintenanceTask) bool { return t.id == id }) {
		return nil, errors.New("unknown maintenance task")
	}
	if !a.cluster.IsLeader() {
		return nil, errors.New("open Maintenance on the cluster leader")
	}
	if id == "database" && a.databaseIntegrityDeferred(ctx) {
		return nil, errIntegrityDeferred
	}
	if !confirmed && a.maintenanceStreams(ctx) > 0 {
		return map[string]bool{"confirmationRequired": true}, nil
	}
	c := &a.maintenance
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.wake == nil || c.request != nil || c.running != "" {
		return nil, errors.New("maintenance is already running or unavailable")
	}
	c.request = &maintenanceRequest{id, confirmed}
	select {
	case c.wake <- struct{}{}:
	default:
	}
	return map[string]bool{"queued": true}, nil
}

func (a *App) saveMaintenance(ctx context.Context, id string, ran, due time.Time, failure string, providerFailure *ratings.ProviderError) error {
	last := int64(0)
	if !ran.IsZero() {
		last = ran.Unix()
	}
	var code, provider string
	if providerFailure != nil {
		code, provider = string(providerFailure.Code), providerFailure.Name()
	}
	_, err := a.db.ExecContext(ctx, `INSERT INTO maintenance_task(id,last_run,next_due,failure,failure_code,failure_provider) VALUES(?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET last_run=excluded.last_run,next_due=excluded.next_due,failure=excluded.failure,
		failure_code=excluded.failure_code,failure_provider=excluded.failure_provider`,
		id, last, due.Unix(), failure, code, provider)
	return err
}

func (a *App) runMaintenance(ctx context.Context) {
	// Scheduled maintenance is background work: its writes queue behind
	// request writers.
	ctx = store.MaintenanceWrite(ctx)
	c := &a.maintenance
	wake := make(chan struct{}, 1)
	c.mu.Lock()
	c.wake = wake
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.wake, c.request = nil, nil
		c.mu.Unlock()
	}()
	ticker := time.NewTicker(maintenancePoll)
	defer ticker.Stop()
	quietest := math.MaxInt
	// What somebody asks for in the console runs at once. What is due by
	// itself, the catalogue sync first of all, begins after the copy from
	// before an upgrade.
	copying := store.UpgradeSnapshotGone(ctx, a.db)
	select {
	case <-copying:
		copying = nil
	default:
	}
	for ctx.Err() == nil {
		c.mu.Lock()
		requested := c.request != nil
		c.mu.Unlock()
		if copying == nil || requested {
			if err := a.maintenancePass(ctx, &quietest); err != nil && ctx.Err() == nil {
				a.log.Warn("scheduled maintenance", "err", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-copying:
			copying = nil
		case <-wake:
		case <-ticker.C:
		}
	}
}

func (a *App) maintenancePass(ctx context.Context, quietest *int) error {
	now := time.Now()
	cfg := a.cfg.Read().Updates
	open := updater.InMaintenanceWindow(now, cfg)
	databaseDeferred := a.databaseIntegrityDeferred(ctx)
	c := &a.maintenance
	c.mu.Lock()
	req := c.request
	if databaseDeferred && req != nil && req.id == "database" {
		// The upgrade became pending after this request was admitted. Leave
		// database maintenance due without reserving the manual task slot.
		c.request, req = nil, nil
	}
	c.mu.Unlock()
	// A check that gives way does not hold maintenance up: the task ends it.
	databaseBusy := a.integrityChecking.Load() && a.checkRun.Load() == nil
	queuedCheck := req != nil && req.id == "database" && databaseBusy
	if !open {
		*quietest = math.MaxInt
	}
	var tasks []maintenanceTask
	if !open && req == nil {
		if a.collections == nil {
			return nil
		}
		tasks = []maintenanceTask{a.collectionRefresh()}
	} else {
		var err error
		tasks, err = a.maintenanceTasks(ctx)
		if err != nil {
			return err
		}
	}
	rows, err := a.maintenanceRows(ctx, tasks, now)
	if err != nil {
		return err
	}
	active := 0
	if open || req != nil {
		active = a.maintenanceStreams(ctx)
	}
	if open {
		*quietest = min(*quietest, active)
	}
	for i, task := range tasks {
		row := rows[i]
		manual := req != nil && req.id == task.id
		if req != nil && !manual && !queuedCheck {
			continue
		}
		if task.id == "database" && (databaseDeferred || databaseBusy) {
			continue
		}
		if task.id == "backup" && !manual && (a.backups.ScheduledDeferred(ctx) || a.upgradeSpaceDefersBackup(ctx, now)) {
			continue
		}
		if !manual && row.NextRun == nil {
			continue
		}
		if !manual && task.needsWindow() && row.LastRun == nil && !row.due.Before(now) {
			// Record when we first see the task due so skipped windows
			// accumulate even if playback spans a restart.
			if err := a.saveMaintenance(ctx, task.id, time.Time{}, now, "", nil); err != nil {
				return err
			}
		}
		if manual || task.due(now, row.due, cfg, active, *quietest) {
			return a.performMaintenance(ctx, now, task, row, req, active)
		}
	}
	return nil
}

func (a *App) performMaintenance(ctx context.Context, now time.Time, task maintenanceTask, row maintenanceRow, req *maintenanceRequest, active int) error {
	c := &a.maintenance
	c.mu.Lock()
	if c.request != req {
		c.mu.Unlock()
		return nil
	}
	if req != nil && req.id == task.id {
		c.request = nil
	} else {
		// Scheduled work can run while a queued database task waits.
		req = nil
	}
	c.running = task.id
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.running = ""
		c.mu.Unlock()
	}()

	// The accepted stream count is a ceiling. A new stream during an
	// automatic pass cancels the work at the next cancellation-aware step.
	override := req != nil && req.confirmed
	if req != nil && !override && active != 0 {
		return a.saveMaintenance(ctx, task.id, valueTime(row.LastRun), row.due, "Playback started before the task could run.", nil)
	}
	// Scheduled retention can be admitted in the last minute of the window.
	// Give an admitted run a bounded time to finish while guarding playback.
	finishRetention := req == nil && task.id == "retention"
	guardWindow := req == nil && task.needsWindow()
	cfg := a.cfg.Read().Updates
	if guardWindow && !updater.InMaintenanceWindow(time.Now(), cfg) {
		return nil
	}
	// Once overdue, a backup needs an uninterrupted chance to finish even
	// when it starts in a brief lull. The parent context still governs it.
	finishBackup := req == nil && task.id == "backup" && task.overdue(now, row.due, cfg)
	var work context.Context
	var cancel context.CancelFunc
	if finishRetention {
		work, cancel = context.WithTimeout(ctx, retentionLimit(time.Now(), cfg))
	} else {
		work, cancel = context.WithCancel(ctx)
	}
	defer cancel()
	if req == nil {
		work = store.BulkMaintenanceWrite(work)
	} else {
		work = context.WithValue(work, ownerAskedKey{}, true)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(250 * time.Millisecond)
		defer tick.Stop()
		for !override && !finishBackup && (req != nil || task.needsWindow()) {
			select {
			case <-work.Done():
				return
			case <-tick.C:
				if (guardWindow && !finishRetention && !updater.InMaintenanceWindow(time.Now(), a.cfg.Read().Updates)) || a.maintenanceStreams(work) > active {
					cancel()
					return
				}
			}
		}
	}()
	run := task.run
	if task.id == "catalogue" {
		run = func(ctx context.Context) error {
			if a.firstSyncRuns.Load() {
				return errNothingDue
			}
			return a.catalog.MaintainWithRetry(ctx, now.Add(maintenanceFailureDelay))
		}
	}
	var alerts *backupAlerts
	var retry time.Time
	if task.id == "backup" && req == nil {
		run = func(ctx context.Context) error {
			next, err := a.backups.RunScheduled(ctx, now, &c.backupAttempts)
			retry = next
			return err
		}
		alerts = &a.maintenance.backupAlerts
	}
	runErr := run(work)
	workErr := work.Err()
	cancel()
	<-done
	if errors.Is(runErr, errIntegrityBusy) {
		// A check can start between selecting the task and taking the scan.
		// Keep its manual request for the next pass, with no failure recorded.
		if req != nil && ctx.Err() == nil {
			c.mu.Lock()
			c.request = req
			c.mu.Unlock()
		}
		return nil
	}
	if errors.Is(runErr, errIntegrityDeferred) || errors.Is(runErr, backup.ErrScheduledDeferred) {
		return nil
	}
	if finishRetention && ctx.Err() == nil && errors.Is(workErr, context.DeadlineExceeded) {
		runErr = errors.Join(runErr, workErr)
	} else if workErr != nil {
		return nil
	}
	if alerts != nil {
		alerts.log = a.log.With("component", "backup")
		if a.notifications != nil {
			alerts.notify = func(err error) error { return a.notifications.BackupFailed(ctx, err) }
		}
		alerts.observe(runErr)
	}
	next := now.Add(task.interval)
	if task.interval == 24*time.Hour && task.id != "backup" && req == nil {
		// Anchor daily tasks to the next window, even if playback
		// delayed this run until late in the current one.
		if close := updater.MaintenanceWindowClose(now, a.cfg.Read().Updates); !close.IsZero() && close.Before(next) {
			next = close
		}
	}
	nothingDue := errors.Is(runErr, errNothingDue)
	if nothingDue {
		runErr = nil
	}
	failure := ""
	var providerFailure *ratings.ProviderError
	if runErr != nil {
		next = maxTime(now.Add(maintenanceFailureDelay), retry)
		if errors.As(runErr, &providerFailure) {
			next = maxTime(next, providerFailure.RetryAt)
		}
		failure = runErr.Error()
		a.log.Warn("maintenance task failed", "task", task.id, "err", runErr)
	} else if !nothingDue {
		a.log.Info("maintenance task finished", "task", task.id, "took", time.Since(now))
	}
	c.mu.Lock()
	if nothingDue && req == nil && row.Failure == "" && (row.LastRun != nil || !task.needsWindow()) {
		if c.quiet == nil {
			c.quiet = make(map[string]quietMaintenance)
		}
		c.quiet[task.id] = quietMaintenance{ran: now, next: next}
		c.mu.Unlock()
		return nil
	}
	delete(c.quiet, task.id)
	c.mu.Unlock()
	if err := a.saveMaintenance(ctx, task.id, now, next, failure, providerFailure); err != nil {
		return fmt.Errorf("record %s: %w", task.id, err)
	}
	return nil
}

func valueTime(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}
