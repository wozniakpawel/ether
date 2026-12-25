package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Online work is writing whose size follows the data: a derived-table
// backfill, an upgrade of existing rows, the retirement of an old table.
// None of it may run before the server is listening, and none of it may hold
// the writer for longer than one bounded chunk.
//
// A unit of work is an OnlineStep. Each call does one bounded chunk inside a
// transaction and reports whether anything is left. The work keeps its own
// progress in the database, committed with the chunk, so a step can resume
// after a restart and can run on any node that shares the database.
//
//   - SubmitOnlineWork queues work. It never runs it and never blocks, so it
//     is safe in a request, under a lock and before the server listens.
//   - RegisterOnlineSource names an owner of durable progress. The serving
//     loop asks each source to submit its unfinished work when it starts.
//   - ServeOnlineWork runs what is queued, one step per background-writer
//     transaction and within the WAL budget (RunChunkTx). The server calls
//     it once it is listening.
//   - DrainOnlineWork runs or waits for everything queued. Tests and offline
//     tools use it; a server never does.
type OnlineStep func(ctx context.Context, tx *sql.Tx) (done bool, err error)

// onlineUnit is one turn of a unit of online work. Most units are an
// OnlineStep, one background-writer transaction per turn (runOnlineStep).
// An index build reads its table first, holding nothing, and then takes one
// writer turn of its own (buildIndexTurn), still through runOnlineStep.
type onlineUnit func(ctx context.Context, db *sql.DB) (done bool, err error)

// OnlineSource submits the work its durable progress shows as unfinished.
// It may read a bounded number of rows and must not write.
type OnlineSource func(ctx context.Context, db *sql.DB) error

// A failed step is retried after a delay that doubles up to this cap. Work
// is never dropped: its progress is durable and only a step can finish it.
const onlineRetryCap = time.Minute

// onlineRetryDelay is how long work waits for its next attempt after that
// many failures in a row: a second, then twice as long each time, up to
// onlineRetryCap.
func onlineRetryDelay(failures int) time.Duration {
	if failures < 7 {
		return time.Second << (max(failures, 1) - 1)
	}
	return onlineRetryCap
}

type onlineWork struct {
	mu     sync.Mutex
	order  []string
	steps  map[string]onlineUnit
	failed map[string]int
	// failure is what the last attempt of a unit failed with. It is cleared
	// by the first attempt that succeeds.
	failure map[string]error
	retryAt map[string]time.Time
	running string
	again   bool
	serving bool
	// progress is when a turn last succeeded, or when the queue was made:
	// how long the queue has gone without one says whether it is stuck.
	progress time.Time
	// home names units a home page leaves out while they run.
	home map[string]bool
	// early is set while an unfinished upgrade rests (RestOnlineUpgrade): the
	// only units of it that run. rested is closed when the rest ends.
	early   map[string]bool
	rested  chan struct{}
	wake    chan struct{}
	changed chan struct{}
}

var (
	onlineWorks     sync.Map // *sql.DB -> *onlineWork
	onlineSourcesMu sync.Mutex
	onlineSources   []namedOnlineSource
)

type namedOnlineSource struct {
	name   string
	resume OnlineSource
}

func onlineWorkOf(db *sql.DB) *onlineWork {
	if w, ok := onlineWorks.Load(db); ok {
		return w.(*onlineWork)
	}
	w, _ := onlineWorks.LoadOrStore(db, &onlineWork{
		steps: make(map[string]onlineUnit), failed: make(map[string]int), failure: make(map[string]error),
		retryAt: make(map[string]time.Time), progress: time.Now(), home: make(map[string]bool),
		wake: make(chan struct{}, 1), changed: make(chan struct{}),
	})
	return w.(*onlineWork)
}

// onlineFailure is what the last attempt of the unit named key failed with.
// It is nil when that attempt succeeded and when nothing is queued under the
// name. It reads memory only and queues nothing.
func onlineFailure(db *sql.DB, key string) error {
	v, ok := onlineWorks.Load(db)
	if !ok {
		return nil
	}
	w := v.(*onlineWork)
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.failure[key]
}

// onlineQueueProgress reports the last success and whether the online
// queue has neither a running turn nor an enqueued step.
func onlineQueueProgress(db *sql.DB) (time.Time, bool) {
	w := onlineWorkOf(db)
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.progress, w.running == "" && len(w.order) == 0
}

// RestOnlineUpgrade lets a server that has just started serve its first
// clients before it goes on with an unfinished upgrade, whose copy from before
// the upgrade, index builds and index drops read tables whole. Call it before
// ServeOnlineWork. Until the returned function is called only the steps pages
// wait for run (RegisterOnlineFirst). The rest is held in memory: a restart
// begins a new one, and DrainOnlineWork ends it.
func RestOnlineUpgrade(ctx context.Context, db *sql.DB) (goOn func()) {
	early := map[string]bool{}
	if p := onlineUpgradeOf(ctx, db); p != nil {
		p.mu.Lock()
		for _, s := range p.steps {
			if p.leadsToFirst(s) {
				early[stepWorkKey(s)] = true
			}
		}
		p.mu.Unlock()
	}
	w := onlineWorkOf(db)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.early == nil {
		w.early, w.rested = early, make(chan struct{})
	}
	return w.endRest
}

