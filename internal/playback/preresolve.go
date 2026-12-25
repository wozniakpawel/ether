package playback

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/vault"
)

const (
	preResolveTTL = 60 * time.Minute
	// warmMissTTL is how long a warm-up that found no source keeps the
	// same viewer, device and title from warming again. Clients re-request
	// a detail page many times while it is open; each warm-up searches
	// every indexer and may grab NZBs, so a title whose top releases are
	// broken would otherwise walk further down its list on every refresh
	// (#224). Play is unaffected: it always resolves in full.
	warmMissTTL   = 15 * time.Minute
	maxWarmMisses = 1024
	// Bound Play's wait for a joined opening and leave time for its own resolve.
	takeWarmOpeningWait = 10 * time.Second
	// Reuse the search answer across adjacent play-time requests. Older
	// warm entries still go through ordinary discovery on admission.
	playProbeReuseWindow = 30 * time.Second
	// playHandoffWait is how long a file opened for the queue's tracks stays
	// open for the stream request that follows.
	playHandoffWait = 10 * time.Second
)

// parityRetainWarm is nil in production, so warm-up eviction is unchanged.
// A plexparity build points it at a function that keeps fixture probes, which
// otherwise get dropped once thirty-two warm entries are recorded.
var parityRetainWarm func(identity) bool

func warmRetained(id identity) bool {
	return parityRetainWarm != nil && parityRetainWarm(id)
}

const (
	detailPrefetchBytes  = 2 << 20
	bigWarmPrefetchBytes = 48 << 20
	maxWarmPrefetchBytes = 64 << 20
)

type warmEntry struct {
	detailPreparation   bool
	detailProbeObserved bool // guarded by Manager.mu
	plexTap             bool // guarded by Manager.mu
	headers             plexHeaderProbe
	tapHeaders          *plexTapHeaders
	missingUsenet       *missingUsenetChecks

	nextEpisode    bool
	offset         time.Duration
	windowAt       time.Time
	windowRunning  bool
	profileKey     string // profileKey of profileObj
	profileObj     core.QualityProfile
	caps           core.ClientCaps
	done           chan struct{} // probe and resolution are published
	finished       chan struct{} // the warm worker has exited, including optional I/O
	ready          sync.Once
	foreground     chan context.Context
	play           func() // retains explicit Play across the service-owned warm context
	started        time.Time
	expires        time.Time
	cancelMu       sync.Mutex
	cancel         context.CancelFunc
	aborted        bool
	openingRevoked bool
	extrasOwner    context.Context
	extrasCancel   context.CancelFunc
	extrasUntil    time.Time
	openingClaims  int
	claimsReleased chan struct{}
	openingTaken   bool
	runtime        time.Duration // title runtime, for size rules without a probe
	res            *core.Resolution
	opening        *core.Resolution // mu; the current candidate, published before opening
	openingPinned  bool             // mu; whether opening is covered by an owner pin
	openingTitle   *core.Title      // mu; title metadata for opening
	openingUpdate  chan struct{}    // mu; signals a change in candidate or probe ownership
	probing        bool             // mu; this entry owns the current candidate's probe
	playOpenRacers int              // mu; Play selections taking over the pending open
	sourceReady    bool             // mu; a warm source is resolved before its probe completes
	// sourced is closed when sourceReady is first set, so a play-intent
	// wait can tell a source search from a probe of a
	// known source (bounded wait). nil on entries made elsewhere.
	sourced      chan struct{}
	sourceDo     sync.Once
	probe        *probeCache
	activeSource *sharedSource // mu; held by the warm generation during handoff
	// originalAudio is set when the warmed profile compares audio with
	// the catalogue language. originalLanguage is the Title.Language
	// that Resolve saw. A later catalogue correction must not reuse it.
	originalAudio    bool
	originalLanguage string
	// opened settles the opening check. Play can confirm the first bytes
	// itself while a Usenet prefetch is still in progress.
	opened     chan struct{}
	openDo     sync.Once
	openProven atomic.Bool
	// detailOnly marks the viewer's last played release, warmed for a
	// detail page's tracks only: it is never prefetched and Play never
	// opens it.
	detailOnly bool
	// stored marks a source taken from the viewer's last playback; mu.
	stored bool
	// successor is the page's entry that took this one's place because its
	// source stayed. It is set before done closes; mu.
	successor *warmEntry
	// Protected by Manager.mu. The normal warm or a successful upgrade has
	// requested opening bytes; headUpgrade tracks an upgrade still in flight.
	openingPrefetch bool
	headUpgrade     bool
	// playProbe marks a warm-up started directly for explicit play-time
	// metadata probing (foreground playback rules, zero prefetch).
	playProbe            bool
	resolvedAt           time.Time // mu; publication time of the current resolution
	sourceTracksOpenedAt time.Time // mu; wall clock for the queue's provider allowance
	resolveViewer        core.User // mu; effective viewer preferences used to select it
	// promoted is closed when a play-intent wait promotes an already
	// in-flight speculative warm-up without tying its lifetime to the
	// metadata request.
	promoted   chan struct{}
	promoteDo  sync.Once
	promotedAt atomic.Bool
}

func (e *warmEntry) markPlay(ctx context.Context) {
	if !e.nextEpisode && e.play != nil && core.ExplicitPlay(ctx) {
		e.play()
	}
}

func (e *warmEntry) markPromoted() {
	if e == nil {
		return
	}
	e.cancelMu.Lock()
	if e.aborted {
		e.cancelMu.Unlock()
		return
	}
	e.promotedAt.Store(true)
	e.cancelMu.Unlock()
	e.promoteDo.Do(func() {
		if e.promoted != nil {
			close(e.promoted)
		}
	})
}

// markSourced records that the warm-up has a source and only its probe
// (or opening) remains.
func (e *warmEntry) markSourced() {
	if e == nil || e.sourced == nil {
		return
	}
	e.sourceDo.Do(func() { close(e.sourced) })
}

func (e *warmEntry) isPromoted() bool {
	return e != nil && e.promotedAt.Load()
}

func (e *warmEntry) markOpeningReady() {
	e.settleOpening(true)
}

// abandonOpening settles an opening the warm-up never proved: the opening
// prefetch failed or its context ended. A waiter must not block on a
// warm-up that is gone (#779).
func (e *warmEntry) abandonOpening() {
	e.settleOpening(false)
}

func (e *warmEntry) settleOpening(proven bool) {
	if e == nil {
		return
	}
	e.openDo.Do(func() {
		e.openProven.Store(proven)
		if e.opened != nil {
			close(e.opened)
		}
	})
}

// openingProven reports, once opened is closed, whether Play may consume
// the entry.
func (e *warmEntry) openingProven() bool {
	return e.opened == nil || e.openProven.Load()
}

func usenetWarm(res *core.Resolution) bool {
	return res != nil && res.Release.Protocol == core.ProtocolUsenet
}

func (e *warmEntry) setCancel(cancel context.CancelFunc) {
	e.cancelMu.Lock()
	e.cancel = cancel
	cancelOpening := e.openingRevoked || e.aborted && !e.openingClaimedLocked()
	e.cancelMu.Unlock()
	if cancelOpening {
		cancel()
	}
}

// openingClaimedLocked reports whether Play has joined or taken the opening.
func (e *warmEntry) openingClaimedLocked() bool {
	return e.isPromoted() || e.openingClaims > 0 || e.openingTaken
}

func (e *warmEntry) claimOpening() bool {
	e.cancelMu.Lock()
	defer e.cancelMu.Unlock()
	if e.aborted || e.openingRevoked {
		return false
	}
	if e.openingClaims == 0 {
		e.claimsReleased = make(chan struct{})
	}
	e.openingClaims++
	return true
}

func (e *warmEntry) playOwnsOpening() bool {
	e.cancelMu.Lock()
	defer e.cancelMu.Unlock()
	return e.openingClaims > 0
}

func (e *warmEntry) releaseOpeningClaim() {
	e.cancelMu.Lock()
	e.openingClaims--
	if e.openingClaims == 0 {
		close(e.claimsReleased)
	}
	cancelOpening := e.aborted && !e.openingClaimedLocked()
	cancel := e.cancel
	e.cancelMu.Unlock()
	if cancelOpening && cancel != nil {
		cancel()
	}
}

// abort cancels the entry's speculative work. The caller holds Manager.mu.
func (e *warmEntry) abort() {
	e.revokeExtras()
	e.cancelMu.Lock()
	e.aborted = true
	cancelOpening := !e.openingClaimedLocked()
	cancel := e.cancel
	e.cancelMu.Unlock()
	if cancelOpening && cancel != nil {
		cancel()
	}
}

