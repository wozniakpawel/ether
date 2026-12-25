package resolver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

type searchPreparationKey struct{}
type speculativeHealthKey struct{}

// Validate a bounded frontier while discovery is still arriving. Hard profile
// rules and explicit picks remain authoritative; a healthy eligible source can
// finish discovery without waiting for an unrelated slow indexer.
// All workers are cancelled and joined by the Resolve that owns them.
type searchPreparation struct {
	mu              sync.Mutex
	ctx             context.Context
	svc             *Service
	req             core.ResolveRequest
	search          core.SearchRequest
	profile         core.QualityProfile
	preferredID     string
	disabled        bool
	shareSearch     bool
	shareKey        string
	deferValidation bool
	checks          candidateChecks
	coldLead        *candidateCheck
	byID            map[string]*candidateCheck
	byIdentity      map[string]*candidateCheck
	identities      map[string]bool
	releases        map[string]core.Release
	all             []core.Release
	seen            map[string]bool
	ranked          []candidate
	first           time.Time
	closed          bool        // set by close; no check starts after it
	partial         atomic.Bool // set before returning an early Play start
	live            *liveSearch // retained by Resolve even after the search completes
	hedge           *time.Timer // pumps again when a held-back grab may start
	offerReady      func([]core.Release) bool
	offerCount      int

	waitedForPreferredDebrid bool // guarded by mu, set only when the normal window was extended
	slateDecline             string
	loggedSlateDecline       bool

	// A prepared source from another profile needs a fresh ranking slate.
	// Give discovery the full Play startup budget before using partial rows.
	refreshingProfile bool
	// slotOffer names the release a cold version slot would play from the
	// rows that have arrived, whatever its availability. Its health check
	// runs while slower indexers finish; slotResults is the snapshot the
	// check was started from, so Play fills the slot with the same release.
	slotOffer   func([]core.Release) (core.Release, bool)
	slotCheck   *candidateCheck
	slotResults []core.Release
	slotGaveUp  bool
	// slotID is the release slotCheck (or the failed check slotGaveUp
	// records) is for; offerID the release the slot offer names from the
	// latest rows. Play starts only on a passed check of the current offer.
	// When more rows move the offer to another release, that release gets
	// its own check, at most maxSlotRechecks times per Resolve.
	slotID       string
	offerID      string
	slotRechecks int
	started      time.Time
}

// maxSlotRechecks bounds the extra early checks a picked version starts
// when arriving rows change the release it would play.
const maxSlotRechecks = 2

// earlyCheckLimit caps speculative checks per Play. Four run at once; a
// failed check frees its slot for the next arrived candidate, so a fast
// indexer's answer is worked through without waiting for slow ones.
const earlyCheckLimit = 32

func newSearchPreparation(ctx context.Context, s *Service, req core.ResolveRequest, search core.SearchRequest, profile core.QualityProfile, pin string, waitForLocal bool) *searchPreparation {
	preferredID := req.Prefer
	explicitSlot := core.IsExplicitVersionSlotSelector(req.Prefer)
	if core.IsAutoVersionSelector(req.Prefer) {
		preferredID = ""
	} else if explicitSlot {
		// A displayed offer already identifies the intended release.
		preferredID = core.PlaybackVersionOffer(ctx, req.Prefer).ID
	}
	unboundSlot := explicitSlot && preferredID == ""
	slot, validSlot := parseVersionSlot(req.Prefer)
	progressiveSlot := unboundSlot && validSlot && req.Prefer != core.MoreVersionsSelector && playbackSearch(ctx)
	// The progressive search detaches from the caller's admission context.
	// Keep cache-only preparation on that context so it cannot search live.
	p := &searchPreparation{ctx: ctx, svc: s, req: req, search: search, profile: profile,
		preferredID: preferredID,
		// A viewer's Play of a picked version keeps the early start: only
		// the picked release is ranked (arrived), so Play starts once an
		// indexer has returned it and its check passes, instead of waiting
		// for the slowest indexer. Other preferred-only lookups still want
		// the complete search.
		disabled: core.CachedIndexerSearch(ctx) || pin != "" || (req.PreferredOnly && !playbackSearch(ctx)) ||
			(unboundSlot && !progressiveSlot) || usesPluginRanking(profile) || waitForLocal,
		shareKey:        s.playShareKey(ctx, req, profile),
		deferValidation: s.resolverCfg().OptimisticStart,
		byID:            map[string]*candidateCheck{},
		byIdentity:      map[string]*candidateCheck{},
		identities:      map[string]bool{},
		releases:        map[string]core.Release{},
		seen:            map[string]bool{},
		started:         time.Now()}
	if progressiveSlot && !p.disabled {
		minHeight := slot.placeholderHeight(profile)
		// offerReady and slotOffer are asked about the same rows in turn
		// (under p.mu): pick the version once per snapshot.
		var memoRows []core.Release
		var memoOffer core.ReleaseVariant
		memoOK, memoSet := false, false
		filled := func(results []core.Release) (core.ReleaseVariant, bool) {
			if memoSet && len(results) == len(memoRows) && (len(results) == 0 || &results[0] == &memoRows[0]) {
				return memoOffer, memoOK
			}
			// A cold placeholder has no release ID yet. Let the normal
			// version picker fill that exact slot from the arrived rows,
			// at the displayed resolution. Admission still checks health.
			memoRows, memoOffer, memoOK, memoSet = results, core.ReleaseVariant{}, false, true
			offers, err := s.versionSlotsWithResults(ctx, req, core.MaxVariants, true, results, true)
			if err != nil {
				return core.ReleaseVariant{}, false
			}
			i := slices.IndexFunc(offers, func(v core.ReleaseVariant) bool {
				return v.ID == req.Prefer && v.Release.ID != "" && v.Release.Info.Height >= minHeight
			})
			if i < 0 {
				return core.ReleaseVariant{}, false
			}
			memoOffer, memoOK = offers[i], true
			return offers[i], true
		}
		p.offerReady = func(results []core.Release) bool {
			v, ok := filled(results)
			return ok && (v.Availability == core.VersionInstant || v.Availability == core.VersionCached)
		}
		p.slotOffer = func(results []core.Release) (core.Release, bool) {
			v, ok := filled(results)
			if !ok || v.Availability == core.VersionUnavailable {
				return core.Release{}, false
			}
			return v.Release, true
		}
	}
	return p
}