func (w *onlineWork) endRest() {
	w.mu.Lock()
	if w.early != nil {
		w.early = nil
		close(w.rested)
	}
	w.mu.Unlock()
	w.signal()
}

// restsLocked reports whether the unit named key waits for the rest to end.
func (w *onlineWork) restsLocked(key string) bool {
	return w.early != nil && !w.early[key] && (strings.HasPrefix(key, onlineUpgradeWork) ||
		strings.HasPrefix(key, swapLeftovers) || strings.HasPrefix(key, deferredIndexWork))
}

func (w *onlineWork) rests(key string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.restsLocked(key)
}

// awaitRested returns when no upgrade rests, or with ctx's error.
func (w *onlineWork) awaitRested(ctx context.Context) error {
	w.mu.Lock()
	resting, rested := w.early != nil, w.rested
	w.mu.Unlock()
	if !resting {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-rested:
		return nil
	}
}

// RegisterOnlineSource adds a source of unfinished work. Call it from init.
func RegisterOnlineSource(name string, resume OnlineSource) {
	onlineSourcesMu.Lock()
	defer onlineSourcesMu.Unlock()
	onlineSources = append(onlineSources, namedOnlineSource{name, resume})
}

// SubmitOnlineWork queues the resumable work named key for db. A key that is
// already queued keeps its place. A key that is running is queued once more,
// because the caller may have committed state the running step has passed.
func SubmitOnlineWork(db *sql.DB, key string, step OnlineStep) {
	submitOnlineStep(db, key, step, false)
}

func submitOnlineStep(db *sql.DB, key string, step OnlineStep, home bool) {
	if step == nil {
		return
	}
	queueOnlineUnit(db, key, func(ctx context.Context, db *sql.DB) (bool, error) {
		return runOnlineStep(ctx, db, step)
	}, home)
}

// SubmitHomeOnlineWork is SubmitOnlineWork for work a home page leaves out
// while it runs. When a step finishes the work, or fails, home work settles
// after the step has ended: pages built while it was pending are rebuilt,
// with what it wrote or with the reader's own fallback.
func SubmitHomeOnlineWork(db *sql.DB, key string, step OnlineStep) {
	submitOnlineStep(db, key, step, true)
}

// OnlineWorkFailing reports whether the last attempt of the unit named key
// failed. It reads memory only.
func OnlineWorkFailing(db *sql.DB, key string) bool {
	return onlineFailure(db, key) != nil
}

// submitOnlineTurn is SubmitOnlineWork for a unit that takes its writer turns
// itself.
func submitOnlineTurn(db *sql.DB, key string, step onlineUnit) {
	queueOnlineUnit(db, key, step, false)
}

func queueOnlineUnit(db *sql.DB, key string, step onlineUnit, home bool) {
	if db == nil || key == "" || step == nil {
		return
	}
	w := onlineWorkOf(db)
	w.mu.Lock()
	if home {
		w.home[key] = true
	}
	switch _, queued := w.steps[key]; {
	case key == w.running:
		w.again = true
	case !queued:
		w.order = append(w.order, key)
	}
	w.steps[key] = step
	w.mu.Unlock()
	w.signal()
}

// ServeOnlineWork resumes unfinished work and then runs the queue until ctx
// ends, one step at a time and in turn, so a short unit does not wait for a
// long one to finish. report receives each failure; it may be nil.
func ServeOnlineWork(ctx context.Context, db *sql.DB, report func(key string, err error)) {
	if db == nil {
		return
	}
	if report == nil {
		report = func(string, error) {}
	}
	w := onlineWorkOf(db)
	w.mu.Lock()
	w.serving = true
	w.mu.Unlock()
	defer func() {
		if p := onlineUpgradeOf(ctx, db); p != nil {
			p.closeFills()
		}
		w.mu.Lock()
		w.serving = false
		w.changedLocked()
		w.mu.Unlock()
	}()
	if !resumeOnlineSources(ctx, db, report) {
		return
	}
	gate := gateOfDB(ctx, db)
	for ctx.Err() == nil {
		gate.awaitSchemaGap(ctx)
		key, step, wait := w.take(time.Now(), false)
		if step == nil {
			if wait <= 0 {
				wait = time.Hour
			}
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-w.wake:
			case <-timer.C:
			}
			timer.Stop()
			continue
		}
		done, err := step(ctx, db)
		if err != nil && ctx.Err() == nil && !errors.Is(err, errOnlinePutOff) {
			report(key, err)
		}
		w.finish(key, done, err)
	}
}

