package livetv

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"sort"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// fixedTimes reports blocks or pins of the owner. Such a channel plans with the
// listed lengths: the minutes that real ones gain over a day would come together as
// one long gap before the next fixed time.
func (c Channel) fixedTimes() bool { return len(c.Blocks) > 0 || len(c.Pins) > 0 }

// Schedule uses one calendar for epoch loops, dayparts and priority pins.
// Saved zero-value playout rules retain their original anchors and ordering.
func Schedule(c Channel, from, until time.Time) []Programme {
	if !until.After(from) || c.Kind != "virtual" {
		return nil
	}
	if c.clipDuration == nil {
		c.Look = nil
	}
	if c.fixedTimes() {
		c.lengths = nil
	}
	if len(c.Clock) > 0 && c.clipDuration != nil {
		return clockSchedule(c, from, until)
	}
	if c.Look != nil || len(c.Blocks) > 0 || len(c.Pins) > 0 || len(c.Sources) > 0 {
		c.momentHistory = &momentHistory{last: map[string]time.Time{}}
	}
	if c.Epoch.IsZero() {
		c.Epoch = time.Unix(0, 0).UTC()
	}
	return weeklySchedule(c, from, until)
}

// epochCalendar describes an unaligned continuous loop. It is a scheduling
// policy, independent of the age of the saved channel.
func epochCalendar(c Channel) bool {
	if c.Mode != "" || c.Align != "" || c.Fit != "" || c.RepeatDays > 0 || len(c.Filler) > 0 || c.MarathonKey != 0 || len(c.Pins) > 0 || len(c.Sources) > 0 {
		return false
	}
	if len(c.Items) == 0 && (c.OffAir || len(c.Fallback) > 0) {
		return false
	}
	return true
}

// emitCycle plays items back to back from anchor, optionally in a stable
// shuffle, clipping the item that would run past end. from/until only decide
// which programmes are returned; the cursor jumps whole cycles so a narrow
// window sees the same programme as a wide one.
func emitCycle(out *[]Programme, c Channel, items []Item, seg segment, anchor, end, from, until time.Time, salt int64) {
	if !end.After(from) || !until.After(anchor) {
		return
	}
	ordered := seg.order(items, seg.filler, c.Seed, salt)
	if len(ordered) == 0 {
		emitSlate(out, c, anchor, end, from, until)
		return
	}
	for _, item := range ordered {
		if item.DurationMS <= 0 || item.Slate == offAirSlate {
			return
		}
	}
	cursor, next, first := anchor, 0, from
	if seg.endless {
		if c.lengths.fills() {
			// Which commercials play depends on what played before. Each day begins
			// anew, so that every window has the same ones.
			first = dayStart(from, zoneOf(c.Timezone)).AddDate(0, 0, -1)
		}
		cursor, next = c.lengths.loopStart(ordered, anchor, first)
	}
	day := time.Time{}
	walkLoop(c.lengths, ordered, cursor, next, first, func(item Item, start time.Time, _ int) (time.Time, bool) {
		if !start.Before(end) || !start.Before(until) || len(*out) >= 20000 {
			return start, false
		}
		finish := start.Add(time.Duration(item.DurationMS) * time.Millisecond)
		finish = minTime(finish, end)
		appendProgramme(out, c, item, start, finish, from, until)
		fill := c.lengths.fill(item.Key, start)
		if fill == 0 || !finish.Before(end) {
			return finish, true
		}
		if today := dayStart(start, zoneOf(c.Timezone)); seg.endless && c.momentHistory != nil && !today.Equal(day) {
			day, *c.momentHistory = today, momentHistory{last: map[string]time.Time{}}
		}
		filled := minTime(finish.Add(fill), end)
		fillGap(out, c, nil, finish, filled, from, until)
		return filled, true
	})
}

