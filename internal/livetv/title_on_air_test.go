package livetv

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"github.com/braedonsaunders/ether/internal/store"
)

func filmChannel(id string, films int, listed time.Duration) Channel {
	c := Channel{ID: id, Name: id, Number: "1", Kind: "virtual", Enabled: true}
	for i := range films {
		c.Items = append(c.Items, Item{Key: core.MovieKey(int64(i + 1)), Title: fmt.Sprint("Film ", i+1), DurationMS: listed.Milliseconds()})
	}
	return c
}

// storedPlan is the plan that the stored lengths give now.
func storedPlan(t *testing.T, db *sql.DB, c Channel, from, until time.Time) []Programme {
	t.Helper()
	stored, err := readChannelLengths(t.Context(), db, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	c.lengths = stored[c.ID]
	return Schedule(c, from, until)
}

// A channel gets the lengths of its files at its next boundary, also when a title
// was watched before they were collected. What is learned then waits for a night.
func TestWatchedChannelGetsItsLengthsAtOnce(t *testing.T) {
	now := time.Date(2026, 12, 24, 17, 10, 0, 0, time.UTC)
	length := 55 * time.Minute
	db := store.OpenTest(t)
	const films = 40
	s := testService(t, Options{DB: db, Now: func() time.Time { return now }, FileLengths: func(context.Context, []core.RatingKey, time.Time) (map[core.RatingKey][]time.Duration, []core.RatingKey, error) {
		out := map[core.RatingKey][]time.Duration{}
		for i := range films {
			out[core.MovieKey(int64(i+1))] = []time.Duration{length}
		}
		return out, nil, nil
	}})
	c := filmChannel("films", films, time.Hour)
	if _, err := s.SaveChannel(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	first := storedPlan(t, db, c, now, now.Add(10*time.Hour))
	if err := s.moveAfter(t.Context(), c, first[1], length, false); err != nil {
		t.Fatal(err)
	}
	if err := s.collectLengths(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, p := range storedPlan(t, db, c, now, now.Add(60*time.Hour))[1:] {
		if p.End.Sub(p.Start) != length {
			t.Fatalf("%s at %v still has %v", p.Item.Title, p.Start, p.End.Sub(p.Start))
		}
	}
	// Another version of every file.
	before := storedPlan(t, db, c, now, now.Add(lengthsAhead))
	length = 58 * time.Minute
	if err := s.collectLengths(t.Context()); err != nil {
		t.Fatal(err)
	}
	if after := storedPlan(t, db, c, now, now.Add(lengthsAhead)); !slices.Equal(airingsOf(after), airingsOf(before)) {
		t.Fatal("lengths that were learned later count at once")
	}
	if all := storedPlan(t, db, c, now, now.Add(60*time.Hour)); all[len(all)-2].End.Sub(all[len(all)-2].Start) != length {
		t.Fatal("lengths that were learned later never count")
	}
}

// Two pictures of a channel show copies of different length. The plan ends the
// film with the longer one, on this node and on another, and once that has closed
// with the other.
func TestShorterCopyDoesNotEndTheLongerOne(t *testing.T) {
	now := time.Date(2026, 12, 24, 17, 10, 0, 0, time.UTC)
	const long, short = 120 * time.Minute, 115 * time.Minute
	for _, cluster := range []bool{false, true} {
		t.Run(fmt.Sprint("cluster ", cluster), func(t *testing.T) {
			db := store.OpenTest(t)
			clock := &testClock{now: now}
			node := func() *Service {
				return testService(t, Options{DB: db, Now: clock.Now, Clustered: func() bool { return cluster }})
			}
			s := node()
			c := filmChannel("films", 10, long)
			if _, err := s.SaveChannel(t.Context(), c); err != nil {
				t.Fatal(err)
			}
			film := storedPlan(t, db, c, now, now.Add(12*time.Hour))[1]
			picture := func(s *Service) *scheduleBroadcastPlanner {
				return &scheduleBroadcastPlanner{s: s, channel: c, user: core.User{ID: 1}}
			}
			uhd, hd := picture(s), picture(s)
			if cluster {
				uhd = picture(node())
			}
			closed := uhd.fileOpened(film, film.Start.Add(long))
			uhd.s.programmeOpened(c, film, long, "uhd")
			defer hd.fileOpened(film, film.Start.Add(short))()
			runs := func() time.Duration {
				t.Helper()
				p := storedPlan(t, db, c, clock.Now(), clock.Now().Add(time.Hour))[0]
				if p.ID != film.ID {
					t.Fatalf("%s is on", p.ID)
				}
				return p.End.Sub(p.Start)
			}
			end := func(at time.Time) {
				clock.Set(at)
				hd.mu.Lock()
				hd.tellEndLocked(broadcastPlan{id: "film", airing: film}, film.Start.Add(short), at)
				hd.mu.Unlock()
				time.Sleep(300 * time.Millisecond) // the change goes its own way
			}
			if cluster {
				for length := time.Duration(0); length == 0; time.Sleep(time.Millisecond) {
					var err error
					if length, err = s.openedLength(t.Context(), c.ID, film.Item.Key, film.Start); err != nil {
						t.Fatal(err)
					}
				}
			}
			end(film.Start.Add(short - time.Minute))
			if got := runs(); got != long {
				t.Fatalf("the film ends after %v while a copy of %v is on", got, long)
			}
			closed()
			at := film.Start.Add(short + 30*time.Second)
			end(at)
			if got, want := runs(), short+30*time.Second+nextOpens; !cluster && got != want || cluster && got != long {
				t.Fatalf("with the longer copy closed the film ends after %v", got)
			}
		})
	}
}

// Titles that can't be opened give way to the next one three times in an hour, how
// ever often somebody tunes in anew, and not when a line is down for all channels.
func TestDeadLineDoesNotRunThroughTheList(t *testing.T) {
	now := time.Date(2026, 12, 24, 17, 10, 0, 0, time.UTC)
	clock := &testClock{now: now}
	pb := &eveningPlayback{titles: map[core.RatingKey]eveningTitle{}, programmeSourcePlayback: programmeSourcePlayback{ready: map[core.RatingKey]string{}}}
	for i := range 40 {
		pb.titles[core.MovieKey(int64(i+1))] = eveningTitle{listed: time.Hour, missing: true}
	}
	s := testService(t, Options{Playback: pb, Now: clock.Now})
	skipped := func(c Channel, film int) bool {
		t.Helper()
		p := &scheduleBroadcastPlanner{s: s, channel: c, user: core.User{ID: 1, IsOwner: true}, format: smallBroadcastFormat(), sourceKbps: 3000}
		plan := p.programme(Programme{ID: fmt.Sprint(film), ChannelID: c.ID, Start: clock.Now().Add(-time.Minute), End: clock.Now().Add(time.Hour), Item: c.Items[film]})
		if _, _, err := p.openProgrammeSources(t.Context(), c, plan.airing, plan, nil); err == nil {
			t.Fatal("a film that doesn't exist opened")
		}
		_, card := p.tailPlan(plan.id)
		return card
	}
	one, other := filmChannel("one", 40, time.Hour), filmChannel("other", 40, time.Hour)
	for _, c := range []Channel{one, other} {
		if _, err := s.SaveChannel(t.Context(), c); err != nil {
			t.Fatal(err)
		}
	}
	count := 0
	for film := range 20 { // forty minutes
		if skipped(one, film) {
			count++
		}
		clock.Set(clock.Now().Add(2 * time.Minute))
	}
	if count != mostSkipped {
		t.Fatalf("%d films gave way in forty minutes, want %d", count, mostSkipped)
	}
	clock.Set(clock.Now().Add(2 * time.Hour))
	if !skipped(one, 21) {
		t.Fatal("no film gives way hours later")
	}
	if skipped(other, 21) {
		t.Fatal("a film gave way while another channel couldn't open one either")
	}
}

// The whole way with a channel's commercials: with them the listed place stays and
// they fill it, without them the next film follows, and changing that counts from
// the next boundary on.
func TestCommercialsFillWhatTheLengthsLeave(t *testing.T) {
	now := time.Date(2026, 12, 24, 20, 10, 0, 0, time.UTC)
	const listed, real = 30 * time.Minute, 22 * time.Minute
	reel := ReelSnapshot{ID: "ads", Anchor: time.Unix(0, 0).UTC(), Order: "sequence"}
	for i := range 40 {
		reel.Clips = append(reel.Clips, ReelClip{ID: fmt.Sprint("clip", i), Name: "Ad", Duration: 30 * time.Second})
	}
	s := testService(t, Options{Now: func() time.Time { return now }, Graphics: testGraphics{},
		Reels: func(context.Context, string) (ReelSnapshot, error) { return reel, nil },
		FileLengths: func(_ context.Context, keys []core.RatingKey, _ time.Time) (map[core.RatingKey][]time.Duration, []core.RatingKey, error) {
			out := map[core.RatingKey][]time.Duration{}
			for _, key := range keys {
				out[key] = []time.Duration{real}
			}
			return out, nil, nil
		}})
	c := filmChannel("episodes", 7, listed)
	for i := range c.Items {
		c.Items[i].Key = core.EpisodeKey(7, 1, i+1)
	}
	between := &ChannelLook{LookID: "look", Breaks: "between", BreakContent: "reel", ReelID: "ads", BreakSeconds: 60, Placement: "gap"}
	for _, look := range []*ChannelLook{between, nil, between} {
		c.Look = look
		if _, err := s.SaveChannel(t.Context(), c); err != nil {
			t.Fatal(err)
		}
		if err := s.RefreshGuide(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := s.buildVirtualGuide(t.Context(), false); err != nil {
			t.Fatal(err)
		}
		if err := s.collectLengths(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := s.RefreshGuide(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := s.buildVirtualGuide(t.Context(), false); err != nil {
			t.Fatal(err)
		}
		plan := s.virtualProgrammes(c, now, now.Add(20*time.Hour), "playback")
		noHoles(t, plan, now, now.Add(20*time.Hour))
		var films []Programme
		commercials := time.Duration(0)
		for _, p := range plan[1:] {
			if p.Item.Key != 0 {
				films = append(films, p)
			} else if p.Item.ReelClipID != "" {
				commercials += p.End.Sub(p.Start)
			}
		}
		for i, p := range films[1 : len(films)-1] {
			place := films[i+2].Start.Sub(p.Start)
			if p.End.Sub(p.Start) != real || look == nil && place != real || look != nil && (place < listed-30*time.Second || place > listed) {
				t.Fatalf("commercials %t: %s at %v runs %v and has %v", look != nil, p.Item.Title, p.Start, p.End.Sub(p.Start), place)
			}
		}
		if (commercials > time.Hour) != (look != nil) {
			t.Fatalf("commercials %t: %v of them", look != nil, commercials)
		}
	}
}

// Ten of forty films have no copy, and Ether knows it. Until the next night
// another one stands in each one's place, never one that is on anyway near it, and
// no time in the guide moves. From then on they are out of the plan, without a
// hole. A film that gets a copy comes back. When most have none, something else is
// wrong, and at least half stay. What somebody wanted to record is not recorded
// from a stand-in, and is taken up again when the film is on.
func TestTitlesWithoutACopyAreLeftOut(t *testing.T) {
	now := time.Date(2026, 12, 24, 17, 10, 0, 0, time.UTC)
	clock := &testClock{now: now}
	var missing knownCopies
	const films = 40
	for i := range films {
		if i%4 == 1 {
			missing.Store(core.MovieKey(int64(i+1)), true)
		}
	}
	owner, dir := core.User{ID: 1, IsOwner: true}, t.TempDir()
	s := testService(t, Options{Now: clock.Now, Availability: &missing, DVR: func() DVRSettings { return DVRSettings{Dir: dir} }, InputUser: func(context.Context) (*core.User, error) { return &owner, nil }})
	c := filmChannel("films", films, 50*time.Minute)
	for i := range c.Items {
		c.Items[i].DurationMS += int64(i%5) * time.Minute.Milliseconds()
	}
	if _, err := s.SaveChannel(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	guide := func() {
		t.Helper()
		if err := s.RefreshGuide(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := s.buildVirtualGuide(t.Context(), false); err != nil {
			t.Fatal(err)
		}
	}
	round := func() { // what the readiness loop does while somebody watches
		t.Helper()
		guide()
		ps := s.readinessSchedule(c, clock.Now(), clock.Now().Add(3*time.Hour))
		for _, p := range ps {
			s.checkReady(t.Context(), p.Item.Key)
		}
		if err := s.withoutCopies(t.Context(), c, ps); err != nil {
			t.Fatal(err)
		}
		guide()
	}
	on := func() Programme {
		t.Helper()
		for {
			if ps := s.virtualProgrammes(c, clock.Now(), clock.Now().Add(time.Second), "guide"); len(ps) == 1 {
				return ps[0]
			}
			guide() // the clock jumped, and the service put the guide away
		}
	}
	watch := func(for_ time.Duration) (aired []Programme) {
		t.Helper()
		for end := clock.Now().Add(for_); clock.Now().Before(end); clock.Set(clock.Now().Add(10 * time.Minute)) {
			before := on()
			round()
			if after := on(); after.ID != before.ID || after.Item.Key != before.Item.Key || !after.End.Equal(before.End) {
				t.Fatalf("%s was on and is %s", before.Item.Title, after.Item.Title)
			}
			if len(aired) == 0 || aired[len(aired)-1].ID != before.ID {
				if n := len(aired); n > 0 && !aired[n-1].End.Equal(before.Start) {
					t.Fatalf("a hole of %v before %s", before.Start.Sub(aired[n-1].End), before.Item.Title)
				}
				aired = append(aired, before)
			}
		}
		return aired
	}
	check := func(aired []Programme) {
		t.Helper()
		for i, p := range aired {
			if _, gone := missing.Load(p.Item.Key); gone && i > 0 {
				t.Errorf("%s has no copy and is on at %v", p.Item.Title, p.Start)
			}
			for _, q := range aired[:i] {
				if q.Item.Key == p.Item.Key && p.Start.Sub(q.Start) < standInApart {
					t.Errorf("%s is on at %v and %v", p.Item.Title, q.Start, p.Start)
				}
			}
		}
	}
	guide()
	told := s.virtualProgrammes(c, now, now.Add(24*time.Hour), "guide")
	var wanted dvr.Job
	for _, p := range told[3:] {
		if _, gone := missing.Load(p.Item.Key); gone {
			var err error
			if wanted, err = s.recorder.store.ScheduleOnce(t.Context(), owner.ID, dvrProgramme(p, c.Name), 0, 0, 1); err != nil {
				t.Fatal(err)
			}
			break
		}
	}
	job := func() dvr.Job {
		t.Helper()
		if err := s.recorder.planner.RunViewer(t.Context(), owner.ID); err != nil {
			t.Fatal(err)
		}
		job, err := s.recorder.store.Job(t.Context(), wanted.ID)
		if err != nil {
			t.Fatal(err)
		}
		return job
	}
	today := watch(23 * time.Hour)
	check(today)
	standIns := 0
	for i, p := range today {
		if p.ID != told[i].ID || !p.End.Equal(told[i].End) {
			t.Fatalf("today's guide moved: %v is %v", airingsOf(told[i:i+1]), airingsOf(today[i:i+1]))
		}
		if p.standIn {
			standIns++
		}
	}
	if standIns < 5 {
		t.Errorf("%d stand-ins in a day", standIns)
	}
	if j := job(); j.Status != dvr.JobSkipped || j.Reason != dvr.ReasonNotInGuide {
		t.Errorf("a film without a copy is recorded: %s, %s", j.Status, j.Reason)
	}
	watch(20 * time.Hour)
	tomorrow := watch(20 * time.Hour)
	check(tomorrow)
	later := 0 // what was found missing within the last day
	for _, p := range tomorrow {
		if p.standIn {
			later++
		}
	}
	if later > 2 {
		t.Errorf("%d films still stand in two days later", later)
	}
	// The wanted one gets a copy.
	found := core.MovieKey(0)
	for _, item := range c.Items {
		if item.Title == wanted.Programme.Title {
			found = item.Key
		}
	}
	missing.Delete(found)
	since := clock.Now()
	check(watch(40 * time.Hour))
	if j := job(); j.Status == dvr.JobSkipped || !j.Programme.Start.After(since) || j.Programme.Title != wanted.Programme.Title {
		t.Errorf("%s is back and not taken up: %s, %s, %s at %v", wanted.Programme.Title, j.Programme.Title, j.Status, j.Reason, j.Programme.Start)
	}
	if s.knownChannelLengths(c.ID).out(found) {
		t.Error("a film that has a copy again stays away")
	}
	// The provider answers for nothing any more.
	for i := range films {
		missing.Store(core.MovieKey(int64(i+1)), true)
	}
	watch(60 * time.Hour)
	left := 0
	for _, item := range c.Items {
		if !s.knownChannelLengths(c.ID).out(item.Key) {
			left++
		}
	}
	if left < films/2 {
		t.Errorf("only %d films are left", left)
	}
}

// For titles that are left out Ether searches once a day each, one in a round, and
// only while somebody watches.
func TestSearchesForTitlesThatAreLeftOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const films, away = 12, 3
		searched := map[core.RatingKey]int{}
		var stored noAnswers
		s := testService(t, Options{Availability: stored, CheckAvailability: func(_ context.Context, key core.RatingKey) (bool, bool) {
			searched[key]++
			return true, false
		}})
		c := filmChannel("films", films, 50*time.Minute)
		if _, err := s.SaveChannel(t.Context(), c); err != nil {
			t.Fatal(err)
		}
		out := map[core.RatingKey]time.Duration{}
		for i := range away {
			out[c.Items[i].Key] = 0
		}
		if _, err := s.setLengths(t.Context(), c.ID, time.Now(), out); err != nil {
			t.Fatal(err)
		}
		if err := s.RefreshGuide(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := s.buildVirtualGuide(t.Context(), false); err != nil {
			t.Fatal(err)
		}
		look := func(rounds int) (total int) {
			for range rounds {
				before := len(searched)
				if err := s.leaveOut(t.Context(), c, nil); err != nil {
					t.Fatal(err)
				}
				if len(searched) > before+1 {
					t.Fatal("more than one search in a round")
				}
				time.Sleep(time.Minute)
			}
			for _, n := range searched {
				total += n
			}
			return total
		}
		if n := look(60); n != 0 {
			t.Fatalf("%d searches while nobody watches", n)
		}
		s.mu.Lock()
		s.sessions["viewer"] = &session{info: SessionInfo{Channel: c}}
		s.mu.Unlock()
		if n := look(48 * 60); n != 2*away {
			t.Fatalf("%d searches for %d films in two days", n, away)
		}
		s.mu.Lock()
		delete(s.sessions, "viewer")
		s.mu.Unlock()
	})
}

// On a channel of films that nobody has looked for yet a stand-in is searched for,
// one in a round and two for a place at most, and only while somebody watches.
func TestStandInIsSearchedFor(t *testing.T) {
	for name, tc := range map[string]struct {
		watched    bool
		copies     int // the first so many searches find none
		searches   int
		standsThen bool
	}{
		"nobody watches":          {searches: 0},
		"the first has a copy":    {watched: true, searches: 1, standsThen: true},
		"the second has a copy":   {watched: true, copies: 1, searches: 2, standsThen: true},
		"none of them has a copy": {watched: true, copies: 100, searches: 2},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				searched := map[core.RatingKey]int{}
				s := testService(t, Options{Availability: noAnswers{}, CheckAvailability: func(_ context.Context, key core.RatingKey) (bool, bool) {
					searched[key]++
					return true, len(searched) > tc.copies
				}})
				c := filmChannel("films", 40, 50*time.Minute)
				if _, err := s.SaveChannel(t.Context(), c); err != nil {
					t.Fatal(err)
				}
				if err := s.RefreshGuide(t.Context()); err != nil {
					t.Fatal(err)
				}
				if err := s.buildVirtualGuide(t.Context(), false); err != nil {
					t.Fatal(err)
				}
				s.mu.Lock()
				if tc.watched {
					s.sessions["viewer"] = &session{info: SessionInfo{Channel: c}}
				}
				s.mu.Unlock()
				now := time.Now()
				missing := s.readinessSchedule(c, now, now.Add(3*time.Hour))[2]
				for range 20 {
					s.mu.Lock()
					if s.readyTitles == nil {
						s.readyTitles = map[core.RatingKey]bool{}
					}
					s.readyTitles[missing.Item.Key] = false
					s.mu.Unlock()
					before := len(searched)
					if err := s.withoutCopies(t.Context(), c, s.readinessSchedule(c, now, now.Add(3*time.Hour))); err != nil {
						t.Fatal(err)
					}
					if len(searched) > before+1 {
						t.Fatal("more than one search in a round")
					}
				}
				got := s.readinessSchedule(c, missing.Start, missing.Start.Add(time.Second))[0]
				if got.standIn != tc.standsThen || !got.End.Equal(missing.End) {
					t.Errorf("%s until %v is there, stand-in %t", got.Item.Title, got.End, got.standIn)
				}
				if delete(searched, missing.Item.Key); len(searched) != tc.searches {
					t.Errorf("%d searches, want %d", len(searched), tc.searches)
				}
				s.mu.Lock()
				delete(s.sessions, "viewer")
				s.mu.Unlock()
			})
		})
	}
}

type noAnswers struct{}

func (noAnswers) Available(context.Context, core.RatingKey) (known, ready bool) { return false, false }

type knownCopies struct{ sync.Map }

func (k *knownCopies) Available(_ context.Context, key core.RatingKey) (known, ready bool) {
	_, gone := k.Load(key)
	return true, !gone
}

// The guide shows a title in its whole place on the half hour, as
// any guide does, and a recording still ends with the title. A single commercial that just fills
// what the length left plays, and the bumpers give way to it.
func TestGuideShowsWholePlaces(t *testing.T) {
	anchor := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	give := func(c Channel, real time.Duration) Channel {
		rows := map[core.RatingKey][]titleLength{}
		for key, item := range c.titles() {
			fill, _ := c.titleFill(item, real)
			rows[key] = []titleLength{{anchor.UnixMilli(), real.Milliseconds(), fill.Milliseconds()}}
		}
		c.lengths = newTitleLengths(rows, nil, "")
		return c
	}
	from, until := anchor.Add(24*time.Hour), anchor.Add(48*time.Hour)
	c := filmChannel("grid", 9, 30*time.Minute)
	c.Epoch, c.Align, c.Fit = anchor, "half", "pad"
	c = give(c, 22*time.Minute)
	for _, p := range guideSchedule(c, from, until) {
		if p.Item.Key == 0 || p.End.Sub(p.Start) != 30*time.Minute || p.titleEnd.Sub(p.Start) != 22*time.Minute {
			t.Fatalf("on the half hour: %s at %v until %v, the title until %v", p.Item.Title, p.Start, p.End, p.titleEnd)
		}
	}

	c = filmChannel("one commercial", 9, 150*time.Second)
	c.Epoch, c.clipDuration = anchor, testGraphics{}.Duration
	c.Look = &ChannelLook{LookID: "look", Breaks: "between", BreakContent: "reel", ReelID: "ads", BreakSeconds: 30, Placement: "gap"}
	c.reel = &ReelSnapshot{ID: "ads", Anchor: anchor, Order: "sequence", Clips: []ReelClip{{ID: "ad", Name: "Ad", Duration: 30 * time.Second}}}
	c = give(c, 2*time.Minute)
	ads := time.Duration(0)
	for _, p := range Schedule(c, from, until) {
		if p.Item.ReelClipID != "" {
			ads += p.End.Sub(p.Start)
		}
	}
	if ads < 4*time.Hour {
		t.Errorf("%v of commercials in a day", ads)
	}
	for _, p := range guideSchedule(c, from.Add(time.Hour), until)[1:] {
		if p.Item.Key == 0 || p.End.Sub(p.Start) != 150*time.Second {
			t.Fatalf("with a commercial: %s from %v until %v", p.Item.Title, p.Start, p.End)
		}
	}
}

// A missing title that comes round again and again may give way each time, as long
// as others are shown in between.
func TestMissingTitleGivesWayEachTimeItComesRound(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 12, 24, 19, 0, 0, 0, time.UTC)}
	s := testService(t, Options{Now: clock.Now})
	c := filmChannel("short", 3, 2*time.Minute)
	p := &scheduleBroadcastPlanner{s: s, channel: c, user: core.User{ID: 1}}
	airing := func(film int) Programme { return Programme{Start: clock.Now(), Item: c.Items[film]} }
	for range 10 { // an hour
		if !p.maySkip(airing(1), true) {
			t.Fatalf("the missing one doesn't give way at %v", clock.Now())
		}
		clock.Set(clock.Now().Add(4 * time.Minute))
		p.fileOpened(airing(2), time.Time{})()
		clock.Set(clock.Now().Add(2 * time.Minute))
	}
}

