package resolver

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const maxLiveSearchResults = 4000

type liveSearchContextKey struct{}

// liveSearch tracks normalized search results arriving from an in-flight
// indexer search for one searchCacheKey. It allows concurrent version-header
// probing (and play-intent VersionSlots renders while a slow straggler indexer
// is still finishing) and concurrent plays to see releases as soon as their
// indexer answers or debrid confirms cache status.
type liveSearch struct {
	mu          sync.Mutex
	key         string
	write       *searchWrite
	req         core.SearchRequest
	all         []core.Release
	byID        map[string]int
	play        []core.Release // Like all, with the copies of a play that still wait for their numbers.
	playByID    map[string]int
	playDone    bool // play has all copies that the sources had.
	rev         uint64
	done        bool
	changed     chan struct{}
	sharePlay   bool
	shareKey    string
	explicit    bool
	markPlay    func()
	started     time.Time
	followers   int
	leaderLeft  bool
	keepRunning bool
	canceled    bool
	cancel      context.CancelFunc
	playAnswer  *searchCacheEntry // Final candidates for matching Auto followers.
	sourceRound *sourceRound
}

func mergeLiveRelease(existing, incoming core.Release) core.Release {
	if len(incoming.DebridCached) == 0 {
		return existing
	}
	merged := existing
	if len(merged.DebridCached) == 0 {
		merged.DebridCached = append([]string(nil), incoming.DebridCached...)
		return merged
	}
	out := append([]string(nil), merged.DebridCached...)
	for _, kind := range incoming.DebridCached {
		if !slices.Contains(out, kind) {
			out = append(out, kind)
		}
	}
	merged.DebridCached = out
	return merged
}

func (ls *liveSearch) mergeLocked(norm []core.Release) {
	ls.all = mergeLiveRows(ls.all, ls.byID, norm)
}

func mergeLiveRows(rows []core.Release, byID map[string]int, norm []core.Release) []core.Release {
	for _, r := range norm {
		if r.ID == "" {
			continue
		}
		if idx, ok := byID[r.ID]; ok {
			rows[idx] = mergeLiveRelease(rows[idx], r)
			continue
		}
		if len(rows) >= maxLiveSearchResults {
			continue
		}
		byID[r.ID] = len(rows)
		rows = append(rows, r)
	}
	return rows
}

// notePlay offers the copies of a play to those who play the same title. They
// check a copy themselves and need no number for it.
func (ls *liveSearch) notePlay(norm []core.Release) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	if ls.done || len(norm) == 0 {
		return
	}
	ls.mergePlayLocked(norm)
	ls.changedLocked()
}

func (ls *liveSearch) mergePlayLocked(norm []core.Release) {
	if ls.playByID == nil {
		ls.play, ls.playByID = slices.Clone(ls.all), maps.Clone(ls.byID)
	}
	ls.play = mergeLiveRows(ls.play, ls.playByID, norm)
}

// endPlay tells those who play that the sources have answered, before the
// numbers are stored: nobody who has tried every copy waits for more. answer is
// the final list, nil if there is none.
func (ls *liveSearch) endPlay(answer *searchCacheEntry) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	if ls.done {
		return
	}
	if answer != nil {
		ls.mergePlayLocked(answer.results)
		if ls.sharePlay {
			ls.playAnswer = answer
		}
	}
	ls.playDone = true
	ls.changedLocked()
}

func (ls *liveSearch) changedLocked() {
	ls.rev++
	close(ls.changed)
	ls.changed = make(chan struct{})
}

// playRowsLocked is what a play may use, numbered or not.
func (ls *liveSearch) playRowsLocked() []core.Release {
	if ls.play != nil {
		return slices.Clone(ls.play)
	}
	return slices.Clone(ls.all)
}

// playSnapshot is snapshot for a play.
func (ls *liveSearch) playSnapshot() (results []core.Release, done bool, changed <-chan struct{}) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	return ls.playRowsLocked(), ls.done || ls.playDone, ls.changed
}

func (ls *liveSearch) add(s *Service, batch []core.Release) {
	if ls == nil || len(batch) == 0 {
		return
	}
	norm := s.normalizeSearchResults(ls.req, slices.Clone(batch))
	ls.publishBatch(s.bgCtx, norm, s.publishSearchParts)
}

