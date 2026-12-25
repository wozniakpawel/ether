package livetv

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"
)

// ChannelInputMerge configures regex/pattern-based stream merging on a target
// IPTV channel. Matching imported channels attach their streams to the target
// channel's StreamSources (up to MaxChannelInputs) and are optionally hidden as
// standalone lineup entries without deleting their stored channel rows.
type ChannelInputMerge struct {
	Rules          []OwnerGroupRule `json:"rules,omitempty"`
	Match          string           `json:"match,omitempty"`
	HideDuplicates *bool            `json:"hideDuplicates,omitempty"`
}

func (m *ChannelInputMerge) hideDuplicatesEnabled() bool {
	return m != nil && (m.HideDuplicates == nil || *m.HideDuplicates)
}

func hasInputMergeRules(c Channel) bool {
	return c.Kind == "iptv" && c.InputMerge != nil && len(c.InputMerge.Rules) > 0
}

func hasMergedStreamSources(c Channel) bool {
	for i := range c.StreamSources {
		if c.StreamSources[i].MergedFrom != "" {
			return true
		}
	}
	return false
}

func normalizeChannelInputMerge(m *ChannelInputMerge) (*ChannelInputMerge, error) {
	if m == nil || len(m.Rules) == 0 {
		return nil, nil
	}
	rules, match, err := validateOwnerGroupRules(m.Rules, m.Match, false)
	if err != nil {
		return nil, err
	}
	if len(rules) == 0 {
		return nil, nil
	}
	var hide *bool
	if m.HideDuplicates != nil && !*m.HideDuplicates {
		v := false
		hide = &v
	}
	return &ChannelInputMerge{
		Rules:          rules,
		Match:          match,
		HideDuplicates: hide,
	}, nil
}

// Quality tiers ordered best-first: 4K/UHD > FHD/1080 > HD/720 > untagged > SD.
const (
	qualityTier4K      = 0
	qualityTierFHD     = 1
	qualityTierHD      = 2
	qualityTierUnknown = 3
	qualityTierSD      = 4
)

// heightQualityTier is the tier of a measured picture.
func heightQualityTier(height int) (int, string) {
	switch heightToStep(height) {
	case 6:
		return qualityTier4K, "4K"
	case 4:
		return qualityTierFHD, "FHD"
	case 3:
		return qualityTierHD, "HD"
	}
	return qualityTierSD, "SD"
}