// playShareKey fingerprints the viewer policy, language, capability ceiling,
// transcode setting, and source routing that govern playback candidate
// eligibility (including UntilPlaybackMatch fallback cutoffs). Per-device
// identifiers are cleared so equivalent viewers still share one live search.
func (s *Service) playShareKey(ctx context.Context, req core.ResolveRequest, profile core.QualityProfile) string {
	caps := req.Client
	caps.ClientID = ""
	caps.ClientIP = ""
	caps.DeviceName = ""
	caps.Model = ""
	caps.Version = ""
	caps.MultiviewGroup = ""
	caps.MultiviewTile = 0
	videoOff, _ := s.transcodeSettingsFor(req.Client)
	lang := s.catalogLanguage()
	var routeOnly, routeFallback, routePreferLocal bool
	if route, _ := ctx.Value(usenetRoutingKey{}).(*usenetRouting); route != nil {
		routeOnly = route.only
		routeFallback = route.fallback
		routePreferLocal = route.preferLocal
	}
	var userAudio, userSubs []string
	if req.User != nil {
		userAudio = req.User.AudioLanguages
		userSubs = req.User.SubtitleLanguages
	}
	payload := struct {
		Profile                core.QualityProfile `json:"p"`
		Caps                   core.ClientCaps     `json:"c"`
		QualityRuleMaxHeight   int                 `json:"qmh,omitempty"`
		QualityRuleMaxBitrate  int                 `json:"qmb,omitempty"`
		UploadBudgetCap        int                 `json:"ubc,omitempty"`
		BroadcastBitrate       int                 `json:"bb,omitempty"`
		BroadcastPreloadHeight int                 `json:"bpr,omitempty"`
		DeviceMaxHeight        int                 `json:"dmh,omitempty"`
		DeviceMaxHeightKnown   bool                `json:"dmhk,omitempty"`
		DVProfilesForced       bool                `json:"dvf,omitempty"`
		ForcedOverrideApplied  bool                `json:"foa,omitempty"`
		MobileAuto             bool                `json:"ma,omitempty"`
		VideoOff               bool                `json:"vo,omitempty"`
		ClientDeliveryBudget   int                 `json:"cdb,omitempty"`
		PreferVideoCodec       string              `json:"pvc,omitempty"`
		RecoveryMaxHeight      int                 `json:"rmh,omitempty"`
		PresentedAudio         []string            `json:"pa,omitempty"`
		WantedAudio            []string            `json:"wa,omitempty"`
		AcceptedAudio          []string            `json:"aa,omitempty"`
		WantedSubtitles        []string            `json:"ws,omitempty"`
		UserAudio              []string            `json:"ua,omitempty"`
		UserSubtitles          []string            `json:"us,omitempty"`
		PrefersOriginalAudio   bool                `json:"poa,omitempty"`
		RouteOnly              bool                `json:"ro,omitempty"`
		RouteFallback          bool                `json:"rf,omitempty"`
		RoutePreferLocal       bool                `json:"rpl,omitempty"`
	}{
		Profile:                profile,
		Caps:                   caps,
		QualityRuleMaxHeight:   req.Client.QualityRuleMaxHeight,
		QualityRuleMaxBitrate:  req.Client.QualityRuleMaxBitrateKbps,
		UploadBudgetCap:        req.Client.UploadBudgetCapKbps,
		BroadcastBitrate:       req.Client.BroadcastBitrateKbps,
		BroadcastPreloadHeight: req.Client.ChannelPreloadMaxHeight(),
		DeviceMaxHeight:        req.Client.DeviceMaxHeight,
		DeviceMaxHeightKnown:   req.Client.DeviceMaxHeightCaptured,
		DVProfilesForced:       req.Client.DVProfilesForced,
		ForcedOverrideApplied:  req.Client.ForcedOverrideApplied,
		MobileAuto:             mobileAuto(req.Client),
		VideoOff:               videoOff,
		ClientDeliveryBudget:   req.ClientDeliveryBudgetKbps,
		PreferVideoCodec:       req.PreferVideoCodec,
		RecoveryMaxHeight:      req.RecoveryMaxHeight,
		PresentedAudio:         req.PresentedAudioLanguages,
		WantedAudio:            wantedAudio(profile, req.User, lang),
		AcceptedAudio:          acceptedAudio(profile, req.User, lang, req.Title),
		WantedSubtitles:        wantedSubtitles(req.User),
		UserAudio:              userAudio,
		UserSubtitles:          userSubs,
		PrefersOriginalAudio:   releasepolicy.PrefersOriginalAudio(profile, req.User),
		RouteOnly:              routeOnly,
		RouteFallback:          routeFallback,
		RoutePreferLocal:       routePreferLocal,
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16])
}

func discoveryIdentity(rel core.Release) string {
	// Each IPTV link has its own provider and validation result.
	if rel.IsIPTVVOD() {
		return "iptv|" + rel.ID
	}
	if rel.Protocol == core.ProtocolUsenet {
		if cid := rel.EffectiveContentID(); cid != "" {
			return "cid|" + cid
		}
	}
	return rel.Protocol + "|" + strings.ToLower(strings.TrimSpace(rel.Name)) + "|" + strconv.FormatInt(rel.Size, 10) + "|" + strings.ToLower(rel.InfoHash)
}

func (p *searchPreparation) arrived(batch []core.Release) {
	defer p.recoverSearchPanic("rank arriving sources", nil)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.disabled || p.ctx.Err() != nil {
		return
	}
	batch = expandReleaseFallbacks(batch)
	var added []core.Release
	reorder := false
	for _, r := range batch {
		if releaseparse.IsPlaceholderResult(r.Name) {
			continue
		}
		r = withTarget(r, p.search)
		if p.seen[r.ID] {
			if p.svc.knownCached(r) {
				reorder = true
			}
			continue
		}
		if len(p.all) >= 4000 {
			continue
		}
		p.seen[r.ID] = true
		if r.Info.Height == 0 && r.Info.Title == "" {
			r.Info = releaseparse.Parse(r.Name)
		}
		p.all = append(p.all, r)
		if p.preferredID == "" || r.ID == p.preferredID {
			added = append(added, r)
		}
	}
	if p.first.IsZero() {
		p.first = time.Now()
	}
	if p.offerReady != nil && reorder {
		p.offerCount = 0 // Cache discovery can make an already-seen offer ready.
	}
	if p.offerReady != nil || p.deferValidation && !playbackSearch(p.ctx) {
		return
	}
	if len(added) > 0 {
		ranked, _, err := p.svc.rankCandidatesLocal(core.WithLocalResponse(p.ctx), p.req, p.search, p.profile, added, nil, "", false)
		if err != nil {
			return
		}
		p.ranked = append(p.ranked, ranked...)
	}
	if len(added) == 0 && !reorder {
		return
	}
	p.ranked = p.svc.orderCandidates(p.ranked, p.req.Title, nil)
	p.svc.preferCachedUsenetPeers(p.ctx, p.req, p.ranked, nil)
	rankAutoVideoCopy(p.ranked)
	keepAudioFallbacksLast(p.ranked)
	// Allow concurrent indexers to contribute before spending probe budget.
	// A completed search proceeds directly to normal ranked validation.
	if time.Since(p.first) >= discoveryWindow {
		p.pumpLocked()
	} else {
		p.startColdUsenetLeadLocked()
	}
}

// Start one actual Play's lead before the discovery window closes. The final
// slate still owns ranking and can adopt only a matching prepared descriptor.
func (p *searchPreparation) startColdUsenetLeadLocked() {
	if p.closed || p.refreshingProfile || p.ctx.Value(autoPlayChecksKey{}) == nil ||
		len(p.byID) != 0 || len(p.ranked) == 0 || channelAvailabilityCheck(p.ctx) ||
		core.SpeculativeIndexerWork(p.ctx) || core.PlaybackAudioSearch(p.ctx) != nil {
		return
	}
	lead := p.ranked[0]
	r := lead.rel
	if protocolOf(r) != core.ProtocolUsenet || r.OpensOnDemand() || lead.verified ||
		!p.foregroundLeadEligible(lead, nil) || p.svc.isBadRelease(r) || p.svc.recentlyFailedRelease(r) {
		return
	}
	if p.deferValidation && !p.svc.stagedHealthFor(p.ctx, r, false) {
		return
	}
	p.coldLead = p.startDiscoveryCheckLocked(r, discoveryIdentity(r), true)
}

// startFeed checks the complete feed batch immediately, preserving the
// feed-only fast path without probing it in input order.
func (p *searchPreparation) startFeed() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.disabled {
		p.pumpLocked()
	}
}

