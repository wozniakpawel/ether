package livetv

import (
	"cmp"
	"context"
	"encoding/json"
	"hash/fnv"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	// lengthTolerance is what two lengths of one title may differ by. Copies of a
	// title do, and a plan isn't changed for it.
	lengthTolerance = 15 * time.Second
	copyTolerance   = 2 * time.Minute
	// lengthsEvery is how often the lengths of new files are looked for.
	lengthsEvery = time.Hour
	// lengthsAhead is how far away a later change of a plan has to be: apps keep
	// the guide they fetched.
	lengthsAhead = 12 * time.Hour
	// nextOpens is the time the next programme gets to open when a title ends
	// before anybody knew that it would.
	nextOpens = 6 * time.Second
	// A scan stores what it found a while after it looked.
	scanTakes = 10 * time.Minute
	// So many files in a row that can't be measured end a round: the folder is away.
	mostUnmeasured = 3
	// So many episodes of one series agree that its listed length is wrong.
	alikeEpisodes = 3
)

// lengthsLook is what the last look at the owner's files covered.
type lengthsLook struct {
	mu         sync.Mutex
	at         time.Time
	titles     []core.RatingKey // sorted
	unmeasured map[core.RatingKey]bool
	measure    time.Time // the next round of measuring
}

// plausibleLength reports a length that one copy of a title is enough for. The
// lists have a film's length nearly exactly, and for an episode often the place it
// had in a television schedule. Outside of that the copy can be cut off.
func plausibleLength(item Item, length time.Duration) bool {
	listed := time.Duration(item.DurationMS) * time.Millisecond
	if item.Key.Kind() == core.KindMovie {
		return length >= listed*9/10 && length <= listed*11/10
	}
	return length >= listed*2/3 && length <= listed*3/2
}

// showsProportion are the titles whose listing is wrong rather than their file: so
// many episodes of a series have files that are shorter, or longer, than listed in
// the same proportion.
func showsProportion(wanted map[core.RatingKey]Item, facts map[core.RatingKey]titleFact) []core.RatingKey {
	type episode struct {
		key   core.RatingKey
		ratio float64
	}
	shows := map[int64][]episode{}
	for key, fact := range facts {
		if item, ok := wanted[key]; ok && fact.copy == fileVoice && fact.length == 0 && key.Kind() == core.KindEpisode {
			shows[key.TMDB()] = append(shows[key.TMDB()], episode{key, float64(fact.voice.Milliseconds()) / float64(item.DurationMS)})
		}
	}
	var out []core.RatingKey
	for _, episodes := range shows {
		slices.SortFunc(episodes, func(a, b episode) int { return cmp.Compare(a.ratio, b.ratio) })
		from, until := 0, 0
		for _, one := range episodes {
			for episodes[from].ratio <= one.ratio*0.9 {
				from++
			}
			for until < len(episodes) && episodes[until].ratio < one.ratio*1.1 {
				until++
			}
			if until-from >= alikeEpisodes {
				out = append(out, one.key)
			}
		}
	}
	return out
}

func sameLength(a, b, tolerance time.Duration) bool { return (a - b).Abs() < tolerance }

// lengthOf is the length that the copies of a title say it has: that of the
// longest plausible one, or one that two of them agree on.
func lengthOf(item Item, copies []time.Duration) (time.Duration, bool) {
	slices.Sort(copies)
	for _, length := range slices.Backward(copies) {
		if plausibleLength(item, length) {
			return length, true
		}
	}
	for i := len(copies) - 1; i > 0; i-- {
		if copies[i] > 0 && sameLength(copies[i], copies[i-1], lengthTolerance) {
			return copies[i], true
		}
	}
	return 0, false
}

// titles are all titles a channel can air, with the length its lists give them.
func (c Channel) titles() map[core.RatingKey]Item {
	out := map[core.RatingKey]Item{}
	add := func(lists ...[]Item) {
		for _, items := range lists {
			for _, item := range items {
				if item.Key != 0 && item.Slate == "" && item.DurationMS > 0 {
					out[item.Key] = item
				}
			}
		}
	}
	sources := func(list []ProgramSource) {
		for _, source := range list {
			add(source.Items)
		}
	}
	add(c.Items, c.Filler, c.Fallback)
	sources(c.Sources)
	for _, b := range c.Blocks {
		add(b.Items, b.Filler)
		sources(b.Sources)
	}
	for _, p := range c.Pins {
		add(p.Items)
		sources(p.Sources)
	}
	return out
}