func streamQualityTier(names ...string) (int, string) {
	best := qualityTierUnknown
	sawSD := false
	for _, raw := range names {
		if raw == "" {
			continue
		}
		lower := strings.ToLower(raw)
		start := -1
		for i := 0; i <= len(lower); i++ {
			var ch byte
			if i < len(lower) {
				ch = lower[i]
			}
			isAlnum := (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9')
			if isAlnum {
				if start < 0 {
					start = i
				}
				continue
			}
			if start < 0 {
				continue
			}
			tok := lower[start:i]
			start = -1
			tier, isMarker, _ := classifyQualityToken(tok)
			if !isMarker {
				continue
			}
			switch tier {
			case qualityTier4K:
				return qualityTier4K, "4K"
			case qualityTierFHD:
				if qualityTierFHD < best {
					best = qualityTierFHD
				}
			case qualityTierHD:
				if qualityTierHD < best {
					best = qualityTierHD
				}
			case qualityTierSD:
				sawSD = true
			}
		}
	}
	switch best {
	case qualityTierFHD:
		return qualityTierFHD, "FHD"
	case qualityTierHD:
		return qualityTierHD, "HD"
	default:
		if sawSD {
			return qualityTierSD, "SD"
		}
		return qualityTierUnknown, ""
	}
}

func sourcePriorityKey(s Source) int {
	if s.Priority > 0 {
		return s.Priority
	}
	return 1 << 30
}

func sortSourcesByPriority(srcs []Source) {
	sort.SliceStable(srcs, func(i, j int) bool {
		pi, pj := sourcePriorityKey(srcs[i]), sourcePriorityKey(srcs[j])
		if pi != pj {
			return pi < pj
		}
		return srcs[i].ID < srcs[j].ID
	})
}

const unrankedSourcePriority = 1 << 29

func buildSourcePriorityMaps(srcs []Source) (names map[string]string, ranks map[string]int) {
	ordered := slices.Clone(srcs)
	sortSourcesByPriority(ordered)
	names = make(map[string]string, len(ordered))
	ranks = make(map[string]int, len(ordered))
	for i, s := range ordered {
		if s.Name != "" {
			names[s.ID] = s.Name
		}
		ranks[s.ID] = i + 1
	}
	return names, ranks
}

// inputMergeIndex is the preview's immutable view of one lineup revision.
type inputMergeIndex struct {
	rev         int64
	channels    []Channel
	byID        map[string]int
	sourceNames map[string]string
	sourceRanks map[string]int
}

func (s *Service) previewMergeIndex(ctx context.Context) (*inputMergeIndex, error) {
	for {
		var rev int64
		if err := s.o.DB.QueryRowContext(ctx, `SELECT generation FROM livetv_channel_epoch WHERE id=1`).Scan(&rev); err != nil {
			return nil, err
		}
		s.inputMergeMu.Lock()
		cached := s.inputMergeIdx
		s.inputMergeMu.Unlock()
		if cached != nil && cached.rev == rev {
			return cached, nil
		}

		cs, err := s.chanSnap.read(ctx, s.o.DB, rev, s.o.DB)
		if err != nil {
			return nil, err
		}
		srcs, err := s.sourcesTx(ctx, s.o.DB)
		if err != nil {
			return nil, err
		}
		// Both reads must describe the same revision. Source order changes
		// bump this epoch even when a channel's row stays the same.
		var current int64
		if err := s.o.DB.QueryRowContext(ctx, `SELECT generation FROM livetv_channel_epoch WHERE id=1`).Scan(&current); err != nil {
			return nil, err
		}
		if current != rev {
			continue
		}
		names, ranks := buildSourcePriorityMaps(srcs)
		idx := &inputMergeIndex{
			rev: rev, channels: orderedMergeChannels(cs),
			byID: make(map[string]int), sourceNames: names, sourceRanks: ranks,
		}
		for i, c := range idx.channels {
			idx.byID[c.ID] = i
		}
		s.inputMergeMu.Lock()
		if s.inputMergeIdx == nil || s.inputMergeIdx.rev <= rev {
			s.inputMergeIdx = idx
		}
		s.inputMergeMu.Unlock()
		return idx, nil
	}
}

func (s *Service) sourcesTx(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}) ([]Source, error) {
	rows, err := q.QueryContext(ctx, `SELECT data FROM livetv_sources ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Source
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		src, _, err := s.decodeSource(raw)
		if err != nil {
			return nil, err
		}
		out = append(out, src)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sortSourcesByPriority(out)
	return out, nil
}

// channelOwnBaseStreams returns configured inputs, excluding derived backups.
func channelOwnBaseStreams(c Channel) []StreamSource {
	if len(c.StreamSources) == 0 {
		// Legacy channels stored just their own StreamURL.
		if !validStreamURL(strings.TrimSpace(c.StreamURL)) {
			return nil
		}
		id, name := stableID(c.ID, "primary"), "Primary stream"
		if c.SourceID != "" {
			id, name = stableID(c.ID, "playlist"), "Imported stream"
		}
		src := StreamSource{ID: id, Name: name, URL: strings.TrimSpace(c.StreamURL), Enabled: true}
		src.setArchive(c.nativeArchive(""))
		return []StreamSource{src}
	}
	var own []StreamSource
	for _, src := range c.StreamSources {
		if src.MergedFrom == "" && src.AutoFrom == "" {
			own = append(own, src)
		}
	}
	return own
}

func effectiveInputSourceID(target Channel, src StreamSource) string {
	if src.AuthSourceID != "" {
		return src.AuthSourceID
	}
	if target.SourceID != "" && (src.ID == stableID(target.ID, "playlist") || src.ID == stableID(target.ID, "primary")) {
		return target.SourceID
	}
	return ""
}

type mergeInputCandidate struct {
	input        StreamSource
	channel      *Channel
	donorInputID string
	sourceID     string
	sourceRank   int
	qualityRank  int
	quality      string
	ownPrimary   bool
	saved        bool
	included     bool
}

type channelMergePlan struct {
	candidates []mergeInputCandidate
	matchCount int
}

func orderedMergeChannels(cs []Channel) []Channel {
	donors := iptvOnly(cs)
	slices.SortFunc(donors, func(a, b Channel) int {
		if cmp := parseNumberKey(a.Number).compare(parseNumberKey(b.Number)); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.ID, b.ID)
	})
	return donors
}

// keepInputPlaces returns the order now, with the inputs that only before knows
// put back behind the one they followed. The number kept is bounded: a provider
// can invent new inputs at every refresh.
func keepInputPlaces(now, before []string) []string {
	out := slices.Clone(now)
	if len(out) == 0 {
		return slices.Clone(before)
	}
	for i, id := range before {
		if len(out) >= 4*MaxChannelInputs {
			break
		}
		if slices.Contains(out, id) {
			continue
		}
		at := 0
		if i > 0 {
			at = slices.Index(out, before[i-1]) + 1
		}
		out = slices.Insert(out, at, id)
	}
	return out
}

// measuredHeight is the picture height Ether has seen on a channel's input, 0
// when it never opened it.
type measuredHeight func(channelID string, src StreamSource) int

func planChannelMerge(target *Channel, donors []Channel, rule *compiledOwnerGroup, ranks map[string]int, height measuredHeight) channelMergePlan {
	var plan channelMergePlan
	usedIDs := map[string]bool{}
	nativeURLs := map[string]bool{}
	previous := make(map[string]StreamSource, len(target.StreamSources))
	place := make(map[string]int, len(target.OwnerInputOrder))
	for i, id := range target.OwnerInputOrder {
		place[id] = i
	}
	for _, src := range target.StreamSources {
		if src.MergedFrom != "" {
			previous[src.ID] = src
		}
	}
	rank := func(input StreamSource, channel *Channel, donorInputID string, ownPrimary, saved bool, qualityNames ...string) mergeInputCandidate {
		sourceID := effectiveInputSourceID(*target, input)
		sourceRank := unrankedSourcePriority
		if sourceID != "" {
			sourceRank = unrankedSourcePriority - 1
			if r, ok := ranks[sourceID]; ok {
				sourceRank = r
			}
		}
		// What the stream really is counts before what its name says.
		h := height(target.ID, input)
		if h == 0 && channel.ID != target.ID {
			h = height(channel.ID, StreamSource{ID: donorInputID, URL: input.URL})
		}
		qualityRank, quality := streamQualityTier(qualityNames...)
		if h > 0 {
			qualityRank, quality = heightQualityTier(h)
		}
		return mergeInputCandidate{
			input: input, channel: channel, donorInputID: donorInputID, sourceID: sourceID,
			sourceRank: sourceRank, qualityRank: qualityRank, quality: quality,
			ownPrimary: ownPrimary, saved: saved,
		}
	}

	for _, src := range channelOwnBaseStreams(*target) {
		src.URL = strings.TrimSpace(src.URL)
		if !validStreamURL(src.URL) {
			continue
		}
		if src.ID == "" {
			src.ID = stableID(target.ID, src.URL)
		}
		usedIDs[src.ID], nativeURLs[src.URL] = true, true
		primary := src.ID == stableID(target.ID, "playlist") || src.ID == stableID(target.ID, "primary")
		names := []string{src.Name}
		if primary {
			names = append(names, target.TvgName, target.sourceName())
		}
		plan.candidates = append(plan.candidates, rank(src, target, "", primary, true, names...))
	}
	native := slices.Clone(plan.candidates)

	for i := range donors {
		donor := &donors[i]
		if donor.ID == target.ID || hasInputMergeRules(*donor) || !rule.matchesChannel(*donor) {
			continue
		}
		matched := false
		for _, src := range channelOwnBaseStreams(*donor) {
			src.URL = strings.TrimSpace(src.URL)
			if !validStreamURL(src.URL) {
				continue
			}
			matched = true
			if nativeURLs[src.URL] {
				continue
			}
			id := "merge-" + stableID(donor.ID, src.ID)
			if isAddonInput(src.ID) {
				id = AddonInputPrefix + id
			}
			// Native input IDs can be owner supplied. Keep those IDs even if
			// one happens to equal a generated attachment ID.
			for suffix := 1; usedIDs[id]; suffix++ {
				id = fmt.Sprintf("%s-%d", id, suffix)
			}
			usedIDs[id] = true
			input, saved := syncMergedDonorInput(*donor, src, id, previous)
			plan.candidates = append(plan.candidates, rank(input, donor, src.ID, false, saved, src.Name, donor.sourceName(), donor.TvgName))
		}
		if matched {
			plan.matchCount++
		}
	}

	sort.SliceStable(plan.candidates, func(i, j int) bool {
		a, b := plan.candidates[i], plan.candidates[j]
		x, xOK := place[a.input.ID]
		y, yOK := place[b.input.ID]
		if xOK && yOK {
			return x < y
		}
		if xOK != yOK {
			return xOK // new feeds follow the owner's order
		}
		if a.sourceRank != b.sourceRank {
			return a.sourceRank < b.sourceRank
		}
		if a.qualityRank != b.qualityRank {
			return a.qualityRank < b.qualityRank
		}
		return a.ownPrimary && !b.ownPrimary
	})

	// The owner's inputs keep their relative order even when an attachment
	// takes first place. Reserve their slots before selecting donor feeds.
	available := MaxChannelInputs - len(native)
	nextNative := 0
	seenURLs := make(map[string]bool, len(plan.candidates))
	plan.candidates = slices.DeleteFunc(plan.candidates, func(c mergeInputCandidate) bool {
		if seenURLs[c.input.URL] {
			return true
		}
		seenURLs[c.input.URL] = true
		return false
	})
	var firstIncluded *mergeInputCandidate
	hasEnabled := false
	for i := range plan.candidates {
		c := &plan.candidates[i]
		if c.input.MergedFrom == "" {
			if target.OwnerStreamSources {
				*c = native[nextNative]
				nextNative++
			}
			c.included = true
		} else if available > 0 {
			c.included = true
			available--
		}
		if c.included {
			if firstIncluded == nil {
				firstIncluded = c
			}
			hasEnabled = hasEnabled || c.input.Enabled
		}
	}
	if target.Enabled && !hasEnabled && firstIncluded != nil {
		firstIncluded.input.Enabled = true
	}
	return plan
}

func syncMergedDonorInput(donor Channel, donorSrc StreamSource, id string, prev map[string]StreamSource) (StreamSource, bool) {
	name := strings.TrimSpace(donor.Name)
	if donorSrc.Name != "" && donorSrc.Name != "Imported stream" && donorSrc.Name != "Primary stream" {
		name = strings.TrimSpace(donorSrc.Name)
	}
	if name == "" {
		name = "Imported stream"
	}

	existing, saved := prev[id]
	if !saved {
		// Older rows kept the donor input ID as-is. Match that row only
		// when it was attached from this same donor.
		existing, saved = prev[donorSrc.ID]
	}
	saved = saved && existing.MergedFrom == donor.ID
	input := StreamSource{
		ID:           id,
		Name:         name,
		URL:          donorSrc.URL,
		Enabled:      true,
		AuthSourceID: donor.SourceID,
		MergedFrom:   donor.ID,
		Headers:      CleanInputHeaders(donorSrc.Headers),
	}
	input.setArchive(donor.archiveForInput(donorSrc))
	if saved {
		input.Enabled = existing.Enabled
		input.MergedName = existing.MergedName
		if input.MergedName != "" {
			input.Name = input.MergedName
		}
	}
	return input, saved
}

func rememberMergedInputNames(c *Channel, old Channel) {
	previous := make(map[string]StreamSource, len(old.StreamSources))
	for _, src := range old.StreamSources {
		if src.MergedFrom != "" {
			previous[src.ID] = src
		}
	}
	for i := range c.StreamSources {
		src := &c.StreamSources[i]
		src.MergedName = ""
		if prev, ok := previous[src.ID]; ok && prev.MergedFrom == src.MergedFrom {
			src.MergedName = prev.MergedName
			if src.Name != prev.Name {
				src.MergedName = src.Name
			}
		}
	}
}

func needsMergeReconcile(cs []Channel) bool {
	for i := range cs {
		if hasInputMergeRules(cs[i]) || cs[i].MergedInto != "" || hasMergedStreamSources(cs[i]) {
			return true
		}
	}
	return false
}

// reconcileChannelInputMerges evaluates all target channels' InputMerge rules
// against the IPTV channel universe, mutates cs in place, and returns the
// indices of channels whose persisted JSON changed.
func reconcileChannelInputMerges(cs []Channel, srcs []Source, height measuredHeight) []int {
	if !needsMergeReconcile(cs) {
		return nil
	}
	before := slices.Clone(cs)
	names, ranks := buildSourcePriorityMaps(srcs)
	donors := orderedMergeChannels(cs)
	byID := make(map[string]int, len(cs))
	for i := range cs {
		byID[cs[i].ID] = i
		cs[i].MergedInto = ""
	}

	// A donor retained by multiple targets belongs to the first target in
	// number/ID order that hides its duplicates.
	for _, channel := range donors {
		target := &cs[byID[channel.ID]]
		if !hasInputMergeRules(*target) {
			if hasMergedStreamSources(*target) {
				setMergedPlayback(target, channelOwnBaseStreams(*target))
			}
			continue
		}

		rule := compileSingleOwnerGroupBestEffort(OwnerGroup{
			Rules: target.InputMerge.Rules,
			Match: target.InputMerge.Match,
		}, names)
		plan := planChannelMerge(target, donors, rule, ranks, height)
		inputs := make([]StreamSource, 0, min(len(plan.candidates), MaxChannelInputs))
		for _, c := range plan.candidates {
			if !c.included {
				continue
			}
			inputs = append(inputs, c.input)
			if target.InputMerge.hideDuplicatesEnabled() && c.input.Enabled && c.input.MergedFrom != "" {
				donor := &cs[byID[c.input.MergedFrom]]
				if donor.MergedInto == "" {
					donor.MergedInto = target.ID
				}
			}
		}
		setMergedPlayback(target, inputs)
		if len(target.OwnerInputOrder) > 0 {
			now := make([]string, len(inputs))
			for i, input := range inputs {
				now[i] = input.ID
			}
			target.OwnerInputOrder = keepInputPlaces(now, target.OwnerInputOrder)
		}
	}

	var changed []int
	for i := range cs {
		old, updated := before[i], cs[i]
		if old.MergedInto != updated.MergedInto || old.StreamURL != updated.StreamURL ||
			old.Enabled != updated.Enabled || !slices.Equal(old.OwnerInputOrder, updated.OwnerInputOrder) ||
			!reflect.DeepEqual(old.StreamSources, updated.StreamSources) {
			changed = append(changed, i)
		}
	}
	return changed
}

func setMergedPlayback(target *Channel, inputs []StreamSource) {
	target.StreamURL = ""
	if len(inputs) == 0 {
		target.StreamSources = nil
		// A legacy lossy merge may already have discarded every native
		// input. Its old playback URL belongs to a donor.
		target.Enabled = false
		return
	}
	target.StreamSources = inputs
	for i := range inputs {
		inputs[i].Priority = i
		if target.StreamURL == "" && inputs[i].Enabled {
			target.StreamURL = inputs[i].URL
		}
	}
	if target.Enabled && target.StreamURL == "" {
		inputs[0].Enabled = true
		target.StreamURL = inputs[0].URL
	}
}

// reconcileImportedMerges runs inside importSource's transaction before
// writeSourceChannels marshals stored. It updates stored in-place for src.ID
// channels and writes any affected channels on other sources inside tx,
// returning the rows it wrote for them.
func (s *Service) reconcileImportedMerges(ctx context.Context, tx *sql.Tx, src Source, stored []Channel, old []Channel) (bool, []string, map[string][]byte, error) {
	if !needsMergeReconcile(stored) && !needsMergeReconcile(old) {
		return false, nil, nil, nil
	}
	srcs, err := s.sourcesTx(ctx, tx)
	if err != nil {
		return false, nil, nil, err
	}
	foundSrc := false
	for i := range srcs {
		if srcs[i].ID == src.ID {
			srcs[i] = src
			foundSrc = true
			break
		}
	}
	if !foundSrc {
		srcs = append(srcs, src)
		sortSourcesByPriority(srcs)
	}

	universe := make([]Channel, 0, len(stored)+len(old))
	universe = append(universe, stored...)
	otherBase := len(stored)
	otherOld := make(map[string]Channel)
	for _, c := range old {
		if c.SourceID == src.ID {
			continue
		}
		otherOld[c.ID] = c
		universe = append(universe, c)
	}

	changedIdx := reconcileChannelInputMerges(universe, srcs, s.measuredHeight)
	copy(stored, universe[:otherBase])

	crossChanged := false
	var invalidated []string
	var written map[string][]byte
	for _, idx := range changedIdx {
		if idx < otherBase {
			continue
		}
		crossChanged = true
		updated := universe[idx]
		b, err := marshalStoredChannel(updated)
		if err != nil {
			return false, nil, nil, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO livetv_channels(id,data) VALUES(?,?) ON CONFLICT(id) DO UPDATE SET data=excluded.data`, updated.ID, b); err != nil {
			return false, nil, nil, err
		}
		if written == nil {
			written = map[string][]byte{}
		}
		written[updated.ID] = b
		if prev, ok := otherOld[updated.ID]; ok && mergePlaybackChanged(prev, updated) {
			invalidated = append(invalidated, updated.ID)
		}
	}
	return crossChanged, invalidated, written, nil
}