// walkLoop goes through a list over and over from a place in it. It calls each for
// the titles from a little before a moment on, with the length they have at that
// start, until each says that it was the last.
func walkLoop(lengths *titleLengths, ordered []Item, cursor time.Time, next int, from time.Time, each func(item Item, start time.Time, index int) (end time.Time, more bool)) {
	for stuck := false; ; {
		// While no length changes, whole cycles are skipped in one step.
		change := lengths.nextChange(cursor)
		if limit := minTime(from, change); !stuck && limit.After(cursor.Add(6*time.Hour)) {
			var cycle time.Duration
			for _, item := range ordered {
				item = lengths.at(item, cursor)
				cycle += time.Duration(item.DurationMS)*time.Millisecond + lengths.fill(item.Key, cursor)
			}
			if cycle > 0 {
				cursor = cursor.Add(limit.Sub(cursor) / cycle * cycle)
			}
		}
		began := cursor
		for range ordered {
			item := lengths.at(ordered[next], cursor)
			if stuck { // all that is left of the list was left out
				item = ordered[next]
			}
			end, more := each(item, cursor, next)
			if !more {
				return
			}
			cursor, next = end, (next+1)%len(ordered)
			if !cursor.Before(change) {
				break
			}
		}
		stuck = cursor.Equal(began)
	}
}

func weeklySchedule(c Channel, from, until time.Time) []Programme {
	if len(c.Blocks) == 0 && epochCalendar(c) && (c.Look == nil || c.Look.Placement != "insert") {
		var out []Programme
		emitCycle(&out, c, c.Items, segment{shuffle: c.Shuffle, endless: true}, c.Epoch, until.Add(24*time.Hour), from, until, 0)
		return out
	}
	return scheduleCalendar(c, from, until, zoneOf(c.Timezone))
}

func scheduleDays(out []Programme, c Channel, date, from, until time.Time, loc *time.Location, recent programmeHistory, strips stripPositions) []Programme {
	for day := broadcastDay(date, loc); day.Before(until) && len(out) < 20000; {
		next := date.AddDate(0, 0, 1)
		dayEnd := broadcastDay(next, loc)
		if !dayEnd.After(day) {
			date, day = next, dayEnd
			continue
		}
		if c.momentHistory != nil && c.Look != nil && c.Look.BreakPattern == nil {
			c.momentHistory.lastBreak = day
		}
		var daily []Programme
		trim := func(at time.Time) {
			for len(daily) > 0 && !daily[len(daily)-1].Start.Before(at) {
				if position := daily[len(daily)-1].stripPosition; position != nil {
					(*position)--
				}
				daily = daily[:len(daily)-1]
			}
			if len(daily) > 0 && daily[len(daily)-1].End.After(at) {
				daily[len(daily)-1].End = at
			}
		}
		emit := func(cc Channel, seg segment, start, end int, salt int64, pin bool) {
			at := atMinute(day, start, loc)
			if pin {
				// A fixed appointment preempts a shifted programme.
				trim(at)
			} else if len(daily) > 0 {
				cc.programmingNotBefore = daily[len(daily)-1].End
			}
			emitSegment(&daily, cc, seg, day, start, end, day, dayEnd, loc, salt, recent)
			trim(dayEnd)
		}
		blocks := calendarBlocks(c, day)
		prev := 0
		for _, b := range blocks {
			if b.Start > prev {
				emit(c, baseSegment(c, day, strips), prev, b.Start, day.Unix(), false)
			}
			bc := c
			bc.programmingBlockID = b.ID
			bc.programmingRule = orText(b.Name, "Programme block")
			if b.Fit != "" {
				bc.programmingRule += " · overrun: " + b.Fit
			}
			if b.RepeatDays > 0 {
				bc.programmingRule += fmt.Sprintf(" · no repeats within %d days", b.RepeatDays)
			}
			bc.programmingPinned = b.pinned
			if b.Breaks != nil {
				bc.Look = effectiveBlockLook(c.Look, b.Breaks)
				bc.reel = b.reel
			}
			items, sequences := calendarItems(b.Sources, b.Items, c, day, b, strips)
			seg := segment{items: items, strips: sequences, filler: orFiller(b.Filler, c.Filler), shuffle: b.Shuffle, mode: orMode(b.Mode, c.Mode), align: orText(b.Align, c.Align), fit: orText(b.Fit, c.Fit), repeat: orInt(b.RepeatDays, c.RepeatDays), marathon: orKey(b.MarathonKey, c.MarathonKey), fallback: c.Fallback, offAir: c.OffAir}
			// Explicit sources have their own order; channel-wide playout must
			// never override an ordered show or a weighted mix.
			if len(b.Sources) > 0 {
				seg.mode = "sources"
				seg.shuffle = false
				seg.marathon = 0
				seg.align = b.Align
				seg.fit = b.Fit
				seg.repeat = b.RepeatDays
				if len(b.Sources) == 1 && b.Sources[0].Strip {
					seg.align = "half"
					seg.fit = "pad"
				}
			}
			emit(bc, seg, b.Start, b.End, day.Unix()+int64(b.Start), b.pinned)
			prev = b.End
		}
		if prev < 1440 {
			emit(c, baseSegment(c, day, strips), prev, 1440, day.Unix(), false)
		}
		for _, p := range daily {
			if p.End.After(from) && p.Start.Before(until) {
				if len(out) >= 20000 {
					return out
				}
				p.stripPosition = nil
				out = append(out, p)
			}
		}
		date, day = next, dayEnd
	}
	return out
}