// Four in flight, with the next ranked candidate replacing a failed check
// immediately. Reposts do not consume every speculative slot. Checks that
// spend an indexer grab (spendsGrab) run one at a time; a second starts only
// as a hedge once the first has run past healthHedgeDelay, so a healthy
// title normally costs one grab.
func (p *searchPreparation) pumpLocked() {
	playChecks := p.ctx.Value(autoPlayChecksKey{}) != nil
	if (p.deferValidation && !playChecks) || channelAvailabilityCheck(p.ctx) || core.PlaybackAudioSearch(p.ctx) != nil {
		return
	}
	background := core.SpeculativeIndexerWork(p.ctx) || core.IsBackgroundCheck(p.ctx)
	if p.closed {
		return
	}
	active, activeGrabs := 0, 0
	failed := false
	var youngestGrab time.Time
	for id, c := range p.byID {
		select {
		case <-c.done:
			failed = failed || !c.result.healthy || c.result.err != nil
		default:
			active++
			if spendsGrab(p.releases[id]) {
				activeGrabs++
				if c.started.After(youngestGrab) {
					youngestGrab = c.started
				}
			}
		}
	}
	var hedgeAt time.Time
	// Once the lead's hedge delay expires, fill both available backup slots
	// without giving the third candidate a second serial delay.
	hedgeOpen := playChecks && (failed || activeGrabs > 1 ||
		!youngestGrab.IsZero() && time.Since(youngestGrab) >= coldPlayGrabDelay)
	width := 4
	if playChecks {
		// Discovery and ranked validation share the foreground check slots.
		width = coldPlayCheckWidth(p.svc.resolverCfg().HealthRace)
	}
	limit := earlyCheckLimit
	if core.IsSpeculative(p.ctx) {
		limit = min(limit, speculativeHealthAttempts)
	}
	for _, c := range p.ranked {
		if active >= width || len(p.byID) >= limit {
			break
		}
		if p.deferValidation && !p.svc.stagedHealthFor(p.ctx, c.rel, false) {
			continue
		}
		if c.rel.OpensOnDemand() || p.svc.recentlyUncachedTorrent(c.rel) || (spendsGrab(c.rel) && background && !core.SpeculativeGrabsAllowed(p.ctx)) {
			// Each open makes the add-on fetch the release: ranked
			// validation opens it, alone, if it is reached (ondemand.go).
			continue
		}
		if prior := p.byID[c.rel.ID]; prior != nil {
			select {
			case <-prior.done:
				if prior.result.healthy && prior.result.err == nil {
					return
				}
			default:
			}
			continue
		}
		// Usenet copies sharing content identity or exact name+size share one
		// check. Torrents with the same name can be different swarms, and only
		// one may be cached: the info hash keeps each its own check.
		identity := discoveryIdentity(c.rel)
		if p.identities[identity] {
			continue
		}
		if spendsGrab(c.rel) && activeGrabs > 0 {
			delay, grabLimit := p.svc.healthHedgeDelay(c.rel), 2
			if playChecks {
				delay, grabLimit = coldPlayGrabDelay, width
			}
			at := youngestGrab.Add(delay)
			if activeGrabs >= grabLimit || (!hedgeOpen && time.Now().Before(at)) {
				if activeGrabs < grabLimit && (hedgeAt.IsZero() || at.Before(hedgeAt)) {
					hedgeAt = at
				}
				continue
			}
			hedgeOpen = playChecks
		}
		check := p.startDiscoveryCheckLocked(c.rel, identity, playChecks)
		active++
		if spendsGrab(c.rel) {
			activeGrabs++
			youngestGrab = check.started
		}
	}
	if p.hedge != nil {
		p.hedge.Stop()
		p.hedge = nil
	}
	if !hedgeAt.IsZero() {
		p.hedge = time.AfterFunc(time.Until(hedgeAt), func() {
			p.mu.Lock()
			defer p.mu.Unlock()
			p.pumpLocked()
		})
	}
}

func (p *searchPreparation) startDiscoveryCheckLocked(rel core.Release, identity string, playChecks bool) *candidateCheck {
	p.identities[identity] = true
	p.releases[rel.ID] = rel
	// A candidate actually attempted during Play spends playback
	// capacity, even when its check overlaps ongoing discovery.
	checkCtx := context.WithValue(p.ctx, speculativeHealthKey{}, true)
	cacheOnly := rel.Protocol == core.ProtocolTorrent && core.ExplicitPlay(p.ctx) &&
		playbackSearch(p.ctx) && core.IsAutoVersionSelector(p.req.Prefer) && p.preferredID == "" && !playChecks
	if cacheOnly {
		// Discovery does not yet know which NZB can race this torrent.
		// Timely cache hits still count, and ranked validation can admit
		// the ordinary provider attempt if the race does not find media.
		checkCtx = debrid.WithPlayCacheOnly(checkCtx)
	}
	check := p.checks.start(checkCtx, p.svc, rel)
	check.foregroundTorrent = playChecks && rel.Protocol == core.ProtocolTorrent
	if !core.IsBackgroundCheck(p.ctx) {
		check.retrySpeculative = func(ctx context.Context) validation { return p.svc.validateOne(ctx, rel) }
	}
	p.byID[rel.ID] = check
	p.byIdentity[identity] = check
	go p.refillAfter(check)
	return check
}

// refillAfter starts the next arrived candidate when check ends without a
// healthy result. Before, more checks started only when another indexer
// answered, so a page of failed top candidates waited out the slowest
// indexer's timeout.
func (p *searchPreparation) refillAfter(check *candidateCheck) {
	<-check.done
	if check.result.healthy && check.result.err == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if check != p.coldLead || p.ctx.Value(autoPlayChecksKey{}) != nil || time.Since(p.first) >= discoveryWindow {
		p.pumpLocked()
	}
}

// discoveryWindow lets concurrently dispatched indexers answer. Play then
// starts on the first healthy profile-passing candidate instead of the
// slowest indexer's HTTP timeout. A require-fallback waits up to
// criticalPathDeadline for a primary-tier hit; remaining indexers keep
// searching in the background for a better version and failover.
const (
	discoveryWindow      = 500 * time.Millisecond
	criticalPathDeadline = 4 * time.Second
	// playStartDeadline bounds how long a viewer's Play waits on indexers that
	// have not answered and on inconclusive Usenet health checks once an NZB
	// is already in hand. After it, Play validates what has arrived (foreground
	// checks may add a torrent to the debrid account) while the stragglers
	// finish into the search cache. Without it one slow indexer or congested
	// Usenet health wave held Play to a 25–30 s timeout, past the client's
	// decision budget.
	playStartDeadline = core.PlayStartBudget
	lateSearchWait    = 1500 * time.Millisecond
)

// Unfamiliar or promising pending sources get the full ranked-source grace.
// Foreground handoff can use the shorter discovery window when its lead
// reaches the quality ceiling or the remaining sources seldom improve it.
func (p *searchPreparation) discoveryHandoffWindow() time.Duration {
	if core.ExplicitPlay(p.ctx) && playbackSearch(p.ctx) && core.IsAutoVersionSelector(p.req.Prefer) &&
		!p.req.PreferredOnly && p.preferredID == "" && p.offerReady == nil {
		return rankedSourceGrace
	}
	return discoveryWindow
}

func (p *searchPreparation) readyResults(round *sourceRound) []core.Release {
	return p.readyResultsWithin(round, p.discoveryHandoffWindow())
}

func (p *searchPreparation) readyResultsAfter(window time.Duration) []core.Release {
	return p.readyResultsWithin(nil, window)
}

