package resolver

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/clientreg"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// versionSlot names a configured choice, not a discovered release. Its encoded
// selector is stable across cache fills and is revalidated at admission.
type versionSlot core.VersionSlotSelector

func (v versionSlot) id() string {
	return core.VersionSlotSelector(v).ID()
}

func parseVersionSlot(id string) (versionSlot, bool) {
	slot, ok := core.ParseVersionSlotSelector(id)
	return versionSlot(slot), ok
}

func (v versionSlot) matchesResolution(info core.ReleaseInfo) bool {
	tier := info.ResolutionTier()
	if v.Height == 480 {
		return tier > 0 && tier < 720
	}
	return tier == v.Height
}

func (v versionSlot) placeholderHeight(profile core.QualityProfile) int {
	height := v.Height
	if height == 0 {
		height = profile.MaxHeight
	}
	if height <= 0 {
		height = 1080
	}
	return height
}

// VersionSlots describes the owner's menu without searching or resolving media.
// Cached release facts can label and order the choices for the requesting
// device. Only the normal admission path opens a selected slot.
func (s *Service) VersionSlots(ctx context.Context, req core.ResolveRequest, limit int, labels bool) (versions []core.ReleaseVariant, err error) {
	defer func() {
		if err != nil {
			return
		}
		if labels && req.ResumePlayback {
			s.presentResumeAuto(ctx, req, versions)
		}
		if !s.resolverCfg().OneVersionPerResolution {
			versions = s.withMoreVersions(ctx, req, versions)
		}
		if labels {
			versions = s.presentResolvedAuto(ctx, req, versions)
			if positionalMenu(req) {
				for j := range versions {
					v := &versions[j]
					if v.Release.ID != "" && !strings.HasPrefix(v.Release.ID, core.VersionSelectorPrefix) {
						v.Availability, v.AvailabilityNote = s.promoteVaultVersionAvailability(req, v.Release, v.Availability, v.AvailabilityNote)
					}
				}
				if !s.resolverCfg().OneVersionPerResolution {
					versions = dedupeVersionSlots(versions, true)
				}
			}
			versions = labelEditionAuto(versions, positionalMenu(req))
		} else {
			versions = limitVersions(versions, limit)
		}
		if req.Client.Protocol == "plex" {
			versions = withoutUnfilledAlternativeSlots(versions)
			if clientreg.AndroidMobile(req.Client) {
				versions = withoutTierlessChoices(versions)
			}
		}
	}()
	ctx = catalog.WithEpisodeTitleReads(ctx)
	ctx = withAlternateTVDBLookupBudget(ctx)
	req = s.withClientDeliveryBudget(req)
	if !labels {
		cached := s.filterCachedLocalVariants(ctx, req, s.cachedSlotMenu(ctx, req, limit))
		if len(cached) == 0 {
			// A Plex app gets the positional layout's certain part: Auto
			// and the fixed rows, as a cold detail read lists them.
			return s.versionSlots(ctx, req, limit, false)
		}
		s.refreshSlotProbes(ctx, cached)
		refreshCachedAudio(req.Title, cached)
		if s.resolverCfg().LanguageVersions {
			return cached, nil
		}
		plex := positionalMenu(req)
		slots, err := s.versionSlots(ctx, req, limit, false)
		search, complete := s.searchEntry(searchCacheKey(s.titleSearchRequest(req.Title)))
		if complete && search.completeForVersionSlots() {
			slots = slices.DeleteFunc(slots, func(slot core.ReleaseVariant) bool {
				return !slot.Auto && !slices.ContainsFunc(cached, func(v core.ReleaseVariant) bool { return v.ID == slot.ID })
			})
		}
		for j := range slots {
			for _, version := range cached {
				if slots[j].ID != version.ID || version.Release.ID == "" || version.Release.ID == version.ID {
					continue
				}
				if req.Client.Protocol == "plex" && clientreg.AndroidMobile(req.Client) {
					// The search card shows only Auto. Keep its cached release
					// and facts together, just as on the full version menu.
					slots[j] = version
					break
				}
				plexSlot := req.Client.Protocol == "plex" && !slots[j].Auto
				if plexSlot {
					version.Info = version.DisplayMedia(req.Title.Runtime)
					// Carry the source rate separately from the slot's planning facts.
					slots[j].CachedDisplayBitrateKbps = version.Info.BitrateKbps
					slots[j].Label = version.Label
				}
				if version.Info.HasPlayableMedia() {
					slots[j].Info = version.Info
				}
				break
			}
		}
		if plex {
			// The detail snapshot is already in the one positional layout.
			// List every row behind the fixed ones as it does, in its order.
			for _, version := range cached {
				if !version.Auto && !slices.ContainsFunc(slots, func(v core.ReleaseVariant) bool { return v.ID == version.ID }) {
					slots = append(slots, version)
				}
			}
			return slots, err
		}
		return appendCachedEditionVersions(slots, cached, false), err
	}
	if labels && core.LocalResponse(ctx) {
		if req.Title == nil {
			return nil, fmt.Errorf("resolver: nil title")
		}
		key, err := s.detailVariantKey(req, limit, true)
		if err != nil {
			return nil, err
		}
		searchExpires := s.detailSearchExpiry(ctx, req)
		versions, fresh, err := s.detailVariantRead(ctx, req, limit, key, searchExpires)
		if err != nil {
			return versions, err
		}
		versions = s.filterCachedLocalVariants(ctx, req, versions)
		if positionalMenu(req) {
			if len(versions) == 0 || (!fresh && !s.detailSnapshotCurrent(key, searchExpires)) {
				// A stable menu gets the same layout on every read. A snapshot
				// of the same release set lists the same rows however old
				// it is (the worker refreshes its labels in the background);
				// only a read without one builds the menu here, locally.
				versions, err = s.positionalLocalMenu(ctx, req, limit, key, searchExpires)
				if err != nil {
					return versions, err
				}
			}
		} else if core.ColdDetail(ctx, req.Title.Key) {
			entry, found := s.searchEntry(searchCacheKey(s.titleSearchRequest(req.Title)))
			searchWarm := found && entry.completeForVersionSlots()
			if !fresh || len(versions) == 0 || versions[0].Release.ID == versions[0].ID {
				// The already-cached search or a native local file can supply tracks
				// before a background version snapshot exists. Plugin ranking remains
				// off the read path.
				results := slices.Clone(entry.results)
				for _, r := range s.nativeLocalFilesFor(ctx, req) {
					results = withRelease(results, r)
				}
				// A remembered or played source can be ranked even if the
				// search cache is empty. Keep plugin ranking off this path.
				if searchWarm || len(results) > 0 || req.PlayedRelease != "" ||
					s.viewerTitleChoiceForResolve(ctx, req, nil) != nil {
					dec := decideProfile(s.qualityCfg(), req.Client, req.User, titleTarget(req.Title, s.membershipFor(ctx, req.Title)))
					if !usesPluginRanking(dec.profile) {
						if cached, err := s.versionSlotsWithSavedResults(ctx, req, limit, true, results, nil, searchWarm); err == nil && len(cached) > 0 {
							if searchWarm {
								cached = s.cacheDetailVariantsAt(key, req, cached, searchExpires)
							}
							versions = s.filterCachedLocalVariants(ctx, req, cached)
						}
					}
				}
			}
			if searchWarm && len(entry.results) == 0 {
				// A completed empty search is authoritative for unfilled slots,
				// even if a concurrent menu snapshot already has a concrete Auto.
				if len(versions) == 0 {
					versions, err = s.versionSlotsWithResults(ctx, req, limit, false, nil, true)
					if err != nil {
						return versions, err
					}
				}
				versions = withoutUnfilledVersionSlots(versions)
			}
		}
		// Establish the configured selectors even when discovery has published
		// a disc offer before the detail worker has published its snapshot.
		if len(versions) == 0 && !positionalMenu(req) {
			versions, err = s.versionSlots(ctx, req, limit, false)
			if err != nil {
				return versions, err
			}
		}
		if req.Title != nil && req.Client.Protocol == "vela" && !req.Client.Download {
			versions = mergeDiscVariants(versions, s.currentDiscVariants(ctx, req, limit))
			versions = s.retainDiscVariants(ctx, req, limit, versions)
		}
		// The provider's cache verdict can change while the ranked menu is cached.
		for j := range versions {
			v := &versions[j]
			if v.Release.Protocol == core.ProtocolTorrent || v.DiscFormat != "" {
				v.Availability, v.AvailabilityNote = s.classifyVariantAvailability(ctx, req.Title.Key, v.Release, false, true)
			} else if positionalMenu(req) {
				v.Availability, v.AvailabilityNote = s.promoteVaultVersionAvailability(req, v.Release, v.Availability, v.AvailabilityNote)
			}
		}
		if positionalMenu(req) {
			s.refreshSlotProbes(ctx, versions)
		}
		refreshCachedAudio(req.Title, versions)
		return versions, nil
	}
	versions, _, err = s.evalVersionSlots(ctx, req, limit, labels, true)
	return versions, err
}

func (s *Service) refreshSlotProbes(ctx context.Context, versions []core.ReleaseVariant) {
	for j := range versions {
		v := &versions[j]
		if !v.Info.Estimated || v.Release.ID == "" || (v.Release.ID == v.ID && !v.EditionSlot) {
			continue
		}
		if info, ok := s.probedMediaIn(ctx, v.Release); ok {
			if lang := core.VersionSlotLanguage(v.ID); lang != "" {
				info = releasepolicy.MarkDefaultAudioLanguage(info, lang)
			}
			v.Info = info
		}
	}
}

func withoutUnfilledVersionSlots(versions []core.ReleaseVariant) []core.ReleaseVariant {
	return slices.DeleteFunc(versions, func(v core.ReleaseVariant) bool {
		return !v.Auto && core.IsExplicitVersionSlotSelector(v.ID) && v.Release.ID == v.ID
	})
}

// withoutUnfilledAlternativeSlots drops same-quality alternatives that no
// release fills for this client. Such a slot names neither a resolution tier
// nor a file, so a Plex app can show it only as an empty "Version" row. Plex
// apps also rank and probe each listed Media on their own, and a probe of the
// empty slot starts a fresh search under this client's limits. The slot comes
// back once a ranked release fills it. The resolver's internal menu snapshots
// keep the selector so a later fill can be retained.
func withoutUnfilledAlternativeSlots(versions []core.ReleaseVariant) []core.ReleaseVariant {
	return slices.DeleteFunc(versions, func(v core.ReleaseVariant) bool {
		if v.Auto || (v.Release.ID != "" && v.Release.ID != v.ID) {
			return false
		}
		slot, ok := parseVersionSlot(v.ID)
		return ok && slot.Kind == "alternative"
	})
}

// withoutTierlessChoices drops listed choices other than Auto that no
// release fills and that name no resolution tier, such as the on-demand
// "More versions" entry that follows a local file. Plex for Android (Mobile)
// chooses the Media for a plain Watch on its own, by its facts, and sends it
// like a pick. Such a choice has no resolution or rate, so the app chose it
// over Auto: a title with a local file skipped that file and searched for a
// streaming copy instead (#1706). The choice is listed once a release fills
// it. Cold tier choices keep their tier and planning rate.
func withoutTierlessChoices(versions []core.ReleaseVariant) []core.ReleaseVariant {
	return slices.DeleteFunc(versions, func(v core.ReleaseVariant) bool {
		return !v.Auto && strings.HasPrefix(v.ID, core.VersionSelectorPrefix) && v.Release.Info.Height == 0 &&
			(v.Release.ID == "" || strings.HasPrefix(v.Release.ID, core.VersionSelectorPrefix))
	})
}

// presentResumeAuto binds the default action to the source playback will
// reopen. Owner pins and remembered choices still take precedence.
func (s *Service) presentResumeAuto(ctx context.Context, req core.ResolveRequest, versions []core.ReleaseVariant) {
	if len(versions) == 0 || !versions[0].Auto || req.Title == nil || req.Client.Download {
		return
	}
	auto := &versions[0]
	if auto.Pinned || auto.Remembered {
		return
	}
	rel, ok := s.playedReleaseForSlots(req)
	if !ok || s.VersionSourceUnavailable(req.Title.Key, rel) {
		return
	}
	if auto.Release.ID != rel.ID {
		auto.Release = rel
		auto.EditionSlot = false
		auto.Edition = rel.Info.Edition
		auto.AboveProfileLimit = false
		if info, ok := s.probedMediaIn(ctx, rel); ok {
			auto.Info = info
		} else {
			auto.Info = estimateVariantInfo(req.Title, rel, nil)
		}
		if !auto.FixedLabel {
			auto.Label = releaseparse.WithStereoLabel(variantLabel(rel, "auto"), releaseparse.StereoLayout(rel, "", auto.Info))
		}
	}
	auto.Availability, auto.AvailabilityNote = core.VersionInstant, ""
	auto.AutoSelectionReason = core.AutoResumeSource
}

func (s *Service) currentDiscVariants(ctx context.Context, req core.ResolveRequest, limit int) []core.ReleaseVariant {
	key := searchCacheKey(s.titleSearchRequest(req.Title))
	results, _ := s.peekSearchCache(key)
	seen := make(map[string]bool, len(results))
	for _, r := range results {
		seen[r.ID] = true
	}
	for _, r := range s.peekLiveSearch(key) {
		if !seen[r.ID] {
			results = append(results, r)
		}
	}
	results = slices.DeleteFunc(results, func(r core.Release) bool {
		return releaseparse.DiscBackupFormat(r.Name) == ""
	})
	if len(results) == 0 {
		return nil
	}
	versions, err := s.versionSlotsWithResults(ctx, req, limit, true, results, true)
	if err != nil {
		return nil
	}
	return versions
}