// mergePlaybackChanged includes backup-only changes. Running sessions may
// hold the previous fallback list even when their first URL still matches.
func mergePlaybackChanged(before, after Channel) bool {
	return before.StreamURL != after.StreamURL || before.MergedInto != after.MergedInto ||
		!slices.EqualFunc(before.StreamSources, after.StreamSources, func(a, b StreamSource) bool {
			return a.ID == b.ID && a.URL == b.URL && a.Enabled == b.Enabled &&
				a.AuthSourceID == b.AuthSourceID && a.MergedFrom == b.MergedFrom &&
				a.AutoFrom == b.AutoFrom && maps.Equal(a.Headers, b.Headers)
		})
}

// reconcileInputMergesTx applies the plan to the revision visible in tx, which
// includes the caller's edits. Results and channel edits commit together.
func (s *Service) reconcileInputMergesTx(ctx context.Context, tx *sql.Tx) (changed bool, invalidated []string, err error) {
	all, err := channels(ctx, tx)
	if err != nil {
		return false, nil, err
	}
	if !needsMergeReconcile(all) {
		return false, nil, nil
	}
	srcs, err := s.sourcesTx(ctx, tx)
	if err != nil {
		return false, nil, err
	}
	before := slices.Clone(all)
	changedIdx := reconcileChannelInputMerges(all, srcs, s.measuredHeight)
	for _, idx := range changedIdx {
		updated := all[idx]
		if err := writeMergeChannel(ctx, tx, updated); err != nil {
			return false, nil, err
		}
		if mergePlaybackChanged(before[idx], updated) {
			invalidated = append(invalidated, updated.ID)
		}
	}
	return len(changedIdx) > 0, invalidated, nil
}

