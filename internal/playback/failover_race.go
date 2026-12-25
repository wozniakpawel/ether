package playback

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// failoverRaceWidth is how many alternates a mid-stream failover opens at
// once. Opening one is mostly waiting (an indexer fetch, a first article or
// first range, a header read), and the viewer is stalled until one works,
// so trying them one after another multiplied the stall by every broken
// alternate.
const failoverRaceWidth = 3

// orderFallbackQuality preserves the resolver's tie-breaks within each quality.
func (s *session) orderFallbackQuality(alts []core.Release) []core.Release {
	if len(alts) < 2 || !isAutoVersionSelector(s.prefer) || core.SingleOnDemandAddon(alts) != "" ||
		slices.IsSortedFunc(alts, s.compareFallbackQuality) {
		return alts
	}
	alts = slices.Clone(alts)
	slices.SortStableFunc(alts, s.compareFallbackQuality)
	return alts
}

func (s *session) compareFallbackQuality(a, b core.Release) int {
	// Explicit picks keep the resolver's cut and slot order during recovery.
	if !isAutoVersionSelector(s.prefer) {
		return 0
	}
	return core.CompareFallbackQuality(a.Info, b.Info, s.qualityOrder)
}

// canRaceFallback keeps concurrent Auto checks within a quality group.
// A lower group starts after the current group finishes.
func (s *session) canRaceFallback(cands []core.Release, next, running int) bool {
	return next < len(cands) && (running == 0 || s.compareFallbackQuality(cands[next-1], cands[next]) == 0)
}

type verifiedAlternatesKey struct{}

const plexColdAlternateFetchBudget = 4 * time.Second

func coldAlternateFetchContext(ctx context.Context, s *session, alt core.Release, hasNext bool) (context.Context, context.CancelFunc) {
	if hasNext && s.caps.Protocol == "plex" && alt.Protocol == core.ProtocolTorrent && !alt.OpensOnDemand() {
		// Leave time for the other candidates and their probes during the
		// client's source wait. A sole candidate keeps the usual open budget.
		return context.WithTimeout(ctx, plexColdAlternateFetchBudget)
	}
	return ctx, func() {}
}

func verifiedAlternate(ctx context.Context, alt core.Release) []byte {
	payloads, _ := ctx.Value(verifiedAlternatesKey{}).(map[string][]byte)
	return payloads[alt.ID]
}

type refusingSourceRecoveryKey struct{}

func (m *Manager) alternateUnreachable(alt core.Release) bool {
	return m.deps.UnreachableRelease != nil && m.deps.UnreachableRelease(alt) != nil
}

func (m *Manager) fetchAlternate(ctx context.Context, alt core.Release, fetch func(context.Context, core.Release) ([]byte, error)) ([]byte, error) {
	if payload := verifiedAlternate(ctx, alt); len(payload) > 0 {
		return payload, nil
	}
	if prepared, _ := ctx.Value(readAheadAlternateKey{}).(*core.Resolution); prepared != nil && prepared.Release.ID == alt.ID {
		return prepared.NZB, nil
	}
	ctx = core.WithDebridFailover(ctx)
	if alt.Protocol == core.ProtocolTorrent {
		if ctx.Value(refusingSourceRecoveryKey{}) == true {
			// Protect the request time available to alternatives while a
			// different delivery service is being considered.
			budget := 4 * time.Second
			if deadline, ok := ctx.Deadline(); ok {
				budget = min(budget, time.Until(deadline)/3)
			}
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, budget)
			defer cancel()
		}
		if !core.IsDebridActiveRecovery(ctx) || ctx.Value(refusingSourceRecoveryKey{}) == true {
			ctx = core.WithDebridPlaybackDeadline(ctx, time.Now().Add(2*time.Second))
		}
	}
	return fetch(ctx, alt)
}

type tentativeStartupProbeKey struct{}

type raceResult struct {
	alt         core.Release
	g           *generation
	err         error
	interrupted bool
	fetch       bool
}

