package livetv

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/lifecycle"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	appAvailabilityLimit = 256
	appAvailabilityAge   = 30 * time.Second
)

type appAudience struct {
	app, rating string
	user        int64
	owner       bool
}

type appAvailabilityRevision struct {
	lineup, policy int64
}

type appAvailabilityInputs struct {
	revision  appAvailabilityRevision
	available bool
}

type appAvailabilityEntry struct {
	revision     appAvailabilityRevision
	check        *appAvailabilityCheck
	checked      time.Time
	availability appAvailability
	// offer is the last answer that was worked out, nil without one.
	offer *liveOffer
	// guideWait marks a selection whose last check met a Live TV guide that
	// was still warming. It is checked again once a guide is published after
	// guideSeen, not on every read.
	guideWait bool
	// channelWait marks a check that left out a channel only because its
	// schedule wasn't ready. It is repeated in the same way.
	channelWait bool
	guideSeen   uint64
}

// coldChannelKey carries a *bool that filterLineup sets when it leaves out a
// channel only because its schedule isn't ready yet.
type coldChannelKey struct{}

func noteColdChannel(ctx context.Context) {
	if left, _ := ctx.Value(coldChannelKey{}).(*bool); left != nil {
		*left = true
	}
}

type appAvailabilityCheck struct {
	done  chan struct{}
	err   error
	asked time.Time
	// hurried and taken are guarded by appAvailabilityCache.mu: somebody waits for
	// it, and a worker has begun it.
	hurried, taken bool
}

type appAvailability struct {
	visible bool
	// pending marks an answer from before the first check.
	pending          bool
	archiveDays      int
	homeIDs          []string
	homeRevision     string
	homeReady        bool
	liveRows         map[string][]homeAiring
	liveHistory      bool
	liveRowsRevision string
}

type appAvailabilityCache struct {
	mu      sync.Mutex
	entries map[appAudience]*appAvailabilityEntry
	// queue holds checks for the worker, in the order requests found them
	// due. It never refuses one: each entry has at most one check, and the
	// entries are capped at appAvailabilityLimit, so it stays that small.
	// awaited holds those that somebody with a page open waits for. They go
	// first, and a second worker takes them beside a check already running.
	queue, awaited []func()
	wake           chan struct{} // capacity 1: the worker has queued checks
	wakeAwaited    chan struct{} // capacity 2: either worker has awaited ones
	// active counts checks queued or running, for AppAvailabilityIdle.
	active lifecycle.Activity
	// guidesWarmed counts published guide snapshots: the event a selection
	// waiting on a warming guide is checked again on.
	guidesWarmed atomic.Uint64
}

// noteGuideWarmed records that a guide finished warming. A Home selection
// that was waiting on a guide is checked again on its next read.
func (s *Service) noteGuideWarmed() {
	s.appAvailability.guidesWarmed.Add(1)
	// Home built while this guide was warming reported it as pending.
	core.HomeWorkSettled()
}

// AppAvailability uses the same channel selection as the guide. A bounded
// background worker updates the per-app, per-viewer flag. Requests only read
// the revision row and cached flag. While the first check for this revision
// is pending, pendingAvailability answers.
func (s *Service) AppAvailability(ctx context.Context, u *core.User) (bool, int) {
	a := s.appAvailabilityFor(ctx, u)
	return a.visible, a.archiveDays
}

const homeChannelLimit = 51 // Home snapshot cap of 50 plus continuation probe.

// HomeOnNow rechecks current admission and airings for the bounded selection
// prepared by the availability worker. The request never builds a lineup.
func (s *Service) HomeOnNow(ctx context.Context, u *core.User, now, until time.Time, limit int) ([]Channel, []Programme, error) {
	snapshot, err := s.homeAvailability(ctx, u)
	if err != nil {
		return nil, nil, err
	}
	ids := snapshot.homeIDs
	return s.OnNowForIDs(ctx, u, now, until, ids[:min(max(limit, 0), len(ids))])
}

// HomeOnNowRevision invalidates persisted Home rows when the worker publishes
// a new selection. A cold or invalidated selection has an empty revision.
func (s *Service) HomeOnNowRevision(ctx context.Context, u *core.User) string {
	return s.appAvailabilityFor(ctx, u).homeRevision
}

// LiveHomeRevision changes when ranked membership or the viewer's stars change.
func (s *Service) LiveHomeRevision(ctx context.Context, u *core.User) string {
	snapshot := s.appAvailabilityFor(ctx, u)
	ids, _ := s.favoriteHomeIDs(ctx, u)
	sums := sha256.Sum256([]byte(strings.Join(ids, "\x00")))
	return snapshot.liveRowsRevision + hex.EncodeToString(sums[:])
}