func (p *searchPreparation) readyResultsWithin(round *sourceRound, window time.Duration) []core.Release {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.disabled || p.refreshingProfile || p.first.IsZero() {
		return nil
	}
	elapsed := time.Since(p.first)
	if elapsed < min(window, discoveryWindow) {
		return nil
	}
	if elapsed < window {
		p.pumpLocked()
	}
	if p.offerReady != nil {
		// New rows can move the offer to another release: see where it
		// points before handing Play a check started for an earlier one.
		if p.offerCount != len(p.all) {
			p.offerCount = len(p.all)
			results := append([]core.Release(nil), p.all...)
			if p.offerReady(results) {
				return results
			}
			p.startSlotCheckLocked(results)
		}
		return p.slotCheckedLocked()
	}
	if len(p.ranked) > 1 {
		p.ranked = p.svc.orderCandidates(p.ranked, p.req.Title, nil)
		p.svc.preferCachedUsenetPeers(p.ctx, p.req, p.ranked, nil)
		rankAutoVideoCopy(p.ranked)
		keepAudioFallbacksLast(p.ranked)
	}
	if hooks := core.PlexTapCandidateFrom(p.ctx); hooks.Choose != nil && p.preferredID == "" &&
		core.IsAutoVersionSelector(p.req.Prefer) && !p.req.PreferredOnly {
		for _, c := range p.ranked {
			if p.foregroundLeadReady(c, core.PlaybackAudioSearch(p.ctx)) &&
				!c.rel.OpensOnDemand() && !p.svc.isBadRelease(c.rel) && !p.svc.recentlyFailedRelease(c.rel) {
				// Discovery can still be waiting on health or a preferred
				// source. Its ranked lead already has a header job if the
				// descriptor arrives. Final ranking can replace this lead.
				hooks.Choose(c.rel)
				break
			}
		}
	}
	// Audio selection, optimistic start, and on-demand links need the normal
	// foreground admission. Hand that path an eligible slate as soon as its
	// lead is available, without spending a speculative grab or opening a
	// second add-on link alongside it.
	if len(p.ranked) > 0 && playbackSearch(p.ctx) && core.IsAutoVersionSelector(p.req.Prefer) {
		lead := p.ranked[0]
		audio := core.PlaybackAudioSearch(p.ctx)
		if p.deferValidation || audio != nil || lead.rel.OpensOnDemand() {
			if p.foregroundLeadReady(lead, audio) &&
				p.discoveryHandoffReady(round, lead, elapsed, window) {
				return append([]core.Release(nil), p.all...)
			}
			return nil
		}
	}
	if elapsed >= window {
		p.pumpLocked()
	}
	margin := p.svc.resolverCfg().SourceScoreMargin
	if margin <= 0 {
		margin = defaultSourceScoreMargin
	}
	lead := -1
	for i, c := range p.ranked {
		f := p.byID[c.rel.ID]
		if f == nil {
			f = p.byIdentity[discoveryIdentity(c.rel)]
		}
		if f == nil {
			if lead < 0 {
				lead = i
			}
			continue
		}
		select {
		case <-f.done:
			if f.result.err != nil || !f.result.healthy {
				continue
			}
			if c.autoVideo > autoVideoCopy {
				// Keep discovery within its existing budget when the slate
				// has yet to produce a known video-copy candidate.
				continue
			}
			if c.policy.Fallback > 0 && time.Since(p.first) < criticalPathDeadline {
				if lead < 0 {
					lead = i
				}
				continue
			}
			capped := false
			if lead >= 0 && !p.svc.immediateCachedHedge(p.ranked[lead], c, margin) {
				over := false
				if equivalentHedge(p.ranked[lead], c, margin) {
					over, capped = p.leadGraceOverLocked(p.ranked[lead], c, f)
				}
				if !over {
					continue
				}
			}
			if p.waitForPreferredSource(c) {
				continue
			}
			if !p.discoveryHandoffReady(round, c, elapsed, window) {
				return nil
			}
			if capped {
				p.svc.logger().Info("resolver: early hand-off of a healthy equivalent source",
					"grace_ms", time.Since(p.first).Milliseconds(), "healthy_ms", time.Since(f.finished).Milliseconds(),
					"cap_ms", p.svc.healthHedgeDelay(p.ranked[lead].rel).Milliseconds(),
					"grace_full_ms", rankedSourceGrace.Milliseconds(), "score_gap", p.ranked[lead].rel.Score-c.rel.Score)
			}
			return append([]core.Release(nil), p.all...)
		default:
			if lead < 0 {
				lead = i
			}
		}
	}
	return nil
}

// leadGraceOverLocked reports whether a healthy equivalent candidate c may
// be handed off ahead of lead: once the grace from the first results has
// passed, or, on a viewer's Auto Play, once c has been healthy for the
// lead's hedge delay and is no worse in audio or HDR (earlyEquivalent).
// capped is set when the hedge delay, not the grace, allowed it.
func (p *searchPreparation) leadGraceOverLocked(lead, c candidate, check *candidateCheck) (over, capped bool) {
	if time.Since(p.first) >= rankedSourceGrace {
		return true, false
	}
	if !playbackSearch(p.ctx) || !core.IsAutoVersionSelector(p.req.Prefer) || p.preferredID != "" || p.req.PreferredOnly ||
		check.finished.IsZero() || !earlyEquivalent(lead, c) {
		return false, false
	}
	over = time.Since(check.finished) >= p.svc.healthHedgeDelay(lead.rel)
	return over, over
}

// startSlotCheckLocked checks the release a cold version slot would play
// from the arrived rows when it is not already known to be ready. A fresh
// Usenet or torrent release is only "may need to fetch" until checked, so
// without this a picked version waited for the slowest indexer even when a
// fast one had already returned a healthy copy. The check is the one Auto's
// candidates get; Play starts once it passes.
//
// A check already started stands while the offer names its release. When
// arriving rows move the offer to another release, that one is checked
// too, at most maxSlotRechecks times per Resolve.
func (p *searchPreparation) startSlotCheckLocked(results []core.Release) {
	if p.slotOffer == nil || p.closed ||
		channelAvailabilityCheck(p.ctx) || core.PlaybackAudioSearch(p.ctx) != nil {
		return
	}
	recheck := p.slotCheck != nil || p.slotGaveUp
	if recheck && p.slotRechecks >= maxSlotRechecks {
		// No check is left for another release. A check still running
		// hands off only while the offer names its release.
		if p.slotCheck == nil {
			return
		}
	}
	r, ok := p.slotOffer(results)
	if !ok {
		p.offerID = ""
		return
	}
	p.offerID = r.ID
	if recheck && r.ID == p.slotID {
		// Already checking (or failed) the release the slot would play.
		return
	}
	if recheck && p.slotRechecks >= maxSlotRechecks {
		return
	}
	background := core.SpeculativeIndexerWork(p.ctx) || core.IsBackgroundCheck(p.ctx)
	if r.OpensOnDemand() || (spendsGrab(r) && background && !core.SpeculativeGrabsAllowed(p.ctx)) {
		return
	}
	if p.deferValidation {
		// Optimistic start admits without a prior check, as for Auto.
		p.slotResults = results
		p.slotCheck = &candidateCheck{done: closedDone, result: validation{rel: r, healthy: true}}
		p.slotID, p.slotGaveUp = r.ID, false
		return
	}
	check := p.byID[r.ID]
	if check == nil {
		check = p.byIdentity[discoveryIdentity(r)]
	}
	if check == nil {
		if recheck {
			p.slotRechecks++
			p.svc.logger().Info("slot recheck started",
				"recheck", p.slotRechecks,
				"since_resolve_ms", time.Since(p.started).Milliseconds(),
			)
		}
		identity := discoveryIdentity(r)
		p.identities[identity] = true
		p.releases[r.ID] = r
		check = p.checks.start(context.WithValue(p.ctx, speculativeHealthKey{}, true), p.svc, r)
		if !core.IsBackgroundCheck(p.ctx) {
			check.retrySpeculative = func(ctx context.Context) validation { return p.svc.validateOne(ctx, r) }
		}
		p.byID[r.ID] = check
		p.byIdentity[identity] = check
	}
	p.slotCheck, p.slotResults = check, results
	p.slotID, p.slotGaveUp = r.ID, false
}

