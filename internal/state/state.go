// Package state implements per-user watch state and playlists over SQLite:
// core.State and core.Playlists.
//
// Semantics follow Plex:
//   - Progress at >= 90% of duration marks the item watched (view count
//     increments once per viewing, the resume offset clears).
//   - Progress below 5% is treated as "not really started": no resume point
//     is kept. Between 5% and 90% the item is in progress.
//   - Scrobble marks watched unconditionally; Unscrobble clears the view
//     count and resume point (the user's rating is kept).
package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/sync/singleflight"
)

func init() {
	store.Register("state_watch_completed_key", 1, `CREATE INDEX state_watch_completed_key ON state_watch(user_id, rating_key) WHERE view_count>0;`)
	store.RegisterAfter("state_watch_completed_key", "state")
	store.RegisterAfter("state_watch_completed_date", "state")
	store.Register("state_watch_completed_date", 1, `
CREATE INDEX IF NOT EXISTS state_watch_completed_date_asc ON state_watch(user_id, (CASE WHEN last_viewed_at>0 THEN 0 ELSE 1 END), last_viewed_at, rating_key) WHERE view_count>0;
CREATE INDEX IF NOT EXISTS state_watch_completed_date_desc ON state_watch(user_id, last_viewed_at DESC, rating_key) WHERE view_count>0;
`)
	store.RegisterAfter("state_playlist_items_occurrence", "state")
	store.Register("state_playlist_items_occurrence", 1, `
CREATE INDEX IF NOT EXISTS state_playlist_items_occurrence ON state_playlist_items(playlist_id,rating_key,position);
`)
	store.Register("state", 1, `
CREATE TABLE state_watch (
  user_id INTEGER NOT NULL,
  rating_key INTEGER NOT NULL,
  view_offset_ns INTEGER NOT NULL DEFAULT 0,
  duration_ns INTEGER NOT NULL DEFAULT 0,
  view_count INTEGER NOT NULL DEFAULT 0,
  counted INTEGER NOT NULL DEFAULT 0,
  last_viewed_at INTEGER NOT NULL DEFAULT 0,
  user_rating REAL NOT NULL DEFAULT 0,
  updated_at INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (user_id, rating_key)
);
CREATE INDEX state_watch_inprogress ON state_watch(user_id, last_viewed_at DESC) WHERE view_offset_ns > 0;
CREATE TABLE state_history (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  user_id INTEGER NOT NULL,
  rating_key INTEGER NOT NULL,
  viewed_at INTEGER NOT NULL,
  completed INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX state_history_user ON state_history(user_id, viewed_at DESC);
CREATE TABLE state_playlists (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  user_id INTEGER NOT NULL,
  title TEXT NOT NULL,
  smart INTEGER NOT NULL DEFAULT 0,
  updated_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE state_playlist_items (
  playlist_id INTEGER NOT NULL REFERENCES state_playlists(id) ON DELETE CASCADE,
  position INTEGER NOT NULL,
  rating_key INTEGER NOT NULL,
  PRIMARY KEY (playlist_id, position)
);`)
	// version lets update() detect a concurrent writer on another node
	// (optimistic concurrency) instead of relying on an in-process lock.
	// Imported history rows are unique per (user, item, time) so two nodes
	// importing the same history cannot both insert it; live history keeps
	// every event. Rows written before this migration are all imported=0,
	// so no existing data needs deduplicating.
	store.Register("state", 2, `
ALTER TABLE state_watch ADD COLUMN version INTEGER NOT NULL DEFAULT 0;
ALTER TABLE state_history ADD COLUMN imported INTEGER NOT NULL DEFAULT 0;
CREATE UNIQUE INDEX state_history_imported ON state_history(user_id, rating_key, viewed_at) WHERE imported=1;`)
	// Its own component: state/5 must stay unused (prerelease builds recorded
	// it), as state_search/1 does for the search index.
	store.Register("state_lastviewed", 1, `CREATE INDEX state_watch_last_viewed ON state_watch(user_id, last_viewed_at DESC, rating_key) WHERE last_viewed_at>0;`)
	store.Register("state_lastviewed", 2, `CREATE INDEX state_watch_last_viewed_asc ON state_watch(user_id, last_viewed_at ASC, rating_key) WHERE last_viewed_at>0;`)
	// A viewer's latest watch-state write is one index probe: Plex Home's
	// cached rows are stamped with it (experience.HomeRevision).
	store.Register("state_updated", 1, `CREATE INDEX state_watch_updated ON state_watch(user_id, updated_at);`)
	// Views without a date (imports) for the On Deck window, which keeps
	// them; state_watch_last_viewed serves the dated ones.
	store.Register("state_watch_undated", 1, `CREATE INDEX state_watch_undated ON state_watch(user_id, rating_key) WHERE last_viewed_at<=0;`)
	store.RegisterAfter("state_plex_deck", "state")
	store.Register("state_plex_deck", 1, `CREATE INDEX plex_deck_watch_entity ON state_watch(user_id,(`+store.LegacyWatchEntitySQL("rating_key")+`));`)
	store.Register("state_plex_deck", 2, `CREATE INDEX plex_deck_watch_entity_time
		ON state_watch(user_id,(`+store.LegacyWatchEntitySQL("rating_key")+`),last_viewed_at)
		WHERE view_offset_ns>0 OR view_count>0;`)
	store.Register("state", 6, `ALTER TABLE state_playlists ADD COLUMN smart_uri TEXT NOT NULL DEFAULT '';`)

}

// WatchedThreshold and StartedThreshold are the fractions of duration at
// which an item counts as watched / meaningfully started.
const (
	WatchedThreshold = core.WatchedThreshold
	StartedThreshold = core.StartedThreshold
)

// ReachedWatchedThreshold reports whether a playhead completed the item.
func ReachedWatchedThreshold(offset, duration time.Duration) bool {
	return core.ReachedWatchedThreshold(offset, duration)
}

// ContinueFinished also catches imported or legacy resume positions that
// reached the watched threshold without clearing their saved offset.
func ContinueFinished(ws core.WatchStatus) bool {
	return ws.ContinueFinished()
}

// NotStarted reports whether a play position is too early to keep as a resume
// point: before resumeAfter when it is set, otherwise before StartedThreshold of
// the duration. Watch state kept outside this package uses the same rule.
func NotStarted(offset, dur, resumeAfter time.Duration) bool {
	return notStartedWith(offset, dur, resumeAfter)
}

// notStartedWith reports whether offset is too early in a title of length dur
// to keep as a resume point. When resumeAfter > 0, it replaces StartedThreshold.
func notStartedWith(offset, dur, resumeAfter time.Duration) bool {
	return !core.ResumeEligible(offset, dur, resumeAfter, false)
}

// EventKind identifies a state change subscribers may react to.
type EventKind string

const (
	EventProgress   EventKind = "progress"   // a timeline update (incl. start/stop)
	EventPlayback   EventKind = "playback"   // a live report independent of watch-state changes
	EventCompleted  EventKind = "completed"  // crossed the watched threshold
	EventScrobble   EventKind = "scrobble"   // explicitly marked watched
	EventUnscrobble EventKind = "unscrobble" // explicitly marked unwatched
	EventRated      EventKind = "rated"
	// EventContinueRemoved is journaled (not emitted) for each in-progress
	// title a Continue Watching removal covers; Resume and Duration are its
	// stored position.
	EventContinueRemoved EventKind = "continue_removed"
)

// Event is a watch-state change. Fraction is offset/duration (0 when the
// duration is unknown). Completed is true for EventCompleted/EventScrobble.
type Event struct {
	Kind      EventKind
	UserID    int64
	Key       core.RatingKey
	Offset    time.Duration
	HasOffset bool // distinguishes a reported position of zero from an absent position
	Duration  time.Duration
	Fraction  float64
	Rating    float64 // EventRated only
	State     string  // raw timeline state for playback reports: playing, paused, stopped
	Completed bool
	At        time.Time
	Imported  bool // reviewed history import; never an active playback timeline
	Offline   bool // playback observed on a downloaded copy
	Origin    Origin
	// Account identifies imported watch state from a connected account.
	// Local clients refresh from it without uploading it to watch services.
	Account bool
	// localMarkPublished suppresses a second client invalidation on replay.
	localMarkPublished bool
	// ResumeSet is true on an EventProgress that changed the stored resume
	// point; Resume is the point now stored (0 when it was cleared). A
	// completion is reported by its own event, not as a cleared resume.
	ResumeSet bool
	Resume    time.Duration

	queryStats context.Context
}

// WithQueryStats carries a watch mark's SQL accounting into an asynchronous
// observer without inheriting its request deadline, viewer or read snapshot.
func (ev Event) WithQueryStats(ctx context.Context) context.Context {
	return store.CarryQueryStats(ctx, ev.queryStats)
}

// Origin identifies the surface and client that made a watch-state change.
type Origin = frontend.WatchOrigin

func WithOrigin(ctx context.Context, origin Origin) context.Context {
	return frontend.WithWatchOrigin(ctx, origin)
}
func originFrom(ctx context.Context) Origin { return frontend.WatchOriginFrom(ctx) }

