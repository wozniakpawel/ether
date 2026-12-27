package catalog

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/schedule"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
	"github.com/google/uuid"
)

// SyncProgress describes a running or last-finished catalogue sync.
type SyncProgress struct {
	AttemptID      string    `json:"attemptId,omitempty"`
	Trigger        string    `json:"trigger,omitempty"`
	Result         string    `json:"result,omitempty"`
	LastProgressAt time.Time `json:"lastProgressAt,omitzero"`
	NextRetryAt    time.Time `json:"nextRetryAt,omitzero"`
	Diagnostic     string    `json:"diagnostic,omitempty"`
	alarmError     string

	Running          bool      `json:"running"`
	Phase            string    `json:"phase,omitempty"` // e.g. "movie/popularity", "tv/votes/1994"
	PagesDone        int       `json:"pagesDone"`
	TitlesSeen       int       `json:"titlesSeen"` // export rows, or discovery results when the export is unavailable
	ExportRows       int       `json:"exportRows"`
	DiscoverRows     int       `json:"discoverRows"`
	SummariesChecked int       `json:"summariesChecked"`
	TitlesInserted   int       `json:"titlesInserted"`
	TitlesPromoted   int       `json:"titlesPromoted"`
	TitlesUpdated    int       `json:"titlesUpdated"`
	TitlesUnchanged  int       `json:"titlesUnchanged"`
	TitlesAdded      int       `json:"titlesAdded"`
	StartedAt        time.Time `json:"startedAt,omitempty"`
	FinishedAt       time.Time `json:"finishedAt,omitempty"`
	LastError        string    `json:"lastError,omitempty"`
}

// Stats is the admin-UI snapshot of the mirror.
type Stats struct {
	TMDBRequests       map[string]uint64 `json:"tmdbRequests"`
	Trending           []TrendStatus     `json:"trending"`
	Movies             int               `json:"movies"`
	Shows              int               `json:"shows"`
	Seasons            int               `json:"seasons"`
	Episodes           int               `json:"episodes"`
	HomeReleaseChecked int               `json:"homeReleaseChecked"`
	HomeReleasePending int               `json:"homeReleasePending"`
	BrowsableMovies    int               `json:"browsableMovies"`
	BrowsableShows     int               `json:"browsableShows"`
	Collections        int               `json:"collections"`
	LastSync           time.Time         `json:"lastSync,omitempty"`
	Sync               SyncProgress      `json:"sync"`
	YearCorrection     MovieYearProgress `json:"yearCorrection"`
	TierMigration      TierMigration     `json:"tierMigration,omitzero"`
	// Tail is this node's long-tail search index.
	Tail TailStatus `json:"tail"`
}

func cloneStats(s Stats) Stats {
	if s.Trending != nil {
		tr := make([]TrendStatus, len(s.Trending))
		copy(tr, s.Trending)
		s.Trending = tr
	}
	return s
}

// Stats returns mirror counts, last sync time and current sync progress.
// The counts come from catalog_stats_tally, so they are exact on every
// call at a cost that does not grow with the library. The last snapshot
// answers when the database cannot (a busy or timed-out status call).
func (c *Catalog) Stats(ctx context.Context) (Stats, error) {
	s, yearPending, err := c.loadStats(ctx)
	if err != nil {
		c.cacheMu.RLock()
		fallback := c.statsCache
		c.cacheMu.RUnlock()
		if fallback.ready {
			return c.finishStats(ctx, cloneStats(fallback.stats), fallback.yearPending), nil
		}
		return s, err
	}
	c.cacheMu.Lock()
	c.statsCache = cachedStats{stats: cloneStats(s), yearPending: yearPending, ready: true}
	c.cacheMu.Unlock()
	return c.finishStats(ctx, s, yearPending), nil
}

func (c *Catalog) finishStats(ctx context.Context, s Stats, yearPending int) Stats {
	s.TMDBRequests = tmdb.RequestCounts()
	s.Sync = c.SyncProgress()
	s.Sync.LastError = s.Sync.alarmError
	if s.Sync.LastError == "" && !s.Sync.Running {
		s.Sync.LastError = c.getMeta(ctx, "sync_error")
	}
	s.YearCorrection = c.movieYearProgressFrom(yearPending)
	s.TierMigration = c.TierMigrationStatus(ctx)
	s.Tail = c.TailStatus()
	return s
}

func (c *Catalog) loadStats(ctx context.Context) (Stats, int, error) {
	var s Stats
	yearPending, err := c.tallyStats(ctx, &s)
	if err != nil {
		return s, 0, err
	}
	s.Trending = c.TrendStatus(ctx)
	if v := c.getMeta(ctx, "last_sync"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			s.LastSync = time.Unix(n, 0).UTC()
		}
	}
	return s, yearPending, nil
}

func (c *Catalog) setProgress(fn func(*SyncProgress)) {
	c.progressMu.Lock()
	prev := c.progress
	fn(&c.progress)
	if c.progress.Running && (c.progress.Phase != prev.Phase || c.progress.PagesDone != prev.PagesDone ||
		c.progress.TitlesSeen != prev.TitlesSeen || c.progress.TitlesAdded != prev.TitlesAdded) {
		c.progress.LastProgressAt = c.now()
	}
	cur := c.progress
	c.progressMu.Unlock()
	if cur.AttemptID != prev.AttemptID || cur.Running != prev.Running || cur.LastError != prev.LastError || cur.Phase != prev.Phase {
		c.notifyStatus(false)
	} else if cur != prev {
		c.notifyStatus(true)
	}
}

// SyncProgress returns the current sync progress snapshot.
func (c *Catalog) SyncProgress() SyncProgress {
	c.progressMu.RLock()
	defer c.progressMu.RUnlock()
	return c.progress
}

