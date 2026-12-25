package resolver

import (
	"context"
	"errors"
	"maps"
	"net"
	"os"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/sockerr"
	"github.com/braedonsaunders/ether/internal/vault"
)

// unverifiedReason marks a winner committed to after every health check
// timed out: nothing contradicted it, but nothing confirmed it either.
const unverifiedReason = "played unverified after health checks timed out"

// minForegroundHealthCheck is the minimum source health-check window granted
// to a candidate on an interactive play even when indexer discovery already
// consumed playStartDeadline.
const minForegroundHealthCheck = 3 * time.Second

// unverifiedPool collects, for one Resolve call, the candidates whose NZB
// was fetched but whose health check timed out. A congested provider can
// time out every check while it is still serving articles; when nothing
// verifies, the best-ranked of these is played rather than nothing, and
// mid-stream failover covers the rest. An unreachable provider is not
// congestion: those checks never qualify, so an outage still fails fast.
type unverifiedPool struct {
	mu           sync.Mutex
	nzbs         map[string][]byte // release id -> fetched NZB
	verified     map[string][]byte // checked payloads available for immediate opening
	obfuscated   map[string]bool   // Play checks that needed multi-file identification
	unsafeLayout map[string]bool   // layout rejected or still unidentified
	previous     map[string][]byte // prior capped passes, read-only
	final        bool
	warm         recentWarmPick // consumed by this Resolve only
	playDeadline time.Time      // zero for speculative/background resolves
}

type autoPlayChecksKey struct{}

type autoPlayChecks struct {
	slots  chan struct{}
	mu     sync.Mutex
	staged []*core.StagedHealth
	closed bool
}

func (c *autoPlayChecks) noteStaged(stage *core.StagedHealth) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		stage.Cancel()
		return
	}
	if !slices.Contains(c.staged, stage) {
		c.staged = append(c.staged, stage)
	}
}

func (c *autoPlayChecks) cancelLosingStages(winner *core.StagedHealth) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	for _, stage := range c.staged {
		if stage != winner {
			stage.Cancel()
		}
	}
	c.staged = nil
}

type unverifiedPoolKey struct{}
type manualHealthFallbackKey struct{}

// explicitHealthMode classifies how an explicit or preferred candidate handles
// health validation so optimistic starts, synchronous checks, and inconclusive
// fallbacks come from one decision point.
type explicitHealthMode int

const (
	explicitHealthSync explicitHealthMode = iota
	explicitHealthOptimistic
	explicitHealthInconclusiveFallback
)

func manualHealthFallback(ctx context.Context) bool {
	return ctx.Value(manualHealthFallbackKey{}) != nil
}

// A concrete Play no longer needs a verdict to choose between releases.
// Owner pins and known failures keep their existing stricter retry rules.
func (s *Service) deferFixedUsenetHealth(ctx context.Context, req core.ResolveRequest, pin *Pin, rel core.Release) bool {
	return s.health != nil && pin == nil && req.PreferredOnly && !core.AutomaticVersion(ctx) && core.ExplicitPlay(ctx) &&
		!core.DiscNavigation(ctx) && req.Client.BroadcastBitrateKbps == 0 && s.canStartUsenetBeforeFullHealth(ctx, rel)
}

func (s *Service) canStartUsenetBeforeFullHealth(ctx context.Context, rel core.Release) bool {
	return !channelAvailabilityCheck(ctx) && playbackSearch(ctx) &&
		core.PlaybackAudioSearch(ctx) == nil && protocolOf(rel) == core.ProtocolUsenet &&
		vault.KeyOf(rel) == "" && !rel.OpensOnDemand() && !rel.GrantedLocalFile() &&
		!s.isBadRelease(rel) && !s.recentlyFailedRelease(rel) && !s.usenetVerdictRejected(rel, nil)
}