func writeMergeChannel(ctx context.Context, tx *sql.Tx, c Channel) error {
	b, err := marshalStoredChannel(c)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO livetv_channels(id,data) VALUES(?,?) ON CONFLICT(id) DO UPDATE SET data=excluded.data`, c.ID, b)
	return err
}

func mergeInputsChanged(before, after Channel) bool {
	if before.Kind != "iptv" && after.Kind != "iptv" {
		return false
	}
	return before.Kind != after.Kind || before.Enabled != after.Enabled ||
		targetFromChannel(before) != targetFromChannel(after) || before.TvgName != after.TvgName ||
		before.MergedInto != after.MergedInto || before.OwnerStreamSources != after.OwnerStreamSources ||
		!slices.Equal(before.OwnerInputOrder, after.OwnerInputOrder) ||
		before.StreamURL != after.StreamURL || !reflect.DeepEqual(before.StreamSources, after.StreamSources) ||
		!reflect.DeepEqual(before.InputMerge, after.InputMerge)
}

// saveChannelWithMerges persists c and any derived merge changes atomically.
func (s *Service) saveChannelWithMerges(ctx context.Context, c *Channel, revision *string) ([]string, error) {
	groups, err := s.cachedOwnerGroupIndex(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := s.o.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := s.lockChannelWriter(ctx, tx); err != nil {
		return nil, err
	}

	var raw []byte
	var old Channel
	err = tx.QueryRowContext(ctx, `SELECT data FROM livetv_channels WHERE id=?`, c.ID).Scan(&raw)
	if err == nil {
		if err := json.Unmarshal(raw, &old); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if revision != nil {
		storedRevision := ""
		if old.ID != "" {
			storedRevision = ChannelRevision(old)
		}
		if storedRevision != *revision {
			return nil, ErrChannelChanged
		}
	}

	c.Archive = nil
	c.ImportedInputs = nil
	shown := strings.TrimSpace(c.ProviderName)
	c.ProviderName = ""
	numberEdited := false
	if old.ID != "" && c.Kind == "iptv" && (c.SourceID == "" || c.SourceID == old.SourceID) {
		if old.ProviderNumber != "" && old.Number == old.ProviderNumber && c.Number == c.ProviderNumber {
			c.Number = old.Number
		}
		if old.ProviderGuideID != "" && old.GuideSourceID == "" && old.GuideID == old.ProviderGuideID && c.GuideSourceID == "" && c.GuideID == c.ProviderGuideID {
			c.GuideID = old.GuideID
		}
		c.SourceID = old.SourceID
		c.Archive = old.Archive
		c.ProviderAdult = old.ProviderAdult
		if old.SourceID != "" {
			switch source := old.sourceName(); {
			case c.Name == strings.TrimSpace(old.Name):
				c.ProviderName = old.ProviderName
			case c.Name == shown && old.ProviderName == "":
				// The source renamed the channel after this copy was read.
				c.Name = old.Name
			case c.Name != shown && c.Name != strings.TrimSpace(source):
				c.ProviderName = source
			}
			rememberPlaylistHeaderEdits(c.StreamSources, old.StreamSources, stableID(c.ID, "playlist"))
			if !old.CustomLogo && old.Logo == old.ProviderLogo && !c.CustomLogo && c.ProviderLogo != "" && c.Logo == c.ProviderLogo {
				c.Logo = old.Logo
				c.LogoMatched = old.LogoMatched
			} else if c.Logo != old.Logo {
				c.LogoMatched = false
				c.CustomLogo = old.ProviderLogo == "" || c.Logo != old.ProviderLogo
			} else if old.CustomLogo {
				c.CustomLogo = true
			}
		}
		c.ProviderNumber = old.ProviderNumber
		c.PlaylistIdentity = old.PlaylistIdentity
		c.ImportedInputs = old.ImportedInputs
		c.NumberOrigin, c.OwnerNumber = old.NumberOrigin, old.OwnerNumber
		numberEdited = c.Number != old.Number
		if numberEdited {
			c.OwnerNumber = c.Number != c.ProviderNumber
		}
		c.ProviderGuideID = old.ProviderGuideID
		c.ProviderLogo = old.ProviderLogo
	}
	if c.SourceID != "" {
		if err := s.lockSourceEdits(ctx, tx, []string{c.SourceID}); err != nil {
			return nil, err
		}
		if numberEdited {
			if err := writeNumberReservations(ctx, tx, []numberReservation{reserveChannelNumber(*c, s.o.Now())}); err != nil {
				return nil, err
			}
		}
	}

	// Archive metadata is provider-owned. Restore it from the row under
	// the writer lock so owner edits and redacted payloads cannot replace it.
	previousInputs := make(map[string]StreamSource, len(old.StreamSources))
	for _, input := range old.StreamSources {
		previousInputs[input.ID] = input
	}
	for i := range c.StreamSources {
		input := &c.StreamSources[i]
		prev := previousInputs[input.ID]
		input.setArchive(nil)
		if prev.ID != "" && prev.AutoFrom == input.AutoFrom && prev.MergedFrom == input.MergedFrom &&
			(prev.URL == input.URL || (input.AutoFrom == "" && input.MergedFrom == "")) {
			input.setArchive(old.archiveForInput(prev))
		}
	}
	rememberMergedInputNames(c, old)
	if err := writeMergeChannel(ctx, tx, *c); err != nil {
		return nil, err
	}
	invalidated := []string{c.ID}
	if mergeInputsChanged(old, *c) {
		changed, affected, err := s.reconcileInputMergesTx(ctx, tx)
		if err != nil {
			return nil, err
		}
		for _, id := range affected {
			if id != c.ID {
				invalidated = append(invalidated, id)
			}
		}
		if changed {
			if err := tx.QueryRowContext(ctx, `SELECT data FROM livetv_channels WHERE id=?`, c.ID).Scan(&raw); err != nil {
				return nil, err
			}
			var saved Channel
			if err := json.Unmarshal(raw, &saved); err != nil {
				return nil, err
			}
			*c = saved
		}
	}
	if sameButForLabels(old, *c) && groups.sameMembership(old, *c) {
		invalidated = invalidated[1:] // its viewers go on watching
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return invalidated, nil
}

// sameButForLabels reports that a save left everything of a channel as it was
// except perhaps its name, number, logo and star.
func sameButForLabels(old, saved Channel) bool {
	var data [2][]byte
	for i, c := range []Channel{old, saved} {
		c.Name, c.ProviderName = "", ""
		c.Number, c.NumberOrigin, c.OwnerNumber = "", "", false
		c.Logo, c.LogoMatched, c.CustomLogo = "", false, false
		c.Favorite = false
		var err error
		if data[i], err = marshalStoredChannel(c); err != nil {
			return false
		}
	}
	return bytes.Equal(data[0], data[1])
}

type SourceOrderRequest struct {
	IDs []string `json:"ids"`
}

// SetSourceOrder persists the owner's provider failover priority order and
// re-orders merged StreamSources on affected channels.
func (s *Service) SetSourceOrder(ctx context.Context, ids []string) ([]Source, error) {
	tx, err := s.o.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	if err := s.lockChannelWriter(ctx, tx); err != nil {
		return nil, err
	}

	srcs, err := s.sourcesTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	allSourceIDs := make([]string, len(srcs))
	for i, src := range srcs {
		allSourceIDs[i] = src.ID
	}
	if err := s.lockSourceEdits(ctx, tx, allSourceIDs); err != nil {
		return nil, err
	}
	if err != nil {
		return nil, err
	}
	byID := make(map[string]Source, len(srcs))
	for _, src := range srcs {
		byID[src.ID] = src
	}

	ordered := make([]Source, 0, len(srcs))
	seen := make(map[string]bool, len(srcs))
	for _, rawID := range ids {
		id := strings.TrimSpace(rawID)
		if id == "" || seen[id] {
			continue
		}
		if src, ok := byID[id]; ok {
			seen[id] = true
			ordered = append(ordered, src)
		}
	}
	for _, src := range srcs {
		if !seen[src.ID] {
			ordered = append(ordered, src)
		}
	}

	anyChanged := false
	for i := range ordered {
		want := i + 1
		if ordered[i].Priority == want {
			continue
		}
		ordered[i].Priority = want
		b, err := s.encodeSource(ordered[i])
		if err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE livetv_sources SET data=? WHERE id=?`, b, ordered[i].ID); err != nil {
			return nil, err
		}
		anyChanged = true
	}

	channelsChanged, invalidated, err := s.reconcileInputMergesTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	autoChanged, autoInv, err := s.reconcileAutoBackupsTx(ctx, tx, 0, nil)
	if err != nil {
		return nil, err
	}
	channelsChanged = channelsChanged || autoChanged
	invalidated = append(invalidated, autoInv...)
	if anyChanged || channelsChanged {
		if _, err := tx.ExecContext(ctx, `UPDATE livetv_channel_epoch SET generation=generation+1 WHERE id=1`); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	for i := range ordered {
		s.forgetSourceAuth(ordered[i].ID)
	}
	if anyChanged || channelsChanged {
		for _, cid := range invalidated {
			s.invalidate(cid, "")
		}
		s.bumpLineup()
	}
	return s.Sources(ctx)
}

