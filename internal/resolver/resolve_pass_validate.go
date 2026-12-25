package resolver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/releasehealth"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// prepareCandidates puts sources that are ready first and starts opening
// the leaders.
func (pass *resolvePass) prepareCandidates() passAnswer {
	s := pass.s
	if !pass.req.PreferredOnly && len(pass.candidates) > 1 {
		var readyFirst, uncachedTail []candidate
		for _, c := range pass.candidates {
			if (pass.pinID == "" || c.rel.ID != pass.pinID) && !preparedMatchesRelease(pass.prepared, c.rel) && s.recentlyUncachedTorrent(c.rel) {
				uncachedTail = append(uncachedTail, c)
			} else {
				readyFirst = append(readyFirst, c)
			}
		}
		if len(readyFirst) > 0 && len(uncachedTail) > 0 {
			pass.candidates = append(readyFirst, uncachedTail...)
		}
	}

	// A viewer's Auto Play lets an already healthy equivalent source win
	// without a fresh grace on top of the time discovery already spent.
	if playbackSearch(pass.ctx) && core.IsAutoVersionSelector(pass.req.Prefer) && !pass.req.PreferredOnly &&
		pass.pin == nil && pass.titleChoice == nil && pass.showChoice == nil {
		pass.ctx = withEquivalentGrace(pass.ctx, pass.early.firstArrival())
	}
	if core.IsAutoVersionSelector(pass.req.Prefer) {
		rankAutoVideoCopy(pass.candidates)
	}
	keepAudioFallbacksLast(pass.candidates)
	favorSourceSize(pass.candidates)
	prepareStart := time.Now()
	if choose := core.PlexTapCandidateFrom(pass.ctx).Choose; choose != nil && len(pass.candidates) > 0 {
		choose(pass.candidates[0].rel)
	}
	pass.candidates = s.prepareSources(pass.ctx, pass.candidates, pass.req.Title, &pass.trace, &pass.checks)
	if core.IsAutoVersionSelector(pass.req.Prefer) {
		rankAutoVideoCopy(pass.candidates)
	}
	keepAudioFallbacksLast(pass.candidates)
	favorSourceSize(pass.candidates)
	if pass.shareWarmPick && !pass.warming && playbackSearch(pass.ctx) && pass.titleChoice == nil && pass.pin == nil && pass.showChoice == nil &&
		!pass.forgotten && !pass.retryLibrary && !channelAvailabilityCheck(pass.ctx) && !pass.config.OptimisticStart {
		if res := s.reuseWarmPick(pass.ctx, pass.warmKey, pass.candidates, pass.inconclusive, &pass.trace, pass.profileIdentity); res != nil {
			pass.trace.SourcePreparationDuration = time.Since(prepareStart)
			return answered(res, nil)
		}
	}
	pass.candidates = groupRepostCandidates(pass.candidates, pass.pinID, pass.req.Prefer)
	pass.trace.ranked = pass.candidates // read by the history worker, not copied here
	pass.trace.SourcePreparationDuration = time.Since(prepareStart)
	return nextStage
}