// Keep the concrete copies already published for this title across short-lived
// search snapshots. A remembered descriptor still goes through current policy.
func (s *Service) retainDiscVariants(ctx context.Context, req core.ResolveRequest, limit int, versions []core.ReleaseVariant) []core.ReleaseVariant {
	key := req.Title.Key
	s.con.mu.Lock()
	if s.con.discOffers == nil {
		s.con.discOffers = lru.New(lru.Options[core.RatingKey, []core.Release]{MaxEntries: 4096})
	}
	remembered, _ := s.con.discOffers.Get(key)
	next := slices.Clone(remembered)
	for _, v := range versions {
		if v.DiscFormat == "" || v.Release.ID == "" {
			continue
		}
		if idx := slices.IndexFunc(next, func(r core.Release) bool { return r.ID == v.Release.ID }); idx >= 0 {
			next[idx] = v.Release
		} else {
			next = append(next, v.Release)
		}
	}
	if len(next) > 0 {
		s.con.discOffers.Add(key, next[max(0, len(next)-24):])
	}
	s.con.mu.Unlock()

	// Re-evaluate only the copies omitted by the current search.
	for _, rel := range remembered {
		if slices.ContainsFunc(versions, func(v core.ReleaseVariant) bool { return v.Release.ID == rel.ID && v.DiscFormat != "" }) {
			continue
		}
		offers, err := s.versionSlotsWithResults(ctx, req, limit, true, []core.Release{rel}, true)
		if err != nil {
			continue
		}
		previousLen := len(versions)
		versions = mergeDiscVariants(versions, offers)
		if len(versions) == previousLen {
			availability, note := s.classifyVariantAvailability(ctx, key, rel, false, true)
			if availability == core.VersionUnavailable {
				versions = append(versions, core.ReleaseVariant{
					ID: rel.ID, Release: rel, DiscFormat: releaseparse.DiscBackupFormat(rel.Name),
					Info: estimateVariantInfo(req.Title, rel, nil), Availability: availability, AvailabilityNote: note,
				})
			}
		}
	}
	// Search batches can rerank the same copies. Preserve publication order
	// for disc rows, leaving ordinary playback slots in their original order.
	order := make(map[string]int, len(next))
	for idx, rel := range next {
		order[rel.ID] = idx
	}
	var rows []core.ReleaseVariant
	for _, version := range versions {
		if version.DiscFormat != "" {
			rows = append(rows, version)
		}
	}
	slices.SortStableFunc(rows, func(a, b core.ReleaseVariant) int {
		return order[a.Release.ID] - order[b.Release.ID]
	})
	for idx := range versions {
		if versions[idx].DiscFormat != "" {
			versions[idx] = rows[0]
			rows = rows[1:]
		}
	}
	return versions
}

// CachedDiscVariants projects published disc offers and the viewer's observed
// copy on calendar cards. The exact version goes through normal admission
// when opened. Rendering the calendar does not rebuild each title's menu.
func (s *Service) CachedDiscVariants(ctx context.Context, observed map[core.RatingKey]core.ReleaseVariant) map[core.RatingKey][]core.ReleaseVariant {
	out := make(map[core.RatingKey][]core.ReleaseVariant, len(observed))
	var ids []string
	s.con.mu.Lock()
	for key, copy := range observed {
		var offers []core.Release
		if s.con.discOffers != nil {
			offers, _ = s.con.discOffers.Get(key)
		}
		for _, release := range offers {
			format := releaseparse.DiscBackupFormat(release.Name)
			if release.ID == copy.Release.ID {
				format = copy.DiscFormat
			}
			if format != "" {
				ids = append(ids, release.ID)
				out[key] = append(out[key], core.ReleaseVariant{Release: release, DiscFormat: format})
			}
		}
		if !slices.ContainsFunc(out[key], func(v core.ReleaseVariant) bool { return v.Release.ID == copy.Release.ID }) {
			ids = append(ids, copy.Release.ID)
			out[key] = append(out[key], copy)
		}
	}
	s.con.mu.Unlock()
	verified := s.verifiedAmong(ctx, ids)
	for key, offers := range out {
		for i := range offers {
			v := &offers[i]
			v.Availability, v.AvailabilityNote = s.classifyVariantAvailabilityWithVerification(key, v.Release, false, true, func() bool {
				return verified[v.Release.ID]
			})
		}
	}
	return out
}

func (s *Service) listedDiscRelease(item core.RatingKey, id string) (core.Release, bool) {
	s.con.mu.Lock()
	defer s.con.mu.Unlock()
	if s.con.discOffers != nil {
		offers, _ := s.con.discOffers.Get(item)
		for _, rel := range offers {
			if rel.ID == id {
				return rel, true
			}
		}
	}
	return core.Release{}, false
}

func mergeDiscVariants(base, current []core.ReleaseVariant) []core.ReleaseVariant {
	seen := make(map[string]bool, len(base))
	for _, v := range base {
		if v.DiscFormat != "" {
			seen[v.Release.ID] = true
		}
	}
	out := append([]core.ReleaseVariant(nil), base...)
	for _, v := range current {
		if v.DiscFormat == "" || v.Release.ID == "" || seen[v.Release.ID] {
			continue
		}
		seen[v.Release.ID] = true
		out = append(out, v)
	}
	return out
}

func (s *Service) playedReleaseForSlots(req core.ResolveRequest) (core.Release, bool) {
	if req.PlayedRelease == "" {
		return core.Release{}, false
	}
	var rel core.Release
	var ok bool
	if req.PlayedReleaseRecord != nil && req.PlayedReleaseRecord.ID == req.PlayedRelease {
		rel, ok = *req.PlayedReleaseRecord, true
	} else {
		rel, ok = s.LookupRelease(req.PlayedRelease)
	}
	if !ok || rel.ID == "" || s.isBadRelease(rel) || (req.Title != nil && s.rejectedFor(req.Title.Key, rel)) {
		return core.Release{}, false
	}
	return rel, true
}

func (s *Service) versionSlots(ctx context.Context, req core.ResolveRequest, limit int, labels bool) ([]core.ReleaseVariant, error) {
	versions, _, err := s.evalVersionSlots(ctx, req, limit, labels, false)
	return versions, err
}

func (s *Service) evalVersionSlots(ctx context.Context, req core.ResolveRequest, limit int, labels, allowLive bool) ([]core.ReleaseVariant, bool, error) {
	if req.Title == nil {
		return nil, false, fmt.Errorf("resolver: nil title")
	}
	// Local/plugin/extra sources own their version contracts and do not
	// admit indexer-backed logical selectors through this resolver.
	if kind := req.Title.Key.Kind(); kind != core.KindMovie && kind != core.KindEpisode {
		return nil, false, nil
	}
	var results []core.Release
	searchWarm := false
	completeEmpty := false
	partialLive := false
	var menuKey [32]byte
	var keyErr error
	var searchExpires time.Time
	positional := positionalMenu(req)
	if labels {
		search := s.titleSearchRequest(req.Title)
		if allowLive {
			menuKey, keyErr = s.detailVariantKey(req, limit, true)
			if positional {
				searchExpires = s.detailSearchExpiry(ctx, req)
			}
		}
		key := searchCacheKey(search)
		entry, ok := s.searchEntry(key)
		var live []core.Release
		if (!ok || !entry.completeForVersionSlots()) && allowLive {
			live = s.peekLiveSearch(key)
			// The search publishes its cache entry before retiring the live
			// search. Recheck after sampling live so that a refill finishing
			// between the two reads cannot look like a cold search.
			entry, ok = s.searchEntry(key)
		}
		if ok {
			results = slices.Clone(entry.results)
			searchWarm = entry.completeForVersionSlots()
			if searchWarm {
				if !positional {
					searchExpires = entry.expires
				}
				completeEmpty = len(entry.results) == 0
			} else {
				partialLive = true
			}
		}
		if !searchWarm && len(live) > 0 {
			results = append(live, novelReleases(live, results)...)
			partialLive = true
		}
		if positional && !req.Client.Download {
			// A local playback hit can leave indexer discovery cold or partial.
			// Keep verified Usenet copies selectable from their vault records.
			results = s.withVaultVersionSources(ctx, req.Title, results)
		}
	}
	versions, err := s.versionSlotsWithResults(ctx, req, limit, labels, results, searchWarm)
	// A positional menu is built from the release set, never from a search
	// in progress: it is as cacheable as any other read.
	cacheable := !partialLive || positional && !probeCandidates(ctx)
	if allowLive && labels && keyErr == nil && err == nil && len(versions) > 0 && cacheable {
		versions = s.cacheDetailVariantsAt(menuKey, req, versions, searchExpires)
		if completeEmpty {
			// The retained menu may supply a concrete Auto or other releases.
			// Placeholders still need to reflect this completed search.
			versions = withoutUnfilledVersionSlots(versions)
		}
	}
	return versions, partialLive, err
}

// positionalLocalMenu builds a stable detail menu locally, exactly as the
// detail worker builds its snapshot: rows from the title's release set,
// Auto from the set, vault copies, saved copies, the pin and the viewer's
// history. stamp is the set's state the menu is built from
// (detailSearchExpiry). Before the set is known Auto is listed alone.
func (s *Service) positionalLocalMenu(ctx context.Context, req core.ResolveRequest, limit int, key [32]byte, stamp time.Time) ([]core.ReleaseVariant, error) {
	entry, found := s.searchEntry(searchCacheKey(s.titleSearchRequest(req.Title)))
	searchWarm := found && entry.completeForVersionSlots()
	var results []core.Release
	if found {
		results = slices.Clone(entry.results)
	}
	if !req.Client.Download {
		results = s.withVaultVersionSources(ctx, req.Title, results)
	}
	versions, err := s.versionSlotsWithResults(ctx, req, limit, true, results, searchWarm)
	if err != nil || len(versions) == 0 {
		return versions, err
	}
	versions = s.cacheDetailVariantsAt(key, req, versions, stamp)
	return s.filterCachedLocalVariants(ctx, req, versions), nil
}

func (s *Service) versionSlotsWithResults(ctx context.Context, req core.ResolveRequest, limit int, labels bool, results []core.Release, searchWarm bool) ([]core.ReleaseVariant, error) {
	var saved []core.Release
	if labels {
		saved = s.savedVersionSources(ctx, req)
	}
	return s.versionSlotsWithSavedResults(ctx, req, limit, labels, results, saved, searchWarm)
}

// positionalSlotOffer binds a positional (Plex) menu's configured selector
// to the file the menu lists for it, when the request carries no offer (a
// Part that reached a node without the issued list, an older client, or a
// play after a restart). The menu is a function of the title's release set
// (positional_menu.go), so the same rows come from the detail snapshot, or
// are rebuilt from the stored set: admission opens the file the menu named,
// exactly as an issued offer would, and fails over to equivalent copies
// only. Without a known set the row gets no offer, and admission fills it
// from the set its own search builds, by the same rule. Resolve runs this
// once per play, not once per pass.
func (s *Service) positionalSlotOffer(ctx context.Context, req core.ResolveRequest) context.Context {
	if req.Title == nil || req.Client.Protocol != "plex" || !core.IsExplicitVersionSlotSelector(req.Prefer) ||
		core.PlaybackVersionOffer(ctx, req.Prefer).ID != "" {
		return ctx
	}
	menuReq := menuRequest(req)
	versions := s.cachedSlotMenu(context.Background(), menuReq, core.MaxVariants)
	if len(versions) == 0 {
		// The row's file by the menu's own rule, from the memoized pool:
		// no ranking of the set on the play path.
		slot, ok := parseVersionSlot(req.Prefer)
		if !ok {
			return ctx
		}
		pool, profile, plan, picks := s.positionalRows(ctx, menuReq)
		if !pool.known {
			return ctx
		}
		i := slices.Index(plan, slot)
		if i <= 0 || i >= len(picks) || picks[i].ID == "" {
			return ctx
		}
		rel := pool.offered(picks[i])
		info, ok := s.probedMediaIn(ctx, rel)
		if !ok {
			info = estimateVariantInfo(req.Title, sizedForEpisode(rel), wantedAudio(profile, req.User, s.catalogLanguage()))
		}
		v := core.ReleaseVariant{ID: req.Prefer, Label: slotLabel(slot), Release: rel, Info: info}
		return core.WithVersionVariantOffer(ctx, req.Prefer, v, core.VersionSlotLanguage(v.ID))
	}
	for _, v := range versions {
		if v.Auto || v.ID != req.Prefer || v.Release.ID == "" || strings.HasPrefix(v.Release.ID, core.VersionSelectorPrefix) {
			continue
		}
		return core.WithVersionVariantOffer(ctx, req.Prefer, v, core.VersionSlotLanguage(v.ID))
	}
	return ctx
}

// positionalRows is a positional menu's configured rows and their files
// (positionalMenuPicks over positionalMenuPool), as every read lists them.
func (s *Service) positionalRows(ctx context.Context, req core.ResolveRequest) (positionalPool, core.QualityProfile, []versionSlot, []core.Release) {
	dec := decideProfile(s.qualityCfg(), req.Client, req.User, titleTarget(req.Title, s.membershipFor(ctx, req.Title)))
	req.Client = dec.caps
	langs := s.languageVersionLanguages(dec.profile, req.User)
	entry, found := s.searchEntry(searchCacheKey(s.titleSearchRequest(req.Title)))
	pool := s.positionalMenuPool(ctx, req, dec.profile, langs, nil, found && entry.completeForVersionSlots())
	plan, picks := s.positionalMenuPicks(dec.profile, menuRequest(req), core.MaxVariants, langs, pool.rows, pool.anchor)
	return pool, dec.profile, plan, picks
}

func (s *Service) savedVersionSources(ctx context.Context, req core.ResolveRequest) []core.Release {
	if s.savedVersionCandidates == nil || req.Title == nil || !positionalMenu(req) ||
		req.Client.Download || req.StepAside || ctx.Err() != nil ||
		(req.Title.Key.Kind() != core.KindMovie && req.Title.Key.Kind() != core.KindEpisode) {
		return nil
	}
	return slices.DeleteFunc(s.savedVersionCandidates(ctx, req.Title), func(r core.Release) bool {
		return r.ID == "" || s.VersionSourceUnavailable(req.Title.Key, r)
	})
}

type savedVersionIDs map[string]bool

func (ids savedVersionIDs) has(r core.Release) bool {
	return ids[r.ID] || r.Target != nil && ids[r.Target.PackID]
}

