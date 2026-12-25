package livetv

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func lengthsFrom(rows map[core.RatingKey][]titleLength) *titleLengths {
	return newTitleLengths(rows, nil, "test")
}

// noHoles checks that a plan fills its window without a hole or an overlap.
func noHoles(t *testing.T, ps []Programme, from, until time.Time) {
	t.Helper()
	at := from
	for i, p := range ps {
		if i == 0 && !p.Start.After(from) {
			at = p.Start
		}
		if !p.Start.Equal(at) || !p.End.After(p.Start) {
			t.Fatalf("programme %d (%s%s) runs %v to %v, want it from %v", i, p.Item.Title, p.Item.Slate, p.Start, p.End, at)
		}
		at = p.End
	}
	if at.Before(until) {
		t.Fatalf("the plan ends at %v, want %v", at, until)
	}
}

func episodes(n int, listed time.Duration) []Item {
	var items []Item
	for i := range n {
		items = append(items, Item{Key: core.MovieKey(int64(i + 1)), Title: fmt.Sprint("Episode ", i+1), DurationMS: listed.Milliseconds()})
	}
	return items
}

// A length counts from its moment on. What aired before, and what is on at that
// moment, stays as it was; the next title follows the end of the one before.
func TestLengthsMoveOnlyWhatFollows(t *testing.T) {
	now := time.Date(2026, 12, 24, 20, 10, 0, 0, time.UTC)
	from, until := now.Add(-26*time.Hour), now.Add(8*24*time.Hour)
	for name, c := range map[string]Channel{
		"plain":           {ID: "c", Kind: "virtual", Items: episodes(7, 30*time.Minute)},
		"shuffled":        {ID: "c", Kind: "virtual", Items: episodes(7, 30*time.Minute), Shuffle: true, Seed: 9},
		"a day at a time": {ID: "c", Kind: "virtual", Items: episodes(7, 30*time.Minute), Mode: "random", Seed: 9},
		"with fillers":    {ID: "c", Kind: "virtual", Items: episodes(7, 30*time.Minute), Filler: []Item{{Key: core.MovieKey(50), Title: "Short", DurationMS: 90_000}}},
		"half-hour grid":  {ID: "c", Kind: "virtual", Items: episodes(7, 30*time.Minute), Align: "half", Filler: []Item{{Key: core.MovieKey(50), Title: "Short", DurationMS: 90_000}}},
	} {
		t.Run(name, func(t *testing.T) {
			before := Schedule(c, from, until)
			noHoles(t, before, from, until)
			change := now.Add(3 * time.Minute)
			rows := map[core.RatingKey][]titleLength{}
			for i := range 7 {
				rows[core.MovieKey(int64(i+1))] = []titleLength{{change.UnixMilli(), int64(21*60_000 + i*1000), 0}}
			}
			c.lengths = lengthsFrom(rows)
			after := Schedule(c, from, until)
			noHoles(t, after, from, until)
			changed := false
			for i, p := range after {
				if p.Start.Before(change) {
					if p.ID != before[i].ID || !p.End.Equal(before[i].End) || p.Item.Key != before[i].Item.Key {
						t.Fatalf("%v moved: %s until %v, was %s until %v", p.Start, p.Item.Title, p.End, before[i].Item.Title, before[i].End)
					}
					if !p.End.Before(change) && c.Mode == "" && after[i+1].Item.Key != before[i+1].Item.Key {
						t.Fatalf("%s follows, was %s", after[i+1].Item.Title, before[i+1].Item.Title)
					}
				} else if p.Item.Key <= core.MovieKey(7) && p.Item.Slate == "" {
					length := p.End.Sub(p.Start)
					if want := rows[p.Item.Key][0].length; p.Item.DurationMS != want || length.Milliseconds() > want {
						t.Fatalf("%s runs %v at %v, want %dms", p.Item.Title, length, p.Start, want)
					}
					changed = true
				}
			}
			if !changed {
				t.Fatal("no new length counts")
			}
			// Every window shows the same plan.
			for at := from.Add(time.Hour); at.Before(until); at = at.Add(17*time.Hour + 7*time.Minute) {
				got := Schedule(c, at, at.Add(2*time.Hour))
				noHoles(t, got, at, at.Add(2*time.Hour))
				if want := programmeSlice(after, at, at.Add(2*time.Hour)); fmt.Sprint(airingsOf(got)) != fmt.Sprint(airingsOf(want)) {
					t.Fatalf("%v: %v, want %v", at, airingsOf(got), airingsOf(want))
				}
			}
		})
	}
}