// publishBatch gives normalized rows their numbers and offers them to all.
func (ls *liveSearch) publishBatch(ctx context.Context, norm []core.Release, publish func(context.Context, core.RatingKey, []core.Release) bool) {
	if len(norm) == 0 || !publish(ctx, ls.req.ItemKey, norm) {
		return
	}
	ls.mu.Lock()
	if ls.done {
		ls.mu.Unlock()
		return
	}
	ls.mergeLocked(norm)
	// Always bump rev and wake observers even when release IDs were already
	// present: debrid earlyCacheChecks re-emits newly confirmed cached torrents
	// under their existing ID after updating the debrid cache table.
	ls.changedLocked()
	ls.mu.Unlock()
}

func (ls *liveSearch) startedAt() time.Time {
	ls.mu.Lock()
	started := ls.started
	ls.mu.Unlock()
	return started
}

func (ls *liveSearch) setCancel(cancel context.CancelFunc) {
	ls.mu.Lock()
	if !ls.done && !ls.canceled {
		ls.cancel = cancel
	}
	ls.mu.Unlock()
}

func (ls *liveSearch) markKeepRunning() {
	ls.mu.Lock()
	ls.keepRunning = true
	ls.mu.Unlock()
}

func (ls *liveSearch) isCanceled() bool {
	ls.mu.Lock()
	canceled := ls.canceled
	ls.mu.Unlock()
	return canceled
}

func (ls *liveSearch) withPlayPriority(ctx context.Context) context.Context {
	ctx, mark := core.WithExplicitPlayLatch(ctx)
	ls.mu.Lock()
	ls.markPlay = mark
	if ls.explicit {
		mark()
	}
	ls.mu.Unlock()
	return ctx
}

// detachLeader records that the leader stopped waiting. When no follower is
// still waiting and no caller has handed off early, it cancels the underlying
// search and returns true so the leader can join its worker synchronously.
func (ls *liveSearch) detachLeader() bool {
	ls.mu.Lock()
	ls.leaderLeft = true
	shouldCancel := ls.followers == 0 && !ls.keepRunning && !ls.done
	var cancel context.CancelFunc
	if shouldCancel {
		ls.canceled = true
		cancel = ls.cancel
		ls.cancel = nil
	}
	ls.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return shouldCancel
}

// leaveFollower decrements the active follower count and cancels the search
// if the leader already left and no early handoff asked it to keep running.
func (ls *liveSearch) leaveFollower() {
	ls.mu.Lock()
	if ls.followers > 0 {
		ls.followers--
	}
	shouldCancel := ls.leaderLeft && ls.followers == 0 && !ls.keepRunning && !ls.done
	var cancel context.CancelFunc
	if shouldCancel {
		ls.canceled = true
		cancel = ls.cancel
		ls.cancel = nil
	}
	ls.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (ls *liveSearch) snapshot() (results []core.Release, rev uint64, done bool, changed <-chan struct{}) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	if len(ls.all) > 0 {
		results = append([]core.Release(nil), ls.all...)
	}
	return results, ls.rev, ls.done, ls.changed
}

func (s *Service) beginLiveSearch(req core.SearchRequest) *liveSearch {
	ls, _ := s.startLiveSearch(req, false, "", false)
	return ls
}

// startLiveSearch atomically joins or registers a search for ordinary Play.
// Only callers with a matching shareKey join an in-flight Play search so a
// leader's private profile fallback cutoff never truncates a stricter viewer.
func (s *Service) startLiveSearch(req core.SearchRequest, sharePlay bool, shareKey string, explicit bool) (*liveSearch, bool) {
	key := searchCacheKey(req)
	ls := &liveSearch{
		key:       key,
		req:       req,
		byID:      make(map[string]int),
		changed:   make(chan struct{}),
		sharePlay: sharePlay,
		shareKey:  shareKey,
		explicit:  explicit,
		started:   s.now(),
	}
	s.mu.Lock()
	s.liveMu.Lock()
	if prev := s.liveSearches[key]; prev != nil && !prev.write.forgotten {
		prev.mu.Lock()
		compatible := (searchCacheEntry{req: prev.req}).serves(req)
		done := prev.done
		if sharePlay && prev.sharePlay && prev.shareKey == shareKey && compatible && !done && !prev.canceled {
			prev.followers++
			if explicit && !prev.explicit {
				prev.explicit = true
				if prev.markPlay != nil {
					prev.markPlay()
				}
			}
			prev.mu.Unlock()
			s.liveMu.Unlock()
			s.mu.Unlock()
			return prev, true
		}
		if compatible && !done {
			ls.mergeLocked(prev.all)
		}
		prev.mu.Unlock()
	}
	ls.write = s.beginSearchWriteLocked(req)
	if s.liveSearches == nil {
		s.liveSearches = make(map[string]*liveSearch)
	}
	s.liveSearches[key] = ls
	waiters := s.liveWaiters[key]
	delete(s.liveWaiters, key)
	s.liveMu.Unlock()
	s.mu.Unlock()
	for _, w := range waiters {
		close(w)
	}
	return ls, false
}