func programmeRepeatGap(c Channel) time.Duration {
	d := c.RepeatDays
	for _, b := range c.Blocks {
		if b.RepeatDays > d {
			d = b.RepeatDays
		}
	}
	for _, p := range c.Pins {
		if p.RepeatDays > d {
			d = p.RepeatDays
		}
	}
	return time.Duration(min(max(d, 0), 30)) * 24 * time.Hour
}

type segment struct {
	strips                  map[string]stripSequence
	items, filler, fallback []Item
	shuffle                 bool
	mode, align, fit        string
	repeat                  int
	marathon                core.RatingKey
	offAir                  bool
	endless                 bool // counted from the channel's epoch, not from a day
}

func emitSegment(out *[]Programme, c Channel, seg segment, day time.Time, startMin, endMin int, from, until time.Time, loc *time.Location, salt int64, recent programmeHistory) {
	c.programmingFill = seg.mode == "sources"
	anchor := atMinute(day, startMin, loc)
	if c.programmingNotBefore.After(anchor) {
		anchor = c.programmingNotBefore
	}
	end := until
	if endMin < 1440 {
		end = atMinute(day, endMin, loc)
	}
	items := seg.items
	if len(items) == 0 {
		items = seg.fallback
		seg.fallback = nil
	}
	if len(items) == 0 {
		if len(seg.filler) > 0 {
			fillGap(out, c, seg.filler, anchor, end, from, until)
			return
		}
		if seg.offAir || seg.mode != "" || seg.align != "" || seg.repeat > 0 {
			emitSlate(out, c, anchor, end, from, until)
		}
		return
	}
	if len(seg.strips) > 0 || needsWalk(seg) || (c.Look != nil && c.Look.Placement == "insert") {
		emitWalk(out, c, items, seg, anchor, end, from, until, loc, salt, recent)
		return
	}
	emitCycle(out, c, items, seg, anchor, end, from, until, salt)
}

func needsWalk(seg segment) bool {
	return seg.mode == "random" || seg.align != "" || seg.repeat > 0 || seg.fit == "shift" || (seg.fit == "pad" && seg.mode == "sources")
}

const (
	offAirSlate = "offair"
	offAirTitle = "Off air"
	maxWalk     = 8_000_000
)