// tryOptimisticStart plays the leader once its file is fetched, leaving its
// health check to run behind playback.
func (pass *resolvePass) tryOptimisticStart() passAnswer {
	s := pass.s
	if pass.config.OptimisticStart && !pass.preferTried && !pass.candidates[0].fetchedBesideSaved() && vault.KeyOf(pass.candidates[0].rel) == "" &&
		!s.stagedHealthFor(pass.ctx, pass.candidates[0].rel, core.IsOwnerPinnedRelease(pass.ctx, pass.candidates[0].rel.ID)) {
		if pass.candidates[0].rel.OpensOnDemand() && !core.OnDemandAllowedAt(pass.ctx, pass.candidates[0].rel, 0) {
			// Nothing ranked below the add-on stream may stand in for it.
			pass.trace.Err = errOnDemandForeground.Error()
			return answered(nil, errOnDemandForeground)
		}
		// The optimistic pass will fetch its own repost-group members. Start
		// the next independent ranked backup so it can be reused if they fail.
		s.prepareUsenetBehindTorrent(pass.ctx, pass.candidates[0], pass.candidates[1:min(len(pass.candidates), 3)], &pass.checks)
		members := append([]candidate{pass.candidates[0]}, pass.candidates[0].fallbacks...)
		for mi, m := range members {
			if mi > 0 && (s.isBadRelease(m.rel) || s.recentlyFailedRelease(m.rel)) {
				continue
			}
			at := time.Now()
			if !reserveSpeculativeCheck(pass.ctx) {
				if _, final := core.ValidationPass(pass.ctx); final {
					if res := s.lastResort(pass.ctx, pass.inconclusive, pass.title.Key, concat(pass.lead, pass.candidates), &pass.trace); res != nil {
						return answered(res, nil)
					}
				}
				return answered(nil, errHealthBudget)
			}
			var nzb []byte
			var err error
			verified := preparedMatchesRelease(pass.prepared, m.rel) &&
				s.preparedPlaybackVerified(pass.ctx, pass.prepared, s.allVerificationKeys(m.rel)) &&
				s.preparedReadyValid(pass.ctx, pass.title.Key, m.rel, pass.prepared.NZB)
			if verified {
				nzb = bytes.Clone(pass.prepared.NZB)
			} else {
				nzb, err = s.fetchPlaybackCandidate(pass.ctx, m.rel)
			}
			pass.trace.Candidates[m.trace].Attempted = true
			pass.trace.Candidates[m.trace].grabAttempted = !verified
			pass.trace.Candidates[m.trace].FetchDuration = time.Since(at)
			if err == nil {
				winner := m
				winner.rel, _ = s.learnReleaseContent(pass.ctx, pass.title.Key, winner.rel, nzb)
				if mi > 0 && len(pass.trace.ranked) > 0 && &pass.trace.ranked[0] == &pass.candidates[0] {
					// The history keeps the order Play was offered.
					offered := pass.candidates[0]
					pass.trace.rankedLead = &offered
				}
				pass.candidates[0] = winner
				pass.trace.Winner = winner.rel.ID
				ct := &pass.trace.Candidates[winner.trace]
				if verified {
					ct.HealthChecked, ct.Healthy, ct.reusedVerified = true, true, true
				} else {
					ct.Reason = "optimistic start: health check pending"
					if core.PlaybackAudioSearch(pass.ctx) == nil {
						pass.optimisticPick = true
						s.optimisticCheck(winner.rel, nzb)
					}
				}
				return answered(s.resolution(pass.title.Key, pass.candidates, 0, nzb, &pass.trace), nil)
			}
			if pass.ctx.Err() != nil {
				return answered(nil, pass.ctx.Err())
			}
			pass.trace.Candidates[m.trace].Rejected = rejectsCandidate(err)
			pass.trace.Candidates[m.trace].Reason = "nzb fetch: " + err.Error()
			pass.trace.Candidates[m.trace].err = err
			pass.lead = append(pass.lead, m)
			if permanentGrabFailure(err) {
				s.recordFailedValidation(pass.ctx, m.rel, validation{err: err})
			} else if !permanentFailure(err) && !errors.Is(err, core.ErrReleaseIdentity) {
				if errors.Is(err, core.ErrBudgetExhausted) {
					pass.optimisticErr = errors.Join(pass.optimisticErr, err)
				} else if !errors.Is(pass.optimisticErr, core.ErrBudgetExhausted) {
					pass.optimisticErr = err
				}
			}
		}
		pass.candidates = pass.candidates[1:]
	}
	return nextStage
}