// slotCheckedLocked hands Play the rows a passed slot check was started from,
// when the check is for the release the slot offer currently names. A failed
// check keeps the complete search, which may fill the slot with an
// equivalent source, unless more rows move the offer to another release.
func (p *searchPreparation) slotCheckedLocked() []core.Release {
	if p.slotCheck == nil {
		return nil
	}
	select {
	case <-p.slotCheck.done:
	default:
		return nil
	}
	check, results := p.slotCheck, p.slotResults
	if check.result.err != nil || !check.result.healthy {
		p.slotCheck, p.slotResults = nil, nil
		p.slotGaveUp = true
		return nil
	}
	if p.slotID != p.offerID {
		// The offer moved on and no check of its release could start.
		return nil
	}
	p.slotCheck, p.slotResults = nil, nil
	return results
}

var closedDone = func() chan struct{} { c := make(chan struct{}); close(c); return c }()

// Keep the ranking grace for an unconfirmed language or an owner fallback.
// An unknown torrent still gets time for its provider cache verdict to arrive.
func (p *searchPreparation) foregroundLeadReady(c candidate, audio *core.AudioSearch) bool {
	if !p.foregroundLeadEligible(c, audio) {
		return false
	}
	return !p.waitForPreferredSource(c)
}

func (p *searchPreparation) waitForPreferredSource(c candidate) bool {
	if time.Since(p.first) >= rankedSourceGrace {
		return false
	}
	preference := p.svc.resolverCfg().SourcePreference
	return preference == PreferDebrid && protocolOf(c.rel) != core.ProtocolTorrent ||
		preference == PreferUsenet && protocolOf(c.rel) != core.ProtocolUsenet &&
			!(p.svc.knownCached(c.rel) && p.atDiscoveryQualityCeiling(c))
}

func (p *searchPreparation) foregroundLeadEligible(c candidate, audio *core.AudioSearch) bool {
	return c.autoVideo <= autoVideoCopy && p.foregroundQualityEligible(c, audio) &&
		(p.svc.preferredIPTV(c.rel) || protocolOf(c.rel) != core.ProtocolTorrent || p.svc.knownCached(c.rel))
}

func (p *searchPreparation) foregroundQualityEligible(c candidate, audio *core.AudioSearch) bool {
	if c.policy.Fallback > 0 || c.fallback || c.belowScore || c.identityConflict || !c.langOK ||
		audio.Exhausted() || c.audioEvidence < core.AudioUnknown || audio.PrefersVerifiedAudio() && c.audioEvidence < core.AudioNamed {
		return false
	}
	return true
}

// handoffPlayableSlate lets foreground validation start when discovery
// has a strong candidate for a cold Play, or the normal slate of two
// distinct choices in the leading rank band or a verified lead. Pending
// indexers still finish into the normal search cache.
func (p *searchPreparation) handoffPlayableSlate(ctx context.Context, round *sourceRound) []core.Release {
	if !core.ExplicitPlay(ctx) || !playbackSearch(ctx) || core.IsSpeculative(ctx) ||
		core.SpeculativeIndexerWork(ctx) || core.IsBackgroundCheck(ctx) || channelAvailabilityCheck(ctx) {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case p.disabled:
		p.slateDecline = "progressive discovery disabled"
	case p.refreshingProfile:
		p.slateDecline = "waiting for updated profile results"
	case p.offerReady != nil || p.preferredID != "" || !core.IsAutoVersionSelector(p.req.Prefer) || p.req.PreferredOnly:
		p.slateDecline = "waiting for selected version"
	case p.first.IsZero():
		p.slateDecline = "no results yet"
	case time.Since(p.first) < discoveryWindow:
		p.slateDecline = "initial discovery window open"
	default:
		p.slateDecline = ""
	}
	if p.slateDecline != "" {
		return nil
	}
	audio := core.PlaybackAudioSearch(ctx)
	elapsed := time.Since(p.first)
	coldSlate := p.ctx.Value(autoPlayChecksKey{}) != nil && audio == nil &&
		!p.svc.resolverCfg().SourceAlwaysFirst && elapsed >= coldSlateGrace
	var lead candidate
	var first string
	var skippedUnknown *candidate
	for _, c := range p.ranked {
		if p.svc.isBadRelease(c.rel) || p.svc.recentlyFailedRelease(c.rel) {
			continue
		}
		id := discoveryIdentity(c.rel)
		check := p.byID[c.rel.ID]
		if check == nil {
			check = p.byIdentity[id]
		}
		if check != nil {
			select {
			case <-check.done:
				if check.result.err != nil || !check.result.healthy {
					continue
				}
			default:
			}
		}
		if c.rel.OpensOnDemand() || c.keys.addonOrder != 0 {
			p.slateDecline = "source requires ordered opening"
			return nil
		}
		coldLead := coldSlate && !c.identityWeak && !c.audioUnverified && !c.localFirst &&
			c.bandwidth >= 0 && c.keys.sourceBand == 0 && !c.starved && !c.audioKnownWrong && !c.yearGuessed
		cacheUnconfirmed := protocolOf(c.rel) == core.ProtocolTorrent && !p.svc.knownCached(c.rel)
		switch {
		case c.autoVideo > autoVideoCopy:
			p.slateDecline = "video copy unconfirmed or unavailable"
		case !p.foregroundQualityEligible(c, audio):
			p.slateDecline = "release outside primary profile or audio requirements"
		case p.waitForPreferredSource(c):
			p.slateDecline = "preferred source window open"
		case skippedUnknown != nil && (!coldLead || !sameStartupRankBand(*skippedUnknown, c)):
			p.slateDecline = "next candidate ineligible or in a different rank band"
		case cacheUnconfirmed:
			if coldLead && first == "" && !p.svc.recentlyUncachedTorrent(c.rel) && !p.svc.knownUncached(c.rel.InfoHash) {
				// Keep the unknown torrent in the slate. It can still win
				// validation, and only an eligible peer may start it early.
				if skippedUnknown == nil {
					skippedUnknown = &c
				}
				continue
			}
			p.slateDecline = "torrent cache unconfirmed"
		}
		if p.slateDecline != "" {
			return nil
		}
		if coldLead && first == "" {
			if !p.discoveryHandoffReady(round, c, elapsed, p.discoveryHandoffWindow()) {
				p.slateDecline = "waiting for competing sources"
				return nil
			}
			return append([]core.Release(nil), p.all...)
		}
		if first == "" {
			if c.verified || p.svc.knownCached(c.rel) && p.atDiscoveryQualityCeiling(c) {
				if !p.discoveryHandoffReady(round, c, elapsed, p.discoveryHandoffWindow()) {
					p.slateDecline = "waiting for competing sources"
					return nil
				}
				return append([]core.Release(nil), p.all...)
			}
			lead, first = c, id
			continue
		}
		if !sameStartupRankBand(lead, c) {
			p.slateDecline = "next candidate in a different rank band"
			return nil
		}
		if first != id {
			if !p.discoveryHandoffReady(round, lead, elapsed, p.discoveryHandoffWindow()) {
				p.slateDecline = "waiting for competing sources"
				return nil
			}
			return append([]core.Release(nil), p.all...)
		}
	}
	switch {
	case first != "":
		p.slateDecline = "no second distinct candidate in leading rank band"
	case len(p.ranked) == 0:
		p.slateDecline = "no ranked candidates"
	case skippedUnknown != nil:
		p.slateDecline = "torrent cache unconfirmed"
	default:
		p.slateDecline = "no usable ranked candidates"
	}
	return nil
}

