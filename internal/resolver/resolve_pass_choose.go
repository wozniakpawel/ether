package resolver

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// trySavedChoices plays the viewer's saved version of the title, then of the
// series, from the ranked candidates.
func (pass *resolvePass) trySavedChoices() passAnswer {
	s := pass.s
	// A remembered 2D viewer choice from another profile or play yields when a
	// preferred 3D release is available, and still applies as a 2D fallback.
	hasPreferredStereo := slices.ContainsFunc(pass.candidates, func(c candidate) bool { return c.preferredStereo })
	// A title choice that just failed is not repeated here. It keeps its normal
	// place in the ranking.
	if pass.titleChoice != nil && !pass.choiceFailed && !hasPreferredStereo {
		for i := range pass.candidates {
			if pass.candidates[i].rel.ID != pass.titleChoice.Release.ID {
				continue
			}
			if idx, payload, verr := s.validateCandidates(pass.ctx, pass.candidates[i:i+1], &pass.trace, 0); verr == nil && idx >= 0 {
				pass.trace.Winner = pass.candidates[i].rel.ID
				s.setAvailability(pass.ctx, int64(pass.title.Key), true, s.searchTTL())
				if autoVersion(pass.req.Prefer) {
					pass.selector, pass.slotRelease = pass.req.Prefer, pass.candidates[i].rel.ID
				}
				pass.choiceReason = "your saved version choice"
				pass.rememberedVersion = true
				res := s.resolution(pass.title.Key, pass.candidates[i:i+1], 0, payload, &pass.trace)
				pass.addBackups(res, pass.candidates[i], pass.candidates)
				return answered(res, nil)
			}
			break
		}
	}

	// Show-level episode preference (e.g. "4K DV" or "1080p Remux") applies in
	// the Auto slot ahead of owner quality rules. If no matching
	// healthy release exists, fall back silently.
	if pass.showChoice != nil && !hasPreferredStereo {
		showPool := acceptableVariantAudio(clearIdentityVariants(pass.candidates))
		matched := s.matchShowChoiceCandidates(pass.ctx, pass.showChoice, showPool, pass.req.Client.Protocol)
		if pass.choiceFailed {
			matched = slices.DeleteFunc(matched, func(c candidate) bool { return c.rel.ID == pass.titleChoice.Release.ID })
		}
		if len(matched) > 0 {
			if idx, payload, verr := pass.checkSavedSeries(matched); verr == nil && idx >= 0 {
				pass.trace.Winner = matched[idx].rel.ID
				s.setAvailability(pass.ctx, int64(pass.title.Key), true, s.searchTTL())
				if autoVersion(pass.req.Prefer) {
					pass.selector, pass.slotRelease = pass.req.Prefer, matched[idx].rel.ID
				}
				pass.choiceReason = "your saved series version preference"
				pass.rememberedVersion = true
				res := s.resolution(pass.title.Key, matched, idx, payload, &pass.trace)
				pass.addBackups(res, matched[idx], slices.Concat(matched, pass.candidates))
				return answered(res, nil)
			}
		}
	}
	return nextStage
}