// hedgeRescue sets the quality bar for this title and, when few sources
// compete, starts a rescue search beside their checks.
func (pass *resolvePass) hedgeRescue() passAnswer {
	s := pass.s
	// A drastic step down (to SD or an unknown resolution when 1080p or
	// better was on offer, here or in a release this failover excludes)
	// waits until everything comparable, a rescue search included, has
	// failed. Then it plays, and the trace says why.
	referenceExclude := pass.req.Exclude
	if len(pass.req.SetAsideSlow) > 0 {
		referenceExclude = append(slices.Clone(pass.req.Exclude), pass.req.SetAsideSlow...)
	}
	pass.reference = s.referenceHeight(pass.candidates, referenceExclude)
	if errors.Is(pass.optimisticErr, core.ErrBudgetExhausted) {
		pass.budgetErr = pass.optimisticErr
		pass.optimisticErr = nil
	}
	// A short slate can run out of independent sources while the indexers
	// are still answering alternative queries. Start one rescue after the
	// hedge delay. Rank its rows only if the primary slate cannot play.
	if coldPlay(pass.ctx) && pass.config.HealthRace != 1 && !pass.rescueHandled && !pass.reusedTitlePage && pass.searchErr == nil &&
		!core.CachedIndexerSearch(pass.ctx) && len(pass.candidates) > 0 && len(pass.candidates) <= 2 && !pass.candidates[0].verified &&
		protocolOf(pass.candidates[0].rel) == core.ProtocolUsenet {
		var rescueCtx context.Context
		rescueCtx, pass.cancelHedge = context.WithCancel(pass.ctx)
		pass.hedge = make(chan rescueAnswer, 1)
		pass.rescueReady = pass.hedge
		go func(search core.SearchRequest, seen []core.Release, skipLive func() bool) {
			defer close(pass.hedge)
			defer pass.early.recoverSearchPanic("cold rescue search", func(error) {
				pass.hedge <- rescueAnswer{path: "live-partial"}
			})
			timer := time.NewTimer(coldPlayGrabDelay)
			defer timer.Stop()
			select {
			case <-rescueCtx.Done():
			case <-timer.C:
				found := s.discoverRescue(rescueCtx, search, false, skipLive)
				if rescueCtx.Err() == nil && !pastPlayDeadlineWithUnverified(rescueCtx) {
					// Discovery checks occupy the same slots as the initial slate.
					// The rescue path will adopt checks for matching file targets.
					if extra := novelReleases(seen, found.releases); len(extra) > 0 {
						pass.early.arrived(extra)
						pass.early.startFeed()
					}
				}
				pass.hedge <- found
			}
		}(pass.search, slices.Clone(pass.results), pass.skipLiveRescue(rescueCtx, pass.search, slices.Clone(pass.searchedRows)))
	}
	return nextStage
}