func (s *Service) versionSlotsWithSavedResults(ctx context.Context, req core.ResolveRequest, limit int, labels bool, results, saved []core.Release, searchWarm bool) ([]core.ReleaseVariant, error) {
	if req.Title == nil {
		return nil, fmt.Errorf("resolver: nil title")
	}
	// Local/plugin/extra sources own their version contracts and do not
	// admit indexer-backed logical selectors through this resolver.
	if kind := req.Title.Key.Kind(); kind != core.KindMovie && kind != core.KindEpisode {
		return nil, nil
	}
	q := s.qualityCfg()
	dec := decideProfile(q, req.Client, req.User, titleTarget(req.Title, s.membershipFor(ctx, req.Title)))
	req.Client = dec.caps
	profile := dec.profile
	langVersions := s.languageVersionLanguages(profile, req.User)
	var candidates, strictCandidates []candidate
	var discCandidates []candidate
	var stereoCandidates []candidate
	var auto core.Release
	// anchor is the release the configured rows are filled against. A
	// positional (Plex) menu uses the first file of its stable order (the
	// owner's pin, if any), never the Auto being shown: Auto moves with the
	// viewer's remembered pick, the last Auto play and the resume source,
	// and a row filled relative to it would name another file once Auto
	// moved. Every Plex read, labelled or not, uses the positional layout.
	var anchor core.Release
	positional := positionalMenu(req)
	var pool positionalPool
	savedRows := false // the fixed rows show saved copies until a search ran
	var autoRemembered bool
	var autoReason core.AutoSelectionReason
	var titleVC *ViewerChoice
	ownerPin, hasOwnerPin := s.PinFor(req.Title.Key)
	if req.Client.Download {
		hasOwnerPin = false
	}
	savedIDs := make(savedVersionIDs, len(saved))
	if labels {
		for _, r := range saved {
			savedIDs[r.ID] = true
		}
		titleVC = s.viewerTitleChoiceForResolve(ctx, req, nil)
		showVC := s.viewerShowChoiceForResolve(req)
		playedRel, hasPlayed := s.playedReleaseForSlots(req)
		pinID := ""
		if hasOwnerPin {
			pinID = ownerPin.Release.ID
		}
		if positional {
			// A positional menu fills its rows from the title's
			// release set only (positional_menu.go, release_set.go): every
			// completed search's releases, the owner's pin and local files,
			// ranked from their descriptors. Saved and verified copies, the
			// viewer's remembered pick, the resume source, probes and health
			// never reach it: they move Auto only. Until a search for the
			// title has completed the set is not known, and Auto is listed
			// alone. A search still in progress fills the pool only to
			// choose which files to probe (#715).
			var live []core.Release
			if probeCandidates(ctx) && !searchWarm {
				live = results
			}
			pool = s.positionalMenuPool(ctx, req, profile, langVersions, live, searchWarm)
			if pool.listsEmptyRows && !pool.known && len(saved) > 0 {
				// A copy kept from before this title had a release set (an
				// earlier version of Ether stored none) stands in the row
				// of its resolution. The first search settles the rows.
				pool = s.positionalMenuPool(ctx, req, profile, langVersions, saved, false)
				pool.known, savedRows = false, true
			}
		}
		// all is every release Auto may present: the search (for a
		// positional menu with a known set, the set: it holds every
		// completed search's releases, bounded), vault copies, the saved
		// copies, the owner's pin and the viewer's history.
		all := slices.Clone(results)
		if positional && pool.known && len(pool.members) > 0 {
			all = slices.Clone(pool.members)
			for _, r := range results {
				if vault.KeyOf(r) != "" {
					all = withRelease(all, r)
				}
			}
		}
		for _, r := range saved {
			all = withRelease(all, r)
		}
		if hasOwnerPin {
			all = withRelease(all, ownerPin.Release)
		}
		var evidence []core.Release
		if titleVC != nil {
			all = withRelease(all, titleVC.Release)
		}
		if hasPlayed {
			all = withRelease(all, playedRel)
		}
		all = s.menuLocalFiles(ctx, req, all)
		if req.Client.Protocol == "vela" && !req.Client.Download && !s.resolverCfg().OneVersionPerResolution {
			// Disc navigation has its own offers, including discoveries
			// that arrived before a complete digital release set.
			discs := slices.DeleteFunc(slices.Clone(results), func(r core.Release) bool {
				return releaseparse.DiscBackupFormat(r.Name) == ""
			})
			for _, r := range all {
				if releaseparse.DiscBackupFormat(r.Name) != "" {
					discs = withRelease(discs, r)
				}
			}
			discCandidates = s.discMenuCandidates(ctx, req, profile, discs, pinID)
		}
		if !positional {
			evidence = all
		}
		sreq := s.cachedSearchRequest(req.Title)
		menuCtx, menuSreq := forVersionMenu(ctx), sreq
		if positional {
			// The same ranking whether or not a search is cached, and
			// whether the read is local or not.
			menuCtx, menuSreq = core.WithLocalResponse(menuCtx), s.titleSearchRequest(req.Title)
		}
		var clearCands, strictCands []candidate
		ranked := len(evidence) > 0 && !positional
		if positional {
			strictCands, strictCandidates, candidates = pool.strict, pool.strict, pool.rows
			stereoCandidates = pool.stereo
			anchor = pool.anchor
		}
		if ranked {
			cands, _, err := s.rankCandidatesLocal(menuCtx, req, menuSreq, profile, evidence, nil, pinID, true)
			ranked = err == nil
			if ranked {
				clearCands = clearIdentityVariants(cands)
				strictCands = pinFirst(s.menuAudioCandidates(ctx, clearCands, langVersions, req.Title), pinID)
				strictCandidates, candidates = strictCands, strictCands
				if s.resolverCfg().OfferHigherVersions {
					if relaxed, ok := relaxedVariantProfile(profile, req.Client); ok {
						if pool, _, e := s.rankCandidatesLocal(menuCtx, req, menuSreq, relaxed, evidence, nil, pinID, false); e == nil {
							clearPool := clearIdentityVariants(pool)
							candidates = pinFirst(s.menuAudioCandidates(ctx, clearPool, langVersions, req.Title), pinID)
						}
					}
				}
			} else {
				searchWarm = false
			}
		}
		autoClear, autoStrict := clearCands, strictCands
		if positional && len(all) > 0 {
			// Auto ranks everything it may present, viewer history and
			// saved copies included. It moves; the rows do not.
			cands, _, err := s.rankCandidatesLocal(forVersionMenu(ctx), req, sreq, profile, all, nil, pinID, true)
			if err == nil {
				autoClear = clearIdentityVariants(cands)
				autoStrict = pinFirst(s.menuAudioCandidates(ctx, autoClear, langVersions, req.Title), pinID)
				ranked = true
			}
		}
		if ranked {
			auto, autoRemembered = s.slotAutoWithSource(ctx, req, s.autoVersionCandidates(req.Client, profile, autoStrict), titleVC, showVC)
			if s.resolverCfg().SameQualityAlternatives > 0 {
				if selected := s.selectedSlotAuto(ctx, req, profile, autoClear); selected.ID != "" {
					autoRemembered = autoRemembered && selected.ID == auto.ID
					auto = selected
				}
			}
			if hasOwnerPin && ownerPin.Fallback && auto.ID != ownerPin.Release.ID {
				// The preference is not the eligible Auto winner, so it
				// is labelled like any other release.
				hasOwnerPin = false
			}
			if len(saved) > 0 && req.ResumePlayback && !autoRemembered && !hasOwnerPin && hasPlayed &&
				!s.VersionSourceUnavailable(req.Title.Key, playedRel) {
				// Fill the slots relative to the same copy that
				// presentResumeAuto will display.
				auto = playedRel
			}
			if !autoRemembered && !hasOwnerPin {
				if auto.ID != "" && auto.ID == req.PlayedRelease && req.Client.Protocol == "vela" && !core.IsExplicitVersionSlotSelector(req.PlayedSelector) {
					autoReason = core.AutoResumeSource
				} else if idx := slices.IndexFunc(autoStrict, func(c candidate) bool { return c.rel.ID == auto.ID }); idx >= 0 {
					autoReason = autoStrict[idx].autoReason
				}
			}
		}
	}
	if !positional {
		stereoCandidates, candidates = splitStereoCandidates(candidates)
		anchor = auto
	}
	// The remembered pick and an explicitly played slot bind their own slot
	// only where rows may follow Auto; a positional menu fills those slots
	// from the anchor like any other, so a resume does not refill them.
	pickVC := titleVC
	if positional {
		pickVC = nil
	}
	pickReq := req
	if positional {
		// The audio of the file being resumed or played is viewer history
		// too: which language rows count as covered comes from the anchor
		// and the other rows (slotPicksFromSaved), never from it.
		pickReq.PlayedRelease, pickReq.PlayedSelector, pickReq.PlayedReleaseRecord = "", "", nil
		pickReq.PresentedAudioLanguages = nil
	}
	var slots []versionSlot
	var picks []core.Release
	if positional {
		slots, picks = s.positionalMenuPicks(profile, pickReq, limit, langVersions, candidates, anchor)
	} else {
		slots, picks = s.menuSlotPicksFromSaved(ctx, profile, pickReq, limit, langVersions, candidates, anchor, pickVC, savedIDs)
	}
	out := make([]core.ReleaseVariant, 0, len(slots))
	wanted := wantedAudio(profile, req.User, s.catalogLanguage())
	onePerResolution := s.resolverCfg().OneVersionPerResolution
	videoOff, _ := s.transcodeSettingsFor(req.Client)
	webCopyOnly := videoOff && req.Client.Protocol == "plex" && strings.EqualFold(req.Client.Product, "Plex Web")
	anchorHeight := anchor.Info.ResolutionTier()
	slotVariant := func(i int, slot versionSlot, pick core.Release) core.ReleaseVariant {
		placeholder := pick.ID == ""
		height := slot.placeholderHeight(profile)
		if placeholder && slot.Kind == "alternative" && req.Client.Protocol == "plex" {
			// This selector has neither a named tier nor a backing file.
			// Cached menus keep it so a later fill can be retained;
			// VersionSlots never lists it to a Plex app.
			height = 0
		} else if placeholder && slot.Kind == "alternative" && anchor.Info.Height > 0 {
			height = anchor.Info.Height
		}
		label := slotLabel(slot)
		r := core.Release{ID: slot.id(), Name: label, Info: core.ReleaseInfo{Height: height}}
		var info core.MediaInfo
		if !placeholder {
			r = pick
			if positional && i != 0 {
				r = pool.offered(r)
			}
			if probed, ok := s.probedMediaIn(ctx, r); ok {
				info = probed
				if slot.Kind == "language" {
					info = releasepolicy.MarkDefaultAudioLanguage(info, slot.Language)
				}
				if r.Size <= 0 && info.Size > 0 {
					r.Size = info.Size
				}
			} else {
				slotWanted := wanted
				if slot.Kind == "language" {
					slotWanted = wantedForLanguage(wanted, slot.Language)
				}
				info = estimateVariantInfo(req.Title, sizedForEpisode(r), slotWanted)
			}
			kind := "alt"
			if i == 0 {
				kind = "auto"
			}
			if !onePerResolution {
				label = releaseparse.WithStereoLabel(variantLabel(r, kind), releaseparse.StereoLayout(r, "", info))
			}
		} else if i == 0 {
			// Cold Auto still needs the bootstrap tracks clients use before
			// admission. They do not name any known audio language (#624).
			r.Info.VideoCodec, r.Info.AudioCodec, r.Info.Source = "h264", "aac", core.SourceWEBDL
			info = estimateVariantInfo(req.Title, r, wanted)
			for j := range info.Streams {
				if info.Streams[j].Type == "audio" {
					info.Streams[j].Language = ""
				}
			}
		} else {
			// The slot's label describes a search target. Publishing its
			// target as file facts lets clients pick a fictitious source
			// over Auto. Keep the selector so an explicit pick can search.
			info = core.MediaInfo{Estimated: true, Duration: req.Title.Runtime}
			if height > 0 && req.Client.Protocol == "plex" && clientreg.AndroidMobile(req.Client) {
				// Use the slot's target tier for the cold picker rate.
				// The selector still has no file, container or tracks.
				info.BitrateKbps = typicalVariantKbps(height, "")
				info.SyntheticBitrate = true
			}
		}
		v := core.ReleaseVariant{ID: slot.id(), Label: label, FixedLabel: onePerResolution, Auto: i == 0, Edition: r.Info.Edition, Release: r, Info: info}
		if labels {
			v.Remembered = i == 0 && autoRemembered
			if i == 0 && !placeholder {
				v.AutoSelectionReason = autoReason
			}
			v.Pinned = hasOwnerPin && !placeholder && r.ID == ownerPin.Release.ID && (!ownerPin.Fallback || i == 0)
			if i != 0 && r.Protocol == core.ProtocolUsenet && savedIDs.has(r) {
				// A persisted health pass does not mean the bytes are ready
				// to play. Local payloads and vault copies keep their status.
				v.Availability, v.AvailabilityNote = s.classifyVariantAvailabilityWithVerification(req.Title.Key, r, false, searchWarm, func() bool { return false })
			} else {
				v.Availability, v.AvailabilityNote = s.classifyVariantAvailability(ctx, req.Title.Key, r, placeholder, searchWarm)
			}
			if !placeholder {
				v.Availability, v.AvailabilityNote = s.promoteVaultVersionAvailability(req, r, v.Availability, v.AvailabilityNote)
			}
		}
		return v
	}
	for i, slot := range slots {
		var pick core.Release
		if i < len(picks) {
			pick = picks[i]
		}
		// A compatible Auto result can leave an upper tier without a pick.
		// Keep the configured selector for Plex Web without inventing a file.
		keepUpperTier := slot.Ordinal == 0 && webCopyOnly && anchorHeight > 0 && slot.Height > anchorHeight
		unfilledOrdinalTier := labels && req.Client.Protocol == "plex" && slot.Kind == "tier" && slot.Ordinal > 0
		if positional {
			// Plex always lists the profile's resolution rows, so a title
			// nobody searched yet offers them and no row moves once a file
			// fills one (#1913). An empty one says only which resolution it
			// stands for; Play searches for it. Any other row has no
			// resolution of its own to name and is listed only while a file
			// fills it (#1730), as is every row for other clients.
			always := req.Client.Protocol == "plex" && fixedPositionalSlot(slot)
			if i != 0 && (pick.ID == "" || savedRows) && !always {
				continue
			}
		} else if i != 0 && pick.ID == "" && ((searchWarm && !keepUpperTier) || unfilledOrdinalTier) {
			continue
		}
		out = append(out, slotVariant(i, slot, pick))
	}
	if !onePerResolution {
		out = dedupeVersionSlots(out, positional)
	}
	out = s.includeVideoCopyVersion(ctx, req, candidates, out, wanted, limit)
	out = s.withEditionVersions(ctx, req, out, strictCandidates, candidates, profile, wanted, searchWarm, limit)
	if !onePerResolution && labels && req.Client.Protocol == "vela" && !req.Client.Download {
		seen := map[string]bool{}
		added := 0
		for _, candidate := range discCandidates {
			r := candidate.rel
			format := releaseparse.DiscBackupFormat(r.Name)
			if format == "" || seen[r.ID] || r.ID == "" {
				continue
			}
			seen[r.ID] = true
			info, ok := s.probedMediaIn(ctx, r)
			if !ok {
				info = estimateVariantInfo(req.Title, r, wanted)
			}
			availability, note := s.classifyVariantAvailability(ctx, req.Title.Key, r, false, searchWarm)
			out = append(out, core.ReleaseVariant{ID: r.ID, Label: releaseparse.WithStereoLabel(variantLabel(r, "alt"), releaseparse.StereoLayout(r, "", info)), Release: r, Info: info, DiscFormat: format, Availability: availability, AvailabilityNote: note})
			added++
			if added >= 6 {
				break
			}
		}
	}
	if !onePerResolution {
		out = s.appendStereoVersions(ctx, req, out, stereoCandidates, wanted, searchWarm)
	}
	if positional && len(out) > 0 && out[0].Auto && len(slots) > 0 {
		out = positionalLayout(out, pool.ranks, pool.leadingRow)
		if auto.ID != "" && (auto.ID != anchor.ID || auto.SelectedFileScope() != anchor.SelectedFileScope()) {
			// Every row was filled from the release set. Auto now shows the
			// release it presents; a row for that file stays where it is.
			out[0] = slotVariant(0, slots[0], auto)
			out = labelEditionAuto(out, true)
		}
	}
	for i := range out {
		v := &out[i]
		v.AboveProfileLimit = !v.Auto && profile.MaxHeight > 0 && v.Release.Info.Height > profile.MaxHeight
	}
	return out, nil
}