// Ancestry identifies an episode's season and the containing show.
type Ancestry struct {
	ShowKey, ParentKey core.RatingKey
}

// Options tune a State. Now is injectable for tests.
type Options struct {
	Bus    clusterbus.Bus
	Logger *slog.Logger
	Now    func() time.Time
	// Availability, when set (a clustered node on a shared PostgreSQL
	// database), makes timeline progress survive a database outage: a
	// Progress the database cannot take is held in memory (the latest per
	// user and title) and written when the database answers again, so
	// players are never blocked or failed by the outage. Nil (standalone)
	// writes progress synchronously as before.
	Availability *store.Availability
	// PendingSQLite keeps watch changes in memory while the SQLite writer is busy.
	PendingSQLite bool
	// RequireViewer guards writes against a viewer retired on another node.
	RequireViewer bool
	// ResolveTitleAlias routes queued writes that outlive a catalog alias link.
	ResolveTitleAlias   func(context.Context, *sql.Tx, core.RatingKey) (core.RatingKey, error)
	ResolveTitleAliases func(context.Context, *sql.Tx, []core.RatingKey) (map[core.RatingKey]core.RatingKey, error)
	// SkipResume, when set, reports whether timeline progress for key must not
	// persist a resume offset (for example music tracks). LastViewedAt and
	// completion are still recorded.
	SkipResume func(context.Context, core.RatingKey) bool
	// Ancestry resolves a batch of stored children without loading provider data.
	Ancestry func(context.Context, []core.RatingKey) (map[core.RatingKey]Ancestry, error)
	// ResumeAfterSeconds sets how many seconds into a title a resume point is
	// kept from, for every frontend. 0 keeps the default (StartedThreshold).
	ResumeAfterSeconds int
}

// InvalidateViewerState invalidates cached watch projections after a viewer change.
func (s *State) InvalidateViewerState() {
	s.gen.Add(1)
	s.hiddenGeneration.Add(1)
}

// State implements core.State and core.Playlists.
type State struct {
	hiddenMu          sync.Mutex
	hiddenGeneration  atomic.Uint64
	hiddenCache       *lru.Cache[int64, hiddenRecordings]
	hiddenLoads       singleflight.Group
	hiddenInvalidator *clusterbus.Invalidator
	hiddenTTL         time.Duration
	db                *sql.DB
	log               *slog.Logger
	now               func() time.Time

	// wmu serialises this process's read-modify-write updates of watch rows
	// so they do not retry against each other. Correctness across processes
	// comes from the row version check in saveTx.
	// It is a one-slot channel so waiting for it honours the caller's
	// context (a write stuck on an unreachable database must not hold up
	// a bounded progress write beyond its timeout).
	wmu chan struct{}

	mu          sync.RWMutex
	subs        map[int]*subscription
	draining    map[*subscription]struct{}
	closed      bool
	next        int
	skipResume  func(context.Context, core.RatingKey) bool
	ancestry    func(context.Context, []core.RatingKey) (map[core.RatingKey]Ancestry, error)
	resumeAfter atomic.Int64

	// progress holds timeline writes through a database outage (nil when
	// Options.Availability is nil).
	progress            *store.Outbox[progressKey, progressWrite]
	pending             *pendingWrites
	requireViewer       bool
	resolveTitleAlias   func(context.Context, *sql.Tx, core.RatingKey) (core.RatingKey, error)
	resolveTitleAliases func(context.Context, *sql.Tx, []core.RatingKey) (map[core.RatingKey]core.RatingKey, error)
	gen                 atomic.Uint64

	// journalGate, when set, decides whether a watch commit also records an
	// account-sync intent. Nil records every viewer. journalFault, when set,
	// fails that write so the watch transaction rolls back. Both are per
	// State, for production wiring and tests.
	journalGate  func(ctx context.Context, tx *sql.Tx, userID int64) (generation int64, ok bool, err error)
	journalFault func() error
}

// SetResumeAfter sets how many seconds into a title a resume point is kept
// from, for every frontend. 0 restores the default of 5% of the title.
func (s *State) SetResumeAfter(seconds int) {
	if s == nil {
		return
	}
	if seconds < 0 {
		seconds = 0
	}
	s.resumeAfter.Store(int64(seconds))
}

// ResumeAfter returns the configured minimum play offset before a resume point
// is kept, or 0 when the default StartedThreshold (5% of duration) applies.
func (s *State) ResumeAfter() time.Duration {
	if s == nil {
		return 0
	}
	n := s.resumeAfter.Load()
	if n <= 0 {
		return 0
	}
	return time.Duration(n) * time.Second
}

func (s *State) notStarted(offset, dur time.Duration) bool {
	return notStartedWith(offset, dur, s.ResumeAfter())
}

// Generation changes when watch progress, played state, or a rating is saved.
func (s *State) Generation() uint64 {
	if s == nil {
		return 0
	}
	return s.gen.Load()
}

// State implements core.State; State.Playlists() returns the core.Playlists
// view (the two interfaces' Get methods cannot coexist on one Go type).
var _ core.State = (*State)(nil)

// New builds a State over an already-migrated database (see store.Open).
func New(db *sql.DB, opts Options) *State {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	s := &State{db: db, log: opts.Logger, now: opts.Now, subs: map[int]*subscription{}, draining: map[*subscription]struct{}{}, wmu: make(chan struct{}, 1), skipResume: opts.SkipResume, ancestry: opts.Ancestry, requireViewer: opts.RequireViewer, resolveTitleAlias: opts.ResolveTitleAlias, resolveTitleAliases: opts.ResolveTitleAliases}
	s.hiddenCache = lru.New(lru.Options[int64, hiddenRecordings]{
		MaxEntries: 256,
		MaxCost:    262144,
		Cost:       func(_ int64, row hiddenRecordings) int64 { return int64(len(row.keys)) },
	})
	if store.DialectOf(db) == store.Postgres {
		s.hiddenTTL = 5 * time.Second
	}
	s.hiddenInvalidator = clusterbus.NewInvalidator(opts.Bus, hiddenRecordingInvalidation, opts.Logger, func(context.Context, []string, bool) {
		s.hiddenGeneration.Add(1)
		s.gen.Add(1)
	})
	s.SetResumeAfter(opts.ResumeAfterSeconds)
	if opts.PendingSQLite {
		s.pending = newPendingWrites(s)
	}
	if opts.Availability != nil {
		s.progress = store.NewOutbox(store.OutboxOptions[progressKey, progressWrite]{
			SQLiteDB: db,
			Name:     "watch progress", Availability: opts.Availability, Logger: opts.Logger,
			Merge: func(old, next progressWrite) progressWrite {
				return mergeProgress(old, next, s.ResumeAfter())
			},
			Apply: func(ctx context.Context, k progressKey, w progressWrite) error {
				return s.applyWatchChain(ctx, k, w, false)
			},
		})
	}
	return s
}

// ClosePendingWatchWrites seals the SQLite queue and flushes accepted writes
// while subscribers and the database are still available.
func (s *State) ClosePendingWatchWrites(ctx context.Context) error {
	if s.pending == nil {
		return nil
	}
	return s.pending.close(ctx)
}

// Close writes progress still held from a database outage (bounded by
// ctx) and drains queued subscriber notifications.
func (s *State) Close(ctx context.Context) error {
	s.hiddenInvalidator.Close()
	closeErr := s.ClosePendingWatchWrites(ctx)
	if s.progress != nil {
		if err := s.progress.Close(ctx); err != nil && closeErr == nil {
			closeErr = err
		}
	}
	if err := s.closeSubscribers(ctx); err != nil && closeErr == nil {
		closeErr = err
	}
	return closeErr
}

