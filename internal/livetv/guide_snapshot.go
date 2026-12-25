package livetv

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/store"
	"golang.org/x/sync/semaphore"
)

const (
	virtualGuideRefreshEvery = 30 * time.Second
	virtualGuideRefreshLimit = time.Minute
	virtualGuideIdleWindow   = 15 * time.Minute
)

// errVirtualGuidePreparing marks cold virtual or personal guide snapshots as a
// transient preparation state while keeping core.ErrNotAvailable compatibility.
var errVirtualGuidePreparing = &core.PreparingError{RetryAfter: 2 * time.Second, Err: core.ErrNotAvailable}

type virtualGuideSnapshot struct {
	recipe               string
	built                time.Time
	revision             uint64
	epoch                int64
	channel              Channel
	playbackChannel      Channel
	from, until          time.Time
	raw, playback, guide *compactProgrammes
}

type virtualGuideFlight struct {
	done chan struct{}
	err  error
	// The guide state the flight builds for. A caller joins it only if that
	// state is at least as new as its own (see startChannelPrep).
	epoch    int64
	revision uint64
}

type virtualGuideCache struct {
	mu             sync.RWMutex
	build          snapshotLoadGate
	epoch          int64
	revision       uint64
	lastDemand     time.Time
	ratingBounds   *scheduleRatingBounds
	channelDemand  map[string]time.Time
	timelineDemand map[string]time.Time
	timeline       map[string]*virtualGuideSnapshot
	entries        map[string]*virtualGuideSnapshot
	inflight       map[string]*virtualGuideFlight
	prepOnce       sync.Once
	prepSem        chan struct{}
	wake           chan struct{}
	builds         atomic.Int64 // snapshot builds, for idle-cost checks
}

// snapshotLoadGate serializes builds without making a canceled snapshot read
// wait for the current builder to finish.
type snapshotLoadGate struct {
	once sync.Once
	gate *semaphore.Weighted
}

func (g *snapshotLoadGate) acquire(ctx context.Context) error {
	g.once.Do(func() { g.gate = semaphore.NewWeighted(1) })
	return g.gate.Acquire(ctx, 1)
}

func (g *snapshotLoadGate) release() { g.gate.Release(1) }