// Run performs an initial sync and then refreshes on RefreshInterval until ctx ends.
// Intended to be run in its own goroutine by the app wiring. With
// WithResumeSchedule the initial sync waits until the interval has passed
// since the last recorded sync.
func (c *Catalog) Run(ctx context.Context) {
	// Everything Run starts is bulk work: it yields TMDB's budget to
	// viewer-facing requests (tmdb.Background).
	ctx = tmdb.Background(store.WithBackgroundDB(ctx))
	workerCtx, stopWorkers := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer func() {
		stopWorkers()
		workers.Wait()
	}()
	c.startFeatureWorkers(workerCtx, &workers)
	workers.Go(func() { c.rankLoop(workerCtx) })
	full := schedule.New(c.now(), c.untilDue(ctx))
	// Preserve the existing resume behavior while the gate is off. If the
	// owner enables it during the wait, start background backfill promptly.
	for !(c.config().ReleaseMode == config.ModeDigital) && full.Remaining(c.now()) > 0 {
		if !schedule.Wait(ctx, c.now, min(schedule.MaxWait, full.Remaining(c.now()))) {
			return
		}
	}
	warm := schedule.New(c.now(), 6*time.Hour)
	recent := schedule.New(c.now(), 4*time.Hour)
	failures := 0
	seenDemand := c.tmdbDemand()
	for ctx.Err() == nil {
		// A library added for a type that had none brings the type back:
		// the next pass is now, and it catches the type up.
		d := c.tmdbDemand()
		if (d.Movies && !seenDemand.Movies) || (d.Shows && !seenDemand.Shows) {
			full = schedule.New(c.now(), 0)
			recent = schedule.New(c.now(), 0)
		}
		seenDemand = d
		if full.Remaining(c.now()) == 0 {
			delay := c.refreshInterval()
			err := c.syncWithRetry(ctx, func(err error) time.Time {
				switch {
				case ctx.Err() != nil:
					return time.Time{}
				case err == nil:
					failures = 0
				default:
					failures++
					delay = syncRetryDelay(failures)
					return c.now().Add(delay)
				}
				return time.Time{}
			})
			switch {
			case errors.Is(err, ErrSyncInProgress):
				delay = min(delay, time.Minute)
			case errors.Is(err, tmdb.ErrNoKey):
				delay = min(delay, 5*time.Minute)
			}
			full = schedule.New(c.now(), delay)
		}
		if ctx.Err() != nil {
			return
		}
		if recent.Remaining(c.now()) == 0 {
			if !c.syncing.Load() {
				c.syncNewReleases(ctx)
			}
			recent = schedule.New(c.now(), 4*time.Hour)
		}
		if ctx.Err() != nil {
			return
		}
		if warm.Remaining(c.now()) == 0 {
			if !c.syncing.Load() {
				if c.config().ReleaseMode == config.ModeDigital {
					_, _ = c.BackfillHomeReleases(ctx, 20)
				} else {
					_, _ = c.recheckCinemaMovies(ctx, 40)
				}
			}
			warm = schedule.New(c.now(), 6*time.Hour)
		}
		delay := min(schedule.MaxWait, full.Remaining(c.now()), warm.Remaining(c.now()), recent.Remaining(c.now()))
		if !schedule.Wait(ctx, c.now, delay) {
			return
		}
	}
}

// RunFeatureWorkers keeps incremental catalogue work and compatibility
// migrations on their own cadence. Full provider sweeps and popularity
// ranking are invoked by scheduled maintenance.
func (c *Catalog) RunFeatureWorkers(ctx context.Context) {
	ctx = tmdb.Background(store.WithBackgroundDB(ctx))
	var workers sync.WaitGroup
	c.startFeatureWorkers(ctx, &workers)
	workers.Go(func() { c.warmCollectionDetailsLoop(ctx) })
	workers.Wait()
}

func (c *Catalog) startFeatureWorkers(ctx context.Context, workers *sync.WaitGroup) {
	workers.Go(func() { c.refreshShowAddedLoop(ctx) })
	workers.Go(func() { c.foldLibraryTalliesLoop(ctx) })
	workers.Go(func() { c.correctMovieYears(ctx) })
	workers.Go(func() { c.fillLoop(ctx) })
	workers.Go(func() { c.titleTextBackfillLoop(ctx) })
	workers.Go(func() { c.titleTextRemovalLoop(ctx) })
	workers.Go(func() { c.runTierMigration(ctx) })
}

// MaintenanceInterval is the configured interval for a full catalogue sweep.
func (c *Catalog) MaintenanceInterval() time.Duration { return c.refreshInterval() }

// Maintain refreshes the bulk provider catalogue and its popularity ranking.
func (c *Catalog) Maintain(ctx context.Context) error {
	return c.MaintainWithRetry(ctx, time.Time{})
}