// errOnlinePutOff ends a turn that did nothing because its moment has not come.
// It is no failure: the unit is tried again after viewersPoll.
var errOnlinePutOff = errors.New("store: online work waits for a better moment")

// Every source must answer before the queue runs, so a restart cannot leave
// half-built work waiting for an unrelated trigger.
func resumeOnlineSources(ctx context.Context, db *sql.DB, report func(string, error)) bool {
	onlineSourcesMu.Lock()
	sources := append([]namedOnlineSource(nil), onlineSources...)
	onlineSourcesMu.Unlock()
	for _, source := range sources {
		delay := time.Second
		for {
			err := source.resume(ctx, db)
			if err == nil {
				break
			}
			if ctx.Err() != nil {
				return false
			}
			report(source.name, err)
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return false
			case <-timer.C:
			}
			delay = min(delay*2, onlineRetryCap)
		}
	}
	return ctx.Err() == nil
}

// DrainOnlineWork returns once nothing is queued or running for db. Without a
// serving loop it runs the queue in the caller and returns the first error,
// leaving the failed unit queued.
func DrainOnlineWork(ctx context.Context, db *sql.DB) error {
	if db == nil {
		return nil
	}
	w := onlineWorkOf(db)
	w.endRest()
	for {
		w.mu.Lock()
		if len(w.order) == 0 && w.running == "" {
			w.mu.Unlock()
			return nil
		}
		if w.serving || w.running != "" {
			changed := w.changed
			w.mu.Unlock()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-changed:
			}
			continue
		}
		w.mu.Unlock()
		key, step, _ := w.take(time.Now(), true)
		if step == nil {
			continue
		}
		done, err := step(ctx, db)
		w.finish(key, done, err)
		if err != nil {
			return err
		}
		if after, ok := ctx.Value(onlineTurnKey{}).(func() error); ok {
			if err := after(); err != nil {
				return err
			}
		}
	}
}

type onlineTurnKey struct{}

// WithOnlineTurn calls after between two turns of the work DrainOnlineWork runs
// with this context. An error stops the work there, as when the process ends:
// nothing is closed or cleaned up. Tests of interrupted upgrades use it.
func WithOnlineTurn(ctx context.Context, after func() error) context.Context {
	return context.WithValue(ctx, onlineTurnKey{}, after)
}

func runOnlineStep(ctx context.Context, db *sql.DB, step OnlineStep) (bool, error) {
	var done bool
	// A long run of steps keeps to the WAL budget: a step that leaves the
	// WAL over it makes the next one wait, here between steps and holding
	// nothing, until the WAL has been truncated (wal_hold.go).
	err := RunChunkTx(ctx, db, func(tx *sql.Tx) error {
		var err error
		done, err = step(ctx, tx)
		return err
	})
	if err != nil {
		return false, err
	}
	return done, nil
}

// take reserves the first unit that is due. now-insensitive callers pass
// ignoreDelay. Without a due unit it returns the wait until the next one.
func (w *onlineWork) take(now time.Time, ignoreDelay bool) (string, onlineUnit, time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.running != "" {
		return "", nil, 0
	}
	var wait time.Duration
	for i, key := range w.order {
		if w.restsLocked(key) {
			continue
		}
		if at, delayed := w.retryAt[key]; delayed && !ignoreDelay && at.After(now) {
			if until := at.Sub(now); wait == 0 || until < wait {
				wait = until
			}
			continue
		}
		w.order = append(w.order[:i:i], w.order[i+1:]...)
		w.running, w.again = key, false
		return key, w.steps[key], 0
	}
	return "", nil, wait
}

// finish releases key. Unfinished and failed work goes to the back of the
// queue, and so does work that was submitted while it ran.
func (w *onlineWork) finish(key string, done bool, err error) {
	settle := false
	defer func() {
		if settle {
			core.HomeWorkSettled()
		}
	}()
	w.mu.Lock()
	defer w.mu.Unlock()
	settle = w.home[key] && (done || err != nil)
	w.running = ""
	if err == nil {
		w.progress = time.Now()
	}
	switch {
	case errors.Is(err, errOnlinePutOff):
		delete(w.failed, key)
		delete(w.failure, key)
		w.retryAt[key] = time.Now().Add(viewersPoll)
		w.order = append(w.order, key)
	case err != nil:
		w.failed[key]++
		w.failure[key] = err
		w.retryAt[key] = time.Now().Add(onlineRetryDelay(w.failed[key]))
		w.order = append(w.order, key)
	case !done || w.again:
		delete(w.failed, key)
		delete(w.failure, key)
		delete(w.retryAt, key)
		w.order = append(w.order, key)
	default:
		delete(w.failed, key)
		delete(w.failure, key)
		delete(w.retryAt, key)
		delete(w.steps, key)
		delete(w.home, key)
	}
	w.again = false
	w.changedLocked()
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (w *onlineWork) signal() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (w *onlineWork) changedLocked() {
	close(w.changed)
	w.changed = make(chan struct{})
}
