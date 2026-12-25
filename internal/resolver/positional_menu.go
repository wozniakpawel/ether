package resolver

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// A positional (Plex) menu names each version by its position (mediaIndex),
// and a Plex app sends back a position it kept from an earlier list. The file
// behind a listed position must therefore not change because of anything the
// viewer did not do: a play, a background verification, a recheck, a restart
// or an expired search cache.
//
// Its rows are a function of four inputs only: the owner's configuration, the
// owner's pin, the viewer's own pick (which moves Auto, never another row),
// and the title's release set (the completed search plus the owner's pin and
// local files). The release set is put into one total order that uses only
// facts of each release's descriptor and the viewer's profile, never its
// health, readiness, seeders, age, probes or play history (stableMenuOrder).
// Every row takes the first file in that order that fits it (positionalPicks).
// A release that joins or leaves the set therefore changes only rows behind
// its own place in that order; every row in front keeps its file.
//
// The list has one layout (positionalLayout): Auto, the configured tiers in
// configured order (Plex always lists them, empty until a file fills them),
// then every other listed file in the stable order. Rows that come and go
// with the release set sit behind the rows that never do.

// stableMenuLess orders candidates for a positional menu. pinID leads, then
// the owner's local files, then the profile's static quality keys, the
// resolution, the owner's protocol and indexer preferences, the size, and
// finally the file identity, so the order is total.
func stableMenuLess(a, b candidate, profile core.QualityProfile, pinID string) int {
	if pinID != "" {
		if pa, pb := a.rel.ID == pinID, b.rel.ID == pinID; pa != pb {
			return comparePreferred(pa, pb)
		}
	}
	if c := comparePreferred(a.localFirst, b.localFirst); c != 0 {
		return c
	}
	if c := comparePreferred(!a.identityWeak, !b.identityWeak); c != 0 {
		return c
	}
	if c := comparePreferred(a.seasonEvidence, b.seasonEvidence); c != 0 {
		return c
	}
	if c := comparePreferred(a.preferredStereo, b.preferredStereo); c != 0 {
		return c
	}
	if c := comparePreferred(!releaseparse.IsStereo(a.rel.Info.Stereo3D), !releaseparse.IsStereo(b.rel.Info.Stereo3D)); c != 0 {
		return c
	}
	if c := comparePreferred(!a.belowScore, !b.belowScore); c != 0 {
		return c
	}
	if c := comparePreferred(!a.fallback, !b.fallback); c != 0 {
		return c
	}
	if c := cmp.Compare(a.policy.Fallback, b.policy.Fallback); c != 0 {
		return c
	}
	ta, tb := a.rel.Info.ResolutionTier(), b.rel.Info.ResolutionTier()
	if c := cmp.Compare(core.QualityPosition(profile.QualityOrder, b.rel.Info, tb), core.QualityPosition(profile.QualityOrder, a.rel.Info, ta)); c != 0 {
		return c
	}
	if c := cmp.Compare(b.keys.revision, a.keys.revision); c != 0 {
		return c
	}
	if c := cmp.Compare(b.cf, a.cf); c != 0 {
		return c
	}
	if c := cmp.Compare(tb, ta); c != 0 {
		return c
	}
	if c := comparePreferred(a.keys.protocol, b.keys.protocol); c != 0 {
		return c
	}
	if c := cmp.Compare(a.keys.priority, b.keys.priority); c != 0 {
		return c
	}
	if c := comparePreferred(!a.keys.pack, !b.keys.pack); c != 0 {
		return c
	}
	if a.keys.pack == b.keys.pack {
		if c := cmp.Compare(b.rel.Size, a.rel.Size); c != 0 {
			return c
		}
	}
	return strings.Compare(stableFileIdentity(a.rel), stableFileIdentity(b.rel))
}

// stableFileIdentity names a file the same way on every read.
func stableFileIdentity(r core.Release) string {
	scope := r.SelectedFileScope()
	return fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%d\x00%t\x00%d\x00%d", r.ID, scope.InfoHash, scope.File, scope.Path, scope.FileIndex, scope.HasFileIndex, scope.Season, scope.Episode)
}