// checkPrimary checks candidates of comparable quality until one plays,
// taking more from a running search as they fail.
func (pass *resolvePass) checkPrimary() passAnswer {
	s := pass.s
	var err error
	for batch := pass.candidates; ; {
		check, lower := splitDowngrades(batch, pass.reference)
		pass.downgrades = append(pass.downgrades, lower...)
		if len(check) > 0 {
			index, nzb, verr := s.validateAutoSlate(pass.ctx, check, &pass.trace, pass.config.HealthRace)
			if verr == nil && index >= 0 {
				return answered(s.acceptResolution(pass.ctx, pass.title.Key, check, index, nzb, &pass.trace), nil)
			}
			if errors.Is(verr, core.ErrPreparing) || errors.Is(verr, context.Canceled) {
				pass.trace.Err = verr.Error()
				return answered(nil, verr)
			}
			pass.primary = append(pass.primary, check...)
			if pass.primaryErr == nil {
				pass.primaryErr = verr
			} else if verr != nil {
				pass.primaryErr = errors.Join(pass.primaryErr, verr)
			}
		}
		if !pass.tailEligible || pass.ctx.Err() != nil || errors.Is(pass.primaryErr, errOnDemandForeground) || errors.Is(pass.primaryErr, errHealthBudget) {
			break
		}
		if res := pass.tryLateReplacement(concat(pass.lead, pass.primary)); res != nil {
			return answered(res, nil)
		}
		batch, err = pass.nextBatch()
		if err != nil {
			pass.trace.Err = err.Error()
			return answered(nil, err)
		}
		if len(batch) == 0 {
			break
		}
		favorRequestedSource(batch, pass.req.Client)
		pass.favorRequestedCodec(batch)
		batch = s.demoteBackingOffUsenet(batch, &pass.trace)
		prioritizeOwnerTracks(batch)
		if pass.pin == nil && pass.titleChoice == nil && pass.showChoice == nil {
			s.preferCachedUsenetPeers(pass.ctx, pass.req, batch, &pass.trace)
		}
		pass.early.attach(batch)
		at := time.Now()
		rankAutoVideoCopy(batch)
		keepAudioFallbacksLast(batch)
		batch = s.prepareSources(pass.ctx, batch, pass.req.Title, &pass.trace, &pass.checks)
		rankAutoVideoCopy(batch)
		keepAudioFallbacksLast(batch)
		favorSourceSize(batch)
		batch = groupRepostCandidates(batch)
		pass.trace.SourcePreparationDuration += time.Since(at)
		pass.candidates = append(pass.candidates, batch...)
	}
	if !errors.Is(pass.primaryErr, errOnDemandForeground) {
		if res := pass.tryLateReplacement(concat(pass.lead, pass.primary, pass.downgrades)); res != nil {
			return answered(res, nil)
		}
	}
	if errors.Is(pass.primaryErr, core.ErrBudgetExhausted) && pass.ctx.Err() == nil &&
		!errors.Is(pass.primaryErr, errOnDemandForeground) && !errors.Is(pass.primaryErr, errHealthBudget) {
		// A quota refusal is about the indexer. Keep discovery and lower quality
		// releases eligible, and report the refusal only if nothing plays.
		pass.budgetErr = errors.Join(pass.budgetErr, pass.primaryErr)
		pass.primaryErr = nil
	}
	// If a primary check timed out, let the remaining eligible tiers
	// validate within the existing Play budget before settling the timeout.
	pass.deferTimeout = preferCheckedTimeoutFallback(pass.ctx, &pass.trace) && hasUnverified(pass.ctx) && !errors.Is(pass.primaryErr, errOnDemandForeground) && !errors.Is(pass.primaryErr, errHealthBudget)
	if pass.primaryErr != nil && !pass.deferTimeout {
		if pass.ctx.Err() == nil && !errors.Is(pass.primaryErr, errOnDemandForeground) && onlyUncachedOrDead(pass.primary, &pass.trace) {
			pass.primaryUncached = true
		} else {
			if !errors.Is(pass.primaryErr, errOnDemandForeground) {
				if res := s.lastResort(pass.ctx, pass.inconclusive, pass.title.Key, concat(pass.lead, pass.primary, pass.downgrades), &pass.trace); res != nil {
					return answered(res, nil)
				}
			}
			tried := concat(pass.lead, pass.primary)
			if i, payload, uerr, ok := s.uncachedOutcome(pass.ctx, tried, pass.results, &pass.trace); ok {
				if i >= 0 {
					return answered(s.acceptResolution(pass.ctx, pass.title.Key, tried, i, payload, &pass.trace), nil)
				}
				return answered(nil, uerr)
			}
			pass.trace.Err = pass.primaryErr.Error()
			return answered(nil, pass.primaryErr)
		}
	}
	return nextStage
}