func emitWalk(out *[]Programme, c Channel, items []Item, seg segment, anchor, end, from, until time.Time, loc *time.Location, salt int64, recent programmeHistory) {
	if !end.After(anchor) || !until.After(anchor) {
		return
	}
	random := seg.mode == "random"
	var cycleFiller []Item
	if len(seg.strips) > 0 && !needsWalk(seg) && (c.Look == nil || c.Look.Placement != "insert") {
		cycleFiller = seg.filler
	}
	seq := seg.order(items, cycleFiller, c.Seed, salt)
	var units [][]Item
	var pos []int
	if random {
		units = unitsOf(arrange(items, nil, "order", false, c.Seed, salt, seg.marathon))
		pos = make([]int, len(units))
		if len(units) == 0 {
			fillGap(out, c, seg.filler, anchor, end, from, until)
			return
		}
	} else if len(seq) == 0 {
		fillGap(out, c, seg.filler, anchor, end, from, until)
		return
	}
	gap := time.Duration(seg.repeat) * 24 * time.Hour
	cursor := anchor
	step := int64(0)
	seqAt := 0
	var last core.RatingKey
	alignStep := alignDuration(seg.align)
	gapItems := orFiller(seg.filler, seg.fallback)
	for cursor.Before(end) && len(*out) < 20000 && step < maxWalk {
		if alignStep > 0 {
			start := snapForward(cursor, alignStep, loc)
			if start.After(cursor) {
				if !start.Before(end) {
					fillGap(out, c, gapItems, cursor, end, from, until)
					return
				}
				fillGap(out, c, gapItems, cursor, start, from, until)
				cursor = start
			}
		}
		var item Item
		var ok bool
		var ready time.Time
		if random {
			item, ready, ok = takeRandom(units, pos, c.Seed, salt, step, cursor, recent, gap, last)
		} else {
			item, seqAt, ok = takeSequence(seq, seqAt, cursor, recent, gap, seg.strips)
			if !ok {
				for _, candidate := range seq {
					ready = nextRepeat(ready, recent.ready(stripItem(candidate, seg.strips).Key, cursor, gap), cursor)
				}
			}
		}
		if !ok {
			if !ready.After(cursor) || !ready.Before(end) {
				fillGap(out, c, gapItems, cursor, end, from, until)
				return
			}
			fillGap(out, c, gapItems, cursor, ready, from, until)
			cursor = ready
			continue
		}
		listed := time.Duration(item.DurationMS) * time.Millisecond
		item = c.lengths.at(item, cursor)
		dur := time.Duration(item.DurationMS) * time.Millisecond
		if dur <= 0 {
			step++
			continue
		}
		finish := cursor.Add(dur)
		// What the real length left of the title's place belongs to commercials.
		place := time.Time{}
		if alignStep == 0 && dur < listed {
			if c.Look != nil && c.Look.BreakPattern != nil && c.Look.BreakPattern.ClockAlignment == "half" && c.reel != nil {
				place = cursor.Add(listed)
				if half := 30 * time.Minute; listed%half == 0 { // back to the half hour, if it was lost
					if place = snapForward(place.Add(-half+time.Nanosecond), half, loc); place.Before(finish) {
						place = place.Add(half)
					}
				}
				place = minTime(place, end)
			} else if fill := c.lengths.fill(item.Key, cursor); fill > 0 {
				place = minTime(finish.Add(fill), end)
			}
		}
		if seg.fit != "pad" && alignStep > 0 {
			if boundary := snapForward(cursor.Add(time.Nanosecond), alignStep, loc); finish.After(boundary) {
				finish = boundary
			}
		}
		if finish.After(end) {
			if seg.fit == "pad" && seg.mode == "sources" {
				fillGap(out, c, gapItems, cursor, end, from, until)
				return
			}
			if seg.fit != "shift" {
				finish = end
			}
		}
		if !finish.After(cursor) {
			return
		}
		podEnd := end
		if seg.fit == "shift" && finish.After(podEnd) {
			podEnd = finish
		}
		if !place.IsZero() {
			podEnd = maxTime(place, finish)
		}
		firstPiece := len(*out)
		finish = emitProgrammeWithPods(out, c, item, cursor, finish, from, until, podEnd)
		if strip := seg.strips[item.SourceID]; strip.position != nil && len(*out) > firstPiece {
			(*strip.position)++
			(*out)[firstPiece].stripPosition = strip.position
		}
		recent.last[item.Key] = cursor
		recent.limits.record(item.Key, cursor, gap)
		last = item.Key
		cursor = finish
		step++
		if cursor.Before(place) {
			fillGap(out, c, nil, cursor, place, from, until)
			cursor = place
			continue
		}
		if alignStep == 0 && c.Look != nil && (c.Look.Placement == "insert" || c.Look.BreakPattern != nil) && (c.Look.BreakPattern == nil || cursor.Before(end)) {
			for _, clip := range c.momentsWithin(cursor, end.Sub(cursor)) {
				finish := cursor.Add(time.Duration(clip.DurationMS) * time.Millisecond)
				if finish.After(end) {
					break
				}
				appendProgramme(out, c, clip, cursor, finish, from, until)
				cursor = finish
			}
		}
		if alignStep == 0 && seg.mode != "sources" && len(seg.filler) > 0 && cursor.Before(end) {
			bump := c.lengths.at(seg.filler[int(step)%len(seg.filler)], cursor)
			bd := time.Duration(bump.DurationMS) * time.Millisecond
			if bd > 0 {
				bf := cursor.Add(bd)
				if bf.After(end) {
					bf = end
				}
				appendProgramme(out, c, bump, cursor, bf, from, until)
				cursor = bf
			}
		}
	}
}