func (e *warmEntry) cancelOpening() {
	e.cancelMu.Lock()
	e.openingRevoked = true
	cancel := e.cancel
	e.cancelMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (e *warmEntry) revokeExtras() {
	if e.extrasCancel != nil {
		e.extrasCancel()
	}
}

type warmViewerDevice struct {
	userID   int64
	clientID string
}

type warmForegroundFocus struct {
	title    core.RatingKey
	admitted time.Time
}

// admitForegroundWarmLocked orders foreground admission against warm
// publication. Repeated reads of the same title leave intentional warm-ups
// for upcoming titles alone. Each device keeps its own warm work.
func (m *Manager) admitForegroundWarmLocked(id identity) {
	if id.clientID == "" {
		return
	}
	if m.warmFocus == nil {
		m.warmFocus = lru.New(lru.Options[warmViewerDevice, warmForegroundFocus]{MaxEntries: 512})
	}
	device := warmViewerDevice{id.userID, id.clientID}
	previous, known := m.warmFocus.Get(device)
	m.warmFocus.Add(device, warmForegroundFocus{title: id.key, admitted: time.Now()})
	for owner, e := range m.warm {
		if owner.userID == id.userID && owner.clientID == id.clientID &&
			(owner.key == id.key || !known || previous.title != id.key) {
			e.revokeExtras()
		}
	}
}

func (m *Manager) beginWarmPlayProbe(id identity) func() {
	m.mu.Lock()
	if m.warmPlayProbes == nil {
		m.warmPlayProbes = make(map[identity]int)
	}
	m.warmPlayProbes[id]++
	m.admitForegroundWarmLocked(id)
	m.mu.Unlock()
	return func() {
		m.mu.Lock()
		if m.warmPlayProbes[id]--; m.warmPlayProbes[id] == 0 {
			delete(m.warmPlayProbes, id)
		}
		m.mu.Unlock()
	}
}

func (m *Manager) removeWarmLocked(id identity) {
	if e := m.warm[id]; e != nil {
		e.abort()
		delete(m.warm, id)
	}
}

func (e *warmEntry) openingAborted() bool {
	e.cancelMu.Lock()
	defer e.cancelMu.Unlock()
	return e.openingRevoked || e.aborted && !e.openingClaimedLocked()
}

func (e *warmEntry) isAborted() bool {
	e.cancelMu.Lock()
	defer e.cancelMu.Unlock()
	return e.aborted
}

type probeCache struct {
	warmReads    *core.WarmReadWindow
	releaseID    string
	info         core.MediaInfo
	points       []IndexPoint
	pointsSource core.KeyframeIndexSource
	// needsAugment marks facts rebuilt from the persisted probe, which
	// strips per-viewer sidecar enrichment: AugmentMedia must run again
	// before the generation is published. Warm in-memory facts were
	// already augmented when they were probed.
	needsAugment bool
	// nzbHash binds persisted facts to the exact NZB payload they were
	// probed from; release ID and file size alone do not prove the
	// opened source is the same media. Empty for in-memory warm facts.
	nzbHash   string
	fileScope string
	// Set on a Play snapshot when the warm opening prefetch is still pending.
	confirmOpening bool
	// A read-only warm probe can pass its independently corroborated episode
	// runtime to Play. The original runtime prevents reusing the decision
	// after a metadata or owner edit.
	consensusRuntime  time.Duration
	consensusExpected time.Duration
}

// Prewarm implements core.Prewarmer: it resolves, opens, probes (including
// the container keyframe index) and pre-buffers a title ahead of Play, so
// the later Prepare for the same user, client and title needs no resolver
// or probe round trip. Request cancellation does not cancel a warm-up;
// manager shutdown always does. It neither reserves a live stream nor
// writes resume/history. False means skipped.
//
// Budgets: two warm-ups in flight server-wide, one per user, thirty detail
// (or six speculative) requests/minute/user. A detail warm-up runs at most 45s,
// prefetches about 25s of source media (256 MiB cap) or the size the owner chose and is skipped while
// anything is playing. Trailer/post-play warm-ups may run during playback
// (DuringPlayback), prefetch 48 MiB by default (hard cap 64 MiB) and get 45s.
// Prefetch goes through Engine.Prefetch, which runs at core.PriorityPrefetch
// and yields to live streams.
func (m *Manager) Prewarm(ctx context.Context, user *core.User, key core.RatingKey, caps core.ClientCaps, opts core.PrewarmOptions) bool {
	return m.prewarm(ctx, user, key, caps, opts, opts.MetadataOnly, false, nil) == core.PrewarmScheduled
}

// PrewarmWithOutcome reports the opening read from the warm worker.
func (m *Manager) PrewarmWithOutcome(ctx context.Context, user *core.User, key core.RatingKey, caps core.ClientCaps, opts core.PrewarmOptions, report func(core.PrefetchResult)) core.PrewarmAdmission {
	return m.prewarm(ctx, user, key, caps, opts, opts.MetadataOnly, false, report)
}

// DetailBurst shares the same admission history between HTTP detail reads
// and the warm-up they may request from this manager.
func (m *Manager) DetailBurst(userID int64, clientID string, key core.RatingKey) bool {
	return m.detailBursts.DetailBurst(userID, clientID, key)
}

// RevealDetail looks for cached season evidence on a non-burst detail open.
func (m *Manager) RevealDetail(user *core.User, clientID string, key core.RatingKey) {
	if m == nil || m.deps.SeasonRevealer == nil || user == nil || !isTVDetailKey(key) {
		return
	}
	if m.DetailBurst(user.ID, clientID, key) {
		return
	}
	m.deps.SeasonRevealer(key)
}

func isTVDetailKey(key core.RatingKey) bool {
	if !key.Valid() {
		return false
	}
	switch key.Kind() {
	case core.KindShow, core.KindSeason, core.KindEpisode:
		return true
	default:
		return false
	}
}

// plexHeaderProbe tracks one opened candidate. Waiters stop when selection
// advances to another candidate, before any further discovery or validation.
type plexHeaderProbe struct {
	mu      sync.Mutex
	retried chan struct{}
}

type plexHeaderProbeKey struct{}

func (p *plexHeaderProbe) started() {
	p.mu.Lock()
	if p.retried == nil {
		p.retried = make(chan struct{})
	}
	p.mu.Unlock()
}

func resetPlexHeaderProbe(ctx context.Context) {
	if p, ok := ctx.Value(plexHeaderProbeKey{}).(*plexHeaderProbe); ok {
		p.mu.Lock()
		if p.retried != nil {
			close(p.retried)
			p.retried = nil
		}
		p.mu.Unlock()
	}
}

func (p *plexHeaderProbe) wait(ctx context.Context, published <-chan struct{}) error {
	p.mu.Lock()
	retried := p.retried
	p.mu.Unlock()
	select {
	case <-published:
		return nil
	default:
	}
	if retried == nil {
		return core.ErrPrepareSlow
	}
	select {
	case <-published:
		return nil
	case <-retried:
		return core.ErrPrepareSlow
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ProbePlexPlayHeaders optionally admits service-owned preparation. Queue
// reads can wait for the accepted source within their shared deadline.
func (m *Manager) ProbePlexPlayHeaders(ctx context.Context, user *core.User, key core.RatingKey, caps core.ClientCaps, exactVersion string, schedule bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if user == nil || caps.ClientID == "" {
		return core.ErrPrepareSlow
	}
	sharedTracks := core.QueuePlayProbe(ctx)
	// Queue creation already supplies the client's play deadline. Keep
	// that allowance when waiting for its accepted source.
	if _, bounded := ctx.Deadline(); (!schedule && !sharedTracks) || !bounded {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, maxPlayProbeMetadataWait)
		defer cancel()
	}
	id := identity{userID: user.ID, clientID: caps.ClientID, key: key, surface: m.playbackSurface(string(caps.Protocol)), variant: exactVersion, exact: exactVersion != ""}
	sharedAuto := sharedTracks && exactVersion == ""
	if sharedAuto {
		m.mu.Lock()
		active := m.byIdent[id]
		replacing := m.activeFlightLocked(id) != nil
		m.mu.Unlock()
		if active != nil && !replacing {
			if g := active.current(); g != nil {
				g.mu.Lock()
				pending := g.info.StreamListIncomplete && g.trackProbeDone != nil
				g.mu.Unlock()
				if pending {
					return active.waitPlexTracks(ctx)
				}
			}
		}
	}
	if schedule {
		m.prewarm(ctx, user, key, caps, core.PrewarmOptions{
			Reason: core.PrewarmDetail, PlayIntent: true, MetadataOnly: true, ExactVersion: exactVersion,
		}, true, true, nil)
	}

	m.mu.Lock()
	flight := m.activeFlightLocked(id)
	entry := m.warm[id]
	if entry != nil && !m.now().Before(entry.expires) {
		entry = nil
	}
	tap := entry != nil && entry.plexTap
	m.mu.Unlock()

	if entry != nil && (!sharedAuto || flight == nil) {
		if entry.tapHeaders != nil || (sharedTracks && tap) {
			// The lead's early header read is useful inside preparation.
			// A queue row must describe the accepted source, which can
			// change after validation or when the first source fails.
			select {
			case <-entry.done:
			case <-ctx.Done():
				return ctx.Err()
			}
		} else if err := entry.headers.wait(ctx, entry.done); err == nil && !sharedAuto {
			return nil
		}
		m.mu.Lock()
		ready := entry.hasExactProbe()
		if sharedAuto {
			// A retained tap can still have valid tracks for a source the
			// decision has moved past. Use the flight if Play took over
			// while we were waiting for the tap to publish.
			flight = m.activeFlightLocked(id)
			ready = ready && flight == nil && m.warm[id] == entry
		}
		m.mu.Unlock()
		if ready {
			return nil
		}
	}
	if sharedTracks && flight == nil {
		// Play may have taken over while a warm candidate was settling.
		m.mu.Lock()
		flight = m.activeFlightLocked(id)
		m.mu.Unlock()
	}
	if flight != nil {
		if sharedTracks {
			// A play-intent row supplies the subtitle picker. Wait for the
			// accepted source even when foreground discovery is still running.
			deadline, _ := ctx.Deadline()
			if err := waitFlightDone(ctx, flight.done, deadline); err != nil {
				return err
			}
			if sharedAuto {
				if flight.err == nil && flight.sess != nil {
					return flight.sess.waitPlexTracks(ctx)
				}
				return core.ErrPrepareSlow
			}
		} else if err := flight.headers.wait(ctx, flight.done); err != nil {
			return err
		}
	}
	if exactVersion == "" && m.hasExactPlayMetadata(ctx, id, user, key, caps) {
		return nil
	}
	return core.ErrPrepareSlow
}

// ProbeMetadata resolves and probes the detail page's source without creating a
// playback session or prefetching video. Owner cache/warm-up settings and
// admission limits apply. Slow probes finish in the background; the caller
// can render estimated metadata until exact facts become available.
func (m *Manager) ProbeMetadata(ctx context.Context, user *core.User, key core.RatingKey, caps core.ClientCaps) error {
	// A caller deadline bounds only the wait: one already past still
	// schedules the warm-up. Cancellation stops before any work.
	if err := ctx.Err(); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if _, _, ok := m.ResumedTracks(ctx, user, key, caps); ok {
		m.RevealDetail(user, caps.ClientID, key)
		m.scheduleVersionProbes(ctx, user, key, caps)
		return nil
	}
	if _, ok := m.WarmProbeInfo(user, caps, key); ok {
		m.RevealDetail(user, caps.ClientID, key)
		m.scheduleVersionProbes(ctx, user, key, caps)
		return nil
	}
	if user != nil && m.DetailBurst(user.ID, caps.ClientID, key) {
		return core.ErrPrepareSlow
	}
	if user != nil && m.deps.SeasonRevealer != nil && isTVDetailKey(key) {
		m.deps.SeasonRevealer(key)
	}
	if core.LocalResponse(ctx) {
		if user == nil {
			return core.ErrPrepareSlow
		}
		m.mu.Lock()
		entry := m.findWarmEntryLocked(context.Background(), user, caps, key, m.now())
		ready := entry != nil && (entry.sourceReady || entry.res != nil)
		m.mu.Unlock()
		if !ready {
			// An already stored source may need its first probe after restart.
			// Without such a source the page must not resolve/search to wait.
			point, err := m.resumeFor(ctx, user, key, caps, false)
			if err != nil || point == nil {
				return core.ErrPrepareSlow
			}
		}
	}
	// Viewing the detail page admits one bounded on-demand open, just as
	// playback intent does, while metadata mode still forbids video prefetch.
	m.prewarm(ctx, user, key, caps, core.PrewarmOptions{Reason: core.PrewarmDetail, PlayIntent: true}, true, false, nil)
	if _, ok := m.WaitWarmProbe(ctx, user, caps, key, probeMetadataWait(ctx)); ok {
		return nil
	}
	if err := ctx.Err(); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return core.ErrPrepareSlow
}

// defaultProbeMetadataWait bounds ProbeMetadata when the caller sets no
// deadline of its own.
const defaultProbeMetadataWait = 1500 * time.Millisecond

// maxProbeMetadataWait caps browsing probes even if the caller allows more.
const maxProbeMetadataWait = 4 * time.Second

// maxPlayProbeMetadataWait caps play-intent waits outside a queue deadline.
const maxPlayProbeMetadataWait = maxProbeMetadataWait

// playProbeSearchWait is the shorter source-pick cap for play-intent reads
// outside a queue deadline. The flight can still finish in the background.
const playProbeSearchWait = time.Second

// queueLanguageWait is how much longer a Plex queue looks for a file with the
// viewer's language after the first one turned out not to have it.
const queueLanguageWait = 2 * time.Second

// probeMetadataWait is how long ProbeMetadata holds the caller for the probe.
// A caller that declares a deadline owns the allowance: Plex Android and iOS
// build their subtitle picker from the response being written, so the probe
// gets the whole budget the caller granted. Without a deadline the wait stays
// short. The warm-up itself is never cancelled; a probe that finishes later is
// still adopted by later reads.
func probeMetadataWait(ctx context.Context) time.Duration {
	if dl, ok := ctx.Deadline(); ok {
		return min(time.Until(dl), maxProbeMetadataWait)
	}
	return defaultProbeMetadataWait
}

func playProbeMetadataWait(ctx context.Context) time.Duration {
	if dl, ok := ctx.Deadline(); ok {
		return min(time.Until(dl), maxPlayProbeMetadataWait)
	}
	return maxPlayProbeMetadataWait
}

var _ core.PlayMetadataProber = (*Manager)(nil)

// ProbePlayMetadata joins or starts the shared resolve+probe flight for a
// play-time metadata read (POST /playQueues, pre-play /library/metadata, or
// Plezy's first play). It waits until tracks are ready, the context ends,
// or the applicable play-probe deadline expires.
//
// Unlike browsing ProbeMetadata, this carries explicit play intent:
//   - LocalResponse, speculation/detail-warmup settings, DetailBurst, and a
//     prior speculative warmMiss never short-circuit it.
//   - An already in-flight foreground Prepare is joined without affecting its
//     waiters or cancellation, so metadata reads arriving during playback
//     startup receive the probed streams once Prepare registers the session.
//   - An in-flight warm-up can be promoted for a viewer's metadata read.
//     If it cannot deliver a probe, try once under the viewer's play intent.
//   - A flight started here runs under foreground playback resolution rules
//     with zero video prefetch, publishing into m.warm so the following stream
//     request adopts the same resolved source and probe without repeating work.
//   - Caller cancellation or deadline expiry ends only the wait; the shared
//     flight keeps running for the stream request.
func (m *Manager) ProbePlayMetadata(ctx context.Context, user *core.User, key core.RatingKey, caps core.ClientCaps) error {
	if err := ctx.Err(); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if user == nil || caps.ClientID == "" {
		return core.ErrPrepareSlow
	}
	id := identity{userID: user.ID, clientID: caps.ClientID, key: key, surface: m.playbackSurface(string(caps.Protocol))}
	previous, _ := core.NextEpisodePreparation(ctx)
	if previous == 0 {
		defer m.beginWarmPlayProbe(id)()
	}
	if m.hasExactPlayMetadata(ctx, id, user, key, caps) {
		return nil
	}
	budget := playProbeMetadataWait(ctx)
	started := time.Now()
	deadline := started.Add(budget)
	searchDeadline := started.Add(min(budget, playProbeSearchWait))
	if dl, ok := ctx.Deadline(); ok && core.QueuePlayProbe(ctx) {
		if !time.Now().Before(dl) {
			return core.ErrPrepareSlow
		}
		deadline, searchDeadline = dl, dl
	}

	for attempt := 0; attempt < 2; attempt++ {
		now := m.now()
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return core.ErrPrepareSlow
		}
		if pf := m.activeFlightLocked(id); pf != nil {
			m.mu.Unlock()
			return m.waitActivePrepare(ctx, pf, searchDeadline, deadline, id, user, key, caps)
		}
		e := m.warm[id]
		if e != nil && !now.Before(e.expires) {
			m.removeWarmLocked(id)
			e = nil
		}
		if e == nil && previous == 0 {
			_, e = m.compatibleWarmLocked(id, m.selectProfile(caps, user, key), caps, now, true)
		}
		if e != nil && e.detailOnly {
			e = nil // prewarm replaces what only the page shows
		}
		var inFlight bool
		var wasSpeculative bool
		if e != nil {
			select {
			case <-e.done:
				if !e.hasExactProbe() {
					if m.warm[id] == e {
						m.removeWarmLocked(id)
					}
					e = nil
				}
			default:
				wasSpeculative = !e.playProbe || e.nextEpisode
				inFlight = !wasSpeculative || warmSelectionMatches(e, m.selectProfile(caps, user, key), caps)
				if m.warm[id] == e {
					if inFlight {
						if previous == 0 {
							e.markPlay(ctx)
						}
						if wasSpeculative && previous == 0 {
							e.markPromoted()
						}
					} else {
						m.removeWarmLocked(id)
						e = nil
					}
				}
			}
		}
		m.mu.Unlock()

		if e != nil && !inFlight {
			if m.hasExactPlayMetadata(ctx, id, user, key, caps) {
				return nil
			}
			return core.ErrPrepareSlow
		}

		if !inFlight {
			m.prewarm(ctx, user, key, caps, core.PrewarmOptions{Reason: core.PrewarmDetail, PlayIntent: true}, true, true, nil)
			now = m.now()
			m.mu.Lock()
			e = m.warm[id]
			if e != nil && !now.Before(e.expires) {
				e = nil
			}
			var pf *flight
			if e == nil {
				pf = m.activeFlightLocked(id)
			} else {
				wasSpeculative = !e.playProbe || e.nextEpisode
				if previous == 0 {
					e.markPlay(ctx)
					if wasSpeculative {
						e.markPromoted()
					}
				}
			}
			m.mu.Unlock()
			if e == nil {
				if pf != nil {
					return m.waitActivePrepare(ctx, pf, searchDeadline, deadline, id, user, key, caps)
				}
				if m.hasExactPlayMetadata(ctx, id, user, key, caps) {
					return nil
				}
				return core.ErrPrepareSlow
			}
		}

		sourceDeadline := searchDeadline
		if attempt != 0 && !core.QueuePlayProbe(ctx) {
			sourceDeadline = time.Now().Add(playProbeSearchWait)
		}
		if limit := started.Add(playProbeSearchWait); wasSpeculative && attempt == 0 && limit.Before(sourceDeadline) {
			// A queue can wait for probed tracks once there is a source.
			// Give a catalogue search the normal pre-source budget so the
			// player's decision request can start foreground resolution.
			sourceDeadline = limit
		}
		if err := waitPlayProbe(ctx, e.done, e.sourced, sourceDeadline, deadline); err != nil {
			if errors.Is(err, core.ErrPrepareSlow) && m.hasExactPlayMetadata(ctx, id, user, key, caps) {
				return nil
			}
			m.mu.Lock()
			pf := m.activeFlightLocked(id)
			m.mu.Unlock()
			if pf != nil && ctx.Err() == nil {
				return m.waitActivePrepare(ctx, pf, searchDeadline, deadline, id, user, key, caps)
			}
			if wasSpeculative && attempt == 0 && ctx.Err() == nil && time.Now().Before(deadline) {
				m.mu.Lock()
				if m.warm[id] == e && !e.playOwnsOpening() {
					m.removeWarmLocked(id)
					e.cancelOpening()
				}
				m.mu.Unlock()
				continue
			}
			return err
		}

		if m.hasExactPlayMetadata(ctx, id, user, key, caps) {
			return nil
		}
		m.mu.Lock()
		pf := m.activeFlightLocked(id)
		m.mu.Unlock()
		if pf != nil {
			return m.waitActivePrepare(ctx, pf, searchDeadline, deadline, id, user, key, caps)
		}
		if !wasSpeculative {
			return core.ErrPrepareSlow
		}
	}
	return core.ErrPrepareSlow
}

// HasActivePrepare reports whether this viewer, client, title and surface
// already have a foreground flight or a retained Plex tap preparation.
func (m *Manager) HasActivePrepare(user *core.User, key core.RatingKey, caps core.ClientCaps) bool {
	if user == nil || caps.ClientID == "" {
		return false
	}
	id := identity{userID: user.ID, clientID: caps.ClientID, key: key, surface: m.playbackSurface(string(caps.Protocol))}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return false
	}
	if m.activeFlightLocked(id) != nil {
		return true
	}
	for owner, e := range m.warm {
		if e.plexTap && owner.userID == id.userID && owner.clientID == id.clientID &&
			owner.key == id.key && owner.surface == id.surface && m.now().Before(e.expires) {
			return true
		}
	}
	return false
}

// waitActivePrepare joins a foreground Prepare until it publishes the probed
// session. Once either path has a source, use the remaining probe budget.
func (m *Manager) waitActivePrepare(ctx context.Context, pf *flight, searchDeadline, deadline time.Time, id identity, user *core.User, key core.RatingKey, caps core.ClientCaps) error {
	if previous, _ := core.NextEpisodePreparation(ctx); previous == 0 && pf.play != nil && core.ExplicitPlay(ctx) {
		pf.play()
	}
	m.mu.Lock()
	e := m.warm[id]
	sourced := e != nil && (e.sourceReady || e.res != nil)
	m.mu.Unlock()
	if sourced {
		searchDeadline = deadline
	}
	if err := waitPlayProbe(ctx, pf.done, pf.sourced, searchDeadline, deadline); err != nil {
		if errors.Is(err, core.ErrPrepareSlow) && m.hasExactPlayMetadata(ctx, id, user, key, caps) {
			return nil
		}
		return err
	}
	if m.hasExactPlayMetadata(ctx, id, user, key, caps) {
		return nil
	}
	return core.ErrPrepareSlow
}