// raceAlternates opens untried alternates concurrently, keeping width in
// flight, and returns the first that opens. Releases that failed are
// returned so the caller does not try them again. Late successes are
// dropped in the background. Add-on stream links that open on demand
// (core.Release.OpensOnDemand) never race: each open makes the add-on fetch
// a release, so the sequential failover tries them one after another.
func (m *Manager) raceAlternates(ctx context.Context, s *session, tried []string, alternates []core.Release, fallback func(int64) core.MediaInfo, width int, accept func(context.Context, *generation) error, prefer func(*generation) bool) (*generation, []string, error) {
	return m.raceGenerations(ctx, s, tried, alternates, fallback, width, accept, prefer, true, nil)
}

func (m *Manager) raceGenerations(ctx context.Context, s *session, tried []string, alternates []core.Release, fallback func(int64) core.MediaInfo, width int, accept func(context.Context, *generation) error, prefer func(*generation) bool, swap bool, budget *failoverBudget) (*generation, []string, error) {
	var cands []core.Release
	gate := m.failoverPreferenceGate(ctx, s, tried)
	if !swap {
		// Copy substitution runs after startup has selected a playable
		// primary. The gate's untried preference only orders source
		// admission and failover, not this optional delivery improvement.
		gate.untried = ""
	}
	for _, alt := range alternates {
		if alt.ID != "" && !m.alternateUnreachable(alt) && m.sourceAllowedByAlwaysUsenet(alt) && m.ownerPinAllows(s, alt.ID) && !gate.blocks(alt.ID) && !alt.OpensOnDemand() && !slices.Contains(tried, alt.ID) && !m.titleReleaseRejected(ctx, s.ident.key, alt) && m.releaseMatchesTitle(ctx, alt, s.title) {
			cands = append(cands, alt)
		}
	}
	if m.deps.FetchNZB == nil || len(cands) == 0 {
		return nil, nil, nil
	}
	rctx, cancel := context.WithCancel(ctx)
	if !swap {
		rctx = context.WithValue(rctx, tentativeStartupProbeKey{}, true)
	}
	results := make(chan raceResult, len(cands))
	altSel, altFallback, allowScreenEncodeLimit := s.alternateMeta()
	next, running := 0, 0
	launch := func() {
		alt := cands[next]
		next++
		if m.alternateUnreachable(alt) {
			return
		}
		budget.charge()
		running++
		go func() {
			publish := func(result raceResult) {
				result.interrupted = rctx.Err() != nil
				results <- result
			}
			nzb, err := m.fetchAlternate(rctx, alt, m.deps.FetchNZB)
			if err != nil {
				publish(raceResult{alt: alt, err: err, fetch: true})
				return
			}
			res := &core.Resolution{VersionSelector: altSel, QualityFallback: altFallback, AllowScreenEncodeLimit: allowScreenEncodeLimit, Title: s.ident.key, Release: alt, NZB: nzb, ResolvedAt: m.now()}
			var persisted *probeCache
			if !swap {
				persisted = m.persistedProbe(rctx, s.ident.userID, s.ident.key, alt.ID, nzb)
			}
			g, err := m.openGenerationRetryDatabase(rctx, s, res, fallback, persisted)
			if err == nil && swap {
				if perr := m.preflightSwap(rctx, s, g); perr != nil {
					m.dropGeneration(g)
					g, err = nil, perr
				}
			}
			if err == nil && accept != nil {
				if e := accept(rctx, g); e != nil {
					m.dropGeneration(g)
					g = nil
					err = e
				}
			}
			publish(raceResult{alt: alt, g: g, err: err})
		}()
	}
	// A cancelled caller (a stopped session) starts no provider requests.
	for running < width && budget.available() && s.canRaceFallback(cands, next, running) && ctx.Err() == nil {
		launch()
	}
	var failed []string
	var lastErr, databaseErr error
	var cooldown error
	var held *generation
	var timer *time.Timer
	var deadline <-chan time.Time
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for running > 0 {
		var r raceResult
		select {
		case r = <-results:
		case <-deadline:
			cancel()
			m.drainRace(s, results, running)
			return held, failed, nil
		case <-ctx.Done():
			cancel()
			m.drainRace(s, results, running)
			if held != nil {
				m.dropGeneration(held)
			}
			return nil, failed, ctx.Err()
		}
		running--
		if r.err == nil {
			if prefer != nil && !prefer(r.g) {
				if held == nil {
					held = r.g
					timer = time.NewTimer(500 * time.Millisecond)
					deadline = timer.C
				} else {
					m.dropGeneration(r.g)
				}
				for running < width && budget.available() && s.canRaceFallback(cands, next, running) && s.compareFallbackQuality(held.res.Release, cands[next]) == 0 && m.attemptAllowed(next) && ctx.Err() == nil {
					launch()
				}
				continue
			}
			cancel() // the rest are no longer needed
			if held != nil {
				m.dropGeneration(held)
			}
			if running > 0 {
				m.drainRace(s, results, running)
			}
			return r.g, failed, nil
		}
		if ctx.Err() != nil {
			cancel()
			m.drainRace(s, results, running)
			if held != nil {
				m.dropGeneration(held)
			}
			return nil, failed, ctx.Err()
		}
		if transientDatabaseOpen(r.err) {
			databaseErr = r.err
		} else {
			failed = append(failed, r.alt.ID)
			lastErr = r.err
			if swap {
				cooldown = earliestActiveCooldown(m.now(), cooldown, r.err)
			}
			if swap && r.fetch && core.SourceRetryAt(r.err).IsZero() {
				m.recordTimelineContext(ctx, s, TimelineEvent{
					Kind:    "candidate",
					Level:   "warn",
					Failing: true,
					Message: "Candidate failed: " + timelineReleaseName(r.alt),
					Detail:  OwnerError(r.err),
				})
			}
			stage := "startup"
			if swap {
				stage = "failover"
			}
			if isNeedsEncodingRejection(r.err) {
				m.log.DebugContext(ctx, "alternate candidate requires video encoding", "stage", stage, "session", s.id, "release", r.alt.Name, "err", r.err)
			} else if core.SourceRetryAt(r.err).IsZero() {
				m.log.WarnContext(ctx, "alternate candidate failed", "stage", stage, "session", s.id, "release", r.alt.Name, "err", r.err)
			}
		}
		for running < width && budget.available() && s.canRaceFallback(cands, next, running) && (held == nil || (s.compareFallbackQuality(held.res.Release, cands[next]) == 0 && m.attemptAllowed(next))) {
			launch()
		}
	}
	cancel()
	if held != nil {
		return held, failed, nil
	}
	if databaseErr != nil {
		return nil, failed, preparingOpen(databaseErr)
	}
	if core.SourceRetryAt(cooldown).After(m.now()) {
		return nil, failed, cooldown
	}
	return nil, failed, lastErr
}