// resolveSlot turns a version picked from the menu into a release.
func (pass *resolvePass) resolveSlot() passAnswer {
	s := pass.s
	var err error
	// Logical version selectors are resolved only after normal discovery and
	// policy gates. An authorized non-Auto slot tries all matching candidates
	// in that slot with Auto's failover machinery, stepping down only to lower
	// tiers the client allows and never up to Auto/4K.
	if slot, ok := parseVersionSlot(pass.req.Prefer); ok {
		plan := s.configuredSlots(pass.profile, pass.req.Client, core.MaxVariants, nil)
		if pass.streamOnly {
			plan = []versionSlot{slot}
		}
		if slot.Kind == "copy" {
			if !core.PlaybackVersionOfferDetails(pass.ctx, pass.req.Prefer).SameTier {
				return answered(nil, core.ErrVersionUnavailable)
			}
			plan = append(plan, slot)
		}
		if slot.Kind == "language" && slices.Contains(s.languageVersionLanguages(pass.profile, pass.req.User), slot.Language) {
			// Language offers only compete for space in the menu. A language
			// selector that was already issued can still be played.
			plan = append(plan[:1], slot)
		}
		selected := -1
		for i, configured := range plan {
			if configured == slot {
				selected = i
				break
			}
		}
		if slot.Kind != "auto" {
			if selected < 0 {
				if pass.offer.ID != "" {
					return answered(nil, core.PlaybackVersionOfferDetails(pass.ctx, pass.req.Prefer).Unavailable())
				}
				if pass.req.PreferredOnly {
					return answered(nil, core.ErrNotAvailable)
				}
				pass.req.Prefer = ""
			} else {
				return answered(s.resolveVersionSlot(pass.ctx, slotResolveParams{
					slot:         slot,
					origPrefer:   pass.req.Prefer,
					selected:     selected,
					plan:         plan,
					req:          &pass.req,
					sreq:         pass.search,
					profile:      pass.profile,
					results:      pass.results,
					cands:        pass.candidates,
					pinID:        pass.pinID,
					searchErr:    pass.searchErr,
					hasExclude:   pass.hasExclude,
					inconclusive: pass.inconclusive,
					trace:        &pass.trace,
					rcfg:         pass.config,
					early:        pass.early,
					selector:     &pass.selector,
					slotRelease:  &pass.slotRelease,
				}))
			}
		} else {
			pass.candidates = pinFirst(acceptableVariantAudio(clearIdentityVariants(pass.candidates)), pass.pinID)
			pool := pass.candidates
			autoReq := pass.req
			autoReq.Prefer = ""
			titleVC := s.viewerTitleChoiceForResolve(pass.ctx, autoReq, nil)
			showVC := s.viewerShowChoiceForResolve(autoReq)
			if pass.seriesTried {
				showVC = nil // it did not play when it went first
			}
			auto, _ := s.slotAutoWithSource(pass.ctx, autoReq, pass.candidates, titleVC, showVC)
			picks := s.slotPicks(pass.ctx, plan, pool, auto, pass.req, titleVC, false)
			if selected >= 0 && selected < len(picks) && picks[selected].ID != "" {
				pass.selector, pass.slotRelease = pass.req.Prefer, picks[selected].ID
				pass.slotAutoFulfilled = !pass.req.PreferredOnly
				found := false
				for _, c := range pass.candidates {
					if c.rel.ID == pass.slotRelease {
						found = true
						break
					}
				}
				if !found {
					for _, c := range pool {
						if c.rel.ID == pass.slotRelease {
							pass.candidates = append(pass.candidates, c)
							break
						}
					}
				}
				pass.req.Prefer = pass.slotRelease
			} else {
				if pass.req.PreferredOnly {
					return answered(nil, core.ErrNotAvailable)
				}
				pass.req.Prefer = ""
			}
		}
	}

	// The Auto slot can still filter a ranked slate down to zero.
	if len(pass.candidates) == 0 && pass.tailEligible && pass.tailCtx == nil {
		pass.candidates, err = pass.nextBatch()
		if err != nil {
			pass.trace.Err = err.Error()
			return answered(nil, err)
		}
		if len(pass.candidates) > 0 && autoVersion(pass.early.req.Prefer) {
			pass.selector, pass.slotAutoFulfilled = pass.early.req.Prefer, true
		}
	}
	return nextStage
}

// rescueEmptySlate searches more broadly when nothing ranked is playable.
func (pass *resolvePass) rescueEmptySlate() passAnswer {
	s := pass.s
	var err error
	// Speculative work (warm-ups, detail discovery) never runs a rescue: it
	// is Play's second pass. What speculative work did not find proves
	// nothing about the title, so it is not remembered unavailable either.
	if pass.req.PreferredOnly && len(pass.candidates) == 0 {
		if errors.Is(pass.searchErr, core.ErrBudgetExhausted) {
			return answered(nil, pass.searchErr)
		}
		return answered(nil, missingPreferredError(pass.ctx, pass.requestedPreference, &pass.trace))
	}
	speculative := core.SpeculativeIndexerWork(pass.ctx)
	pass.requiredLanguage = profileRequiredLanguage(pass.profile)
	requiredLangRejected := pass.requiredLanguage != "" && traceHasRequiredProfileLanguageRejection(&pass.trace)
	// When no candidate matched a Required profile audio language (and releases
	// for this title were already found and rejected for that language), fail
	// fast instead of running rescue searches for a language that cannot match.
	if len(pass.candidates) == 0 && pass.searchErr == nil && pass.ctx.Err() == nil && (speculative || requiredLangRejected) {
		pass.rescueSkipped = true
		if speculative {
			core.NoteSearchIncomplete(pass.ctx) // the rescue never ran
		}
	} else if len(pass.candidates) == 0 && pass.searchErr == nil && pass.ctx.Err() == nil {
		// An answer with only rejected releases leaves Play with no usable
		// copy. Try broader discovery within the remaining discovery budget.
		answer := pass.discoverRescue(pass.ctx, playbackSearch(pass.ctx))
		pass.rescueSkipped = answer.path == rescueSkippedPath
		pass.rescueHandled = true
		var rejected bool
		pass.candidates, pass.results, rejected, err = s.rankRescue(pass.ctx, pass.req, pass.search, pass.profile, pass.results, &pass.trace, pass.pinID, "no-ranked-candidates", answer)
		pass.clientRejected = pass.clientRejected || rejected
		if err != nil {
			pass.trace.Err = err.Error()
			return answered(nil, err)
		}
	}
	return nextStage
}