func (m *Manager) hasExactPlayMetadata(ctx context.Context, id identity, user *core.User, key core.RatingKey, caps core.ClientCaps) bool {
	m.mu.Lock()
	s := m.byIdent[id]
	m.mu.Unlock()
	if s != nil {
		if ps := s.snapshot(m.now()); ps != nil && !ps.Info.Estimated && len(ps.Info.Streams) > 0 {
			return true
		}
	}
	if caps.Protocol != "plex" || !m.PlayReweighs(ctx, user, key) {
		if _, _, ok := m.ResumedTracks(ctx, user, key, caps); ok {
			return true
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.findWarmEntryLocked(context.Background(), user, caps, key, m.now())
	if e == nil || e.detailOnly || !e.hasExactProbe() {
		return false
	}
	if previous, _ := core.NextEpisodePreparation(ctx); previous == 0 && m.warm[id] == e {
		e.markPromoted()
	}
	return true
}

// waitPlayProbe waits for a play-intent warm-up: only until searchDeadline
// while its source is still being searched, then until deadline for the
// probe of the source it found.
func waitPlayProbe(ctx context.Context, done, sourced <-chan struct{}, searchDeadline, deadline time.Time) error {
	if deadline.Before(searchDeadline) {
		searchDeadline = deadline
	}
	if sourced == nil {
		return waitFlightDone(ctx, done, searchDeadline)
	}
	select {
	case <-sourced:
		return waitFlightDone(ctx, done, deadline)
	default:
	}
	timer := time.NewTimer(time.Until(searchDeadline))
	defer timer.Stop()
	select {
	case <-done:
		return nil
	case <-sourced:
		return waitFlightDone(ctx, done, deadline)
	case <-ctx.Done():
		if err := ctx.Err(); err != nil && !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return core.ErrPrepareSlow
	case <-timer.C:
		return core.ErrPrepareSlow
	}
}

func waitFlightDone(ctx context.Context, done <-chan struct{}, deadline time.Time) error {
	select {
	case <-done:
		return nil
	default:
	}
	wait := time.Until(deadline)
	if wait <= 0 {
		return core.ErrPrepareSlow
	}
	timer := time.NewTimer(wait)
	select {
	case <-done:
		timer.Stop()
		return nil
	case <-ctx.Done():
		timer.Stop()
		if err := ctx.Err(); err != nil && !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return core.ErrPrepareSlow
	case <-timer.C:
		return core.ErrPrepareSlow
	}
}

// nextEpisodeSearcher is a resolver that can search for an episode ahead of
// Play, within core.NextEpisodeAllowance.
type nextEpisodeSearcher interface {
	SearchNextEpisode(ctx context.Context, title *core.Title) bool
}

func (m *Manager) prewarm(requestCtx context.Context, user *core.User, key core.RatingKey, caps core.ClientCaps, opts core.PrewarmOptions, metadata, playProbe bool, report func(core.PrefetchResult)) core.PrewarmAdmission {
	requested := time.Now()
	if key.IsPluginKey() {
		return core.PrewarmSkipped
	}
	// A synchronous metadata probe respects LocalResponse. An explicitly
	// scheduled detail probe can resolve in the background for a later read.
	cachedMetadata := metadata && !playProbe && !opts.MetadataOnly && core.LocalResponse(requestCtx)
	if user == nil || caps.ClientID == "" || (!playProbe && !opts.MetadataOnly && caps.Product == "") {
		return core.PrewarmDeferred
	}
	reason := opts.Reason
	if reason != core.PrewarmTrailer && reason != core.PrewarmPostPlay && reason != core.PrewarmBrowse && reason != core.PrewarmNextEpisode {
		reason = core.PrewarmDetail
	}
	if !playProbe && reason == core.PrewarmDetail && !opts.DuringPlayback {
		if m.DetailBurst(user.ID, caps.ClientID, key) {
			return core.PrewarmDeferred
		}
		if m.deps.SeasonRevealer != nil && isTVDetailKey(key) {
			m.deps.SeasonRevealer(key)
		}
	}
	cfg := m.config().Cache
	if !playProbe && (cfg.DisableSpeculation || cfg.Mode == "off" || (cfg.SpeculativeWarming == "off" && reason != core.PrewarmNextEpisode && !metadata) || (reason == core.PrewarmDetail && cfg.DetailWarmup == "off")) {
		return core.PrewarmDeferred
	}
	automaticReserve := reason == core.PrewarmDetail && opts.PrefetchBytes <= 0 && cfg.DetailBytes <= 0
	prefetchBytes := opts.PrefetchBytes
	if reason == core.PrewarmDetail && cfg.DetailBytes > 0 {
		prefetchBytes = cfg.DetailBytes
	}
	if prefetchBytes <= 0 {
		switch reason {
		case core.PrewarmDetail:
			prefetchBytes = detailPrefetchBytes
		case core.PrewarmBrowse:
			// Resolve + open the cached/debrid link. Do not pull opening
			// bytes from a browse row — that is the expensive part.
			prefetchBytes = 0
		default:
			prefetchBytes = bigWarmPrefetchBytes
		}
	}
	if metadata {
		prefetchBytes = 0
	}
	if prefetchBytes > maxWarmPrefetchBytes {
		prefetchBytes = maxWarmPrefetchBytes
	}
	timeout := 45 * time.Second
	tap := playProbe && opts.MetadataOnly && caps.Protocol == "plex"
	id := identity{userID: user.ID, clientID: caps.ClientID, key: key, surface: m.playbackSurface(string(caps.Protocol))}
	if tap {
		id.variant, id.exact = opts.ExactVersion, opts.ExactVersion != ""
	}
	offer := core.PlaybackVersionOfferDetails(requestCtx, id.variant)
	reweigh := tap && !id.exact && m.PlayReweighs(requestCtx, user, key)
	now := m.now()
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return core.PrewarmSkipped
	}
	if m.byIdent[id] != nil || m.hasFlightLocked(id) {
		m.mu.Unlock()
		return core.PrewarmDeferred
	}
	previous, _ := core.NextEpisodePreparation(requestCtx)
	if playProbe && previous == 0 {
		m.admitForegroundWarmLocked(id)
	} else if !playProbe {
		if m.warmFocus != nil {
			if focus, ok := m.warmFocus.Get(warmViewerDevice{id.userID, id.clientID}); ok &&
				requested.Before(focus.admitted) && (focus.title == id.key || !opts.DuringPlayback) {
				m.mu.Unlock()
				return core.PrewarmDeferred
			}
		}
		for fk, f := range m.flights {
			owner := fk.id
			if f.warmForeground && owner.userID == id.userID && owner.clientID == id.clientID &&
				(owner.key == id.key || !opts.DuringPlayback) {
				m.mu.Unlock()
				return core.PrewarmDeferred
			}
		}
		for owner := range m.warmPlayProbes {
			if owner.userID == id.userID && owner.clientID == id.clientID &&
				(owner.key == id.key || !opts.DuringPlayback) {
				m.mu.Unlock()
				return core.PrewarmDeferred
			}
		}
		for owner, session := range m.byIdent {
			if !session.warmForeground || owner.userID != id.userID || owner.clientID != id.clientID {
				continue
			}
			session.mu.Lock()
			active := session.stopAt.IsZero() && session.viewerState != "paused" && session.viewerState != "stopped"
			session.mu.Unlock()
			if active && (owner.key == id.key || !opts.DuringPlayback) {
				m.mu.Unlock()
				return core.PrewarmDeferred
			}
		}
		for owner, e := range m.warm {
			if e.plexTap && owner.userID == id.userID && owner.clientID == id.clientID &&
				owner.key == id.key && owner.surface == id.surface && now.Before(e.expires) {
				m.mu.Unlock()
				return core.PrewarmDeferred
			}
			if (e.playProbe || e.isPromoted()) && owner.userID == id.userID && owner.clientID == id.clientID &&
				owner.key != id.key && !opts.DuringPlayback {
				select {
				case <-e.done:
				default:
					m.mu.Unlock()
					return core.PrewarmDeferred
				}
			}
		}
	}
	for ident, e := range m.warm {
		if !now.Before(e.expires) && !warmRetained(ident) {
			m.removeWarmLocked(ident)
		}
	}
	existing := m.warm[id]
	upgrade := existing != nil && reason == core.PrewarmNextEpisode && !metadata && !playProbe &&
		!existing.openingPrefetch && !existing.headUpgrade
	if playProbe && existing != nil && existing.detailOnly && previous == 0 {
		// The page shows the file played last. Play selects for itself, and
		// its app needs the tracks of that selection.
		m.removeWarmLocked(id)
		existing = nil
	}
	var page *warmEntry
	if tap && existing != nil && previous == 0 && !existing.pickedByPlay(now) {
		select {
		case <-existing.done:
			if reweigh && !existing.playProbe && existing.res != nil {
				// Play weighs the page's source against the offers of today.
				// Do that now, and keep it at hand in case it stays.
				page, existing = existing, nil
			}
			// Otherwise keep any finished warm facts for the stream request.
		default:
			if existing.sourceReady && !(reweigh && existing.stored) && warmSelectionMatches(existing, m.selectProfile(caps, user, key), caps) {
				existing.plexTap = true
				existing.markPlay(requestCtx)
				existing.markPromoted()
			} else {
				m.removeWarmLocked(id)
				existing = nil
			}
		}
	}
	if existing != nil && !upgrade {
		accepted := report == nil && !existing.headUpgrade && m.scheduleChannelWindowLocked(existing, opts.StartOffset)
		ready := false
		select {
		case <-existing.finished:
			ready = existing.res != nil && existing.openingProven() && !existing.headUpgrade
		default:
		}
		m.mu.Unlock()
		if !tap && reason == core.PrewarmDetail && !opts.DuringPlayback {
			m.scheduleVersionProbes(requestCtx, user, key, caps)
			if !playProbe && !cachedMetadata {
				m.scheduleVersionPrechecks(user, key, caps, "", core.Release{}, detailVersionPrechecks)
			}
		}
		switch {
		case accepted:
			return core.PrewarmScheduled
		case ready:
			return core.PrewarmReady
		default:
			return core.PrewarmDeferred
		}
	}
	if playProbe {
		delete(m.warmMisses, id)
	} else if at, ok := m.warmMisses[id]; ok {
		if now.Sub(at) < warmMissTTL {
			m.mu.Unlock()
			return core.PrewarmDeferred
		}
		delete(m.warmMisses, id)
	}
	active := 0
	for ident, e := range m.warm {
		if upgrade && e == existing {
			continue // the upgrade shares this warm-up's slot
		}
		if !e.headUpgrade {
			select {
			case <-e.done:
				continue
			default:
			}
		}
		if reason == core.PrewarmDetail && ident.userID == user.ID && ident.clientID == caps.ClientID && ident.key != key && (playProbe || now.Sub(e.started) >= 2*time.Second) {
			m.removeWarmLocked(ident)
			continue
		}
		active++
		if !playProbe && ident.userID == user.ID {
			m.mu.Unlock()
			return core.PrewarmDeferred
		}
	}
	if !playProbe && active >= 2 {
		m.mu.Unlock()
		return core.PrewarmDeferred
	}
	if existing == nil && len(m.warm) >= 128 {
		var oldest identity
		var expiry time.Time
		for ident, e := range m.warm {
			if warmRetained(ident) {
				continue
			}
			select {
			case <-e.done:
				if expiry.IsZero() || e.expires.Before(expiry) {
					oldest, expiry = ident, e.expires
				}
			default:
			}
		}
		if expiry.IsZero() {
			m.mu.Unlock()
			return core.PrewarmDeferred
		}
		m.removeWarmLocked(oldest)
	}
	// Active playback takes priority over speculation, unless the caller
	// is warming the next thing while the viewer watches (a trailer or
	// the end of a film). A detail warm (a viewer opened a title page) is
	// small and the clearest sign of the next play, so only that viewer's
	// own playback holds it back; other viewers watching do not.
	busy := !metadata && !opts.DuringPlayback
	if busy && reason == core.PrewarmDetail {
		busy = m.userPlaybackActiveLocked(user.ID)
	} else if busy {
		busy = m.hasActivePlaybackLocked()
	}
	if busy {
		m.mu.Unlock()
		return core.PrewarmDeferred
	}
	if upgrade && !existing.detailOnly && (existing.extrasOwner == nil || existing.extrasOwner.Err() != nil) {
		m.mu.Unlock()
		return core.PrewarmDeferred
	}
	if !playProbe {
		budgetReason := "speculative"
		rateLimit := 6
		if reason == core.PrewarmNextEpisode {
			budgetReason = core.PrewarmNextEpisode
		}
		if reason == core.PrewarmDetail {
			budgetReason = core.PrewarmDetail
			rateLimit = 30
		}
		bk := warmBudgetKey{userID: user.ID, reason: budgetReason}
		requests := m.warmRequests[bk]
		recent := requests[:0]
		for _, at := range requests {
			if now.Sub(at) < time.Minute {
				recent = append(recent, at)
			}
		}
		if len(recent) >= rateLimit {
			m.mu.Unlock()
			return core.PrewarmDeferred
		}
		m.warmRequests[bk] = append(recent, now)
	}
	if upgrade {
		if existing.detailOnly {
			// Play never uses this release. Resolve as a normal next-episode job.
			m.removeWarmLocked(id)
		} else {
			existing.headUpgrade = true
			m.wg.Add(1)
			u := *user
			m.mu.Unlock()
			go m.warmNextEpisodeHead(requestCtx, id, existing, &u, caps, opts, prefetchBytes, timeout, report)
			return core.PrewarmScheduled
		}
	}
	profileObj := m.selectProfile(caps, user, key)
	var fg chan context.Context
	var promoted chan struct{}
	if !playProbe {
		fg = make(chan context.Context, 1)
		promoted = make(chan struct{})
	}
	warmParent, markPlay := core.WithExplicitPlayLatch(m.ctx)
	if caps.Protocol == "jellyfin" || caps.Protocol == "emby" {
		warmParent = core.WithoutPlayCacheHints(warmParent)
	}
	if playProbe && previous == 0 && core.ExplicitPlay(requestCtx) {
		markPlay()
	}
	e := &warmEntry{nextEpisode: previous != 0, offset: opts.StartOffset, profileKey: profileKey(profileObj), profileObj: profileObj, caps: caps, done: make(chan struct{}), finished: make(chan struct{}), opened: make(chan struct{}), sourced: make(chan struct{}), foreground: fg, play: markPlay, playProbe: playProbe, plexTap: tap, promoted: promoted, openingPrefetch: prefetchBytes > 0, started: now, expires: now.Add(preResolveTTL)}
	if tap {
		// The queue can stop waiting before we publish the source for Play.
		// Its deadline only limits the extra wait for Matroska track headers.
		if deadline, ok := requestCtx.Deadline(); ok && core.QueuePlayProbe(requestCtx) {
			warmParent = context.WithValue(warmParent, queueTrackDeadline{}, deadline)
		}
		e.missingUsenet = &missingUsenetChecks{}
		e.tapHeaders = &plexTapHeaders{payloads: make(map[string]tapHeaderPayload), changed: make(chan struct{})}
	}
	e.detailPreparation = reason == core.PrewarmDetail && !playProbe && !opts.DuringPlayback
	if e.detailPreparation && caps.Protocol == "jellyfin" {
		e.openingUpdate = make(chan struct{})
	}
	wallStarted := time.Now()
	e.extrasOwner, e.extrasCancel = context.WithCancel(core.WithWarmExtras(core.WithUnattendedSearch(m.ctx)))
	e.extrasUntil = wallStarted.Add(timeout)
	if playProbe && previous == 0 {
		e.revokeExtras()
	}
	// Register the preparation before starting the worker. Play can join
	// this entry during discovery, opening, or probe publication.
	m.warm[id] = e
	u := *user
	m.wg.Add(1)
	m.mu.Unlock()
	// A Home response can finish while its browse warm is still reading
	// the catalogue. Let the measurement follow the admitted job through
	// cleanup, without changing the worker lifetime or waiting on playback.
	var browseDone func()
	if reason == core.PrewarmBrowse {
		browseDone = perftrace.BeginBackgroundWork(requestCtx)
	}
	menuRequest := m.ctx
	var finishMenuHandoff func()
	if reason == core.PrewarmDetail && !opts.DuringPlayback && m.supportsVersionProbes() {
		// Keep the request's measurement active until this warm-up either
		// admits the menu read or exits without one.
		menuRequest = episodeVersionMenuContext(m.ctx, requestCtx, key, caps)
		finishMenuHandoff = perftrace.BeginBackgroundWork(menuRequest)
	}
	go func() {
		defer m.wg.Done()
		if browseDone != nil {
			defer browseDone()
		}
		if finishMenuHandoff != nil {
			defer finishMenuHandoff()
		}
		defer close(e.finished)
		if page != nil {
			defer m.dropReplacedPage(id, e, page)
		}
		var result core.PrefetchResult
		defer func() {
			if report != nil {
				report(result)
			}
		}()
		defer func() {
			m.mu.Lock()
			if e.res == nil && m.warm[id] == e {
				m.removeWarmLocked(id)
				// A warm-up superseded by another title was removed above
				// and is not a miss; neither is one cut short by shutdown.
				if m.ctx.Err() == nil && !playProbe {
					m.recordWarmMissLocked(id)
				}
			}
			m.mu.Unlock()
			e.ready.Do(func() { close(e.done) })
			// Every exit settles the opening. An unproven one is never
			// consumed by Play, but nobody waits on it either.
			e.abandonOpening()
		}()
		var ctx context.Context
		var cancel context.CancelFunc
		if playProbe {
			// Resolve play-time metadata under playback rules so the
			// following stream request can adopt the same source and probe.
			ctx, cancel = context.WithDeadline(core.WithIndexerPurpose(warmParent, core.IndexerPurposePlayback), e.extrasUntil)
		} else {
			parent := core.WithCachedIndexerSearch(core.WithIndexerPurpose(warmParent, core.IndexerPurposeWarmup))
			ctx, cancel = warmPreparationContextWithPromote(parent, max(0, time.Until(e.extrasUntil)), e.foreground, e.promoted)
			if reason == core.PrewarmNextEpisode && cfg.PrefetchNextEpisode {
				ctx = core.WithSpeculativeGrabs(ctx)
			}
		}
		if tap {
			ctx = core.WithPlexTapPreparation(ctx)
			ctx = core.WithPlaybackVersionOffer(ctx, id.variant, offer)
		}
		if e.nextEpisode {
			// Timeline prefetch stays unattended. A client waiting for
			// successor tracks gets a playback probe without explicit Play.
			if !playProbe {
				ctx = core.WithUnattendedSearch(ctx)
				ctx = core.WithNextEpisodeAllowance(ctx, core.NextEpisodeAllowanceFrom(requestCtx))
			}
			probeCtx := ctx
			isSuccessor := sync.OnceValue(func() bool {
				if !playProbe {
					return true // The timeline prefetcher already looked up the successor.
				}
				next, err := m.deps.Catalog.NextEpisode(probeCtx, previous)
				return err == nil && next != nil && next.Key == key
			})
			ctx = core.WithNextEpisodePreparation(ctx, previous, func() bool {
				cache := m.config().Cache
				if cache.DisableSpeculation || cache.Mode == "off" || !cache.PrefetchNextEpisode {
					return false
				}
				ps, ok := m.SessionForSurface(string(caps.Protocol), u.ID, caps.ClientID, previous, "", false)
				return ok && m.SessionLiveness(ps.ID) == core.SessionLivenessPlaying && isSuccessor()
			})
		}
		e.setCancel(cancel)
		ctx = context.WithValue(ctx, warmOpenOwnerKey{}, e)
		if caps.Protocol == "plex" {
			ctx = context.WithValue(ctx, plexHeaderProbeKey{}, &e.headers)
		}
		defer cancel()
		if ctx.Err() != nil || e.openingAborted() {
			return
		}
		if !playProbe && (opts.PlayIntent || reason == core.PrewarmPostPlay || reason == core.PrewarmNextEpisode) {
			hold := time.Duration(0)
			if reason == core.PrewarmDetail {
				hold = onDemandWarmHold
			}
			ctx = core.WithOnDemandWarm(ctx, m.onDemandWarmAdmit(ctx, id, e, wallStarted, hold))
		}
		var title *core.Title
		var err error
		if cachedMetadata {
			cached, ok := m.deps.Catalog.(interface {
				CachedGet(context.Context, core.RatingKey) (*core.Title, error)
			})
			if !ok {
				return
			}
			title, err = cached.CachedGet(ctx, key)
		} else {
			title, err = m.deps.Catalog.Get(ctx, key)
		}
		result.Err = err
		if err != nil || title == nil || (title.IsFutureRelease(m.now()) && !m.HasPlaybackPin(key)) || title.Type == core.TypeShow || title.Type == core.TypeSeason {
			return
		}
		// Detail and track preparation may originate from a page read.
		// The probes can still select a source for tracks without saving
		// runtime verdicts. A background verify sweep can persist them.
		if core.LocalResponse(requestCtx) || (reason == core.PrewarmDetail && report == nil && !opts.DuringPlayback) {
			ctx = context.WithValue(ctx, runtimeVerdictsReadOnlyKey{}, true)
		}
		ctx = withEpisodeRuntimeReprobe(ctx, m.titleWithEffectiveRuntime(title))
		if reason == core.PrewarmDetail && !opts.DuringPlayback {
			defer func() {
				if ctx.Err() == nil && (tap || e.extrasOwner.Err() == nil && time.Now().Before(e.extrasUntil)) {
					m.scheduleVersionProbes(menuRequest, &u, key, caps)
				}
			}()
			if !playProbe && !cachedMetadata && e.extrasOwner.Err() == nil {
				// Queue the filled-slot checks behind Auto's preparation.
				// A picked slot's Play can reuse its check.
				m.scheduleVersionPrechecks(&u, key, caps, "", core.Release{}, detailVersionPrechecks)
			}
		}
		// Warming must not override the source that actually survived the
		// previous playback with the original, slower top-ranked release.
		if ctx.Err() != nil || e.openingAborted() {
			return
		}
		profile := e.profileObj
		var res *core.Resolution
		if !id.exact {
			res = m.resumeResolution(ctx, u.ID, key, profile, caps, strings.TrimSpace(title.Language))
		}
		if releasepolicy.UsesOriginalAudio(profile.ReleaseRules) {
			e.originalAudio = true
			e.originalLanguage = strings.TrimSpace(title.Language)
		}
		u = m.effectiveResolveUser(ctx, u)
		m.mu.Lock()
		e.resolveViewer = u
		m.mu.Unlock()
		session := newSession(randomID(16), id, &u, caps, title, e.profileKey, m.now())
		session.prefer, session.exact, session.offer = id.variant, id.exact, offer
		session.profileAudioLanguage = m.profileAudioLanguage(profile, title)
		session.threeDMode = profile.ThreeDMode
		defer session.stopCancel()
		defer session.sources.seal()
		auto := !id.exact && isAutoVersionSelector(id.variant)
		fromResume := false
		detailOnly := false
		// Warm an eligible preference before reusing a different resume release.
		if res != nil && m.rememberedReleaseMatchesTitle(ctx, res.Release, title) && payloadMatchesTitle(res.NZB, title) &&
			m.ownerPinAllows(session, res.Release.ID) && m.preferenceAllows(session, res.Release.ID, nil) &&
			(cachedMetadata || m.ownerChoiceCovers(session, res.Release.ID) ||
				!m.preparedSourceCoolingDown(ctx, key, id.variant, res) || auto && m.ResumeInProgress(ctx, u.ID, key)) {
			fromResume = true
			if reason == core.PrewarmDetail && !cachedMetadata {
				// Reusing the remembered source skips Resolve/search. Recover only
				// the picker candidates, without delaying or changing that source.
				if refill, ok := m.deps.Resolver.(core.WarmupSearchCacheRefiller); ok && e.extrasOwner.Err() == nil {
					refill.RefillWarmupSearchCache(title)
				}
			}
		} else {
			res = nil
			if cachedMetadata {
				return
			}
		}
		maxAttempts := m.opts.MaxAttempts
		if maxAttempts <= 0 {
			maxAttempts = 4
		}
		if cachedMetadata || id.exact {
			maxAttempts = 1
		}
		var (
			tried              []string
			audioRejected      []core.Release
			alternates         []core.Release
			unknownAudioProbes int
			fallbackGen        *generation
			fallbackRes        *core.Resolution
			fallbackBurned     bool
			chosenGen          *generation
			chosenRes          *core.Resolution
			lastRel            core.Release
			lastErr            error
		)
		rt := newRuntimeTracker(func(g *generation, res *core.Resolution) bool {
			info := g.infoSnapshot()
			if m.knownHardSubbed(ctx, g) && m.hardSubtitleBlocked(ctx, res.Release) {
				return false
			}
			if probedRequiredAudioRejection(profile, title, res.Release, info, false) != "" {
				return false
			}
			if caps.BroadcastBitrateKbps > 0 {
				file := res.Release
				file.Size, file.Info.FullSeason = info.Size, false
				if video := info.Video(); video != nil {
					file.Info.Height = max(file.Info.Height, core.ResolutionTier(video.Width, video.Height))
				}
				if !m.channelSourceAllowed(ctx, session, file) {
					return false
				}
			}
			return true
		})
		defer rt.close(m)
		defer func() {
			if fallbackGen != nil {
				m.dropGeneration(fallbackGen)
			}
		}()
		fallbackInfo := func(size int64) core.MediaInfo {
			info := EstimateInfo(title, caps, profile)
			info.Size = size
			return info
		}
		resolveCtx := ctx
		if playProbe {
			resolveCtx = core.WithPlaybackProbe(ctx)
			if caps.Protocol == "plex" {
				if wanted, preferOriginal, catalogDefault := m.wantedAudioPolicy(session, profile); len(wanted) > 0 {
					var search *core.AudioSearch
					resolveCtx, search = core.WithAudioSearch(resolveCtx, nil)
					setPlexAudioEvidence(search, wanted, m.titleOriginalLanguage(title), preferOriginal, catalogDefault)
				}
			}
		}
		var tapHooks core.PlexTapCandidateHooks
		if e.tapHeaders != nil {
			defer e.tapHeaders.stop()
			tapHooks = e.tapHeaders.hooks(core.WithCatalogViewer(ctx, &u), m, key)
			resolveCtx = core.WithPlexTapCandidateHooks(resolveCtx, tapHooks)
			resolveCtx = core.WithMissingUsenetCheck(resolveCtx, e.missingUsenet.note)
		}
		if page != nil {
			prepared := *page.res
			if next := m.reweighPrepared(resolveCtx, session, &prepared, key); next != nil {
				res, fromResume, alternates = next, false, next.Alternates
			} else if m.adoptPagePick(id, e, page, u) {
				return
			}
		} else if reweigh && fromResume {
			if next := m.reweighPrepared(resolveCtx, session, res, key); next != nil {
				res, fromResume, alternates = next, false, next.Alternates
			}
		}
		// A queue's search for the language ends after queueLanguageWait. It is
		// canceled, not timed out, so that the file it was at gets no bad mark.
		wholeCtx := ctx
		var searchLimit *time.Timer
		searchEnded := func() bool {
			return fallbackGen != nil && ctx.Err() != nil && wholeCtx.Err() == nil && !e.openingAborted()
		}
		for attempt := 0; attempt < maxAttempts; attempt++ {
			if attempt > 0 {
				resetPlexHeaderProbe(ctx)
			}
			if searchEnded() {
				break
			}
			if ctx.Err() != nil || e.openingAborted() {
				return
			}
			if attempt > 0 {
				m.mu.Lock()
				e.opening, e.openingPinned, e.openingTitle = nil, false, nil
				e.probing = false
				e.notifyCandidateChangedLocked()
				m.mu.Unlock()
			}
			if res == nil {
				fromResume = false
				if len(tried) == 0 {
					req := core.ResolveRequest{Title: title, Client: caps, User: &u, Prefer: id.variant, PreferredOnly: id.exact}
					var retryReq core.ResolveRequest
					var hadTransient bool
					if !id.exact {
						pref, _ := m.preferredRelease(session)
						req, retryReq, hadTransient = m.sourceSelectionExclusions(ctx, req, key, pref)
					}
					res, err = m.deps.Resolver.Resolve(resolveCtx, req)
					if err != nil && resolveCtx.Err() == nil && hadTransient &&
						(errors.Is(err, core.ErrNotAvailable) || errors.Is(err, core.ErrNoSources)) {
						// The only copy must remain playable.
						res, err = m.deps.Resolver.Resolve(resolveCtx, retryReq)
					}
					if res == nil && reason == core.PrewarmNextEpisode && ctx.Err() == nil {
						// Nothing Ether knows could be prepared. Look for the
						// episode once instead of leaving it to Play.
						if searcher, ok := m.deps.Resolver.(nextEpisodeSearcher); ok && searcher.SearchNextEpisode(ctx, title) {
							res, err = m.deps.Resolver.Resolve(resolveCtx, req)
						}
					}
					if (err != nil || res == nil) && !id.exact && !playProbe && reason == core.PrewarmDetail && caps.BroadcastBitrateKbps == 0 {
						// A detail page for a title the viewer played keeps that
						// file's stored tracks while no search can answer. The
						// entry serves the page only; Play selects its own source.
						if last := m.lastPlayedResolution(ctx, u.ID, title, profile, caps); last != nil {
							res, err, detailOnly = last, nil, true
						}
					}
				} else if playProbe {
					res, err = m.nextResolutionTracking(resolveCtx, session, &tried, audioRejected, alternates, searchAllAlternates)
				} else {
					res, err = m.nextWarmResolution(ctx, session, &tried, audioRejected, alternates)
				}
				if err != nil || res == nil || id.exact && !res.AcceptsVersion(id.variant) {
					// Keep lastErr paired with lastRel so replacement can reject
					// the failed source when no cached alternate is available.
					break
				}
				if tap {
					for _, id := range res.FailedReleases {
						if !slices.Contains(tried, id) {
							tried = append(tried, id)
						}
					}
				}
				if id := res.PreferenceFailed; id != "" && !slices.Contains(tried, id) {
					tried = append(tried, id) // the warm-up does not return to a failed preference
				}
			}
			m.mu.Lock()
			e.sourceReady, e.detailOnly, e.stored = true, detailOnly, fromResume
			m.mu.Unlock()
			e.markSourced()
			if tapHooks.Choose != nil {
				if res.Release.OpensOnDemand() || res.Release.GrantedLocalFile() || len(res.NZB) == 0 {
					e.tapHeaders.skip(res.Release.ID)
				} else {
					tapHooks.Choose(res.Release)
					tapHooks.Payload(res.Release, res.NZB)
				}
			}
			if len(res.NZB) > 0 {
				res.Release.SourceHash = fmt.Sprintf("%x", sha256.Sum256(res.NZB))
			}
			pinned := m.ownerChoiceCovers(session, res.Release.ID)
			if !pinned && !cachedMetadata && !detailOnly {
				if m.titleReleaseRejected(ctx, key, res.Release) || audioExcluded(audioRejected, res.Release) {
					tried = append(tried, res.Release.ID)
					if len(res.Alternates) > 0 {
						alternates = res.Alternates
					}
					res = nil
					continue
				}
				if m.releaseNamesakeRejected(ctx, session, res.Release) {
					m.markBad(res.Release.ID, "release names the other title")
					tried = append(tried, res.Release.ID)
					if len(res.Alternates) > 0 {
						alternates = res.Alternates
					}
					res = nil
					continue
				}
			}
			needsAudioProbe := false
			if !cachedMetadata && !detailOnly && !pinned {
				if langs, unverified := candidateNeedsAudioVerification(profile, title, res.Release); unverified {
					if unknownAudioProbes >= maxUnknownAudioProbes {
						lastRel, lastErr = res.Release, fmt.Errorf("audio is not in the profile's language (%s)", langs[0])
						tried = append(tried, res.Release.ID)
						if len(res.Alternates) > 0 {
							alternates = res.Alternates
						}
						res = nil
						continue
					}
					unknownAudioProbes++
					needsAudioProbe = true
				}
			}
			openCtx := core.WithCatalogViewer(ctx, &u)
			if pinned {
				openCtx = core.WithOwnerPinnedRelease(openCtx, res.Release.ID)
			}
			if searchEnded() {
				break
			}
			if ctx.Err() != nil || e.openingAborted() {
				return
			}
			if !detailOnly {
				candidate := *res
				m.mu.Lock()
				e.opening = &candidate
				e.openingPinned = pinned
				e.openingTitle = title
				e.notifyCandidateChangedLocked()
				m.mu.Unlock()
			}
			src, finish, err := m.openSource(openCtx, session.sources, res)
			if tap && waitTransientSourceOpen(openCtx, err) && !e.openingAborted() {
				// A recent checkFiles read can be retiring this payload.
				// Give the selected source the same bounded retry as Play.
				src, finish, err = m.openSource(openCtx, session.sources, res)
			}
			if err != nil {
				if searchEnded() {
					break
				}
				if ctx.Err() != nil {
					// The attempt deadline firing on this candidate is the
					// remembering event, however long the open ran.
					if auto && !pinned && !detailOnly && !cachedMetadata &&
						playbackAttemptTimedOut(ctx) && m.ctx.Err() == nil && !e.openingAborted() {
						m.noteTransientAttemptFailure(key, title, res, err)
					}
					return
				}
				m.rememberOpenFailure(session, res.Release, err)
				if auto && !pinned && !detailOnly && !cachedMetadata && !e.openingAborted() && shouldRememberTransientOpenFailure(err, fromResume) {
					m.noteTransientAttemptFailure(key, title, res, err)
				}
				lastRel, lastErr = res.Release, err
				if pinned && res.PreferenceUsed == "" {
					lastErr = pinnedOpenError(res.Release, err)
					break
				}
				if fromResume && reason == core.PrewarmNextEpisode && permanentSourceFailure(err) && !e.isAborted() {
					_ = m.ReplaceWarmSource(ctx, &u, key, caps, res.Release, opts.StartOffset, title.Runtime, err)
					return
				}
				if cachedMetadata || detailOnly {
					break
				}
				tried = append(tried, res.Release.ID)
				if len(res.Alternates) > 0 {
					alternates = res.Alternates
				}
				res = nil
				continue
			}
			if e.detailPreparation && caps.Protocol == "jellyfin" && !detailOnly && !m.claimWarmProbe(ctx, id, e) {
				finish(src.Close())
				return
			}
			m.noteWarmCause(res, src, reason, cacheTitle(*title))
			probeCtx := withDeferredGenerationFills(ctx)
			if !cachedMetadata && !detailOnly {
				probeCtx = withRuntimeTracker(probeCtx, rt)
			}
			cached := m.persistedProbe(ctx, u.ID, key, res.Release.ID, res.NZB)
			if cached == nil && e.tapHeaders != nil {
				// probeGeneration checks release, payload, file scope and
				// size again against the actual playback open.
				cached = e.tapHeaders.probeFor(probeCtx, res.Release.ID)
			}
			generation, err := m.probeGeneration(probeCtx, session, res, src, finish, fallbackInfo, cached)
			if err != nil {
				if searchEnded() {
					break
				}
				if ctx.Err() != nil {
					// The attempt deadline firing on this candidate is the
					// remembering event, however long the probe ran.
					if auto && !pinned && !detailOnly && !cachedMetadata &&
						playbackAttemptTimedOut(ctx) && m.ctx.Err() == nil && !e.openingAborted() {
						m.noteTransientAttemptFailure(key, title, res, err)
					}
					return
				}
				if !errors.Is(err, errRuntimeMismatchDeferred) {
					m.rememberOpenFailure(session, res.Release, err)
					if auto && !pinned && !detailOnly && !cachedMetadata && !e.openingAborted() && shouldRememberTransientOpenFailure(err, fromResume) {
						m.noteTransientAttemptFailure(key, title, res, err)
					}
				}
				lastRel, lastErr = res.Release, err
				if pinned && res.PreferenceUsed == "" {
					lastErr = pinnedOpenError(res.Release, err)
					break
				}
				if fromResume && reason == core.PrewarmNextEpisode && !errors.Is(err, errRuntimeMismatchDeferred) && permanentSourceFailure(err) && !e.isAborted() {
					_ = m.ReplaceWarmSource(ctx, &u, key, caps, res.Release, opts.StartOffset, title.Runtime, err)
					return
				}
				if cachedMetadata || detailOnly {
					break
				}
				tried = append(tried, res.Release.ID)
				if len(res.Alternates) > 0 {
					alternates = res.Alternates
				}
				res = nil
				continue
			}
			res = generation.res
			m.RecordReleaseProbe(ctx, res.Release, res.NZB, generation.infoSnapshot())
			burned := !pinned && !cachedMetadata && !detailOnly && m.knownHardSubbed(ctx, generation)
			if burned && m.hardSubtitleBlocked(ctx, res.Release) {
				m.dropGeneration(generation)
				tried = append(tried, res.Release.ID)
				if len(res.Alternates) > 0 {
					alternates = res.Alternates
				}
				res = nil
				continue
			}
			info := generation.infoSnapshot()
			if reqReason := probedRequiredAudioRejection(profile, title, res.Release, info, fromResume); !pinned && reqReason != "" {
				m.noteSelectionProbe(key, res, info)
				m.log.Debug("prewarm skipped: required audio absent", "key", key, "release", res.Release.Name, "reason", reqReason)
				if (e.nextEpisode || playProbe) && !info.Estimated {
					chosenGen, chosenRes = generation, res
					break
				}
				m.dropGeneration(generation)
				lastRel, lastErr = res.Release, errors.New(reqReason)
				if cachedMetadata || detailOnly || e.nextEpisode || playProbe {
					break
				}
				if needsAudioProbe && unknownAudioProbes < maxUnknownAudioProbes {
					attempt--
				}
				tried = append(tried, res.Release.ID)
				audioRejected = append(audioRejected, res.Release)
				if len(res.Alternates) > 0 {
					alternates = res.Alternates
				}
				res = nil
				continue
			}
			if !pinned && !cachedMetadata && !detailOnly && !fromResume {
				audioOK := m.probedAudioAcceptable(session, profile, info)
				if burned || !audioOK {
					skipReason := "probed release lacks viewer audio language"
					if burned {
						skipReason = "burned-in subtitles detected"
					} else {
						m.noteSelectionProbe(key, res, info)
					}
					m.log.Debug("prewarm trying next candidate", "key", key, "release", res.Release.Name, "reason", skipReason)
					if fallbackGen == nil || (fallbackBurned && !burned) {
						if fallbackGen != nil {
							m.dropGeneration(fallbackGen)
						}
						fallbackGen, fallbackRes, fallbackBurned = generation, res, burned
						if !audioOK && (e.nextEpisode || playProbe && !tap) {
							break
						}
						if !audioOK && tap && searchLimit == nil {
							var stopSearch, stopResolve context.CancelFunc
							ctx, stopSearch = context.WithCancel(ctx)
							resolveCtx, stopResolve = context.WithCancel(resolveCtx)
							defer stopSearch()
							defer stopResolve()
							searchLimit = time.AfterFunc(queueLanguageWait, func() { stopSearch(); stopResolve() })
						}
					} else {
						m.dropGeneration(generation)
					}
					tried = append(tried, res.Release.ID)
					if !audioOK {
						audioRejected = append(audioRejected, res.Release)
					}
					if len(res.Alternates) > 0 {
						alternates = res.Alternates
					}
					res = nil
					continue
				}
			}
			if !pinned && caps.BroadcastBitrateKbps > 0 {
				file := res.Release
				file.Size, file.Info.FullSeason = generation.src.Size(), false
				if video := generation.infoSnapshot().Video(); video != nil {
					file.Info.Height = max(file.Info.Height, core.ResolutionTier(video.Width, video.Height))
				}
				if !m.channelSourceAllowed(ctx, session, file) {
					m.dropGeneration(generation)
					if cachedMetadata || detailOnly {
						break
					}
					tried = append(tried, res.Release.ID)
					if len(res.Alternates) > 0 {
						alternates = res.Alternates
					}
					res = nil
					continue
				}
			}
			chosenGen, chosenRes = generation, res
			break
		}
		if searchLimit != nil {
			searchLimit.Stop()
		}
		cut := chosenGen == nil && searchEnded()
		ctx = wholeCtx
		if cut {
			m.mu.Lock()
			e.opening, e.openingPinned, e.openingTitle = nil, false, nil
			e.notifyCandidateChangedLocked()
			m.mu.Unlock()
		}
		if chosenGen == nil && fallbackGen != nil {
			if tap && !cut && ctx.Err() == nil {
				// The app keeps the tracks of its queue, so Play must not go
				// on to other files after the queue has listed this one.
				settled := *fallbackRes
				settled.AudioSettled = true
				fallbackRes = &settled
			}
			chosenGen, chosenRes = fallbackGen, fallbackRes
			fallbackGen = nil
		}
		if chosenGen == nil && !cachedMetadata && !detailOnly && ctx.Err() == nil {
			if g, fRes, med, disagree, ok := rt.takeFallback(); ok {
				m.recordConsensusRuntime(ctx, title, med, true)
				for _, r := range disagree {
					if err := m.rejectRuntimeRelease(ctx, session, r); err != nil {
						m.log.Debug("persist runtime rejection failed", "key", title.Key, "release", r.ID, "err", err)
					}
				}
				m.log.Info("probed runtime consensus overrides catalogue runtime",
					"key", key, "release", fRes.Release.Name, "consensus", med, "catalogue", title.Runtime, "fallback", true)
				chosenGen, chosenRes = g, fRes
			}
		}
		if ctx.Err() == nil {
			rt.commitPendingRejections(ctx, m, session)
		}
		if chosenGen == nil {
			result.Err = lastErr
			if reason == core.PrewarmNextEpisode && lastRel.ID != "" && lastErr != nil && !e.isAborted() {
				replaceCtx, cancel := context.WithDeadline(e.extrasOwner, e.extrasUntil)
				result = measureWarmRead(replaceCtx, report != nil, func(ctx context.Context) error {
					return m.ReplaceWarmSource(ctx, &u, key, caps, lastRel, opts.StartOffset, title.Runtime, lastErr)
				})
				cancel()
			}
			return
		}
		generation, res := chosenGen, chosenRes
		defer m.dropGeneration(generation)
		defer func() {
			e.abandonOpening()
			// A Play that joined this open keeps the source alive until
			// its own generation has taken a reference through openShared.
			e.cancelMu.Lock()
			released := e.claimsReleased
			e.cancelMu.Unlock()
			if released != nil {
				select {
				case <-released:
				case <-m.ctx.Done():
				}
			}
			m.mu.Lock()
			e.activeSource = nil
			m.mu.Unlock()
		}()
		fillCtx, cancelFills := context.WithDeadline(e.extrasOwner, e.extrasUntil)
		defer cancelFills()
		if !opts.MetadataOnly && ctx.Err() == nil && fillCtx.Err() == nil {
			m.startGenerationFills(fillCtx, generation)
			defer generation.fills.Wait()
		}
		infoSnap := generation.infoSnapshot()
		facts := &probeCache{releaseID: res.Release.ID, info: infoSnap, warmReads: generation.warmReads, points: indexPointsOf(infoSnap.Keyframes), pointsSource: infoSnap.KeyframesSource}
		if len(facts.points) == 0 {
			facts.points = generation.timeMapSnapshot().Points
			facts.pointsSource = ""
		}
		if runtimeVerdictsReadOnly(ctx) && title.Type == core.TypeEpisode {
			agreed := rt.agreedRuntime()
			if shortEpisodeRuntime(title, agreed) && durationsAgree(agreed, infoSnap.Duration) {
				facts.consensusRuntime = agreed
				facts.consensusExpected = title.Runtime
				if len(res.NZB) > 0 {
					facts.nzbHash = nzbHash(res.NZB)
				}
				facts.fileScope = encodeFileScope(res.Release.SelectedFileScope())
			}
		}
		if facts.info.Estimated || facts.info.StreamListIncomplete {
			facts = nil
		}
		if !metadata && (automaticReserve || reason == core.PrewarmDetail && cfg.DetailBytes <= 0 || reason == core.PrewarmNextEpisode) {
			prefetchBytes = openingPrefetchBytes(prefetchBytes, generation.src.Size(), generation.infoSnapshot().Duration)
		}

		// Publish the probe before optional window I/O. If the opening
		// prefetch is still pending, Play can verify the first bytes itself.
		m.mu.Lock()
		if m.warm[id] != e || ctx.Err() != nil || e.openingAborted() {
			m.mu.Unlock()
			return
		}
		e.res, e.probe, e.runtime, e.detailOnly = res, facts, title.Runtime, detailOnly
		e.resolvedAt = m.now()
		e.sourceTracksOpenedAt = time.Now()
		e.activeSource, _ = generation.share.(*sharedSource)
		e.openingPrefetch = prefetchBytes > 0 && !detailOnly
		if !usenetWarm(res) || !e.openingPrefetch {
			e.markOpeningReady()
		}
		e.ready.Do(func() { close(e.done) })
		played := e.plexTap
		m.mu.Unlock()
		if facts != nil && e.detailPreparation && m.deps.OnDetailTracks != nil {
			m.deps.OnDetailTracks(title, &u, caps, res.Release, facts.info)
		} else if facts != nil && played && m.deps.OnPlayTracks != nil {
			m.deps.OnPlayTracks(title, &u, caps, res.Release, facts.info)
		}
		if facts != nil && !facts.info.Estimated {
			m.RecordReleaseProbe(ctx, res.Release, res.NZB, facts.info)
		}
		m.log.Debug("prewarm ready", "key", key, "reason", reason, "release", res.Release.Name, "prefetch", prefetchBytes, "detailOnly", detailOnly)
		if prefetchBytes <= 0 || detailOnly {
			if source, ok := generation.share.(*sharedSource); ok && tap {
				// The app asks for its stream as soon as it has the queue.
				// Keep the file open for it instead of opening it twice.
				source.awaitJoin(ctx, playHandoffWait)
			}
			return
		}
		resumeOffset := opts.StartOffset
		if reason == core.PrewarmDetail && resumeOffset <= 0 && m.deps.State != nil {
			if status, err := m.deps.State.Get(ctx, u.ID, key); err == nil {
				resumeOffset = status.ViewOffset
			}
		}
		warmOffset := int64(0)
		if resumeOffset > 0 && facts != nil {
			tm := TimeMap{Size: generation.src.Size(), Duration: facts.info.Duration, Points: facts.points}
			lo, hi := warmSpanFor(tm, resumeOffset, resumeOffset+25*time.Second)
			warmOffset = lo
			prefetchBytes = min(hi-lo, int64(256<<20))
		}
		if cfg.BudgetBytes > 0 {
			prefetchBytes = min(prefetchBytes, cfg.BudgetBytes/10)
		}
		prefetchCtx := ctx
		if !usenetWarm(res) {
			// These sources proved their opening during the probe. Warming
			// a window and its tail can yield independently of Play.
			prefetchCtx = fillCtx
		}
		if e.openingAborted() || prefetchCtx.Err() != nil {
			return
		}
		prefetchCtx = core.WithWarmReadWindow(core.WithReadOrigin(core.WithWarmExtras(prefetchCtx), "playback.prewarm", string(reason)), generation.warmReads)
		result = measureWarmRead(prefetchCtx, report != nil, func(ctx context.Context) error {
			return m.deps.Engine.Prefetch(ctx, res.Release.ID, res.NZB, warmOffset, prefetchBytes)
		})
		if err := result.Err; err != nil {
			if e.isAborted() || prefetchCtx.Err() != nil {
				return
			}
			if permanentSourceFailure(err) {
				// Leave a revocation owner for replacement until it settles.
				m.mu.Lock()
				e.res, e.probe = nil, nil
				e.abandonOpening()
				m.mu.Unlock()
				cancelFills()
				defer func() {
					m.mu.Lock()
					if m.warm[id] == e {
						m.removeWarmLocked(id)
					}
					m.mu.Unlock()
				}()
				m.rememberOpenFailure(session, res.Release, err)
				if m.ownerChoiceCovers(session, res.Release.ID) {
					return
				}
				if reason == core.PrewarmNextEpisode {
					replaceCtx, cancel := context.WithDeadline(e.extrasOwner, e.extrasUntil)
					result = measureWarmRead(replaceCtx, report != nil, func(ctx context.Context) error {
						return m.ReplaceWarmSource(ctx, &u, key, caps, res.Release, resumeOffset, title.Runtime, err)
					})
					cancel()
				} else {
					m.markBad(res.Release.ID, "opening prefetch: "+err.Error())
				}
				m.log.Warn("prepared opening rejected", "key", key, "release", res.Release.ID, "err", err)
			} else {
				// Keep the probe and let Play open the source under its own
				// budget even if the optional prefetch did not finish.
				m.log.Info("opening prefetch incomplete", "key", key, "release", res.Release.ID, "err", err, "warmupEnded", ctx.Err() != nil)
			}
			return
		}
		e.markOpeningReady()
		if report != nil {
			report(result)
			report = nil
		}
		m.log.Info("opening prefetch completed", "key", key, "release", res.Release.ID, "bytes", prefetchBytes)
		// Seek indexes are optional for starting playback. Keep filling one
		// under the warm-up budget, but never hold the ready signal for it.
		select {
		case <-generation.indexReady:
		case <-fillCtx.Done():
			return
		case <-ctx.Done():
			return
		}
		completeInfo := generation.infoSnapshot()
		complete := &probeCache{releaseID: res.Release.ID, info: completeInfo, warmReads: generation.warmReads, points: indexPointsOf(completeInfo.Keyframes), pointsSource: completeInfo.KeyframesSource}
		if len(complete.points) == 0 {
			complete.points = generation.timeMapSnapshot().Points
			complete.pointsSource = ""
		}
		if !complete.info.Estimated && !complete.info.StreamListIncomplete {
			m.mu.Lock()
			if m.warm[id] == e {
				e.probe = complete
			}
			m.mu.Unlock()
		}
	}()
	return core.PrewarmScheduled
}

func measureWarmRead(ctx context.Context, measure bool, read func(context.Context) error) core.PrefetchResult {
	if measure {
		return core.MeasurePrefetch(ctx, read)
	}
	return core.PrefetchResult{Err: read(ctx)}
}

// openingPrefetchBytes sizes a warm opening at about 25 seconds of media.
func openingPrefetchBytes(base, size int64, duration time.Duration) int64 {
	if duration <= 0 {
		return base
	}
	return min(int64(256<<20), max(int64(8<<20), int64(float64(size)*25/duration.Seconds())))
}

// warmNextEpisodeHead adds bytes to a metadata warm without opening another
// source. It can wait for a resolving entry under the next-episode job's
// own deadline, while foreground Play can still revoke the optional read.
func (m *Manager) warmNextEpisodeHead(requestCtx context.Context, id identity, e *warmEntry, user *core.User, caps core.ClientCaps, opts core.PrewarmOptions, length int64, timeout time.Duration, report func(core.PrefetchResult)) {
	defer m.wg.Done()
	var result core.PrefetchResult
	defer func() {
		if report != nil {
			report(result)
		}
	}()
	defer func() {
		m.mu.Lock()
		e.headUpgrade = false
		m.mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(core.WithIndexerPurpose(e.extrasOwner, core.IndexerPurposeWarmup), timeout)
	defer cancel()
	select {
	case <-e.done:
	case <-ctx.Done():
		result.Err = ctx.Err()
		return
	}
	m.mu.Lock()
	if m.warm[id] != e || e.res == nil || ctx.Err() != nil {
		m.mu.Unlock()
		result.Err = core.ErrNotAvailable
		return
	}
	if e.detailOnly {
		m.removeWarmLocked(id)
		m.mu.Unlock()
		if m.prewarm(requestCtx, user, id.key, caps, opts, false, false, report) == core.PrewarmScheduled {
			report = nil // the replacement worker owns the callback
		}
		return
	}
	res, probe, runtime := *e.res, e.probe, e.runtime
	m.mu.Unlock()

	if probe != nil {
		if probe.info.Size > 0 {
			length = openingPrefetchBytes(length, probe.info.Size, probe.info.Duration)
		}
		ctx = core.WithWarmReadWindow(ctx, probe.warmReads)
	}
	if budget := m.config().Cache.BudgetBytes; budget > 0 {
		length = min(length, budget/10)
	}
	if length <= 0 {
		return
	}
	ctx = core.WithReadOrigin(ctx, "playback.prewarm", core.PrewarmNextEpisode)
	// From offset zero the debrid engine warms both the head and the tail.
	result = measureWarmRead(ctx, report != nil, func(ctx context.Context) error {
		return m.deps.Engine.Prefetch(ctx, res.Release.ID, res.NZB, 0, length)
	})
	if result.Err == nil {
		m.mu.Lock()
		e.openingPrefetch = true
		m.mu.Unlock()
		m.log.Info("opening prefetch completed", "key", id.key, "release", res.Release.ID, "bytes", length)
		return
	}
	if ctx.Err() != nil || !permanentSourceFailure(result.Err) {
		return
	}
	// Let the publishing worker settle before clearing its resolution,
	// otherwise it can mistake this for a resolve miss and cancel replacement.
	select {
	case <-e.finished:
	case <-ctx.Done():
		return
	}

	m.mu.Lock()
	if m.warm[id] != e || ctx.Err() != nil {
		m.mu.Unlock()
		return
	}
	e.res, e.probe = nil, nil
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		if m.warm[id] == e {
			m.removeWarmLocked(id)
		}
		m.mu.Unlock()
	}()
	failure := result.Err
	title, err := m.deps.Catalog.Get(ctx, id.key)
	if err != nil || title == nil {
		return
	}
	choice := &session{ident: id, title: title, caps: caps, user: m.effectiveResolveUser(ctx, *user)}
	if m.ownerChoiceCovers(choice, res.Release.ID) {
		return
	}
	result = measureWarmRead(ctx, report != nil, func(ctx context.Context) error {
		return m.ReplaceWarmSource(ctx, user, id.key, caps, res.Release, opts.StartOffset, runtime, failure)
	})
	m.log.Warn("prepared opening rejected", "key", id.key, "release", res.Release.ID, "err", failure)
}

func (m *Manager) nextWarmResolution(ctx context.Context, s *session, tried *[]string, audioRejected []core.Release, alternates []core.Release) (*core.Resolution, error) {
	if m.deps.Vault == nil || len(alternates) == 0 {
		return nil, core.ErrNotAvailable
	}
	pref, _ := m.preferredRelease(s)
	req, _, _ := m.sourceSelectionExclusions(ctx, core.ResolveRequest{
		Prefer: s.prefer, PreferredOnly: s.exact, Exclude: append(slices.Clone(*tried), s.caps.BroadcastExclude...), ExcludeReleases: audioRejected,
	}, s.ident.key, pref)
	exclusions := req.ReleaseExclusions()
	gate := m.preferenceGate(s, req.Exclude)
	for i, alt := range alternates {
		if alt.ID == "" || !m.sourceAllowedByAlwaysUsenet(alt) || !m.ownerPinAllows(s, alt.ID) || gate.blocks(alt.ID) || !m.channelSourceAllowed(ctx, s, alt) || m.titleReleaseRejected(ctx, s.ident.key, alt) || m.releaseNamesakeRejected(ctx, s, alt) || exclusions.Match(alt) != core.ReleaseNotExcluded || !m.releaseMatchesTitle(ctx, alt, s.title) {
			continue
		}
		vk := vault.KeyOf(alt)
		if vk == "" && strings.HasPrefix(alt.ContentID, "nzb:") {
			vk = vault.Key(alt.ContentID)
		}
		if vk == "" {
			continue
		}
		rec, err := m.deps.Vault.Get(ctx, vk)
		if err != nil || rec == nil || len(rec.XML) == 0 {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			continue
		}
		res := &core.Resolution{
			Title:      s.ident.key,
			Release:    alt,
			NZB:        rec.XML,
			Alternates: slices.Clone(alternates[i+1:]),
			ResolvedAt: m.now(),
		}
		if !excludedResolution(exclusions, res) {
			return res, nil
		}
	}
	return nil, core.ErrNotAvailable
}

// lastPlayedResolution is the release that last served the viewer's title,
// for a detail warm-up whose Resolve found no source. Unlike
// resumeResolution it does not require the profile selection key the
// release was chosen under, so a page opened with other capabilities (home
// versus away) still lists that file's stored tracks. The release must
// still match the title, be allowed by the source preference, carry no open
// failure or title rejection, satisfy the current profile's release rules
// and original-audio language, and fit these caps and the profile's height,
// codec, HDR and size bounds as far as its name and size tell.
// resumePoint already drops a blocked release and an episode payload for
// another episode. The warm entry built from it is detailOnly: Play
// discards it and selects under its own profile.
func (m *Manager) lastPlayedResolution(ctx context.Context, userID int64, title *core.Title, profile core.QualityProfile, caps core.ClientCaps) *core.Resolution {
	rp, err := m.resumePointForTitle(ctx, userID, title.Key, title, true)
	if err != nil || rp == nil || len(rp.NZB) == 0 || !m.resumeSourceAllowed(rp.Release) ||
		!m.rememberedReleaseMatchesTitle(ctx, rp.Release, title) || m.titleReleaseRejected(ctx, title.Key, rp.Release) {
		return nil
	}
	lang := strings.TrimSpace(title.Language)
	if !rememberedOriginalAudioCurrent(profile, rp.originalLanguage, lang, rp.Release) {
		return nil
	}
	if pol, err := releasepolicy.Compile(profile.ReleaseRules); err != nil || pol.Evaluate(rp.Release, releasepolicy.Context{OriginalLanguage: lang}).Rejected {
		return nil
	}
	res := &core.Resolution{Title: title.Key, Release: rp.Release, NZB: rp.NZB, HealthVerified: rp.HealthVerified, ResolvedAt: rp.UpdatedAt}
	if !warmAcceptable(&warmEntry{res: res, profileObj: profile, runtime: title.Runtime}, profile, caps, lang) {
		return nil
	}
	return res
}

const (
	// onDemandWarmHold is how long a detail page must stay the device's
	// current title before its warm-up may open an add-on stream: opening
	// another title's page aborts the warm-up first.
	onDemandWarmHold = 2500 * time.Millisecond
	// One add-on stream per viewer per onDemandWarmViewerGap, and at most
	// onDemandWarmAddonLimit per add-on per onDemandWarmAddonWindow.
	onDemandWarmViewerGap   = time.Minute
	onDemandWarmAddonLimit  = 6
	onDemandWarmAddonWindow = 10 * time.Minute
)

// onDemandWarmAdmit is the budget behind core.WithOnDemandWarm for one
// warm-up: after the hold, the entry must still be the device's current
// warm-up, the viewer must not have warmed an add-on stream within the gap,
// and the add-on must be under its window limit.
func (m *Manager) onDemandWarmAdmit(ctx context.Context, id identity, e *warmEntry, started time.Time, hold time.Duration) func(core.Release) bool {
	return func(rel core.Release) bool {
		if !e.isPromoted() {
			if wait := time.Until(started.Add(hold)); wait > 0 {
				t := time.NewTimer(wait)
				select {
				case <-t.C:
				case <-e.promoted:
					t.Stop()
				case <-ctx.Done():
					t.Stop()
					return false
				}
			}
		}
		if ctx.Err() != nil || !core.IsSpeculative(ctx) || e.isPromoted() {
			return ctx.Err() == nil // Play took the warm-up over: normal rules apply
		}
		addon := rel.IndexerID
		if addon == "" {
			addon = rel.Indexer
		}
		now := m.now()
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.closed || m.warm[id] != e {
			return false
		}
		if at, ok := m.onDemandWarmAt[id.userID]; ok && now.Sub(at) < onDemandWarmViewerGap {
			return false
		}
		recent := m.onDemandWarmByAddon[addon][:0]
		for _, at := range m.onDemandWarmByAddon[addon] {
			if now.Sub(at) < onDemandWarmAddonWindow {
				recent = append(recent, at)
			}
		}
		if len(recent) >= onDemandWarmAddonLimit {
			m.onDemandWarmByAddon[addon] = recent
			return false
		}
		if m.onDemandWarmAt == nil {
			m.onDemandWarmAt = map[int64]time.Time{}
		}
		if m.onDemandWarmByAddon == nil {
			m.onDemandWarmByAddon = map[string][]time.Time{}
		}
		m.onDemandWarmAt[id.userID] = now
		m.onDemandWarmByAddon[addon] = append(recent, now)
		m.log.Info("warm-up opens one add-on stream", "key", id.key, "release", rel.Name, "addon", rel.Indexer)
		return true
	}
}

// warmFacts are the release properties a Play-time profile is checked
// against, from the cached probe when there is one, else the parsed
// release name.
type warmFacts struct {
	height   int
	codec    string
	hdr      bool
	dv       bool
	size     int64
	duration time.Duration
	bitrate  int
	known    bool // at least one property was known
}

func (e *warmEntry) facts() warmFacts {
	var f warmFacts
	if e.probe != nil {
		info := e.probe.info
		f.size, f.duration = info.Size, info.Duration
		f.bitrate = info.BitrateKbps
		if v := info.Video(); v != nil {
			f.height, f.codec = warmResolutionHeight(v.Width, v.Height), v.Codec
			f.hdr = v.ColorTransfer == "smpte2084" || v.ColorTransfer == "arib-std-b67"
			f.dv = v.DolbyVision
		}
		f.known = f.height > 0 || f.codec != "" || f.size > 0
		return f
	}
	if e.res != nil {
		ri := e.res.Release.Info
		f.height, f.codec, f.hdr, f.dv = ri.Height, ri.VideoCodec, ri.HDR10, ri.DolbyVision
		f.size, f.duration = e.res.Release.Size, e.runtime
		f.known = f.height > 0 || f.codec != "" || f.size > 0
	}
	return f
}

// warmAcceptable reports whether the warm release is acceptable for the
// Play-time profile and caps. The detail request that produced the warm
// entry derived caps without decision query params or the client-profile
// extra, so its profile name frequently differs from the Play-time one
// for the same device; equality is sufficient but not required. Unknown
// properties never reject; with no facts at all, the Play-time profile
// must be at least as permissive as the warm one.
func warmAcceptable(e *warmEntry, profile core.QualityProfile, caps core.ClientCaps, originalLanguage string) bool {
	if e == nil || e.res == nil {
		return false
	}
	if !reflect.DeepEqual(e.profileObj.ReleaseRules, profile.ReleaseRules) ||
		!reflect.DeepEqual(e.profileObj.PluginScores, profile.PluginScores) {
		return false
	}
	if e.originalAudio && e.originalLanguage != strings.TrimSpace(originalLanguage) {
		return false
	}
	f := e.facts()
	if caps.Download && !sourceFitsBitrate(f.size, f.duration, f.bitrate, caps.MaxBitrateKbps) {
		return false
	}
	if !f.known {
		w := e.profileObj
		heightOK := profile.MaxHeight == 0 || w.MaxHeight == 0 || profile.MaxHeight >= w.MaxHeight
		return heightOK && profile.MinHeight <= w.MinHeight &&
			(profile.AllowHDR || !w.AllowHDR) && (profile.AllowDolbyVision || !w.AllowDolbyVision)
	}
	capHeight := profile.MaxHeight
	if caps.Download && caps.MaxHeight > 0 && (capHeight == 0 || caps.MaxHeight < capHeight) {
		capHeight = caps.MaxHeight
	}
	if capHeight > 0 && f.height > capHeight {
		return false
	}
	if profile.MinHeight > 0 && f.height > 0 && f.height < profile.MinHeight {
		return false
	}
	if (caps.Download || caps.NoVideoTranscode) && !caps.DeferSourceCodecValidation && f.codec != "" && len(caps.VideoCodecs) > 0 &&
		!caps.SupportsVideo(f.codec) && !caps.OriginalSourceVideoCandidate("", f.codec) {
		return false
	}
	if f.hdr && !(profile.AllowHDR && (!caps.Download || caps.HDR10)) {
		return false
	}
	if f.dv && !(profile.AllowDolbyVision && (!caps.Download || caps.DolbyVision)) {
		return false
	}
	if f.size > 0 && f.duration > 0 {
		mbPerMin := float64(f.size) / (1024 * 1024) / f.duration.Minutes()
		minMBPerMin, maxMBPerMin := profile.SizeBoundsForKey(e.res.Title)
		if maxMBPerMin > 0 && mbPerMin > maxMBPerMin {
			return false
		}
		// The resolver applied the current profile's release size floor
		// before the warm-up opened the file. Its probed size and duration
		// can differ from the catalogue facts used in ranking, especially
		// for packs. Recheck the floor when the viewer changes profiles.
		if minMBPerMin > 0 && mbPerMin < minMBPerMin && e.profileKey != profileKey(profile) {
			return false
		}
	}
	return true
}

// hasExactProbe is called under Manager.mu.
func (e *warmEntry) hasExactProbe() bool {
	select {
	case <-e.done:
		return e.probe != nil && !e.probe.info.Estimated && len(e.probe.info.Streams) > 0
	default:
		return false
	}
}

func (m *Manager) findWarmEntryLocked(ctx context.Context, user *core.User, caps core.ClientCaps, key core.RatingKey, now time.Time) *warmEntry {
	if caps.ClientID != "" {
		if surf := m.playbackSurface(string(caps.Protocol)); surf != "" {
			if e := m.warm[identity{userID: user.ID, clientID: caps.ClientID, key: key, surface: surf}]; e != nil && now.Before(e.expires) {
				return e
			}
		}
		if e := m.warm[identity{userID: user.ID, clientID: caps.ClientID, key: key}]; e != nil && now.Before(e.expires) {
			return e
		}
	}
	// A profile match alone cannot identify the file in this Plex queue.
	// Another device's tap or an explicit pick can have different tracks.
	if caps.Protocol == "plex" {
		return nil
	}
	if m.deps.SelectProfile == nil {
		return nil
	}
	var pk string
	var selected bool
	for ident, e := range m.warm {
		if ident.userID != user.ID || ident.key != key || !now.Before(e.expires) {
			continue
		}
		if !selected {
			pk = profileKey(m.selectReadProfile(ctx, caps, user, key))
			selected = true
		}
		if e.profileKey == pk {
			return e
		}
	}
	return nil
}

// DiscardWarm drops and cancels the warm entry for this user/client/key, so
// the next Prepare resolves afresh. The broker calls it when a device's caps
// widened after a detail page warmed the title with its earlier caps.
func (m *Manager) DiscardWarm(user *core.User, caps core.ClientCaps, key core.RatingKey) {
	if user == nil || caps.ClientID == "" {
		return
	}
	id := identity{userID: user.ID, clientID: caps.ClientID, key: key, surface: m.playbackSurface(string(caps.Protocol))}
	m.mu.Lock()
	if e := m.warm[id]; e != nil && !e.plexTap {
		m.removeWarmLocked(id)
	}
	m.mu.Unlock()
}

// WarmProbeInfo returns the probed media info of a completed warm-up for
// this user/client/key, for metadata/play-queue rendering before Play
// (core.WarmProber). It never blocks on a warm-up still in flight and never
// consumes the entry: the later Play still takes it via takeWarmResolution.
func (m *Manager) WarmProbeInfo(user *core.User, caps core.ClientCaps, key core.RatingKey) (core.MediaInfo, bool) {
	info, _, ok := m.WarmProbeRelease(user, caps, key)
	return info, ok
}

// PlayPick returns the tracks of the file that a pressed Play has picked for
// this device. pending is set while it is still picking. A playback saved since
// then tells more than the pick.
func (m *Manager) PlayPick(ctx context.Context, user *core.User, caps core.ClientCaps, key core.RatingKey) (info core.MediaInfo, pending, ok bool) {
	if user == nil || caps.ClientID == "" {
		return core.MediaInfo{}, false, false
	}
	m.mu.Lock()
	e := m.findWarmEntryLocked(ctx, user, caps, key, m.now())
	var picked time.Time
	if e != nil && e.plexTap {
		select {
		case <-e.done:
			if !e.detailOnly && e.hasExactProbe() {
				info, picked = e.probe.info, e.resolvedAt
			}
		default:
			pending = true
		}
	}
	m.mu.Unlock()
	if picked.IsZero() {
		return core.MediaInfo{}, pending, false
	}
	if saved, err := m.resumePointForTitle(ctx, user.ID, key, nil, false); err == nil && saved != nil && !saved.UpdatedAt.Before(picked) {
		return core.MediaInfo{}, false, false
	}
	return info, false, true
}

// PlayReweighs reports whether Auto weighs a stored or prepared source against
// the offers of today when Play is pressed (preparedAutoRechecker). A title the
// viewer is in the middle of keeps its source.
func (m *Manager) PlayReweighs(ctx context.Context, user *core.User, key core.RatingKey) bool {
	_, rechecks := m.deps.Resolver.(preparedAutoRechecker)
	return rechecks && user != nil && !key.IsPluginKey() && !m.ResumeInProgress(ctx, user.ID, key)
}

// pickedByPlay reports a source that Play takes without weighing it again.
func (e *warmEntry) pickedByPlay(now time.Time) bool {
	if !e.plexTap && !e.playProbe {
		return false
	}
	select {
	case <-e.done:
		return now.Sub(e.resolvedAt) < playProbeReuseWindow
	default:
		return true
	}
}

// reweighPrepared weighs prepared as an Auto Play does and returns the source
// that replaces it, or nil when it stays.
func (m *Manager) reweighPrepared(ctx context.Context, s *session, prepared *core.Resolution, key core.RatingKey) *core.Resolution {
	checker, ok := m.deps.Resolver.(preparedAutoRechecker)
	if !ok || m.ownerChoiceCovers(s, prepared.Release.ID) {
		return nil
	}
	req, _, _ := m.sourceSelectionExclusions(ctx, core.ResolveRequest{Title: s.title, Client: s.caps, User: &s.user, Prefer: s.prefer, Exclude: slices.Clone(prepared.FailedReleases)}, key, "")
	next, err := checker.RecheckPreparedAuto(ctx, req, prepared)
	if err != nil || next == nil || next.Release.ID == prepared.Release.ID && bytes.Equal(next.NZB, prepared.NZB) {
		return nil
	}
	return next
}

// adoptPagePick makes the page's prepared source the one Play picked, in place
// of the entry e that weighed it.
func (m *Manager) adoptPagePick(id identity, e, page *warmEntry, viewer core.User) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.warm[id] != e || page.isAborted() {
		return false
	}
	page.plexTap, page.resolvedAt, page.resolveViewer = true, m.now(), viewer
	page.expires = m.now().Add(preResolveTTL)
	m.warm[id], e.successor = page, page
	e.ready.Do(func() { close(e.done) })
	return true
}