type ChannelMergePreviewRequest struct {
	ChannelID string           `json:"channelId,omitempty"`
	Name      string           `json:"name,omitempty"`
	SourceID  string           `json:"sourceId,omitempty"`
	StreamURL string           `json:"streamUrl,omitempty"`
	Rules     []OwnerGroupRule `json:"rules"`
	Match     string           `json:"match,omitempty"`
}

type ChannelMergePreviewItem struct {
	ID             string    `json:"id"`
	ChannelID      string    `json:"channelId"`
	Name           string    `json:"name"`
	Group          string    `json:"group,omitempty"`
	GuideID        string    `json:"guideId,omitempty"`
	SourceID       string    `json:"sourceId,omitempty"`
	SourceName     string    `json:"sourceName,omitempty"`
	SourcePriority int       `json:"sourcePriority,omitempty"`
	Quality        string    `json:"quality,omitempty"`
	Primary        bool      `json:"primary,omitempty"`
	Included       bool      `json:"included"`
	State          string    `json:"state"`
	Failures       int       `json:"failures,omitempty"`
	LastPlayed     time.Time `json:"lastPlayed,omitempty"`
	RetryAfter     time.Time `json:"retryAfter,omitempty"`
	LastError      string    `json:"lastError,omitempty"`
}

type ChannelMergePreviewResult struct {
	MatchCount int                       `json:"matchCount"`
	TotalFeeds int                       `json:"totalFeeds"`
	MaxInputs  int                       `json:"maxInputs"`
	Inputs     []ChannelMergePreviewItem `json:"inputs"`
}