// dedupeVersionSlots keeps the first slot for each file, including a
// remembered or pinned pick that resolves to an already listed file.
func variantAvailabilityRank(a core.VersionAvailability) int {
	switch a {
	case core.VersionInstant:
		return 3
	case core.VersionCached:
		return 2
	case core.VersionFetch:
		return 1
	default:
		return 0
	}
}

func (s *Service) promoteVaultVersionAvailability(req core.ResolveRequest, rel core.Release, availability core.VersionAvailability, note string) (core.VersionAvailability, string) {
	if positionalMenu(req) && availability == core.VersionFetch &&
		rel.Protocol == core.ProtocolUsenet && vault.KeyOf(rel) != "" &&
		req.Title != nil && !s.VersionSourceUnavailable(req.Title.Key, rel) {
		return core.VersionCached, ""
	}
	return availability, note
}

func sameVersionSlotRole(a, b core.ReleaseVariant) bool {
	return a.DiscFormat == b.DiscFormat &&
		a.EditionSlot == b.EditionSlot &&
		(a.ID == core.VersionCopySelector) == (b.ID == core.VersionCopySelector) &&
		(a.ID == core.MoreVersionsSelector) == (b.ID == core.MoreVersionsSelector) &&
		core.VersionSlotLanguage(a.ID) == core.VersionSlotLanguage(b.ID) &&
		a.Release.SelectedFileScope() == b.Release.SelectedFileScope()
}

// keepAutoRows (a positional menu) never folds a row into Auto. Auto can
// move onto a listed file (a remembered pick, a resume source, the last Auto
// play); removing that file's row would move every row behind it.
func dedupeVersionSlots(in []core.ReleaseVariant, keepAutoRows bool) []core.ReleaseVariant {
	out := in[:0]
	for _, v := range in {
		if v.Release.ID != "" && !strings.HasPrefix(v.Release.ID, core.VersionSelectorPrefix) {
			at := slices.IndexFunc(out, func(prior core.ReleaseVariant) bool {
				return !(keepAutoRows && prior.Auto) &&
					prior.Release.ID != "" && !strings.HasPrefix(prior.Release.ID, core.VersionSelectorPrefix) &&
					sameVersionSlotRole(prior, v) &&
					sameReleaseFile(prior.Release, v.Release)
			})
			if at >= 0 {
				if variantAvailabilityRank(v.Availability) > variantAvailabilityRank(out[at].Availability) {
					out[at].Availability, out[at].AvailabilityNote = v.Availability, v.AvailabilityNote
				}
				continue
			}
		}
		out = append(out, v)
	}
	return out
}
func (s *Service) configuredSlots(profile core.QualityProfile, caps core.ClientCaps, limit int, languages []string) []versionSlot {
	if limit <= 0 || limit > core.MaxVariants {
		limit = core.MaxVariants
	}
	cfg := s.resolverCfg()
	alts := max(0, min(cfg.SameQualityAlternatives, maxAlternativesLimit))
	sources, perSource := cfg.SourceVersionPlan()
	slots := []versionSlot{{Kind: "auto"}}
	add := func(v versionSlot) {
		if len(slots) < limit {
			slots = append(slots, v)
		}
	}
	// Per-language versions sit right after Auto, ahead of alternatives
	// and offered tiers, like required source versions.
	addLanguages := func() {
		for _, lang := range languages {
			add(versionSlot{Kind: "language", Language: lang})
		}
	}
	if !cfg.OneVersionPerResolution && !cfg.AlternativesPerResolution && !perSource {
		addLanguages()
		for n := 0; n < alts; n++ {
			add(versionSlot{Kind: "alternative", Ordinal: n})
		}
		// Extra tier/cut choices require the owner's opt-in. Without it,
		// the menu is exactly Auto plus the configured alternatives.
		if cfg.OfferHigherVersions {
			for n := 0; n < maxTierVariants-1; n++ {
				add(versionSlot{Kind: "distinct", Ordinal: n})
			}
		}
		return slots
	}
	ceiling := profile.MaxHeight
	if cfg.OfferHigherVersions {
		if relaxed, ok := relaxedVariantProfile(profile, caps); ok {
			ceiling = relaxed.MaxHeight
		}
	}
	if ceiling <= 0 {
		ceiling = 2160
	}
	heights := []int{}
	for _, h := range []int{2160, 1080, 720} {
		if h <= ceiling {
			heights = append(heights, h)
		}
	}
	if cfg.OneVersionPerResolution {
		for _, h := range append(heights, 480) {
			add(versionSlot{Kind: "resolution", Height: h})
		}
		return slots
	}
	if len(heights) == 0 {
		heights = []int{min(480, ceiling)}
	}
	// Menu order is resolution first (4K, then 1080p, then 720p), each tier's
	// sources as Remux, Blu-ray, WEB, then the per-resolution alternatives.
	// Which choices fit the bounded menu is decided by priority: Required
	// source choices, then offered ones (higher resolutions first), then
	// alternatives. Filling source by source let six Remux and Blu-ray
	// choices take the whole menu before any WEB release (#309).
	var tiers, required, offered, extra []versionSlot
	for _, h := range heights {
		if !perSource {
			v := versionSlot{Kind: "tier", Height: h}
			tiers, offered = append(tiers, v), append(offered, v)
			continue
		}
		for _, class := range versionSourceClasses {
			v := versionSlot{Kind: "tier", Height: h, Source: class}
			switch sources.Mode(h, class) {
			case config.SourceVersionRequired:
				tiers, required = append(tiers, v), append(required, v)
			case config.SourceVersionOffer:
				tiers, offered = append(tiers, v), append(offered, v)
			}
		}
	}
	if cfg.AlternativesPerResolution {
		for n := 0; n < alts; n++ {
			for _, h := range heights {
				extra = append(extra, versionSlot{Kind: "tier", Height: h, Ordinal: n + 1})
			}
		}
	}
	// Room priority: required sources, then languages, then offered
	// sources and alternatives. Menu order still shows languages
	// right after Auto.
	var langSlots []versionSlot
	for _, lang := range languages {
		langSlots = append(langSlots, versionSlot{Kind: "language", Language: lang})
	}
	keep := map[versionSlot]bool{}
	room := limit - len(slots)
	for _, v := range slices.Concat(required, langSlots, offered, extra) {
		if len(keep) == room {
			break
		}
		keep[v] = true
	}
	for _, v := range langSlots {
		if keep[v] {
			add(v)
		}
	}
	for _, v := range slices.Concat(tiers, extra) {
		if keep[v] {
			add(v)
		}
	}
	return slots
}

// versionSourceClasses are the reservable source classes in menu order;
// sourceClass names them from the parsed release source.
var versionSourceClasses = []string{"remux", "disc", "web"}

func slotLabel(v versionSlot) string {
	switch v.Kind {
	case "auto":
		return "Auto"
	case "resolution":
		switch v.Height {
		case 2160:
			return "4K UHD"
		case 480:
			return "SD"
		default:
			return core.ResolutionLabel(0, v.Height)
		}
	case "alternative":
		return fmt.Sprintf("Same-quality version %d", v.Ordinal+1)
	case "distinct":
		return fmt.Sprintf("Other version %d", v.Ordinal+1)
	case "language":
		if name := releaseparse.LanguageDisplayName(v.Language); name != "" {
			return name + " version"
		}
		return "Other language version"
	default:
		label := fmt.Sprintf("%dp", v.Height)
		if v.Height == 2160 {
			label = "4K"
		}
		source := map[string]string{"remux": "Remux", "disc": "Blu-ray", "web": "WEB-DL"}[v.Source]
		if source != "" {
			label += " " + source
		}
		if v.Ordinal > 0 {
			label += fmt.Sprintf(" · Alternative %d", v.Ordinal)
		}
		return label
	}
}

type autoSelectionKey struct {
	title    core.RatingKey
	viewer   int64
	client   string
	product  string
	surface  core.Protocol
	profile  string
	pin      string
	choice   string
	audio    string
	original bool
	height   int
	hdr      bool
	dv       bool
}

type recentAutoSelection struct {
	release    core.Release
	reason     core.AutoSelectionReason
	pinned     bool
	remembered bool
	expires    time.Time
}

const recentAutoSelectionTTL = 15 * time.Minute

func (s *Service) slotAutoSelectionKey(ctx context.Context, req core.ResolveRequest, profile core.QualityProfile) autoSelectionKey {
	req.Prefer, req.PreferredOnly = "", false
	req.Exclude, req.ExcludeReleases, req.SetAsideSlow = nil, nil, nil
	key := autoSelectionKey{
		title: req.Title.Key, client: req.Client.ClientID, product: req.Client.Product,
		surface: req.Client.Protocol, profile: profile.SelectionIdentity(),
		pin: s.pinFlightKey(req), choice: s.viewerChoiceFlightKey(ctx, req),
		audio:    strings.Join(wantedAudio(profile, req.User, s.catalogLanguage()), ","),
		original: releasepolicy.PrefersOriginalAudio(profile, req.User),
		height:   profile.MaxHeight, hdr: profile.AllowHDR, dv: profile.AllowDolbyVision,
	}
	if req.User != nil {
		key.viewer = req.User.ID
	}
	return key
}

// Keep the actual Auto winner for the follow-up version read or Play. A
// ranked lead can differ after playback preferences and validation run.
func (s *Service) rememberSlotAuto(key autoSelectionKey, resolved *core.Resolution, pinned, remembered bool) {
	release := resolved.Release
	if release.ID == "" {
		return
	}
	now := s.now()
	release.Fallbacks = nil
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.recentAutoSelections == nil {
		s.recentAutoSelections = make(map[autoSelectionKey]recentAutoSelection)
	}
	boundMap(s.recentAutoSelections, 128, func(p recentAutoSelection) bool { return !now.Before(p.expires) })
	s.recentAutoSelections[key] = recentAutoSelection{
		release: release, reason: resolved.AutoSelectionReason,
		pinned: pinned, remembered: remembered,
		expires: now.Add(recentAutoSelectionTTL),
	}
}

// RecordDeliveredAuto also covers prepared/resumed sources and fallbacks
// opened by playback without another resolver call.
func (s *Service) RecordDeliveredAuto(ctx context.Context, req core.ResolveRequest, resolved *core.Resolution) {
	if ctx.Err() != nil || resolved == nil || req.Title == nil || req.Client.Download || req.Client.BroadcastBitrateKbps != 0 {
		return
	}
	dec := decideProfile(s.qualityCfg(), req.Client, req.User, titleTarget(req.Title, s.membershipFor(ctx, req.Title)))
	req.Client = dec.caps
	key := s.slotAutoSelectionKey(ctx, req, dec.profile)
	pinned := resolved.PreferenceUsed == resolved.Release.ID && resolved.PreferenceUsed != ""
	if pin, _ := s.pinForResolve(req); pin != nil && !pin.Fallback && pin.Release.ID == resolved.Release.ID {
		pinned = true
	}
	previous, ok := s.recentSlotAuto(key)
	remembered := resolved.Release.RememberedVersion || ok && sameReleaseFile(previous.release, resolved.Release) && previous.remembered
	s.rememberSlotAuto(key, resolved, pinned, remembered)
}

func (s *Service) recentSlotAuto(key autoSelectionKey) (recentAutoSelection, bool) {
	s.mu.RLock()
	pick := s.recentAutoSelections[key]
	s.mu.RUnlock()
	return pick, s.now().Before(pick.expires) && !s.VersionSourceUnavailable(key.title, pick.release)
}

func (s *Service) selectedSlotAuto(ctx context.Context, req core.ResolveRequest, profile core.QualityProfile, ranked []candidate) core.Release {
	// Menus and alternative slots that know the played release use the
	// existing played-source rules in slotAutoWithSource.
	if req.PlayedRelease != "" {
		return core.Release{}
	}
	pick, ok := s.recentSlotAuto(s.slotAutoSelectionKey(ctx, req, profile))
	if !ok {
		return core.Release{}
	}
	for _, c := range ranked {
		if sameReleaseFile(c.rel, pick.release) {
			return c.rel
		}
	}
	return core.Release{}
}

