package livetv

import (
	"cmp"
	"encoding/binary"
	"hash/fnv"
	"math"
	"slices"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A channel's plan is worked out from the lengths of its titles, so a new length
// would move everything that ever aired. Each length therefore counts from a
// moment on: a title takes the one that counts at its own start. What began
// before that moment stays where it was, and the plan goes on behind it.
type titleLengths struct {
	of map[core.RatingKey][]titleLength // by from
	// changes are the moments from which any length counts, in order.
	changes []int64
	// loops are places of a list that plays in an endless loop, in order. A plan
	// begins at the last one before it instead of counting from the channel's epoch.
	loops []loopPlace
	// digest changes with the lengths. It is part of a compiled guide's recipe.
	digest string
}

// loopPlace is that the title at index of a channel's list starts at that moment.
type loopPlace struct {
	at    int64 // Unix milliseconds
	index int
	order string // loopOrder of that list
}

type titleLength struct {
	from   int64 // Unix milliseconds
	length int64 // milliseconds, 0 while the title is left out
	fill   int64 // milliseconds of commercials behind it, see titleFill
}

func newTitleLengths(rows map[core.RatingKey][]titleLength, loops []loopPlace, digest string) *titleLengths {
	if len(rows) == 0 {
		return nil
	}
	l := &titleLengths{of: rows, loops: loops, digest: digest}
	slices.SortFunc(l.loops, func(a, b loopPlace) int { return cmp.Compare(a.at, b.at) })
	for _, lengths := range rows {
		slices.SortFunc(lengths, func(a, b titleLength) int { return cmp.Compare(a.from, b.from) })
		for _, length := range lengths {
			l.changes = append(l.changes, length.from)
		}
	}
	slices.Sort(l.changes)
	l.changes = slices.Compact(l.changes)
	return l
}

// at returns a title as long as it is when it starts at that moment.
func (l *titleLengths) at(item Item, start time.Time) Item {
	if l == nil || item.Key == 0 {
		return item
	}
	at := start.UnixMilli()
	for _, length := range l.of[item.Key] {
		if length.from > at {
			break
		}
		item.DurationMS = length.length
	}
	return item
}

// out reports a title that is left out of the plan, from the last change on.
func (l *titleLengths) out(key core.RatingKey) bool {
	if l == nil || len(l.of[key]) == 0 {
		return false
	}
	lengths := l.of[key]
	return lengths[len(lengths)-1].length == 0
}

// fill is the time for commercials behind a title that starts at that moment.
func (l *titleLengths) fill(key core.RatingKey, start time.Time) time.Duration {
	fill := int64(0)
	if l != nil && key != 0 {
		for _, length := range l.of[key] {
			if length.from > start.UnixMilli() {
				break
			}
			fill = length.fill
		}
	}
	return time.Duration(fill) * time.Millisecond
}

// fills reports lengths with time for commercials.
func (l *titleLengths) fills() bool {
	if l != nil {
		for _, lengths := range l.of {
			if slices.ContainsFunc(lengths, func(a titleLength) bool { return a.fill > 0 }) {
				return true
			}
		}
	}
	return false
}

// titleFill is how much of its listed place a title that is shorter keeps on a
// channel with commercials between its programmes: as much as they fill, all of it
// where the programmes begin on the half hour. It is stored with the length, so
// that the plan doesn't move when a reel changes. known is false while the
// commercials aren't loaded.
func (c Channel) titleFill(item Item, real time.Duration) (fill time.Duration, known bool) {
	look := c.Look
	gap := time.Duration(item.DurationMS)*time.Millisecond - real
	if look == nil || look.Placement == "insert" || look.BreakPattern == nil && look.Breaks != "between" || gap <= 0 {
		return 0, true
	}
	if c.clipDuration == nil || look.BreakContent == "reel" && look.ReelID != "" && c.reel == nil {
		return 0, false
	}
	at := time.Unix(1<<33, 0) // any time will do, behind every reel's anchor
	c.momentHistory = &momentHistory{last: map[string]time.Time{}}
	clips := time.Duration(0)
	for _, item := range c.commercialsWithin(c.momentsWithin(at, gap), at, gap) {
		length := time.Duration(item.DurationMS) * time.Millisecond
		if fill += length; item.ReelClipID != "" {
			clips += length
		}
	}
	if look.BreakPattern != nil && look.BreakPattern.ClockAlignment == "half" && clips > 0 {
		return gap, true
	}
	if repeat := c.reelRepeat(); repeat > 0 && clips > 0 {
		// No more than the reel has between two times of the same clip.
		all := time.Duration(0)
		for _, clip := range c.reel.Clips {
			all += clip.Duration
		}
		if most := time.Duration(float64(all) * float64(real+gap) / float64(repeat)); clips > most {
			fill -= clips - most
		}
	}
	return min(fill, gap).Truncate(time.Second), true
}

// nextChange is the first moment after at from which another length counts.
func (l *titleLengths) nextChange(at time.Time) time.Time {
	if l != nil {
		if i, _ := slices.BinarySearch(l.changes, at.UnixMilli()+1); i < len(l.changes) {
			return time.UnixMilli(l.changes[i])
		}
	}
	return time.UnixMilli(math.MaxInt64 / int64(time.Millisecond))
}

// loopOrder identifies the order of a list. A place in another one means nothing.
func loopOrder(ordered []Item) string {
	h := fnv.New64a()
	var b [8]byte
	for _, item := range ordered {
		binary.LittleEndian.PutUint64(b[:], uint64(item.Key))
		h.Write(b[:])
		h.Write([]byte(item.Slate))
	}
	return strconv.FormatUint(h.Sum64(), 36)
}

// loopStart is where a plan of the list from a moment on begins to count.
func (l *titleLengths) loopStart(ordered []Item, epoch, from time.Time) (at time.Time, index int) {
	if l == nil || len(l.loops) == 0 {
		return epoch, 0
	}
	order := loopOrder(ordered)
	for _, place := range slices.Backward(l.loops) {
		if place.at <= from.UnixMilli() && place.order == order && place.index < len(ordered) {
			return time.UnixMilli(place.at).UTC(), place.index
		}
	}
	return epoch, 0
}
