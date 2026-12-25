package resolver

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

// sourcePreparer is optional: regular Usenet-only indexers need no extra
// work. Debrid indexers can learn cache availability before ranked health
// checks spend their entire budget on unknown torrent descriptors.
type sourcePreparer interface {
	PrepareSources(context.Context, []core.Release) []core.Release
}

func (s *Service) prepareSources(ctx context.Context, cands []candidate, title *core.Title, tr *Trace, scopes ...*candidateChecks) []candidate {
	if channelAvailabilityCheck(ctx) {
		return cands
	}
	// Fallback ordering is strict by resolution and imported source preference.
	// Source preparation routes peers and can promote a lower tier.
	if len(cands) > 0 && cands[0].fallback {
		return cands
	}
	p, ok := s.indexer.(sourcePreparer)
	if !ok || len(cands) < 2 {
		return cands
	}
	if prepared := cands[0].prepared; prepared != nil {
		select {
		case <-prepared.done:
			if prepared.result.healthy && prepared.result.err == nil {
				// Discovery already produced a playable leading candidate;
				// descriptor preparation must not add another network wait.
				return cands
			}
		default:
		}
	}
	mode := strings.ToLower(strings.TrimSpace(s.resolverCfg().SourcePreference))
	boundDebrid := coldPlay(ctx) && s.resolverCfg().HealthRace != 1 && !s.resolverCfg().SourceAlwaysFirst
	if cands[0].verified && (mode != PreferDebrid || protocolOf(cands[0].rel) == core.ProtocolTorrent) && !(s.usenetBackingOff() && protocolOf(cands[0].rel) == core.ProtocolUsenet) {
		return cands
	}
	if s.preferredIPTV(cands[0].rel) || s.knownCached(cands[0].rel) || s.readyPeer(cands) >= 0 {
		// Go straight to validation without waiting for more torrent
		// descriptors. For UHD, a stale cache answer can otherwise put a
		// large backup NZB entirely behind provider trials.
		if len(scopes) > 0 && scopes[0] != nil {
			s.prepareCachedUHDBackup(ctx, cands, scopes[0])
		}
		return cands
	}
	margin := s.resolverCfg().SourceScoreMargin
	if margin <= 0 {
		margin = defaultSourceScoreMargin
	}
	lead := cands[0]
	// Discovery can only promote an eligible peer of the leading tier.
	// Lower tiers remain fallbacks and resolve on demand if reached.
	eligible := func(c candidate) bool {
		return c.bandwidth >= lead.bandwidth && sameQuality(c, lead) && c.rel.Score >= lead.rel.Score-margin
	}
	var releases []core.Release
	var torrents []int // indexes preparation could promote
	for i, c := range cands {
		if min(core.AudioUnknown, c.audioEvidence) < min(core.AudioUnknown, lead.audioEvidence) {
			continue
		}
		if c.rel.Protocol == core.ProtocolTorrent && (eligible(c) || (s.usenetBackingOff() && protocolOf(lead.rel) == core.ProtocolUsenet)) {
			releases = append(releases, c.rel)
			torrents = append(torrents, i)
			if len(releases) == 12 {
				break
			}
		}
	}
	if len(releases) == 0 {
		return cands
	}
	// Ranked Auto validation can resolve an unknown descriptor alongside
	// the Usenet lead. A separate hold would spend the lead's startup time
	// on the same lookup, with no ready torrent to route yet.
	if coldPlay(ctx) && s.resolverCfg().HealthRace != 1 &&
		mode != PreferDebrid && protocolOf(lead.rel) == core.ProtocolUsenet &&
		!s.usenetBackingOff() && !slices.ContainsFunc(releases, func(rel core.Release) bool {
		return !needsTorrentDescriptor(rel)
	}) {
		return cands
	}
	scope := &candidateChecks{}
	scoped := len(scopes) > 0 && scopes[0] != nil
	if scoped {
		scope = scopes[0]
	} else {
		// No owner outlives this call, so speculative checks stay off
		// (as before) and the preparation goroutine is joined here.
		defer scope.close()
	}
	discoveryStart := time.Now()
	// On a viewer's Auto Play (equivalentGraceKey) a healthy backup that is
	// equivalent and no worse in audio or HDR (earlyEquivalent) waits less:
	// the grace counts from when this Play's source discovery began, and
	// once the backup is healthy at most the lead's hedge delay remains.
	origin, shortGrace := equivalentGraceFrom(ctx)
	graceFrom := discoveryStart
	if shortGrace && !origin.IsZero() && origin.Before(graceFrom) {
		graceFrom = origin
	}
	holdOutcome, holdCapped, adopted := "cancelled", false, false
	defer func() {
		s.logger().Info("resolver: source preparation hold",
			"hold_ms", time.Since(discoveryStart).Milliseconds(),
			"outcome", holdOutcome,
			"torrents", len(releases),
			"short_grace", shortGrace,
			"grace_from_discovery_ms", discoveryStart.Sub(graceFrom).Milliseconds(),
			"capped", holdCapped,
			"adopted_check", adopted)
	}()
	// This is the same independent Usenet hedge that ranked validation
	// would run next. Start its grab/health check while torrent hashes
	// and cache status are discovered, and reuse its exact result later.
	// When it fails, the next eligible Usenet candidate starts at once,
	// mirroring the ranked window instead of idling until discovery ends.
	var hedge *candidateCheck
	hedgeIdx := -1
	background := core.SpeculativeIndexerWork(ctx) || core.IsBackgroundCheck(ctx)
	// A verified play probe can supply the exact NZB without another grab.
	// Still run candidate validation: it checks the release identity and
	// rejects a newer negative verdict for that payload.
	preparedAuto := preparedAutoSource(ctx)
	canProbePreparedLead := shortGrace && mode != PreferDebrid && preparedAuto != nil &&
		preparedAuto.HealthVerified && protocolOf(lead.rel) == core.ProtocolUsenet &&
		preparedMatchesRelease(preparedAuto, lead.rel)
	startHedge := func(from int) {
		hedge, hedgeIdx = nil, -1
		if core.PlaybackAudioSearch(ctx) != nil || !scoped || (background && !core.SpeculativeGrabsAllowed(ctx)) || (s.resolverCfg().OptimisticStart && !(from == 0 && canProbePreparedLead)) || s.usenetBackingOff() {
			return
		}
		// Speculative checks share ranked validation's attempt budget.
		// routeSources moves at most two candidates ahead of a checked
		// one, so starting only below maxHealthAttempts-2 keeps every
		// prep-checked candidate inside the budget after reordering.
		for i := from; i < len(cands) && i < maxHealthAttempts-2; i++ {
			c := &cands[i]
			canRaceDebrid := boundDebrid && debridHasHealthyUsenetBackup(lead, *c, margin)
			if protocolOf(c.rel) != core.ProtocolUsenet || !eligible(*c) && !canRaceDebrid {
				continue
			}
			if c.prepared == nil {
				c.prepared = scope.start(ctx, s, c.rel)
			} else if !canRaceDebrid {
				continue
			}
			hedge, hedgeIdx = c.prepared, i
			return
		}
	}
	// An early check from discovery that already passed is a healthy backup
	// in hand: on an Auto Play it is used as is, with no new check or grab.
	if shortGrace && core.PlaybackAudioSearch(ctx) == nil && !s.usenetBackingOff() {
		for i := 1; i < len(cands) && i < maxHealthAttempts-2; i++ {
			c := cands[i]
			if protocolOf(c.rel) != core.ProtocolUsenet || c.prepared == nil || !(eligible(c) || boundDebrid && debridHasHealthyUsenetBackup(lead, c, margin)) {
				continue
			}
			select {
			case <-c.prepared.done:
				if c.prepared.result.healthy && c.prepared.result.err == nil {
					hedge, hedgeIdx, adopted = c.prepared, i, true
				}
			default:
			}
			if adopted {
				break
			}
		}
	}
	if !adopted {
		startHedge(0)
	}
	pctx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	prep := &pendingPrep{cancel: cancel, done: make(chan []core.Release, 1)}
	scope.preps = append(scope.preps, prep)
	go func() { prep.done <- p.PrepareSources(pctx, releases) }()
	apply := func(prepared []core.Release) []candidate {
		holdOutcome = "prepared"
		prep.consumed = true
		cancel()
		byID := make(map[string]core.Release, len(prepared))
		for _, r := range prepared {
			byID[r.ID] = r
		}
		for i := range cands {
			if r, ok := byID[cands[i].rel.ID]; ok {
				cands[i].rel.InfoHash, cands[i].rel.MagnetURL = r.InfoHash, r.MagnetURL
				cands[i].rel.Private = cands[i].rel.Private || r.Private
				cands[i].rel.TorrentFiles = r.TorrentFiles
				cands[i].rel.UseTorrentSource(r.TorrentSource())
			}
		}
		s.cachePreparedSources(title, byID)
		return s.routeSources(cands, title, tr)
	}
	// A healthy hedge may proceed without the preparation outcome only
	// when it is equivalent (tier, edition, bandwidth, score margin) to
	// the current lead and to every torrent preparation could promote,
	// and no verified source is in play. Anything else waits in full.
	canProceed := func(ready int) bool {
		if cands[0].verified {
			return false
		}
		if ready != 0 && !graceHedge(ctx, cands[0], cands[ready], margin) {
			return false
		}
		for _, ti := range torrents {
			if ti != ready && !graceHedge(ctx, cands[ti], cands[ready], margin) {
				return false
			}
		}
		return true
	}
	// earlyFor: the ready backup is no worse in audio or HDR than the lead
	// and every torrent preparation could still promote.
	earlyFor := func(ready int) bool {
		if !earlyEquivalent(cands[0], cands[ready]) {
			return false
		}
		for _, ti := range torrents {
			if ti != ready && !earlyEquivalent(cands[ti], cands[ready]) {
				return false
			}
		}
		return true
	}
	// abandon stops waiting for preparation: ranked validation proceeds
	// with the ready source, its grace counted from discovery start.
	// The scope still cancels and joins the preparation goroutine.
	abandon := func() []candidate {
		select {
		case prepared := <-prep.done:
			return apply(prepared)
		default:
		}
		cancel()
		holdOutcome = "healthy backup"
		cands[0].graceStart = discoveryStart
		return cands
	}
	var timer *time.Timer
	var grace <-chan time.Time
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		var hedgeDone <-chan struct{}
		if hedge != nil {
			hedgeDone = hedge.done
		}
		select {
		case prepared := <-prep.done:
			return apply(prepared)
		case <-hedgeDone:
			v, ready, hedgeCheck := hedge.result, hedgeIdx, hedge
			hedge = nil
			if ctx.Err() != nil {
				cancel()
				return cands
			}
			if v.healthy && v.err == nil {
				// An explicit Usenet preference leaves preparation nothing
				// that could displace the routed Usenet lead: routing after
				// discovery still puts the first eligible Usenet release
				// first. A lead already proven healthy proceeds at once.
				// Auto also keeps a verified Usenet lead. Discovery of
				// another torrent cannot displace it under Auto routing,
				// and ranked validation will adopt this exact check.
				if ready == 0 && (mode == PreferUsenet ||
					(shortGrace && !background && mode != PreferDebrid && v.healthChecked)) {
					return abandon()
				}
				// A healthy backup is in hand; spend no more speculative
				// checks. It may proceed once preparation has had the
				// same grace ranked validation gives a preferred source.
				if boundDebrid && (v.healthChecked || v.healthCached) && debridHasHealthyUsenetBackup(lead, cands[ready], margin) {
					// Give debrid the remaining grace in validation, where it
					// can prove playback. Descriptor preparation cannot prove it.
					return abandon()
				}
				if canProceed(ready) {
					wait := time.Until(discoveryStart.Add(rankedSourceGrace))
					if shortGrace && earlyFor(ready) {
						wait = time.Until(graceFrom.Add(rankedSourceGrace))
						// Count the cap from when the backup was healthy.
						healthyAt := time.Now()
						if !hedgeCheck.finished.IsZero() {
							healthyAt = hedgeCheck.finished
						}
						if left := time.Until(healthyAt.Add(s.healthHedgeDelay(cands[0].rel))); left < wait {
							wait, holdCapped = left, true
						}
					}
					if wait <= 0 {
						return abandon()
					} else if timer == nil {
						timer = time.NewTimer(wait)
						grace = timer.C
					}
				}
			} else {
				startHedge(ready + 1)
			}
		case <-grace:
			return abandon()
		case <-ctx.Done():
			cancel()
			return cands
		}
	}
}