func (s *Service) appAvailabilityFor(ctx context.Context, u *core.User) appAvailability {
	value, _ := s.cachedAppAvailability(ctx, u)
	return value
}

func (s *Service) homeAvailability(ctx context.Context, u *core.User) (appAvailability, error) {
	value, err := s.cachedAppAvailability(ctx, u)
	if err == nil && value.homePending() && core.LiveApp(ctx) == "plex" && core.HomeWorkObserved(ctx) {
		// Plex reads the Live TV revision before building its shelves. The
		// availability worker can finish during the rest of that build, while
		// the request still holds the pending result from the revision read.
		inputs, readErr := s.appAvailabilityInputs(ctx)
		if readErr == nil {
			cache := &s.appAvailability
			cache.mu.Lock()
			if entry := cache.entries[availabilityAudience(ctx, u)]; entry != nil && entry.revision == inputs.revision {
				value = entry.availability
			}
			cache.mu.Unlock()
		}
	}
	if errors.Is(err, core.ErrPreparing) || err == nil && value.homePending() {
		core.ReportHomeWorkPending(ctx)
		return value, nil
	}
	return value, err
}

// selectionPending reports whether the selection of this app and viewer is being made
// again, or is another than the one with revision already.
func (s *Service) selectionPending(ctx context.Context, u *core.User, revision string) bool {
	key := availabilityAudience(ctx, u)
	now, check, err := s.readAppAvailability(ctx, u, key)
	cache := &s.appAvailability
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if check != nil {
		s.hurryLocked(ctx, appAvailabilityWork{key, cache.entries[key], check, *u})
	}
	if err != nil || check != nil || now.liveRowsRevision != revision {
		return err == nil
	}
	entry := cache.entries[key]
	return entry != nil && entry.guideWait
}

// homePending reports that Home may still get live rows.
func (a appAvailability) homePending() bool { return (a.visible || a.pending) && !a.homeReady }

func (s *Service) cachedAppAvailability(ctx context.Context, u *core.User) (appAvailability, error) {
	if u == nil {
		return appAvailability{}, nil
	}
	key := availabilityAudience(ctx, u)
	return reqmemo.Do(ctx, fmt.Sprintf("livetv-app:%+v", key), func() (appAvailability, error) {
		value, _, err := s.readAppAvailability(ctx, u, key)
		return value, err
	})
}

func availabilityAudience(ctx context.Context, u *core.User) appAudience {
	return appAudience{app: core.LiveApp(ctx), user: u.ID, owner: u.IsOwner, rating: u.MaxContentRating}
}

// WaitForAppAvailability joins the background check for the current app and
// viewer. Request handlers use AppAvailability to read without waiting.
func (s *Service) WaitForAppAvailability(ctx context.Context, u *core.User) error {
	if u == nil {
		return nil
	}
	key := availabilityAudience(ctx, u)
	for {
		_, check, err := s.readAppAvailability(ctx, u, key)
		if check == nil || err != nil {
			return err
		}
		select {
		case <-check.done:
			if check.err != nil && !errors.Is(check.err, core.ErrPreparing) {
				return check.err
			}
		case <-ctx.Done():
			return ctx.Err()
		case <-s.appAvailabilityDone:
			return context.Canceled
		}
	}
}

// homePrepareRetry is how often PrepareHome looks whether a guide that was still
// warming is ready.
const homePrepareRetry = time.Second

// preparedAheadKey marks a question that nobody with a page open asks.
type preparedAheadKey struct{}