// lengthsLoop gives the channels the real lengths of their titles.
func (s *Service) lengthsLoop() {
	defer s.wg.Done()
	timer := s.newTimer(lengthsEvery)
	defer timer.Stop()
	if s.o.Settled != nil {
		select {
		case <-s.o.Settled:
		case <-s.serviceContext().Done():
			return
		}
	}
	for {
		if err := s.collectLengths(s.serviceContext()); err != nil && s.serviceContext().Err() == nil {
			s.o.Logger.Debug("title lengths not collected", "error", err)
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(lengthsEvery)
		select {
		case <-s.serviceContext().Done():
			return
		case <-timer.C:
		case <-s.lengthsWake:
		}
	}
}

func (s *Service) wakeLengths() {
	select {
	case s.lengthsWake <- struct{}{}:
	default:
	}
}

// lengthsReady reports that every node of a cluster lays out a channel's plan
// with lengths that count from a moment on.
func (s *Service) lengthsReady() bool { return s.o.LengthsReady == nil || s.o.LengthsReady() }

// collectLengths takes the lengths of the owner's files, which cost no look at
// them, and then measures the ones that are missing, one at a time.
func (s *Service) collectLengths(ctx context.Context) error {
	if !s.WorkAllowed() || !s.lengthsReady() {
		return nil
	}
	s.lengthsLook.mu.Lock()
	defer s.lengthsLook.mu.Unlock()
	channels, err := s.lengthChannels(ctx)
	if err != nil || len(channels) == 0 {
		return err
	}
	wanted := map[core.RatingKey]Item{}
	for _, c := range channels {
		maps.Copy(wanted, c.titles())
	}
	known, err := s.titleFacts(ctx)
	if err != nil {
		return err
	}
	if s.o.FileLengths != nil {
		found, err := s.lookAtFiles(ctx, slices.Sorted(maps.Keys(wanted)))
		if err != nil {
			return err
		}
		if err := s.keepFileLengths(ctx, wanted, known, found); err != nil {
			s.lengthsLook.titles = nil // look at all of them again
			return err
		}
		if err := s.giveLengths(ctx, channels, known); err != nil {
			return err
		}
		look, failed := &s.lengthsLook, 0
		if s.o.Now().Before(look.measure) {
			return nil
		}
		for _, key := range slices.Sorted(maps.Keys(look.unmeasured)) {
			if fact := known[key]; fact.length > 0 {
				delete(look.unmeasured, key)
				continue
			} else if s.o.Now().Before(fact.rests) {
				continue
			}
			copies, err := s.o.MeasureFile(ctx, key)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if len(copies) == 0 {
				if err := s.restTitle(ctx, known, key); err != nil {
					return err
				}
				if err == nil {
					continue
				}
				s.o.Logger.Debug("a file for a channel could not be measured", "key", key, "error", err)
				if failed++; failed == mostUnmeasured {
					look.measure = s.o.Now().Add(lengthsEvery)
					break
				}
				continue
			}
			failed = 0
			delete(look.unmeasured, key)
			if err := s.keepFileLengths(ctx, wanted, known, map[core.RatingKey][]time.Duration{key: copies}); err != nil {
				return err
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(250 * time.Millisecond):
			}
		}
	}
	return s.giveLengths(ctx, channels, known)
}

// lookAtFiles returns the lengths of the files that are new or have changed since
// the last look.
func (s *Service) lookAtFiles(ctx context.Context, titles []core.RatingKey) (map[core.RatingKey][]time.Duration, error) {
	last, now := &s.lengthsLook, s.o.Now()
	var added, known []core.RatingKey
	for _, key := range titles {
		if _, ok := slices.BinarySearch(last.titles, key); ok {
			known = append(known, key)
		} else {
			added = append(added, key)
		}
	}
	found, unmeasured, err := s.o.FileLengths(ctx, added, time.Time{})
	if err == nil && len(known) > 0 {
		var changed map[core.RatingKey][]time.Duration
		var more []core.RatingKey
		changed, more, err = s.o.FileLengths(ctx, known, last.at.Add(-scanTakes))
		if found == nil {
			found = map[core.RatingKey][]time.Duration{}
		}
		maps.Copy(found, changed)
		unmeasured = append(unmeasured, more...)
	}
	if err != nil {
		return nil, err
	}
	next := map[core.RatingKey]bool{}
	for _, key := range known {
		if last.unmeasured[key] && len(found[key]) == 0 {
			next[key] = true
		}
	}
	for _, key := range unmeasured {
		next[key] = true
	}
	last.at, last.titles, last.unmeasured = now, titles, next
	return found, nil
}

func (s *Service) lengthChannels(ctx context.Context) ([]Channel, error) {
	own, err := s.virtualChannels(ctx)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(own, func(c Channel) bool { return !c.Enabled || c.Personal != nil || c.fixedTimes() }), nil
}

// giveLengths brings what is known about the titles of each channel into its
// plan. The first time that counts from the next programme on. Later it counts
// from a night on, together with everything else that is learned until then.
func (s *Service) giveLengths(ctx context.Context, channels []Channel, known map[core.RatingKey]titleFact) error {
	stored, err := readChannelLengths(ctx, s.o.DB, "")
	if err != nil {
		return err
	}
	given, err := s.givenLengths(ctx)
	if err != nil {
		return err
	}
	now, changed := s.o.Now(), false
	for _, c := range channels {
		lengths, change, knows := stored[c.ID], map[core.RatingKey]time.Duration{}, false
		s.ensureChannelReels(ctx, c)
		dressed, last, loaded := s.graphicsChannel(c), now.AddDate(100, 0, 0), true
		for key, item := range c.titles() {
			fact, ok := known[key]
			if !ok || fact.length <= 0 {
				continue // one copy said something, and no other has yet
			}
			knows = true
			if lengths.out(key) {
				continue // see leaveOut
			}
			counts := time.Duration(lengths.at(item, last).DurationMS) * time.Millisecond
			fill, dressedUp := dressed.titleFill(item, fact.length)
			loaded = loaded && dressedUp
			if !sameLength(fact.length, counts, lengthTolerance) || dressedUp && lengths != nil && !sameLength(fill, lengths.fill(key, last), time.Second) {
				change[key] = fact.length
			}
		}
		if !loaded && now.Sub(s.began) < 2*lengthsEvery {
			continue // the commercials can't be read: the next look tries again
		}
		if len(change) > 0 {
			from := now
			if given[c.ID] == commercialsOf(c) {
				from = lengths.nextGiven(now, zoneOf(c.Timezone))
			}
			if _, err := s.setLengths(ctx, c.ID, from, change); err != nil {
				return err
			}
			changed = true
		}
		if knows && given[c.ID] != commercialsOf(c) {
			if err := s.markGiven(ctx, c.ID, commercialsOf(c)); err != nil {
				return err
			}
		}
	}
	if changed {
		s.planChanged()
	}
	return nil
}

// commercialsOf identifies the owner's choice of commercials, never 0. When it
// changes, the channel takes its lengths anew at the next boundary.
func commercialsOf(c Channel) int64 {
	h := fnv.New64a()
	if l := c.Look; l != nil {
		b, _ := json.Marshal([]any{l.Placement, l.Breaks, l.BreakContent, l.ReelID, l.SegmentIDs, l.BreakSeconds, l.BreakPattern})
		h.Write(b)
	}
	return int64(h.Sum64()>>2) + 1
}

// nextGiven is when lengths count that were learned after a channel had its first
// ones: with the change that is planned, or in a night far enough ahead.
func (l *titleLengths) nextGiven(now time.Time, zone *time.Location) time.Time {
	if l != nil {
		if last := time.UnixMilli(l.changes[len(l.changes)-1]); last.After(now.Add(lengthsAhead)) {
			return last
		}
	}
	night := dayStart(now.Add(lengthsAhead), zone).Add(4 * time.Hour)
	if night.Before(now.Add(lengthsAhead)) {
		night = dayStart(night.Add(30*time.Hour), zone).Add(4 * time.Hour)
	}
	return night
}

// planChanged tells everybody who shows or records a channel's guide.
func (s *Service) planChanged() {
	s.RequestGuideRefresh()
	if s.recorder != nil {
		s.recorder.Replan()
	}
	s.bumpLineup()
}

// programmeOpened takes the length of a title that opened for a channel. It
// changes the plan behind it: before the start in both directions, and on air
// only for a file that runs on, because apps know the end by then.
func (s *Service) programmeOpened(c Channel, airing Programme, length time.Duration, release string) {
	listed := time.Duration(airing.Item.DurationMS) * time.Millisecond
	if airing.standIn || airing.Item.Key == 0 || length <= 0 || sameLength(length, listed, lengthTolerance) && !s.clustered() {
		return
	}
	s.changePlan(func(ctx context.Context) error {
		if c.Personal == nil && s.clustered() {
			if err := s.noteOpened(ctx, c.ID, airing, length); err != nil || sameLength(length, listed, lengthTolerance) {
				return err
			}
		}
		real, err := s.learnLength(ctx, airing.Item, length, release)
		if err != nil {
			return err
		}
		if !real {
			if length < listed || length > 2*listed {
				return nil // it can be cut off, or be something else
			}
			return s.moveAfter(ctx, c, airing, length, true) // it is shown whole
		}
		if (airing.sourceOffset > 0 || !airing.Start.After(s.o.Now())) && length < listed {
			return nil // it ends early, and then the next one starts
		}
		return s.moveAfter(ctx, c, airing, length, false)
	})
}

// programmeEnds lets the next programme start where a title that is on air is over,
// before its time.
func (s *Service) programmeEnds(c Channel, airing Programme, end time.Time) {
	if airing.standIn || airing.Item.Key == 0 || !airing.End.After(end.Add(lengthTolerance)) {
		return
	}
	s.changePlan(func(ctx context.Context) error {
		length := airing.sourceOffset + end.Sub(airing.Start)
		if c.Personal == nil && s.clustered() {
			// Another node may show a longer copy of it. This one has its card for the rest.
			if longer, err := s.openedLength(ctx, c.ID, airing.Item.Key, airing.Start); err != nil || longer >= length+lengthTolerance {
				return err
			}
		}
		facts, err := s.titleFacts(ctx)
		if err != nil {
			return err
		}
		// Only a length that is known to be the title's counts the next time, too.
		return s.moveAfter(ctx, c, airing, length, !sameLength(facts[airing.Item.Key].length, length, lengthTolerance))
	})
}

// moveAfter gives a title that is on air or about to start its real length, so
// that what follows moves.
func (s *Service) moveAfter(ctx context.Context, c Channel, airing Programme, length time.Duration, once bool) error {
	if c.Personal != nil {
		if c.personalViewer == nil {
			return nil
		}
		return s.movePersonal(ctx, c, airing, length)
	}
	if c.fixedTimes() {
		return nil // the card stands until the listed end
	}
	id, start := c.ID, airing.Start
	if airing.sourceOffset > 0 {
		// Breaks and fixed segments divide it. Its length counts from where its
		// first part began, or would have.
		c, err := s.Channel(ctx, id)
		if err != nil {
			return err
		}
		reached := time.Duration(-1)
		for _, p := range Schedule(s.graphicsChannel(c), start.Add(-12*time.Hour), airing.End) {
			if p.Item.Key == 0 || p.Start.After(airing.Start) {
				continue
			}
			if reached < 0 || p.Item.Key != airing.Item.Key || p.sourceOffset <= reached {
				start = p.Start.Add(-p.sourceOffset)
			}
			reached = p.sourceOffset
		}
	}
	if _, err := s.storeLengths(ctx, id, start, map[core.RatingKey]time.Duration{airing.Item.Key: length}, once); err != nil {
		return err
	}
	s.o.Logger.Info("a channel's plan follows a title's real length", "channel", id, "programme", airing.ID, "length", length.Round(time.Second))
	s.planChanged()
	return nil
}

// changePlan runs a change of a plan that nobody on air may wait for.
func (s *Service) changePlan(work func(context.Context) error) {
	lifetime := s.serviceContext()
	if lifetime == nil || lifetime.Err() != nil {
		return
	}
	s.wg.Add(1) // broadcasts call this, and they end before the service waits
	go func() {
		defer s.wg.Done()
		ctx, cancel := context.WithTimeout(lifetime, 30*time.Second)
		defer cancel()
		if !s.lengthsReady() {
			return
		}
		if err := work(ctx); err != nil && ctx.Err() == nil {
			s.o.Logger.Warn("a channel's plan could not be changed", "error", err)
		}
	}()
}

// forViewer names the viewer whose plan a personal channel follows.
func (s *Service) forViewer(c Channel, u *core.User) Channel {
	if c.Personal != nil && c.personalViewer == nil {
		viewer := *u
		c.personalViewer = &viewer
	}
	return c
}