func (s *Service) usenetVerdictRejected(rel core.Release, payload []byte) bool {
	if s.usenetVerdicts == nil || protocolOf(rel) != core.ProtocolUsenet {
		return false
	}
	if len(payload) == 0 {
		urlKey := s.usenetVerdictURLKey(rel)
		if urlKey == "" {
			return false
		}
		verdict, ok := s.usenetVerdicts.Lookup(s.now(), urlKey, "", "")
		return ok && !verdict.Available
	}
	urlKey, nzbHash, contentID := s.usenetVerdictKeys(rel, payload)
	verdict, ok := s.usenetVerdicts.Lookup(s.now(), urlKey, nzbHash, contentID)
	return ok && !verdict.Available
}

// explicitPickHealthMode chooses one validation strategy for a preferred or
// explicitly picked candidate:
//   - Owner pins stay synchronous; strict pins keep inconclusive timeout fallback.
//   - Foreground Usenet picks with OptimisticStart skip the blocking health
//     check and verify asynchronously in the background.
//   - Other manual picks (OptimisticStart off, debrid, vault/local, etc.) stay
//     synchronous and may still play if the health check is only inconclusive.
//   - Speculative, background, channel, audio-search, and non-strict picks stay
//     synchronous with no unverified fallback.
func (s *Service) explicitPickHealthMode(ctx context.Context, rcfg config.Resolver, pin *Pin, rel core.Release) explicitHealthMode {
	if pin != nil {
		if !pin.Fallback {
			return explicitHealthInconclusiveFallback
		}
		return explicitHealthSync
	}
	if rcfg.OptimisticStart && s.canStartUsenetBeforeFullHealth(ctx, rel) {
		return explicitHealthOptimistic
	}
	if manualHealthFallback(ctx) {
		return explicitHealthInconclusiveFallback
	}
	return explicitHealthSync
}

func withUnverifiedPool(ctx context.Context) (context.Context, *unverifiedPool) {
	ctx = core.WithUsenetConnectWait(ctx)
	previous, final := core.ValidationPass(ctx)
	p := &unverifiedPool{nzbs: map[string][]byte{}, final: final}
	if previous != nil {
		p.previous = previous.NZBs
	}
	if !core.IsSpeculative(ctx) && !core.IsBackgroundCheck(ctx) {
		p.playDeadline = time.Now().Add(playStartDeadline)
		if !core.IsDebridActiveRecovery(ctx) {
			ctx = core.WithDebridPlaybackDeadline(ctx, p.playDeadline)
		}
	}
	return context.WithValue(ctx, unverifiedPoolKey{}, p), p
}

// rememberVerifiedAlternate keeps a small request-local reserve. No additional
// check is launched to fill it, and on-demand opens keep their usual lifecycle.
func rememberVerifiedAlternate(ctx context.Context, v validation) {
	p, _ := ctx.Value(unverifiedPoolKey{}).(*unverifiedPool)
	if p == nil || !v.healthy || v.err != nil || !v.healthChecked || v.stagedHealth != nil || len(v.nzb) == 0 ||
		v.rel.ID == "" || v.rel.OpensOnDemand() {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.verified) < 4 {
		if p.verified == nil {
			p.verified = make(map[string][]byte)
		}
		p.verified[v.rel.ID] = v.nzb
	}
}

func (p *unverifiedPool) verifiedAlternates(alternates []core.Release) map[string][]byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	var payloads map[string][]byte
	for _, alt := range alternates {
		if data := p.verified[alt.ID]; len(data) > 0 {
			if payloads == nil {
				payloads = make(map[string][]byte)
			}
			payloads[alt.ID] = data
		}
	}
	return payloads
}

// continuation snapshots the timeout evidence after the pass's checks have
// been joined. A later decisive check supersedes a timeout from an earlier pass.
func (p *unverifiedPool) continuation(err error, tr *Trace) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.previous)+len(p.nzbs) == 0 {
		return err
	}
	nzbs := make(map[string][]byte, len(p.previous)+len(p.nzbs))
	maps.Copy(nzbs, p.previous)
	for _, c := range tr.Candidates {
		if supersedesTimeout(c) {
			delete(nzbs, c.ReleaseID)
		}
	}
	maps.Copy(nzbs, p.nzbs)
	for id := range p.unsafeLayout {
		delete(nzbs, id)
	}
	if len(nzbs) == 0 {
		return err
	}
	return &core.ValidationContinuation{Cause: err, NZBs: nzbs}
}