func (s *Service) acquirePrepSlot(ctx context.Context) (func(), error) {
	s.virtualGuide.prepOnce.Do(func() {
		s.virtualGuide.prepSem = make(chan struct{}, 2)
	})
	select {
	case s.virtualGuide.prepSem <- struct{}{}:
		return func() { <-s.virtualGuide.prepSem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *Service) waitVirtualGuideInflight() {
	for {
		s.virtualGuide.mu.RLock()
		var flight *virtualGuideFlight
		for _, cur := range s.virtualGuide.inflight {
			flight = cur
			break
		}
		s.virtualGuide.mu.RUnlock()
		if flight == nil {
			return
		}
		<-flight.done
	}
}

func (s *Service) hasLiveActivity() bool {
	s.mu.Lock()
	activeSessions := len(s.sessions) > 0
	s.mu.Unlock()
	if activeSessions {
		return true
	}
	return s.broadcasts.hasActive()
}

func (s *Service) virtualGuideActive(now time.Time) bool {
	if s.hasLiveActivity() {
		return true
	}
	s.virtualGuide.mu.RLock()
	last := s.virtualGuide.lastDemand
	s.virtualGuide.mu.RUnlock()
	return !last.IsZero() && now.Sub(last) < virtualGuideIdleWindow
}

// demandedVirtualChannels filters the live worker's lineup to channels a
// viewer requested recently. Offline builds can still compile a whole lineup.
func (s *Service) demandedVirtualChannels(channels []Channel, now time.Time, timeline bool) []Channel {
	demanded := s.demandedChannelIDs(now, timeline)
	var requested []Channel
	for _, c := range channels {
		if demanded[c.ID] && c.Enabled {
			requested = append(requested, c)
		}
	}
	return requested
}

// demandedChannelIDs is the set of channels viewers asked the guide worker
// for within the idle window, or are watching (timeline excepted).
func (s *Service) demandedChannelIDs(now time.Time, timeline bool) map[string]bool {
	var watching map[string]bool
	if !timeline {
		watching = s.activeWatchedChannels()
	}
	s.virtualGuide.mu.Lock()
	defer s.virtualGuide.mu.Unlock()
	demand := s.virtualGuide.channelDemand
	if timeline {
		demand = s.virtualGuide.timelineDemand
	}
	ids := make(map[string]bool, len(demand)+len(watching))
	for id, last := range demand {
		if now.Sub(last) >= virtualGuideIdleWindow {
			delete(demand, id)
			continue
		}
		ids[id] = true
	}
	for id, ok := range watching {
		if ok {
			ids[id] = true
		}
	}
	return ids
}

// demandedChannels reads, by ID, the enabled channels viewers asked the
// guide worker for, in lineup order. A demand-driven refresh never decodes
// the whole lineup: that snapshot is loaded by the requests that list it,
// so a viewer's request never depends on whether this worker got there
// first.
func (s *Service) demandedChannels(ctx context.Context, now time.Time, timeline bool) ([]Channel, error) {
	ids := slices.Sorted(maps.Keys(s.demandedChannelIDs(now, timeline)))
	if len(ids) == 0 {
		return nil, nil
	}
	byID, err := s.readChannelsByIDs(ctx, ids, make(map[string]Channel, len(ids)))
	if err != nil {
		return nil, err
	}
	out := make([]Channel, 0, len(byID))
	for _, id := range ids {
		if c, ok := byID[id]; ok && c.Enabled {
			out = append(out, c)
		}
	}
	sortChannels(out)
	return out, nil
}

func (s *Service) noteVirtualGuideDemand(id string, timeline bool) {
	now := s.o.Now()
	s.virtualGuide.mu.Lock()
	last := s.virtualGuide.channelDemand[id]
	wakeGuide := last.IsZero() || now.Sub(last) >= virtualGuideIdleWindow
	s.virtualGuide.lastDemand = now
	if s.virtualGuide.channelDemand == nil {
		s.virtualGuide.channelDemand = make(map[string]time.Time)
	}
	s.virtualGuide.channelDemand[id] = now
	if timeline {
		last = s.virtualGuide.timelineDemand[id]
		wakeGuide = wakeGuide || last.IsZero() || now.Sub(last) >= virtualGuideIdleWindow
		if s.virtualGuide.timelineDemand == nil {
			s.virtualGuide.timelineDemand = make(map[string]time.Time)
		}
		s.virtualGuide.timelineDemand[id] = now
	}
	s.virtualGuide.mu.Unlock()
	if wakeGuide {
		s.wakeVirtualGuide()
		s.wakeBreakLoop()
		s.wakePersonalLoop()
	}
}

func (s *Service) evictIdleVirtualGuide(now time.Time) bool {
	if s.hasLiveActivity() {
		return false
	}
	s.virtualGuide.mu.Lock()
	if !s.virtualGuide.lastDemand.IsZero() && now.Sub(s.virtualGuide.lastDemand) < virtualGuideIdleWindow {
		s.virtualGuide.mu.Unlock()
		return false
	}
	evicted := !s.virtualGuide.lastDemand.IsZero()
	if evicted {
		s.virtualGuide.entries = nil
		s.virtualGuide.timeline = nil
		s.virtualGuide.lastDemand = time.Time{}
		s.virtualGuide.channelDemand = nil
		s.virtualGuide.timelineDemand = nil
	}
	s.virtualGuide.mu.Unlock()
	if evicted {
		s.searchVirtualMu.Lock()
		s.searchVirtualSnapshots = nil
		s.searchVirtualMu.Unlock()
	}
	return true
}

func (s *Service) wakeVirtualGuide() {
	if s.virtualGuide.wake != nil {
		select {
		case s.virtualGuide.wake <- struct{}{}:
		default:
		}
	}
}

func (s *Service) virtualGuideLoop() {
	defer s.wg.Done()
	timer := s.newTimer(virtualGuideRefreshEvery)
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	defer timer.Stop()
	for {
		now := s.o.Now()
		if !s.virtualGuideActive(now) {
			s.evictIdleVirtualGuide(now)
			select {
			case <-s.serviceContext().Done():
				return
			case <-s.virtualGuide.wake:
				continue
			}
		}
		s.runGuideRefresh(s.serviceContext(), "guide", s.refreshDemandedVirtualGuide)
		s.virtualGuide.mu.RLock()
		hasTimelineDemand := len(s.virtualGuide.timelineDemand) > 0
		s.virtualGuide.mu.RUnlock()
		if hasTimelineDemand {
			s.runGuideRefresh(s.serviceContext(), "timeline", s.refreshDemandedTimelineGuide)
		}
		timer.Reset(virtualGuideRefreshEvery)
		select {
		case <-s.serviceContext().Done():
			return
		case <-timer.C:
		case <-s.virtualGuide.wake:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		}
	}
}

func (s *Service) runGuideRefresh(parent context.Context, snapshot string, refresh func(context.Context) error) {
	ctx, cancel := context.WithTimeout(parent, virtualGuideRefreshLimit)
	defer cancel()
	context.AfterFunc(ctx, func() {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			s.o.Logger.Warn("Live TV snapshot refresh timed out", "snapshot", snapshot, "limit", virtualGuideRefreshLimit)
		}
	})
	if err := refresh(ctx); err != nil && ctx.Err() == nil {
		if errors.Is(err, context.DeadlineExceeded) {
			s.o.Logger.Warn("Live TV snapshot refresh timed out", "snapshot", snapshot, "error", err)
		} else {
			s.o.Logger.Debug("Live TV snapshot refresh failed", "snapshot", snapshot, "error", err)
		}
	}
}

func (s *Service) publishVirtualGuideEntry(ctx context.Context, id string, epoch int64, entry *virtualGuideSnapshot) {
	published := *entry
	published.epoch = epoch
	s.virtualGuide.mu.Lock()
	if s.virtualGuide.entries == nil {
		s.virtualGuide.entries = map[string]*virtualGuideSnapshot{}
	}
	if epoch > s.virtualGuide.epoch {
		s.virtualGuide.epoch = epoch
	}
	if prior := s.virtualGuide.entries[id]; prior != nil && (prior.epoch > epoch || prior.epoch == epoch && prior.revision > published.revision) {
		// A build for an older guide state finished after a newer one: the
		// newer snapshot stays.
		s.virtualGuide.mu.Unlock()
		return
	}
	s.virtualGuide.entries[id] = &published
	s.virtualGuide.mu.Unlock()
	s.noteGuideWarmed()
	if err := s.indexVirtualSearchSnapshot(ctx, id, &published); err != nil && ctx.Err() == nil {
		s.o.Logger.Warn("virtual guide search index failed", "channel", id, "error", err)
	}
}

func (s *Service) startChannelPrep(c Channel, epoch int64, revision uint64, now time.Time, compiled *guideCompileCache, users []core.User) *virtualGuideFlight {
	lifetime := s.serviceContext()
	s.virtualGuide.mu.Lock()
	prior := s.virtualGuide.inflight[c.ID]
	if prior != nil && (prior.epoch > epoch || prior.epoch == epoch && prior.revision >= revision) {
		s.virtualGuide.mu.Unlock()
		return prior
	}
	// A prep already running for an older guide state cannot satisfy this
	// one (an invalidation came after it started): build again after it.
	if lifetime == nil || lifetime.Err() != nil || !s.hasChannels.Load() {
		s.virtualGuide.mu.Unlock()
		f := &virtualGuideFlight{done: make(chan struct{}), err: context.Canceled}
		close(f.done)
		return f
	}
	if s.virtualGuide.inflight == nil {
		s.virtualGuide.inflight = map[string]*virtualGuideFlight{}
	}
	f := &virtualGuideFlight{done: make(chan struct{}), epoch: epoch, revision: revision}
	s.virtualGuide.inflight[c.ID] = f
	s.virtualGuide.mu.Unlock()

	go func() {
		defer func() {
			s.virtualGuide.mu.Lock()
			if s.virtualGuide.inflight[c.ID] == f {
				delete(s.virtualGuide.inflight, c.ID)
			}
			close(f.done)
			s.virtualGuide.mu.Unlock()
		}()
		if prior != nil {
			select {
			case <-prior.done:
			case <-lifetime.Done():
				f.err = lifetime.Err()
				return
			}
		}
		ctx, cancel := context.WithTimeout(lifetime, virtualGuideRefreshLimit)
		defer cancel()
		f.err = s.warmSingleVirtualChannel(ctx, c, epoch, revision, now, compiled, users)
	}()
	return f
}

func (s *Service) warmSingleVirtualChannel(ctx context.Context, c Channel, epoch int64, revision uint64, now time.Time, compiled *guideCompileCache, preloadedUsers []core.User) error {
	if !s.WorkAllowed() && s.o.PlacedGuide != nil {
		release, err := s.acquirePrepSlot(ctx)
		if err != nil {
			return err
		}
		defer release()
		wire, err := s.o.PlacedGuide(ctx, c.ID)
		if err != nil {
			return err
		}
		s.publishVirtualGuideEntry(ctx, c.ID, epoch, wire.cache(c, revision))
		return nil
	}
	s.ensureChannelReels(ctx, c)
	if err := ctx.Err(); err != nil {
		return err
	}
	var err error
	if c.lengths, err = s.channelLengths(ctx, c.ID, epoch); err != nil {
		return err
	}
	if c.Personal == nil {
		if compiled == nil {
			compiled = &guideCompileCache{}
		}
		recipe, reuse := s.virtualGuideFingerprint(c, now, revision, compiled)
		if reuse {
			s.virtualGuide.mu.RLock()
			prior := s.virtualGuide.entries[c.ID]
			s.virtualGuide.mu.RUnlock()
			if prior != nil {
				updated := *prior
				updated.channel = c
				updated.channel.stripPlan = prior.channel.stripPlan
				updated.playbackChannel = refreshSnapshotMetadata(prior.playbackChannel, c)
				s.publishVirtualGuideEntry(ctx, c.ID, epoch, &updated)
				if shareableGuide(c) {
					compiled.remember(recipe, &updated)
				}
				return nil
			}
		}
	}
	release, err := s.acquirePrepSlot(ctx)
	if err != nil {
		return err
	}
	defer release()

	if c.Personal != nil {
		if err := s.backfillPersonalIndex(ctx); err != nil {
			return err
		}
		users := preloadedUsers
		if users == nil && s.o.Users != nil && s.o.Picker != nil {
			users, err = s.o.Users.Users(ctx)
			if err != nil {
				return err
			}
		}
		for i := range users {
			user := &users[i]
			if s.allowed(ctx, user, c, nil) {
				if err := s.buildPersonal(ctx, s.personalChannel(ctx, c, user), user); err != nil {
					return err
				}
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		s.publishVirtualGuideEntry(ctx, c.ID, epoch, &virtualGuideSnapshot{channel: c, revision: revision, built: now})
		return nil
	}

	if compiled == nil {
		compiled = &guideCompileCache{}
	}
	recipe, reuse := s.virtualGuideFingerprint(c, now, revision, compiled)
	if reuse {
		s.virtualGuide.mu.RLock()
		prior := s.virtualGuide.entries[c.ID]
		s.virtualGuide.mu.RUnlock()
		if prior != nil {
			updated := *prior
			updated.channel = c
			updated.channel.stripPlan = prior.channel.stripPlan
			updated.playbackChannel = refreshSnapshotMetadata(prior.playbackChannel, c)
			s.publishVirtualGuideEntry(ctx, c.ID, epoch, &updated)
			if shareableGuide(c) {
				compiled.remember(recipe, &updated)
			}
			return nil
		}
	}
	entry, err := s.buildVirtualGuideSnapshot(ctx, c, now, revision, compiled)
	if err != nil {
		return err
	}
	s.publishVirtualGuideEntry(ctx, c.ID, epoch, entry)
	return nil
}

func (s *Service) refreshDemandedVirtualGuide(ctx context.Context) error {
	return s.buildVirtualGuide(ctx, true)
}

func (s *Service) buildVirtualGuide(ctx context.Context, demandedOnly bool) error {
	if !s.WorkAllowed() {
		return nil
	}
	if err := s.virtualGuide.build.acquire(ctx); err != nil {
		return err
	}
	defer s.virtualGuide.build.release()
	// Every refresh requested before this build has already advanced the
	// revision it stamps (guideRevision).
	revision := s.guideRevision()
	started := time.Now()
	var epoch int64
	if err := s.o.DB.QueryRowContext(ctx, `SELECT generation FROM livetv_channel_epoch WHERE id=1`).Scan(&epoch); err != nil {
		return err
	}
	now := s.o.Now()
	var cs []Channel
	var err error
	if demandedOnly {
		cs, err = s.demandedChannels(ctx, now, false)
	} else {
		cs, _, err = s.channelSnapshot(ctx)
	}
	if err != nil {
		return err
	}
	var users []core.User
	hasPersonal := false
	for _, c := range cs {
		if c.Kind == "virtual" && c.Personal != nil {
			hasPersonal = true
			break
		}
	}
	if hasPersonal && s.o.Users != nil && s.o.Picker != nil {
		users, err = s.o.Users.Users(ctx)
		if err != nil {
			return err
		}
	}
	s.virtualGuide.mu.Lock()
	s.virtualGuide.epoch = epoch
	if s.virtualGuide.entries == nil {
		s.virtualGuide.entries = map[string]*virtualGuideSnapshot{}
	}
	s.virtualGuide.mu.Unlock()
	var seenMu sync.Mutex
	seen := map[string]bool{}
	expected := map[string]bool{}
	compiled := &guideCompileCache{}
	warm := func(c Channel) error {
		// Share the same per-channel flight with a tune arriving during a
		// refresh, rather than building its snapshot twice.
		if s.serviceContext() == nil {
			// Offline callers have no service lifetime for asynchronous prep.
			if err := s.warmSingleVirtualChannel(ctx, c, epoch, revision, now, compiled, users); err != nil {
				return err
			}
		} else {
			flight := s.startChannelPrep(c, epoch, revision, now, compiled, users)
			select {
			case <-flight.done:
				if flight.err != nil {
					return flight.err
				}
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		seenMu.Lock()
		seen[c.ID] = true
		seenMu.Unlock()
		return nil
	}
	jobs := make(chan Channel, len(cs))
	for _, c := range cs {
		if c.Kind == "virtual" {
			expected[c.ID] = true
			jobs <- c
		}
	}
	close(jobs)
	var workers sync.WaitGroup
	var failureMu sync.Mutex
	var failures []error
	// A slow channel cannot serialize every other channel's first guide, and
	// large lineups cannot launch unbounded schedule/availability work.
	for range min(2, len(expected)) {
		workers.Go(func() {
			for c := range jobs {
				if ctx.Err() != nil {
					return
				}
				if err := warm(c); err != nil {
					failureMu.Lock()
					failures = append(failures, fmt.Errorf("channel %s: %w", c.ID, err))
					failureMu.Unlock()
				}
			}
		})
	}
	workers.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}
	s.virtualGuide.mu.Lock()
	for id, entry := range s.virtualGuide.entries {
		if !expected[id] && (!demandedOnly || s.virtualGuide.channelDemand[id].IsZero() || entry.epoch != epoch) {
			delete(s.virtualGuide.entries, id)
		}
	}
	s.virtualGuide.mu.Unlock()
	s.o.Logger.Debug("virtual guide snapshots ready", "channels", len(seen), "total", len(expected), "duration", time.Since(started))
	return errors.Join(failures...)
}

// A binary search selects just the requested time range. Request paths never
// expand schedules, gate release availability, or hydrate titles.
func programmeSlice(ps []Programme, from, until time.Time) []Programme {
	first := sort.Search(len(ps), func(i int) bool { return ps[i].End.After(from) })
	last := first + sort.Search(len(ps)-first, func(i int) bool { return !ps[first+i].Start.Before(until) })
	return append([]Programme(nil), ps[first:last]...)
}
func (s *Service) virtualProgrammes(c Channel, from, until time.Time, kind string) []Programme {
	s.virtualGuide.mu.RLock()
	entry := s.virtualGuide.entries[c.ID]
	s.virtualGuide.mu.RUnlock()
	if entry == nil || from.Before(entry.from) || until.After(entry.until) {
		if s.serviceContext() != nil {
			s.noteVirtualGuideDemand(c.ID, false)
		} else {
			s.wakeVirtualGuide()
		}
		return nil
	}
	ps := entry.playback
	if kind == "raw" {
		ps = entry.raw
	}
	if kind == "guide" {
		ps = entry.guide
	}
	out := ps.slice(c.ID, from, until)
	if kind == "guide" {
		s.mu.Lock()
		s.demandReadinessLocked(c.ID, 24*time.Hour)
		s.mu.Unlock()
	}
	return s.readyProgrammes(c, out)
}
func (s *Service) allowedProgramme(ctx context.Context, u *core.User, c Channel, p *Programme) bool {
	if p != nil && p.policyTag != nil {
		return s.allowedOnNow(ctx, u, c, p)
	}
	return s.allowed(ctx, u, c, p)
}

// On Now already loaded its channels. Avoid an extra channel-existence
// query per programme while keeping the same channel and content checks.
func (s *Service) allowedOnNow(ctx context.Context, u *core.User, c Channel, p *Programme) bool {
	if p != nil && p.policyTag != nil {
		tag := p.policyTag
		var lookup func(context.Context, core.RatingKey) (*core.Title, error)
		if tag.catalog {
			lookup = func(context.Context, core.RatingKey) (*core.Title, error) { return tag.title, nil }
		}
		return s.allowedWithLookup(ctx, u, c, p, lookup, false)
	}
	if cached, ok := s.o.Catalog.(interface {
		CachedGet(context.Context, core.RatingKey) (*core.Title, error)
	}); ok {
		return s.allowedWithLookup(ctx, u, c, p, cached.CachedGet, false)
	}
	return s.allowedWithCatalog(ctx, u, c, p)
}

type virtualGuideContextKey struct{}

func entryCoversNow(entry *virtualGuideSnapshot, c Channel, epoch int64, revision uint64, now time.Time) bool {
	if entry == nil || entry.epoch != epoch || entry.revision != revision {
		return false
	}
	if c.Personal == nil && (now.Before(entry.built) || entry.until.Before(now.Add(7*24*time.Hour+time.Hour))) {
		return false
	}
	return true
}

func (s *Service) prepareVirtualChannels(ctx context.Context, missing []Channel, epoch int64, now time.Time) error {
	s.virtualGuide.mu.RLock()
	revision := s.virtualGuide.revision
	s.virtualGuide.mu.RUnlock()
	compiled := &guideCompileCache{}
	flights := make([]*virtualGuideFlight, 0, len(missing))
	for _, c := range missing {
		flights = append(flights, s.startChannelPrep(c, epoch, revision, now, compiled, nil))
	}

	// Callers here need the schedule itself (guide reads, export, tune), so
	// they wait for the build they depend on, bounded only by their own
	// context. Listings and lineup checks never come here: they read the warm
	// snapshots through withWarmVirtual and never wait.
	for _, f := range flights {
		finishWait := perftrace.StartIntentionalWait(ctx)
		select {
		case <-f.done:
			finishWait()
			if f.err != nil {
				return errVirtualGuidePreparing
			}
		case <-ctx.Done():
			finishWait()
			return ctx.Err()
		}
	}
	s.virtualGuide.mu.RLock()
	ready := true
	for _, c := range missing {
		if !entryCoversNow(s.virtualGuide.entries[c.ID], c, epoch, s.virtualGuide.revision, now) {
			ready = false
			break
		}
	}
	s.virtualGuide.mu.RUnlock()
	if !ready {
		return errVirtualGuidePreparing
	}
	return nil
}

// withWarmVirtual returns immediately with whichever virtual channel snapshots
// are already warm and starts background warming for any cold ones. Lineups,
// channel listings and Home's "On Now" shelf need at most the current
// programme, so they must never stall or fail while virtual schedules compile.
func (s *Service) withWarmVirtual(ctx context.Context, cs []Channel) (context.Context, map[string]bool, error) {
	hasVirtual := false
	for _, c := range cs {
		if c.Kind == "virtual" && c.Enabled {
			hasVirtual = true
			break
		}
	}
	if !hasVirtual {
		return ctx, nil, nil
	}
	epoch, checked := ctx.Value(virtualGuideContextKey{}).(int64)
	if !checked {
		if err := s.o.DB.QueryRowContext(ctx, `SELECT generation FROM livetv_channel_epoch WHERE id=1`).Scan(&epoch); err != nil {
			return ctx, nil, err
		}
	}
	now := s.o.Now()
	if s.serviceContext() != nil {
		s.evictIdleVirtualGuide(now)
	}
	s.virtualGuide.mu.RLock()
	revision := s.virtualGuide.revision
	ready := make(map[string]bool)
	var missing []Channel
	for _, c := range cs {
		if c.Kind != "virtual" || !c.Enabled {
			continue
		}
		entry := s.virtualGuide.entries[c.ID]
		ok := entry != nil && entry.epoch == epoch && entry.revision == revision
		if s.serviceContext() != nil {
			ok = entryCoversNow(entry, c, epoch, revision, now)
		}
		if ok {
			ready[c.ID] = true
		} else {
			missing = append(missing, c)
		}
	}
	s.virtualGuide.mu.RUnlock()
	if len(missing) > 0 {
		core.ReportHomeWorkPending(ctx)
	}
	if s.serviceContext() != nil {
		compiled := &guideCompileCache{}
		for _, c := range missing {
			s.startChannelPrep(c, epoch, revision, now, compiled, nil)
		}
		for _, c := range cs {
			if c.Kind == "virtual" && c.Enabled {
				s.noteVirtualGuideDemand(c.ID, false)
			}
		}
	} else if len(missing) > 0 {
		s.wakeVirtualGuide()
	}
	return context.WithValue(ctx, virtualGuideContextKey{}, epoch), ready, nil
}

func (s *Service) withVirtualGuide(ctx context.Context, cs []Channel) (context.Context, error) {
	s.virtualGuide.mu.RLock()
	hasVirtual := len(s.virtualGuide.entries) > 0
	s.virtualGuide.mu.RUnlock()
	needed := len(cs) == 0 && hasVirtual
	for _, c := range cs {
		if c.Kind == "virtual" && c.Enabled {
			needed = true
			break
		}
	}
	if !needed {
		return ctx, nil
	}
	epoch, checked := ctx.Value(virtualGuideContextKey{}).(int64)
	if !checked {
		if err := store.ScanRead(ctx, store.CatalogueReader(ctx, s.o.DB), `SELECT generation FROM livetv_channel_epoch WHERE id=1`, nil, &epoch); err != nil {
			return ctx, err
		}
	}
	now := s.o.Now()
	if s.serviceContext() != nil {
		s.evictIdleVirtualGuide(now)
	}
	s.virtualGuide.mu.RLock()
	var missing []Channel
	ready := len(cs) > 0 || s.virtualGuide.epoch == epoch
	for _, c := range cs {
		if c.Kind == "virtual" && c.Enabled {
			entry := s.virtualGuide.entries[c.ID]
			ok := entry != nil && entry.epoch == epoch && entry.revision == s.virtualGuide.revision
			if s.serviceContext() != nil {
				ok = entryCoversNow(entry, c, epoch, s.virtualGuide.revision, now)
			}
			if !ok {
				ready = false
				missing = append(missing, c)
			}
		}
	}
	s.virtualGuide.mu.RUnlock()
	if s.serviceContext() != nil {
		for _, c := range cs {
			if c.Kind == "virtual" && c.Enabled {
				s.noteVirtualGuideDemand(c.ID, false)
			}
		}
		if !ready && len(missing) > 0 {
			if err := s.prepareVirtualChannels(ctx, missing, epoch, now); err != nil {
				return ctx, err
			}
			ready = true
		}
	}
	if !ready {
		s.wakeVirtualGuide()
		return ctx, errVirtualGuidePreparing
	}
	// Reuse the epoch query within this request, but always check each requested
	// channel: one warm channel cannot grant readiness to a cold neighbour.
	return context.WithValue(ctx, virtualGuideContextKey{}, epoch), nil
}

// refreshVirtualGuideIfWarm updates snapshots when warm or actively demanded,
// and otherwise refreshes only the lightweight decoded channel cache.
func (s *Service) refreshVirtualGuideIfWarm(ctx context.Context) error {
	s.virtualGuide.mu.RLock()
	warm := len(s.virtualGuide.entries) > 0
	s.virtualGuide.mu.RUnlock()
	if (s.serviceContext() == nil && !warm) || (s.serviceContext() != nil && !s.virtualGuideActive(s.o.Now())) {
		_, _, err := s.channelSnapshot(ctx)
		return err
	}
	return s.buildVirtualGuide(ctx, s.serviceContext() != nil)
}

// RequestGuideRefresh marks the snapshots stale at once and leaves the
// rebuild to the demand-driven guide worker. Config saves can use it without
// waiting for catalogue I/O or an in-progress guide build. A cold, idle guide
// stays cold. The invalidation is not left to the worker: a build that ran
// before the worker woke would read the change and then be marked stale by it.
func (s *Service) RequestGuideRefresh() {
	s.invalidateGuide()
	s.wakeVirtualGuide()
}

// guideRevision is the snapshot revision a build stamps. RequestGuideRefresh
// advances it before it returns, so a build that reads it here has applied
// every refresh requested before it, and no refresh requested before it can
// advance it later and mark the build's snapshots stale.
func (s *Service) guideRevision() uint64 {
	s.virtualGuide.mu.Lock()
	defer s.virtualGuide.mu.Unlock()
	return s.virtualGuide.revision
}

func (s *Service) invalidateGuide() (warm bool) {
	s.virtualGuide.mu.Lock()
	defer s.virtualGuide.mu.Unlock()
	s.virtualGuide.revision++
	return len(s.virtualGuide.entries) > 0
}

// RefreshGuide invalidates snapshots and waits for a warm or actively
// demanded guide to rebuild. Viewer reads never call this method.
func (s *Service) RefreshGuide(ctx context.Context) error {
	ctx, done, err := s.admitWork(ctx)
	if err != nil {
		return err
	}
	defer done()
	if !s.Enabled() {
		return ctx.Err()
	}
	warm := s.invalidateGuide()
	if s.recorder != nil {
		s.recorder.Replan()
	}
	if (s.serviceContext() == nil && !warm) || (s.serviceContext() != nil && !s.virtualGuideActive(s.o.Now())) {
		return nil
	}
	return s.buildVirtualGuide(ctx, s.serviceContext() != nil)
}

// SnapshotView selects an existing immutable representation. All Programme
// fields (including source/block provenance) survive the time-indexed read.
type SnapshotView string

const (
	SnapshotRaw      SnapshotView = "raw"
	SnapshotPlayback SnapshotView = "playback"
	SnapshotGuide    SnapshotView = "guide"
	SnapshotTimeline SnapshotView = "timeline"
)

func (s *Service) ProgrammesSnapshot(ctx context.Context, u *core.User, id string, from, until time.Time, view SnapshotView) ([]Programme, error) {
	if !s.Enabled() {
		return nil, core.ErrNotAvailable
	}
	if !until.After(from) || until.Sub(from) > 8*24*time.Hour {
		return nil, fmt.Errorf("invalid snapshot window")
	}
	if view != SnapshotRaw && view != SnapshotPlayback && view != SnapshotGuide && view != SnapshotTimeline {
		return nil, fmt.Errorf("invalid snapshot view")
	}
	ctx, _, err := s.withPolicy(ctx, u)
	if err != nil {
		return nil, err
	}
	if s.serviceContext() != nil {
		s.evictIdleVirtualGuide(s.o.Now())
	}
	s.virtualGuide.mu.RLock()
	entry := s.virtualGuide.entries[id]
	epoch, revision := s.virtualGuide.epoch, s.virtualGuide.revision
	s.virtualGuide.mu.RUnlock()
	requested := entry != nil
	if entry == nil && s.serviceContext() != nil {
		if ch, chErr := s.Channel(ctx, id); chErr == nil && ch.Kind == "virtual" && ch.Enabled {
			requested = true
			if nextCtx, prepErr := s.withVirtualGuide(ctx, []Channel{ch}); prepErr == nil {
				ctx = nextCtx
				s.virtualGuide.mu.RLock()
				entry = s.virtualGuide.entries[id]
				epoch, revision = s.virtualGuide.epoch, s.virtualGuide.revision
				s.virtualGuide.mu.RUnlock()
			}
		}
	}
	extendedTimeline := false
	if view == SnapshotTimeline && entry != nil && entry.channel.Personal == nil && (from.Before(entry.from) || until.After(entry.until)) {
		extendedTimeline = true
		s.virtualGuide.mu.RLock()
		entry = s.virtualGuide.timeline[id]
		epoch, revision = s.virtualGuide.epoch, s.virtualGuide.revision
		s.virtualGuide.mu.RUnlock()
	}
	if entry == nil || (view == SnapshotTimeline && (entry.epoch != epoch || entry.revision != revision)) {
		if s.serviceContext() != nil && requested {
			s.noteVirtualGuideDemand(id, extendedTimeline || view == SnapshotTimeline)
		} else if s.serviceContext() == nil {
			s.wakeVirtualGuide()
		}
		return nil, errVirtualGuidePreparing
	}
	c := s.personalChannel(ctx, entry.channel, u)
	ctx, err = s.withVirtualGuide(ctx, []Channel{c})
	if err != nil {
		return nil, err
	}
	if !extendedTimeline {
		s.virtualGuide.mu.RLock()
		if latest := s.virtualGuide.entries[id]; latest != nil {
			entry = latest
		}
		s.virtualGuide.mu.RUnlock()
	}
	var ps []Programme
	if c.Personal != nil {
		ps, err = s.personalProgrammes(ctx, c, u, from, until)
	} else {
		if from.Before(entry.from) || until.After(entry.until) {
			if s.serviceContext() != nil && view == SnapshotTimeline {
				s.noteVirtualGuideDemand(id, true)
			}
			return nil, errVirtualGuidePreparing
		}
		if view == SnapshotTimeline {
			ps = entry.playback.timelineSlice(c, from, until)
		} else {
			ps = s.virtualProgrammes(c, from, until, string(view))
		}
	}
	if err != nil {
		return nil, err
	}
	out := make([]Programme, 0, len(ps))
	for _, p := range ps {
		if s.allowedProgramme(ctx, u, c, &p) {
			out = append(out, p)
		}
	}
	return out, nil
}

func (s *Service) checkVirtualWindow(c Channel, from, until time.Time) error {
	if c.Kind != "virtual" || c.Personal != nil || !c.Enabled {
		return nil
	}
	s.virtualGuide.mu.RLock()
	entry := s.virtualGuide.entries[c.ID]
	s.virtualGuide.mu.RUnlock()
	if entry == nil || from.Before(entry.from) || until.After(entry.until) {
		if s.serviceContext() != nil {
			s.noteVirtualGuideDemand(c.ID, false)
		} else {
			s.wakeVirtualGuide()
		}
		return errVirtualGuidePreparing
	}
	return nil
}

// The frame planner reuses background availability gating too; polling its
// upcoming window must not turn a large recipe into a continuous SQL sweep.
func (s *Service) plannedChannel(c Channel) Channel {
	s.virtualGuide.mu.RLock()
	entry := s.virtualGuide.entries[c.ID]
	s.virtualGuide.mu.RUnlock()
	if entry != nil && entry.channel.Personal == nil {
		return entry.playbackChannel
	}
	return c
}

func sameProgrammeStorage(a, b []Programme) bool {
	return len(a) == len(b) && (len(a) == 0 || &a[0] == &b[0])
}

func refreshSnapshotMetadata(playback, current Channel) Channel {
	playback.ID = current.ID
	playback.Name = current.Name
	playback.Number = current.Number
	playback.Logo = current.Logo
	playback.LogoMatched = current.LogoMatched
	playback.CustomLogo = current.CustomLogo
	playback.Favorite = current.Favorite
	playback.Enabled = current.Enabled
	playback.Private = current.Private
	playback.PINLocked = current.PINLocked
	playback.PINLockedTitles = current.PINLockedTitles
	playback.Group = current.Group
	playback.CustomGroup = current.CustomGroup
	playback.Health = current.Health
	return playback
}

// virtualGuideTitleFacts reads the facts used by the guide's content policy.
func (s *Service) virtualGuideTitleFacts(ctx context.Context, schedules ...[]Programme) (map[core.RatingKey]*core.Title, error) {
	if s.o.Catalog == nil {
		return nil, nil
	}
	var keys []core.RatingKey
	seen := make(map[core.RatingKey]bool)
	for _, schedule := range schedules {
		for _, p := range schedule {
			key := p.Item.Key
			if key != 0 && !seen[key] {
				keys = append(keys, key)
				seen[key] = true
			}
		}
	}
	facts := make(map[core.RatingKey]*core.Title, len(keys))
	lookup := s.o.Catalog.Get
	if cached, ok := s.o.Catalog.(interface {
		CachedGet(context.Context, core.RatingKey) (*core.Title, error)
		CachedGetMany(context.Context, []core.RatingKey) (map[core.RatingKey]core.Title, error)
	}); ok {
		// A cold guide must not wait for a network refresh for each stored
		// programme. Batch the normal case, then check misses individually
		// because CachedGet also handles aliases and individually pinned titles.
		lookup = cached.CachedGet
		const batchSize = 400
		for start := 0; start < len(keys); start += batchSize {
			batch, err := cached.CachedGetMany(ctx, keys[start:min(start+batchSize, len(keys))])
			if err != nil {
				return nil, err
			}
			for key, title := range batch {
				facts[key] = &title
			}
		}
	}
	for _, key := range keys {
		if facts[key] != nil {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if title, err := lookup(ctx, key); err == nil && title != nil {
			copy := *title
			facts[key] = &copy
		}
	}
	return facts, ctx.Err()
}

// buildVirtualGuideSnapshot compiles one channel without publishing it. A pass
// shares its thread-safe cache across workers, so identical recipes expand once.
func (s *Service) buildVirtualGuideSnapshot(ctx context.Context, c Channel, now time.Time, revision uint64, compiled *guideCompileCache) (*virtualGuideSnapshot, error) {
	return s.buildVirtualSnapshot(ctx, c, now, revision, compiled, false)
}

func (s *Service) buildVirtualSnapshot(ctx context.Context, c Channel, now time.Time, revision uint64, compiled *guideCompileCache, timeline bool) (*virtualGuideSnapshot, error) {
	if compiled == nil {
		compiled = &guideCompileCache{}
	}
	recipe := compiled.fingerprint(s, c, revision, now)
	build := func() (*virtualGuideSnapshot, error) {
		s.virtualGuide.builds.Add(1)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		from, until := now.Add(-24*time.Hour), now.Add(8*24*time.Hour+time.Hour)
		if timeline {
			until = now.Add(28*24*time.Hour + time.Hour)
		}
		gated := s.guideChannel(ctx, c)
		// Attaching immutable plans should not affect the decision to share
		// the raw and graphics render.
		hasGraphics := !reflect.DeepEqual(c, gated)
		start, end, insert := guideScheduleBounds(gated, from, until)
		var err error
		if timeline || hasGraphics {
			gated, err = s.channelStripPlan(ctx, gated, start, end, true)
			if err != nil {
				return nil, err
			}
		}
		if !timeline {
			c, err = s.channelStripPlan(ctx, c, from, until, true)
			if err != nil {
				return nil, err
			}
		}
		if !timeline && !hasGraphics {
			gated = c
		}
		entry := &virtualGuideSnapshot{channel: c, playbackChannel: gated, recipe: recipe, built: now, from: from, until: until, revision: revision}
		rawChannel := c
		if timeline {
			rawChannel = gated
		}
		raw := Schedule(rawChannel, from, until)
		playback, guide := raw, raw
		if !timeline && hasGraphics {
			rundown := Schedule(gated, start, end)
			playback = rundown
			if !start.Equal(from) || !end.Equal(until) {
				playback = programmeSlice(rundown, from, until)
			}
			guide = projectGuide(rundown, gated, from, until, insert)
		}
		type tagIdentity struct {
			key                        core.RatingKey
			rating, enforcement, slate string
		}
		tags := map[tagIdentity]*broadcastPolicyTag{}
		facts, err := s.virtualGuideTitleFacts(ctx, raw, playback, guide)
		if err != nil {
			return nil, err
		}
		for _, ps := range [][]Programme{raw, playback, guide} {
			for i := range ps {
				p := ps[i]
				if p.Item.EnforcementRating == "" && facts[p.Item.Key] != nil {
					t := facts[p.Item.Key]
					p.Item.EnforcementRating = contentrating.EffectiveEnforcement(t.EnforcementRating, t.ContentRating, t.Adult, t.Keywords)
					ps[i].Item.EnforcementRating = p.Item.EnforcementRating
				}
				identity := tagIdentity{p.Item.Key, p.Item.Rating, p.Item.EnforcementRating, p.Item.Slate}
				if tags[identity] == nil {
					tags[identity] = &broadcastPolicyTag{programme: Programme{Item: Item{Key: p.Item.Key, Rating: p.Item.Rating, EnforcementRating: p.Item.EnforcementRating, Slate: p.Item.Slate}}, title: facts[p.Item.Key], catalog: s.o.Catalog != nil}
				}
				ps[i].policyTag = tags[identity]
			}
		}
		items := &compactItemTable{}
		entry.raw = compactProgrammeSlice(c.ID, raw, items)
		entry.playback = entry.raw
		if !sameProgrammeStorage(raw, playback) {
			entry.playback = compactProgrammeSlice(c.ID, playback, items)
		}
		entry.guide = entry.playback
		if !sameProgrammeStorage(playback, guide) {
			entry.guide = compactProgrammeSlice(c.ID, guide, items)
		}
		items.index = nil
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return entry, nil
	}
	if !shareableGuide(c) {
		return build()
	}
	shared, err := compiled.build(ctx, recipe, build)
	if err != nil {
		return nil, err
	}
	if shared.channel.ID == c.ID {
		return shared, nil
	}
	entry := *shared
	entry.channel = c
	entry.channel.stripPlan = shared.channel.stripPlan
	entry.playbackChannel = refreshSnapshotMetadata(shared.playbackChannel, c)
	return &entry, nil
}

// virtualGuideFingerprint makes the skip decision before a build is admitted.
// The stored fingerprint belongs to the immutable snapshot, not lineup epoch.
func (s *Service) virtualGuideFingerprint(c Channel, now time.Time, revision uint64, compiled *guideCompileCache) (string, bool) {
	recipe := compiled.fingerprint(s, c, revision, now)
	s.virtualGuide.mu.RLock()
	prior := s.virtualGuide.entries[c.ID]
	s.virtualGuide.mu.RUnlock()
	return recipe, prior != nil && prior.recipe == recipe && !now.Before(prior.built) && !prior.until.Before(now.Add(8*24*time.Hour))
}

func shareableGuide(c Channel) bool {
	if c.Personal != nil || c.Look != nil || len(c.Clock) > 0 {
		return false
	}
	for _, b := range c.Blocks {
		if b.Breaks != nil {
			return false
		}
	}
	for _, p := range c.Pins {
		if p.Breaks != nil {
			return false
		}
	}
	return true
}