func stripItem(item Item, strips map[string]stripSequence) Item {
	if strip, ok := strips[item.SourceID]; ok {
		return strip.items[*strip.position%len(strip.items)]
	}
	return item
}

func takeSequence(seq []Item, at int, cursor time.Time, recent programmeHistory, gap time.Duration, strips map[string]stripSequence) (Item, int, bool) {
	if len(seq) == 0 {
		return Item{}, at, false
	}
	for k := 0; k < len(seq); k++ {
		j := (at + k) % len(seq)
		it := stripItem(seq[j], strips)
		if !recent.eligible(it.Key, cursor, gap) {
			continue
		}
		return it, (j + 1) % len(seq), true
	}
	return Item{}, at, false
}

func takeRandom(units [][]Item, pos []int, seed, salt, step int64, cursor time.Time, recent programmeHistory, gap time.Duration, last core.RatingKey) (Item, time.Time, bool) {
	open := openUnits(units, pos)
	if len(open) == 0 {
		clear(pos)
		open = openUnits(units, pos)
	}
	if len(open) == 0 {
		return Item{}, time.Time{}, false
	}
	start := int(stepHash(seed, salt, step) % uint64(len(open)))
	if u := open[start]; len(open) > 1 && units[u][pos[u]].Key == last {
		start++ // Prefer a different item, but still consider every unit.
	}
	var ready time.Time
	for k := range open {
		u := open[(start+k)%len(open)]
		it := units[u][pos[u]]
		if !recent.eligible(it.Key, cursor, gap) {
			ready = nextRepeat(ready, recent.ready(it.Key, cursor, gap), cursor)
			continue
		}
		pos[u]++
		return it, time.Time{}, true
	}
	return Item{}, ready, false
}

func openUnits(units [][]Item, pos []int) []int {
	var open []int
	for u := range units {
		if pos[u] < len(units[u]) {
			open = append(open, u)
		}
	}
	return open
}

func nextRepeat(ready, next, cursor time.Time) time.Time {
	if next.After(cursor) && (ready.IsZero() || next.Before(ready)) {
		return next
	}
	return ready
}