func supersedesTimeout(c CandidateTrace) bool {
	return c.Attempted && c.Rejected && !errors.Is(c.err, errHealthBudget) && !(c.HealthChecked && checkTimedOut(c.err))
}

// withForegroundHealthDeadline caps an interactive source health check to
// the play-start target (with a minForegroundHealthCheck floor so a healthy
// candidate still gets a fair chance to verify after slow discovery).
// NNTP connection-setup handshakes are excluded from the check budget.
// Never extends an earlier parent deadline.
func withForegroundHealthDeadline(ctx context.Context) (context.Context, context.CancelFunc) {
	return withHealthDeadline(ctx, minForegroundHealthCheck, false)
}

func withHealthDeadline(ctx context.Context, minimum time.Duration, local bool) (context.Context, context.CancelFunc) {
	p, _ := ctx.Value(unverifiedPoolKey{}).(*unverifiedPool)
	if p == nil || p.playDeadline.IsZero() {
		return ctx, func() {}
	}
	waited, _ := core.UsenetConnectWaitTime(ctx)
	cutoff := p.playDeadline.Add(waited)
	if floor := time.Now().Add(minimum); cutoff.Before(floor) {
		cutoff = floor
	}
	if ordinary, ok := ctx.Value(rankedCandidateDeadlineKey{}).(time.Time); ok {
		ordinaryEnd := ordinary
		if base, ok := ctx.Value(rankedCandidateConnectWaitKey{}).(time.Duration); ok && waited > base {
			ordinaryEnd = ordinaryEnd.Add(waited - base)
		}
		if ordinaryEnd.Before(cutoff) {
			cutoff = ordinaryEnd
		}
	}
	if parent, ok := ctx.Deadline(); ok && !parent.After(cutoff) {
		return ctx, func() {}
	}
	if local {
		return core.WithLocalStartupTimeout(ctx, time.Until(cutoff), nil)
	}
	return core.WithUsenetHealthDeadline(ctx, cutoff)
}

// Opaque archives can spend the entire ordinary check identifying volumes.
// Allow one absolute window for the Play, including discovery and checks of
// backup copies, within the normal validation budget. A ready copy does not
// wait for its end (graceHedge, playStartHedge).
const obfuscatedPlayBudget = 14 * time.Second

func obfuscatedPlayDeadline(ctx context.Context, rel core.Release) time.Time {
	p, _ := ctx.Value(unverifiedPoolKey{}).(*unverifiedPool)
	if p == nil || p.playDeadline.IsZero() || ctx.Value(autoPlayChecksKey{}) == nil ||
		core.SpeculativeIndexerWork(ctx) || channelAvailabilityCheck(ctx) ||
		core.PlaybackAudioSearch(ctx) != nil || core.IsOwnerPinnedRelease(ctx, rel.ID) ||
		protocolOf(rel) != core.ProtocolUsenet || vault.KeyOf(rel) != "" ||
		rel.OpensOnDemand() || rel.GrantedLocalFile() {
		return time.Time{}
	}
	waited, _ := core.UsenetConnectWaitTime(ctx)
	return p.playDeadline.Add(waited + obfuscatedPlayBudget - playStartDeadline)
}

func noteObfuscatedPlayCheck(ctx context.Context, id string) {
	p := ctx.Value(unverifiedPoolKey{}).(*unverifiedPool)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.obfuscated == nil {
		p.obfuscated = make(map[string]bool)
	}
	p.obfuscated[id] = true
}

// identifying reports whether the check of release id needed the longer window.
func (p *unverifiedPool) identifying(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.obfuscated[id]
}