// MaintainWithRetry records the earliest retry allowed by the maintenance schedule.
func (c *Catalog) MaintainWithRetry(ctx context.Context, retryAt time.Time) error {
	ctx = tmdb.Background(store.WithBackgroundDB(ctx))
	var errs []error
	if err := c.syncWithRetry(ctx, func(err error) time.Time {
		if err != nil && ctx.Err() == nil {
			return retryAt
		}
		return time.Time{}
	}); err != nil && !errors.Is(err, tmdb.ErrNoKey) {
		errs = append(errs, err)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if c.config().ReleaseMode == config.ModeDigital {
		_, err := c.BackfillHomeReleases(ctx, 40)
		errs = append(errs, err)
	}
	if c.rankDue(ctx) {
		_, err := c.RebuildRank(ctx)
		if !errors.Is(err, store.ErrMoveTableRebuildDeferred) {
			errs = append(errs, err)
		}
	}
	return errors.Join(append(errs, c.buildDeferredKeywordFoldIndexes(ctx))...)
}

func (c *Catalog) refreshInterval() time.Duration {
	if d := c.config().RefreshInterval.D(); d > 0 {
		return d
	}
	return 24 * time.Hour
}

// untilDue is how long Run waits before its first sync: zero unless
// resuming the recorded schedule and the last sync is recent.
func (c *Catalog) untilDue(ctx context.Context) time.Duration {
	if c.getMeta(ctx, "sync_resume") != "" {
		return 0
	}
	if !c.resumeSchedule {
		return 0
	}
	n, err := strconv.ParseInt(c.getMeta(ctx, "last_sync"), 10, 64)
	if err != nil || n <= 0 {
		return 0 // never synced: sync now
	}
	return min(c.refreshInterval(), max(time.Unix(n, 0).Add(c.refreshInterval()).Sub(c.now().Round(0)), 0))
}

// filledLibrary is how many films and shows make a library that somebody uses.
// A new server can have some hundred from the charts before its first sync.
const filledLibrary = 1000

// BeginFirstSync reports whether this server needs its first sync at once, and
// notes on an empty library that it has begun. A library filled without that
// note is an old server's, where a sync just never finished: it waits for the
// maintenance window.
func (c *Catalog) BeginFirstSync(ctx context.Context) (bool, error) {
	var synced, begun, filled bool
	if err := c.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM catalog_meta WHERE k='last_sync'),
		EXISTS(SELECT 1 FROM catalog_meta WHERE k='first_sync_begun'),
		EXISTS(SELECT 1 FROM catalog_titles WHERE type IN ('movie','show') LIMIT 1 OFFSET ?)`, filledLibrary-1).Scan(&synced, &begun, &filled); err != nil {
		return false, err
	}
	if synced || filled && !begun {
		return false, nil
	}
	if begun {
		return true, nil
	}
	return true, c.setMeta(ctx, "first_sync_begun", strconv.FormatInt(c.now().Unix(), 10))
}

// Sync (re)builds the browsable set from TMDB discover. A second call while
// one is running returns ErrSyncInProgress; use SyncProgress to poll.
var ErrSyncInProgress = fmt.Errorf("catalog: sync already in progress")

func (c *Catalog) Sync(ctx context.Context) error {
	return c.syncWithRetry(ctx, nil)
}

func (c *Catalog) syncWithRetry(ctx context.Context, nextRetry func(error) time.Time) error {
	finish, err := c.reserveSync(ctx, "scheduled")
	if err != nil {
		return err
	}
	defer finish()
	return c.runSync(ctx, nextRetry)
}

// StartFullSync reserves the same job as scheduled and Flows syncs and
// starts a fresh pass under the server's lifetime context.
func (c *Catalog) StartFullSync(ctx, lifetime context.Context) error {
	if !c.beginBackground() {
		return sql.ErrConnDone
	}
	finish, err := c.reserveSync(ctx, "manual")
	if err != nil {
		c.background.Done()
		return err
	}
	go func() {
		defer c.background.Done()
		defer finish()
		if err := c.runSync(lifetime, nil); err != nil && lifetime.Err() == nil {
			c.log.Warn("catalog: owner sync failed", "err", err)
		}
	}()
	return nil
}

func (c *Catalog) reserveSync(ctx context.Context, trigger string) (func(), error) {
	if !c.TMDBConfigured() {
		return nil, tmdb.ErrNoKey
	}
	if !c.syncing.CompareAndSwap(false, true) {
		return nil, ErrSyncInProgress
	}
	unlock, acquired, err := store.TrySessionLock(ctx, c.db, "catalog-sync")
	if err != nil || !acquired {
		c.syncing.Store(false)
		if err != nil {
			return nil, err
		}
		return nil, ErrSyncInProgress
	}
	now := c.now()
	c.setProgress(func(p *SyncProgress) {
		*p = SyncProgress{AttemptID: uuid.NewString(), Trigger: trigger, Phase: "preparing",
			Running: true, StartedAt: now, LastProgressAt: now, alarmError: p.alarmError}
	})
	return func() {
		if unlock != nil {
			unlock()
		}
		c.syncing.Store(false)
		c.wakePlannerStats()
		c.notifyStatus(false)
	}, nil
}

func (c *Catalog) runSync(ctx context.Context, nextRetry func(error) time.Time) error {
	c.fill.batch.Lock()
	defer c.fill.batch.Unlock()
	ctx = untilWritten(tmdb.Background(store.WithBackgroundDB(ctx)))
	attempt := c.SyncProgress()
	if attempt.Trigger == "manual" {
		ctx = context.WithValue(ctx, manualSyncKey{}, true)
	}
	c.log.Info("catalog: sync started", "trigger", attempt.Trigger, "attempt", attempt.AttemptID)
	c.emitSyncAttempt(attempt)
	if attempt.alarmError == "" {
		alarm := c.getMeta(ctx, "sync_error")
		c.setProgress(func(p *SyncProgress) { p.alarmError = alarm })
	}
	// Every sync, manual ones too, continues the pass an earlier attempt
	// left unfinished from its last stored batch: a failed attempt keeps
	// what it read. A pass that finished cleared its resume point, so the
	// next sync starts a fresh one. Changed settings start one too (the
	// resume point's fingerprint).
	resumeCtx, err := c.resumeSync(ctx)
	if err == nil {
		err = c.syncLocked(resumeCtx, attempt.Trigger == "manual")
	}
	if err == nil {
		c.setProgress(func(p *SyncProgress) { p.Phase = "saving" })
		err = c.runWriteChunk(ctx, func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `DELETE FROM catalog_meta WHERE k IN ('sync_resume','sync_error')`); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO catalog_meta(k,v) VALUES('last_sync',?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, strconv.FormatInt(c.now().Unix(), 10))
			return err
		})
	}
	var retryAt time.Time
	if nextRetry != nil {
		retryAt = nextRetry(err)
	}
	// The first writer wait on a pass with an automatic retry does not
	// raise the health alarm. The attempt still records the failure.
	contended := store.IsDatabaseWriteContention(err)
	transient := contended && !retryAt.IsZero() && c.syncContend.Add(1) < 2
	if !contended || retryAt.IsZero() {
		c.syncContend.Store(0)
	}
	c.setProgress(func(p *SyncProgress) {
		p.Running = false
		p.FinishedAt = c.now()
		p.NextRetryAt = retryAt
		p.Result = "completed"
		if err == nil {
			p.alarmError = ""
			return
		}
		p.Result = "failed"
		p.LastError = err.Error()
		p.Diagnostic = syncDiagnostic(err)
		if errors.Is(err, context.Canceled) && ctx.Err() != nil {
			p.Result = "canceled"
		}
		if !transient {
			p.alarmError = p.LastError
		}
	})
	attempt = c.SyncProgress()
	c.emitSyncAttempt(attempt)
	if err == nil {
		c.log.Info("catalog: sync completed", "attempt", attempt.AttemptID,
			"trigger", attempt.Trigger, "pages_done", attempt.PagesDone,
			"titles_seen", attempt.TitlesSeen, "export_rows", attempt.ExportRows,
			"discover_rows", attempt.DiscoverRows, "summaries_checked", attempt.SummariesChecked, "titles_added", attempt.TitlesAdded,
			"duration_ms", attempt.durationMS())
	} else {
		if !transient {
			_ = c.setMeta(ctx, "sync_error", attempt.LastError)
		}
		if !errors.Is(err, tmdb.ErrNoKey) && !errors.Is(err, context.Canceled) {
			c.log.Warn("catalog: sync failed", "attempt", attempt.AttemptID,
				"trigger", attempt.Trigger, "transient", transient, "phase", attempt.Phase,
				"pages_done", attempt.PagesDone, "titles_seen", attempt.TitlesSeen, "export_rows", attempt.ExportRows,
				"discover_rows", attempt.DiscoverRows, "summaries_checked", attempt.SummariesChecked,
				"titles_added", attempt.TitlesAdded, "duration_ms", attempt.durationMS(),
				"outcome", attempt.Diagnostic, "next_retry_at", attempt.NextRetryAt)
		}
	}
	return err
}

func (p SyncProgress) durationMS() int64 {
	return max(0, p.FinishedAt.Sub(p.StartedAt).Milliseconds())
}

func (c *Catalog) emitSyncAttempt(p SyncProgress) {
	if c.onSyncEvent == nil || p.Result == "canceled" || p.Diagnostic == "notConfigured" {
		return
	}
	phase := p.Result
	if p.Running {
		phase = "started"
	}
	c.onSyncEvent(SyncEvent{
		Phase: phase, Trigger: p.Trigger, Added: p.TitlesAdded,
		DurationMS: p.durationMS(), Error: p.LastError, AttemptID: p.AttemptID,
	})
}

func syncDiagnostic(err error) string {
	var upstream *tmdb.HTTPError
	switch {
	case store.IsDatabaseWriteContention(err):
		return "databaseBusy"
	case errors.Is(err, tmdb.ErrNoKey):
		return "notConfigured"
	case logredact.ErrorKind(err) == "timeout":
		return "timeout"
	case errors.As(err, &upstream):
		return "tmdbResponse"
	default:
		return "other"
	}
}

// clearSyncError forgets the previous attempt's error once this sync has
// stored a page: a retry that makes progress is no longer failing. The
// error comes back if this attempt fails too.
func (c *Catalog) clearSyncError(ctx context.Context) {
	cleared := false
	c.setProgress(func(p *SyncProgress) {
		if p.Running && p.alarmError != "" {
			p.alarmError, cleared = "", true
		}
	})
	if cleared {
		if _, err := store.WorkDB(ctx, c.db).ExecContext(ctx, `DELETE FROM catalog_meta WHERE k='sync_error'`); err != nil {
			c.log.Warn("catalog: clear sync error", "err", err)
		}
	}
}

// syncLocked is one sync pass, per type:
//
//  1. the export pass (sync_export.go): today's TMDB id list, popularity
//     for stored titles, and the backlog of titles to fetch;
//  2. under a vote bar, the /discover vote walk: the export has no vote
//     counts, so titles admitted by votes alone come from there;
//  3. a backlog of bulkFillGap or more (a first sync, a lowered bar) is
//     read by the /discover popularity walk first, 20 titles a request;
//  4. the rest of the backlog is fetched by id, most popular first: up to
//     syncFillBudget here, the remainder by fillLoop.
//
// Without an export the sync walks /discover alone, as it did before the
// exports: the popularity walk and, under a vote bar, the vote walk. That
// path cannot see undated titles.
//
// Then /changes refreshes stored titles TMDB edited, stored titles whose
// release date has passed are promoted, and the live release feeds run.
func (c *Catalog) syncLocked(ctx context.Context, full bool) error {
	if k, ok := c.tmdb().(interface{ HasKey() bool }); ok && !k.HasKey() {
		return tmdb.ErrNoKey // before any download: a fresh install waits for setup
	}
	cfg := c.config()
	demand := c.tmdbDemand()
	var fillErr error
	for _, tv := range []bool{false, true} {
		if !demand.of(tv) {
			// No library draws on this type: drop its queued fill; a
			// library added later brings the type back with a fresh pass.
			c.fill.set(tv, nil, false)
			continue
		}
		typ := "movie"
		if tv {
			typ = "tv"
		}
		c.setProgress(func(p *SyncProgress) { p.Phase = typ + "/export" })
		pass, err := c.runExportPass(ctx, tv)
		if errors.Is(err, errNoExport) {
			if err := c.walkFallback(ctx, tv); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		c.fill.resetMisses(tv, pass.day, full)
		stored := map[int64]bool{}
		note := func(t core.Title) { stored[t.IDs.TMDB] = true }
		voteKey := "vote_walk_" + typ
		// Exports omit votes. Reconcile vote-only admissions periodically and
		// immediately after a threshold or language change or an owner sync.
		voteSignature := fmt.Sprintf("%d/%t/%s/%s", cfg.MinVotes, cfg.IncludeAdult, cfg.Language, cfg.Region)
		prior, date, _ := strings.Cut(c.getMeta(ctx, voteKey), "|")
		lastVoteWalk, _ := time.Parse(time.RFC3339, date)
		if cfg.MinVotes > 0 && (full || prior != voteSignature || c.now().Sub(lastVoteWalk) >= 7*24*time.Hour) {
			w := newSyncWriter(c)
			w.onStored = note
			spec := c.voteWalk(tv)
			spec.hasExport = true
			if err := c.walkDiscover(ctx, spec, w); err != nil {
				return err
			}
			if err := c.setMeta(ctx, voteKey, voteSignature+"|"+c.now().UTC().Format(time.RFC3339)); err != nil {
				return err
			}
		}
		backlog := dropStored(pass.backlog, stored)
		if len(backlog) >= bulkFillGap {
			w := newSyncWriter(c)
			w.onStored = note
			spec := c.popularityWalk(tv)
			spec.hasExport = true
			if err := c.walkDiscover(ctx, spec, w); err != nil {
				return err
			}
			backlog = dropStored(backlog, stored)
		}
		now := backlog[:min(len(backlog), syncFillBudget)]
		c.setProgress(func(p *SyncProgress) { p.Phase = typ + "/fill" })
		if len(now) > 0 {
			c.log.Info("catalog: fill backlog", "type", typ, "batch", len(now), "remaining", len(backlog)-len(now))
		}
		result, err := c.fillByID(ctx, tv, now, false, true)
		pending := retryableIDs(result, now, fillID)
		c.fill.set(tv, append(pending, backlog[len(now):]...), len(pending) > 0)
		if err != nil {
			return errors.Join(fillErr, err)
		}
		if len(pending) > 0 {
			fillErr = errors.Join(fillErr, fmt.Errorf("Some titles could not be checked. The server will try again. (%d %s)", len(pending), typ))
		}
	}
	if err := c.syncChanges(ctx); err != nil {
		return errors.Join(fillErr, err)
	}
	promoted, err := c.promoteReleased(ctx)
	c.setProgress(func(p *SyncProgress) { p.TitlesPromoted += promoted })
	if err != nil {
		return errors.Join(fillErr, err)
	}
	c.syncNewReleases(ctx)
	// Promotion is part of sync. An owner save can queue the separate
	// re-tier when stricter limits should be applied to stored titles.
	return fillErr
}

// dropStored removes the ids a walk stored from a fill backlog.
func dropStored(backlog []uint64, stored map[int64]bool) []uint64 {
	if len(stored) == 0 {
		return backlog
	}
	out := backlog[:0:0]
	for _, v := range backlog {
		if !stored[fillID(v)] {
			out = append(out, v)
		}
	}
	return out
}

// The walks ask for softcore titles also with the switch off: that is how a
// stored title gets its mark, and it is hidden from the answer.

// popularityWalk reads titles by popularity; under a popularity bar each
// slice stops at the first title under both bars.
func (c *Catalog) popularityWalk(tv bool) walkSpec {
	cfg := c.config()
	return walkSpec{tv: tv, pass: "popularity", stopBelow: cfg.MinPopularity > 0,
		params: tmdb.DiscoverParams{SortBy: "popularity.desc", IncludeSoftcore: true}}
}

// voteWalk reads every title at or above the vote bar.
func (c *Catalog) voteWalk(tv bool) walkSpec {
	cfg := c.config()
	return walkSpec{tv: tv, pass: "votes",
		params: tmdb.DiscoverParams{SortBy: "vote_count.desc", VoteCountGTE: cfg.MinVotes, IncludeSoftcore: true}}
}

// walkFallback is the sync without an export: /discover alone. A
// votes-only bar needs no popularity walk.
func (c *Catalog) walkFallback(ctx context.Context, tv bool) error {
	cfg := c.config()
	if cfg.MinPopularity > 0 || cfg.MinVotes <= 0 {
		if err := c.walkDiscover(ctx, c.popularityWalk(tv), newSyncWriter(c)); err != nil {
			return err
		}
	}
	if cfg.MinVotes > 0 {
		return c.walkDiscover(ctx, c.voteWalk(tv), newSyncWriter(c))
	}
	return nil
}

// syncWriteBatch is the most synced titles one transaction stores. On the
// lab catalogue: 20 a transaction wrote 20 WAL pages a title, 100 wrote 15,
// 500 wrote 6.7.
const syncWriteBatch = 250

// syncWriteHold is the write-lock hold a sync transaction aims for: every
// other writer (playback progress, receipts) waits behind it. On a large
// catalogue on a spinning disk a title's index pages are mostly not cached
// and each costs a seek, so the batch shrinks until one transaction takes
// about this long, and grows back when the disk keeps up.
const syncWriteHold = 150 * time.Millisecond

// nextBatch sizes the next write batch so one transaction holds the write
// lock about syncWriteHold, between 1 and most. It shrinks at once (a long
// hold stalls every queued writer) and grows by half at most.
func nextBatch(limit, stored int, took time.Duration, most int) int {
	if stored <= 0 {
		return limit
	}
	perTitle := took / time.Duration(stored)
	if perTitle <= 0 {
		return most
	}
	want := max(int(syncWriteHold/perTitle), 1)
	want = min(want, limit+limit/2+1, most)
	return want
}

// newReleaseWindow is how long a title counts as a new release.
const newReleaseWindow = 45 * 24 * time.Hour

// qualifiesNewRelease admits a recently released title (last 45 days) that
// already has real viewer traction even if its cumulative vote count is still
// building toward the long-term MinVotes bar.
func (c *Catalog) qualifiesNewRelease(t core.Title) bool {
	if c.meetsThreshold(t) {
		return true
	}
	now := c.now()
	if (t.Type != core.TypeMovie && t.Type != core.TypeShow) || t.Adult || !t.IsReleased(now) {
		return false
	}
	if now.Sub(t.Released) > newReleaseWindow {
		return false
	}
	cfg := c.config()
	minPop := math.Max(2.5, cfg.MinPopularity*0.6)
	minVotes := max(10, cfg.MinVotes/5)
	return t.Popularity >= minPop && t.VoteCount >= minVotes
}

// syncNewReleases pulls TMDB's live release feeds (now_playing, airing_today,
// on_the_air, trending_day, trending_week) so brand-new theatrical, streaming
// and broadcast releases enter the browsable mirror without waiting for
// long-term vote counts to accumulate. Errors on optional endpoints are
// ignored so minimal test fixtures are unaffected.
func (c *Catalog) syncNewReleases(ctx context.Context) {
	if !c.TMDBConfigured() || ctx.Err() != nil {
		if ctx.Err() == nil && debuggate.Enabled(ctx, c.log) {
			c.log.DebugContext(ctx, "catalog: new releases sync skipped", "reason", "tmdb_not_configured")
		}
		return
	}
	demand := c.tmdbDemand()
	if !demand.any() {
		return
	}
	start := debuggate.Start(ctx, c.log)
	if !start.IsZero() {
		c.log.DebugContext(ctx, "catalog: new releases sync started")
	}
	var batch []core.Title
	seen := map[core.RatingKey]bool{}
	collect := func(ts []core.Title) {
		for _, t := range ts {
			if t.Key == 0 || seen[t.Key] || !c.qualifiesNewRelease(t) {
				continue
			}
			seen[t.Key] = true
			batch = append(batch, t)
		}
	}
	if demand.Movies {
		for _, list := range []string{"now_playing", "trending_day", "trending_week"} {
			if items, err := c.fetchList(ctx, list, core.TypeMovie, 40); err == nil {
				collect(items)
			}
		}
	}
	if demand.Shows {
		for _, list := range []string{"airing_today", "on_the_air", "trending_day", "trending_week"} {
			if items, err := c.fetchList(ctx, list, core.TypeShow, 40); err == nil {
				collect(items)
			}
		}
	}
	if len(batch) > 0 {
		_ = c.upsertMany(ctx, batch, upsertOpts{browsable: true})
	}
	if !start.IsZero() {
		c.log.DebugContext(ctx, "catalog: new releases sync finished", "added", len(batch), "took", time.Since(start))
	}
}

// WarmDetails enriches up to limit browsable titles whose detailed metadata
// (credits, crew, keywords, studios, runtime, content rating, seasons and
// crowd recommendations) has not been fetched yet, plus returning series
// whose detail TTL has expired. Collection-backed libraries get a share of
// the batch before the regular queues for new releases and popular titles.
// Settled titles are marked detail=1 and never re-queried.
func (c *Catalog) WarmDetails(ctx context.Context, limit int) (int, error) {
	if !c.TMDBConfigured() || limit <= 0 {
		return 0, nil
	}
	demand := c.tmdbDemand()
	start := debuggate.Start(ctx, c.log)
	now := c.now()
	collectionLimit := limit
	if demand.any() {
		collectionLimit = max(1, limit/2)
	}
	keys, err := c.collectionDetailKeys(ctx, now.Unix(), 0, collectionLimit)
	if err != nil {
		return 0, err
	}
	if !demand.any() {
		return c.warmKeys(ctx, keys, nil)
	}
	recentCutoff := now.Add(-120 * 24 * time.Hour).Unix()
	staleCutoff := now.Add(-c.staleAfter).Unix()
	// Bounded reads, in priority order: undetailed recent releases (the
	// last 120 days of the release index), undetailed titles by popularity
	// (an index in that order, ties by key), then stale returning series
	// (catalog_titles_warm_stale holds returning series by detail time, so
	// only the stale ones are read). One query ordering all three read
	// every browsable title on every pass: 1.3M rows every 90 seconds on a
	// full mirror.
	//
	// Only types with a TMDB library are read, each from its own partial
	// queue.
	var typeTerm string
	switch {
	case demand.Movies && demand.Shows:
		typeTerm = `type IN ('movie','show')`
	case demand.Movies:
		typeTerm = `type='movie'`
	default:
		typeTerm = `type='show'`
	}
	eligible := ` browsable=1 AND adult=0 AND ` + typeTerm + ` AND release_known=1 AND released_ts<=?`
	seen := map[core.RatingKey]bool{}
	for _, key := range keys {
		seen[key] = true
	}
	queries := []warmQuery{
		{`SELECT key FROM catalog_titles WHERE detail=0 AND` + eligible + ` AND released_ts>=?
			ORDER BY popularity DESC, vote_count DESC, key ASC LIMIT ?`, []any{now.Unix(), recentCutoff}},
		c.warmQueue(demand, eligible, now, limit),
	}
	if demand.Shows {
		queries = append(queries, warmQuery{`SELECT key FROM catalog_titles` + c.indexedBy("catalog_titles_warm_stale") + ` WHERE type='show' AND status='Returning Series' AND detail=1 AND detail_at>0 AND detail_at<? AND` + eligible + `
			ORDER BY popularity DESC, vote_count DESC, key ASC LIMIT ?`, []any{staleCutoff, now.Unix()}})
	}
	for _, q := range queries {
		if len(keys) >= limit {
			break
		}
		// The full limit each time: the recent releases come round again
		// in the popularity read.
		rows, err := store.WorkDB(ctx, c.db).QueryContext(ctx, q.sql, append(q.args, limit)...)
		if err != nil {
			return 0, err
		}
		for rows.Next() {
			var k int64
			if err := rows.Scan(&k); err != nil {
				rows.Close()
				return 0, err
			}
			if key := core.RatingKey(k); !seen[key] && len(keys) < limit {
				seen[key] = true
				keys = append(keys, key)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return 0, err
		}
	}
	warmed, err := c.warmKeys(ctx, keys, nil)
	if !start.IsZero() {
		c.log.DebugContext(ctx, "catalog: warm details batch", "candidates", len(keys), "warmed", warmed, "took", time.Since(start), "outcome", logredact.ErrorKind(err))
	}
	return warmed, err
}

// collectionDetailBatch bounds one pass of warmCollectionDetailsLoop. While
// passes come back full, the next one follows after collectionDetailBacklog
// instead of the hourly wait.
const (
	collectionDetailBatch   = 25
	collectionDetailBacklog = 2 * time.Minute
)

// The app runs feature workers independently of the full catalogue scheduler.
func (c *Catalog) warmCollectionDetailsLoop(ctx context.Context) {
	c.collectionDetailsLoop(ctx, c.collectionDetailPass)
}

// Each title is written with the dates of its series and of every collection it
// is in. In the first minutes after a start everybody opens Home, so the first
// round comes no sooner than a second one would.
func (c *Catalog) collectionDetailsLoop(ctx context.Context, pass func(context.Context, core.RatingKey) (core.RatingKey, time.Duration)) {
	if !sleepCtx(ctx, collectionDetailBacklog) {
		return
	}
	var after core.RatingKey
	for ctx.Err() == nil {
		var wait time.Duration
		after, wait = pass(ctx, after)
		if !sleepCtx(ctx, wait) {
			return
		}
	}
}

func (c *Catalog) collectionDetailPass(ctx context.Context, after core.RatingKey) (core.RatingKey, time.Duration) {
	// Keep the cursor while the upgrade owns the background work budget.
	if store.UpgradeProgress(ctx, c.db).Pending() {
		return after, collectionDetailBacklog
	}
	if !c.TMDBConfigured() {
		return after, time.Hour
	}
	// A series of a list stays hidden until its details are here, and a new
	// server's first sync runs just when the first round comes.
	if c.syncing.Load() {
		return after, collectionDetailBacklog
	}
	next, err := c.warmCollectionDetails(ctx, after)
	if err == nil && next != 0 {
		return next, collectionDetailBacklog
	}
	if err != nil && ctx.Err() == nil {
		c.log.Warn("catalog: warm collection details", "err", err)
	}
	return next, time.Hour
}

// warmCollectionDetails fetches details for one batch of collection members
// after the given key. It returns the key to resume from, or 0 when the
// batch reached the end of the list.
func (c *Catalog) warmCollectionDetails(ctx context.Context, after core.RatingKey) (core.RatingKey, error) {
	pause := c.newClientPause()
	if !pause.wait(ctx) {
		return after, ctx.Err()
	}
	keys, err := c.collectionDetailKeys(ctx, c.now().Unix(), after, collectionDetailBatch)
	if err != nil {
		return after, err
	}
	if len(keys) == 0 {
		return 0, nil
	}
	// Move past titles whose details could not be fetched, and retry them
	// on the next pass through the collections.
	var next core.RatingKey
	if len(keys) == collectionDetailBatch {
		next = keys[len(keys)-1]
	}
	warmed, err := c.warmKeys(ctx, keys, pause)
	c.log.Info("catalog: warm collection details", "candidates", len(keys), "warmed", warmed, "more", next != 0)
	return next, err
}

// Collection libraries can publish released summaries from hand-picked lists
// even when no full TMDB library is enabled. Fetch the facts that restricted
// viewers need for catalogue and rating checks through the same detail writer.
//
// Series in any built collection are included too. List sources store bare
// summaries, and the aired-series gate lists a series only once its details
// (last air date, seasons) show it has aired, so without them a collection
// row hides series that aired long ago.
func (c *Catalog) collectionDetailKeys(ctx context.Context, now int64, after core.RatingKey, limit int) ([]core.RatingKey, error) {
	tables, err := existingTables(ctx, c.db, store.DialectOf(c.db))
	if err != nil || !tables["collections_members"] {
		return nil, err
	}
	var sources []string
	if tables["libraries"] {
		sources = append(sources, `EXISTS (SELECT 1 FROM libraries l WHERE l.collection_id=cm.spec_id
			AND l.source='collection' AND l.hidden=0 AND l.deleted=0 AND l.media_type=t.type)`)
	}
	if tables["collections_specs"] {
		sources = append(sources, `(t.type='show' AND EXISTS (SELECT 1 FROM collections_specs s
			WHERE s.id=cm.spec_id AND s.last_built_at>0))`)
	}
	if len(sources) == 0 {
		return nil, nil
	}
	rows, err := store.WorkDB(ctx, c.db).QueryContext(ctx, `SELECT DISTINCT t.key
		FROM collections_members cm JOIN catalog_titles t ON t.key=cm.key
		WHERE cm.shared=1 AND (`+strings.Join(sources, " OR ")+`)
		AND t.browsable=1 AND t.detail=0 AND t.adult=0 AND t.tmdb_id>0 AND t.manual_type=''
		AND t.release_known=1 AND t.released_ts<=? AND t.key>?
		ORDER BY t.key LIMIT ?`, now, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []core.RatingKey
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}

// warmQuery is one read of WarmDetails; its limit is the last argument, which
// the caller adds.
type warmQuery struct {
	sql  string
	args []any
}

// warmQueue is the undetailed-by-popularity read of WarmDetails: the first
// limit titles of each wanted type's partial queue, merged. Each read repeats
// its queue's WHERE terms literally so SQLite (and PostgreSQL) can use it.
func (c *Catalog) warmQueue(demand TMDBDemand, eligible string, now time.Time, limit int) warmQuery {
	const order = ` ORDER BY popularity DESC, vote_count DESC, key ASC LIMIT ?`
	var parts []string
	var args []any
	add := func(kind, index string) {
		parts = append(parts, `SELECT * FROM (SELECT key,popularity,vote_count FROM catalog_titles`+c.indexedBy(index)+
			` WHERE detail=0 AND type='`+kind+`' AND`+eligible+order+`) AS `+kind+`s`)
		args = append(args, now.Unix(), limit)
	}
	if demand.Movies {
		add("movie", "catalog_titles_warm_queue_movie")
	}
	if demand.Shows {
		add("show", "catalog_titles_warm_queue_show")
	}
	return warmQuery{`SELECT key FROM (` + strings.Join(parts, " UNION ALL ") + `) AS queue` + order, args}
}

// warmDetailsWorkers is how many detail fetches WarmDetails keeps in flight.
// One at a time, a fill ran at TMDB's round-trip time (5-10 titles a
// second) instead of its rate limit (40 requests a second). Concurrent
// writes group-commit (detail_writer.go).
const warmDetailsWorkers = 8

// warmOnlyKey marks a Get whose caller only wants the details stored:
// WarmDetails never reads the result, so the title is not reloaded and
// hydrated after its fetch (a dozen statements a title).
type warmOnlyKey struct{}

func warmOnly(ctx context.Context) bool { return ctx.Value(warmOnlyKey{}) != nil }

// warmKeys asks pause before each title, when there is one.
func (c *Catalog) warmKeys(ctx context.Context, keys []core.RatingKey, pause *clientPause) (int, error) {
	ctx = context.WithValue(ctx, warmOnlyKey{}, true)
	var warmed atomic.Int64
	next := make(chan core.RatingKey)
	var wg sync.WaitGroup
	for range min(warmDetailsWorkers, len(keys)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for k := range next {
				// Eight workers reading and writing at once leave the
				// checkpointer no moment without a reader: the WAL reached
				// 2-2.5 GB in syncbench's detail phases. Each fetch first
				// waits for the WAL to drain, as the sync's bulk writes do.
				if err := store.WaitWALBudget(ctx, c.db); err != nil {
					c.log.Warn("catalog: detail warm paused", "err", err)
					for range next { // drain: this round ends
					}
					return
				}
				// Here nobody can have joined the title yet: behind its own write
				// there may be a person who has opened it.
				if _, err := payForWrites(ctx, c.db); err != nil {
					continue
				}
				if _, err := c.Get(ctx, k); err == nil {
					warmed.Add(1)
				}
			}
		}()
	}
feed:
	for _, k := range keys {
		if !pause.wait(ctx) {
			break
		}
		select {
		case next <- k:
		case <-ctx.Done():
			break feed
		}
	}
	close(next)
	wg.Wait()
	return int(warmed.Load()), ctx.Err()
}

type personCreditsTMDB interface {
	PersonCombinedCredits(ctx context.Context, id int64) (*tmdb.PersonCombinedCredits, error)
}

// ensurePersonCredits hydrates a person's filmography from TMDB's
// /person/{id}/combined_credits on first browse when the local mirror holds
// only a few detail-enriched titles for them. The read never waits for it:
// detail pages browse three people each, and a synchronous fetch put up to
// three TMDB round trips and their catalogue writes on every cold detail
// and post-play request. The browse serves the credits already stored, and
// the next read has the rest.
func (c *Catalog) ensurePersonCredits(ctx context.Context, personID int64) {
	client := c.tmdb()
	if personID <= 0 || !c.TMDBConfigured() {
		return
	}
	pc, ok := client.(personCreditsTMDB)
	if !ok {
		return
	}
	c.personMu.Lock()
	if at, seen := c.personHydrated[personID]; seen && c.now().Sub(at) < 24*time.Hour {
		c.personMu.Unlock()
		return
	}
	c.personMu.Unlock()
	_ = c.hydrate(ctx, "person:"+strconv.FormatInt(personID, 10), 0, func(ctx context.Context) error {
		c.hydratePersonCredits(ctx, client, pc, personID)
		return nil
	})
}

func (c *Catalog) hydratePersonCredits(ctx context.Context, client TMDB, pc personCreditsTMDB, personID int64) {
	now := c.now()
	// Stamp only after a successful hydration: stamping before the
	// work would suppress retries for 24h when the credit insert
	// transaction below fails and rolls back.
	stampHydrated := func() {
		c.personMu.Lock()
		if len(c.personHydrated) >= 2048 {
			c.personHydrated = map[int64]time.Time{}
		}
		c.personHydrated[personID] = now
		c.personMu.Unlock()
	}

	var have int
	if err := store.WorkDB(ctx, c.db).QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT DISTINCT key FROM catalog_credits WHERE person_tmdb=? LIMIT 8) AS credited_titles`, personID).Scan(&have); err == nil && have >= 8 {
		stampHydrated()
		return
	}
	bctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	credits, err := pc.PersonCombinedCredits(bctx, personID)
	if err != nil || credits == nil {
		return
	}
	var personName, personThumb, personIMDB string
	_ = store.WorkDB(ctx, c.db).QueryRowContext(ctx, `SELECT name, thumb FROM catalog_credits WHERE person_tmdb=? AND name<>'' LIMIT 1`, personID).Scan(&personName, &personThumb)
	if personName == "" {
		if pd, ok := client.(personDetailsSource); ok {
			if p, err := pd.PersonDetails(bctx, personID); err == nil && p != nil {
				c.savePersonMetadata(ctx, personID, p)
				personName, personThumb = p.Name, p.ProfilePath
				if p.ID == personID && validPersonIMDB(p.IMDBID) {
					personIMDB = p.IMDBID
				}
			}
		}
	}
	if err := c.storePersonCredits(ctx, personID, personName, personThumb, personIMDB, credits); err != nil {
		c.log.Warn("catalog: store person credits", "person", personID, "err", err)
		return
	}
	stampHydrated()
}