func fillGap(out *[]Programme, c Channel, filler []Item, fromCursor, end, winFrom, winUntil time.Time) {
	cursor := fromCursor
	var moments []Item
	if c.Look != nil && (c.Look.Placement != "insert" || c.programmingFill) {
		moments = c.momentsWithin(fromCursor, end.Sub(fromCursor))
	}
	if len(filler) == 0 {
		moments = c.commercialsWithin(moments, fromCursor, end.Sub(fromCursor))
	}
	if len(moments) > 0 {
		for _, item := range moments {
			finish := cursor.Add(time.Duration(item.DurationMS) * time.Millisecond)
			if finish.After(end) {
				break
			}
			appendProgramme(out, c, item, cursor, finish, winFrom, winUntil)
			cursor = finish
		}
	}
	if len(filler) == 0 {
		emitSlate(out, c, cursor, end, winFrom, winUntil)
		return
	}
	// Each day starts further into the filler, so a short gap at the same
	// time of night is not the same filler every night.
	// Non-negative even for a cursor before 1970 (a zero time reaches here
	// on a cold build): Go's % keeps the dividend's sign.
	n := int64(len(filler))
	i := int(((fromCursor.Unix()/86400)%n + n) % n)
	for cursor.Before(end) && len(*out) < 20000 {
		// Prefer the next filler that fits whole; cut one only when none does.
		pick := i % len(filler)
		for k := 0; k < len(filler); k++ {
			j := (i + k) % len(filler)
			if d := time.Duration(c.lengths.at(filler[j], cursor).DurationMS) * time.Millisecond; d > 0 && !cursor.Add(d).After(end) {
				pick = j
				break
			}
		}
		item := c.lengths.at(filler[pick], cursor)
		i = pick + 1
		dur := time.Duration(item.DurationMS) * time.Millisecond
		if dur <= 0 {
			emitSlate(out, c, cursor, end, winFrom, winUntil)
			return
		}
		finish := cursor.Add(dur)
		if finish.After(end) {
			finish = end
		}
		appendProgramme(out, c, item, cursor, finish, winFrom, winUntil)
		cursor = finish
	}
}

func emitSlate(out *[]Programme, c Channel, anchor, end, from, until time.Time) {
	if !end.After(anchor) {
		return
	}
	appendProgramme(out, c, Item{Title: offAirTitle, Slate: offAirSlate, DurationMS: end.Sub(anchor).Milliseconds()}, anchor, end, from, until)
}

func appendProgramme(out *[]Programme, c Channel, item Item, cursor, finish, from, until time.Time) {
	item = availableBreakItem(item, cursor)
	if !naturalBreakPolicy(c.Look) {
		item.BreakReleaseID = ""
		item.BreakRevision = ""
	}
	if finish.After(from) && cursor.Before(until) && finish.After(cursor) {
		*out = append(*out, Programme{naturalBreaks: naturalBreakPolicy(c.Look), BlockID: c.programmingBlockID, SourceID: item.SourceID, Pinned: c.programmingPinned, Rule: programmeRule(c, item), ID: fmt.Sprintf("%s-%d", c.ID, cursor.UnixMilli()), ChannelID: c.ID, Start: cursor, End: finish, Item: item})
	}
}

func (seg segment) order(items, filler []Item, seed, salt int64) []Item {
	return arrange(items, filler, seg.mode, seg.shuffle, seed, salt, seg.marathon)
}

func arrange(items, filler []Item, mode string, shuffle bool, seed, salt int64, marathon core.RatingKey) []Item {
	src := append([]Item(nil), items...)
	if marathon != 0 || mode == "marathon" {
		src = marathonItems(src, marathon)
	}
	var ordered []Item
	switch mode {
	case "shuffle":
		ordered = flatten(shuffleUnits(unitsOf(src), seed, salt))
	case "newest":
		ordered = flatten(newestUnits(unitsOf(src)))
	case "marathon", "order":
		ordered = flatten(unitsOf(src))
	case "random":
		ordered = src
	default:
		if shuffle {
			ordered = shuffleItems(src, seed, salt)
		} else {
			ordered = src
		}
	}
	if len(filler) == 0 || len(ordered) == 0 || mode == "random" {
		return ordered
	}
	var out []Item
	for i, it := range ordered {
		out = append(out, it)
		out = append(out, filler[i%len(filler)])
	}
	return out
}

func marathonItems(items []Item, key core.RatingKey) []Item {
	if key == 0 {
		for _, it := range items {
			if it.ShowKey != 0 {
				key = it.ShowKey
				break
			}
		}
	}
	if key == 0 {
		return items
	}
	var out []Item
	for _, it := range items {
		if it.ShowKey == key || it.Key == key {
			out = append(out, it)
		}
	}
	if len(out) == 0 {
		return items
	}
	return out
}