// settleEmptySlate explains why there is nothing to try, and remembers a
// title no source has.
func (pass *resolvePass) settleEmptySlate() passAnswer {
	s := pass.s
	// Report only after ranking and source validation. Early pins, feed
	// answers and incomplete searches do not attest to the whole search.
	pass.reportsSearch = true
	if len(pass.candidates) == 0 {
		if res, err := pass.tryIDOnly(); res != nil || err != nil {
			return answered(res, err)
		}
		if pass.pin != nil {
			s.notePinForClient(pass.ctx, pass.title.Key, pass.pinID, PinRejected, candidateReason(&pass.trace, pass.pinID), clientDisplayName(pass.req.Client))
			pass.trace.PinStatus = "rejected: " + candidateReason(&pass.trace, pass.pinID)
		}
		// Client/profile restrictions and temporary source skips do not prove
		// that the title is unavailable for everyone.
		if !pass.clientRejected && !pass.rescueSkipped && !pass.hasExclude && pass.searchErr == nil && !pass.coverage.Incomplete() {
			s.setAvailability(pass.ctx, int64(pass.title.Key), false, s.cooloffFor(pass.title))
		}
		if isFreshRelease(pass.title, s.now()) {
			skey := searchCacheKey(pass.search)
			s.mu.Lock()
			if pe, ok := s.searchCache[skey]; ok {
				if capExp := s.now().Add(freshReleaseCooloff); pe.expires.After(capExp) {
					pe.expires = capExp
					s.searchCache[skey] = pe
				}
			}
			s.mu.Unlock()
		}
		if videoOff, _ := s.transcodeSettingsFor(pass.req.Client); videoOff && traceHasRejectionReason(&pass.trace, ReasonNeedsVideoTranscode) {
			pass.trace.Err = "no release can play without a video transcode, and transcoding is off"
			return answered(nil, pass.failed(fmt.Errorf("%q: %w", pass.title.Title, core.ErrVideoTranscodingDisabled)))
		}
		if pass.requiredLanguage != "" && traceHasRequiredProfileLanguageRejection(&pass.trace) {
			langErr := &core.RequiredAudioLanguageError{Language: releaseparse.LanguageDisplayName(pass.requiredLanguage)}
			pass.trace.Err = langErr.Error()
			return answered(nil, pass.failed(fmt.Errorf("%q: %w", pass.title.Title, langErr)))
		}
		pass.exhausted = !pass.rescueSkipped && pass.rescueHandled
		if pass.ctx.Err() != nil {
			return answered(nil, pass.failed(pass.ctx.Err()))
		}
		err := emptyCandidateError(pass.profile.Name, pass.results, pass.trace.Candidates)
		if limit := channelLimitError(&pass.trace); limit != nil {
			err = fmt.Errorf("%w: %w", core.ErrNotAvailable, limit)
		}
		pass.trace.Err = err.Error()
		return answered(nil, pass.failed(err))
	}
	return nextStage
}