// cachePreparedSources persists torrent hashes and magnets discovered during
// PrepareSources back into the in-memory search cache and recent-release index
// so subsequent Variants() calls see the same cached state and rank the same
// release first.
func (s *Service) cachePreparedSources(title *core.Title, byID map[string]core.Release) {
	if len(byID) == 0 {
		return
	}
	// A prepared .torrent can show that a release is private: it counts
	// for this process and is kept with the title's cached results.
	var private []string
	for id, p := range byID {
		// The bounded indexer descriptor cache keeps the original file.
		// Search and console caches only need the magnet.
		if len(p.TorrentData()) > 0 {
			p.SetTorrentSource(p.TorrentMagnet(), nil)
			byID[id] = p
		}
		if p.Private && p.InfoHash != "" {
			private = append(private, strings.ToLower(p.InfoHash))
		}
	}
	core.NotePrivateHashes(context.Background(), private)
	if title != nil {
		key := searchCacheKey(s.titleSearchRequest(title))
		s.mu.Lock()
		cacheChanged := false
		if e, ok := s.searchCache[key]; ok {
			updated := make([]core.Release, len(e.results))
			copy(updated, e.results)
			for i := range updated {
				if p, ok := byID[updated[i].ID]; ok {
					if src := p.TorrentSource(); src != nil && src != updated[i].TorrentSource() {
						updated[i].UseTorrentSource(src)
						updated[i].TorrentFiles = p.TorrentFiles
						cacheChanged = true
					}
					if updated[i].InfoHash == "" && p.InfoHash != "" {
						updated[i].InfoHash = p.InfoHash
						cacheChanged = true
					}
					if updated[i].MagnetURL == "" && p.MagnetURL != "" {
						updated[i].MagnetURL = p.MagnetURL
						cacheChanged = true
					}
					if !updated[i].Private && p.Private {
						updated[i].Private = true
						updated[i].MagnetURL = p.MagnetURL
						cacheChanged = true
					}
				}
			}
			if len(private) > 0 {
				e.private = unionHashes(e.private, private)
				s.searchCache[key] = e
			}
			if cacheChanged {
				e.results = updated
				s.searchCache[key] = e
			}
		}
		s.mu.Unlock()
		if cacheChanged {
			s.InvalidateDetailVariants()
		}
	}
	c := &s.con
	c.mu.Lock()
	for id, p := range byID {
		if r, ok := c.recent[id]; ok {
			if src := p.TorrentSource(); src != nil {
				r.rel.UseTorrentSource(src)
				r.rel.TorrentFiles = p.TorrentFiles
			}
			if r.rel.InfoHash == "" && p.InfoHash != "" {
				r.rel.InfoHash = p.InfoHash
			}
			if r.rel.MagnetURL == "" && p.MagnetURL != "" {
				r.rel.MagnetURL = p.MagnetURL
			}
			if !r.rel.Private && p.Private {
				r.rel.Private = true
				r.rel.MagnetURL = p.MagnetURL
			}
			c.recent[id] = r
		}
	}
	c.mu.Unlock()
}