func pastPlayDeadline(ctx context.Context) bool {
	p, _ := ctx.Value(unverifiedPoolKey{}).(*unverifiedPool)
	if p == nil || p.playDeadline.IsZero() {
		return false
	}
	waited, active := core.UsenetConnectWaitTime(ctx)
	if active {
		return false
	}
	return !time.Now().Before(p.playDeadline.Add(waited))
}

func hasUnverified(ctx context.Context) bool {
	p, _ := ctx.Value(unverifiedPoolKey{}).(*unverifiedPool)
	if p == nil {
		return false
	}
	p.mu.Lock()
	n := len(p.nzbs)
	p.mu.Unlock()
	return n > 0
}

// pastPlayDeadlineWithUnverified reports that the interactive cold-start
// budget has elapsed and at least one fetched NZB timed out inconclusively,
// so launching further validation waves would push cold start toward the
// 25 s validationBudget instead of handing off to lastResort.
func pastPlayDeadlineWithUnverified(ctx context.Context) bool {
	return pastPlayDeadline(ctx) && hasUnverified(ctx)
}

// noteValidation keeps a timed-out candidate's NZB for the last resort.
// It is a no-op outside a Resolve call and for every other outcome.
func noteValidation(ctx context.Context, rel core.Release, v validation) {
	p, _ := ctx.Value(unverifiedPoolKey{}).(*unverifiedPool)
	if p == nil {
		return
	}
	unsafe := errors.Is(v.err, core.ErrSourceLayoutUnknown) || errors.Is(v.err, core.ErrReleaseRejected)
	if !unsafe && !inconclusiveCheck(ctx, v) {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if unsafe {
		if p.unsafeLayout == nil {
			p.unsafeLayout = make(map[string]bool)
		}
		p.unsafeLayout[rel.ID] = true
		delete(p.nzbs, rel.ID)
	} else if !p.unsafeLayout[rel.ID] {
		p.nzbs[rel.ID] = v.nzb
	}
}

// drainValidations notes the results of checks still running when a
// validation pass ended early (its budget ran out). Call after joining the
// workers, so every result they will send is already buffered.
func drainValidations(ctx context.Context, cands []candidate, results <-chan validation) {
	for {
		select {
		case v := <-results:
			noteDroppedValidation(ctx, cands, v)
		default:
			return
		}
	}
}

func noteDroppedValidation(ctx context.Context, cands []candidate, v validation) {
	for _, fv := range v.fallbacks {
		noteValidation(ctx, fv.rel, fv.val)
	}
	if v.promoted == nil {
		rel := cands[v.index].rel
		if v.rel.ID != "" {
			rel = v.rel
		}
		noteValidation(ctx, rel, v)
	}
}

// inconclusiveCheck requires a fetched payload and an interrupted health check.
// For a manual debrid pick, a canceled probe also leaves the payload usable.
func inconclusiveCheck(ctx context.Context, v validation) bool {
	if len(v.nzb) == 0 || !v.healthChecked {
		return false
	}
	return checkInterrupted(v.err, manualHealthFallback(ctx) && debrid.IsPayload(v.nzb))
}

// checkTimedOut reports a timeout-class check failure: the check's or the
// validation budget's deadline, or an i/o deadline such as a provider's
// idle-read (stall) timeout. Those happen while a provider is slow but
// answering. It is false for anything saying the providers cannot serve
// at all, even when it also carries a timeout: none usable, every one in
// breaker backoff or locked out (core.ErrSourceUnavailable), and failed
// dials, refused connections or DNS errors.
func checkTimedOut(err error) bool {
	return checkInterrupted(err, false)
}

func checkInterrupted(err error, allowCancel bool) bool {
	if err == nil || errors.Is(err, core.ErrSourceLayoutUnknown) || permanentFailure(err) || errors.Is(err, core.ErrNotCached) || errors.Is(err, core.ErrSourceUnavailable) || sockerr.IsConnRefused(err) {
		return false
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return false
	}
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) ||
		(allowCancel && errors.Is(err, context.Canceled)) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func preferCheckedTimeoutFallback(ctx context.Context, tr *Trace) bool {
	return !manualHealthFallback(ctx) && playbackSearch(ctx) && (core.ExplicitPlay(ctx) || tr.Failover) &&
		!core.IsBackgroundCheck(ctx) && !core.IsSpeculative(ctx) && !core.SpeculativeIndexerWork(ctx)
}

// verifiedBeforeFallback reuses checks already owned by this resolve. Give
// pending checks one shared grace window, without launching another check.
func (s *Service) verifiedBeforeFallback(ctx context.Context, p *unverifiedPool, key core.RatingKey, ranked []candidate, tr *Trace) *core.Resolution {
	wait, cancel := context.WithTimeout(ctx, readySourceBudget)
	defer cancel()
	for ctx.Err() == nil {
		pending := []reflect.SelectCase{{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(wait.Done())}}
		p.mu.Lock()
		verified := maps.Clone(p.verified)
		unsafe := maps.Clone(p.unsafeLayout)
		p.mu.Unlock()
		for i, c := range ranked {
			ct := &tr.Candidates[c.trace]
			if unsafe[c.rel.ID] || core.IsOwnerPinnedRelease(ctx, c.rel.ID) || c.rel.OpensOnDemand() ||
				supersedesTimeout(*ct) || s.recentlyFailedRelease(c.rel) || s.isBadRelease(c.rel) {
				continue
			}
			payload := verified[c.rel.ID]
			if c.prepared != nil && len(payload) == 0 {
				select {
				case <-c.prepared.done:
					v := c.prepared.result
					if v.healthy && v.err == nil && v.healthChecked && v.stagedHealth == nil && v.rel.ID == c.rel.ID {
						payload = v.nzb
					} else if (v.healthChecked && v.err == nil && !v.healthy) || permanentFailure(v.err) {
						// This check settled a timeout with a confirmed failure.
						ct.Attempted, ct.HealthChecked, ct.Rejected, ct.err = true, v.healthChecked, true, v.err
						ct.Reason = "health: unhealthy"
						if v.err != nil {
							ct.Reason = candidateErrorReason(v.err)
						}
						p.mu.Lock()
						delete(p.nzbs, c.rel.ID)
						p.mu.Unlock()
					} else {
						noteValidation(ctx, c.rel, v)
					}
				default:
					pending = append(pending, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(c.prepared.done)})
				}
			}
			if len(payload) == 0 || s.usenetVerdictRejected(c.rel, payload) || s.checkReleaseChoice(ctx, c.rel, payload) != nil {
				continue
			}
			ct.Attempted, ct.HealthChecked, ct.Healthy, ct.reusedVerified = true, true, true, true
			ct.Rejected, ct.err, ct.Reason, ct.stagedHealth = false, nil, "", nil
			tr.Err = ""
			return s.acceptResolution(ctx, key, ranked, i, payload, tr)
		}
		if len(pending) == 1 || wait.Err() != nil {
			break
		}
		reflect.Select(pending)
	}
	return nil
}