// orderCandidates applies the preferences that hold within equal quality.
func (pass *resolvePass) orderCandidates() passAnswer {
	s := pass.s
	if pass.req.Prefer == "" && pass.pin == nil {
		favorRequestedSource(pass.candidates, pass.req.Client)
	}
	pass.favorRequestedCodec(pass.candidates)
	if pass.req.Prefer == "" && pass.pin == nil {
		pass.candidates = s.demoteBackingOffUsenet(pass.candidates, &pass.trace)
	}
	prioritizeOwnerTracksAt(pass.candidates, declaredHeight(pass.req.Client))
	if pass.pin == nil && pass.titleChoice == nil && pass.showChoice == nil {
		s.preferReadyVelaVideoCopy(pass.ctx, pass.req, pass.candidates, &pass.trace)
		s.preferCachedUsenetPeers(pass.ctx, pass.req, pass.candidates, &pass.trace)
	}
	pass.early.attach(pass.candidates)
	for i := range pass.candidates {
		if c := &pass.candidates[i]; c.prepared == nil {
			c.prepared = pass.besideSeries[c.rel.ID]
		}
	}
	// A viewer's pick of a listed release (Jellyfin and Emby open a picked
	// version as the exact release the menu showed) reuses a check run
	// ahead of its Play. Auto, a pin, a remembered choice, an automatic
	// version and a warm-up never come here: they did not pick this release.
	if pass.pin == nil && pass.req.Prefer != "" && pass.req.Prefer == pass.requestedPreference && !core.IsAutoVersionSelector(pass.req.Prefer) &&
		!core.IsExplicitVersionSlotSelector(pass.req.Prefer) && !core.AutomaticVersion(pass.ctx) &&
		!core.UnattendedIndexerSearch(pass.ctx) && !core.SpeculativeIndexerWork(pass.ctx) {
		s.adoptPickedReleasePrecheck(pass.title.Key, pass.candidates, pass.req.Prefer)
	}
	return nextStage
}

// tryPreferred tries the release the request, the pin or the Auto slot
// names first.
func (pass *resolvePass) tryPreferred() passAnswer {
	s := pass.s
	var err error
	// resolvePreferred drops the preferred release from cands in place.
	var preferredCand *candidate
	if prefer := cmp.Or(pass.req.Prefer, pass.pinID); prefer != "" {
		if i := slices.IndexFunc(pass.candidates, func(c candidate) bool { return c.rel.ID == prefer }); i >= 0 {
			c := pass.candidates[i]
			preferredCand = &c
			if !pass.req.PreferredOnly {
				s.prepareUsenetBehindTorrent(pass.ctx, c, pass.candidates, &pass.checks)
			}
		}
	}
	var preferred preferredOutcome
	preferred, err = s.resolvePreferred(pass.ctx, pass.req, pass.pin, pass.candidates, &pass.trace, pass.config.HealthRace)
	if preferred.attempted && preferred.resolution == nil && preferredCand != nil &&
		!errors.Is(err, core.ErrPreparing) && !errors.Is(err, errOnDemandForeground) {
		if res := pass.tryLateReplacement([]candidate{*preferredCand}); res != nil {
			return answered(res, nil)
		}
	}
	// The Auto slot can promote the only early candidate to the preferred
	// position. If it fails, that preference must not end discovery.
	if err != nil && pass.tailEligible && preferred.attempted && len(pass.candidates) == 1 && pass.ctx.Err() == nil &&
		!errors.Is(err, core.ErrPreparing) && !errors.Is(err, errOnDemandForeground) && !errors.Is(err, errHealthBudget) {
		batch, rankErr := pass.nextBatch()
		if rankErr != nil {
			pass.trace.Err = rankErr.Error()
			return answered(nil, rankErr)
		}
		if len(batch) > 0 {
			if !errors.Is(err, core.ErrNotAvailable) {
				preferred.transient = err
			}
			pass.favorRequestedCodec(batch)
			preferred.candidates = batch
			pass.early.attach(batch)
			pass.trace.Err = ""
			err = nil
		}
	}

	// A failed Auto-slot pick can still have a mapped episode available after rescue.
	if pass.search.AnimeEpisode() && pass.slotAutoFulfilled && pass.pin == nil && preferred.attempted && len(preferred.candidates) == 0 &&
		pass.search.AnimeNames() != nil && errors.Is(err, core.ErrNotAvailable) {
		pass.trace.Err, err = "", nil
	}

	if err != nil {
		if pass.req.PreferredOnly {
			return answered(nil, err)
		}
		if !errors.Is(err, errOnDemandForeground) && !errors.Is(err, core.ErrPreparing) {
			if res := s.lastResort(pass.ctx, pass.inconclusive, pass.title.Key, preferred.candidates, &pass.trace); res != nil {
				return answered(res, nil)
			}
		}
		if len(preferred.candidates) == 0 {
			return answered(nil, pass.failed(err))
		}
		return answered(nil, err)
	}
	if preferred.resolution != nil {
		if preferred.optimistic {
			pass.optimisticPick = true
		}
		return answered(preferred.resolution, nil)
	}
	// Keep candidates tried before the main slate in playback order so their
	// outcomes are still available when settling a failed resolve.
	if preferred.attempted && preferredCand != nil {
		pass.lead = append(pass.lead, *preferredCand)
	}
	pass.candidates = preferred.candidates
	pass.optimisticErr = preferred.transient
	pass.preferTried = preferred.attempted
	return nextStage
}