func airingsOf(ps []Programme) (out []string) {
	for _, p := range ps {
		out = append(out, fmt.Sprintf("%s=%d until %s", p.ID, p.Item.Key, p.End.Format("15:04:05")))
	}
	return out
}

// Lengths learned one after the other keep what aired between them.
func TestLengthsLearnedOneByOne(t *testing.T) {
	c := Channel{ID: "c", Kind: "virtual", Items: episodes(5, 30*time.Minute)}
	start := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	rows := map[core.RatingKey][]titleLength{}
	var aired []string
	at := start
	for range 60 {
		p := Schedule(c, at, at.Add(time.Second))[0]
		rows[p.Item.Key] = append(rows[p.Item.Key], titleLength{p.Start.UnixMilli(), int64(22+len(aired)%5) * 60_000, 0})
		c.lengths = lengthsFrom(rows)
		p = Schedule(c, at, at.Add(time.Second))[0]
		aired = append(aired, airingsOf([]Programme{p})[0])
		at = p.End
	}
	// The same from a place in the list, without the lengths that no longer count.
	half := Schedule(c, start, at)[30]
	placed := map[core.RatingKey][]titleLength{}
	for key, lengths := range rows {
		for i, length := range lengths {
			if i+1 == len(lengths) || lengths[i+1].from > half.Start.UnixMilli() {
				placed[key] = append(placed[key], length)
			}
		}
	}
	short := c
	short.lengths = newTitleLengths(placed, []loopPlace{{half.Start.UnixMilli(), int(half.Item.Key-core.MovieKey(1)) % 5, loopOrder(c.Items)}}, "short")
	if got, want := airingsOf(Schedule(short, half.Start, at)), aired[30:]; !slices.Equal(got, want) {
		t.Fatalf("from a place in the list: %v, want %v", got, want)
	}
	got := airingsOf(Schedule(c, start, at))
	if len(got) != len(aired) {
		t.Fatalf("%d programmes, %d aired", len(got), len(aired))
	}
	for i := range got {
		if got[i] != aired[i] {
			t.Fatalf("programme %d is %s, aired %s", i, got[i], aired[i])
		}
	}
}

// A year of changes costs a plan nothing while each leaves its place in the list.
func BenchmarkScheduleWithLengths(b *testing.B) {
	c := Channel{ID: "c", Kind: "virtual", Items: episodes(5000, 30*time.Minute)}
	now := time.Date(2026, 12, 24, 20, 0, 0, 0, time.UTC)
	run := func(name string, l *titleLengths) {
		b.Run(name, func(b *testing.B) {
			c := c
			c.lengths = l
			for b.Loop() {
				Schedule(c, now, now.Add(7*24*time.Hour))
			}
		})
	}
	run("none", nil)
	rows := map[core.RatingKey][]titleLength{}
	for i := range 300 {
		rows[c.Items[i*7].Key] = []titleLength{{now.Add(-time.Duration(i) * 24 * time.Hour).UnixMilli(), 23 * 60_000, 0}}
	}
	run("300 changes", newTitleLengths(rows, nil, ""))
	run("300 changes, placed", newTitleLengths(rows, []loopPlace{{now.Add(-time.Hour).UnixMilli(), 17, loopOrder(c.Items)}}, ""))
}