// checkRescue searches once more after every primary candidate failed.
func (pass *resolvePass) checkRescue() passAnswer {
	s := pass.s
	// Retry discovery once after the initially ranked releases failed health.
	if !pass.rescueHandled && pass.searchErr == nil && pass.ctx.Err() == nil && core.SpeculativeIndexerWork(pass.ctx) {
		pass.rescueSkipped = true
		core.NoteSearchIncomplete(pass.ctx)
	} else if !pass.rescueHandled && pass.searchErr == nil && pass.ctx.Err() == nil && !pastPlayDeadlineWithUnverified(pass.ctx) {
		var answer rescueAnswer
		if pass.rescueReady == nil {
			answer = pass.discoverRescue(pass.ctx, false)
		} else {
			select {
			case answer = <-pass.rescueReady:
				if answer.path == rescueSkippedPath {
					// Validation may have found more rows or invalidated the
					// fallback's ready state while the hedge was pending.
					answer = pass.discoverRescue(pass.ctx, false)
					if answer.path != rescueSkippedPath {
						pass.trace.Discovery = append(pass.trace.Discovery, DiscoveryTrace{Path: rescueSkippedPath, Rescue: true})
					}
				} else if pass.shareDiscovery && answer.shareable() {
					pass.route.rescue = &answer
				}
			case <-pass.ctx.Done():
				return answered(nil, pass.ctx.Err())
			}
		}
		pass.rescueSkipped = answer.path == rescueSkippedPath
		pass.rescueHandled = true
		rescueCands, updatedResults, rejected, rerr := s.rankRescue(pass.ctx, pass.req, pass.search, pass.profile, pass.results, &pass.trace, pass.pinID, "no-accepted-primary", answer)
		pass.results = updatedResults
		pass.clientRejected = pass.clientRejected || rejected
		if rerr != nil {
			core.NoteSearchIncomplete(pass.ctx)
		}
		if rerr == nil && len(rescueCands) > 0 {
			at := time.Now()
			pass.early.attach(rescueCands)
			rescueCands = s.prepareSources(pass.ctx, rescueCands, pass.req.Title, &pass.trace, &pass.rescueChecks)
			rankAutoVideoCopy(rescueCands)
			keepAudioFallbacksLast(rescueCands)
			favorSourceSize(rescueCands)
			rescueCands = groupRepostCandidates(rescueCands, pass.pinID, pass.req.Prefer)
			pass.trace.SourcePreparationDuration += time.Since(at)
			var rescueDowngrades []candidate
			pass.rescuePrimary, rescueDowngrades = splitDowngrades(rescueCands, pass.reference)
			if len(pass.rescuePrimary) > 0 {
				index, nzb, verr := s.validateCandidates(pass.ctx, pass.rescuePrimary, &pass.trace, pass.config.HealthRace)
				if verr == nil && index >= 0 {
					return answered(s.acceptResolution(pass.ctx, pass.title.Key, pass.rescuePrimary, index, nzb, &pass.trace), nil)
				}
				if verr != nil {
					if errors.Is(verr, core.ErrBudgetExhausted) {
						pass.budgetErr = errors.Join(pass.budgetErr, verr)
					}
					pass.moreToCheck = pass.moreToCheck || pass.leftUnchecked(pass.rescuePrimary, verr)
					core.NoteSearchIncomplete(pass.ctx)
				}
			}
			pass.downgrades = append(pass.downgrades, rescueDowngrades...)
			pass.candidates = append(pass.candidates, rescueCands...)
		}
	}
	return nextStage
}