// PrepareHome works out which channels u gets on the Home of the app of ctx, so
// that the first page after a start finds them: it does not wait for them, and
// the app shows it without its live rows until Home is opened again.
func (s *Service) PrepareHome(ctx context.Context, u *core.User) error {
	ctx = context.WithValue(ctx, preparedAheadKey{}, true)
	for {
		if err := s.WaitForAppAvailability(ctx, u); err != nil {
			return err
		}
		if value, err := s.cachedAppAvailability(reqmemo.Detach(ctx), u); err != nil || !value.visible || value.homeReady {
			return err
		}
		select {
		case <-time.After(homePrepareRetry):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (s *Service) readAppAvailability(ctx context.Context, u *core.User, key appAudience) (appAvailability, *appAvailabilityCheck, error) {
	inputs, err := s.appAvailabilityInputs(ctx)
	if !inputs.available {
		return appAvailability{}, nil, err
	}
	cache := &s.appAvailability
	cache.mu.Lock()
	entry := cache.entries[key]
	cache.mu.Unlock()
	var last *liveOffer
	if entry == nil && err == nil {
		// Without the saved answer the viewer gets the one without a memory.
		saved, _ := s.loadOffers(ctx, key.app, []int64{u.ID})
		last = saved[u.ID]
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if err != nil {
		if entry != nil {
			last = entry.offer
		}
		return pendingAvailability(u, last), nil, err
	}
	value, check, err := s.readAppAvailabilityLocked(u, key, inputs.revision, last, func(work appAvailabilityWork) {
		cache.enqueueLocked(func() { s.runAvailabilityCheck(ctx, work, nil) })
	})
	if ahead := ctx.Value(preparedAheadKey{}) != nil; check != nil && !ahead && value.homePending() {
		s.hurryLocked(ctx, appAvailabilityWork{key, cache.entries[key], check, *u})
	}
	return value, check, err
}

// hurryLocked puts a check that somebody waits for before those that nobody does, unless
// it has begun. The caller holds the availability lock.
func (s *Service) hurryLocked(ctx context.Context, work appAvailabilityWork) {
	if work.check.hurried || work.check.taken {
		return
	}
	work.check.hurried = true
	cache := &s.appAvailability
	cache.awaited = append(cache.awaited, func() { s.runAvailabilityCheck(ctx, work, nil) })
	select {
	case cache.wakeAwaited <- struct{}{}:
	default:
	}
}

func (s *Service) appAvailabilityInputs(ctx context.Context) (appAvailabilityInputs, error) {
	return reqmemo.Do(ctx, fmt.Sprintf("livetv-app-revision:%p", s), func() (appAvailabilityInputs, error) {
		var in appAvailabilityInputs
		// The cheap existence probe detects the first channel committed by a peer.
		in.available = s.Enabled()
		if !in.available {
			return in, ctx.Err()
		}
		err := s.o.DB.QueryRowContext(ctx, `SELECT c.generation, v.generation
			FROM livetv_channel_epoch c CROSS JOIN viewer_policy_generation v WHERE c.id=1 AND v.id=1`).
			Scan(&in.revision.lineup, &in.revision.policy)
		return in, err
	})
}

type appAvailabilityWork struct {
	key    appAudience
	entry  *appAvailabilityEntry
	check  *appAvailabilityCheck
	viewer core.User
}

// readAppAvailabilityLocked registers the same per-audience check for a single
// reader or a managed user page. The caller holds the availability lock.
func (s *Service) readAppAvailabilityLocked(u *core.User, key appAudience, revision appAvailabilityRevision, last *liveOffer, enqueue func(appAvailabilityWork)) (appAvailability, *appAvailabilityCheck, error) {
	cache := &s.appAvailability

	// The worker takes this same lock for its last dequeue. A read that
	// raced cancellation must not leave work behind after that point.
	if err := s.appAvailabilityContext.Err(); err != nil {
		return appAvailability{}, nil, err
	}
	entry := cache.entries[key]
	if entry == nil || entry.revision != revision {
		if entry != nil {
			last = entry.offer
		}
		pending := pendingAvailability(u, last)
		if entry != nil {
			// The revision moves with every change to a title anywhere. The last
			// selection stays until the new one is there: whoever reads its channels
			// asks for the viewer's rights and the airings of now.
			offered := pending.visible
			pending = entry.availability
			pending.visible, pending.pending = offered, true
		}
		if entry != nil && entry.check != nil {
			return pending, entry.check, nil
		}
		if len(cache.entries) >= appAvailabilityLimit && entry == nil {
			for oldKey, old := range cache.entries {
				if old.check == nil {
					delete(cache.entries, oldKey)
					break
				}
			}
			if len(cache.entries) >= appAvailabilityLimit {
				return pending, nil, core.ErrPreparing
			}
		}
		entry = &appAvailabilityEntry{revision: revision, offer: last, availability: pending}
	}
	// A selection waiting on a warming guide is checked again when a guide
	// is published, never on every read: each check that lands moves the
	// Home revision a request is still building against.
	due := time.Since(entry.checked) >= appAvailabilityAge ||
		(entry.guideWait || entry.channelWait) && cache.guidesWarmed.Load() != entry.guideSeen
	if entry.check == nil && due {
		check := &appAvailabilityCheck{done: make(chan struct{}), asked: time.Now()}
		// The check runs on the availability worker, but the request that
		// found it due started it: its statements are that request's.
		cache.active.Add()
		enqueue(appAvailabilityWork{key: key, entry: entry, check: check, viewer: *u})
		entry.check = check
		cache.entries[key] = entry
	}
	return entry.availability, entry.check, nil
}

func (s *Service) runAvailabilityCheck(requester context.Context, work appAvailabilityWork, batch *appAvailabilityBatch) {
	cache := &s.appAvailability
	cache.mu.Lock()
	// A hurried check is in line twice.
	taken := work.check.taken
	work.check.taken = true
	cache.mu.Unlock()
	if taken {
		return
	}
	defer cache.active.Done()
	if err := s.appAvailabilityContext.Err(); err != nil {
		cache.mu.Lock()
		work.entry.check = nil
		work.check.err = err
		close(work.check.done)
		cache.mu.Unlock()
		return
	}
	s.updateAppAvailability(requester, work.key, work.entry, work.check, &work.viewer, batch)
}

// enqueueLocked hands a check to the worker; the caller holds c.mu.
func (c *appAvailabilityCache) enqueueLocked(work func()) {
	c.queue = append(c.queue, work)
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *appAvailabilityCache) enqueue(work func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.enqueueLocked(work)
}

// next takes the oldest awaited check, else, unless only those are wanted, the oldest
// queued one. It returns nil when there is none.
func (c *appAvailabilityCache) next(onlyAwaited bool) func() {
	c.mu.Lock()
	defer c.mu.Unlock()
	queue := &c.awaited
	if len(*queue) == 0 && !onlyAwaited {
		queue = &c.queue
	}
	if len(*queue) == 0 {
		return nil
	}
	work := (*queue)[0]
	(*queue)[0] = nil
	*queue = (*queue)[1:]
	if len(*queue) == 0 {
		*queue = nil
	}
	return work
}

func (s *Service) updateAppAvailability(requester context.Context, key appAudience, entry *appAvailabilityEntry, check *appAvailabilityCheck, u *core.User, batch *appAvailabilityBatch) {
	base := store.CarryQueryStats(perftrace.WithOrigin(s.appAvailabilityContext, availabilityOrigin), requester)
	ctx, cancel := context.WithTimeout(core.WithLiveApp(base, key.app), 10*time.Second)
	defer cancel()
	if batch != nil {
		ctx = context.WithValue(ctx, appAvailabilityBatchKey{}, batch)
	}
	started := time.Now()
	var stages []any
	stage := func(name string) {
		stages = append(stages, name, time.Since(started).Round(time.Millisecond))
	}
	// A guide published while this check runs may not be in its result.
	warmed := s.appAvailability.guidesWarmed.Load()
	ctx, policy, err := s.withPolicy(ctx, u)
	var homeIDs []string
	var homeReady bool
	var homePartial, livePartial atomic.Bool
	if err == nil && !policy.Disabled {
		now := s.availabilityNow(ctx)
		homeCtx := core.WithHomeWorkPending(ctx, func() { homePartial.Store(true) })
		home, _, homeErr := s.OnNowN(homeCtx, u, now, now.Add(24*time.Hour), homeChannelLimit)
		homeReady = homeErr == nil
		for _, c := range home {
			homeIDs = append(homeIDs, c.ID)
		}
	}

	stage("on_now")
	var channels []Channel
	var coldChannel bool
	if err == nil && !policy.Disabled {
		channels, err = s.AllowedChannels(context.WithValue(ctx, coldChannelKey{}, &coldChannel), u)
	}
	stage("channels_allowed")
	var visible bool
	var offer *liveOffer
	if err == nil {
		visible, offer, err = s.nextOffer(ctx, key.app, u, policy, entry.offer, entry.availability.visible, len(channels) > 0 || len(homeIDs) > 0, coldChannel)
	}
	stage("offer")
	var liveRows map[string][]homeAiring
	var liveHistory bool
	var liveRevision string
	if err == nil && !policy.Disabled && len(channels) > 0 {
		// Ranking warms cold virtual guides too. Rows ranked without them
		// are as incomplete as an On Now selection still waiting on a guide.
		liveCtx := core.WithHomeWorkPending(ctx, func() { livePartial.Store(true) })
		liveRows, liveHistory, _ = s.rankLiveHome(liveCtx, u, channels, s.availabilityNow(ctx), stage)
		if len(liveRows) > 0 && !livePartial.Load() {
			hash := sha256.New()
			fmt.Fprintln(hash, liveHistory)
			for _, kind := range slices.Sorted(maps.Keys(liveRows)) {
				fmt.Fprintln(hash, kind)
				for _, airing := range liveRows[kind] {
					fmt.Fprintln(hash, airing.channel, airing.start.UnixMilli())
				}
			}
			liveRevision = hex.EncodeToString(hash.Sum(nil))
		}
	}
	var archiveDays int
	for _, channel := range channels {
		archiveDays = max(archiveDays, channel.ArchiveDays())
	}
	// A check that met a warming guide leaves the last selection as it is. The
	// first one publishes what it found, but Home built from it reports pending
	// work. Its revisions
	// stay at the cold (empty) value until a check completes, so they move
	// once when the guides are warm, not each time one more guide lands
	// under a request that is still building Home.
	partial := homePartial.Load() || livePartial.Load()
	stage("ranked")
	s.o.Logger.DebugContext(ctx, "Live TV shortlist worked out", append([]any{"app", key.app, "viewer", u.ID, "channels", len(channels), "rows", len(liveRows),
		"a_guide_is_cold", partial, "a_channel_is_cold", coldChannel, "in_line", started.Sub(check.asked).Round(time.Millisecond), "err", err}, stages...)...)
	cache := &s.appAvailability
	// Home built before this check reported it as pending work. Once the
	// result is published, that Home can be built from it.
	var settled bool
	defer func() {
		if settled {
			core.HomeWorkSettled()
		}
	}()
	cache.mu.Lock()
	defer cache.mu.Unlock()
	published := entry.availability
	settled = entry.guideWait || entry.checked.IsZero() && !published.homeReady
	keep := partial && published.homeReady
	entry.check = nil
	check.err = err
	defer close(check.done)
	if err == nil {
		entry.availability.visible = visible
		entry.availability.pending = false
		entry.offer = offer
		entry.availability.archiveDays = archiveDays
	}
	if err == nil && !keep {
		entry.availability.liveRows = liveRows
		entry.availability.liveHistory = liveHistory
		entry.availability.liveRowsRevision = liveRevision
	}
	if homeReady && !keep {
		entry.availability.homeReady = !partial
		entry.availability.homeIDs = homeIDs
		entry.availability.homeRevision = ""
		if len(homeIDs) > 0 {
			if !partial {
				sum := sha256.Sum256([]byte(strings.Join(homeIDs, "\x00")))
				entry.availability.homeRevision = hex.EncodeToString(sum[:])
			}
			entry.availability.visible = true
		}
	}
	entry.guideWait = partial
	entry.channelWait = coldChannel
	entry.guideSeen = warmed
	if entry.guideWait || err == nil || homeReady {
		entry.checked = time.Now()
	}
	// Any check that changes what Home reads also settles it: a Home visit
	// built from the previous selection reported it as pending, and is
	// otherwise reused against the revision this check just moved.
	settled = settled || homeInputsChanged(published, entry.availability)
}

func homeInputsChanged(before, after appAvailability) bool {
	return before.visible != after.visible || before.homeReady != after.homeReady ||
		before.homeRevision != after.homeRevision || before.liveRowsRevision != after.liveRowsRevision
}

// AppAvailabilityIdle returns nil when no availability check is queued or
// running, or a signal closed when the last one finishes.
func (s *Service) AppAvailabilityIdle() <-chan struct{} {
	if s == nil {
		return nil
	}
	return s.appAvailability.active.Idle()
}

// ExpireAppAvailability makes every viewer's availability due for a check
// on its next read, as if appAvailabilityAge had passed. The performance
// harness calls it so a measured request finds the same state at every
// scale, however long its setup took.
func (s *Service) ExpireAppAvailability() {
	if s == nil {
		return
	}
	cache := &s.appAvailability
	cache.mu.Lock()
	for _, entry := range cache.entries {
		entry.checked = time.Time{}
	}
	cache.mu.Unlock()
}

func (s *Service) runAppAvailability() {
	defer close(s.appAvailabilityDone)
	var beside sync.WaitGroup
	beside.Go(func() { s.runAppAvailabilityChecks(true) })
	s.runAppAvailabilityChecks(false)
	beside.Wait()
}

func (s *Service) runAppAvailabilityChecks(onlyAwaited bool) {
	wake := s.appAvailability.wake
	if onlyAwaited {
		wake = nil
	}
	for {
		stopping := false
		select {
		case <-s.appAvailabilityContext.Done():
			stopping = true
		case <-wake:
		case <-s.appAvailability.wakeAwaited:
		}
		// Even if cancellation wins the select, each queued check must
		// signal its waiters and balance its activity count before exit.
		for work := s.appAvailability.next(onlyAwaited); work != nil; work = s.appAvailability.next(onlyAwaited) {
			work()
		}
		if stopping {
			return
		}
	}
}