// A channel with times of the owner keeps its listed plan: nothing stores another
// length for it, also when a file that ends early is on.
func TestChannelWithFixedTimesKeepsItsPlan(t *testing.T) {
	now := time.Date(2026, 12, 24, 17, 10, 0, 0, time.UTC)
	db := store.OpenTest(t)
	s := testService(t, Options{DB: db, Now: func() time.Time { return now }, FileLengths: func(_ context.Context, keys []core.RatingKey, _ time.Time) (map[core.RatingKey][]time.Duration, []core.RatingKey, error) {
		out := map[core.RatingKey][]time.Duration{}
		for _, key := range keys {
			out[key] = []time.Duration{113 * time.Minute}
		}
		return out, nil, nil
	}})
	c := filmChannel("evening", 19, 2*time.Hour)
	c.Blocks = []Block{{ID: "eve", Start: 20 * 60, End: 23 * 60, Items: c.Items[4:7]}}
	if _, err := s.SaveChannel(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	before := storedPlan(t, db, c, now, now.Add(48*time.Hour))
	if err := s.collectLengths(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := s.moveAfter(t.Context(), c, before[0], 113*time.Minute, false); err != nil {
		t.Fatal(err)
	}
	if n := lengthRows(t, s, c.ID); n != 0 {
		t.Errorf("%d lengths are stored for it", n)
	}
	if after := storedPlan(t, db, c, now, now.Add(48*time.Hour)); !slices.Equal(airingsOf(after), airingsOf(before)) {
		t.Error("its plan has changed")
	}
	// Lengths from before the owner chose times don't count any more.
	c.lengths = newTitleLengths(map[core.RatingKey][]titleLength{c.Items[4].Key: {{now.Add(-24 * time.Hour).UnixMilli(), (time.Hour).Milliseconds(), 0}}}, nil, "")
	if after := Schedule(c, now, now.Add(48*time.Hour)); !slices.Equal(airingsOf(after), airingsOf(before)) {
		t.Error("lengths from before count")
	}
}