func (p *searchPreparation) logSlateDecline(exit string) {
	if !core.ExplicitPlay(p.ctx) || !playbackSearch(p.ctx) || core.IsSpeculative(p.ctx) ||
		core.SpeculativeIndexerWork(p.ctx) || core.IsBackgroundCheck(p.ctx) || channelAvailabilityCheck(p.ctx) {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.loggedSlateDecline {
		return
	}
	p.loggedSlateDecline = true
	reason := p.slateDecline
	if reason == "" {
		reason = "search finished before early handoff"
	}
	attrs := []any{"reason", reason, "exit", exit, "results", len(p.all)}
	if len(p.ranked) > 0 {
		lead := p.ranked[0]
		protocol := protocolOf(lead.rel)
		cache := "not applicable"
		if protocol == core.ProtocolTorrent {
			switch {
			case p.svc.knownCached(lead.rel):
				cache = "cached"
			case p.svc.recentlyUncachedTorrent(lead.rel) || p.svc.knownUncached(lead.rel.InfoHash):
				cache = "uncached"
			default:
				cache = "unknown"
			}
		}
		attrs = append(attrs, "lead_protocol", protocol, "lead_quality", qualityTier(lead.rel.Info),
			"lead_quality_rank", lead.keys.position, "lead_source_band", lead.keys.sourceBand,
			"lead_size_fit", lead.sizeFit, "lead_cache", cache)
	}
	p.svc.logger().InfoContext(p.ctx, "resolver: early discovery handoff declined", attrs...)
}

func (p *searchPreparation) searchPlaybackSources(ctx context.Context, indexer core.StreamingIndexer, req core.SearchRequest, arrived func([]core.Release)) ([]core.Release, bool, error) {
	// Offer discovery applies its own eligibility check as rows arrive.
	// A normal playable release must not cut off an alternate query for a disc.
	if p.refreshingProfile || p.offerReady != nil || !playbackSearch(p.ctx) || !core.IsAutoVersionSelector(p.req.Prefer) {
		r, err := indexer.SearchWith(ctx, req, arrived)
		return r, false, err
	}
	audio := core.PlaybackAudioSearch(p.ctx)
	rankCtx := core.WithLocalResponse(ctx)
	if route, _ := p.ctx.Value(usenetRoutingKey{}).(*usenetRouting); route != nil {
		rankCtx = context.WithValue(rankCtx, usenetRoutingKey{}, route)
	}
	usable := func(rows []core.Release) bool {
		defer p.recoverSearchPanic("rank source for fallback", nil)
		rows = p.svc.normalizeSearchResults(req, p.svc.stripNativeLocalFiles(rows))
		ranked, _, err := p.svc.rankCandidatesLocal(rankCtx, p.req, req, p.profile, rows, nil, "", false)
		return err == nil && slices.ContainsFunc(ranked, func(c candidate) bool {
			return p.foregroundLeadEligible(c, audio) && !p.svc.isBadRelease(c.rel)
		})
	}
	short, stop, found := newznab.UntilPlaybackMatch(ctx, func(rows []core.Release) bool {
		if core.ExplicitPlay(p.ctx) {
			first := p.firstArrival()
			if first.IsZero() || time.Since(first) < p.discoveryHandoffWindow() {
				return false
			}
		}
		return usable(rows)
	})
	defer stop()
	results, err := indexer.SearchWith(short, req, arrived)
	// A completed source's candidate can still be removed by the debrid
	// wrapper. If none survived, give the alternates their full turn.
	if found() && ctx.Err() == nil && !usable(results) {
		r, err := indexer.SearchWith(ctx, req, arrived)
		return r, false, err
	}
	return results, found(), err
}

// Source callbacks can run on indexer goroutines, outside the search worker.
func (p *searchPreparation) recoverSearchPanic(operation string, report func(error)) {
	if value := recover(); value != nil {
		p.svc.logger().Error("resolver search panic", "operation", operation, "title", p.search.ArrTitleKey, "panic", value, "stack", string(debug.Stack()))
		if report != nil {
			report(core.ErrNotAvailable)
		}
	}
}

// arrivalPublisher publishes what the sources of a search deliver, beside the
// search. One write runs at a time and the next takes everything that came
// meanwhile: a source can hand over its rows one by one.
type arrivalPublisher struct {
	mu      sync.Mutex
	waiting []core.Release
	running bool
	wg      sync.WaitGroup
}

func (a *arrivalPublisher) add(batch []core.Release, publish func([]core.Release)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.waiting = append(a.waiting, batch...)
	if a.running {
		return
	}
	a.running = true
	a.wg.Go(func() {
		for {
			a.mu.Lock()
			next := a.waiting
			a.waiting = nil
			a.running = len(next) > 0
			a.mu.Unlock()
			if len(next) == 0 {
				return
			}
			publish(next)
		}
	})
}

func (p *searchPreparation) searchLive(ctx context.Context, indexer core.StreamingIndexer, req core.SearchRequest, ls *liveSearch) ([]core.Release, bool, error) {
	defer p.reportPreferredDebridHold()
	// A film starts while the numbers of its new copies wait for the database.
	// One index of a very large library holds SQLite's only writer for seconds.
	play := !p.disabled && playbackSearch(ctx)
	var round *sourceRound
	var arrivals arrivalPublisher // of a play
	onArrived := func(searchCtx context.Context, batch []core.Release) {
		defer p.recoverSearchPanic("publish arriving sources", nil)
		batch = p.svc.stripNativeLocalFiles(batch)
		if len(batch) == 0 {
			return
		}
		if play {
			// The private slate can be ranked and checked while the batch's
			// selectable Parts wait, and so can the source go on.
			round.noteRows(batch)
			p.arrived(batch)
			norm := p.svc.normalizeSearchResults(req, slices.Clone(batch))
			ls.notePlay(norm)
			arrivals.add(norm, func(norm []core.Release) {
				defer p.recoverSearchPanic("publish arriving sources", nil)
				ls.publishBatch(searchCtx, norm, p.svc.publishPlayParts)
			})
			return
		}
		ls.add(p.svc, batch)
		round.noteRows(batch)
		p.arrived(batch)
	}
	if p.disabled {
		r, e := indexer.SearchWith(ctx, req, func(batch []core.Release) { onArrived(ctx, batch) })
		return p.svc.stripNativeLocalFiles(filterOutPlaceholders(r)), false, e
	}
	// Detach from Play cancel so a first healthy hit can start while the
	// remaining indexers finish into the search cache (better versions and
	// failover), and so a cancelled leader never aborts a joined follower.
	// Close still cancels and joins via bgCtx/bgWG.
	parent := debrid.CarryVerdictWrites(p.svc.bgCtx, ctx)
	searchCtx, cancel := context.WithCancel(core.CarryOwnSourceRequests(core.CarrySearchGather(core.CarrySearchLog(core.CarrySearchCoverage(core.InheritIndexerPurpose(parent, ctx), ctx), ctx), ctx), ctx))
	searchCtx = ls.withPlayPriority(searchCtx)
	searchCtx, round = p.watchSources(searchCtx, req)
	ls.mu.Lock()
	ls.sourceRound = round
	ls.mu.Unlock()
	coverage := core.SearchCoverageFrom(ctx)
	type answer struct {
		releases []core.Release
		err      error
	}
	done := make(chan answer, 1)
	// The foreground slate can race the final answer. Serialize publication
	// so a late handoff never replaces the worker's final cache entry.
	var publishMu sync.Mutex
	finished := false
	p.svc.bgMu.Lock()
	if p.svc.bgClosed {
		p.svc.bgMu.Unlock()
		cancel()
		p.svc.finishLiveSearch(ls, nil)
		return nil, false, context.Canceled
	}
	p.svc.bgWG.Add(1)
	p.svc.bgMu.Unlock()
	ls.setCancel(cancel)
	go func() {
		defer p.svc.bgWG.Done()
		defer cancel()
		defer p.svc.finishLiveSearch(ls, nil)
		defer arrivals.wg.Wait()
		sent := false
		defer p.recoverSearchPanic("progressive search", func(err error) {
			if !sent {
				done <- answer{err: err}
			}
		})
		r, cutoff, e := p.searchPlaybackSources(searchCtx, indexer, req, func(batch []core.Release) { onArrived(searchCtx, batch) })
		r = p.svc.stripNativeLocalFiles(filterOutPlaceholders(r))
		var norm, published []core.Release
		var final searchCacheEntry
		if e == nil && searchCtx.Err() == nil && !ls.isCanceled() {
			norm = p.svc.normalizeSearchResults(req, r)
			incomplete, gapUntil := p.svc.searchCoverage(coverage, norm)
			scope := ""
			if incomplete && cutoff {
				scope = p.shareKey
			}
			final = searchCacheEntry{
				req: req, results: norm, private: core.PrivateHashesFrom(searchCtx).Hashes(),
				incomplete: incomplete, incompleteScope: scope, gapUntil: gapUntil,
			}
		}
		if play {
			var private *searchCacheEntry
			if final.results != nil {
				private = &searchCacheEntry{}
				*private = final
				private.results = slices.Clone(norm)
			}
			ls.endPlay(private)
			done <- answer{r, e}
			sent = true
			arrivals.wg.Wait() // the final answer comes after them
			p.svc.publishPlayParts(searchCtx, req.ItemKey, norm)
		}
		func() {
			publishMu.Lock()
			defer publishMu.Unlock()
			if e == nil && searchCtx.Err() == nil && !ls.isCanceled() {
				published = p.svc.publishSearchAnswer(ctx, ls, final)
			}
			finished = true
		}()
		p.svc.finishLiveSearch(ls, published)
		if !sent {
			done <- answer{r, e}
			sent = true
		}
		if searchCtx.Err() == nil && !ls.isCanceled() {
			p.noteSourceAnswers(searchCtx, round, req, norm, cutoff)
		}
	}()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case a := <-done:
			p.logSlateDecline("search completed")
			return a.releases, false, a.err
		case <-ticker.C:
			ready := p.readyResults(round)
			why := "source discovery handed off available candidates"
			if p.offerReady != nil {
				why = "source discovery found an eligible disc offer"
				if core.IsExplicitVersionSlotSelector(p.req.Prefer) {
					why = "source discovery found an eligible version"
				}
			}
			if len(ready) == 0 {
				ready = p.handoffPlayableSlate(ctx, round)
				why = "source discovery handed off a playable slate"
			}
			if len(ready) == 0 {
				ready = p.overdueResults(ctx)
				why = "source discovery stopped waiting on slow indexers"
				if len(ready) > 0 {
					p.logSlateDecline("play deadline")
				}
			}
			if len(ready) == 0 {
				ready = p.unwaitedResults(ctx, round)
			}
			if len(ready) > 0 {
				if ctx.Err() != nil {
					if ls.detachLeader() {
						<-done
					}
					return nil, false, ctx.Err()
				}
				ls.markKeepRunning()
				p.svc.logger().Info(why, "candidates", len(ready), "elapsed", time.Since(p.firstArrival()),
					"pending_sources", round.recordHandoff())
				// A film can use its private candidates immediately. Cache only
				// the published snapshot, and leave publication in progress to
				// the search worker if it is already writing the final answer.
				locked := publishMu.TryLock()
				if !locked && !play {
					publishMu.Lock()
					locked = true
				}
				if locked && !finished && (core.SeasonLookupFrom(ctx) == nil || req.Type != core.TypeEpisode || req.Episode <= 0) {
					batch, _, _, _ := ls.snapshot()
					entry := searchCacheEntry{
						req: req, results: batch,
						private: core.PrivateHashesFrom(searchCtx).Hashes(), incomplete: true,
					}
					if play {
						entry.results = p.svc.stripNativeLocalFiles(entry.results)
						p.svc.storePublishedSearchCacheEntry(entry, ls.write)
					} else {
						entry.results = append(batch, novelReleases(batch, ready)...)
						p.svc.storeSearchCacheEntry(entry, ls.write)
					}
				}
				if locked {
					publishMu.Unlock()
				}
				if play && ctx.Err() != nil {
					return nil, false, ctx.Err()
				}
				p.live = ls
				p.partial.Store(true)
				// SearchWith keeps running on bgCtx; the worker defers cancel.
				p.svc.keepSearchCancel(cancel)
				return ready, true, nil
			}
		case <-ctx.Done():
			if ls.detachLeader() {
				<-done
			}
			return nil, false, ctx.Err()
		}
	}
}