// checkDowngrades accepts a much lower quality once nothing comparable
// plays, then any source that never got a clear answer.
func (pass *resolvePass) checkDowngrades() passAnswer {
	s := pass.s
	if len(pass.downgrades) > 0 && pass.ctx.Err() == nil && (!pass.deferTimeout || !pastPlayDeadlineWithUnverified(pass.ctx)) {
		sort.SliceStable(pass.downgrades, func(i, j int) bool {
			return compareCandidates(pass.downgrades[i], pass.downgrades[j])
		})
		pass.downgrades = groupRepostCandidates(pass.downgrades, pass.pinID, pass.req.Prefer)
		index, nzb, verr := s.validateCandidates(pass.ctx, pass.downgrades, &pass.trace, pass.config.HealthRace)
		if verr == nil && index >= 0 {
			pass.trace.Downgrade = downgradeNote(pass.reference, pass.downgrades[index].rel, len(pass.primary) > 0)
			s.log.Info("resolver: playing a lower quality", "title", pass.title.Title, "release_ref", logredact.Fingerprint(pass.downgrades[index].rel.ID), "reason", pass.trace.Downgrade)
			return answered(s.acceptResolution(pass.ctx, pass.title.Key, pass.downgrades, index, nzb, &pass.trace), nil)
		}
		if errors.Is(verr, core.ErrBudgetExhausted) {
			pass.budgetErr = errors.Join(pass.budgetErr, verr)
		}
		pass.moreToCheck = pass.moreToCheck || pass.leftUnchecked(pass.downgrades, verr)
	}

	// The resolver's own order: comparable quality (rescue included)
	// before any drastic downgrade, which are already sorted by quality.
	if res := pass.tryLateReplacement(concat(pass.lead, pass.primary, pass.rescuePrimary, pass.downgrades)); res != nil {
		return answered(res, nil)
	}
	if res := s.lastResort(pass.ctx, pass.inconclusive, pass.title.Key, concat(pass.lead, pass.primary, pass.rescuePrimary, pass.downgrades), &pass.trace); res != nil {
		if res.QualityFallback == "" && slices.ContainsFunc(pass.downgrades, func(c candidate) bool { return c.rel.ID == res.Release.ID }) {
			pass.trace.Downgrade = downgradeNote(pass.reference, res.Release, len(pass.primary) > 0)
		}
		return answered(res, nil)
	}
	if pass.deferTimeout && pass.primaryErr != nil {
		tried := concat(pass.lead, pass.primary, pass.rescuePrimary, pass.downgrades)
		if i, payload, err, ok := s.uncachedOutcome(pass.ctx, tried, pass.results, &pass.trace); ok {
			if i >= 0 {
				return answered(s.acceptResolution(pass.ctx, pass.title.Key, tried, i, payload, &pass.trace), nil)
			}
			return answered(nil, err)
		}
		pass.trace.Err = pass.primaryErr.Error()
		return answered(nil, pass.primaryErr)
	}
	return nextStage
}

// leftUnchecked reports whether another round can reach copies of this slate
// that this one was not allowed to check. A temporary error from a checked
// copy hides the limit, so the copies themselves are asked. Unless this round
// ruled a copy out for good, the next one would check the same copies again.
func (pass *resolvePass) leftUnchecked(slate []candidate, err error) bool {
	if errors.Is(err, errOnDemandForeground) || errors.Is(err, core.ErrPreparing) || errors.Is(err, context.Canceled) ||
		!errors.Is(err, errHealthBudget) && countGroupedMembers(slate) <= maxHealthAttempts {
		return false
	}
	ruledOut, left := false, false
	for _, c := range slate {
		for _, member := range append([]candidate{c}, c.fallbacks...) {
			ct := pass.trace.Candidates[member.trace]
			switch {
			case pass.s.isBadRelease(member.rel) || pass.s.recentlyFailedRelease(member.rel):
				ruledOut = true
			case !ct.Attempted && !ct.Rejected:
				left = true
			}
		}
	}
	return ruledOut && left
}

// reportMore says when files remain that this pass was not allowed to check,
// as checkPrimary does. The caller can run another pass for them. Under
// Usenet first the other sources still get their turn in this round.
func (pass *resolvePass) reportMore() passAnswer {
	if !pass.moreToCheck || pass.ctx.Err() != nil {
		return nextStage
	}
	s := pass.s
	tried := concat(pass.lead, pass.primary, pass.rescuePrimary, pass.downgrades)
	if i, payload, err, ok := s.uncachedOutcome(pass.ctx, tried, pass.results, &pass.trace); ok {
		if i >= 0 {
			return answered(s.acceptResolution(pass.ctx, pass.title.Key, tried, i, payload, &pass.trace), nil)
		}
		return answered(nil, err)
	}
	if pass.route != nil && !pass.route.only && !pass.route.fallback {
		pass.route.more = errHealthBudget
	}
	pass.trace.Err = errHealthBudget.Error()
	return answered(nil, errHealthBudget)
}