// Flush waits until every event already emitted to active subscribers has been
// delivered, or ctx expires. Subscriptions remain active.
func (s *State) Flush(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	barriers := make([]chan struct{}, 0, len(s.subs))
	for _, sub := range s.subs {
		if b := sub.enqueueBarrier(); b != nil {
			barriers = append(barriers, b)
		}
	}
	s.mu.Unlock()
	for _, b := range barriers {
		select {
		case <-b:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (s *State) closeSubscribers(ctx context.Context) error {
	s.mu.Lock()
	s.closed = true
	subs := make([]*subscription, 0, len(s.subs)+len(s.draining))
	for _, sub := range s.subs {
		sub.closeQueue()
		subs = append(subs, sub)
	}
	s.subs = nil
	for sub := range s.draining {
		subs = append(subs, sub)
	}
	s.mu.Unlock()
	for _, sub := range subs {
		select {
		case <-sub.done:
		case <-ctx.Done():
			for _, rem := range subs {
				rem.abort()
			}
			return ctx.Err()
		}
	}
	return nil
}

// OutboxStatus reports timeline writes held through a database outage;
// ok is false when progress is written synchronously (standalone).
func (s *State) OutboxStatus() (st store.OutboxStatus, ok bool) {
	if s.progress == nil {
		return st, false
	}
	return s.progress.Status(), true
}

// SetSkipResume configures the predicate deciding whether timeline progress for
// a rating key skips persisting a resume offset (while still recording
// last_viewed_at and completions). Safe to call during startup wiring.
func (s *State) SetSkipResume(fn func(context.Context, core.RatingKey) bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.skipResume = fn
	s.mu.Unlock()
}

func (s *State) shouldSkipResume(ctx context.Context, key core.RatingKey) bool {
	if s == nil || !key.IsPluginKey() {
		return false
	}
	s.mu.RLock()
	fn := s.skipResume
	s.mu.RUnlock()
	if fn == nil {
		return false
	}
	return fn(ctx, key)
}

type progressKey struct {
	user int64
	key  core.RatingKey
}

const (
	// subscriberProgressLimit caps noisy mid-playback progress heartbeats per
	// subscriber so timeline floods never crowd out stops or completions.
	subscriberProgressLimit = 128
	// subscriberQueueSoftLimit caps non-durable progress updates (including
	// pauses) before evicting or shedding disposable progress.
	subscriberQueueSoftLimit = 256
	// subscriberDurableLimit bounds durable/lifecycle events queued per
	// subscriber (large enough for bulk history imports, bounded against leaks).
	subscriberDurableLimit = 65536
)

type subItem struct {
	ev      Event
	barrier chan struct{}
	readCtx context.Context
	done    func()
}

type subscription struct {
	watchInvalidations bool
	readContext        context.Context
	mu                 sync.Mutex
	cond               *sync.Cond
	queue              []subItem
	head               int
	disposable         int
	closed             bool
	aborted            bool
	done               chan struct{}
	dropped            uint64
}

func newSubscription() *subscription {
	sub := &subscription{done: make(chan struct{})}
	sub.cond = sync.NewCond(&sub.mu)
	return sub
}

// isDisposableProgress reports whether ev is a mid-playback progress heartbeat
// that may be shed under subscriber backpressure without losing completions,
// stops, account syncs, imports, or durable state mutations.
func isDisposableProgress(ev Event) bool {
	return (ev.Kind == EventProgress || ev.Kind == EventPlayback) && !ev.Completed && !ev.Account && !ev.Imported && ev.State != "stopped"
}

func (sub *subscription) evictOldestDisposableLocked(onlyNoisy bool) bool {
	if sub.disposable == 0 {
		return false
	}
	idx := -1
	for i := sub.head; i < len(sub.queue); i++ {
		item := sub.queue[i]
		if item.barrier != nil || !isDisposableProgress(item.ev) {
			continue
		}
		if item.ev.State != "paused" {
			idx = i
			break
		}
		if !onlyNoisy && idx < 0 {
			idx = i
		}
	}
	if idx < 0 {
		return false
	}
	copy(sub.queue[idx:], sub.queue[idx+1:])
	sub.queue[len(sub.queue)-1] = subItem{}
	sub.queue = sub.queue[:len(sub.queue)-1]
	sub.disposable--
	sub.dropped++
	return true
}

func (sub *subscription) enqueue(item subItem) (dropped uint64, evictedOrRejected, queued bool) {
	ev := item.ev
	sub.mu.Lock()
	defer sub.mu.Unlock()
	if sub.closed || sub.aborted {
		return 0, false, false
	}
	qlen := len(sub.queue) - sub.head
	if isDisposableProgress(ev) {
		if ev.State != "paused" {
			if qlen >= subscriberProgressLimit {
				sub.dropped++
				return sub.dropped, true, false
			}
		} else if qlen >= subscriberQueueSoftLimit {
			if !sub.evictOldestDisposableLocked(true) {
				sub.dropped++
				return sub.dropped, true, false
			}
			evictedOrRejected = true
			dropped = sub.dropped
		}
		sub.queue = append(sub.queue, item)
		sub.disposable++
		sub.cond.Signal()
		return dropped, evictedOrRejected, true
	}
	// Durable and lifecycle-critical events (completions, stops, scrobbles,
	// ratings, account/imported events) evict disposable progress first and
	// expand up to subscriberDurableLimit for bulk imports.
	if qlen >= subscriberQueueSoftLimit {
		if sub.evictOldestDisposableLocked(false) {
			evictedOrRejected = true
			dropped = sub.dropped
			qlen = len(sub.queue) - sub.head
		}
	}
	if qlen >= subscriberDurableLimit {
		sub.dropped++
		return sub.dropped, true, false
	}
	sub.queue = append(sub.queue, item)
	sub.cond.Signal()
	return dropped, evictedOrRejected, true
}

func (sub *subscription) enqueueBarrier() chan struct{} {
	sub.mu.Lock()
	defer sub.mu.Unlock()
	if sub.closed || sub.aborted {
		return nil
	}
	b := make(chan struct{})
	sub.queue = append(sub.queue, subItem{barrier: b})
	sub.cond.Signal()
	return b
}

func (sub *subscription) closeQueue() {
	sub.mu.Lock()
	sub.closed = true
	sub.cond.Broadcast()
	sub.mu.Unlock()
}

func (sub *subscription) abort() {
	sub.mu.Lock()
	sub.aborted = true
	sub.cond.Broadcast()
	sub.mu.Unlock()
}

func (sub *subscription) next() (subItem, bool) {
	sub.mu.Lock()
	defer sub.mu.Unlock()
	for sub.head == len(sub.queue) && !sub.closed && !sub.aborted {
		sub.cond.Wait()
	}
	if sub.aborted {
		for i := sub.head; i < len(sub.queue); i++ {
			if sub.queue[i].barrier != nil {
				close(sub.queue[i].barrier)
			}
			if done := sub.queue[i].done; done != nil {
				done()
			}
		}
		sub.queue = nil
		sub.head = 0
		sub.disposable = 0
		return subItem{}, false
	}
	if sub.head == len(sub.queue) && sub.closed {
		sub.queue = nil
		sub.head = 0
		sub.disposable = 0
		return subItem{}, false
	}
	item := sub.queue[sub.head]
	sub.queue[sub.head] = subItem{}
	sub.head++
	if item.barrier == nil && isDisposableProgress(item.ev) {
		sub.disposable--
	}
	if sub.head == len(sub.queue) {
		sub.queue = nil
		sub.head = 0
	} else if sub.head >= 64 && sub.head*2 >= len(sub.queue) {
		remaining := copy(sub.queue, sub.queue[sub.head:])
		clear(sub.queue[remaining:])
		sub.queue = sub.queue[:remaining]
		sub.head = 0
	}
	return item, true
}

// Subscribe delivers committed state events asynchronously, in enqueue order
// for each subscriber. Under backpressure, disposable mid-playback progress
// updates are shed before durable and lifecycle events.
func (s *State) Subscribe(fn func(Event)) func() {
	return s.subscribe(newSubscription(), func(_ context.Context, ev Event) { fn(ev) })
}

// SubscribeWithReadContext gives a committed event consumer a fresh read memo
// per write batch, based on the consumer's own lifetime.
func (s *State) SubscribeWithReadContext(ctx context.Context, fn func(context.Context, Event)) func() {
	sub := newSubscription()
	sub.readContext = ctx
	return s.subscribe(sub, fn)
}

// SubscribeWatchInvalidations delivers accepted local watch marks immediately
// and committed events for other updates. The other subscribers retain their
// commit-only contract for journaling, webhooks and integrations.
func (s *State) SubscribeWatchInvalidations(fn func(Event)) func() {
	sub := newSubscription()
	sub.watchInvalidations = true
	return s.subscribe(sub, func(_ context.Context, ev Event) { fn(ev) })
}

func (s *State) subscribe(sub *subscription, fn func(context.Context, Event)) func() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return func() {}
	}
	id := s.next
	s.next++
	s.subs[id] = sub
	go func() {
		defer func() {
			close(sub.done)
			s.mu.Lock()
			delete(s.draining, sub)
			s.mu.Unlock()
		}()
		for {
			item, ok := sub.next()
			if !ok {
				return
			}
			if item.barrier != nil {
				close(item.barrier)
				continue
			}
			func() {
				if item.done != nil {
					defer item.done()
				}
				defer func() {
					if r := recover(); r != nil {
						s.log.Warn("state subscriber panicked", "recover", r, "kind", item.ev.Kind)
					}
				}()
				fn(item.readCtx, item.ev)
			}()
		}
	}()
	return func() {
		s.mu.Lock()
		if cur, ok := s.subs[id]; ok && cur == sub {
			delete(s.subs, id)
			s.draining[sub] = struct{}{}
			sub.closeQueue()
		}
		s.mu.Unlock()
	}
}

func (s *State) emit(ev Event) {
	s.dispatchWatchEvents(context.Background(), []Event{ev}, false)
}

func (s *State) dispatchWatchEvents(request context.Context, events []Event, accepted bool) {
	if len(events) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, sub := range s.subs {
		if accepted && !sub.watchInvalidations {
			continue
		}
		var readCtx, previousStats context.Context
		for _, ev := range events {
			if !accepted && sub.watchInvalidations && ev.localMarkPublished {
				continue
			}
			item := subItem{ev: ev, readCtx: sub.readContext}
			if sub.readContext != nil && (ev.Kind == EventScrobble || ev.Kind == EventUnscrobble) {
				if readCtx == nil || previousStats != ev.queryStats {
					readCtx = ev.WithQueryStats(reqmemo.With(sub.readContext))
					previousStats = ev.queryStats
				}
				item.readCtx = readCtx
				// Manual marks are durable queue entries, so they can only
				// be rejected at admission or released by subscriber abort.
				item.done = perftrace.BeginBackgroundWork(request)
			}
			dropped, pressured, queued := sub.enqueue(item)
			if !queued && item.done != nil {
				item.done()
			}
			if pressured && (dropped == 1 || dropped%1024 == 0) {
				s.log.Warn("state subscriber queue under pressure", "subscriber", id, "dropped", dropped, "kind", ev.Kind)
			}
		}
	}
}

// IsWatched reports whether a status counts as watched (watched at least once).
func IsWatched(ws core.WatchStatus) bool { return ws.ViewCount > 0 }

// IsInProgress reports whether a status has a video/audio resume point or
// in-progress reading position.
func IsInProgress(ws core.WatchStatus) bool {
	return ws.ViewOffset > 0 || isReadingInProgress(ws.Reading)
}

func init() {
	store.Register("state", 21, `ALTER TABLE state_watch ADD COLUMN listening_completions TEXT NOT NULL DEFAULT '';`)
}

type row struct {
	ws                      core.WatchStatus
	counted                 bool
	listeningCompletions    string
	exists                  bool  // a stored row was loaded
	version                 int64 // stored version when loaded
	watchAt                 time.Time
	ratingAt                time.Time
	skipSave                bool
	readingActionAt         time.Time
	readingClientObservedAt int64
	restoreReadingContinue  bool
}

// mergeDuration keeps the known runtime when an update omits it.
func (r *row) mergeDuration(d time.Duration) {
	if d > 0 {
		r.ws.Duration = d
	}
}

// errConflict means another writer changed the row since it was loaded.
var errConflict = errors.New("state: concurrent watch update")

// maxUpdateAttempts bounds optimistic retries of one update.
const maxUpdateAttempts = 10

// saveTx writes r only if the stored row is still the one loaded (same
// version, or still absent); otherwise it returns errConflict.
func saveTx(ctx context.Context, tx *sql.Tx, userID int64, r row) error {
	var last int64
	if !r.ws.LastViewedAt.IsZero() {
		last = r.ws.LastViewedAt.UnixNano()
	}
	counted := 0
	if r.counted {
		counted = 1
	}
	watchAt, ratingAt := unixNano(r.watchAt), unixNano(r.ratingAt)
	readLoc, readFrac, readLabel, readObs, readUpd := readingColumns(r.ws.Reading)
	var res sql.Result
	var err error
	if r.exists {
		res, err = tx.ExecContext(ctx, `UPDATE state_watch SET view_offset_ns=?, duration_ns=?, view_count=?, counted=?,
		  last_viewed_at=?, user_rating=?, updated_at=?, watch_at=?, rating_at=?,
		  reading_locator=?, reading_fraction=?, reading_label=?, reading_observed_at=?, reading_updated_at=?, listening_completions=?,
		  reading_action_at=?, reading_client_observed_at=?, version=version+1
		  WHERE user_id=? AND rating_key=? AND version=?`,
			int64(r.ws.ViewOffset), int64(r.ws.Duration), r.ws.ViewCount, counted, last, r.ws.UserRating, r.ws.UpdatedAt.UnixNano(), watchAt, ratingAt,
			readLoc, readFrac, readLabel, readObs, readUpd, r.listeningCompletions, unixNano(r.readingActionAt), r.readingClientObservedAt,
			userID, int64(r.ws.Key), r.version)
	} else {
		res, err = tx.ExecContext(ctx, `INSERT INTO state_watch(user_id, rating_key, view_offset_ns, duration_ns, view_count, counted, last_viewed_at, user_rating, updated_at, watch_at, rating_at,
		  reading_locator, reading_fraction, reading_label, reading_observed_at, reading_updated_at, listening_completions, reading_action_at, reading_client_observed_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(user_id, rating_key) DO NOTHING`,
			userID, int64(r.ws.Key), int64(r.ws.ViewOffset), int64(r.ws.Duration), r.ws.ViewCount, counted, last, r.ws.UserRating, r.ws.UpdatedAt.UnixNano(), watchAt, ratingAt,
			readLoc, readFrac, readLabel, readObs, readUpd, r.listeningCompletions, unixNano(r.readingActionAt), r.readingClientObservedAt)
	}
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errConflict
	}
	return nil
}