// skipLiveRescue returns a check for whether the fallback pass already has
// something to play from rows, so a rescue need not ask the indexers.
func (pass *resolvePass) skipLiveRescue(rescueCtx context.Context, search core.SearchRequest, rows []core.Release) func() bool {
	s := pass.s
	fallbackReq := pass.req
	fallbackReq.Prefer, fallbackReq.PreferredOnly = pass.requestedPreference, pass.preferredOnly
	if pass.failedPreference != "" {
		fallbackReq.Exclude = append(slices.Clone(fallbackReq.Exclude), pass.failedPreference)
	}
	return func() bool {
		return s.fallbackHasPlayable(rescueCtx, pass.route, fallbackReq, search, pass.profile, rows)
	}
}

// discoverRescue runs the rescue search, or reuses the first pass's.
func (pass *resolvePass) discoverRescue(rescueCtx context.Context, freshBudget bool) rescueAnswer {
	s := pass.s
	if pass.route != nil && pass.route.fallback && pass.route.rescue != nil {
		answer := *pass.route.rescue
		answer.elapsed = 0
		return answer
	}
	answer := s.discoverRescue(rescueCtx, pass.search, freshBudget, pass.skipLiveRescue(rescueCtx, pass.search, pass.searchedRows))
	if pass.shareDiscovery && answer.shareable() {
		pass.route.rescue = &answer
	}
	return answer
}

// failed prefers the search's own error to fallback.
func (pass *resolvePass) failed(fallback error) error {
	if pass.searchErr != nil {
		pass.trace.Err = pass.searchErr.Error()
		return pass.searchErr
	}
	return fallback
}

// tryIDOnly plays an anime episode matched only by its ID once every search
// completed and nothing better exists.
func (pass *resolvePass) tryIDOnly() (*core.Resolution, error) {
	s := pass.s
	if !pass.search.AnimeEpisode() || pass.search.AnimeNames() == nil || !core.IsAutoVersionSelector(pass.requestedPreference) || pass.preferredOnly ||
		(s.vault != nil && skipLibrarySearch(pass.ctx, pass.req)) ||
		!pass.rescueHandled || pass.searchErr != nil || pass.cachedIncomplete || pass.early.partial.Load() || pass.coverage.Incomplete() || pass.ctx.Err() != nil {
		return nil, nil
	}
	return s.finalAnimeEpisode(pass.ctx, pass.req, pass.search, pass.profile, pass.results, pass.route, &pass.trace, pass.searchFeed)
}

// favorRequestedCodec puts the requested codec first.
// Preserve normal ranking within each codec family, after policy gates.
func (pass *resolvePass) favorRequestedCodec(batch []candidate) {
	if pass.req.PreferVideoCodec != "" {
		sort.SliceStable(batch, func(i, j int) bool {
			return strings.EqualFold(batch[i].rel.Info.VideoCodec, pass.req.PreferVideoCodec) && !strings.EqualFold(batch[j].rel.Info.VideoCodec, pass.req.PreferVideoCodec)
		})
	}
}

// addBackups lines up Auto's other copies behind a saved version, so playback
// can switch without a search when the file dies. They only take over from a
// file that fails: playback keeps a saved version that works.
func (pass *resolvePass) addBackups(res *core.Resolution, saved candidate, ranked []candidate) {
	s := pass.s
	slate := []candidate{saved}
	for _, c := range ranked {
		if !slices.ContainsFunc(slate, func(o candidate) bool { return o.rel.ID == c.rel.ID || repostCandidatesMatch(o, c) }) {
			slate = append(slate, c)
		}
	}
	res.Alternates = s.resolutionSkipping(pass.title.Key, slate, 0, res.NZB, true, func(c candidate) bool {
		return c.trace >= 0 && c.trace < len(pass.trace.Candidates) && pass.trace.Candidates[c.trace].Rejected
	}).Alternates
}