// stableMenuOrder sorts a copy of cands into the positional menu's total order.
func stableMenuOrder(cands []candidate, profile core.QualityProfile, pinID string) []candidate {
	out := slices.Clone(cands)
	slices.SortStableFunc(out, func(a, b candidate) int { return stableMenuLess(a, b, profile, pinID) })
	return out
}

// stableMenuRanks numbers every file of the given ordered lists by its place
// in the stable order (1-based). Files the lists share keep one number.
func stableMenuRanks(profile core.QualityProfile, pinID string, lists ...[]candidate) map[string]int {
	var all []candidate
	seen := map[string]bool{}
	for _, list := range lists {
		for _, c := range list {
			id := stableFileIdentity(c.rel)
			if c.rel.ID == "" || seen[id] {
				continue
			}
			seen[id] = true
			all = append(all, c)
		}
	}
	all = stableMenuOrder(all, profile, pinID)
	ranks := make(map[string]int, len(all))
	for i, c := range all {
		ranks[stableFileIdentity(c.rel)] = i + 1
	}
	return ranks
}

// positionalPicks fills every configured slot of a positional menu from the
// stable order. Auto's slot holds the anchor (the first file in that order).
// A tier, resolution or language row takes the first file that fits it, the
// anchor's file included, so its presence and its file never depend on which
// file Auto presents. An alternative takes the next file of the anchor's own
// quality, and a distinct row the next file of a quality not yet listed.
// Each file fills at most one row (resolution rows may repeat a file).
func (s *Service) positionalPicks(slots []versionSlot, pool []candidate, anchor core.Release, original string) []core.Release {
	out := make([]core.Release, len(slots))
	var picked []core.Release
	keys := map[string]bool{}
	anchorKey := ""
	if anchor.ID != "" {
		anchorKey = variantKey(anchor.Info)
		keys[anchorKey] = true
	}
	for i, slot := range slots {
		if slot.Kind == "auto" {
			out[i] = anchor
			continue
		}
		for _, c := range pool {
			r := c.rel
			if slot.Kind == "resolution" {
				if slot.matchesResolution(r.Info) {
					out[i] = r
					break
				}
				continue
			}
			if containsReleaseFile(picked, r) {
				continue
			}
			match := false
			switch slot.Kind {
			case "tier":
				match = r.Info.ResolutionTier() == core.ResolutionTier(0, slot.Height) && (slot.Source == "" || sourceClass(r.Info.Source) == slot.Source)
			case "alternative":
				match = anchorKey != "" && !sameReleaseFile(r, anchor) && variantKey(r.Info) == anchorKey
			case "distinct":
				match = anchor.ID != "" && !sameReleaseFile(r, anchor) && !keys[variantKey(r.Info)]
			case "language":
				match = languageCovered(descriptorAudioLanguages(r, original), slot.Language)
			}
			if match {
				out[i] = r
				picked = append(picked, r)
				keys[variantKey(r.Info)] = true
				break
			}
		}
	}
	return out
}