// searchShared runs a non-streaming shared Play search on bgCtx so a cancelled
// leader detaches without aborting followers that joined the same liveSearch.
func (p *searchPreparation) searchShared(ctx context.Context, indexer core.Indexer, req core.SearchRequest, ls *liveSearch) ([]core.Release, error) {
	parent := debrid.CarryVerdictWrites(p.svc.bgCtx, ctx)
	searchCtx, cancel := context.WithCancel(core.CarryOwnSourceRequests(core.CarrySearchGather(core.CarrySearchLog(core.CarrySearchCoverage(core.InheritIndexerPurpose(parent, ctx), ctx), ctx), ctx), ctx))
	searchCtx = ls.withPlayPriority(searchCtx)
	coverage := core.SearchCoverageFrom(ctx)
	type answer struct {
		releases []core.Release
		err      error
	}
	done := make(chan answer, 1)
	p.svc.bgMu.Lock()
	if p.svc.bgClosed {
		p.svc.bgMu.Unlock()
		cancel()
		p.svc.finishLiveSearch(ls, nil)
		return nil, context.Canceled
	}
	p.svc.bgWG.Add(1)
	p.svc.bgMu.Unlock()
	ls.setCancel(cancel)
	go func() {
		defer p.svc.bgWG.Done()
		defer cancel()
		defer p.svc.finishLiveSearch(ls, nil)
		defer p.recoverSearchPanic("shared search", func(err error) {
			done <- answer{err: err}
		})
		r, e := indexer.Search(searchCtx, req)
		r = p.svc.stripNativeLocalFiles(filterOutPlaceholders(r))
		var published []core.Release
		if e == nil && searchCtx.Err() == nil && !ls.isCanceled() {
			norm := p.svc.normalizeSearchResults(req, r)
			incomplete, gapUntil := p.svc.searchCoverage(coverage, norm)
			published = p.svc.publishSearchAnswer(ctx, ls, searchCacheEntry{
				req: req, results: norm, private: core.PrivateHashesFrom(searchCtx).Hashes(),
				incomplete: incomplete, gapUntil: gapUntil,
			})
		}
		p.svc.finishLiveSearch(ls, published)
		done <- answer{r, e}
	}()
	select {
	case a := <-done:
		return a.releases, a.err
	case <-ctx.Done():
		if ls.detachLeader() {
			<-done
		}
		return nil, ctx.Err()
	}
}