// prepareCachedUHDBackup checks one comparable NZB while a cached torrent
// is being tried. Normal validation still determines source order. The
// delay allows a healthy torrent to finish without another indexer grab.
func (s *Service) prepareCachedUHDBackup(ctx context.Context, cands []candidate, scope *candidateChecks) {
	lead := cands[0]
	if lead.rel.Protocol != core.ProtocolTorrent || lead.rel.Info.ResolutionTier() < 2160 ||
		lead.verified || lead.rel.OpensOnDemand() || lead.keys.addonOrder > 0 ||
		!playbackSearch(ctx) || core.IsSpeculative(ctx) || core.SpeculativeIndexerWork(ctx) ||
		core.IsBackgroundCheck(ctx) || core.PlaybackAudioSearch(ctx) != nil ||
		s.resolverCfg().OptimisticStart || s.usenetBackingOff() {
		return
	}
	for i := 1; i < len(cands) && i < maxHealthAttempts-2; i++ {
		c := &cands[i]
		if c.rel.Protocol == core.ProtocolUsenet && c.prepared == nil && !c.rel.OpensOnDemand() &&
			c.keys.addonOrder == 0 && !c.fallback && c.rel.Info.ResolutionTier() == lead.rel.Info.ResolutionTier() &&
			c.bandwidth >= lead.bandwidth && c.rel.Info.Edition == lead.rel.Info.Edition &&
			samePreferenceTier(lead, *c) && releasepolicy.Equivalent(lead.policy, c.policy) && pluginKeysEqual(lead, *c) &&
			c.langRank == lead.langRank && c.langOK == lead.langOK && sourceClass(c.rel.Info.Source) == sourceClass(lead.rel.Info.Source) {
			c.prepared = scope.startAfter(ctx, s, c.rel, s.healthHedgeDelay(lead.rel))
			return
		}
	}
}