// addKnownBackups does the same for a saved version that plays before any
// search. It ranks what is already known, from local facts, and never delays
// Play. When that yields no backup it searches in the background, as Auto
// would have.
func (pass *resolvePass) addKnownBackups(res *core.Resolution, saved candidate) {
	s := pass.s
	known, _ := s.peekSearchCacheFor(pass.search)
	if prepared := preparedAutoSource(pass.ctx); prepared != nil {
		// A recheck brings the backups an earlier request found.
		core.NotePrivate(pass.ctx, prepared.Alternates)
		for _, r := range append([]core.Release{prepared.Release}, prepared.Alternates...) {
			known = withRelease(known, r)
		}
	}
	for _, r := range pass.localFiles {
		known = withRelease(known, r)
	}
	if len(known) > 0 {
		ctx := core.WithLocalResponse(pass.ctx)
		usenetFirst := pass.route != nil && !pass.route.only
		if usenetFirst {
			ctx = context.WithValue(ctx, usenetRoutingKey{}, (*usenetRouting)(nil))
		}
		// These rows are not part of this Play's decision, so they keep their own trace.
		var trace Trace
		ranked, _, err := s.rankCandidatesLocal(ctx, pass.req, pass.search, pass.profile, known, &trace, "", false)
		if err != nil {
			ranked = nil
		}
		for i := range ranked {
			ranked[i].trace = -1
		}
		groups := [][]candidate{ranked}
		if usenetFirst {
			groups = make([][]candidate, 2)
			for _, c := range ranked {
				if protocolOf(c.rel) == core.ProtocolUsenet || c.rel.GrantedLocalFile() {
					groups[0] = append(groups[0], c)
				} else {
					groups[1] = append(groups[1], c)
				}
			}
		}
		var backups []core.Release
		for _, group := range groups {
			pass.addBackups(res, saved, group)
			backups = append(backups, res.Alternates...)
		}
		res.Alternates = backups[:min(len(backups), s.maxCandidates())]
	}
	// prepareSearch has not run yet, so read the recheck mark from the context.
	recheck, _ := pass.ctx.Value(playProbeRecheckKey{}).(bool)
	if len(res.Alternates) == 0 && !recheck && playbackSearch(pass.ctx) && !pass.req.PreferredOnly &&
		!core.DiscNavigation(pass.ctx) && !channelAvailabilityCheck(pass.ctx) {
		s.startSearchRefill(pass.title, pass.search, core.IndexerPurposePlayback)
	}
}

// savedSeriesChecks follows the checks of a saved series version. It leaves
// their number and their time limits alone.
type savedSeriesChecks struct {
	stages  *autoPlayChecks       // background stages, to stop those that lose
	waiting func(int, validation) // a copy is ready but held back for a better one
}

type savedSeriesKey struct{}

// tieGrace lets a saved version that finishes with another copy count as first.
const tieGrace = 10 * time.Millisecond

