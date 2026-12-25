package livetv

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// movedLookBack is for how long an app can ask with the guide it fetched.
const movedLookBack = 48 * time.Hour

// before is these lengths as they were until a moment.
func (l *titleLengths) before(moment int64) *titleLengths {
	old := &titleLengths{of: map[core.RatingKey][]titleLength{}}
	for key, lengths := range l.of {
		if i, _ := slices.BinarySearchFunc(lengths, moment, func(a titleLength, at int64) int { return cmp.Compare(a.from, at) }); i > 0 {
			old.of[key] = lengths[:i]
		}
	}
	i, _ := slices.BinarySearch(l.changes, moment)
	old.changes = l.changes[:i]
	for _, place := range l.loops {
		if place.at < moment {
			old.loops = append(old.loops, place)
		}
	}
	return old
}

// PlanMoves reports an own channel whose programmes can change their times.
func (s *Service) PlanMoves(channelID string) bool {
	if s.knownChannelLengths(channelID) == nil {
		return false
	}
	s.virtualGuide.mu.RLock()
	defer s.virtualGuide.mu.RUnlock()
	entry := s.virtualGuide.entries[channelID]
	return entry == nil || !entry.playbackChannel.fixedTimes()
}

// MovedProgrammeID is the ID that a programme of an own channel has now. An ID
// says when its programme starts, and that can have moved since an app fetched
// its guide. Any other ID comes back as it is.
func (s *Service) MovedProgrammeID(id string) string {
	cut := strings.LastIndexByte(id, '-')
	if cut <= 0 {
		return id
	}
	ms, err := strconv.ParseInt(id[cut+1:], 10, 64)
	if err != nil {
		return id
	}
	s.virtualGuide.mu.RLock()
	entry := s.virtualGuide.entries[id[:cut]]
	s.virtualGuide.mu.RUnlock()
	if entry == nil || entry.playbackChannel.lengths == nil {
		return id
	}
	start := time.UnixMilli(ms)
	p, ok := movedAiring(entry, start.Add(-time.Second), start.Add(time.Second), s.o.Now(), func(was Programme) bool { return was.ID == id })
	if !ok {
		return id
	}
	return p.ID
}

// movedAiring finds a programme of an earlier plan in the one that counts now: the
// same title, where it airs nearest to its old time.
func movedAiring(entry *virtualGuideSnapshot, from, until, now time.Time, matches func(Programme) bool) (Programme, bool) {
	c := entry.playbackChannel
	if slices.ContainsFunc(entry.guide.slice(c.ID, from, until), matches) {
		return Programme{}, false // it is still there
	}
	for _, moment := range slices.Backward(c.lengths.changes) {
		if moment < now.Add(-movedLookBack).UnixMilli() {
			break
		}
		old := c
		old.lengths = c.lengths.before(moment)
		for _, was := range guideSchedule(old, from, until) {
			if was.Item.Key == 0 || !matches(was) {
				continue
			}
			var found Programme
			from := now
			if !was.Start.After(now) {
				from = now.Add(-movedLookBack) // it may have aired by now
			}
			for _, p := range entry.guide.slice(c.ID, from, entry.until) {
				if p.Item.Key == was.Item.Key && (found.ID == "" || p.Start.Sub(was.Start).Abs() < found.Start.Sub(was.Start).Abs()) {
					found = p
				}
			}
			return found, found.ID != ""
		}
	}
	return Programme{}, false
}