// positionalMenuPicks is menuSlotPicks for a positional menu: a language slot
// no file covers is dropped and the plan rebuilt, as on any menu.
func (s *Service) positionalMenuPicks(profile core.QualityProfile, req core.ResolveRequest, limit int, langs []string, pool []candidate, anchor core.Release) ([]versionSlot, []core.Release) {
	original := titleOriginalLanguage(req.Title)
	if len(pool) == 0 {
		langs = slices.DeleteFunc(slices.Clone(langs), func(lang string) bool {
			return languageCovered([]string{original}, lang)
		})
	}
	for {
		slots := s.configuredSlots(profile, req.Client, limit, langs)
		picks := s.positionalPicks(slots, pool, anchor, original)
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

// fixedPositionalSlot reports a configured row that Plex always lists, filled
// or not: a named resolution tier. Every other row is listed only while a
// file fills it.
func fixedPositionalSlot(slot versionSlot) bool {
	return core.VersionSlotSelector(slot).NamesResolution()
}

func fixedPositionalRow(v core.ReleaseVariant) bool {
	if v.Auto {
		return false
	}
	slot, ok := parseVersionSlot(v.ID)
	return ok && fixedPositionalSlot(slot)
}

// positionalLayout puts a positional menu into its one layout: Auto, the
// leading rows (positionalPool.leadingRow) from the highest resolution down
// (configured order within a resolution), then every other row by its
// file's place in the stable order (rows the order does not know keep their
// relative order, after the ranked ones). A release joining the set can
// therefore change only rows behind its own place in that order.
func positionalLayout(versions []core.ReleaseVariant, ranks map[string]int, leading func(core.ReleaseVariant) bool) []core.ReleaseVariant {
	if len(versions) == 0 {
		return versions
	}
	start := 0
	if versions[0].Auto {
		start = 1
	}
	var fixed, rest []core.ReleaseVariant
	for _, v := range versions[start:] {
		if leading(v) {
			fixed = append(fixed, v)
		} else {
			rest = append(rest, v)
		}
	}
	slices.SortStableFunc(fixed, func(a, b core.ReleaseVariant) int {
		sa, _ := parseVersionSlot(a.ID)
		sb, _ := parseVersionSlot(b.ID)
		return cmp.Compare(sb.Height, sa.Height)
	})
	rank := func(v core.ReleaseVariant) int {
		if r, ok := ranks[stableFileIdentity(v.Release)]; ok {
			return r
		}
		return len(ranks) + 1
	}
	slices.SortStableFunc(rest, func(a, b core.ReleaseVariant) int { return cmp.Compare(rank(a), rank(b)) })
	out := make([]core.ReleaseVariant, 0, len(versions))
	out = append(out, versions[:start]...)
	out = append(out, fixed...)
	return append(out, rest...)
}

type probeCandidatesKey struct{}

// withProbeCandidates marks a version list built only to choose which files
// to probe ahead of play (WatchVersionSlots), never shown to a client. A
// positional menu then fills its rows from a search still in progress, so
// the files likely to fill them are probed while the slower indexers finish
// (#715). A probe is per file: a file that ends up behind no row costs one
// bounded probe and changes no list.
func withProbeCandidates(ctx context.Context) context.Context {
	return context.WithValue(ctx, probeCandidatesKey{}, true)
}

func probeCandidates(ctx context.Context) bool {
	on, _ := ctx.Value(probeCandidatesKey{}).(bool)
	return on
}

// positionalPool is what a positional menu fills its rows from: the title's
// release set (release_set.go) with the owner's pin and local files, ranked
// from descriptors only (rankDescriptors) and put into the stable order.
// Every Plex read, positionalSlotOffer and resolveVersionSlot use this one
// pool, so a row names the same file on all of them.
type positionalPool struct {
	// strict is the profile's pool; rows is the pool rows are filled from
	// (the relaxed profile's when higher versions are offered), 3D copies
	// split out into stereo.
	strict, rows, stereo []candidate
	// anchor is the first file of the order (the owner's pin, if any).
	anchor core.Release
	// ranks numbers every file by its place in the stable order; batch is
	// the search that added it to the set (0: the owner's pin;
	// localFileBatch: a local file), and firstBatch the set's first search.
	ranks      map[string]int
	batch      map[string]int
	firstBatch int
	// known: a search for the title has completed (the set is known).
	known bool
	// listsEmptyRows: the client also lists a named resolution row that no
	// file fills (Plex).
	listsEmptyRows bool
	revision       uint64
	// full maps a member to the release this process's search found
	// for it, which a row offers.
	full map[string]core.Release
	// members is the set, as Auto may present it.
	members []core.Release
}

// localFileBatch is a local file's batch: after every search's.
const localFileBatch = math.MaxInt32

// leadingRow reports a listed row that leads the list (the fixed block):
// a named resolution row that a file of the set's first search or the
// owner's pin can fill. Those rows are filled from the moment the
// set is known and stay filled (the set only grows), so the block never
// gains a row in front of one a client was shown. A named resolution row
// that only a later search could fill is listed by its file's place in the
// stable order, like any other row, behind the files ahead of it. Plex lists
// these rows from the first read on, so there they always lead.
func (p positionalPool) leadingRow(v core.ReleaseVariant) bool {
	if !fixedPositionalRow(v) {
		return false
	}
	if p.listsEmptyRows {
		return true
	}
	slot, ok := parseVersionSlot(v.ID)
	if !ok {
		return false
	}
	for _, c := range p.rows {
		if !p.inFirstBatch(c.rel) {
			continue
		}
		if slot.Kind == "resolution" && slot.matchesResolution(c.rel.Info) ||
			slot.Kind == "tier" && c.rel.Info.ResolutionTier() == core.ResolutionTier(0, slot.Height) && (slot.Source == "" || sourceClass(c.rel.Info.Source) == slot.Source) {
			return true
		}
	}
	return false
}

func (p positionalPool) memberID(r core.Release) string {
	if _, ok := p.batch[r.ID]; ok {
		return r.ID
	}
	if r.Target != nil && r.Target.PackID != "" {
		if _, ok := p.batch[r.Target.PackID]; ok {
			return r.Target.PackID
		}
	}
	return r.ID
}

// inFirstBatch reports a file the set held after its first search (or the
// owner's pin or a local file).
func (p positionalPool) inFirstBatch(r core.Release) bool {
	b, ok := p.batch[p.memberID(r)]
	return ok && b <= p.firstBatch
}

// offered is the release a row offers for a ranked member: the ranked
// descriptor, with the fields only this process's search knows (a plugin's
// descriptor reference, merged copies) when it found the release.
func (p positionalPool) offered(r core.Release) core.Release {
	full, ok := p.full[p.memberID(r)]
	if !ok {
		return r
	}
	// r's stored form (its JSON fields), decoded into fresh memory: the
	// pool's releases are shared by concurrent reads and never written.
	data, err := json.Marshal(r)
	if err != nil {
		return r
	}
	var ranked core.Release
	if json.Unmarshal(data, &ranked) != nil {
		return r
	}
	full.Target, full.Fallbacks = nil, slices.Clone(full.Fallbacks)
	out := reflect.ValueOf(&full).Elem()
	in := reflect.ValueOf(ranked)
	for i := range out.NumField() {
		f := out.Type().Field(i)
		if !f.IsExported() || f.Tag.Get("json") == "-" || in.Field(i).IsZero() {
			continue
		}
		out.Field(i).Set(in.Field(i))
	}
	return full
}

// descriptorPoolCache keeps the pools read last. One holds each release of
// its title several times, so they are bounded by those.
type descriptorPoolCache struct {
	mu    sync.Mutex
	pools *lru.Cache[[32]byte, positionalPool]
	used  time.Time
}

func (c *descriptorPoolCache) get(key [32]byte, now time.Time) (positionalPool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pools == nil {
		return positionalPool{}, false
	}
	c.used = now
	return c.pools.Get(key)
}

func (c *descriptorPoolCache) put(key [32]byte, p positionalPool, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pools == nil {
		c.pools = lru.New(lru.Options[[32]byte, positionalPool]{MaxEntries: 256, MaxCost: int64(heldReleaseLimit() / 2),
			Cost: func(_ [32]byte, p positionalPool) int64 {
				return int64(1 + len(p.strict) + len(p.rows) + len(p.stereo) + len(p.members) + len(p.full))
			}})
	}
	c.used = now
	c.pools.Add(key, p)
}

func (c *descriptorPoolCache) reset() {
	c.mu.Lock()
	c.pools = nil
	c.mu.Unlock()
}

// dropIdle forgets the pools once no menu read one for releaseSetIdle.
func (c *descriptorPoolCache) dropIdle(now time.Time) {
	c.mu.Lock()
	if now.Sub(c.used) >= releaseSetIdle {
		c.pools = nil
	}
	c.mu.Unlock()
}

// rankDescriptors ranks releases from their descriptors and the owner's
// static rules only: the parsed name, the indexer's stated audio, the size,
// the quality, owner rules evaluated on the descriptor, the owner's blocks.
// No probe, health, readiness, verification, runtime or title-warm verdict
// and no plugin or SeaDex score reaches it, and it reads no clock, so the
// same releases rank the same on every read, on every node, after a restart.
func (s *Service) rankDescriptors(ctx context.Context, req core.ResolveRequest, profile core.QualityProfile, releases []core.Release, pinID string) ([]candidate, error) {
	ctx = forVersionMenu(core.WithLocalResponse(ctx))
	cands, _, err := s.rankCandidatesWith(ctx, req, s.titleSearchRequest(req.Title), profile, releases, nil, pinID, rankEnv{descriptorOnly: true})
	return cands, err
}

// descriptorAudioLanguages are a release's audio languages as its
// descriptor states them (never a probe's).
func descriptorAudioLanguages(rel core.Release, original string) []string {
	return estimateAudioLanguages(rel.Info, original, rel.SourceLanguage)
}

// menuRequest is req as a menu reads it: no pick, exclusion or history.
func menuRequest(req core.ResolveRequest) core.ResolveRequest {
	req.Prefer, req.PreferredOnly = "", false
	req.Exclude, req.ExcludeReleases, req.SetAsideSlow = nil, nil, nil
	req.PlayedRelease, req.PlayedSelector, req.PlayedReleaseRecord = "", "", nil
	req.PresentedAudioLanguages = nil
	req.ResumePlayback = false
	return req
}

func (s *Service) positionalPoolKey(key core.RatingKey, revision uint64, req core.ResolveRequest, profile core.QualityProfile, langs []string, pinID string, localFiles []core.Release, higher bool) ([32]byte, bool) {
	t := req.Title
	var local []string
	for _, r := range localFiles {
		local = append(local, stableFileIdentity(r))
	}
	var user any
	if req.User != nil {
		user = struct {
			ID          int64
			Audio, Subs []string
		}{req.User.ID, req.User.AudioLanguages, req.User.SubtitleLanguages}
	}
	data, err := json.Marshal(struct {
		Key      core.RatingKey
		Revision uint64
		Title    string
		Lang     string
		Runtime  any
		Caps     core.ClientCaps
		User     any
		Profile  core.QualityProfile
		Langs    []string
		Pin      string
		Local    []string
		Higher   bool
	}{key, revision, searchCacheKey(s.titleSearchRequest(t)), titleOriginalLanguage(t), t.Runtime, req.Client, user, profile, langs, pinID, local, higher})
	if err != nil {
		return [32]byte{}, false
	}
	return sha256.Sum256(data), true
}

// positionalMenuPool builds a positional menu's pool, or reads it from the
// memo: it is a function of the release set's revision, the owner's pin and
// local files, the configuration and the viewer's profile and device, so a
// Plex read ranks a title's set once, not on every request. live adds the
// releases of a search still in progress, only for choosing which files to
// probe (probeCandidates), never for a list a client sees. searchWarm marks
// a search that completed in this process (an empty one leaves no members).
// Until the set is known the pool is empty: the menu lists Auto alone, which
// every later list starts with.
func (s *Service) positionalMenuPool(ctx context.Context, req core.ResolveRequest, profile core.QualityProfile, langs []string, live []core.Release, searchWarm bool) positionalPool {
	t := req.Title
	req = menuRequest(req)
	members, revision, hasMembers := s.releaseSetFor(ctx, t.Key)
	pinID := ""
	var pinRel core.Release
	if pin, ok := s.PinFor(t.Key); ok && !req.Client.Download {
		pinID, pinRel = pin.Release.ID, pin.Release
	}
	known := hasMembers || searchWarm || len(live) > 0
	var local []core.Release
	if known {
		local = s.nativeLocalFilesFor(ctx, req)
	}
	higher := s.resolverCfg().OfferHigherVersions
	memo := len(live) == 0
	var key [32]byte
	if memo {
		key, memo = s.positionalPoolKey(t.Key, revision, req, profile, langs, pinID+"\x00"+strconv.FormatBool(known), local, higher)
		if memo {
			if p, ok := s.descriptorPools.get(key, s.now()); ok {
				return p
			}
		}
	}
	p := positionalPool{known: known, listsEmptyRows: req.Client.Protocol == "plex", revision: revision, batch: map[string]int{}, full: map[string]core.Release{}}
	if known {
		var evidence []core.Release
		p.firstBatch = -1
		for _, m := range members {
			evidence = append(evidence, m.rel)
			p.batch[m.rel.ID] = m.batch
			if m.full != nil {
				p.full[m.rel.ID] = *m.full
				p.members = append(p.members, *m.full)
			} else {
				p.members = append(p.members, m.rel)
			}
			if p.firstBatch < 0 || m.batch < p.firstBatch {
				p.firstBatch = m.batch
			}
		}
		p.firstBatch = max(p.firstBatch, 0)
		for _, r := range live {
			if _, ok := p.batch[r.ID]; !ok {
				evidence = append(evidence, r)
				p.batch[r.ID] = p.firstBatch
			}
		}
		if pinID != "" {
			evidence = withRelease(evidence, pinRel)
			p.batch[pinID] = 0
		}
		for _, r := range local {
			evidence = withRelease(evidence, r)
			// A local file can be added at any time (the set does not
			// record it), so it never fills a leading row: its rows are
			// listed by its place in the order, ahead of every streaming
			// copy, and a file added later moves no row ahead of it.
			if _, member := p.batch[r.ID]; !member {
				p.batch[r.ID] = localFileBatch
			}
		}
		original := titleOriginalLanguage(t)
		langsOf := func(r core.Release) []string { return descriptorAudioLanguages(r, original) }
		if cands, err := s.rankDescriptors(ctx, req, profile, evidence, pinID); err == nil {
			p.strict = stableMenuOrder(pinFirst(s.menuAudioCandidatesWith(clearIdentityVariants(cands), langs, t, langsOf), pinID), profile, pinID)
		}
		rows := p.strict
		if higher {
			if relaxed, ok := relaxedVariantProfile(profile, req.Client); ok {
				if cands, err := s.rankDescriptors(ctx, req, relaxed, evidence, pinID); err == nil {
					rows = stableMenuOrder(pinFirst(s.menuAudioCandidatesWith(clearIdentityVariants(cands), langs, t, langsOf), pinID), relaxed, pinID)
				}
			}
		}
		p.stereo, p.rows = splitStereoCandidates(rows)
		p.anchor, _ = s.slotAutoWithSource(ctx, req, s.autoVersionCandidates(req.Client, profile, p.strict), nil, nil)
	}
	p.ranks = stableMenuRanks(profile, pinID, p.strict, p.rows, p.stereo)
	if memo {
		s.descriptorPools.put(key, p, s.now())
	}
	return p
}

// ordered is every file of the pool (strict, rows and 3D copies) once, in
// the stable order.
func (p positionalPool) ordered() []candidate {
	var out []candidate
	seen := map[string]bool{}
	for _, list := range [][]candidate{p.strict, p.rows, p.stereo} {
		for _, c := range list {
			id := stableFileIdentity(c.rel)
			if c.rel.ID == "" || seen[id] {
				continue
			}
			seen[id] = true
			out = append(out, c)
		}
	}
	slices.SortStableFunc(out, func(a, b candidate) int {
		return cmp.Compare(p.ranks[stableFileIdentity(a.rel)], p.ranks[stableFileIdentity(b.rel)])
	})
	return out
}