// presentResolvedAuto overlays the last playback decision on the published
// menu when the caller has no played release. A rescue or fallback source
// need not be present in its search snapshot.
func (s *Service) presentResolvedAuto(ctx context.Context, req core.ResolveRequest, versions []core.ReleaseVariant) []core.ReleaseVariant {
	if req.Title == nil || req.PlayedRelease != "" || req.Client.Download || req.Client.BroadcastBitrateKbps != 0 ||
		req.PreferredOnly || !core.IsAutoVersionSelector(req.Prefer) || len(req.Exclude)+len(req.ExcludeReleases)+len(req.SetAsideSlow) != 0 {
		return versions
	}
	dec := decideProfile(s.qualityCfg(), req.Client, req.User, titleTarget(req.Title, s.membershipFor(ctx, req.Title)))
	req.Client = dec.caps
	pick, ok := s.recentSlotAuto(s.slotAutoSelectionKey(ctx, req, dec.profile))
	if !ok {
		return versions
	}
	rel := pick.release
	if isNativeLocalFile(rel) {
		allowed := s.nativeLocalFilesFor(ctx, req)
		index := slices.IndexFunc(allowed, func(r core.Release) bool { return r.GUID == rel.GUID })
		if index < 0 {
			return versions
		}
		rel = allowed[index]
	}
	if len(versions) == 0 {
		slot := versionSlot{Kind: "auto"}
		versions = []core.ReleaseVariant{{ID: slot.id(), Label: slotLabel(slot), Auto: true, FixedLabel: s.resolverCfg().OneVersionPerResolution}}
	} else if !versions[0].Auto || req.ResumePlayback && versions[0].AutoSelectionReason == core.AutoResumeSource &&
		(!core.IsAutoVersionSelector(req.PlayedSelector) || versions[0].Release.ID == rel.ID) {
		return versions
	} else {
		versions = slices.Clone(versions)
	}

	auto := &versions[0]
	if auto.Release.ID != rel.ID || auto.Release.SelectedFileScope() != rel.SelectedFileScope() {
		auto.EditionSlot = false
		if !core.IsAutoVersionSelector(auto.ID) {
			auto.ID = core.KindAutoVersionID
		}
		auto.Edition = rel.Info.Edition
		auto.AboveProfileLimit = false
		auto.PreferredAudioStream = nil
		if info, ok := s.probedMediaIn(ctx, rel); ok {
			auto.Info = info
		} else {
			auto.Info = estimateVariantInfo(req.Title, rel, wantedAudio(dec.profile, req.User, s.catalogLanguage()))
		}
		if !auto.FixedLabel {
			auto.Label = releaseparse.WithStereoLabel(autoLabel(rel), releaseparse.StereoLayout(rel, "", auto.Info))
		}
	}
	auto.Release = rel
	auto.Pinned, auto.Remembered = pick.pinned, pick.remembered
	auto.Availability, auto.AvailabilityNote = s.classifyVariantAvailability(ctx, req.Title.Key, rel, false, true)
	auto.AutoSelectionReason = pick.reason
	return versions
}

// slotAutoWithSource mirrors the preferred pin and viewer choice order in Resolve.
func (s *Service) slotAutoWithSource(ctx context.Context, req core.ResolveRequest, strict []candidate, titleVC, showVC *ViewerChoice) (core.Release, bool) {
	autoReq := req
	autoReq.Prefer = ""
	pin, _ := s.pinForResolve(autoReq)
	if pin != nil {
		return pin.Release, false
	}
	hasPreferredStereo := slices.ContainsFunc(strict, func(c candidate) bool { return c.preferredStereo })
	if titleVC != nil && !hasPreferredStereo {
		for _, c := range strict {
			if c.rel.ID == titleVC.Release.ID {
				return c.rel, true
			}
		}
	}
	if showVC != nil && !hasPreferredStereo {
		if matched := s.matchShowChoiceCandidates(ctx, showVC, strict, req.Client.Protocol); len(matched) > 0 {
			return matched[0].rel, true
		}
	}
	if req.PlayedRelease != "" && !core.IsExplicitVersionSlotSelector(req.PlayedSelector) &&
		!(req.Client.Protocol == "vela" && (req.Client.HDR10 || req.Client.DolbyVision)) {
		for _, c := range strict {
			if c.rel.ID != req.PlayedRelease || weakerPlaybackPreference(c, strict[0]) {
				continue
			}
			if c.deliveryDemotion != core.AutoConnectionEstimate || !slices.ContainsFunc(strict, func(other candidate) bool {
				return other.autoReason == core.AutoConnectionEstimate
			}) {
				return c.rel, false
			}
			break
		}
	}
	skipExplicit := ""
	if req.PlayedRelease != "" && core.IsExplicitVersionSlotSelector(req.PlayedSelector) {
		skipExplicit = req.PlayedRelease
	}
	for _, c := range strict {
		if skipExplicit != "" && c.rel.ID == skipExplicit {
			continue
		}
		return c.rel, false
	}
	return core.Release{}, false
}

func slotCandidate(strict, pool []candidate, id string) bool {
	has := func(c candidate) bool { return c.rel.ID == id }
	return slices.ContainsFunc(strict, has) || slices.ContainsFunc(pool, has)
}

func (s *Service) slotChoices(ctx context.Context, slots []versionSlot, ranked []candidate, auto core.Release) []core.Release {
	return s.slotPicks(ctx, slots, ranked, auto, core.ResolveRequest{}, nil, false)
}

// menuSlotPicks keeps wanted language slots before releases are ranked.
// With ranked releases, ordinary choices get first pick and language slots
// are kept only when they contribute missing audio.
func (s *Service) menuSlotPicks(ctx context.Context, profile core.QualityProfile, req core.ResolveRequest, limit int, langs []string, ranked []candidate, auto core.Release, titleVC *ViewerChoice) ([]versionSlot, []core.Release) {
	return s.menuSlotPicksFromSaved(ctx, profile, req, limit, langs, ranked, auto, titleVC, nil)
}

func (s *Service) menuSlotPicksFromSaved(ctx context.Context, profile core.QualityProfile, req core.ResolveRequest, limit int, langs []string, ranked []candidate, auto core.Release, titleVC *ViewerChoice, saved savedVersionIDs) ([]versionSlot, []core.Release) {
	if len(ranked) == 0 {
		original := titleOriginalLanguage(req.Title)
		langs = slices.DeleteFunc(slices.Clone(langs), func(lang string) bool {
			return languageCovered([]string{original}, lang)
		})
		slots := s.configuredSlots(profile, req.Client, limit, langs)
		return slots, s.slotPicks(ctx, slots, ranked, auto, req, titleVC, len(langs) > 0)
	}
	for {
		slots := s.configuredSlots(profile, req.Client, limit, langs)
		picks := s.slotPicksFromSaved(ctx, slots, ranked, auto, req, titleVC, len(langs) > 0, saved)
		removed := map[string]bool{}
		for i, slot := range slots {
			if slot.Kind == "language" && picks[i].ID == "" {
				removed[slot.Language] = true
			}
		}
		if len(removed) == 0 {
			return slots, picks
		}
		langs = slices.DeleteFunc(slices.Clone(langs), func(lang string) bool { return removed[lang] })
	}
}

func (s *Service) slotPicks(ctx context.Context, slots []versionSlot, ranked []candidate, auto core.Release, req core.ResolveRequest, titleVC *ViewerChoice, menu bool) []core.Release {
	return s.slotPicksFromSaved(ctx, slots, ranked, auto, req, titleVC, menu, nil)
}

func (s *Service) slotPicksFromSaved(ctx context.Context, slots []versionSlot, ranked []candidate, auto core.Release, req core.ResolveRequest, titleVC *ViewerChoice, menu bool, saved savedVersionIDs) []core.Release {
	out := make([]core.Release, len(slots))
	if len(ranked) == 0 && auto.ID == "" {
		return out
	}
	var picked []core.Release
	keys := map[string]bool{}
	take := func(r core.Release) {
		picked = append(picked, r)
		keys[variantKey(r.Info)] = true
	}
	for i, slot := range slots {
		if slot.Kind == "auto" && auto.ID != "" {
			out[i] = auto
			take(auto)
			break
		}
	}
	// Keep an explicitly played release behind its own version slot rather
	// than refilling that slot with another (potentially unprobed) release.
	// When a remembered choice moved into Auto from an explicit non-Auto slot,
	// bind that original slot to the remembered release as well so admission
	// stays consistent and dedupeVersionSlots folds the duplicate row (a
	// positional Plex menu keeps it, so the picked row keeps its position).
	if titleVC != nil && titleVC.Release.ID != "" && titleVC.Release.ID == auto.ID && titleVC.Selector != "" {
		if target, ok := parseVersionSlot(titleVC.Selector); ok && target.Kind != "auto" {
			for i, slot := range slots {
				if slot == target {
					out[i] = auto
					break
				}
			}
		}
	} else if req.PlayedRelease != "" && core.IsExplicitVersionSlotSelector(req.PlayedSelector) {
		if target, ok := parseVersionSlot(req.PlayedSelector); ok && target.Kind != "auto" {
			for i, slot := range slots {
				if slot != target || out[i].ID != "" {
					continue
				}
				for _, c := range ranked {
					if c.rel.ID == req.PlayedRelease && !containsReleaseFile(picked, c.rel) {
						out[i] = c.rel
						take(c.rel)
						break
					}
				}
				break
			}
		}
	}
	original := titleOriginalLanguage(req.Title)
	fill := func(i int, slot versionSlot, pool []candidate, savedAlternative bool) {
		if out[i].ID != "" {
			return
		}
		for _, c := range pool {
			r := c.rel
			// Auto is a playback action. A resolution can show the same source.
			if slot.Kind == "resolution" {
				if slot.matchesResolution(r.Info) {
					out[i] = r
					return
				}
				continue
			}
			if containsReleaseFile(picked, r) {
				continue
			}
			match := false
			switch slot.Kind {
			case "auto":
				match = r.ID == auto.ID
			case "alternative":
				match = auto.ID != "" && variantKey(r.Info) == variantKey(auto.Info)
				if savedAlternative {
					match = auto.ID != "" && auto.Info.ResolutionTier() > 0 && r.Info.ResolutionTier() == auto.Info.ResolutionTier() &&
						r.Info.Source == auto.Info.Source && r.Info.Stereo3D == auto.Info.Stereo3D
				}
			case "distinct":
				match = !keys[variantKey(r.Info)]
			case "tier":
				match = r.Info.ResolutionTier() == core.ResolutionTier(0, slot.Height) && (slot.Source == "" || sourceClass(r.Info.Source) == slot.Source)
			case "language":
				match = languageCovered(s.releaseAudioLanguages(ctx, r, original), slot.Language)
			}
			if match {
				out[i] = r
				take(r)
				break
			}
		}
	}
	var savedRanked []candidate
	if len(saved) > 0 {
		for _, c := range ranked {
			if saved.has(c.rel) {
				savedRanked = append(savedRanked, c)
			}
		}
	}
	fillSlot := func(i int, slot versionSlot) {
		fill(i, slot, savedRanked, false)
		fill(i, slot, ranked, false)
	}
	for i, slot := range slots {
		if !menu || slot.Kind != "language" {
			fillSlot(i, slot)
		}
	}
	// Preserve exact-cut/range matches and named tiers first. A verified
	// copy on the same quality tier can still fill an unused alternative.
	for i, slot := range slots {
		if slot.Kind == "alternative" {
			fill(i, slot, savedRanked, true)
		}
	}
	if menu {
		covered := slices.Clone(req.PresentedAudioLanguages)
		for i, slot := range slots {
			if slot.Kind != "language" && out[i].ID != "" {
				covered = append(covered, s.releaseAudioLanguages(ctx, out[i], original)...)
			}
		}
		for i, slot := range slots {
			if slot.Kind != "language" {
				continue
			}
			if languageCovered(covered, slot.Language) {
				out[i] = core.Release{}
				continue
			}
			fillSlot(i, slot)
			if out[i].ID != "" {
				covered = append(covered, s.releaseAudioLanguages(ctx, out[i], original)...)
			}
		}
	}
	return out
}

// slotPlanVariants lists the releases the configured menu shows for these
// candidates: the same plan and picks VersionSlots uses, minus choices no
// release fills. Variants uses it in the per-resolution and per-source modes,
// so Jellyfin and Emby list what Plex, Vela and Silo list.
func (s *Service) slotPlanVariants(ctx context.Context, req core.ResolveRequest, profile core.QualityProfile, limit int, langs []string, pool []candidate, auto core.Release, titleVC *ViewerChoice, wanted []string, pickLangs map[string]string) []core.ReleaseVariant {
	t := req.Title
	var out []core.ReleaseVariant
	seen := map[string]bool{}
	plan, picks := s.menuSlotPicks(ctx, profile, req, limit, langs, pool, auto, titleVC)
	for i, r := range picks {
		if r.ID == "" || seen[r.ID] {
			continue
		}
		seen[r.ID] = true
		kind := "alt"
		if len(out) == 0 {
			kind = "auto"
		}
		pickWanted := wanted
		if i < len(plan) && plan[i].Kind == "language" {
			pickWanted = wantedForLanguage(wanted, plan[i].Language)
			pickLangs[r.ID] = plan[i].Language
		}
		out = append(out, core.ReleaseVariant{ID: r.ID, Label: variantLabel(r, kind), Edition: r.Info.Edition, Auto: kind == "auto", Release: r, Info: estimateVariantInfo(t, sizedForEpisode(r), pickWanted)})
	}
	return out
}

type slotMatcher struct {
	primary    func(candidate) bool
	untagged   func(candidate) bool
	sameHeight func(candidate) bool
	stepDown   func(candidate) bool
	targetH    int
}