func addHistoryTx(ctx context.Context, tx *sql.Tx, userID int64, key core.RatingKey, at time.Time, completed bool) error {
	c := 0
	if completed {
		c = 1
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO state_history(user_id, rating_key, viewed_at, completed, view_type, device_id, snapshot) VALUES(?,?,?,?,?,?,?)`,
		userID, int64(key), at.UnixNano(), c, historyViewType(ctx), originFrom(ctx).DeviceID, historySnapshot(ctx))
	if err != nil {
		return err
	}
	return nil
}

// Get returns the status for one key. A never-touched key returns a zero
// status (with Key set) and no error.
func (s *State) Get(ctx context.Context, userID int64, key core.RatingKey) (core.WatchStatus, error) {
	load := func() (core.WatchStatus, error) {
		m, err := s.GetMany(ctx, userID, []core.RatingKey{key})
		if err != nil {
			return core.WatchStatus{Key: key}, err
		}
		return m[key], nil
	}
	if !reqmemo.PageSnapshot(ctx) {
		return load()
	}
	status, err := reqmemo.Snapshot(ctx, fmt.Sprintf("state:get:%p:%d:%d", s, userID, key), load)
	if status.Reading != nil {
		reading := *status.Reading
		status.Reading = &reading
	}
	return status, err
}

// GetMany returns a status for every requested key (zero when untouched).
func (s *State) GetMany(ctx context.Context, userID int64, keys []core.RatingKey) (map[core.RatingKey]core.WatchStatus, error) {
	var pending map[core.RatingKey]pendingWrite
	if s != nil && s.pending != nil {
		pending = s.pending.snapshot(userID, keys)
	}
	return s.getMany(ctx, userID, keys, pending)
}

func (s *State) getMany(ctx context.Context, userID int64, keys []core.RatingKey, pending map[core.RatingKey]pendingWrite) (map[core.RatingKey]core.WatchStatus, error) {
	out := make(map[core.RatingKey]core.WatchStatus, len(keys))
	saved := make(map[core.RatingKey]row, len(pending))
	for _, k := range keys {
		out[k] = core.WatchStatus{Key: k}
	}
	if len(keys) == 0 {
		return out, nil
	}
	// Resolve direct watch rows and the inherited timestamp in one page
	// read. An unplayed parent can inherit a stamp even without a watch row.
	type watchKey [5]int64 // key, parent range, parent flag, pending flag
	wanted := make([]watchKey, 0, len(out))
	for key := range out {
		entry := watchKey{int64(key)}
		if key.Kind() == core.KindShow || key.Kind() == core.KindSeason {
			lo, hi := viewingParentRange(key)
			entry[1], entry[2], entry[3] = int64(lo), int64(hi), 1
		}
		if _, ok := pending[key]; ok {
			entry[4] = 1
		}
		wanted = append(wanted, entry)
	}
	encoded, _ := json.Marshal(wanted)
	parents := `SELECT json_extract(value,'$[0]'),json_extract(value,'$[1]'),json_extract(value,'$[2]'),
		json_extract(value,'$[3]'),json_extract(value,'$[4]') FROM json_each(?)`
	watchRows := "LEFT JOIN state_watch ON user_id=viewer.id AND rating_key=parents.key"
	if store.DialectOf(s.db) == store.Postgres {
		parents = `SELECT CAST(value->>0 AS BIGINT),CAST(value->>1 AS BIGINT),CAST(value->>2 AS BIGINT),
			CAST(value->>3 AS BIGINT),CAST(value->>4 AS BIGINT) FROM json_array_elements(CAST(? AS JSON))`
		watchRows = "LEFT JOIN LATERAL (SELECT * FROM state_watch WHERE user_id=viewer.id AND rating_key=parents.key LIMIT 1) direct_watch ON true"
	}
	parentStamps := make(map[core.RatingKey]int64)
	{
		q := `WITH parents(key,lo,hi,is_parent,is_pending) AS (` + parents + `),viewer(id) AS (SELECT CAST(? AS BIGINT))
			SELECT parents.key,COALESCE(view_offset_ns,0),COALESCE(duration_ns,0),COALESCE(view_count,0),COALESCE(last_viewed_at,0),
			COALESCE(user_rating,0),COALESCE(updated_at,0),COALESCE(counted,0),COALESCE(watch_at,0),COALESCE(rating_at,0),
			COALESCE(reading_locator,''),COALESCE(reading_fraction,0),COALESCE(reading_label,''),COALESCE(reading_observed_at,0),
			COALESCE(reading_updated_at,0),COALESCE(listening_completions,''),
			CASE WHEN is_parent=1 AND (COALESCE(last_viewed_at,0)=0 OR is_pending=1) THEN ` + parentViewedStampSQL + ` ELSE 0 END
			FROM parents CROSS JOIN viewer ` + watchRows
		rows, err := store.QueryRead(ctx, store.CatalogueReader(ctx, s.db), q, string(encoded), userID)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var ws core.WatchStatus
			var key, off, dur, last, upd, watch, rated, inherited int64
			var wasCounted int
			var readLoc, readLabel, listeningCompletions string
			var readFrac float64
			var readObs, readUpd int64
			if err := rows.Scan(&key, &off, &dur, &ws.ViewCount, &last, &ws.UserRating, &upd, &wasCounted, &watch, &rated,
				&readLoc, &readFrac, &readLabel, &readObs, &readUpd, &listeningCompletions, &inherited); err != nil {
				rows.Close()
				return nil, err
			}
			ws.Key = core.RatingKey(key)
			if inherited != 0 {
				parentStamps[ws.Key] = inherited
			}
			if _, ok := pending[ws.Key]; ok {
				saved[ws.Key] = row{counted: wasCounted != 0, watchAt: unixTime(watch), listeningCompletions: listeningCompletions}
			}
			ws.LastRatedAt = unixTime(rated)
			ws.ViewOffset = time.Duration(off)
			ws.Duration = time.Duration(dur)
			ws.Reading = scanReading(readLoc, readFrac, readLabel, readObs, readUpd)
			ws.LastViewedAt = unixTime(last)
			if upd > 0 {
				ws.UpdatedAt = time.Unix(0, upd).UTC()
			}
			out[ws.Key] = ws
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	for k, w := range pending {
		cur := saved[k]
		cur.ws = out[k]
		out[k] = overlayWatchActions(cur, w, s.ResumeAfter())
	}
	for key, stamp := range parentStamps {
		if status := out[key]; status.LastViewedAt.IsZero() {
			status.LastViewedAt = unixTime(stamp)
			out[key] = status
		}
	}
	return out, nil
}

// PageUserData reads watch progress and the page's favorite, not-interested
// and watchlist flags in one query. Keys the caller has not authorized must
// not be passed in.
func (s *State) PageUserData(ctx context.Context, userID int64, keys []core.RatingKey) (map[core.RatingKey]core.WatchStatus, error) {
	var pending map[core.RatingKey]pendingWrite
	if s != nil && s.pending != nil {
		pending = s.pending.snapshot(userID, keys)
	}
	out := make(map[core.RatingKey]core.WatchStatus, len(keys))
	saved := make(map[core.RatingKey]row, len(pending))
	for _, key := range keys {
		out[key] = core.WatchStatus{Key: key}
	}
	if s == nil || s.db == nil || userID <= 0 || len(keys) == 0 {
		return out, nil
	}
	{
		var b strings.Builder
		args := make([]any, 0, 9)
		numeric := make([]int64, len(keys))
		text := make([]string, len(keys))
		for n, k := range keys {
			numeric[n] = int64(k)
			text[n] = k.String()
		}
		nums, _ := json.Marshal(numeric)
		texts, _ := json.Marshal(text)
		writeIn := func(prefix string, asText bool, extra ...any) {
			b.WriteString(prefix)
			args = append(args, extra...)
			source := "SELECT value FROM json_each(?)"
			data := string(nums)
			if asText {
				data = string(texts)
			}
			if store.DialectOf(s.db) == store.Postgres {
				source = "SELECT CAST(value AS BIGINT) FROM json_array_elements_text(CAST(? AS JSON))"
				if asText {
					source = "SELECT value FROM json_array_elements_text(CAST(? AS JSON))"
				}
			}
			b.WriteString(source)
			b.WriteByte(')')
			args = append(args, data)
		}

		writeIn(`SELECT 'w', rating_key, view_offset_ns, duration_ns, view_count, last_viewed_at, user_rating, updated_at, counted, watch_at, rating_at, reading_locator, reading_fraction, reading_label, reading_observed_at, reading_updated_at, listening_completions FROM state_watch WHERE user_id=? AND rating_key IN (`, false, userID)
		// Rating keys are kind*10^15 plus a payload, so they do not fit in
		// PostgreSQL INTEGER (int4). SQLite INTEGER is already 64-bit;
		// BIGINT keeps both engines on that width.
		writeIn(` UNION ALL SELECT 'f', CAST(subject_id AS BIGINT), 0, 0, 0, 0, 0, 0, 0, 0, 0, '', 0.0, '', 0, 0, '' FROM favorites_items WHERE viewer_id=? AND kind=? AND subject_id IN (`, true, userID, "title")
		writeIn(` UNION ALL SELECT 'n', CAST(title_key AS BIGINT), 0, 0, 0, 0, 0, 0, 0, 0, 0, '', 0.0, '', 0, 0, '' FROM notinterested_titles WHERE viewer_id=? AND title_key IN (`, true, userID)
		writeIn(` UNION ALL SELECT 'l', item_key, 0, 0, 0, 0, 0, 0, 0, 0, 0, '', 0.0, '', 0, 0, '' FROM watchlist_items WHERE user_id=? AND item_key IN (`, false, userID)
		rows, err := store.QueryRead(ctx, store.CatalogueReader(ctx, s.db), b.String(), args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var kind string
			var key, off, dur, last, upd, watch, rated int64
			var views int
			var wasCounted int
			var rating float64
			var readLoc, readLabel, listeningCompletions string
			var readFrac float64
			var readObs, readUpd int64
			if err := rows.Scan(&kind, &key, &off, &dur, &views, &last, &rating, &upd, &wasCounted, &watch, &rated,
				&readLoc, &readFrac, &readLabel, &readObs, &readUpd, &listeningCompletions); err != nil {
				rows.Close()
				return nil, err
			}
			status := out[core.RatingKey(key)]
			status.Key = core.RatingKey(key)
			switch kind {
			case "w":
				if _, ok := pending[status.Key]; ok {
					saved[status.Key] = row{counted: wasCounted != 0, watchAt: unixTime(watch), listeningCompletions: listeningCompletions}
				}
				status.LastRatedAt = unixTime(rated)
				status.ViewOffset = time.Duration(off)
				status.Duration = time.Duration(dur)
				status.ViewCount = views
				status.UserRating = rating
				status.Reading = scanReading(readLoc, readFrac, readLabel, readObs, readUpd)
				status.LastViewedAt = unixTime(last)
				if upd > 0 {
					status.UpdatedAt = time.Unix(0, upd).UTC()
				}
			case "f":
				status.IsFavorite = true
			case "n":
				status.IsNotInterested = true
			case "l":
				status.InWatchlist = true
			}
			out[status.Key] = status
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	for k, w := range pending {
		cur := saved[k]
		cur.ws = out[k]
		out[k] = overlayWatchActions(cur, w, s.ResumeAfter())
	}
	return out, nil
}

// update runs one read-modify-write of watch rows: fn mutates the loaded
// row and reports whether to log history (and whether that history entry is
// a completion). The rows and history are written in one transaction. When
// another node changes a row or PostgreSQL aborts a conflicting transaction,
// the transaction is re-run from fresh reads, so fn must be safe to call again.
// The caller emits events after the lock is released (subscribers may call
// back into State).
func (s *State) update(ctx context.Context, userID int64, keys []core.RatingKey, fn func(cur *row, now time.Time) (logHistory, completed bool, evs []Event)) error {
	return s.updateAt(ctx, userID, keys, time.Time{}, fn)
}

type rowChange func(cur *row, now time.Time) (logHistory, completed bool, evs []Event)

// updateAt is update at a given time (zero: now).
func (s *State) updateAt(ctx context.Context, userID int64, keys []core.RatingKey, at time.Time, fn rowChange) error {
	return s.updateRows(ctx, userID, keys, at, fn, false)
}

func (s *State) updateWatchAt(ctx context.Context, userID int64, keys []core.RatingKey, at time.Time, fn rowChange) error {
	return s.updateRows(ctx, userID, keys, at, fn, true)
}

func (s *State) updateRows(ctx context.Context, userID int64, keys []core.RatingKey, at time.Time, fn rowChange, ordered bool) error {
	if err := s.lockWrites(ctx); err != nil {
		return err
	}
	now := at.UTC()
	if at.IsZero() {
		now = s.now().UTC()
	}
	var preceding, events []Event
	var err error
	if ordered && s.pending != nil {
		var through time.Time
		preceding, through, err = s.foldPendingWatchLocked(ctx, userID, keys)
		if at.IsZero() && through.After(now) {
			now = through
		}
	}
	if err == nil {
		events, err = s.writeRowsLocked(ctx, userID, keys, now, fn)
	}
	s.unlockWrites()
	if err != nil {
		// Predecessors have their own commits even when acceptance fails.
		s.publishWatchEvents(ctx, preceding, false)
		return err
	}
	s.publishWatchEvents(ctx, append(preceding, events...), true)
	return nil
}

func (s *State) writeRowsLocked(ctx context.Context, userID int64, keys []core.RatingKey, now time.Time, fn rowChange) ([]Event, error) {
	var events []Event
	var err error
	for attempt := 0; attempt < maxUpdateAttempts; attempt++ {
		events, err = s.updateTx(ctx, userID, keys, now, fn)
		if !retryWatchUpdate(err) {
			break
		}
	}
	if err != nil {
		return nil, err
	}
	if events != nil {
		s.gen.Add(1)
	}
	queryStats := store.CarryQueryStats(context.Background(), ctx)
	for i := range events {
		events[i].Origin = originFrom(ctx)
		if events[i].Kind == EventScrobble || events[i].Kind == EventUnscrobble {
			events[i].queryStats = queryStats
		}
	}
	return events, nil
}

func (s *State) publishWatchEvents(ctx context.Context, events []Event, deferAccepted bool) {
	if deferred, ok := ctx.Value(acceptedEventsKey{}).(*[]Event); ok && deferAccepted {
		*deferred = append(*deferred, events...)
		return
	}
	s.dispatchWatchEvents(ctx, events, false)
}

func retryWatchUpdate(err error) bool {
	if errors.Is(err, errConflict) {
		return true
	}
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (pgErr.Code == "40P01" || pgErr.Code == "40001")
}

func (s *State) lockWrites(ctx context.Context) error {
	select {
	case s.wmu <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *State) unlockWrites() { <-s.wmu }

func (s *State) updateTx(ctx context.Context, userID int64, keys []core.RatingKey, now time.Time, fn func(cur *row, now time.Time) (bool, bool, []Event)) ([]Event, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	watchWriteBegan(ctx)
	if s.requireViewer {
		query := `SELECT id FROM auth_users WHERE id=?`
		if store.DialectOf(s.db) == store.Postgres {
			// Lifecycle takes an exclusive lock before moving/deleting data.
			query += ` FOR KEY SHARE`
		}
		var id int64
		err := tx.QueryRowContext(ctx, query, userID).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, core.ErrUnauthorized
		}
		if err != nil {
			return nil, err
		}
	}
	if receipt, ok := ctx.Value(progressReceiptKey{}).(func(*sql.Tx) error); ok {
		if err := receipt(tx); err != nil {
			return nil, err
		}
	}
	var events []Event
	for _, key := range keys {
		requested := key
		if s.resolveTitleAlias != nil && key.Allocated() {
			key, err = s.resolveTitleAlias(ctx, tx, key)
			if err != nil {
				return nil, err
			}
		}
		cur, err := loadTx(ctx, tx, userID, key)
		if err != nil {
			return nil, err
		}
		loaded := cur
		logHistory, completed, evs := fn(&cur, now)
		if cur.skipSave {
			continue
		}
		if err := saveTx(ctx, tx, userID, cur); err != nil {
			return nil, err
		}
		if cur.restoreReadingContinue {
			if err := restoreContinue(ctx, tx, userID, key); err != nil {
				return nil, err
			}
		}
		if err := s.reviseListingTx(ctx, tx, userID, loaded, cur); err != nil {
			return nil, err
		}
		if events == nil {
			events = make([]Event, 0, len(evs))
		}
		if logHistory {
			if err := addHistoryTx(ctx, tx, userID, key, now, completed); err != nil {
				return nil, err
			}
		}
		if key != requested {
			for i := range evs {
				if evs[i].Key == requested {
					evs[i].Key = key
				}
			}
		}
		events = append(events, evs...)
	}
	if events == nil {
		return nil, nil // every update was rejected by its ordering check
	}
	if err := s.journalEvents(ctx, tx, events, false); err != nil {
		return nil, err
	}
	return events, tx.Commit()
}

func loadTx(ctx context.Context, tx *sql.Tx, userID int64, key core.RatingKey) (row, error) {
	r := row{ws: core.WatchStatus{Key: key}}
	var off, dur, last, upd, watchAt, ratingAt int64
	var counted int
	var readLoc, readLabel string
	var readFrac float64
	var readObs, readUpd, readingActionAt int64
	err := tx.QueryRowContext(ctx, `SELECT view_offset_ns, duration_ns, view_count, counted, last_viewed_at, user_rating, updated_at, version, watch_at, rating_at,
		reading_locator, reading_fraction, reading_label, reading_observed_at, reading_updated_at, listening_completions, reading_action_at, reading_client_observed_at
		FROM state_watch WHERE user_id=? AND rating_key=?`, userID, int64(key)).
		Scan(&off, &dur, &r.ws.ViewCount, &counted, &last, &r.ws.UserRating, &upd, &r.version, &watchAt, &ratingAt,
			&readLoc, &readFrac, &readLabel, &readObs, &readUpd, &r.listeningCompletions, &readingActionAt, &r.readingClientObservedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return r, nil
	}
	if err != nil {
		return r, err
	}
	r.exists = true
	r.readingActionAt = unixTime(readingActionAt)
	r.ws.ViewOffset = time.Duration(off)
	r.ws.Duration = time.Duration(dur)
	r.counted = counted != 0
	r.ws.Reading = scanReading(readLoc, readFrac, readLabel, readObs, readUpd)
	r.ws.LastViewedAt = unixTime(last)
	if upd > 0 {
		r.ws.UpdatedAt = time.Unix(0, upd).UTC()
	}
	r.watchAt = unixTime(watchAt)
	r.ratingAt = unixTime(ratingAt)
	r.ws.LastRatedAt = r.ratingAt
	return r, nil
}

func unixNano(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

func unixTime(ns int64) time.Time {
	if ns == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns).UTC()
}

// Progress records a timeline update. state is Plex's timeline state
// ("playing", "paused", "stopped", "buffering"). See the package doc for the
// 5% start and 90% completion rules. A duration of 0 keeps the previously known duration; with no
// known duration a positive offset can be kept as a resume point and nothing is
// marked watched by progress alone.
//
// On a clustered node a Progress the database cannot take within a short
// timeout is held and written later (see Options.Availability); it then
// returns nil.
func (s *State) Progress(ctx context.Context, userID int64, key core.RatingKey, offset, duration time.Duration, state string) error {
	_, err := s.submitProgress(ctx, userID, key, offset, duration, state)
	return err
}

func (s *State) submitProgress(ctx context.Context, userID int64, key core.RatingKey, offset, duration time.Duration, state string) (bool, error) {
	if frontend.TimelineStored(ctx) {
		return false, nil
	}
	w := progressWrite{offset: max(0, offset), duration: duration, state: state, origin: originFrom(ctx), skipResume: s.shouldSkipResume(ctx, key), discAuthored: core.DiscNavigation(ctx)}
	w.timelineState = frontend.TimelineStatus(ctx)
	if s.pending != nil {
		w.attribution = store.CaptureQueryAttribution(ctx)
		return s.pending.put(progressKey{userID, key}, pendingWrite{kind: watchProgress, progress: w})
	}
	if s.progress == nil {
		err := s.progressAt(ctx, userID, key, w)
		return err == nil, err
	}
	w.at = s.now()
	_, err := s.progress.Write(ctx, progressKey{userID, key}, w)
	return err == nil, err
}

// LegacyProgress stores the position reported by Plex's /:/progress endpoint.
// This endpoint updates a resume point independently of a playback session:
// even a position beyond the media duration must not count a completed view.
func (s *State) LegacyProgress(ctx context.Context, userID int64, key core.RatingKey, offset time.Duration) error {
	return s.Progress(ctx, userID, key, offset, 0, "progress")
}

// progressAt applies one timeline update (at zero: now).
func (s *State) progressAt(ctx context.Context, userID int64, key core.RatingKey, w progressWrite) error {
	ctx = WithOrigin(ctx, w.origin)
	w.skipResume = w.skipResume || s.shouldSkipResume(ctx, key)
	return s.updateWatchAt(ctx, userID, []core.RatingKey{key}, w.at, s.progressChange(ctx, userID, key, w))
}

func (s *State) progressChange(ctx context.Context, userID int64, key core.RatingKey, w progressWrite) rowChange {
	if w.explicit() {
		return s.explicitProgressChange(ctx, userID, key, w)
	}
	return func(cur *row, now time.Time) (bool, bool, []Event) {
		if w.offline != nil {
			*w.offlineResult = frontend.TimelinePersistenceResult{
				PlaybackState: "ignore", ViewOffset: cur.ws.ViewOffset, ViewCount: cur.ws.ViewCount,
			}
			if staleOfflineProgress(cur, now) {
				cur.skipSave = true
				return false, false, nil
			}
		} else if !w.at.IsZero() && watchWriteStale(ctx, now, cur.watchAt) {
			cur.skipSave = true
			return false, false, nil
		}
		before := cur.ws.ViewOffset
		effect := reduceWatchAction(cur, w, now, s.ResumeAfter())
		if !effect.applied {
			return false, false, nil
		}
		offset, frac := effect.offset, effect.fraction
		completed, started := effect.completed, effect.started
		if w.state == "progress" {
			duration := cur.ws.Duration
			if w.duration > 0 {
				duration = w.duration
			}
			if duration > 0 {
				frac = min(max(float64(offset)/float64(duration), 0), 1)
			}
			return false, false, []Event{{Kind: EventProgress, UserID: userID, Key: cur.ws.Key,
				Offset: offset, HasOffset: !w.origin.TimelinePositionOmitted, Duration: duration, Fraction: frac, State: w.state, At: now,
				ResumeSet: !w.skipResume && cur.ws.ViewOffset != before, Resume: cur.ws.ViewOffset}}
		}

		if w.offline != nil {
			mode := "progress"
			if completed {
				mode = "complete"
			}
			*w.offlineResult = frontend.TimelinePersistenceResult{
				PlaybackState: mode, ViewOffset: cur.ws.ViewOffset, ViewCount: cur.ws.ViewCount,
				Changed: true, Completed: completed,
			}
		}
		evFrac := frac
		if completed {
			evFrac = 1
		}
		ev := Event{Kind: EventProgress, UserID: userID, Key: cur.ws.Key, Offset: offset, HasOffset: !w.origin.TimelinePositionOmitted, Duration: cur.ws.Duration,
			Fraction: evFrac, State: w.state, Completed: completed, At: now, Offline: w.offline != nil}
		ev.ResumeSet, ev.Resume = !completed && cur.ws.ViewOffset != before, cur.ws.ViewOffset
		evs := []Event{ev}
		if completed {
			ev.Kind = EventCompleted
			evs = append(evs, ev)
		}
		// History: a completion logs a completed entry; the first
		// meaningful progress of a viewing logs a "started" entry.
		return completed || started, completed, evs
	}
}

// Scrobble marks an item watched: view count increments, offset clears.
func (s *State) Scrobble(ctx context.Context, userID int64, key core.RatingKey) error {
	if s.pending != nil {
		return s.queueWatchMark(ctx, userID, key, true, false)
	}
	return s.ScrobbleMany(ctx, userID, []core.RatingKey{key})
}

// ScrobbleMany marks several items watched in one transaction — the Plex
// front end expands a show or season scrobble into its episode keys and
// calls this. Each key gets a history entry and an EventScrobble.
func (s *State) ScrobbleMany(ctx context.Context, userID int64, keys []core.RatingKey) error {
	return s.scrobbleManyAt(ctx, userID, keys, time.Time{})
}
func (s *State) scrobbleManyAt(ctx context.Context, userID int64, keys []core.RatingKey, at time.Time) error {
	ctx = context.WithValue(ctx, historyScrobbleKey{}, true)
	return s.updateWatchAt(ctx, userID, keys, at, s.markChange(ctx, userID, progressWrite{kind: watchScrobble, at: at}))
}

// Unscrobble marks an item unwatched: view count and offset clear. The
// user's rating and history log are kept (history is a log, not status).
func (s *State) Unscrobble(ctx context.Context, userID int64, key core.RatingKey) error {
	if s.pending != nil {
		return s.queueWatchMark(ctx, userID, key, false, false)
	}
	return s.UnscrobbleMany(ctx, userID, []core.RatingKey{key})
}

// UnscrobbleMany marks several items unwatched in one transaction (show or
// season "mark unwatched").
func (s *State) UnscrobbleMany(ctx context.Context, userID int64, keys []core.RatingKey) error {
	return s.unscrobbleManyAt(ctx, userID, keys, time.Time{})
}
func (s *State) unscrobbleManyAt(ctx context.Context, userID int64, keys []core.RatingKey, at time.Time) error {
	return s.updateWatchAt(ctx, userID, keys, at, s.markChange(ctx, userID, progressWrite{kind: watchUnscrobble, at: at}))
}

func watchMarkEvent(userID int64, key core.RatingKey, now time.Time, played bool) Event {
	ev := Event{Kind: EventUnscrobble, UserID: userID, Key: key, At: now}
	if played {
		ev.Kind, ev.Fraction, ev.Completed = EventScrobble, 1, true
	}
	return ev
}

func (s *State) queueWatchMark(ctx context.Context, userID int64, key core.RatingKey, played, plexTree bool) error {
	kind := watchUnscrobble
	if played {
		kind = watchScrobble
	}
	write := progressWrite{at: s.now().UTC(), origin: originFrom(ctx), publishLocalMark: true, plexTree: plexTree,
		attribution: store.CaptureQueryAttribution(ctx)}
	accepted, err := s.pending.put(progressKey{userID, key}, pendingWrite{kind: kind, progress: write})
	if err == nil && accepted {
		ev := watchMarkEvent(userID, key, write.at, played)
		ev.Origin = write.origin
		ev.queryStats = write.attribution.WithContext(context.Background())
		s.dispatchWatchEvents(ctx, []Event{ev}, true)
	}
	return err
}

func (s *State) markChange(ctx context.Context, userID int64, w progressWrite) rowChange {
	return func(cur *row, now time.Time) (bool, bool, []Event) {
		if !w.at.IsZero() && watchWriteStale(ctx, now, cur.watchAt) {
			cur.skipSave = true
			return false, false, nil
		}
		reduceWatchAction(cur, w, now, 0)
		played := w.kind == watchScrobble
		ev := watchMarkEvent(userID, cur.ws.Key, now, played)
		ev.localMarkPublished = w.publishLocalMark
		if played {
			ev.Duration = cur.ws.Duration
		}
		return played && (!w.plexTree || cur.ws.Key.Kind() == core.KindMovie), played, []Event{ev}
	}
}

// Rate sets the user's rating (0-10; 0 clears it).
func (s *State) Rate(ctx context.Context, userID int64, key core.RatingKey, rating float64) error {
	if rating < 0 || rating > 10 || rating != rating {
		return fmt.Errorf("rating %v out of range 0-10", rating)
	}
	return s.update(ctx, userID, []core.RatingKey{key}, func(cur *row, now time.Time) (bool, bool, []Event) {
		cur.ws.UserRating = rating
		cur.ws.UpdatedAt = now
		cur.ratingAt = now
		return false, false, []Event{{Kind: EventRated, UserID: userID, Key: cur.ws.Key, Rating: rating, At: now}}
	})
}

// WatchSample counts, over at most limit of a viewer's watch-state rows, how
// many are in progress and how many are watched (support diagnostics);
// truncated reports more rows than limit.
func (s *State) WatchSample(ctx context.Context, userID int64, limit int) (sampled, inProgress, watched int, truncated bool, err error) {
	if limit <= 0 {
		limit = 500
	}
	rows, err := s.db.QueryContext(ctx, `SELECT view_offset_ns, view_count FROM state_watch WHERE user_id=? LIMIT ?`, userID, limit+1)
	if err != nil {
		return 0, 0, 0, false, err
	}
	defer rows.Close()
	for rows.Next() {
		if sampled == limit {
			truncated = true
			break
		}
		var offset int64
		var count int
		if err = rows.Scan(&offset, &count); err != nil {
			return 0, 0, 0, false, err
		}
		sampled++
		if offset > 0 {
			inProgress++
		}
		if count > 0 {
			watched++
		}
	}
	return sampled, inProgress, watched, truncated, rows.Err()
}

// PendingKeys are the keys with a watch write for userID that reads overlay
// but the database does not hold yet. A count read from the database alone
// must judge these keys through GetMany or PageUserData.
func (s *State) PendingKeys(userID int64) []core.RatingKey {
	if s == nil || s.pending == nil {
		return nil
	}
	return s.pending.userKeys(userID)
}

// resumableStatus reports whether a merged watch status may appear in
// Continue Watching under the same eligibility rule InProgress applies to
// saved rows in SQL: at or past the owner's threshold, or (without one)
// past a minute or at the started point (5% of a known length). Reading
// progress is judged by its own fraction. Buffered positions are merged
// after the SQL filter, so they must pass this check before they can join
// (or stay in) the list; otherwise a few-seconds buffered update would
// resurrect a stale saved row the SQL already excluded.
func resumableStatus(ws core.WatchStatus, resumeAfter time.Duration) bool {
	if isReadingInProgress(ws.Reading) {
		return true
	}
	if ws.ViewOffset <= 0 {
		return false
	}
	if resumeAfter > 0 {
		return ws.ViewOffset >= resumeAfter
	}
	return core.ResumeEligible(ws.ViewOffset, ws.Duration, 0, true) || (ws.Duration > 0 && core.ResumeEligible(ws.ViewOffset, ws.Duration, 0, false))
}

const nonMovieResumeKey = "(rating_key<1000000000000000 OR rating_key>=2000000000000000)"

func init() {
	store.RegisterAfter("state_resume_series_window", "state")
	store.Register("state_resume_series_window", 1, `CREATE INDEX state_resume_series_recency ON state_watch(user_id,last_viewed_at DESC,updated_at DESC,rating_key)
		WHERE last_viewed_at>0 AND `+nonMovieResumeKey+`;`)
}

// inProgressPageWindow is the resume window a page render reads once. It
// matches the largest window a page shelf asks for (TV Continue Watching).
const inProgressPageWindow = 1000

// InProgress returns items with a resume point, most recently viewed first.
// A bounded page render reads the viewer's window once and every shelf
// takes its prefix of that read.
func (s *State) InProgress(ctx context.Context, userID int64, limit int) ([]core.WatchStatus, error) {
	if limit <= 0 {
		limit = 50
	}
	if !reqmemo.PageSnapshot(ctx) {
		return s.inProgress(ctx, userID, limit, time.Time{}, time.Time{})
	}
	key := fmt.Sprintf("state:in-progress:%p:%d:%d:%d", s, userID, s.ResumeAfter(), core.MovieResumeCutoff(ctx).UnixNano())
	window, _ := reqmemo.Do(ctx, key, func() (*inProgressWindow, error) { return &inProgressWindow{}, nil })
	if window == nil {
		return s.inProgress(ctx, userID, limit, time.Time{}, time.Time{})
	}
	window.mu.Lock()
	defer window.mu.Unlock()
	if !window.read || (window.limit < limit && len(window.statuses) >= window.limit) {
		read := max(limit, inProgressPageWindow)
		statuses, err := s.inProgress(ctx, userID, read, time.Time{}, time.Time{})
		if err != nil {
			return nil, err
		}
		window.read, window.limit, window.statuses = true, read, statuses
	}
	out := slices.Clone(window.statuses[:min(limit, len(window.statuses))])
	for i := range out {
		if out[i].Reading != nil {
			reading := *out[i].Reading
			out[i].Reading = &reading
		}
	}
	return out, nil
}

// inProgressWindow is one page render's read of a viewer's resume points.
type inProgressWindow struct {
	mu       sync.Mutex
	read     bool
	limit    int
	statuses []core.WatchStatus
}

func (s *State) inProgress(ctx context.Context, userID int64, limit int, since, at time.Time) ([]core.WatchStatus, error) {
	if limit <= 0 {
		limit = 50
	}
	var pendingKeys []core.RatingKey
	var pending map[core.RatingKey]pendingWrite
	if s.pending != nil {
		pendingKeys = s.pending.userKeys(userID)
		pending = s.pending.snapshot(userID, pendingKeys)
		if !at.IsZero() {
			for key, write := range pending {
				if write.received.After(at) {
					delete(pending, key)
				}
			}
		}
	}
	// resumable keeps a stored video position only when today's save rules
	// would keep it: at or past the owner's threshold, or (without one) past
	// a minute or at the started point (5% of a known length). Rows saved
	// before those rules still hold offsets of a few seconds; they are
	// filtered here, before LIMIT, so they never push a real resume point
	// off the page. A row with reading progress is judged by its fraction.
	resumable := `(view_offset_ns>60000000000 OR (duration_ns>0 AND view_offset_ns*20>=duration_ns))`
	args := []any{userID}
	if after := s.ResumeAfter(); after > 0 {
		resumable = `view_offset_ns>=?`
		args = append(args, int64(after))
	}
	bounds := ""
	if !at.IsZero() {
		bounds = " AND last_viewed_at>0 AND last_viewed_at>=? AND last_viewed_at<=?"
		args = append(args, since.UnixNano(), at.UnixNano())
	}
	window := limit + len(pending)
	const ordering = " ORDER BY last_viewed_at DESC, updated_at DESC, rating_key ASC LIMIT ?"
	base := `SELECT rating_key, view_offset_ns, duration_ns, view_count, last_viewed_at, user_rating, updated_at,
		reading_locator, reading_fraction, reading_label, reading_observed_at, reading_updated_at
		FROM state_watch
		WHERE user_id=? AND ` + resumeIndexPredicate + ` AND ((view_offset_ns>0 AND (` + resumable + ` OR (reading_locator<>'' AND reading_fraction>0)))
			OR (reading_locator<>'' AND reading_fraction>0 AND reading_fraction<0.98))`
	movieSince := core.MovieResumeCutoff(ctx)
	query, bind := base+bounds+ordering, append(slices.Clone(args), window)
	if at.IsZero() && !movieSince.IsZero() {
		// Each disjoint run can stop after the requested prefix. Older
		// series use their own partial index and do not walk old movies.
		query = "SELECT * FROM (" +
			"SELECT * FROM (" + base + " AND last_viewed_at>0 AND last_viewed_at>=?" + ordering + ") recent UNION ALL " +
			"SELECT * FROM (" + base + " AND last_viewed_at<1000000000" + ordering + ") undated UNION ALL " +
			"SELECT * FROM (" + base + " AND last_viewed_at>0 AND last_viewed_at>=1000000000 AND last_viewed_at<? AND " + nonMovieResumeKey + ordering + ") series" +
			") candidates" + ordering
		stamp := max(movieSince.UnixNano(), int64(time.Second))
		bind = append(slices.Clone(args), stamp, window)
		bind = append(append(bind, args...), window)
		bind = append(append(bind, args...), stamp, window, window)
	}
	rows, err := store.WorkDB(ctx, s.db).QueryContext(ctx, query, bind...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.WatchStatus
	for rows.Next() {
		var ws core.WatchStatus
		var key, off, dur, last, upd int64
		var readLoc, readLabel string
		var readFrac float64
		var readObs, readUpd int64
		if err := rows.Scan(&key, &off, &dur, &ws.ViewCount, &last, &ws.UserRating, &upd,
			&readLoc, &readFrac, &readLabel, &readObs, &readUpd); err != nil {
			return nil, err
		}
		ws.Key = core.RatingKey(key)
		ws.ViewOffset = time.Duration(off)
		ws.Duration = time.Duration(dur)
		ws.Reading = scanReading(readLoc, readFrac, readLabel, readObs, readUpd)
		ws.LastViewedAt = unixTime(last)
		if upd > 0 {
			ws.UpdatedAt = time.Unix(0, upd).UTC()
		}
		out = append(out, ws)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(pending) == 0 {
		return out, nil
	}
	rows.Close()
	current, err := s.getMany(ctx, userID, pendingKeys, pending)
	if err != nil {
		return nil, err
	}
	byKey := make(map[core.RatingKey]core.WatchStatus, len(out)+len(pending))
	for _, ws := range out {
		byKey[ws.Key] = ws
	}
	for k := range pending {
		ws := current[k]
		inWindow := at.IsZero() || (!ws.LastViewedAt.Before(since) && !ws.LastViewedAt.After(at))
		if at.IsZero() && !movieSince.IsZero() && k.Kind() == core.KindMovie && ws.LastViewedAt.Unix() > 0 && ws.LastViewedAt.Before(movieSince) {
			inWindow = false
		}
		if inWindow && resumableStatus(ws, s.ResumeAfter()) {
			byKey[k] = ws
		} else {
			delete(byKey, k)
		}
	}
	out = out[:0]
	for _, ws := range byKey {
		out = append(out, ws)
	}
	sortPendingStatuses(out)
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// History returns all kinds of viewing events, newest first.
func (s *State) History(ctx context.Context, userID int64, since time.Time, limit int) ([]core.HistoryEntry, error) {
	q := core.HistoryQuery{UserID: userID, ViewType: -1, Limit: limit}
	if !since.IsZero() {
		at := since.Unix()
		q.Since = &at
	}
	return s.QueryHistory(ctx, q)
}

// InProgressAny lists distinct keys in progress for any user.
func (s *State) InProgressAny(ctx context.Context) ([]core.RatingKey, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT rating_key FROM state_watch WHERE view_offset_ns>0 OR (reading_locator<>'' AND reading_fraction>0 AND reading_fraction<0.98) ORDER BY rating_key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.RatingKey
	for rows.Next() {
		var k int64
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		out = append(out, core.RatingKey(k))
	}
	return out, rows.Err()
}

// WatchedEpisodes lists watched episode keys (view_count > 0) for userID.
func (s *State) WatchedEpisodes(ctx context.Context, userID int64) ([]core.RatingKey, error) {
	const (
		minEp = int64(core.KindEpisode) * 1_000_000_000_000_000
		maxEp = int64(core.KindEpisode+1)*1_000_000_000_000_000 - 1
	)
	rows, err := s.db.QueryContext(ctx, `SELECT rating_key FROM state_watch
		WHERE user_id=? AND rating_key BETWEEN ? AND ? AND view_count>0 ORDER BY rating_key`,
		userID, minEp, maxEp)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.RatingKey
	for rows.Next() {
		var k int64
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		out = append(out, core.RatingKey(k))
	}
	return out, rows.Err()
}

// WatchedEpisodesOf lists userID's watched episode keys (view_count > 0)
// belonging to shows (TMDB ids). Each show's episodes are one key range of
// the (user_id, rating_key) primary key, so a list page reads only its own
// shows' history, however long the viewer's history is.
func (s *State) WatchedEpisodesOf(ctx context.Context, userID int64, shows []int64) ([]core.RatingKey, error) {
	var ranges [][2]int64
	seen := make(map[int64]bool, len(shows))
	for _, show := range shows {
		if show > 0 && !seen[show] {
			seen[show] = true
			ranges = append(ranges, [2]int64{int64(core.EpisodeKey(show, 0, 0)), int64(core.EpisodeKey(show, 999, 9999))})
		}
	}
	if len(ranges) == 0 {
		return nil, nil
	}
	encoded, _ := json.Marshal(ranges)
	query := `SELECT w.rating_key FROM json_each(?) r CROSS JOIN state_watch w
		WHERE w.user_id=? AND w.view_count>0
		AND w.rating_key BETWEEN json_extract(r.value,'$[0]') AND json_extract(r.value,'$[1]')`
	if store.DialectOf(s.db) == store.Postgres {
		query = `SELECT w.rating_key FROM json_array_elements(CAST(? AS JSON)) r(value)
			CROSS JOIN LATERAL (SELECT rating_key FROM state_watch
			WHERE user_id=? AND view_count>0
			AND rating_key BETWEEN CAST(r.value->>0 AS BIGINT) AND CAST(r.value->>1 AS BIGINT)
			OFFSET 0) w`
	}
	rows, err := s.db.QueryContext(ctx, query, string(encoded), userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.RatingKey
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		out = append(out, key)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.Sort(out)
	return out, nil
}