// dropReplacedPage ends the page's entry unless Play kept its source.
func (m *Manager) dropReplacedPage(id identity, e, page *warmEntry) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.warm[id] != page && e.successor != page {
		page.abort()
	}
}

// HoldsSource reports whether a Play of key could start from a source Ether
// already has: a finished warm-up, or a local file. It searches for nothing.
func (m *Manager) HoldsSource(ctx context.Context, user *core.User, key core.RatingKey, caps core.ClientCaps) bool {
	if user == nil {
		return false
	}
	if _, warm := m.WarmProbeInfo(user, caps, key); warm {
		return true
	}
	lookup, ok := m.deps.Catalog.(core.StoredTitleLookup)
	if !ok {
		return false
	}
	title, err := lookup.StoredTitle(ctx, key)
	return err == nil && title != nil && m.mayHaveLocalFile(ctx, core.ResolveRequest{Title: title, Client: caps, User: user})
}

// WarmProbeInfoForPage uses preloaded title policy when checking another
// device's warm probe against the current profile.
func (m *Manager) WarmProbeInfoForPage(ctx context.Context, user *core.User, caps core.ClientCaps, key core.RatingKey) (core.MediaInfo, bool) {
	info, _, ok := m.warmProbeRelease(ctx, user, caps, key)
	return info, ok
}