// PreviewChannelMerge evaluates candidate merge rules against stored IPTV
// channels and returns matched feeds in resolved provider + quality failover
// order with their current health state.
func (s *Service) PreviewChannelMerge(ctx context.Context, req ChannelMergePreviewRequest) (ChannelMergePreviewResult, error) {
	rules, match, err := validateOwnerGroupRules(req.Rules, req.Match, true)
	if err != nil {
		return ChannelMergePreviewResult{}, err
	}
	res := ChannelMergePreviewResult{
		MaxInputs: MaxChannelInputs,
		Inputs:    []ChannelMergePreviewItem{},
	}
	if len(rules) == 0 {
		return res, nil
	}

	idx, err := s.previewMergeIndex(ctx)
	if err != nil {
		return ChannelMergePreviewResult{}, err
	}

	cg, err := compileSingleOwnerGroup(OwnerGroup{Rules: rules, Match: match}, idx.sourceNames)
	if err != nil {
		return ChannelMergePreviewResult{}, fmt.Errorf("invalid merge rules: %w", err)
	}

	var target Channel
	if i, ok := idx.byID[req.ChannelID]; ok {
		target = idx.channels[i]
	}
	if target.ID == "" {
		target = Channel{ID: req.ChannelID, Kind: "iptv", Enabled: true}
		if target.ID == "" {
			target.ID = "preview"
		}
	}
	if name := strings.TrimSpace(req.Name); name != "" {
		target.Name = name
	}
	if sourceID := strings.TrimSpace(req.SourceID); sourceID != "" {
		target.SourceID = sourceID
	}
	if url := strings.TrimSpace(req.StreamURL); url != "" && url != redactedSecret {
		target.StreamURL = url
	}

	plan := planChannelMerge(&target, idx.channels, cg, idx.sourceRanks, s.measuredHeight)
	for _, c := range plan.candidates {
		src := c.input
		healthChannelID, healthInput := target.ID, src
		own := src.MergedFrom == ""
		if !own && !c.saved {
			healthChannelID, healthInput.ID = c.channel.ID, c.donorInputID
		}
		st := s.sourceStatus(healthChannelID, healthInput)
		displayName := src.Name
		if own && (displayName == "" || displayName == "Imported stream" || displayName == "Primary stream") && target.Name != "" {
			displayName = target.Name
		}
		res.Inputs = append(res.Inputs, ChannelMergePreviewItem{
			ID:             src.ID,
			ChannelID:      c.channel.ID,
			Name:           displayName,
			Group:          c.channel.Group,
			GuideID:        c.channel.GuideID,
			SourceID:       c.sourceID,
			SourceName:     idx.sourceNames[c.sourceID],
			SourcePriority: idx.sourceRanks[c.sourceID],
			Quality:        c.quality,
			Primary:        own,
			Included:       c.included,
			State:          st.State,
			Failures:       st.Failures,
			LastPlayed:     st.LastPlayed,
			RetryAfter:     st.RetryAfter,
			LastError:      st.LastError,
		})
	}
	res.MatchCount = plan.matchCount
	res.TotalFeeds = len(res.Inputs)
	return res, nil
}