// waitForPlaySearch prepares a follower's own candidates from the leader's
// batches. The follower's deadline and cancellation do not stop discovery
// while other callers remain active.
func (p *searchPreparation) waitForPlaySearch(ctx context.Context, ls *liveSearch) (*searchCacheEntry, error) {
	defer ls.leaveFollower()
	defer p.reportPreferredDebridHold()
	remaining := playStartDeadline
	if started := ls.startedAt(); !started.IsZero() && p.svc != nil {
		remaining = max(0, playStartDeadline-p.svc.now().Sub(started))
	}
	if shared := usenetDiscoveryDeadline(p.ctx); !shared.IsZero() {
		remaining = min(remaining, max(0, time.Until(shared)))
	}
	deadline := time.NewTimer(remaining)
	defer deadline.Stop()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	var seen uint64
	overdue := remaining == 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		ls.mu.Lock()
		rev, done, changed, answer := ls.rev, ls.done, ls.changed, ls.playAnswer
		round := ls.sourceRound
		var results []core.Release
		if rev != seen {
			results = ls.playRowsLocked()
		}
		ls.mu.Unlock()
		if done || answer != nil {
			p.logSlateDecline("shared search completed")
			if answer != nil {
				out := *answer
				out.results = slices.Clone(out.results)
				return &out, nil
			}
			return nil, nil
		}
		if len(results) > 0 {
			p.arrived(results)
		}
		seen = rev
		if ready := p.readyResults(round); len(ready) > 0 {
			return p.followPlaySearch(ls, ready), nil
		}
		if ready := p.handoffPlayableSlate(ctx, round); len(ready) > 0 {
			return p.followPlaySearch(ls, ready), nil
		}
		if overdue && (len(results) > 0 || !p.search.AnimeEpisode() || p.search.AnimeNames() == nil) {
			if snap, _, _ := ls.playSnapshot(); len(snap) > 0 && p.canUsePartial(ctx, snap) {
				p.logSlateDecline("play deadline")
				return p.followPlaySearch(ls, snap), nil
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-changed:
		case <-ticker.C:
		case <-deadline.C:
			overdue = true
			if snap, _, _ := ls.playSnapshot(); len(snap) > 0 && p.canUsePartial(ctx, snap) {
				p.logSlateDecline("play deadline")
				return p.followPlaySearch(ls, snap), nil
			}
		}
	}
}

func (p *searchPreparation) reportPreferredDebridHold() {
	p.mu.Lock()
	waited := p.waitedForPreferredDebrid
	p.waitedForPreferredDebrid = false
	p.mu.Unlock()
	if waited {
		core.NotePreferredDebridHold(p.ctx)
	}
}

// Raw snapshots have not passed this viewer's discovery ranking.
func (p *searchPreparation) canUsePartial(ctx context.Context, rows []core.Release) bool {
	if !p.search.AnimeEpisode() || p.search.AnimeNames() == nil {
		return true
	}
	ranked, _, err := p.svc.rankCandidatesLocal(core.WithLocalResponse(ctx), p.req, p.search, p.profile, rows, nil, "", false)
	if err == nil && len(ranked) > 0 {
		return true
	}
	route, _ := ctx.Value(usenetRoutingKey{}).(*usenetRouting)
	if route == nil || route.discoveryDeadline.IsZero() || route.fallback || time.Now().Before(route.discoveryDeadline) {
		return false
	}
	// The preferred pass may have no anime match while a numbered episode
	// is already in hand for fallback. Keep waiting when neither slate fits.
	fallback := &usenetRouting{fallback: true, preferLocal: route.preferLocal}
	fallbackCtx := context.WithValue(core.WithLocalResponse(ctx), usenetRoutingKey{}, fallback)
	ranked, _, err = p.svc.rankCandidatesLocal(fallbackCtx, p.req, p.search, p.profile, rows, nil, "", false)
	return err == nil && len(ranked) > 0
}

func (p *searchPreparation) followPlaySearch(ls *liveSearch, results []core.Release) *searchCacheEntry {
	ls.markKeepRunning()
	p.live = ls
	p.partial.Store(true)
	return &searchCacheEntry{results: results, incomplete: true}
}

// nextResults follows the same search after its initial snapshot failed.
func (p *searchPreparation) nextResults(ctx context.Context, seen []core.Release, wait bool) []core.Release {
	ids := make(map[string]bool, len(seen))
	for _, r := range seen {
		ids[r.ID] = true
	}
	for {
		results, done, changed := p.live.playSnapshot()
		extra := slices.DeleteFunc(results, func(r core.Release) bool { return ids[r.ID] })
		if len(extra) > 0 || done || !wait || ctx.Err() != nil {
			return extra
		}
		select {
		case <-ctx.Done():
		case <-changed:
		}
	}
}

// overdueResults hands a viewer's Play everything that has arrived once
// playStartDeadline has passed with no early check healthy (early checks run
// on the background budget, so an uncached torrent waits for foreground
// validation). Speculative and background work keeps waiting for the fleet.
func (p *searchPreparation) overdueResults(ctx context.Context) []core.Release {
	if core.SpeculativeIndexerWork(ctx) || core.IsBackgroundCheck(ctx) {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.disabled || p.offerReady != nil || len(p.all) == 0 {
		return nil
	}
	start := p.first
	if p.refreshingProfile {
		start = p.started
	}
	deadline := usenetDiscoveryDeadline(p.ctx)
	if deadline.IsZero() && !start.IsZero() {
		deadline = start.Add(playStartDeadline)
	}
	if deadline.IsZero() || time.Now().Before(deadline) {
		return nil
	}
	if core.IsExplicitVersionSlotSelector(p.req.Prefer) {
		// An unhealthy offer needs a complete search for equivalent sources.
		// The healthy-offer fast path is handled by readyResults.
		return nil
	}
	if p.search.AnimeEpisode() && p.search.AnimeNames() != nil && len(p.ranked) == 0 &&
		(usenetDiscoveryDeadline(p.ctx).IsZero() || !p.canUsePartial(p.ctx, p.all)) {
		return nil
	}
	if p.preferredID != "" && !p.seen[p.preferredID] {
		// Keep waiting for an explicit release until an indexer returns it.
		return nil
	}
	return append([]core.Release(nil), p.all...)
}

// keepSearchCancel marks cancel as owned by the background search so an
// early Play start is not a leaked context.
func (s *Service) keepSearchCancel(context.CancelFunc) {}

func (p *searchPreparation) attach(cs []candidate) {
	p.mu.Lock()
	defer p.mu.Unlock()
	attachOne := func(c *candidate) {
		r := c.rel
		if original, ok := p.releases[r.ID]; ok && original.Name == r.Name && original.Size == r.Size && original.NZBURL == r.NZBURL && original.Protocol == r.Protocol {
			check := p.byID[r.ID]
			// Full discovery can refine the file to select from a pack.
			if protocolOf(r) == core.ProtocolUsenet && (original.NZBRef != r.NZBRef || !original.Target.SameFile(r.Target)) {
				return
			}
			c.prepared = check
		}
	}
	for i := range cs {
		attachOne(&cs[i])
		for j := range cs[i].fallbacks {
			attachOne(&cs[i].fallbacks[j])
		}
	}
}

// firstArrival is when this Play's first search results arrived, or zero.
func (p *searchPreparation) firstArrival() time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.first
}

func (p *searchPreparation) close() {
	p.mu.Lock()
	p.closed = true
	if p.hedge != nil {
		p.hedge.Stop()
	}
	p.mu.Unlock()
	p.checks.close()
}