// lastResort commits to the best-ranked candidate whose checks were only
// inconclusive, when no candidate verified. ranked is every candidate this
// call considered, best first (a viewer's or owner's preferred release
// leads). The winner is not recorded as verified or as available; the
// other candidates without a confirmed failure stay as failover alternates.
// Background checks (availability validation) never take it: for them an
// unverified release is no answer.
func (s *Service) lastResort(ctx context.Context, p *unverifiedPool, key core.RatingKey, ranked []candidate, tr *Trace) *core.Resolution {
	if p == nil || ctx.Err() != nil || core.IsBackgroundCheck(ctx) {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	explicitPick := manualHealthFallback(ctx)
	nzbFor := func(c candidate) []byte {
		if p.unsafeLayout[c.rel.ID] || supersedesTimeout(tr.Candidates[c.trace]) {
			return nil
		}
		if nzb := p.nzbs[c.rel.ID]; len(nzb) > 0 {
			return nzb
		}
		if explicitPick {
			return nil // a manual pick requires evidence from this attempt
		}
		ct := tr.Candidates[c.trace]
		if !ct.Rejected || (ct.HealthChecked && checkTimedOut(ct.err)) {
			if p.final && len(p.previous[c.rel.ID]) > 0 {
				return p.previous[c.rel.ID]
			}
			if p.warm.matches(c.rel) && s.now().Before(p.warm.expires) &&
				!s.recentlyFailedRelease(p.warm.release) && !s.isBadRelease(p.warm.release) {
				return p.warm.nzb
			}
		}
		return nil
	}
	var expanded []candidate
	for _, c := range ranked {
		base := c
		base.fallbacks = nil
		expanded = append(expanded, base)
		for _, fb := range c.fallbacks {
			fb.fallbacks = nil
			expanded = append(expanded, fb)
		}
	}
	if preferCheckedTimeoutFallback(ctx, tr) && slices.ContainsFunc(expanded, func(c candidate) bool {
		return !core.IsOwnerPinnedRelease(ctx, c.rel.ID) && len(nzbFor(c)) > 0
	}) {
		p.mu.Unlock()
		res := s.verifiedBeforeFallback(ctx, p, key, expanded, tr)
		p.mu.Lock()
		if res != nil || ctx.Err() != nil {
			return res
		}
	}
	for _, c := range expanded {
		nzb := nzbFor(c)
		// Another Resolve may have confirmed this release dead meanwhile.
		if len(nzb) == 0 || s.recentlyFailedRelease(c.rel) || s.isBadRelease(c.rel) {
			continue
		}
		if s.checkReleaseChoice(ctx, c.rel, nzb) != nil {
			continue
		}
		var keep []candidate
		for _, o := range expanded {
			if len(nzbFor(o)) == 0 && !slices.ContainsFunc(ranked, func(k candidate) bool { return k.rel.ID == o.rel.ID }) {
				continue
			}
			if !slices.ContainsFunc(keep, func(k candidate) bool { return k.rel.ID == o.rel.ID }) {
				keep = append(keep, o)
			}
		}
		winner := slices.IndexFunc(keep, func(k candidate) bool { return k.rel.ID == c.rel.ID })
		ct := &tr.Candidates[c.trace]
		ct.Reason = unverifiedReason + ": " + ct.Reason
		tr.Winner = c.rel.ID
		tr.Unverified = true
		tr.Err = ""
		s.log.Info("resolver: playing unverified release after health checks timed out", "title", key, "release_ref", logredact.Fingerprint(c.rel.ID))
		// Inconclusive candidates stay usable alternates; confirmed
		// failures and fetches that produced no NZB do not.
		res := s.resolutionSkipping(key, keep, winner, nzb, tr.preferredRelease == c.rel.ID, func(o candidate) bool {
			return tr.Candidates[o.trace].Rejected && len(nzbFor(o)) == 0
		})
		res.ValidationFallback = p.final
		// Only a timeout on this attempt's payload can defer the next full
		// check. Old payloads and owner pins still use normal admission.
		res.DeferredPlaybackHealth = len(p.nzbs[c.rel.ID]) > 0 &&
			core.ExplicitPlay(ctx) && playbackSearch(ctx) && !core.DiscNavigation(ctx) &&
			!core.IsOwnerPinnedRelease(ctx, c.rel.ID) && protocolOf(c.rel) == core.ProtocolUsenet &&
			!debrid.IsPayload(nzb) && !c.rel.GrantedLocalFile() && !c.rel.OpensOnDemand()
		res.UnverifiedPlaybackFallback = res.DeferredPlaybackHealth
		if c.fallback || c.belowScore {
			res.QualityFallback = qualityFallbackReason(c.rel, tr)
			tr.Downgrade = res.QualityFallback
		}
		return res
	}
	return nil
}

// concat joins candidate lists into a new slice, preserving their order.
func concat(lists ...[]candidate) []candidate {
	var out []candidate
	for _, l := range lists {
		out = append(out, l...)
	}
	return out
}