func unitsOf(items []Item) [][]Item {
	var out [][]Item
	index := map[core.RatingKey]int{}
	for _, it := range items {
		if it.ShowKey == 0 {
			out = append(out, []Item{it})
			continue
		}
		if i, ok := index[it.ShowKey]; ok {
			out[i] = append(out[i], it)
			continue
		}
		index[it.ShowKey] = len(out)
		out = append(out, []Item{it})
	}
	for i := range out {
		if len(out[i]) < 2 {
			continue
		}
		sort.SliceStable(out[i], func(a, b int) bool {
			ea, eb := out[i][a], out[i][b]
			if ea.Season != eb.Season {
				return ea.Season < eb.Season
			}
			if ea.Episode != eb.Episode {
				return ea.Episode < eb.Episode
			}
			return ea.Key < eb.Key
		})
	}
	return out
}

func shuffleUnits(units [][]Item, seed, salt int64) [][]Item {
	out := append([][]Item(nil), units...)
	sort.SliceStable(out, func(i, j int) bool {
		return orderHash(seed+salt, out[i][0]) < orderHash(seed+salt, out[j][0])
	})
	return out
}

func newestUnits(units [][]Item) [][]Item {
	out := append([][]Item(nil), units...)
	newest := func(u []Item) int64 {
		var m int64
		for _, it := range u {
			if it.ReleasedMS > m {
				m = it.ReleasedMS
			}
		}
		return m
	}
	sort.SliceStable(out, func(i, j int) bool {
		ni, nj := newest(out[i]), newest(out[j])
		if ni != nj {
			return ni > nj
		}
		return out[i][0].Title < out[j][0].Title
	})
	return out
}

func flatten(units [][]Item) []Item {
	var out []Item
	for _, u := range units {
		out = append(out, u...)
	}
	return out
}

func shuffleItems(items []Item, seed, salt int64) []Item {
	ordered := append([]Item(nil), items...)
	sort.SliceStable(ordered, func(i, j int) bool {
		return orderHash(seed+salt, ordered[i]) < orderHash(seed+salt, ordered[j])
	})
	return ordered
}

func orderHash(seed int64, item Item) uint64 {
	h := sha256.Sum256([]byte(fmt.Sprintf("%d/%d/%s", seed, item.Key, item.Title)))
	return binary.BigEndian.Uint64(h[:8])
}

func stepHash(seed, salt, step int64) uint64 {
	h := sha256.Sum256([]byte(fmt.Sprintf("r/%d/%d/%d", seed, salt, step)))
	return binary.BigEndian.Uint64(h[:8])
}

func zoneOf(name string) *time.Location {
	if name == "" {
		return time.UTC
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return time.UTC
	}
	return loc
}

func dayStart(t time.Time, loc *time.Location) time.Time {
	lt := t.In(loc)
	return time.Date(lt.Year(), lt.Month(), lt.Day(), 0, 0, 0, 0, loc)
}

func atMinute(day time.Time, minute int, loc *time.Location) time.Time {
	if minute == 0 {
		return day
	}
	return time.Date(day.Year(), day.Month(), day.Day(), minute/60, minute%60, 0, 0, loc)
}

func alignDuration(align string) time.Duration {
	switch align {
	case "hour":
		return time.Hour
	case "half":
		return 30 * time.Minute
	default:
		return 0
	}
}

func snapForward(t time.Time, step time.Duration, loc *time.Location) time.Time {
	for {
		local := t.In(loc)
		sinceHour := time.Duration(local.Minute())*time.Minute +
			time.Duration(local.Second())*time.Second + time.Duration(local.Nanosecond())
		next := t.Add((step - sinceHour%step) % step)
		_, zoneEnd := local.ZoneBounds()
		if !zoneEnd.After(t) || next.Before(zoneEnd) {
			return next
		}
		// The offset changes before the calculated boundary. Recompute
		// from the transition instant, which may itself be on the grid.
		t = zoneEnd
	}
}

func orText(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
func orMode(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
func orInt(a, b int) int {
	if a != 0 {
		return a
	}
	return b
}
func orKey(a, b core.RatingKey) core.RatingKey {
	if a != 0 {
		return a
	}
	return b
}
func orFiller(a, b []Item) []Item {
	if len(a) > 0 {
		return a
	}
	return b
}