// finishLiveSearch marks ls complete and removes it from s.liveSearches.
// Callers pass only rows whose Parts were published and write any final cache
// entry first so observers see no gap. Safe to call more than once.
func (s *Service) finishLiveSearch(ls *liveSearch, published []core.Release) {
	if ls == nil {
		return
	}
	s.mu.RLock()
	forgotten := ls.write.forgotten
	s.mu.RUnlock()
	ls.mu.Lock()
	if ls.done {
		ls.mu.Unlock()
		return
	}
	if len(published) > 0 && !forgotten {
		ls.mergeLocked(published)
		if ls.play != nil {
			ls.play = mergeLiveRows(ls.play, ls.playByID, published)
		}
	}
	ls.done = true
	ls.cancel = nil
	ls.rev++
	close(ls.changed)
	ls.mu.Unlock()

	s.liveMu.Lock()
	if s.liveSearches[ls.key] == ls {
		delete(s.liveSearches, ls.key)
	}
	s.liveMu.Unlock()
	s.endSearchWrite(ls.write)
}

func (s *Service) activeLiveSearch(key string) *liveSearch {
	s.liveMu.Lock()
	ls := s.liveSearches[key]
	s.liveMu.Unlock()
	return ls
}

func (s *Service) peekLiveSearch(key string) []core.Release {
	ls := s.activeLiveSearch(key)
	if ls == nil {
		return nil
	}
	res, _, _, _ := ls.snapshot()
	return res
}

func (s *Service) notifyLiveWaiters(key string) {
	s.liveMu.Lock()
	waiters := s.liveWaiters[key]
	delete(s.liveWaiters, key)
	s.liveMu.Unlock()
	for _, w := range waiters {
		close(w)
	}
}

func (s *Service) registerLiveWaiter(key string) (*liveSearch, chan struct{}) {
	s.liveMu.Lock()
	defer s.liveMu.Unlock()
	if ls := s.liveSearches[key]; ls != nil {
		return ls, nil
	}
	w := make(chan struct{})
	if s.liveWaiters == nil {
		s.liveWaiters = make(map[string][]chan struct{})
	}
	s.liveWaiters[key] = append(s.liveWaiters[key], w)
	return nil, w
}

func (s *Service) removeLiveWaiter(key string, w chan struct{}) {
	s.liveMu.Lock()
	defer s.liveMu.Unlock()
	list := s.liveWaiters[key]
	for i, ch := range list {
		if ch == w {
			list = append(list[:i], list[i+1:]...)
			if len(list) == 0 {
				delete(s.liveWaiters, key)
			} else {
				s.liveWaiters[key] = list
			}
			return
		}
	}
}

