package livetv

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
)

// A virtual channel whose schedule is still building has no known programme
// airing now. Lineup and permission checks never wait for that build, so for
// a rating limit they read the channel's schedule rating bound instead: the
// highest rating anything the channel can air carries, taken from durable
// state alone (its saved programming and the catalogue's local title facts).
// A viewer whose limit admits the bound is admitted by every programme the
// schedule can produce, so they see the channel whether or not the schedule
// is warm. An empty bound means some programme has no usable rating, which
// exceeds every limit, exactly as it would while airing.

// scheduleRatingBounds caches bounds for one channel epoch and guide
// revision: a channel save moves the epoch and a catalogue or guide refresh
// moves the revision, the same events that make a warm snapshot stale.
type scheduleRatingBounds struct {
	epoch    int64
	revision uint64
	rating   map[string]string
	// partial marks a rating taken from a sample: the channel airs something
	// rated this high, and perhaps higher.
	partial map[string]bool
}

// boundSample is how many titles of a channel are read before all of them. Most
// channels air something above an age limit, and a sample already shows that.
const boundSample = 50

// coldScheduleBounds returns the rating bound of every enabled virtual
// channel in cs whose schedule is not in ready. It reads saved channel records
// and local catalogue rows only; it never starts or waits for a schedule build.
// The bound takes the rating of every title the channels can air, tens of
// thousands on a large server, so it is only read for a viewer with an age
// limit (exceeds is nil without one). For others the channels are listed with
// an empty bound. A bound that exceeds the limit may come from a sample.
func (s *Service) coldScheduleBounds(ctx context.Context, cs []Channel, ready map[string]bool, exceeds func(string) bool) (map[string]string, error) {
	if ready == nil {
		return nil, nil
	}
	epoch, _ := ctx.Value(virtualGuideContextKey{}).(int64)
	s.virtualGuide.mu.RLock()
	revision := s.virtualGuide.revision
	cached := s.virtualGuide.ratingBounds
	s.virtualGuide.mu.RUnlock()
	current := cached != nil && cached.epoch == epoch && cached.revision == revision

	out := map[string]string{}
	var missing []Channel
	for _, c := range cs {
		if c.Kind != "virtual" || !c.Enabled || ready[c.ID] {
			continue
		}
		if exceeds == nil {
			out[c.ID] = ""
			continue
		}
		if current {
			s.virtualGuide.mu.RLock()
			bound, ok := cached.rating[c.ID]
			partial := cached.partial[c.ID]
			s.virtualGuide.mu.RUnlock()
			if ok && (!partial || exceeds(bound)) {
				out[c.ID] = bound
				continue
			}
		}
		missing = append(missing, c)
	}
	if len(missing) == 0 {
		return out, nil
	}
	computed := make(map[string]string, len(missing))
	partial := map[string]bool{}
	for _, sample := range []int{boundSample, 0} {
		titles, sampled, catalogue, err := s.scheduleBoundTitles(ctx, missing, sample)
		if err != nil {
			return nil, err
		}
		var undecided []Channel
		for _, c := range missing {
			bound := scheduleRatingBound(c, titles, sampled, catalogue)
			if sampled[c.ID] != nil && bound != "" {
				if !exceeds(bound) {
					undecided = append(undecided, c)
					continue
				}
				partial[c.ID] = true
			}
			out[c.ID] = bound
			computed[c.ID] = bound
		}
		if missing = undecided; len(missing) == 0 {
			break
		}
	}
	s.virtualGuide.mu.Lock()
	b := s.virtualGuide.ratingBounds
	if b == nil || b.epoch != epoch || b.revision != revision {
		b = &scheduleRatingBounds{epoch: epoch, revision: revision, rating: map[string]string{}, partial: map[string]bool{}}
		s.virtualGuide.ratingBounds = b
	}
	for id, bound := range computed {
		b.rating[id] = bound
		b.partial[id] = partial[id]
	}
	s.virtualGuide.mu.Unlock()
	return out, nil
}

// scheduleBoundTitles loads the local catalogue facts a warm check would
// read for every title the channels can air. catalogue is false when no
// catalogue is configured, so warm checks read no title facts either. A
// catalogue without local policy rows yields no facts, which leaves every
// catalogue title's bound unknown. Of a channel with more than sample titles
// (0 reads all) it loads that many, spread over its programming, and returns
// which ones by the channel's ID.
func (s *Service) scheduleBoundTitles(ctx context.Context, cs []Channel, sample int) (map[core.RatingKey]core.Title, map[string]map[core.RatingKey]bool, bool, error) {
	if s.o.Catalog == nil {
		return nil, nil, false, nil
	}
	batch, ok := s.o.Catalog.(policyRowCatalog)
	if !ok {
		return nil, nil, true, nil
	}
	sampled := map[string]map[core.RatingKey]bool{}
	var keys []core.RatingKey
	for _, c := range cs {
		seen := map[core.RatingKey]bool{}
		var own []core.RatingKey
		visitScheduleItems(c, func(it Item) {
			if it.Key != 0 && !seen[it.Key] {
				seen[it.Key] = true
				own = append(own, it.Key)
			}
		})
		if sample == 0 || len(own) <= sample {
			keys = append(keys, own...)
			continue
		}
		picked := make(map[core.RatingKey]bool, sample)
		for i := range sample {
			key := own[i*len(own)/sample]
			picked[key] = true
			keys = append(keys, key)
		}
		sampled[c.ID] = picked
	}
	if len(keys) == 0 {
		return nil, nil, true, nil
	}
	titles, err := batch.CachedPolicyRows(ctx, keys)
	return titles, sampled, true, err
}