// drainRace waits for the remaining racers, releases any that opened and
// records the ones that failed so later failovers skip them. Racers that
// were only cancelled or rejected solely for needing video encoding are left untried.
func (m *Manager) drainRace(s *session, results chan raceResult, n int) {
	m.mu.Lock()
	track := !m.closed
	if track {
		m.wg.Add(1)
	}
	m.mu.Unlock()
	go func() {
		if track {
			defer m.wg.Done()
		}
		for ; n > 0; n-- {
			r := <-results
			switch {
			case r.err == nil && r.g != nil:
				m.dropGeneration(r.g)
			case r.err != nil && !transientDatabaseOpen(r.err) && !r.interrupted && !isNeedsEncodingRejection(r.err):
				s.mu.Lock()
				if !slices.Contains(s.tried, r.alt.ID) {
					s.tried = append(s.tried, r.alt.ID)
				}
				s.mu.Unlock()
			}
		}
	}()
}

type initialRaceResult struct {
	alt         core.Release
	g           *generation
	burned      bool
	preferOK    bool
	audioReject bool
	err         error
	interrupted bool
	fetch       bool
}

type initialRaceOutcome struct {
	g              *generation
	fallbackGen    *generation
	fallbackBurned bool
	audioFallback  bool
	failed         []string
	staleFailed    []string
	audioRejected  []core.Release
	attempted      int
	lastErr        error
	databaseErr    error
	cooldown       *core.PlaybackCooldownError
	unsettled      bool
	allUncached    bool
	remaining      []core.Release
}