func (s *Service) newSlotMatcher(ctx context.Context, slot versionSlot, selected int, picks []core.Release, auto core.Release, original string) slotMatcher {
	var slotPick core.Release
	if selected >= 0 && selected < len(picks) {
		slotPick = picks[selected]
	}
	switch slot.Kind {
	case "stream":
		return slotMatcher{
			primary:    func(c candidate) bool { return !localVersionRelease(c.rel) },
			sameHeight: func(candidate) bool { return false },
			stepDown:   func(candidate) bool { return false },
		}
	case "language":
		// Try matches at any admitted height before falling back to untagged releases.
		targetH := slotPick.Info.ResolutionTier()
		return slotMatcher{
			targetH: targetH,
			primary: func(c candidate) bool {
				return languageCovered(s.releaseAudioLanguages(ctx, c.rel, original), slot.Language)
			},
			untagged: func(c candidate) bool {
				return untaggedLanguageCandidate(c.rel, s.probedAudioLanguagesIn(ctx, c.rel))
			},
			sameHeight: func(candidate) bool { return false },
			stepDown:   func(candidate) bool { return false },
		}
	case "resolution":
		return slotMatcher{
			targetH:    slot.Height,
			primary:    func(c candidate) bool { return slot.matchesResolution(c.rel.Info) },
			sameHeight: func(candidate) bool { return false },
			stepDown:   func(candidate) bool { return false },
		}
	case "tier":
		tier := core.ResolutionTier(0, slot.Height)
		return slotMatcher{
			targetH: tier,
			primary: func(c candidate) bool {
				return c.rel.Info.ResolutionTier() == tier && (slot.Source == "" || sourceClass(c.rel.Info.Source) == slot.Source)
			},
			sameHeight: func(c candidate) bool {
				return slot.Source != "" && c.rel.Info.ResolutionTier() == tier && sourceClass(c.rel.Info.Source) != slot.Source
			},
			stepDown: func(c candidate) bool {
				return c.rel.Info.ResolutionTier() < tier
			},
		}
	case "alternative":
		targetH := slotPick.Info.ResolutionTier()
		if targetH == 0 {
			targetH = auto.Info.ResolutionTier()
		}
		wantKey := ""
		if slotPick.ID != "" {
			wantKey = variantKey(slotPick.Info)
		} else if auto.ID != "" {
			wantKey = variantKey(auto.Info)
		}
		return slotMatcher{
			targetH: targetH,
			primary: func(c candidate) bool {
				return c.rel.ID != auto.ID && wantKey != "" && variantKey(c.rel.Info) == wantKey
			},
			sameHeight: func(c candidate) bool {
				return c.rel.ID != auto.ID && targetH > 0 && c.rel.Info.ResolutionTier() == targetH && variantKey(c.rel.Info) != wantKey
			},
			stepDown: func(c candidate) bool {
				return c.rel.ID != auto.ID && targetH > 0 && c.rel.Info.ResolutionTier() < targetH
			},
		}
	case "distinct":
		if slotPick.ID != "" {
			targetH := slotPick.Info.ResolutionTier()
			wantKey := variantKey(slotPick.Info)
			return slotMatcher{
				targetH: targetH,
				primary: func(c candidate) bool {
					return variantKey(c.rel.Info) == wantKey
				},
				sameHeight: func(c candidate) bool {
					return targetH > 0 && c.rel.Info.ResolutionTier() == targetH && variantKey(c.rel.Info) != wantKey && c.rel.ID != auto.ID
				},
				stepDown: func(c candidate) bool {
					return targetH > 0 && c.rel.Info.ResolutionTier() < targetH
				},
			}
		}
		targetH := 0
		for i := 0; i < selected && i < len(picks); i++ {
			if tier := picks[i].Info.ResolutionTier(); tier > 0 && (targetH == 0 || tier < targetH) {
				targetH = tier
			}
		}
		if targetH == 0 {
			targetH = auto.Info.ResolutionTier()
		}
		return slotMatcher{
			targetH: targetH,
			primary: func(candidate) bool { return false },
			sameHeight: func(c candidate) bool {
				return c.rel.ID != auto.ID && targetH > 0 && c.rel.Info.ResolutionTier() == targetH
			},
			stepDown: func(c candidate) bool {
				return c.rel.ID != auto.ID && (targetH == 0 || c.rel.Info.ResolutionTier() < targetH)
			},
		}
	default:
		return slotMatcher{
			primary:    func(candidate) bool { return false },
			sameHeight: func(candidate) bool { return false },
			stepDown:   func(candidate) bool { return false },
		}
	}
}

// partitionSlotCandidates groups pool into exact-slot matches (starting with
// the slot's picked release, then unpicked matches, then earlier-slot matches),
// same-height fallbacks (for source/distinct slots), and strictly lower-tier
// step-downs. Higher-tier candidates are dropped so a picked slot never climbs
// back up to Auto or 4K.
func partitionSlotCandidates(m slotMatcher, selected int, picks []core.Release, pool, fallbackPool []candidate) (slotPrimary, sameHeight, stepDown []candidate) {
	var slotPickID string
	if selected >= 0 && selected < len(picks) {
		slotPickID = picks[selected].ID
	}
	earlier := make(map[string]bool, max(selected, 0))
	for i := 0; i < selected && i < len(picks); i++ {
		if picks[i].ID != "" {
			earlier[picks[i].ID] = true
		}
	}
	var picked []candidate
	var unpickedPrimary []candidate
	var earlierPrimary []candidate
	for _, c := range pool {
		switch {
		case (m.untagged == nil && c.rel.ID == slotPickID) || m.primary(c):
			if slotPickID != "" && c.rel.ID == slotPickID {
				picked = append(picked, c)
			} else if earlier[c.rel.ID] {
				earlierPrimary = append(earlierPrimary, c)
			} else {
				unpickedPrimary = append(unpickedPrimary, c)
			}
		case m.sameHeight(c):
			sameHeight = append(sameHeight, c)
		case m.stepDown(c):
			stepDown = append(stepDown, c)
		}
	}
	slotPrimary = make([]candidate, 0, len(picked)+len(unpickedPrimary)+len(earlierPrimary))
	slotPrimary = append(slotPrimary, picked...)
	slotPrimary = append(slotPrimary, unpickedPrimary...)
	slotPrimary = append(slotPrimary, earlierPrimary...)
	if len(slotPrimary) == 0 && m.untagged != nil {
		for _, c := range fallbackPool {
			if m.untagged(c) {
				slotPrimary = append(slotPrimary, c)
			}
		}
	}
	return slotPrimary, sameHeight, stepDown
}

// groupStepDownTiers splits step-down candidates by resolution height from
// nearest lower tier down (e.g. 1080 -> 720 -> 480 -> unknown), preserving
// ranked order within each tier.
func groupStepDownTiers(cands []candidate) [][]candidate {
	if len(cands) == 0 {
		return nil
	}
	ordered := slices.Clone(cands)
	sort.SliceStable(ordered, func(i, j int) bool {
		return ordered[i].rel.Info.ResolutionTier() > ordered[j].rel.Info.ResolutionTier()
	})
	var tiers [][]candidate
	for i := 0; i < len(ordered); {
		h := ordered[i].rel.Info.ResolutionTier()
		j := i + 1
		for j < len(ordered) && ordered[j].rel.Info.ResolutionTier() == h {
			j++
		}
		tiers = append(tiers, ordered[i:j])
		i = j
	}
	return tiers
}

func slotSourceClassLabel(class string) string {
	switch class {
	case "remux":
		return "Remux"
	case "disc":
		return "BluRay"
	case "web":
		return "WEB"
	default:
		return class
	}
}

func slotFallbackNote(slot versionSlot, targetHeight int, rel core.Release, triedSlot bool) string {
	played := "an unknown resolution"
	if h := fallbackHeight(rel.Info); h > 0 {
		played = fmt.Sprintf("%dp", h)
		if src := core.SourceLabel(rel.Info.Source); src != "" {
			played += " " + src
		}
	}
	wanted := "picked"
	switch {
	case slot.Kind == "language" && slot.Language != "":
		wanted = releaseparse.LanguageDisplayName(slot.Language)
	case slot.Kind == "resolution":
		wanted = slotLabel(slot)
	case slot.Kind == "tier" && slot.Height > 0:
		wanted = fmt.Sprintf("%dp", slot.Height)
		if slot.Source != "" {
			wanted += " " + slotSourceClassLabel(slot.Source)
		}
	case slot.Kind == "alternative" && targetHeight > 0 && fallbackHeight(rel.Info) == targetHeight:
		if triedSlot {
			return fmt.Sprintf("Played in %s: no working %dp alternative was available.", played, targetHeight)
		}
		return fmt.Sprintf("Played in %s: no %dp alternative was available.", played, targetHeight)
	case targetHeight > 0:
		wanted = fmt.Sprintf("%dp", targetHeight)
	}
	if triedSlot {
		return fmt.Sprintf("Played in %s: no working %s copy was available.", played, wanted)
	}
	return fmt.Sprintf("Played in %s: no %s copy was available.", played, wanted)
}