// A whole day of every kind of channel, with everything that takes air time. The
// real length of each title is learned as it starts. There is no hole and no
// overlap, what has begun stays as it was, and only the owner's grid and fixed
// times leave a gap, which commercials fill.
func TestADayOfEverythingOnAir(t *testing.T) {
	anchor := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	reel := &ReelSnapshot{ID: "ads", Anchor: anchor, Order: "sequence", Clips: []ReelClip{{ID: "a", Name: "A", Duration: 12 * time.Second}, {ID: "b", Name: "B", Duration: 20 * time.Second}, {ID: "c", Name: "C", Duration: 28 * time.Second}}}
	between := &ChannelLook{LookID: "look", Breaks: "between", BreakContent: "reel", ReelID: "ads", BreakSeconds: 60, Placement: "insert"}
	filling := &ChannelLook{LookID: "look", Breaks: "between", BreakContent: "reel", ReelID: "ads", BreakSeconds: 60}
	inside, _ := EraBreakPattern("1990s")
	inside.Inside, inside.NoRepeatMinutes = true, 0
	weather := &ChannelLook{LookID: "look", Breaks: "between", BreakContent: "segments", SegmentIDs: []string{"plugin:test/weather"}, Placement: "insert"}
	blocks := []Block{{ID: "news", Start: 18 * 60, End: 19*60 + 30, Items: episodes(3, 45*time.Minute)}}
	pins := []PinnedSlot{{ID: "film", Start: 21 * 60, End: 23 * 60, Items: []Item{{Key: core.MovieKey(9), Title: "Film", DurationMS: (120 * time.Minute).Milliseconds()}}}}
	clock := []ClockSlot{{SegmentID: "plugin:test/clock", Minute: 0, EveryMinutes: 60, Until: 1440}}
	for name, tc := range map[string]struct {
		c    Channel
		gaps bool // the owner's fixed times leave some
	}{
		"plain":                   {c: Channel{}},
		"commercials":             {c: Channel{Look: between}},
		"commercials in episodes": {c: Channel{Look: &ChannelLook{LookID: "look", Breaks: "between", BreakContent: "reel", ReelID: "ads", Placement: "insert", BreakPlacement: "even", BreakPattern: &inside}}},
		"grid with commercials":   {c: Channel{Align: "half", Fit: "pad", Look: filling}, gaps: true},
		"grid":                    {c: Channel{Align: "half", Fit: "pad"}, gaps: true},
		"blocks and pins":         {c: Channel{Blocks: blocks, Pins: pins}, gaps: true},
		"weather":                 {c: Channel{Look: weather}},
		"everything":              {c: Channel{Align: "half", Fit: "pad", Blocks: blocks, Pins: pins, Clock: clock, Look: filling}, gaps: true},
	} {
		t.Run(name, func(t *testing.T) {
			c := tc.c
			c.ID, c.Kind, c.Mode, c.Epoch, c.Items = "c", "virtual", "order", anchor, episodes(9, 30*time.Minute)
			if name == "plain" {
				c.Mode = ""
			}
			c.clipDuration, c.reel = testGraphics{}.Duration, reel
			day, end := anchor.Add(72*time.Hour), anchor.Add(96*time.Hour)
			real := func(key core.RatingKey) int64 { return int64(22*60+7*int(key-core.MovieKey(0))) * 1000 }
			if c.fixedTimes() { // it plans with the listed lengths
				real = func(core.RatingKey) int64 { return (3 * time.Hour).Milliseconds() }
			}
			rows := map[core.RatingKey][]titleLength{}
			var aired []string
			var plan []Programme
			for at := day; at.Before(end); {
				plan = Schedule(c, day, end)
				noHoles(t, plan, day, end)
				for i, was := range aired {
					if got := airingsOf(plan[i : i+1])[0]; got != was {
						t.Fatalf("aired %s, the plan says %s now", was, got)
					}
				}
				p := plan[len(aired)]
				if _, known := rows[p.Item.Key]; p.Item.Key != 0 && !known {
					rows[p.Item.Key] = []titleLength{{p.Start.Add(-p.sourceOffset).UnixMilli(), real(p.Item.Key), 0}}
					c.lengths = lengthsFrom(rows)
					p = Schedule(c, day, end)[len(aired)]
				}
				aired = append(aired, airingsOf([]Programme{p})[0])
				at = p.End
			}
			plan = Schedule(c, day, end)
			var gap, clips time.Duration
			for _, p := range plan {
				length := p.End.Sub(p.Start)
				if p.Item.Slate == offAirSlate {
					gap += length
				}
				if p.Item.ReelClipID != "" {
					clips += length
					if length.Milliseconds() != p.Item.DurationMS {
						t.Fatalf("a commercial was cut at %v", p.Start)
					}
				}
				if p.Item.Key != 0 && p.sourceOffset+length > time.Duration(real(p.Item.Key))*time.Millisecond {
					t.Fatalf("%s runs until %v of its file at %v", p.Item.Title, p.sourceOffset+length, p.End)
				}
			}
			if !tc.gaps && gap > 0 {
				t.Errorf("%v of gaps in a day", gap)
			}
			if c.Look != nil && c.Look.BreakContent == "reel" && clips == 0 {
				t.Error("no commercial was on")
			}
			if name == "grid with commercials" && gap > 40*time.Minute {
				t.Errorf("%v of the gaps have no commercials, %v have", gap, clips)
			}
			t.Logf("%d programmes, %v of commercials, %v of gaps", len(plan), clips, gap)
		})
	}
}