type initialVideoCopyKey struct{}

func initialAlternateOrder(s *session, videoCopy map[string]bool, a, b core.Release) int {
	if videoCopy[a.ID] != videoCopy[b.ID] {
		if videoCopy[a.ID] {
			return -1
		}
		return 1
	}
	return s.compareFallbackQuality(a, b)
}

// raceInitialAlternates opens untried, non-on-demand alternates concurrently
// after the primary candidate fails during initial Play. Keeping failoverRaceWidth
// opens in flight avoids serialising slow indexer fetches and broken archives
// across a large candidate pool, while leaving the happy path (attempt 0)
// untouched. Any alternates ineligible for racing (on-demand add-on links or
// releases needing unknown-audio probe accounting) are returned in remaining
// for the sequential loop.
func (m *Manager) raceInitialAlternates(openCtx context.Context, s *session, profile core.QualityProfile, tried []string, audioRejected []core.Release, alternates []core.Release, fallback func(int64) core.MediaInfo, width, maxBudget int) (out initialRaceOutcome) {
	videoCopy, _ := openCtx.Value(initialVideoCopyKey{}).(map[string]bool)
	canRace := func(cands []core.Release, next, running int) bool {
		return next < len(cands) && (running == 0 || initialAlternateOrder(s, videoCopy, cands[next-1], cands[next]) == 0)
	}
	var cooldown core.EarliestSourceCooldown
	defer func() { out.cooldown = cooldown.Failure() }()
	if m.deps.FetchNZB == nil || len(alternates) == 0 {
		return initialRaceOutcome{remaining: alternates, allUncached: true}
	}
	pref, _ := m.preferredRelease(s)
	if ownerReleaseSwitch(openCtx) {
		pref = ""
	}
	req, _, _ := m.sourceSelectionExclusions(openCtx, core.ResolveRequest{
		Prefer: s.prefer, PreferredOnly: s.exact, Exclude: tried, ExcludeReleases: audioRejected,
	}, s.ident.key, pref)
	exclusions := req.ReleaseExclusions()

	audioSearch := core.PlaybackAudioSearch(openCtx)
	var cands, remaining []core.Release
	var skipped []string
	gate := m.preferenceGate(s, tried)
	cfg := m.config().Resolver
	usenetFirst := strings.EqualFold(strings.TrimSpace(cfg.SourcePreference), "usenet") &&
		(cfg.SourceAlwaysFirst || isAutoVersionSelector(s.prefer))
	for _, alt := range alternates {
		if usenetFirst && alt.Protocol != core.ProtocolUsenet {
			continue
		}
		if alt.ID == "" || !m.ownerPinAllows(s, alt.ID) || gate.blocks(alt.ID) || !m.channelSourceAllowed(openCtx, s, alt) ||
			slices.Contains(s.caps.BroadcastExclude, alt.ID) || exclusions.Match(alt) != core.ReleaseNotExcluded ||
			m.titleReleaseRejected(openCtx, s.ident.key, alt) || !m.releaseMatchesTitle(openCtx, alt, s.title) {
			continue
		}
		if m.releaseNamesakeRejected(openCtx, s, alt) {
			m.markBad(alt.ID, "release names the other title")
			skipped = append(skipped, alt.ID)
			continue
		}
		if alt.OpensOnDemand() || (audioSearch != nil && alt.Protocol == core.ProtocolTorrent) {
			remaining = append(remaining, alt)
			continue
		}
		if !m.ownerChoiceCovers(s, alt.ID) {
			if _, unverified := candidateNeedsAudioVerification(profile, s.title, alt); unverified {
				remaining = append(remaining, alt)
				continue
			}
		}
		if len(remaining) > 0 && initialAlternateOrder(s, videoCopy, remaining[0], alt) < 0 &&
			(videoCopy[remaining[0].ID] != videoCopy[alt.ID] || len(verifiedAlternate(openCtx, alt)) == 0) ||
			maxBudget > 0 && len(cands) >= maxBudget {
			remaining = append(remaining, alt)
			continue
		}
		cands = append(cands, alt)
	}
	// A verified candidate can open immediately. Keep cold candidates
	// available if the verified ones fail, without starting a provider grab.
	readyCount := 0
	for _, alt := range cands {
		if videoCopy[alt.ID] == videoCopy[cands[0].ID] && len(verifiedAlternate(openCtx, alt)) > 0 {
			readyCount++
		}
	}
	if readyCount > 0 {
		ready := make([]core.Release, 0, readyCount)
		for _, alt := range cands {
			if videoCopy[alt.ID] == videoCopy[cands[0].ID] && len(verifiedAlternate(openCtx, alt)) > 0 {
				ready = append(ready, alt)
			} else {
				remaining = append(remaining, alt)
			}
		}
		cands = ready
	}
	if len(cands) < min(2, width) && readyCount == 0 {
		return initialRaceOutcome{failed: skipped, remaining: alternates, allUncached: true}
	}
	rctx, cancel := context.WithCancel(core.WithIndexerPurpose(openCtx, core.IndexerPurposePlayback))
	results := make(chan initialRaceResult, len(cands))
	altSel, altFallback, allowScreenEncodeLimit := s.alternateMeta()
	hasNext := len(cands)+len(remaining) > 1
	rememberStartup := !s.exact && isAutoVersionSelector(s.prefer)
	next, running := 0, 0
	launch := func() {
		alt := cands[next]
		next++
		running++
		go func() {
			publish := func(result initialRaceResult) {
				result.interrupted = rctx.Err() != nil
				results <- result
			}
			if n := core.PlayDownloads(rctx); n != nil && alt.Protocol == core.ProtocolUsenet && len(verifiedAlternate(rctx, alt)) == 0 {
				n.Add(1)
			}
			fetchCtx, cancelFetch := coldAlternateFetchContext(rctx, s, alt, hasNext)
			nzb, err := m.fetchAlternate(fetchCtx, alt, m.deps.FetchNZB)
			cancelFetch()
			if err != nil {
				publish(initialRaceResult{alt: alt, err: err, fetch: true})
				return
			}
			res := &core.Resolution{VersionSelector: altSel, QualityFallback: altFallback, AllowScreenEncodeLimit: allowScreenEncodeLimit, Title: s.ident.key, Release: alt, NZB: nzb, HealthVerified: len(verifiedAlternate(rctx, alt)) > 0, ResolvedAt: m.now()}
			if len(res.NZB) > 0 {
				res.Release.SourceHash = fmt.Sprintf("%x", sha256.Sum256(res.NZB))
			}
			if m.titleReleaseRejected(rctx, s.ident.key, res.Release) || excludedResolution(exclusions, res) {
				publish(initialRaceResult{alt: res.Release, err: core.ErrReleaseRejected})
				return
			}
			cached := m.persistedProbe(rctx, s.ident.userID, s.ident.key, res.Release.ID, res.NZB)
			g, err := m.openInitialGeneration(rctx, s, res, fallback, cached)
			if err != nil {
				if rememberStartup && !m.ownerChoiceCovers(s, res.Release.ID) && m.ctx.Err() == nil {
					if openCtx.Err() == nil && rctx.Err() == nil && shouldRememberTransientOpenFailure(err, false) {
						m.noteTransientAttemptFailure(s.ident.key, s.title, res, err)
					} else if playbackAttemptTimedOut(openCtx) && !startupArriving(openCtx) {
						// The attempt deadline firing on this candidate is
						// the remembering event, however long the open ran.
						m.noteTransientAttemptFailure(s.ident.key, s.title, res, openCtx.Err())
					}
				}
				publish(initialRaceResult{alt: res.Release, err: err})
				return
			}
			if m.videoOff(s.caps) {
				if refusal := m.sourceCopyRejection(rctx, g.infoSnapshot(), g.res, s.caps); refusal != nil {
					reason := refusal.Error()
					m.log.InfoContext(openCtx, "trying next candidate", "session", s.id, "release", res.Release.Name, "reason", reason)
					m.recordTimelineContext(openCtx, s, TimelineEvent{
						Kind:    "candidate",
						Level:   "info",
						Message: "Skipped candidate " + timelineReleaseName(res.Release),
						Detail:  reason,
					})
					m.dropGeneration(g)
					publish(initialRaceResult{alt: res.Release, err: refusal})
					return
				}
			}
			burned := m.knownHardSubbed(rctx, g)
			if burned && m.hardSubtitleBlocked(rctx, res.Release) {
				m.dropGeneration(g)
				publish(initialRaceResult{alt: res.Release, err: core.ErrReleaseRejected})
				return
			}
			info := g.infoSnapshot()
			if reqReason := probedRequiredAudioRejection(profile, s.title, res.Release, info, false); reqReason != "" {
				m.noteSelectionProbe(s.ident.key, res, info)
				m.log.Info("trying next candidate", "release", res.Release.Name, "reason", reqReason)
				m.dropGeneration(g)
				publish(initialRaceResult{alt: res.Release, audioReject: true, err: errors.New(reqReason)})
				return
			}
			audioOK := s.offer.Release.ID != "" || m.probedAudioAcceptable(s, profile, info)
			if !audioOK {
				m.noteSelectionProbe(s.ident.key, res, info)
			}
			preferOK := !burned && audioOK
			publish(initialRaceResult{alt: res.Release, g: g, burned: burned, preferOK: preferOK, audioReject: !audioOK})
		}()
	}
	for running < width && canRace(cands, next, running) && openCtx.Err() == nil {
		launch()
	}
	out = initialRaceOutcome{
		failed:      skipped,
		allUncached: true,
		remaining:   remaining,
	}
	var (
		held       *generation
		heldBurned bool
		timer      *time.Timer
		deadline   <-chan time.Time
	)
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for running > 0 {
		var r initialRaceResult
		select {
		case r = <-results:
		case <-deadline:
			cancel()
			m.drainInitialRace(s, results, running)
			out.fallbackGen = held
			out.fallbackBurned = heldBurned
			if next < len(cands) {
				out.remaining = append(slices.Clone(cands[next:]), out.remaining...)
			}
			return out
		case <-openCtx.Done():
			cancel()
			m.drainInitialRace(s, results, running)
			out.fallbackGen = held
			out.fallbackBurned = heldBurned
			out.lastErr = openCtx.Err()
			return out
		}
		running--
		if r.err == nil {
			if !r.preferOK {
				reason := "probed release lacks viewer audio language"
				if r.burned {
					reason = "burned-in subtitles detected"
				}
				m.log.InfoContext(openCtx, "trying next candidate", "session", s.id, "release", r.alt.Name, "reason", reason)
				m.recordTimelineContext(openCtx, s, TimelineEvent{
					Kind:    "candidate",
					Level:   "info",
					Message: "Skipped candidate " + timelineReleaseName(r.alt),
					Detail:  reason,
				})
				out.allUncached = false
				out.failed = append(out.failed, r.alt.ID)
				if r.audioReject {
					out.audioRejected = append(out.audioRejected, r.alt)
				}
				out.attempted++
				if r.audioReject && audioSearch != nil {
					cancel()
					m.drainInitialRace(s, results, running)
					if held != nil {
						m.dropGeneration(held)
					}
					out.fallbackGen, out.fallbackBurned, out.audioFallback = r.g, r.burned, true
					// The untried and cancelled candidates are eligible
					// for the bounded, sequential language search.
					out.remaining = append(slices.Clone(cands), out.remaining...)
					return out
				}
				if held == nil || (heldBurned && !r.burned) {
					if held != nil {
						m.dropGeneration(held)
					}
					held = r.g
					heldBurned = r.burned
					if timer == nil {
						timer = time.NewTimer(500 * time.Millisecond)
						deadline = timer.C
					}
				} else {
					m.dropGeneration(r.g)
				}
				for running < width && canRace(cands, next, running) && openCtx.Err() == nil {
					launch()
				}
				continue
			}
			cancel()
			if held != nil {
				m.dropGeneration(held)
			}
			if running > 0 {
				m.drainInitialRace(s, results, running)
			}
			out.g = r.g
			return out
		}
		if openCtx.Err() != nil {
			cancel()
			m.drainInitialRace(s, results, running)
			out.fallbackGen = held
			out.fallbackBurned = heldBurned
			out.lastErr = openCtx.Err()
			return out
		}
		if transientDatabaseOpen(r.err) {
			out.databaseErr = r.err
			for running < width && canRace(cands, next, running) && openCtx.Err() == nil {
				launch()
			}
			continue
		}
		out.failed = append(out.failed, r.alt.ID)
		if r.audioReject {
			out.audioRejected = append(out.audioRejected, r.alt)
		} else if !isPlaybackFileFailure(r.err) && !errors.Is(r.err, errChannelSourceLimit) && !errors.Is(r.err, core.ErrReleaseIdentity) && !errors.Is(r.err, core.ErrVersionUnavailable) && !errors.Is(r.err, core.ErrDebridThrottled) {
			out.staleFailed = append(out.staleFailed, r.alt.ID)
		}
		if !errors.Is(r.err, core.ErrWrongContent) {
			out.attempted++
		}
		out.lastErr = r.err
		cooldown.Add(r.err)
		out.unsettled = out.unsettled || !settledCooldownCandidate(r.err)
		out.allUncached = out.allUncached && errors.Is(r.err, core.ErrNotCached)
		if !core.SourceRetryAt(r.err).IsZero() {
			// The account transition already records this refusal.
		} else if r.fetch {
			m.log.WarnContext(openCtx, "alternate nzb fetch failed", "session", s.id, "release", r.alt.Name, "err", r.err)
			m.recordTimelineContext(openCtx, s, TimelineEvent{
				Kind:    "candidate",
				Level:   "warn",
				Failing: true,
				Message: "Candidate failed: " + timelineReleaseName(r.alt),
				Detail:  OwnerError(r.err),
			})
		} else {
			m.log.WarnContext(openCtx, "release failed to open", "session", s.id, "release", r.alt.Name, "err", r.err)
		}
		for running < width && canRace(cands, next, running) && openCtx.Err() == nil {
			launch()
		}
	}
	cancel()
	out.fallbackGen = held
	out.fallbackBurned = heldBurned
	return out
}

func (m *Manager) drainInitialRace(s *session, results chan initialRaceResult, n int) {
	m.mu.Lock()
	track := !m.closed
	if track {
		m.wg.Add(1)
	}
	m.mu.Unlock()
	go func() {
		if track {
			defer m.wg.Done()
		}
		for ; n > 0; n-- {
			r := <-results
			switch {
			case r.err == nil && r.g != nil:
				m.dropGeneration(r.g)
			case r.err != nil && !transientDatabaseOpen(r.err) && !r.interrupted && !errors.Is(r.err, errRuntimeMismatchDeferred):
				s.mu.Lock()
				if !slices.Contains(s.tried, r.alt.ID) {
					s.tried = append(s.tried, r.alt.ID)
				}
				s.mu.Unlock()
			}
		}
	}()
}