// WatchVersionSlots evaluates configured version slots for req from the search
// cache or an active live search for the title, invoking emit with the current
// variants immediately when releases are already known and again whenever
// arriving search batches update the candidate pool. It never starts an indexer
// search of its own.
//
// If waitForSearch is non-nil and neither the search cache nor a live search
// exists yet, WatchVersionSlots waits until a live search begins, searchCache
// is populated, waitForSearch closes, or ctx ends.
func (s *Service) WatchVersionSlots(
	ctx context.Context,
	req core.ResolveRequest,
	limit int,
	waitForSearch <-chan struct{},
	emit func([]core.ReleaseVariant),
) error {
	if req.Title == nil {
		return fmt.Errorf("resolver: nil title")
	}
	if emit == nil {
		return nil
	}
	if kind := req.Title.Key.Kind(); kind != core.KindMovie && kind != core.KindEpisode {
		return nil
	}
	key := searchCacheKey(s.titleSearchRequest(req.Title))

	emitSlots := func(results []core.Release, searchWarm bool) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// These lists only schedule header probes; no client sees them.
		vs, err := s.versionSlotsWithResults(withProbeCandidates(ctx), req, limit, true, results, searchWarm)
		if err == nil && len(vs) > 0 {
			emit(vs)
		}
		return err
	}

	emitComplete := func() (bool, error) {
		if entry, ok := s.searchEntry(key); ok && entry.completeForVersionSlots() {
			return true, emitSlots(slices.Clone(entry.results), true)
		}
		return false, nil
	}
	if complete, err := emitComplete(); complete {
		return err
	}

	ls := s.activeLiveSearch(key)
	emittedIncomplete := false
	for ls == nil && waitForSearch != nil {
		if !emittedIncomplete {
			if entry, ok := s.searchEntry(key); ok && !entry.completeForVersionSlots() {
				if err := emitSlots(slices.Clone(entry.results), false); err != nil {
					return err
				}
				emittedIncomplete = true
			}
		}
		var w chan struct{}
		ls, w = s.registerLiveWaiter(key)
		if ls != nil {
			break
		}
		// Recheck after registering to close the cache publication race.
		if complete, err := emitComplete(); complete {
			s.removeLiveWaiter(key, w)
			return err
		}
		select {
		case <-w:
			if complete, err := emitComplete(); complete {
				return err
			}
			ls = s.activeLiveSearch(key)
		case <-waitForSearch:
			s.removeLiveWaiter(key, w)
			ls = s.activeLiveSearch(key)
			waitForSearch = nil
		case <-ctx.Done():
			s.removeLiveWaiter(key, w)
			return ctx.Err()
		}
	}

	if ls == nil {
		if entry, ok := s.searchEntry(key); ok {
			if complete := entry.completeForVersionSlots(); !emittedIncomplete || complete {
				return emitSlots(slices.Clone(entry.results), complete)
			}
			return nil
		}
		return emitSlots(nil, false)
	}

	var lastRev uint64
	emitted := false
	for {
		snap, rev, done, ch := ls.snapshot()
		if done {
			if entry, ok := s.searchEntry(key); ok {
				return emitSlots(slices.Clone(entry.results), entry.completeForVersionSlots())
			}
			if !emitted || rev != lastRev {
				return emitSlots(snap, false)
			}
			return nil
		}
		if len(snap) > 0 && (!emitted || rev != lastRev) {
			lastRev = rev
			emitted = true
			if err := emitSlots(snap, false); err != nil {
				return err
			}
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// searchWrite is shared by active searches for a title across source modes
// and rescue paths. Forget retires it so their results cannot refill the cache.
// The resolver mutex protects both its lifetime and cache publication.
type searchWrite struct {
	key       string
	active    int
	forgotten bool
}

func searchWriteKey(req core.SearchRequest) string {
	req.UsenetOnly, req.ReleaseAliasesOnly = false, false
	return searchCacheKey(req)
}

func (s *Service) beginSearchWrite(req core.SearchRequest) *searchWrite {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.beginSearchWriteLocked(req)
}

func (s *Service) beginSearchWriteLocked(req core.SearchRequest) *searchWrite {
	key := searchWriteKey(req)
	write := s.searchWrites[key]
	if write == nil {
		if s.searchWrites == nil {
			s.searchWrites = make(map[string]*searchWrite)
		}
		write = &searchWrite{key: key}
		s.searchWrites[key] = write
	}
	write.active++
	return write
}

func (s *Service) endSearchWrite(write *searchWrite) {
	s.mu.Lock()
	defer s.mu.Unlock()
	write.active--
	if write.active == 0 && s.searchWrites[write.key] == write {
		delete(s.searchWrites, write.key)
	}
}

// forgetSearchLocked holds bgMu and mu while retiring the cached and live
// answers. Existing callers can finish, while new callers start fresh.
func (s *Service) forgetSearchLocked(req core.SearchRequest) {
	key := searchWriteKey(req)
	if write := s.searchWrites[key]; write != nil {
		write.forgotten = true
		delete(s.searchWrites, key)
	}
	s.liveMu.Lock()
	for _, usenetOnly := range []bool{false, true} {
		for _, aliasesOnly := range []bool{false, true} {
			req.UsenetOnly, req.ReleaseAliasesOnly = usenetOnly, aliasesOnly
			base := searchCacheKey(req)
			delete(s.liveSearches, base)
			delete(s.refills, base)
			delete(s.refillRetryAfter, base)
			for _, suffix := range []string{"", "|rescue", "|season-packs", "|split-rescue"} {
				delete(s.searchCache, base+suffix)
			}
		}
	}
	s.liveMu.Unlock()
	if s.vault != nil {
		s.boundSearchCacheLocked(s.now(), 0)
		s.searchCache[key] = searchCacheEntry{forgotten: true}
	}
}