// Every kind of channel that the console can make, with episodes of 22 minutes
// that are listed with 30. From the moment that is known on, no title is cut off or
// follows itself, the times that the owner chose stay, and there is no gap but
// where they leave one. Commercials keep the listed places as far as they last.
func TestRealLengthsKeepWhatTheOwnerChose(t *testing.T) {
	anchor := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	at := anchor.Add(3*24*time.Hour + 9*time.Hour + 10*time.Minute)
	until := anchor.Add(5 * 24 * time.Hour)
	const listed, real, m = 30 * time.Minute, 22*time.Minute + 21*time.Millisecond, time.Minute
	var clips []ReelClip
	for i := range 40 {
		clips = append(clips, ReelClip{ID: fmt.Sprint("clip", i), Name: "Ad", Duration: time.Duration(15+i%4*5) * time.Second})
	}
	pattern, _ := EraBreakPattern("1980s")
	between := pattern
	between.Inside = false
	looks := map[string]*ChannelLook{
		"no commercials": nil,
		"between":        {Breaks: "between", BreakContent: "reel", ReelID: "ads", BreakSeconds: 60, Placement: "gap"},
		"between, 1980s": {Breaks: "between", BreakContent: "reel", ReelID: "ads", Placement: "gap", BreakPattern: &between},
		"inserted":       {Breaks: "between", BreakContent: "reel", ReelID: "ads", BreakSeconds: 60, Placement: "insert"},
		"inside, 1980s":  {Breaks: "between", BreakContent: "reel", ReelID: "ads", Placement: "insert", BreakPlacement: "even", BreakPattern: &pattern},
	}
	minutes := func(from, to, step int, fit string) (blocks []Block) {
		for start := from; start < to; start += step {
			blocks = append(blocks, Block{ID: fmt.Sprint("b", start), Start: start, End: start + step, Fit: fit, Items: episodes(9, listed)[start/step%7 : start/step%7+3]})
		}
		return blocks
	}
	for grid, step := range map[string]time.Duration{"": 0, "half": 30 * m, "hour": time.Hour} {
		for blocksName, blocks := range map[string][]Block{"no blocks": nil, "half hours": minutes(18*60, 22*60, 30, "pad"), "long blocks": minutes(12*60, 18*60, 90, "")} {
			for lookName, look := range looks {
				t.Run(fmt.Sprintf("grid %q, %s, %s", grid, blocksName, lookName), func(t *testing.T) {
					c := Channel{ID: "c", Kind: "virtual", Epoch: anchor, Items: episodes(9, listed), Align: grid, Blocks: blocks, Look: look}
					if grid != "" {
						c.Fit = "pad"
					}
					c.clipDuration = testGraphics{}.Duration
					if look != nil {
						c.reel = &ReelSnapshot{ID: "ads", Anchor: anchor, Order: "sequence", Clips: clips}
					}
					before := Schedule(c, anchor.Add(48*time.Hour), until)
					start, index := at, 0
					if ordered, epoch, ok := endlessLoop(c); ok {
						start, index = c.lengths.loopFrom(ordered, epoch, at)
					}
					rows := map[core.RatingKey][]titleLength{}
					for _, item := range c.Items {
						fill, known := c.titleFill(item, real)
						if !known {
							t.Fatal("the commercials are not known")
						}
						rows[item.Key] = []titleLength{{start.UnixMilli(), real.Milliseconds(), fill.Milliseconds()}}
					}
					var loops []loopPlace
					if ordered, _, ok := endlessLoop(c); ok {
						loops = []loopPlace{{start.UnixMilli(), index, loopOrder(ordered)}}
					}
					c.lengths = newTitleLengths(rows, loops, "")
					after := Schedule(c, anchor.Add(48*time.Hour), until)
					if blocks != nil {
						// With times of the owner the plan stays as it was listed.
						if !slices.Equal(airingsOf(after), airingsOf(before)) {
							t.Fatal("the plan with blocks has changed")
						}
						return
					}
					noHoles(t, after, anchor.Add(48*time.Hour), until)
					for i, p := range before {
						if !p.End.Before(start) {
							break
						}
						if after[i].ID != p.ID || after[i].Item.Key != p.Item.Key || !after[i].End.Equal(p.End) {
							t.Fatalf("%v moved, before the lengths count", airingsOf(before[i:i+1]))
						}
					}
					// Any other window shows the same.
					if narrow := Schedule(c, at.Add(20*time.Hour), at.Add(26*time.Hour)); !slices.Equal(airingsOf(narrow), airingsOf(slices.DeleteFunc(slices.Clone(after), func(p Programme) bool {
						return !p.End.After(at.Add(20*time.Hour)) || !p.Start.Before(at.Add(26*time.Hour))
					}))) && look == nil {
						t.Error("another window has another plan")
					}
					var last Programme
					aired, card, ads := time.Duration(0), time.Duration(0), time.Duration(0)
					midnight := func(at time.Time) bool { return at.Equal(dayStart(at, time.UTC)) }
					for _, p := range after {
						if !p.Start.After(start) || p.Start.After(until.Add(-3*time.Hour)) {
							continue
						}
						switch {
						case p.Item.Slate == offAirSlate:
							card += p.End.Sub(p.Start)
						case p.Item.Key == 0:
							ads += p.End.Sub(p.Start)
						case p.sourceOffset > 0:
							aired += p.End.Sub(p.Start)
						default:
							if last.ID != "" && aired != real && !midnight(p.Start) && !midnight(last.End) {
								t.Fatalf("%s at %v ran %v", last.Item.Title, last.Start, aired)
							}
							if last.ID != "" && last.Item.Key == p.Item.Key && last.BlockID == p.BlockID && !midnight(p.Start) {
								t.Fatalf("%s twice, at %v and %v", p.Item.Title, last.Start, p.Start)
							}
							if step > 0 && p.Start.Sub(anchor)%step != 0 {
								t.Fatalf("%s begins at %v", p.Item.Title, p.Start)
							}
							if lookName == "inside, 1980s" && p.Start.Sub(anchor)%(30*m) != 0 && step == 0 && p.Start.After(start.Add(35*m)) {
								t.Fatalf("%s begins at %v", p.Item.Title, p.Start)
							}
							last, aired = p, p.End.Sub(p.Start)
						}
						if p.Item.Key != 0 {
							last.End = p.End
						}
					}
					t.Logf("RESULT %-5q %-12s %-15s card %6v commercials %6v", grid, blocksName, lookName, card.Round(m), ads.Round(m))
					if card > 0 && step == 0 && blocks == nil && lookName != "inside, 1980s" && lookName != "between, 1980s" {
						t.Errorf("a card for %v, and the owner chose no times", card)
					}
				})
			}
		}
	}
}