// checkSavedSeries gives the saved series version a head start, then checks
// Auto's leaders beside it. The head start is healthHedgeDelay: a quarter more
// than a good start usually takes for that source on this server. The saved
// version plays if it is ready no later than one of them. Otherwise the pass
// continues in Auto's order with the ready copy first and the saved ones last.
func (pass *resolvePass) checkSavedSeries(matched []candidate) (int, []byte, error) {
	s := pass.s
	pass.seriesTried = true
	saved := func(c candidate) bool {
		return slices.ContainsFunc(matched, func(m candidate) bool { return m.rel.ID == c.rel.ID })
	}
	var leaders []int
	for i, c := range pass.candidates {
		if pass.choiceFailed && c.rel.ID == pass.titleChoice.Release.ID {
			continue // it had its extra try
		}
		if len(leaders) < 2 && !saved(c) && !c.rel.OpensOnDemand() && !c.fallback && !c.belowScore {
			leaders = append(leaders, i)
		}
	}
	// Playback carries an audio search on most Auto plays. Only one that has
	// started counting opens needs every check to run alone.
	if len(leaders) == 0 || !core.ExplicitPlay(pass.ctx) || !playbackSearch(pass.ctx) || pass.req.PreferredOnly || core.IsSpeculative(pass.ctx) ||
		core.PlaybackAudioSearch(pass.ctx).Remaining() >= 0 || core.DiscNavigation(pass.ctx) || channelAvailabilityCheck(pass.ctx) {
		return s.validateCandidates(pass.ctx, matched, &pass.trace, 0)
	}
	started, headStart := time.Now(), s.healthHedgeDelay(matched[0].rel)
	ctx, overtake := context.WithCancel(pass.ctx)
	defer overtake()
	// Checks that ran while indexers answered are used, not repeated.
	pass.early.attach(matched)
	pass.early.attach(pass.candidates)
	if pass.playChecks == nil {
		pass.playChecks = &autoPlayChecks{slots: make(chan struct{}, coldPlayCheckWidth(pass.config.HealthRace))}
	}
	besideCtx := context.WithValue(pass.ctx, autoPlayChecksKey{}, pass.playChecks)
	pass.besideSeries = make(map[string]*candidateCheck, len(leaders)+len(matched))
	for _, c := range matched {
		if c.prepared != nil {
			pass.besideSeries[c.rel.ID] = c.prepared
		}
	}
	ready := make(chan string, len(leaders))
	for _, i := range leaders {
		id, check := pass.candidates[i].rel.ID, pass.candidates[i].prepared
		if check == nil {
			check = pass.checks.startAfter(besideCtx, s, pass.candidates[i].rel, headStart)
		}
		check.besideSaved = true
		pass.besideSeries[id] = check
		go func() {
			select {
			case <-check.done:
			case <-ctx.Done():
				return
			}
			if !check.result.healthy || check.result.err != nil {
				return
			}
			wait := time.NewTimer(time.Until(started.Add(headStart)))
			defer wait.Stop()
			select {
			case <-wait.C:
				ready <- id
			case <-ctx.Done():
			}
		}()
	}
	var stages autoPlayChecks // of the saved copies
	type outcome struct {
		index   int
		payload []byte
		err     error
	}
	// Of several saved copies, one can be ready but held back for a better
	// one that is still checked. It counts as ready.
	held, heldCheck := -1, validation{}
	savedCtx := context.WithValue(ctx, savedSeriesKey{}, &savedSeriesChecks{
		stages: &stages,
		waiting: func(i int, v validation) {
			if held < 0 || i < held {
				held, heldCheck = i, v
			}
		},
	})
	settled := make(chan outcome, 1)
	go func() {
		i, payload, err := s.validateCandidates(savedCtx, matched, &pass.trace, 0)
		settled <- outcome{i, payload, err}
	}()
	var out outcome
	defer func() {
		var winner *core.StagedHealth
		if out.err == nil && out.index >= 0 {
			winner = pass.trace.Candidates[matched[out.index].trace].stagedHealth
		}
		stages.cancelLosingStages(winner)
	}()
	first := ""
	select {
	case out = <-settled:
	case first = <-ready:
		tie := time.NewTimer(tieGrace)
		defer tie.Stop()
		select {
		case out = <-settled:
		case <-tie.C:
			overtake()
			if out = <-settled; (out.err != nil || out.index < 0) && held >= 0 {
				out = outcome{index: held, payload: heldCheck.nzb}
				s.noteWinner(pass.ctx, matched[held], heldCheck)
			}
		}
		// Of several ready copies, take the one Auto ranks first.
		others := map[string]bool{first: true}
		for len(ready) > 0 {
			others[<-ready] = true
		}
		for _, i := range leaders {
			if id := pass.candidates[i].rel.ID; others[id] {
				first = id
				break
			}
		}
	}
	if out.err == nil && out.index >= 0 {
		return out.index, out.payload, nil
	}
	if first != "" && pass.ctx.Err() == nil {
		var lead, rest, last []candidate
		for _, c := range pass.candidates {
			switch {
			case c.rel.ID == first:
				lead = append(lead, c)
			case saved(c):
				last = append(last, c)
			default:
				rest = append(rest, c)
			}
		}
		pass.candidates = slices.Concat(lead, rest, last)
	}
	return -1, nil, out.err
}