// WarmProbeRelease pairs the probe with the release it describes.
func (m *Manager) WarmProbeRelease(user *core.User, caps core.ClientCaps, key core.RatingKey) (core.MediaInfo, string, bool) {
	return m.warmProbeRelease(context.Background(), user, caps, key)
}

func (m *Manager) WarmSourceTrackFacts(ctx context.Context, user *core.User, caps core.ClientCaps, key core.RatingKey) (core.Release, time.Time, bool) {
	if user == nil || caps.ClientID == "" {
		return core.Release{}, time.Time{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.findWarmEntryLocked(ctx, user, caps, key, m.now())
	if e == nil || e.probe == nil || e.res == nil || e.probe.releaseID != e.res.Release.ID || e.probe.info.Estimated || e.probe.info.StreamListIncomplete {
		return core.Release{}, time.Time{}, false
	}
	return e.res.Release, e.sourceTracksOpenedAt, true
}

func (m *Manager) warmProbeRelease(ctx context.Context, user *core.User, caps core.ClientCaps, key core.RatingKey) (core.MediaInfo, string, bool) {
	if user == nil || caps.ClientID == "" {
		return core.MediaInfo{}, "", false
	}
	now := m.now()
	m.mu.Lock()
	e := m.findWarmEntryLocked(ctx, user, caps, key, now)
	m.mu.Unlock()
	if e == nil {
		return core.MediaInfo{}, "", false
	}
	select {
	case <-e.done:
	default:
		return core.MediaInfo{}, "", false
	}
	m.mu.Lock()
	probe := e.probe
	m.mu.Unlock()
	if probe == nil || probe.info.Estimated || len(probe.info.Streams) == 0 {
		return core.MediaInfo{}, "", false
	}
	return probe.info, probe.releaseID, true
}

// ObserveDetailProbe observes only the detail preparation for this exact
// account, device, surface and item. It also handles a probe that finished
// between rendering the placeholders and claiming the completion.
func (m *Manager) ObserveDetailProbe(user *core.User, caps core.ClientCaps, key core.RatingKey) func(context.Context) bool {
	if user == nil || caps.ClientID == "" {
		return nil
	}
	id := identity{userID: user.ID, clientID: caps.ClientID, key: key, surface: m.playbackSurface(string(caps.Protocol))}
	m.mu.Lock()
	e := m.warm[id]
	if e == nil || (!e.detailPreparation && !e.plexTap) || e.detailProbeObserved || !m.now().Before(e.expires) {
		m.mu.Unlock()
		return nil
	}
	e.detailProbeObserved = true
	m.mu.Unlock()

	return func(ctx context.Context) bool {
		select {
		case <-ctx.Done():
			return false
		case <-e.done:
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		return ctx.Err() == nil && m.warm[id] == e && m.now().Before(e.expires) &&
			e.probe != nil && !e.probe.info.Estimated && e.probe.info.HasPlayableMedia()
	}
}

// WaitWarmProbe waits up to budget for an already-scheduled warm-up for this
// user/client/key to finish probing, returning its probed media info when
// ready (core.WarmProbeWaiter). It never cancels the background warm-up when
// budget expires.
func (m *Manager) WaitWarmProbe(ctx context.Context, user *core.User, caps core.ClientCaps, key core.RatingKey, budget time.Duration) (core.MediaInfo, bool) {
	if user == nil || caps.ClientID == "" {
		return core.MediaInfo{}, false
	}
	if info, ok := m.WarmProbeInfo(user, caps, key); ok || budget <= 0 {
		return info, ok
	}
	now := m.now()
	m.mu.Lock()
	e := m.findWarmEntryLocked(context.Background(), user, caps, key, now)
	m.mu.Unlock()
	if e == nil {
		return core.MediaInfo{}, false
	}
	var timeout <-chan time.Time
	var stop func()
	if m.warmProbeTimer != nil {
		timeout, stop = m.warmProbeTimer(budget)
	} else {
		timer := time.NewTimer(budget)
		timeout, stop = timer.C, func() { timer.Stop() }
	}
	defer stop()
	select {
	case <-e.done:
	case <-ctx.Done():
		return core.MediaInfo{}, false
	case <-timeout:
		return core.MediaInfo{}, false
	}
	return m.WarmProbeInfo(user, caps, key)
}

func warmSelectionMatches(e *warmEntry, profile core.QualityProfile, caps core.ClientCaps) bool {
	return e.profileKey == profileKey(profile) &&
		e.caps.ChannelPreloadMaxHeight() == caps.ChannelPreloadMaxHeight() &&
		releaseparse.EffectiveThreeDMode(profile.ThreeDMode, e.caps) == releaseparse.EffectiveThreeDMode(profile.ThreeDMode, caps) &&
		slices.Equal(e.caps.VideoCodecs, caps.VideoCodecs) &&
		reflect.DeepEqual(e.caps.OriginalPlayback, caps.OriginalPlayback) &&
		e.caps.MaxHeight == caps.MaxHeight && e.caps.MaxBitrateKbps == caps.MaxBitrateKbps &&
		e.caps.QualityRuleMaxHeight == caps.QualityRuleMaxHeight && e.caps.QualityRuleMaxBitrateKbps == caps.QualityRuleMaxBitrateKbps &&
		e.caps.PreferredSourceHeight == caps.PreferredSourceHeight && e.caps.NoVideoTranscode == caps.NoVideoTranscode &&
		e.caps.ExplicitMaxBitrate == caps.ExplicitMaxBitrate &&
		e.caps.HDR10 == caps.HDR10 && e.caps.DolbyVision == caps.DolbyVision
}

// warmSelectionWidened reports whether a Play's profile or device caps allow
// a better pick than the ones a warm-up selected with.
func warmSelectionWidened(e *warmEntry, profile core.QualityProfile, caps core.ClientCaps) bool {
	w, prev := e.profileObj, e.caps
	if prev.UploadBudgetCapKbps > 0 || caps.UploadBudgetCapKbps > 0 {
		// The shared upload budget moves with other streams, not the device.
		prev.MaxBitrateKbps, caps.MaxBitrateKbps = 0, 0
	}
	return caps.Widens(prev) ||
		w.MaxHeight > 0 && (profile.MaxHeight == 0 || profile.MaxHeight > w.MaxHeight) ||
		profile.AllowHDR && !w.AllowHDR || profile.AllowDolbyVision && !w.AllowDolbyVision
}

// compatibleWarmLocked shares an opening that already has play intent.
// Speculative detail warms stay scoped to their original client. A promoted
// probe may still provide finished facts with different decoder caps.
func (m *Manager) compatibleWarmLocked(id identity, profile core.QualityProfile, caps core.ClientCaps, now time.Time, exactSelection bool) (identity, *warmEntry) {
	var matchID identity
	var match *warmEntry
	var matchSelection bool
	for owner, e := range m.warm {
		if (!e.playProbe && !e.isPromoted()) || owner == id || owner.userID != id.userID ||
			owner.key != id.key || owner.surface != id.surface || owner.variant != id.variant || !now.Before(e.expires) {
			continue
		}
		same := warmSelectionMatches(e, profile, caps)
		if !same {
			if exactSelection {
				continue
			}
			select {
			case <-e.done:
			default:
				continue
			}
		}
		if match == nil || same && !matchSelection || same == matchSelection && e.expires.After(match.expires) {
			matchID, match, matchSelection = owner, e, same
		}
	}
	return matchID, match
}

// takeWarmResolution consumes the warm entry for id when its release is
// acceptable for the Play-time profile and caps (and, for a variant,
// is the picked release); an unacceptable entry is discarded.
func (m *Manager) takeWarmResolution(ctx context.Context, id identity, profile core.QualityProfile, caps core.ClientCaps, prefer, originalLanguage string, holds *[]func()) *warmEntry {
	// A tap with an explicit selection gets its own entry. Older warm-ups
	// are keyed by title and can still supply a matching completed release.
	id = identity{userID: id.userID, clientID: id.clientID, key: id.key, surface: id.surface}
	now := m.now()
	m.mu.Lock()
	warmID := id
	var e *warmEntry
	if !isAutoVersionSelector(prefer) && caps.Protocol == "plex" {
		warmID.variant, warmID.exact = prefer, true
		e = m.warm[warmID]
	}
	if e == nil {
		warmID, e = id, m.warm[id]
	}
	if e != nil && !now.Before(e.expires) {
		m.removeWarmLocked(warmID)
		e = nil
	}
	if e == nil {
		// Clientless streams can reuse a compatible viewer's play-time probe.
		warmID, e = m.compatibleWarmLocked(id, profile, caps, now, false)
	}
	if e == nil {
		m.mu.Unlock()
		return nil
	}
	if race := warmRaceFrom(ctx); race != nil && race.entry == e {
		m.mu.Unlock()
		if race.resolution != nil && isAutoVersionSelector(prefer) &&
			(!e.originalAudio || e.originalLanguage == strings.TrimSpace(originalLanguage)) &&
			!m.releaseBlocked(ctx, race.resolution.Release.ID) {
			return &warmEntry{res: race.resolution, detailPreparation: e.detailPreparation && caps.Protocol == "jellyfin", resolveViewer: race.viewer}
		}
		return nil
	}
	sameSelection := warmSelectionMatches(e, profile, caps)
	if e.nextEpisode && !sameSelection && warmSelectionWidened(e, profile, caps) {
		// The next-episode warm-up chose its release with the caps of the
		// episode that was playing. This Play allows more (the app asked
		// for a reduced conversion of that episode and direct play of this
		// one), so it selects as a start from the episode list does.
		if warmID == id {
			m.removeWarmLocked(warmID)
		}
		m.mu.Unlock()
		return nil
	}
	if caps.Protocol == "jellyfin" && core.IsPlaybackDelivery(ctx) && !e.playProbe && !sameSelection {
		m.mu.Unlock()
		return nil
	}
	var joining bool
	select {
	case <-e.done:
	default:
		joining = true
		if !e.plexTap && (ctx.Value(localSourceRecheckKey{}) != nil || !sameSelection) || (!isAutoVersionSelector(prefer) && !warmID.exact) || core.CachedIndexerSearch(ctx) ||
			core.IndexerPurpose(ctx) == core.IndexerPurposeDetail {
			m.mu.Unlock()
			return nil
		}
		if isWarmPlay(ctx) && !e.plexTap && (!e.playProbe || e.nextEpisode) {
			// Foreground selection races the warm's publication separately.
			m.mu.Unlock()
			return nil
		}
		if !warmID.exact && e.opening != nil && !e.openingPinned && m.preparedSourceCoolingDownLocked(ctx, id.key, prefer, e.opening, now) {
			if warmID == id {
				m.removeWarmLocked(warmID)
				e.cancelOpening()
			}
			m.mu.Unlock()
			return nil
		}
		if !e.sourceReady && !e.playProbe && !e.isPromoted() {
			// A passive decision can bypass a speculative lookup that has
			// yet to find a source.
			if warmID == id && !e.isPromoted() {
				m.removeWarmLocked(warmID)
			}
			m.mu.Unlock()
			return nil
		}
	}
	if !e.claimOpening() {
		m.mu.Unlock()
		return nil
	}
	release := e.releaseOpeningClaim
	defer func() {
		if release != nil {
			release()
		}
	}()
	if joining && !e.playProbe {
		e.markPromoted()
		select {
		case e.foreground <- ctx:
		default:
		}
	}
	if joining {
		tap := e.plexTap
		m.mu.Unlock()
		started := time.Now()
		budget := takeWarmOpeningWait
		if tap {
			// The play-intent worker has its own deadline. Give it ownership
			// of this attempt until it settles or the play request ends.
			budget = max(0, time.Until(e.extrasUntil))
		} else if deadline, ok := ctx.Deadline(); ok {
			budget = min(budget, deadline.Sub(started)/2)
		}
		waitErr := waitFlightDone(ctx, e.done, started.Add(budget))
		m.mu.Lock()
		if waitErr != nil {
			// Publication and expiry can race. Prefer a result that is
			// already published before giving up ownership of the attempt.
			select {
			case <-e.done:
			default:
				var stalled *core.Resolution
				var stalledTitle *core.Title
				// The joining attempt's deadline expiring while this
				// candidate is still opening is the remembering event.
				// Requiring a wall-clock share of the warm entry's life
				// made the note depend on scheduling, so a press that
				// timed out on a tap could repeat the same stall.
				if m.ctx.Err() == nil && (playbackAttemptTimedOut(ctx) || tap && ctx.Err() == nil) &&
					!warmID.exact && isAutoVersionSelector(prefer) && e.opening != nil && !e.openingPinned {
					cand := *e.opening
					stalled = &cand
					stalledTitle = e.openingTitle
				}
				if (ctx.Err() == nil || stalled != nil) && m.warm[warmID] == e {
					m.removeWarmLocked(warmID)
					e.cancelOpening()
				}
				m.mu.Unlock()
				if stalled != nil {
					m.noteTransientAttemptFailure(id.key, stalledTitle, stalled, waitErr)
				}
				return nil
			}
		}
	}
	if next := e.successor; next != nil && m.warm[warmID] == next && next.claimOpening() {
		// The queue weighed the page's source while this Play waited, and it
		// stays. Go on with it.
		defer release()
		release, e = next.releaseOpeningClaim, next
		sameSelection = warmSelectionMatches(e, profile, caps)
	}
	defer m.mu.Unlock()
	if m.warm[warmID] != e || ctx.Err() != nil {
		return nil
	}
	probe := e.probe
	if !e.openingProven() {
		if probe == nil || e.res == nil {
			return nil
		}
		facts := *probe
		facts.confirmOpening = true
		facts.nzbHash = nzbHash(e.res.NZB)
		probe = &facts
	}

	if e.detailOnly {
		// The last played release, kept for the detail page's tracks;
		// Play selects its own source.
		if warmID == id {
			m.removeWarmLocked(warmID)
		}
		return nil
	}
	if !isAutoVersionSelector(prefer) && (e.res == nil || !e.res.AcceptsVersion(prefer)) {
		return nil // keep it: a plain Prepare may still use it
	}
	blocked := e.res != nil && m.releaseBlocked(ctx, e.res.Release.ID)
	if !warmAcceptable(e, profile, caps, originalLanguage) || blocked {
		if warmID == id {
			m.removeWarmLocked(warmID)
		}
		return nil
	}
	e.cancelMu.Lock()
	e.openingTaken = true
	e.cancelMu.Unlock()
	if e.probe == nil {
		if warmID == id {
			m.removeWarmLocked(warmID)
		}
	} else {
		e.expires = m.now().Add(preResolveTTL)
	}
	// Return an immutable snapshot: the background index fill may replace
	// e.probe after the ready signal.
	res := *e.res
	if res.ProfileIdentity == "" {
		res.ProfileIdentity = e.profileKey
	}
	if holds != nil {
		*holds = append(*holds, release)
		release = nil
	}
	return &warmEntry{
		res: &res, probe: probe, resolvedAt: e.resolvedAt, sourceTracksOpenedAt: e.sourceTracksOpenedAt, resolveViewer: e.resolveViewer, missingUsenet: e.missingUsenet,
		detailPreparation: sameSelection && e.detailPreparation && caps.Protocol == "jellyfin",
		plexTap:           e.plexTap && e.profileKey == profileKey(profile),
		playProbe:         sameSelection && e.playProbe && !e.nextEpisode,
	}
}

// InvalidateTitle drops the warm (pre-resolved) entries for a title, from
// both the detail and speculative budgets, so the next Play resolves
// afresh — after the owner pins, unpins, blocks or unblocks a release, or
// forgets a title's search. Stored source choices are invalidated too,
// with their keyframe indexes and probes; watch progress remains intact.
// A show or season key
// also drops its episodes' entries. A warm-up still in flight finishes into
// nothing. It returns how many warm entries were dropped.
func (m *Manager) InvalidateTitle(key core.RatingKey) int {
	if key == 0 {
		return 0
	}
	n := m.invalidateWarmAndPreferences(key)
	m.throughputMu.Lock()
	m.throughputSamples = slices.DeleteFunc(m.throughputSamples, func(sample throughputSample) bool {
		return sample.release != "" && titleIncludes(key, sample.key)
	})
	m.throughputMu.Unlock()
	if m.resume != nil {
		ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
		defer cancel()
		sessions := map[resumeKey]bool{}
		m.mu.Lock()
		for _, s := range m.sessions {
			sessions[resumeKey{s.ident.userID, s.ident.key}] = true
		}
		m.mu.Unlock()
		if err := m.resume.invalidateTitle(ctx, key, sessions); err != nil {
			m.log.Warn("invalidate remembered source", "key", key, "err", err)
		}
	}
	return n
}

// invalidateWarmAndPreferences clears local warm entries and stale picks.
// A zero key matches all titles during a cluster resync.
func (m *Manager) invalidateWarmAndPreferences(key core.RatingKey) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.forgetStalePrefersLocked(key)
	n := 0
	for id, e := range m.warm {
		if titleIncludes(key, id.key) {
			delete(m.warm, id)
			e.abort()
			n++
		}
	}
	return n
}

// titleIncludes matches a title, its episodes if applicable, or all titles
// when parent is zero for a full local cache invalidation.
func titleIncludes(parent, key core.RatingKey) bool {
	switch {
	case parent == 0 || key == parent:
		return true
	case key.Kind() != core.KindEpisode:
		return false
	case parent.Kind() == core.KindShow:
		return key.TMDB() == parent.TMDB()
	case parent.Kind() == core.KindSeason:
		return key.Parent() == parent
	}
	return false
}

func (m *Manager) releaseBlockedLocally(id string) bool {
	local, ok := m.deps.Resolver.(interface{ LocalReleaseBlocked(string) bool })
	return ok && local.LocalReleaseBlocked(id)
}

func (m *Manager) releaseBlocked(ctx context.Context, id string) bool {
	if m.releaseBlockedLocally(id) {
		return true
	}
	if blocked, ok := preloadedReleaseBlocked(ctx, id); ok {
		return blocked
	}
	if checker, ok := m.deps.Resolver.(core.ReleaseBlockChecker); ok {
		blocked, err := checker.ReleaseBlocked(ctx, id)
		return blocked || err != nil
	}
	return false
}

// hasActivePlaybackLocked reports whether anybody is watching or about to. A
// download can run for hours and nobody watches it.
func (m *Manager) hasActivePlaybackLocked() bool {
	if m.pendingN > 0 {
		return true
	}
	for _, s := range m.sessions {
		s.mu.Lock()
		active := s.stopAt.IsZero() && s.viewerState != "paused" && !s.caps.Download
		s.mu.Unlock()
		if active {
			return true
		}
	}
	return false
}

// userPlaybackActiveLocked reports a playback of userID that is starting
// or playing (not paused or stopped, and not a download).
func (m *Manager) userPlaybackActiveLocked(userID int64) bool {
	if m.pending[userID] > 0 {
		return true
	}
	for _, s := range m.sessions {
		if s.ident.userID != userID {
			continue
		}
		s.mu.Lock()
		active := s.stopAt.IsZero() && s.viewerState != "paused" && !s.caps.Download
		s.mu.Unlock()
		if active {
			return true
		}
	}
	return false
}

// warmResolutionHeight normalizes cinemascope/anamorphic dimensions (e.g.
// 1920x800 or 3840x1600) to their nominal vertical tier so profile MinHeight
// checks (such as 1080p) do not reject wide-aspect 1080p/4K releases.
func warmResolutionHeight(w, h int) int {
	tier := core.ResolutionTier(w, h)
	if tier >= 720 {
		return max(tier, h)
	}
	return h
}

// recordWarmMissLocked remembers a warm-up that ended without a source.
// The memo is bounded: expired entries go first, then the oldest.
func (m *Manager) recordWarmMissLocked(id identity) {
	now := m.now()
	if len(m.warmMisses) >= maxWarmMisses {
		var oldest identity
		var at time.Time
		for ident, t := range m.warmMisses {
			if now.Sub(t) >= warmMissTTL {
				delete(m.warmMisses, ident)
				continue
			}
			if at.IsZero() || t.Before(at) {
				oldest, at = ident, t
			}
		}
		if len(m.warmMisses) >= maxWarmMisses {
			delete(m.warmMisses, oldest)
		}
	}
	m.warmMisses[id] = now
}