func (c *Catalog) storePersonCredits(ctx context.Context, personID int64, personName, personThumb, personIMDB string, credits *tmdb.PersonCombinedCredits) error {
	now := c.now()
	type creditLink struct {
		key  core.RatingKey
		role string
		kind string
		ord  int
	}
	var summaries []core.Title
	seenTitle := map[core.RatingKey]bool{}
	var links []creditLink
	addWork := func(w tmdb.PersonCredit, kind, role string, ord int) {
		var t core.Title
		switch w.MediaType {
		case "movie":
			t = c.movieToTitle(ctx, w.AsMovie())
		case "tv":
			t = c.tvToTitle(ctx, w.AsTV())
		default:
			return
		}
		if t.Key == 0 || t.Adult || !t.IsReleased(now) || !c.meetsThreshold(t) {
			return
		}
		if !seenTitle[t.Key] {
			seenTitle[t.Key] = true
			summaries = append(summaries, t)
		}
		links = append(links, creditLink{key: t.Key, role: role, kind: kind, ord: ord})
	}
	for i, w := range credits.Cast {
		addWork(w, "cast", w.Character, i)
	}
	for i, w := range credits.Crew {
		job := strings.ToLower(strings.TrimSpace(w.Job))
		switch job {
		case "director":
			addWork(w, "director", w.Job, i)
		case "writer", "screenplay", "author", "novel", "story", "teleplay":
			addWork(w, "writer", w.Job, i)
		case "director of photography", "cinematography":
			addWork(w, "crew", "Cinematographer", i)
		case "original music composer", "music", "composer":
			addWork(w, "crew", "Composer", i)
		case "creator", "series composition", "showrunner":
			addWork(w, "crew", "Creator", i)
		case "producer":
			addWork(w, "crew", "Producer", i)
		}
	}
	if len(summaries) > 0 {
		if err := c.upsertMany(ctx, summaries, upsertOpts{browsable: true}); err != nil {
			return err
		}
	}
	if len(links) == 0 && personIMDB == "" {
		return nil
	}
	// On PostgreSQL each credit locks the row of its title. Every writer takes those in
	// the order of their keys, or two of them can wait for each other.
	slices.SortStableFunc(links, func(a, b creditLink) int { return cmp.Compare(a.key, b.key) })
	err := c.retryCatalogWrite(ctx, func(ctx context.Context) error {
		tx, err := store.WorkDB(ctx, c.db).BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if personIMDB != "" {
			if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_people(person_tmdb,imdb) VALUES(?,?) ON CONFLICT(person_tmdb) DO UPDATE SET imdb=excluded.imdb`, personID, personIMDB); err != nil {
				return err
			}
		}
		for part := range store.Chunks(links, 100) {
			args := make([]any, 0, 7*len(part))
			for _, l := range part {
				args = append(args, int64(l.key), personID, personName, l.role, l.kind, l.ord, personThumb)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_credits(key,person_tmdb,name,role,kind,ord,thumb) VALUES `+valueRows(len(part), 7)+` ON CONFLICT DO NOTHING`, args...); err != nil {
				return err
			}
		}
		return tx.Commit()
	})
	if err != nil {
		return err
	}
	c.writeGen.Add(1)
	return nil
}

func validPersonIMDB(id string) bool {
	if len(id) < 9 || len(id) > 14 || !strings.HasPrefix(id, "nm") {
		return false
	}
	nonzero := false
	for _, c := range id[2:] {
		if c < '0' || c > '9' {
			return false
		}
		nonzero = nonzero || c != '0'
	}
	return nonzero
}