// reportMoreUsenet passes on that Usenet copies remain, once the other
// sources had their turn and gave nothing to play or wait for.
func (pass *resolvePass) reportMoreUsenet() {
	err := pass.resolveErr
	if pass.route == nil || !pass.route.fallback || pass.route.more == nil || pass.resolved != nil || pass.ctx.Err() != nil ||
		errors.Is(err, core.ErrMoreCandidates) || errors.Is(err, core.ErrPreparing) || errors.Is(err, core.ErrForegroundOnly) ||
		errors.Is(err, core.ErrNotCached) || errors.Is(err, core.ErrDownloadWaiting) || errors.Is(err, context.Canceled) {
		return
	}
	pass.resolveErr, pass.trace.Err = pass.route.more, errHealthBudget.Error()
}

// settleFailure decides what a pass with no playable source reports, from
// the most temporary cause to the most final.
func (pass *resolvePass) settleFailure() passAnswer {
	s := pass.s
	if res, err := pass.tryIDOnly(); res != nil || err != nil {
		return answered(res, err)
	}
	// Provider pacing is temporary and must not become an uncached or
	// unavailable title. Other providers and rescue candidates can still win.
	all := concat(pass.lead, pass.primary, pass.rescuePrimary, pass.downgrades)
	var cooldown core.EarliestSourceCooldown
	allSettled := len(all) > 0 && pass.ctx.Err() == nil && !pass.rescueSkipped
	inspector, _ := s.indexer.(interface {
		SourceCooldown(context.Context, core.Release) error
	})
	for _, c := range all {
		failure := pass.trace.Candidates[c.trace].err
		if inspector != nil && !permanentFailure(failure) && core.SourceRetryAt(failure).IsZero() {
			failure = inspector.SourceCooldown(pass.ctx, c.rel)
		}
		cooldown.Add(failure)
		allSettled = allSettled && (permanentFailure(failure) || !core.SourceRetryAt(failure).IsZero())
	}
	cooldown.Add(pass.searchErr)
	if failure := cooldown.Failure(); failure != nil && allSettled && (!pass.coverage.Incomplete() || !core.SourceRetryAt(pass.searchErr).IsZero()) {
		pass.trace.Err = failure.Error()
		return answered(nil, failure)
	}
	for _, c := range all {
		if err := pass.trace.Candidates[c.trace].err; errors.Is(err, core.ErrDebridThrottled) || errors.Is(err, releasehealth.ErrBlocked) {
			pass.trace.Err = err.Error()
			return answered(nil, err)
		}
	}
	if pass.optimisticErr != nil && !debrid.IsListLookupDeferred(pass.optimisticErr) {
		return answered(nil, pass.optimisticErr)
	}
	if errors.Is(pass.searchErr, core.ErrStreamLimit) {
		return answered(nil, pass.searchErr)
	}
	if pass.searchErr != nil {
		return answered(nil, pass.failed(nil))
	}
	// Every release checked was a torrent no debrid account holds (or a
	// broken Usenet release): say so, send one to download when the owner
	// allows it, and do not record the title unavailable (a download may
	// finish, or the provider may cache it, at any time).
	if i, payload, uerr, ok := s.uncachedOutcome(pass.ctx, all, pass.results, &pass.trace); ok {
		if i >= 0 {
			return answered(s.acceptResolution(pass.ctx, pass.title.Key, all, i, payload, &pass.trace), nil)
		}
		return answered(nil, uerr)
	}
	if pass.primaryUncached {
		tried := concat(pass.lead, pass.primary)
		if i, payload, uerr, ok := s.uncachedOutcome(pass.ctx, tried, pass.results, &pass.trace); ok {
			if i >= 0 {
				return answered(s.acceptResolution(pass.ctx, pass.title.Key, tried, i, payload, &pass.trace), nil)
			}
			return answered(nil, uerr)
		}
		if pass.primaryErr != nil {
			pass.trace.Err = pass.primaryErr.Error()
			return answered(nil, pass.primaryErr)
		}
	}
	if pass.optimisticErr != nil {
		pass.trace.Err = pass.optimisticErr.Error()
		return answered(nil, fmt.Errorf("%w: %w", core.ErrDownloadWaiting, pass.optimisticErr))
	}
	if pass.budgetErr != nil {
		pass.trace.Err = pass.budgetErr.Error()
		return answered(nil, pass.budgetErr)
	}
	// An unchecked add says nothing about title availability.
	for _, c := range all {
		if err := pass.trace.Candidates[c.trace].err; errors.Is(err, core.ErrDebridAddPaced) || errors.Is(err, core.ErrPreparing) {
			pass.trace.Err = err.Error()
			return answered(nil, err)
		}
		if err := pass.trace.Candidates[c.trace].err; store.IsDatabaseWriteContention(err) {
			pass.trace.Err = core.ErrPreparing.Error()
			return answered(nil, fmt.Errorf("%w: %w", core.ErrPreparing, err))
		}
	}
	// An occupied provider is temporary; keep the title available and expose
	// the actionable busy outcome instead of remembering a failed title.
	for _, c := range all {
		ct := &pass.trace.Candidates[c.trace]
		if c.rel.StreamProvider != "" && errors.Is(ct.err, core.ErrStreamLimit) {
			pass.trace.Err = "provider busy"
			return answered(nil, fmt.Errorf("provider busy: %w", ct.err))
		}
	}
	// A capped warm-up did not check every candidate, so it proves nothing.
	totalMembers := countGroupedMembers(pass.candidates)
	if !pass.clientRejected && !pass.rescueSkipped && !pass.hasExclude && totalMembers <= maxHealthAttempts && !(core.IsSpeculative(pass.ctx) && totalMembers > speculativeHealthAttempts) && !pass.coverage.Incomplete() {
		s.setAvailability(pass.ctx, int64(pass.title.Key), false, min(s.cooloff(), failedHealthTTL))
	}
	pass.trace.Err = "no healthy candidates"
	for _, c := range all {
		ct := &pass.trace.Candidates[c.trace]
		if ct.Attempted && ct.Rejected {
			return answered(nil, fmt.Errorf("%q: %w: %w", pass.title.Title, core.ErrNotAvailable, core.ErrSourceUnavailable))
		}
	}
	// Nothing playable was found and some releases were only ruled out for
	// needing a video transcode: say so, rather than a bare "not available".
	// A source that was tried and failed stays a temporary failure above.
	if videoOff, _ := s.transcodeSettingsFor(pass.req.Client); videoOff && traceHasRejectionReason(&pass.trace, ReasonNeedsVideoTranscode) {
		return answered(nil, fmt.Errorf("%q: %w: %w", pass.title.Title, core.ErrNotAvailable, core.ErrVideoTranscodingDisabled))
	}
	if pass.requiredLanguage != "" && traceHasRequiredProfileLanguageRejection(&pass.trace) {
		langErr := &core.RequiredAudioLanguageError{Language: releaseparse.LanguageDisplayName(pass.requiredLanguage)}
		pass.trace.Err = langErr.Error()
		return answered(nil, fmt.Errorf("%q: %w", pass.title.Title, langErr))
	}
	if limit := channelLimitError(&pass.trace); limit != nil {
		return answered(nil, fmt.Errorf("%q: %w: %w", pass.title.Title, core.ErrNotAvailable, limit))
	}
	return answered(nil, fmt.Errorf("%q: %w", pass.title.Title, core.ErrNotAvailable))
}