// visitScheduleItems calls fn for every saved item the channel's schedule can
// air: its own items, filler and fallback, its sources, and those of every
// daypart and pinned slot.
func visitScheduleItems(c Channel, fn func(Item)) {
	items := func(list []Item) {
		for _, it := range list {
			fn(it)
		}
	}
	var sources func([]ProgramSource)
	sources = func(list []ProgramSource) {
		for i := range list {
			items(list[i].Items)
			sources(list[i].Sources)
		}
	}
	items(c.Items)
	items(c.Filler)
	items(c.Fallback)
	sources(c.Sources)
	for i := range c.Blocks {
		items(c.Blocks[i].Items)
		items(c.Blocks[i].Filler)
		sources(c.Blocks[i].Sources)
	}
	for i := range c.Pins {
		items(c.Pins[i].Items)
		sources(c.Pins[i].Sources)
	}
}

// scheduleRatingBound applies the warm programme rating check to every item
// the channel can air and returns the highest result, or "" when any of them
// has no usable rating or the channel's programming is not fully saved. Of a
// sampled channel it checks the sampled titles.
func scheduleRatingBound(c Channel, titles map[core.RatingKey]core.Title, sampled map[string]map[core.RatingKey]bool, catalogue bool) string {
	if c.Personal != nil {
		// A personal channel is built per viewer from their own picks.
		return ""
	}
	highest := contentrating.Unrated
	known := true
	add := func(rating string) {
		level := contentrating.EnforceLevelOf(rating)
		if strings.TrimSpace(rating) == contentrating.UncertifiedAdult || level == contentrating.Unrated {
			known = false
			return
		}
		highest = max(highest, level)
	}
	seenItem := false
	visitScheduleItems(c, func(it Item) {
		seenItem = true
		if picked := sampled[c.ID]; picked != nil && it.Key != 0 && !picked[it.Key] {
			return
		}
		p := &Programme{Item: it}
		if strings.HasPrefix(it.Slate, "plugin:") && contentrating.EnforceLevelOf(it.Rating) == contentrating.Unrated {
			known = false
			return
		}
		if it.Key != 0 && catalogue {
			t, ok := titles[it.Key]
			if !ok || t.Adult {
				known = false
				return
			}
			enf := contentrating.EffectiveEnforcement(t.EnforcementRating, t.ContentRating, t.Adult, t.Keywords)
			if p.Item.EnforcementRating == "" {
				p.Item.EnforcementRating = enf
			}
			add(enf)
		}
		rating := resolveChannelRating(c, p, "", "", false)
		if e := p.Item.EnforcementRating; e != "" && (e == contentrating.UncertifiedAdult || contentrating.EnforceLevelOf(e) > contentrating.EnforceLevelOf(rating)) {
			rating = e
		}
		add(rating)
	})
	if !seenItem {
		return ""
	}
	if !scheduleOnlyItems(c) {
		// Off-air slates, gaps and break segments air under the channel's
		// own rating; segments rated above it, or unrated ones unless the
		// owner allows them, never air.
		if c.Rating == "" || breaksUnbounded(c) {
			return ""
		}
		add(c.Rating)
	}
	if !known {
		return ""
	}
	return highest.Key()
}

// scheduleOnlyItems reports a channel whose schedule is its items played back
// to back: no dayparts, slots, breaks or off-air time.
func scheduleOnlyItems(c Channel) bool {
	if !epochCalendar(c) || len(c.Items) == 0 || len(c.Blocks) > 0 || len(c.Clock) > 0 || c.Look != nil || c.OffAir {
		return false
	}
	for _, it := range c.Items {
		if it.DurationMS <= 0 || it.Slate != "" {
			return false
		}
	}
	return true
}

// breaksUnbounded reports breaks whose segments the channel rating does not
// cap: unrated segments the owner allows, or a reel.
func breaksUnbounded(c Channel) bool {
	if c.Look != nil && (c.Look.AllowUnratedSegments || c.Look.ReelID != "") {
		return true
	}
	for _, b := range c.Blocks {
		if b.Breaks != nil && (b.Breaks.AllowUnratedSegments || b.Breaks.ReelID != "") {
			return true
		}
	}
	for _, p := range c.Pins {
		if p.Breaks != nil && (p.Breaks.AllowUnratedSegments || p.Breaks.ReelID != "") {
			return true
		}
	}
	return false
}