func rejectedAttemptedReleaseIDs(tr *Trace, winnerID string) []string {
	if tr == nil {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	for _, c := range tr.Candidates {
		if !c.Attempted || !c.Rejected || c.ReleaseID == "" || c.ReleaseID == winnerID || seen[c.ReleaseID] {
			continue
		}
		if errors.Is(c.err, core.ErrPreparing) || store.IsDatabaseWriteContention(c.err) {
			continue
		}
		seen[c.ReleaseID] = true
		out = append(out, c.ReleaseID)
	}
	return out
}

type slotResolveParams struct {
	slot         versionSlot
	origPrefer   string
	selected     int
	plan         []versionSlot
	req          *core.ResolveRequest
	sreq         core.SearchRequest
	profile      core.QualityProfile
	results      []core.Release
	cands        []candidate
	pinID        string
	searchErr    error
	hasExclude   bool
	inconclusive *unverifiedPool
	trace        *Trace
	rcfg         config.Resolver
	early        *searchPreparation
	selector     *string
	slotRelease  *string
}

// resolveVersionSlot resolves an explicit non-Auto version slot using Auto's
// validation, racing, rescue, and start-up bounds. A concrete offer
// constrains every replacement to equivalent releases.
func (s *Service) resolveVersionSlot(ctx context.Context, p slotResolveParams) (resolved *core.Resolution, resolveErr error) {
	t := p.req.Title
	offer := core.PlaybackVersionOfferDetails(ctx, p.origPrefer)
	shown := offer.Release
	{
		defer func() {
			if shown.ID != "" && resolveErr != nil && ctx.Err() == nil &&
				!errors.Is(resolveErr, errHealthBudget) && !errors.Is(resolveErr, core.ErrForegroundOnly) &&
				!errors.Is(resolveErr, core.ErrPreparing) && !errors.Is(resolveErr, core.ErrDownloadQueued) &&
				!errors.Is(resolveErr, core.ErrBudgetExhausted) {
				resolveErr = offer.Unavailable()
				p.trace.Err = resolveErr.Error()
			}
		}()
	}
	cands := p.cands
	results := p.results
	rescueTried := false
	speculative := core.SpeculativeIndexerWork(ctx)
	reqLang := profileRequiredLanguage(p.profile)
	requiredLangRejected := reqLang != "" && traceHasRequiredProfileLanguageRejection(p.trace)

	if len(cands) == 0 && !p.req.PreferredOnly {
		if p.searchErr == nil && ctx.Err() == nil && !speculative && !requiredLangRejected {
			rescueTried = true
			rescueReq := *p.req
			rescueReq.Prefer = ""
			var err error
			cands, results, _, err = s.rescueCandidates(ctx, rescueReq, p.sreq, p.profile, results, p.trace, p.pinID, "slot-no-ranked-candidates")
			if err != nil {
				p.trace.Err = err.Error()
				return nil, err
			}
		}
		if len(cands) == 0 && reqLang != "" && traceHasRequiredProfileLanguageRejection(p.trace) {
			langErr := &core.RequiredAudioLanguageError{Language: releaseparse.LanguageDisplayName(reqLang)}
			p.trace.Err = langErr.Error()
			return nil, fmt.Errorf("%q: %w", t.Title, langErr)
		}
	}

	slotCandidates := func(ranked []candidate) (pool, fallbackPool []candidate) {
		ranked = pinFirst(clearIdentityVariants(ranked), p.pinID)
		if p.slot.Kind == "language" {
			fallbackPool = ranked
		}
		if shown.ID == "" {
			var langs []string
			if p.slot.Kind == "language" {
				langs = []string{p.slot.Language}
			}
			ranked = s.menuAudioCandidates(ctx, ranked, langs, t)
		}
		return ranked, fallbackPool
	}
	cands, fallbackPool := slotCandidates(cands)
	pool := cands
	autoReq := *p.req
	autoReq.Prefer = ""
	titleVC := s.viewerTitleChoiceForResolve(ctx, autoReq, nil)
	showVC := s.viewerShowChoiceForResolve(autoReq)
	pickReq, anchorReq := *p.req, autoReq
	// Plex must reconstruct the advertised file from its positional selection.
	// Vela's handles already carry the issued file. An unbound Vela selector
	// uses the tier's regular failover.
	positional := p.req.Client.Protocol == "plex"
	if positional {
		titleVC, showVC = nil, nil
		anchorReq.PlayedRelease, anchorReq.PlayedSelector, anchorReq.PlayedReleaseRecord = "", "", nil
		pickReq.PlayedRelease, pickReq.PlayedSelector, pickReq.PlayedReleaseRecord = "", "", nil
		pickReq.PresentedAudioLanguages = nil
	}
	slotProfile := p.profile
	// A positional menu's rows come from the title's release set ranked
	// from descriptors (positionalRows), the same pass every read and
	// positionalSlotOffer use, never from this admission's ranking (which
	// reads probes and health).
	var menuRows positionalPool
	var menuPlan []versionSlot
	var menuPicks []core.Release
	if positional {
		menuRows, _, menuPlan, menuPicks = s.positionalRows(ctx, *p.req)
	}
	// A same-quality pick normally stays inside the strict profile with
	// Auto. The menu ranks it against the Auto row it shows, which can be
	// the viewer's resume source above this device's ceiling. When higher
	// versions are offered, the menu can then list a copy at that height;
	// the viewer's pick of it must open, transcoded, as listed.
	issuedAbove := p.slot.Kind == "alternative" && shown.ID != "" && p.profile.MaxHeight > 0 &&
		shown.Info.ResolutionTier() > p.profile.MaxHeight
	if s.resolverCfg().OfferHigherVersions && p.slot.Kind != "stream" && (p.slot.Kind != "alternative" || issuedAbove) {
		if relaxed, ok := relaxedVariantProfile(p.profile, p.req.Client); ok {
			slotProfile = relaxed
			if ranked, _, e := s.rankCandidatesLocal(ctx, autoReq, p.sreq, relaxed, results, p.trace, p.pinID, false); e == nil {
				pool, fallbackPool = slotCandidates(ranked)
			}
		}
	}
	if len(pool) == 0 && p.req.PreferredOnly && requiredLangRejected {
		langErr := &core.RequiredAudioLanguageError{Language: releaseparse.LanguageDisplayName(reqLang)}
		p.trace.Err = langErr.Error()
		return nil, fmt.Errorf("%q: %w", t.Title, langErr)
	}
	openAlternative := shown.ID == "" && p.req.PreferredOnly && p.slot.Kind == "alternative"
	autoCandidates := cands
	var auto core.Release
	if positional {
		auto = menuRows.anchor
	} else if openAlternative {
		auto = s.selectedSlotAuto(ctx, autoReq, p.profile, p.cands)
		if auto.ID == "" {
			// A menu can publish Auto before anyone opens it. Use that
			// source if it is still in the admitted pool.
			menu := s.cachedSlotMenu(context.Background(), autoReq, core.MaxVariants)
			if len(menu) > 0 && menu[0].Auto {
				for _, c := range cands {
					if sameReleaseFile(c.rel, menu[0].Release) {
						auto = c.rel
						break
					}
				}
			}
			if auto.ID == "" {
				autoCandidates = s.autoVersionCandidates(autoReq.Client, p.profile, cands)
			}
		}
	}
	if auto.ID == "" && !positional {
		auto, _ = s.slotAutoWithSource(ctx, anchorReq, autoCandidates, titleVC, showVC)
	}
	var picks []core.Release
	if positional {
		// The row's file by the menu's own rule, over the same plan.
		if i := slices.Index(menuPlan, p.slot); i >= 0 {
			p.plan, p.selected, picks = menuPlan, i, slices.Clone(menuPicks)
		} else {
			picks = s.positionalPicks(p.plan, menuRows.rows, auto, titleOriginalLanguage(t))
		}
		for i := range picks {
			if picks[i].ID != "" {
				picks[i] = menuRows.offered(picks[i])
			}
		}
	} else {
		picks = s.slotPicks(ctx, p.plan, pool, auto, pickReq, titleVC, false)
	}
	var slotPick core.Release
	if p.selected >= 0 && p.selected < len(picks) {
		slotPick = picks[p.selected]
		if shown.ID != "" {
			slotPick = shown
			picks[p.selected] = shown
		} else if positional && slotPick.ID != "" {
			// The row names this file: admission opens it or an equivalent
			// copy, exactly as an issued offer, and never hands the row to
			// another file the viewer was not shown.
			shown = slotPick
			offer = core.VersionOffer{Release: slotPick, Label: slotLabel(p.slot)}
		} else if openAlternative && sameReleaseFile(slotPick, auto) {
			slotPick = core.Release{}
			picks[p.selected] = slotPick
		}
	}
	// A named tier can be fulfilled by a matching release that the menu
	// reserved for Auto. An ordinal still needs its own ranked pick.
	allowFulfill := openAlternative || slotPick.ID != "" || p.slot.Kind == "language" || p.slot.Kind == "stream" ||
		(p.req.PreferredOnly && fixedPositionalSlot(p.slot))
	matcher := s.newSlotMatcher(ctx, p.slot, p.selected, picks, auto, titleOriginalLanguage(t))
	if shown.ID != "" {
		original := titleOriginalLanguage(t)
		want := wantedAudio(p.profile, p.req.User, s.catalogLanguage())
		if releasepolicy.PrefersOriginalAudio(p.profile, p.req.User) && original != "" {
			want = []string{original}
		}
		releases := make([]core.Release, 0, len(pool)+1)
		releases = append(releases, shown)
		for _, c := range pool {
			releases = append(releases, c.rel)
		}
		probeCtx := s.withProbePage(ctx, releases)
		if len(offer.Info.Streams) == 0 || (p.slot.Kind == "language" && offer.Info.Estimated) {
			offer.Info, _ = s.probedMediaIn(probeCtx, shown)
		}
		// Use the same language evidence as the menu for untagged files.
		// A parsed language or a real probe takes priority over estimates.
		withLanguageEstimate := func(rel core.Release) core.Release {
			if len(rel.Info.Languages) == 0 {
				rel.Info.Languages = estimateAudioLanguages(rel.Info, original, rel.SourceLanguage)
			}
			return rel
		}
		offer.Release = withLanguageEstimate(offer.Release)
		if p.slot.Kind == "language" {
			offer.AudioLanguage = p.slot.Language
		}
		equivalent := releasepolicy.NewVersionFallback(offer, want)
		probeFor := func(rel core.Release) core.MediaInfo {
			if rel.ID == shown.ID && !offer.Info.Estimated && len(offer.Info.Streams) > 0 {
				return offer.Info
			}
			probe, _ := s.probedMediaIn(probeCtx, rel)
			return probe
		}
		matchesSlot := matcher.primary
		matcher.primary = func(c candidate) bool {
			if p.slot.Kind == "language" {
				probe := probeFor(c.rel)
				langs := releasepolicy.ProbedAudioLanguages(probe.Streams)
				if len(langs) == 0 {
					langs = estimateAudioLanguages(c.rel.Info, original, c.rel.SourceLanguage)
				}
				return languageCovered(langs, p.slot.Language) && equivalent.Allows(withLanguageEstimate(c.rel), probe)
			}
			if (p.slot.Kind == "resolution" || (p.slot.Kind == "tier" && p.slot.Source != "")) && !matchesSlot(c) {
				return false
			}
			probe, _ := s.probedMediaIn(probeCtx, c.rel)
			return equivalent.Allows(withLanguageEstimate(c.rel), probe)
		}
		if p.slot.Kind == "language" {
			matcher.untagged = func(c candidate) bool {
				probe := probeFor(c.rel)
				if !untaggedLanguageCandidate(c.rel, releasepolicy.ProbedAudioLanguages(probe.Streams)) {
					return false
				}
				return equivalent.AllowsUntagged(c.rel, probe)
			}
		}
	}
	if shown.ID != "" || p.req.PreferredOnly {
		// A viewer's pick stays in the chosen tier, even when the menu
		// showed a configured slot before discovery found its first copy.
		if !openAlternative {
			matcher.sameHeight = func(candidate) bool { return false }
		}
		matcher.stepDown = func(candidate) bool { return false }
	}
	slotPrimary, sameHeight, stepDown := partitionSlotCandidates(matcher, p.selected, picks, pool, fallbackPool)
	if openAlternative {
		slotPrimary = slices.DeleteFunc(append(slotPrimary, sameHeight...), func(c candidate) bool {
			return sameReleaseFile(c.rel, auto)
		})
		sameHeight = nil
	}
	hadLanguageMatch := len(slotPrimary) > 0

	if p.req.PreferVideoCodec != "" {
		preferCodec := func(cs []candidate) {
			sort.SliceStable(cs, func(i, j int) bool {
				return strings.EqualFold(cs[i].rel.Info.VideoCodec, p.req.PreferVideoCodec) && !strings.EqualFold(cs[j].rel.Info.VideoCodec, p.req.PreferVideoCodec)
			})
		}
		if len(slotPrimary) > 1 && slotPick.ID != "" && slotPrimary[0].rel.ID == slotPick.ID {
			preferCodec(slotPrimary[1:])
		} else {
			preferCodec(slotPrimary)
		}
		preferCodec(sameHeight)
		preferCodec(stepDown)
	}
	offeredFirst := len(slotPrimary) > 0 && slotPrimary[0].rel.ID == shown.ID
	if !p.req.PreferredOnly && len(slotPrimary) > 0 && !offeredFirst {
		slotPrimary = s.demoteBackingOffUsenet(slotPrimary, p.trace)
	}

	fulfill := func(relID string, matchedSlot bool) {
		if matchedSlot {
			*p.selector = p.origPrefer
			*p.slotRelease = relID
			p.req.Prefer = relID
		} else {
			*p.selector = ""
			*p.slotRelease = ""
			p.req.Prefer = ""
		}
	}

	var (
		checks        candidateChecks
		optimisticErr error
		slotErr       error
		rescuePrimary []candidate
	)
	unverified := func(all []candidate) *core.Resolution {
		res := s.lastResort(ctx, p.inconclusive, t.Key, all, p.trace)
		if res == nil {
			return nil
		}
		inPrimary := slices.ContainsFunc(slotPrimary, func(c candidate) bool { return c.rel.ID == res.Release.ID }) ||
			slices.ContainsFunc(rescuePrimary, func(c candidate) bool { return c.rel.ID == res.Release.ID })
		if inPrimary && allowFulfill {
			fulfill(res.Release.ID, true)
		} else {
			fulfill("", false)
		}
		if !inPrimary {
			triedSlot := len(slotPrimary)+len(rescuePrimary) > 0 || p.hasExclude
			note := slotFallbackNote(p.slot, matcher.targetH, res.Release, triedSlot)
			res.QualityFallback = note
			p.trace.Downgrade = note
		}
		return res
	}
	if _, final := core.ValidationPass(ctx); final && !p.req.PreferredOnly {
		defer func() {
			if errors.Is(resolveErr, errHealthBudget) {
				if res := unverified(concat(slotPrimary, rescuePrimary, sameHeight, stepDown)); res != nil {
					resolved, resolveErr = res, nil
				}
			}
		}()
	}
	defer checks.close()

	if len(slotPrimary) > 0 {
		p.early.attach(slotPrimary)
		// A check of the pick run ahead of Play (a detail page with this
		// slot, or the version's item read just before Play) is reused like
		// discovery's own slot check.
		s.adoptVersionPrecheck(t.Key, slotPrimary)
		prepareStart := time.Now()
		if offeredFirst {
			copy(slotPrimary[1:], s.prepareSources(ctx, slotPrimary[1:], t, p.trace, &checks))
		} else {
			slotPrimary = s.prepareSources(ctx, slotPrimary, t, p.trace, &checks)
		}
		slotPrimary = groupRepostCandidates(slotPrimary, p.pinID, slotPick.ID)
		p.trace.SourcePreparationDuration = time.Since(prepareStart)

		preferredMode := explicitHealthSync
		if p.req.PreferredOnly && len(slotPrimary) > 0 {
			preferredMode = s.explicitPickHealthMode(ctx, p.rcfg, nil, slotPrimary[0].rel)
		}
		if preferredMode == explicitHealthOptimistic {
			members := []candidate{slotPrimary[0]}
			if !offeredFirst {
				members = append(members, slotPrimary[0].fallbacks...)
			}
			for mi, m := range members {
				if mi > 0 && (s.isBadRelease(m.rel) || s.recentlyFailedRelease(m.rel) || s.usenetVerdictRejected(m.rel, nil)) {
					continue
				}
				attempt := s.fetchOptimisticUsenet(ctx, t.Key, m, p.trace, false)
				if attempt.outcome == attemptReady {
					m.rel = attempt.rel
					slotPrimary[0] = m
					fulfill(m.rel.ID, allowFulfill)
					res := s.resolution(t.Key, slotPrimary, 0, attempt.nzb, p.trace)
					res.Alternates = nil
					return res, nil
				}
				if ctx.Err() != nil || attempt.reason == attemptValidationLimit {
					return nil, attempt.err
				}
				if !attempt.permanentGrab() {
					optimisticErr = attempt.err
				}
			}
			slotPrimary = slotPrimary[1:]
		} else if !p.req.PreferredOnly && p.rcfg.OptimisticStart && len(slotPrimary) > 0 && vault.KeyOf(slotPrimary[0].rel) == "" &&
			!s.stagedHealthFor(ctx, slotPrimary[0].rel, core.IsOwnerPinnedRelease(ctx, slotPrimary[0].rel.ID)) {
			if slotPrimary[0].rel.OpensOnDemand() && !core.OnDemandAllowedAt(ctx, slotPrimary[0].rel, 0) {
				p.trace.Err = errOnDemandForeground.Error()
				return nil, errOnDemandForeground
			}
			members := append([]candidate{slotPrimary[0]}, slotPrimary[0].fallbacks...)
			for mi, m := range members {
				if mi > 0 && (s.isBadRelease(m.rel) || s.recentlyFailedRelease(m.rel)) {
					continue
				}
				at := time.Now()
				if !reserveSpeculativeCheck(ctx) {
					return nil, errHealthBudget
				}
				nzb, err := s.fetchPlaybackCandidate(ctx, m.rel)
				p.trace.Candidates[m.trace].Attempted = true
				p.trace.Candidates[m.trace].grabAttempted = true
				p.trace.Candidates[m.trace].FetchDuration = time.Since(at)
				if err == nil {
					winner := m
					winner.rel, _ = s.learnReleaseContent(ctx, t.Key, winner.rel, nzb)
					slotPrimary[0] = winner
					p.trace.Winner = winner.rel.ID
					p.trace.Candidates[winner.trace].Reason = "optimistic start: health check pending"
					s.optimisticCheck(winner.rel, nzb)
					fulfill(winner.rel.ID, allowFulfill)
					return s.resolution(t.Key, slotPrimary, 0, nzb, p.trace), nil
				}
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				p.trace.Candidates[m.trace].Rejected = rejectsCandidate(err)
				p.trace.Candidates[m.trace].Reason = "nzb fetch: " + err.Error()
				p.trace.Candidates[m.trace].err = err
				if permanentGrabFailure(err) {
					s.recordFailedValidation(ctx, m.rel, validation{err: err})
				} else if !permanentFailure(err) {
					optimisticErr = err
				}
			}
			slotPrimary = slotPrimary[1:]
		}

		if len(slotPrimary) > 0 {
			var index int
			var nzb []byte
			var err, offeredBudgetErr error
			if offeredFirst && slotPrimary[0].rel.ID == slotPick.ID {
				index, nzb, err = s.validateCandidates(ctx, slotPrimary[:1], p.trace, 1)
				if err == nil && index == 0 {
					fulfill(slotPick.ID, true)
					return s.acceptResolution(ctx, t.Key, slotPrimary, 0, nzb, p.trace), nil
				}
				if preferredMode == explicitHealthInconclusiveFallback {
					if res := unverified(slotPrimary[:1]); res != nil {
						return res, nil
					}
				}
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if errors.Is(err, errHealthBudget) || errors.Is(err, errOnDemandForeground) {
					return nil, err
				}
				if errors.Is(err, core.ErrBudgetExhausted) {
					offeredBudgetErr = err
				}
				slotPrimary = slotPrimary[1:]
			}
			if len(slotPrimary) > 0 {
				index, nzb, err = s.validateCandidates(ctx, slotPrimary, p.trace, p.rcfg.HealthRace)
			}
			if err == nil && index >= 0 {
				winner := slotPrimary[index]
				fulfill(winner.rel.ID, allowFulfill)
				return s.acceptResolution(ctx, t.Key, slotPrimary, index, nzb, p.trace), nil
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if errors.Is(err, errOnDemandForeground) {
				p.trace.Err = err.Error()
				return nil, err
			}
			slotErr = err
			if offeredBudgetErr != nil {
				slotErr = errors.Join(offeredBudgetErr, err)
			}
		}
	}

	if p.req.PreferredOnly {
		if manualHealthFallback(ctx) {
			if res := unverified(slotPrimary); res != nil {
				return res, nil
			}
		}
		if slotErr != nil {
			p.trace.Err = slotErr.Error()
			return nil, slotErr
		}
		if optimisticErr != nil {
			p.trace.Err = optimisticErr.Error()
			return nil, optimisticErr
		}
		if errors.Is(p.searchErr, core.ErrBudgetExhausted) {
			return nil, p.searchErr
		}
		if p.slot.Kind == "language" && !hadLanguageMatch && p.searchErr == nil {
			p.trace.Err = core.ErrVersionLanguageMissing.Error()
			return nil, core.ErrVersionLanguageMissing
		}
		err := fmt.Errorf("picked version unavailable: %w", core.ErrNotAvailable)
		p.trace.Err = err.Error()
		return nil, err
	}

	// If this tier still has unchecked candidates beyond the per-pass health
	// cap, let playback run another pass at this same tier before stepping down.
	if errors.Is(slotErr, errHealthBudget) {
		return nil, slotErr
	}

	// Retry discovery once when the initial pool produced no working copy for
	// this slot, filtering rescue results through the exact same slot matcher.
	var rescueErr error
	if !rescueTried && p.searchErr == nil && ctx.Err() == nil && !speculative {
		rescueReq := *p.req
		rescueReq.Prefer = ""
		rescueCands, updatedResults, _, rerr := s.rescueCandidates(ctx, rescueReq, p.sreq, slotProfile, results, p.trace, p.pinID, "slot-no-accepted-primary")
		rescueErr = rerr
		results = updatedResults
		if rerr == nil && len(rescueCands) > 0 {
			rescuePool, rescueFallback := slotCandidates(rescueCands)
			var rescueSame, rescueDown []candidate
			rescuePrimary, rescueSame, rescueDown = partitionSlotCandidates(matcher, -1, nil, rescuePool, rescueFallback)
			if len(rescuePrimary) > 0 {
				var rescueChecks candidateChecks
				defer rescueChecks.close()
				at := time.Now()
				rescuePrimary = s.prepareSources(ctx, rescuePrimary, t, p.trace, &rescueChecks)
				rescuePrimary = groupRepostCandidates(rescuePrimary, p.pinID, "")
				p.trace.SourcePreparationDuration += time.Since(at)
				index, nzb, verr := s.validateCandidates(ctx, rescuePrimary, p.trace, p.rcfg.HealthRace)
				if verr == nil && index >= 0 {
					winner := rescuePrimary[index]
					fulfill(winner.rel.ID, allowFulfill || p.slot.Ordinal == 0)
					return s.acceptResolution(ctx, t.Key, rescuePrimary, index, nzb, p.trace), nil
				}
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if errors.Is(verr, errHealthBudget) {
					return nil, verr
				}
				if verr != nil && (slotErr == nil || errors.Is(verr, core.ErrBudgetExhausted)) {
					slotErr = errors.Join(slotErr, verr)
				}
			}
			sameHeight = append(sameHeight, rescueSame...)
			stepDown = append(stepDown, rescueDown...)
		}
	}

	if p.slot.Kind == "language" && !hadLanguageMatch && len(rescuePrimary) == 0 && p.searchErr == nil && rescueErr == nil {
		p.trace.Err = core.ErrVersionLanguageMissing.Error()
		return nil, core.ErrVersionLanguageMissing
	}
	triedSlot := len(slotPrimary)+len(rescuePrimary) > 0 || p.hasExclude
	tryFallback := func(bucket []candidate) (*core.Resolution, error) {
		if len(bucket) == 0 || ctx.Err() != nil {
			return nil, nil
		}
		var fChecks candidateChecks
		defer fChecks.close()
		at := time.Now()
		bucket = s.prepareSources(ctx, bucket, t, p.trace, &fChecks)
		bucket = groupRepostCandidates(bucket, p.pinID, "")
		p.trace.SourcePreparationDuration += time.Since(at)
		index, nzb, verr := s.validateCandidates(ctx, bucket, p.trace, p.rcfg.HealthRace)
		if verr == nil && index >= 0 {
			winner := bucket[index]
			fulfill("", false)
			note := slotFallbackNote(p.slot, matcher.targetH, winner.rel, triedSlot)
			s.log.Info("resolver: playing a lower quality", "title", t.Title, "release_ref", logredact.Fingerprint(winner.rel.ID), "reason", note)
			res := s.acceptResolution(ctx, t.Key, bucket, index, nzb, p.trace)
			res.QualityFallback = note
			p.trace.Downgrade = note
			return res, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, verr
	}

	if res, err := tryFallback(sameHeight); res != nil || ctx.Err() != nil || errors.Is(err, errHealthBudget) {
		return res, err
	} else if err != nil && (slotErr == nil || errors.Is(err, core.ErrBudgetExhausted)) {
		slotErr = errors.Join(slotErr, err)
	}
	for _, tier := range groupStepDownTiers(stepDown) {
		res, err := tryFallback(tier)
		if res != nil || ctx.Err() != nil || errors.Is(err, errHealthBudget) {
			return res, err
		}
		if err != nil && (slotErr == nil || errors.Is(err, core.ErrBudgetExhausted)) {
			slotErr = errors.Join(slotErr, err)
		}
	}
	// When an "alternative" slot (same quality as Auto) has no other copy at
	// Auto's tier and no lower tier exists (e.g. a bitrate cap already brought
	// Auto down to the sole fitting 1080p release), Auto itself is at the same
	// tier — never higher — and serves as the final fallback.
	if shown.ID == "" && p.slot.Kind == "alternative" && auto.ID != "" &&
		(matcher.targetH == 0 || auto.Info.ResolutionTier() == matcher.targetH || (!p.req.PreferredOnly && auto.Info.ResolutionTier() < matcher.targetH)) && ctx.Err() == nil {
		for _, c := range pool {
			if c.rel.ID == auto.ID {
				if res, err := tryFallback([]candidate{c}); res != nil || ctx.Err() != nil {
					return res, err
				} else if err != nil && slotErr == nil {
					slotErr = err
				}
				break
			}
		}
	}

	all := concat(slotPrimary, rescuePrimary, sameHeight, stepDown)
	if res := unverified(all); res != nil {
		return res, nil
	}
	if optimisticErr != nil {
		return nil, optimisticErr
	}
	if errors.Is(p.searchErr, core.ErrStreamLimit) {
		return nil, p.searchErr
	}
	if p.searchErr != nil {
		p.trace.Err = p.searchErr.Error()
		return nil, p.searchErr
	}
	if i, payload, uerr, ok := s.uncachedOutcome(ctx, all, results, p.trace); ok {
		if i >= 0 {
			winner := all[i]
			inPrimary := slices.ContainsFunc(slotPrimary, func(c candidate) bool { return c.rel.ID == winner.rel.ID }) ||
				slices.ContainsFunc(rescuePrimary, func(c candidate) bool { return c.rel.ID == winner.rel.ID })
			if inPrimary && allowFulfill {
				fulfill(winner.rel.ID, true)
			} else {
				fulfill("", false)
			}
			res := s.acceptResolution(ctx, t.Key, all, i, payload, p.trace)
			if !inPrimary {
				note := slotFallbackNote(p.slot, matcher.targetH, winner.rel, triedSlot)
				res.QualityFallback = note
				p.trace.Downgrade = note
			}
			return res, nil
		}
		return nil, uerr
	}
	for _, c := range all {
		ct := &p.trace.Candidates[c.trace]
		if store.IsDatabaseWriteContention(ct.err) {
			p.trace.Err = core.ErrPreparing.Error()
			return nil, fmt.Errorf("%w: %w", core.ErrPreparing, ct.err)
		}
		if errors.Is(ct.err, core.ErrPreparing) {
			p.trace.Err = core.ErrPreparing.Error()
			return nil, ct.err
		}
		if c.rel.StreamProvider != "" && errors.Is(ct.err, core.ErrStreamLimit) {
			p.trace.Err = "provider busy"
			return nil, fmt.Errorf("provider busy: %w", ct.err)
		}
	}
	if slotErr != nil && !errors.Is(slotErr, core.ErrNotAvailable) {
		p.trace.Err = slotErr.Error()
		return nil, slotErr
	}
	p.trace.Err = "no healthy candidates"
	for _, c := range all {
		ct := &p.trace.Candidates[c.trace]
		if ct.Attempted && ct.Rejected {
			return nil, fmt.Errorf("%q: %w: %w", t.Title, core.ErrNotAvailable, core.ErrSourceUnavailable)
		}
	}
	if reqLang != "" && traceHasRequiredProfileLanguageRejection(p.trace) {
		langErr := &core.RequiredAudioLanguageError{Language: releaseparse.LanguageDisplayName(reqLang)}
		p.trace.Err = langErr.Error()
		return nil, fmt.Errorf("%q: %w", t.Title, langErr)
	}
	return nil, fmt.Errorf("%q: %w", t.Title, core.ErrNotAvailable)
}

// DiscVariants discovers full-backup offers on explicit disc playback when
// the display cache is cold. Detail and version listings remain cache-only.
func (s *Service) DiscVariants(ctx context.Context, req core.ResolveRequest, exact string, exclude []string) ([]core.ReleaseVariant, error) {
	if req.Title == nil || s.indexer == nil {
		return nil, nil
	}
	req.Client.Protocol = "vela"
	req.Exclude = append(slices.Clone(req.Exclude), exclude...)
	search := s.searchRequest(ctx, req.Title)
	// The broker validates the selected source during open. Here an eligible
	// offer is enough to proceed while slower indexers finish discovery.
	discProfile := s.ProfileForTitle(ctx, req.Client, req.User, req.Title)
	prep := &searchPreparation{ctx: ctx, svc: s, req: req, search: search, profile: discProfile, seen: make(map[string]bool)}
	offersFor := func(results []core.Release) ([]core.ReleaseVariant, error) {
		if exact != "" {
			// An explicit handle can name a backup outside the visible ranked
			// rows. Filter the search input before applying the offer limit.
			results = slices.DeleteFunc(slices.Clone(results), func(r core.Release) bool { return r.ID != exact })
		}
		return s.versionSlotsWithResults(ctx, req, core.MaxVariants, true, results, true)
	}
	hasEligible := func(results []core.Release) bool {
		offers, err := offersFor(results)
		if err != nil {
			return false
		}
		return slices.ContainsFunc(offers, func(v core.ReleaseVariant) bool {
			return v.DiscFormat != "" && v.Availability != core.VersionUnavailable &&
				(exact == v.Release.ID || exact == "" && (!releaseparse.IsStereo(v.Release.Info.Stereo3D) || releaseparse.AutoStereo(v.Release.Info.Stereo3D, discProfile.ThreeDMode, req.Client)))
		})
	}
	if exact != "" {
		// The handle already names the copy. Playback validates its current
		// health, policy and identity when opening this descriptor.
		rel, ok := s.listedDiscRelease(req.Title.Key, exact)
		if !ok {
			if entry, found := s.searchEntryFor(search); found {
				for _, candidate := range entry.results {
					if candidate.ID == exact {
						rel, ok = candidate, true
						break
					}
				}
			}
		}
		if !ok {
			var item core.RatingKey
			rel, item, ok = s.LookupReleaseMeta(exact)
			ok = ok && item == req.Title.Key
		}
		if format := releaseparse.DiscBackupFormat(rel.Name); ok && format != "" {
			return []core.ReleaseVariant{{ID: rel.ID, Release: rel, DiscFormat: format}}, nil
		}
		if core.DiscPrewarm(ctx) {
			return nil, nil
		}
	}
	prep.offerReady = func(results []core.Release) bool {
		return hasEligible(results)
	}
	ctx = context.WithValue(ctx, searchPreparationKey{}, prep)
	// A complete, unexpired search also answers the ordinary case where
	// there is no disc. An exact offer may come from an older snapshot or
	// partial discovery, so give that request a fresh lookup if needed.
	fresh := len(exclude) > 0
	if !fresh {
		entry, ok := s.searchEntryFor(search)
		if exact != "" || ok && entry.incomplete {
			fresh = !ok || !hasEligible(slices.Clone(entry.results))
		}
	}
	results, _, err := s.searchWithNumbering(ctx, &search, fresh)
	if err != nil {
		return nil, err
	}
	s.rememberReleases(req.Title, results)
	return offersFor(results)
}

func (s *Service) discMenuCandidates(ctx context.Context, req core.ResolveRequest, profile core.QualityProfile, discs []core.Release, pinID string) []candidate {
	if len(discs) == 0 {
		return nil
	}
	menuCtx, search := forVersionMenu(ctx), s.cachedSearchRequest(req.Title)
	candidates, _, err := s.rankCandidatesLocal(menuCtx, req, search, profile, discs, nil, pinID, true)
	if err != nil {
		return nil
	}
	out := rankDiscCandidates(clearIdentityVariants(candidates), pinID)
	if s.resolverCfg().OfferHigherVersions {
		if relaxed, ok := relaxedVariantProfile(profile, req.Client); ok {
			if higher, _, err := s.rankCandidatesLocal(menuCtx, req, search, relaxed, discs, nil, pinID, false); err == nil {
				out = append(out, rankDiscCandidates(clearIdentityVariants(higher), pinID)...)
			}
		}
	}
	return out
}

// rankDiscCandidates preserves the viewer's ordinary candidate ranking while
// treating stereoscopic-only backups as a last resort when a 2D disc exists.
// An owner pin remains authoritative. DVD and Blu-ray otherwise receive no
// format preference here.
func rankDiscCandidates(cands []candidate, pinID string) []candidate {
	cands = pinFirst(cands, pinID)
	start := 0
	if len(cands) > 0 && pinID != "" && cands[0].rel.ID == pinID {
		start = 1
	}
	out := append([]candidate(nil), cands[:start]...)
	for _, c := range cands[start:] {
		if c.preferredStereo {
			out = append(out, c)
		}
	}
	for _, c := range cands[start:] {
		if !c.preferredStereo && !releaseparse.IsStereo(c.rel.Info.Stereo3D) {
			out = append(out, c)
		}
	}
	for _, c := range cands[start:] {
		if !c.preferredStereo && releaseparse.IsStereo(c.rel.Info.Stereo3D) {
			out = append(out, c)
		}
	}
	return out
}
