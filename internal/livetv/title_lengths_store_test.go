package livetv

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"github.com/braedonsaunders/ether/internal/store"
)

func lengthRows(t *testing.T, s *Service, id string) (n int) {
	t.Helper()
	if err := s.o.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM livetv_title_lengths WHERE channel_id=?`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The owner's files give an existing channel its lengths at its next boundary,
// together, and once. A file that is cut off gives none. Every node lays out the
// same plan, and an app that asks with yesterday's guide gets the programme it
// means.
func TestFilesGiveAChannelItsLengths(t *testing.T) {
	db := store.OpenTest(t)
	now := time.Date(2026, 12, 24, 20, 10, 0, 0, time.UTC)
	clock := &testClock{now: now}
	files := map[core.RatingKey][]time.Duration{}
	var found atomic.Pointer[map[core.RatingKey][]time.Duration]
	found.Store(&map[core.RatingKey][]time.Duration{})
	episode := func(n int) core.RatingKey { return core.EpisodeKey(7, 1, n) }
	node := func() *Service {
		return testService(t, Options{DB: db, Now: clock.Now, FileLengths: func(context.Context, []core.RatingKey, time.Time) (map[core.RatingKey][]time.Duration, []core.RatingKey, error) {
			return *found.Load(), nil, nil
		}})
	}
	s := node()
	c := Channel{ID: "series", Name: "Series", Number: "1", Kind: "virtual", Enabled: true}
	for n := range 6 {
		c.Items = append(c.Items, Item{Key: episode(n + 1), Title: fmt.Sprint(n + 1), DurationMS: (30 * time.Minute).Milliseconds()})
	}
	if _, err := s.SaveChannel(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	from, until := now.Add(-23*time.Hour), now.Add(7*24*time.Hour)
	guide := func(s *Service) []Programme {
		t.Helper()
		if err := s.RefreshGuide(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := s.buildVirtualGuide(t.Context(), false); err != nil {
			t.Fatal(err)
		}
		ps := s.virtualProgrammes(c, from, until, "guide")
		noHoles(t, ps, from, until)
		return ps
	}
	collect := func() {
		t.Helper()
		copied := maps.Clone(files)
		found.Store(&copied)
		if err := s.collectLengths(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	// begun checks that nothing moved that had begun by then.
	begun := func(before, after []Programme) {
		t.Helper()
		for i, p := range before {
			if p.Start.After(now) {
				return
			}
			if after[i].ID != p.ID || after[i].Item.Key != p.Item.Key || !after[i].End.Equal(p.End) {
				t.Fatalf("%s until %v is now %s until %v", p.ID, p.End, after[i].ID, after[i].End)
			}
		}
	}
	first := guide(s)
	for n := range 5 {
		files[episode(n+1)] = []time.Duration{time.Duration(22+n) * time.Minute}
	}
	files[episode(6)] = []time.Duration{12 * time.Minute} // cut off
	collect()
	second := guide(s)
	begun(first, second)
	for _, p := range second {
		want := 30 * time.Minute
		if n := p.Item.Key.Episode(); n < 6 && p.Start.After(now) {
			want = time.Duration(21+n) * time.Minute
		}
		if p.End.Sub(p.Start) != want {
			t.Fatalf("episode %d runs %v at %v, want %v", p.Item.Key.Episode(), p.End.Sub(p.Start), p.Start, want)
		}
	}
	if got, want := airingsOf(guide(node())), airingsOf(second); !slices.Equal(got, want) {
		t.Fatal("another node lays out another plan")
	}
	rows := lengthRows(t, s, c.ID)
	collect()
	if n := lengthRows(t, s, c.ID); n != rows {
		t.Fatalf("%d rows after the same files, were %d", n, rows)
	}

	// The guide of an hour ago has other start times.
	i := slices.IndexFunc(first, func(p Programme) bool {
		return p.Start.After(now.Add(3*time.Hour)) && !slices.ContainsFunc(second, func(q Programme) bool { return q.ID == p.ID })
	})
	moved := s.MovedProgrammeID(first[i].ID)
	at := slices.IndexFunc(second, func(p Programme) bool { return p.ID == moved })
	if at < 0 || second[at].Item.Key != first[i].Item.Key {
		t.Fatalf("%s of the old guide is %q now", first[i].ID, moved)
	}
	// Asked for when it has aired, it is that airing and not the next.
	clock.Set(first[i].End.Add(2 * time.Hour))
	past := s.MovedProgrammeID(first[i].ID)
	at = slices.IndexFunc(second, func(p Programme) bool { return p.ID == past })
	if at < 0 || second[at].Item.Key != first[i].Item.Key || !second[at].Start.Before(clock.Now()) {
		t.Fatalf("%s of the old guide is %q after it aired", first[i].ID, past)
	}
	clock.Set(now)
	if id := s.MovedProgrammeID(second[at].ID); id != second[at].ID {
		t.Fatalf("a programme of the guide is called %q", id)
	}

	// What is learned later waits for a night that no app has yet.
	files[episode(6)] = []time.Duration{12 * time.Minute, 12 * time.Minute}
	files[episode(2)] = []time.Duration{26 * time.Minute}
	collect()
	third := guide(s)
	begun(second, third)
	for i, p := range second {
		if p.Start.Before(now.Add(lengthsAhead)) && third[i].ID != p.ID {
			t.Fatalf("%v moved, %v from now", p.Start, p.Start.Sub(now))
		}
	}
	last := third[len(third)-1]
	for _, p := range third[len(third)-20:] {
		if n := p.Item.Key.Episode(); n == 6 && p.End.Sub(p.Start) != 12*time.Minute || n == 2 && p.End.Sub(p.Start) != 26*time.Minute {
			t.Fatalf("episode %d still runs %v at the end of the guide", n, last.End.Sub(last.Start))
		}
	}

	// After years of changes only what the guide still needs is stored.
	for day := range 25 {
		now = now.Add(24 * time.Hour)
		clock.Set(now)
		before := s.virtualProgrammes(c, now.Add(-time.Hour), now, "guide")
		if _, err := s.setLengths(t.Context(), c.ID, now, map[core.RatingKey]time.Duration{episode(day%6 + 1): time.Duration(20+day%9) * time.Minute}); err != nil {
			t.Fatal(err)
		}
		from, until = now.Add(-23*time.Hour), now.Add(7*24*time.Hour)
		after := guide(s)
		if len(before) > 0 && !slices.ContainsFunc(after, func(p Programme) bool { return p.ID == before[0].ID && p.Item.Key == before[0].Item.Key }) {
			t.Fatalf("day %d: %s is gone", day, before[0].ID)
		}
	}
	if n := lengthRows(t, s, c.ID); n > 40 {
		t.Fatalf("%d rows are stored for 6 titles", n)
	}
	if err := s.DeleteChannel(t.Context(), c.ID); err != nil {
		t.Fatal(err)
	}
	if n := lengthRows(t, s, c.ID); n != 0 {
		t.Fatalf("%d rows are left of a deleted channel", n)
	}
}

// A personal channel plans with the real lengths, too, and moves up when a title
// turns out to be shorter or longer.
func TestPersonalChannelHasRealLengths(t *testing.T) {
	now := time.Date(2026, 12, 24, 20, 0, 0, 0, time.UTC)
	s := testService(t, Options{Picker: personalTestPicker{}, Now: func() time.Time { return now }, FileLengths: func(_ context.Context, keys []core.RatingKey, _ time.Time) (map[core.RatingKey][]time.Duration, []core.RatingKey, error) {
		return map[core.RatingKey][]time.Duration{keys[0]: {57 * time.Minute}}, nil, nil
	}})
	c := testChannel()
	c.Items, c.Personal = nil, &PersonalRecipe{Ingredients: []PersonalIngredient{{Kind: "picked", Share: 100, Enabled: true}}}
	if _, err := s.SaveChannel(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	alice := &core.User{ID: 1, Title: "Alice"}
	if err := s.buildPersonal(t.Context(), c, alice); err != nil {
		t.Fatal(err)
	}
	c = s.personalChannel(t.Context(), c, alice)
	plan := func() []Programme {
		t.Helper()
		ps, err := s.personalProgrammes(t.Context(), c, alice, now, now.Add(20*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		noHoles(t, ps, now, now.Add(20*time.Hour))
		return ps
	}
	first := plan()
	if got := first[3].End.Sub(first[3].Start); got != 57*time.Minute {
		t.Fatalf("a film of 57 minutes has %v", got)
	}
	for _, real := range []time.Duration{61 * time.Minute, 40 * time.Minute} {
		if err := s.moveAfter(t.Context(), c, first[1], real, false); err != nil {
			t.Fatal(err)
		}
		moved := plan()
		if moved[0].ID != first[0].ID || moved[1].ID != first[1].ID || moved[1].End.Sub(moved[1].Start) != real || !moved[2].Start.Equal(moved[1].End) {
			t.Fatalf("after %v: %v", real, airingsOf(moved[:3]))
		}
		if got := moved[2].End.Sub(moved[2].Start); got != 57*time.Minute || moved[2].ID != fmt.Sprintf("%s-%d", c.ID, moved[2].Start.UnixMilli()) {
			t.Fatalf("the next one runs %v as %s", got, moved[2].ID)
		}
	}
}

// A planned recording follows its episode when the plan moves, and is planned
// once. One that is running ends at the episode's real end and the margin.
func TestRecordingFollowsItsEpisode(t *testing.T) {
	now := time.Date(2026, 12, 24, 20, 10, 0, 0, time.UTC)
	owner, dir := core.User{ID: 1, IsOwner: true}, t.TempDir()
	s := testService(t, Options{Now: func() time.Time { return now }, DVR: func() DVRSettings { return DVRSettings{Dir: dir} }, InputUser: func(context.Context) (*core.User, error) { return &owner, nil }})
	c := Channel{ID: "series", Name: "Series", Number: "1", Kind: "virtual", Enabled: true}
	lengths := map[core.RatingKey]time.Duration{}
	for n := range 12 {
		key := core.EpisodeKey(7, 1, n+1)
		c.Items = append(c.Items, Item{Key: key, Title: "Hazzard", ShowTitle: "Hazzard", Season: 1, Episode: n + 1, MediaType: "episode", DurationMS: (60 * time.Minute).Milliseconds()})
		lengths[key] = 48 * time.Minute
	}
	if _, err := s.SaveChannel(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	guide := func() []Programme {
		t.Helper()
		if err := s.RefreshGuide(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := s.buildVirtualGuide(t.Context(), false); err != nil {
			t.Fatal(err)
		}
		return s.virtualProgrammes(c, now, now.Add(12*time.Hour), "guide")
	}
	before := guide()
	margin := 2 * time.Minute
	running, err := s.recorder.store.ScheduleOnce(t.Context(), owner.ID, dvrProgramme(before[0], c.Name), 0, margin, 1)
	if err != nil {
		t.Fatal(err)
	}
	planned, err := s.recorder.store.ScheduleOnce(t.Context(), owner.ID, dvrProgramme(before[5], c.Name), 0, margin, 1)
	if err != nil {
		t.Fatal(err)
	}
	// Days ahead the plan moves by more than an episode's length.
	far := s.virtualProgrammes(c, now.Add(4*24*time.Hour), now.Add(4*24*time.Hour+time.Second), "guide")[0]
	later, err := s.recorder.store.ScheduleOnce(t.Context(), owner.ID, dvrProgramme(far, c.Name), 0, margin, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.setLengths(t.Context(), c.ID, before[0].Start, lengths); err != nil {
		t.Fatal(err)
	}
	after := guide()
	_, end := running.Window()
	r := &dvrRecorder{d: s.recorder, job: running, end: end}
	if !r.programmeEnd().Equal(running.Programme.End) {
		t.Fatal("the programme ends elsewhere before anybody asked")
	}
	if got, want := r.windowEnd(), after[0].End.Add(margin); !got.Equal(want) || !want.Before(end) {
		t.Fatalf("the running recording ends at %v, want %v", got, want)
	}
	if got := r.programmeEnd(); !got.Equal(after[0].End) {
		t.Fatalf("a recording is whole at %v, the programme ends at %v", got, after[0].End)
	}
	if err := s.recorder.planner.RunViewer(t.Context(), owner.ID); err != nil {
		t.Fatal(err)
	}
	jobs, err := s.recorder.store.Jobs(t.Context(), dvr.JobQuery{UserID: owner.ID, From: now.Add(-time.Hour), Until: now.Add(7 * 24 * time.Hour)})
	if err != nil || len(jobs) != 3 {
		t.Fatalf("%d recordings are planned, want 3 (%v)", len(jobs), err)
	}
	for _, job := range jobs {
		if job.ID == planned.ID && (!job.Programme.Start.Equal(after[5].Start) || !job.Programme.End.Equal(after[5].End) || job.Programme.Episode != before[5].Item.Episode) {
			t.Fatalf("the recording of episode %d is at %v, want %v", before[5].Item.Episode, job.Programme.Start, after[5].Start)
		}
		if job.ID == later.ID {
			on := s.virtualProgrammes(c, job.Programme.Start, job.Programme.Start.Add(time.Second), "guide")
			if len(on) != 1 || on[0].ID != job.Programme.ID || on[0].Item.Episode != far.Item.Episode || !on[0].End.Equal(job.Programme.End) {
				t.Fatalf("the recording of episode %d in four days is at %v, where %v", far.Item.Episode, job.Programme.Start, airingsOf(on))
			}
		}
	}
}

// A title that a rule records and the viewer cancelled stays cancelled when the
// plan moves it by hours, and once more.
func TestCancelledRecordingStaysCancelledWhenThePlanMoves(t *testing.T) {
	now := time.Date(2026, 12, 24, 20, 10, 0, 0, time.UTC)
	owner, dir := core.User{ID: 1, IsOwner: true}, t.TempDir()
	s := testService(t, Options{Now: func() time.Time { return now }, DVR: func() DVRSettings { return DVRSettings{Dir: dir} }, InputUser: func(context.Context) (*core.User, error) { return &owner, nil }})
	c := Channel{ID: "films", Name: "Films", Number: "1", Kind: "virtual", Enabled: true}
	key := func(n int) core.RatingKey { return core.MovieKey(int64(n + 1)) }
	for n := range 12 {
		c.Items = append(c.Items, Item{Key: key(n), Title: fmt.Sprint("Film ", n+1), DurationMS: (2 * time.Hour).Milliseconds()})
	}
	if _, err := s.SaveChannel(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	guide := func() []Programme {
		t.Helper()
		if err := s.RefreshGuide(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := s.buildVirtualGuide(t.Context(), false); err != nil {
			t.Fatal(err)
		}
		return s.virtualProgrammes(c, now, now.Add(23*time.Hour), "guide")
	}
	jobs := func() []dvr.Job {
		t.Helper()
		guide()
		if err := s.recorder.planner.RunViewer(t.Context(), owner.ID); err != nil {
			t.Fatal(err)
		}
		out, err := s.recorder.store.Jobs(t.Context(), dvr.JobQuery{UserID: owner.ID, From: now.Add(-time.Hour), Until: now.Add(7 * 24 * time.Hour)})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	first := guide()
	film := first[6].Item
	if err := s.recorder.store.SaveRule(t.Context(), &dvr.Rule{UserID: owner.ID, Kind: dvr.RuleSeries, Title: film.Title, SlotMinute: -1, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	planned := jobs()
	if len(planned) == 0 || planned[0].Status != dvr.JobScheduled {
		t.Fatalf("the rule planned %+v", planned)
	}
	stay := len(planned)
	for i := range planned {
		planned[i].Status = dvr.JobCancelled
		if err := s.recorder.store.UpdateJob(t.Context(), &planned[i]); err != nil {
			t.Fatal(err)
		}
	}
	for _, short := range []time.Duration{80 * time.Minute, 95 * time.Minute} {
		lengths := map[core.RatingKey]time.Duration{}
		for n := range 12 {
			lengths[key(n)] = short
		}
		if _, err := s.setLengths(t.Context(), c.ID, first[1].Start, lengths); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			after := jobs()
			cancelled := 0
			for _, job := range after {
				if job.Status == dvr.JobCancelled {
					cancelled++
					continue
				}
				if job.Status == dvr.JobSkipped {
					continue // longer films air less often
				}
				on := s.virtualProgrammes(c, job.Programme.Start, job.Programme.Start.Add(time.Second), "guide")
				if len(on) != 1 || on[0].ID != job.Programme.ID || on[0].Item.Key != film.Key {
					t.Fatalf("with films of %v a job is %s at %v, where %v", short, job.Status, job.Programme.Start, airingsOf(on))
				}
			}
			// Shorter films air more often, and an airing that is new is planned.
			if cancelled != stay || after[0].Status != dvr.JobCancelled {
				t.Fatalf("with films of %v %d of %d stayed cancelled", short, cancelled, stay)
			}
		}
	}
}

// Files that can't be measured are left alone after three in a row, each for a
// day and then a week, and a look reads only what is new or has changed.
func TestFilesThatCannotBeMeasuredRest(t *testing.T) {
	now := time.Date(2026, 12, 24, 20, 10, 0, 0, time.UTC)
	clock := &testClock{now: now}
	var mu sync.Mutex // the service looks by itself, too
	tried, looked, away := map[core.RatingKey]int{}, []int{}, true
	s := testService(t, Options{Now: clock.Now,
		FileLengths: func(_ context.Context, keys []core.RatingKey, since time.Time) (map[core.RatingKey][]time.Duration, []core.RatingKey, error) {
			mu.Lock()
			defer mu.Unlock()
			if !since.IsZero() {
				looked = append(looked, 0)
				return nil, nil, nil
			}
			looked = append(looked, len(keys))
			return nil, keys, nil
		},
		MeasureFile: func(_ context.Context, key core.RatingKey) ([]time.Duration, error) {
			mu.Lock()
			defer mu.Unlock()
			tried[key]++
			if away {
				return nil, context.DeadlineExceeded
			}
			return []time.Duration{100 * time.Minute}, nil
		}})
	c := Channel{ID: "films", Name: "Films", Number: "1", Kind: "virtual", Enabled: true}
	const films = 30
	for n := range films {
		c.Items = append(c.Items, Item{Key: core.MovieKey(int64(n + 1)), Title: fmt.Sprint(n + 1), DurationMS: (105 * time.Minute).Milliseconds()})
	}
	if _, err := s.SaveChannel(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	collect := func(rounds int, every time.Duration) (asked int) {
		t.Helper()
		before := 0
		mu.Lock()
		for _, n := range tried {
			before += n
		}
		mu.Unlock()
		for range rounds {
			if err := s.collectLengths(t.Context()); err != nil {
				t.Fatal(err)
			}
			now = now.Add(every)
			clock.Set(now)
		}
		mu.Lock()
		defer mu.Unlock()
		for _, n := range tried {
			asked += n
		}
		return asked - before
	}
	if n := collect(5, time.Minute); n > 3 {
		t.Fatalf("%d files tried within minutes, want 3", n)
	}
	mu.Lock()
	whole := 0
	for _, titles := range looked {
		if whole += titles; titles != 0 && titles != films {
			t.Fatalf("the looks read %v titles", looked)
		}
	}
	mu.Unlock()
	if whole != films {
		t.Fatalf("%d titles were read whole, want %d", whole, films)
	}
	now = now.Add(time.Hour)
	clock.Set(now)
	if n := collect(60*24, time.Hour); n > films*11 {
		t.Fatalf("%d tries of %d files in sixty days", n, films)
	}
	for key, n := range tried {
		if n < 5 || n > 11 {
			t.Fatalf("film %d was tried %d times in sixty days", key.TMDB(), n)
		}
	}
	mu.Lock()
	away = false
	mu.Unlock()
	collect(8*24, time.Hour)
	if n := collect(24*30, time.Hour); n != 0 {
		t.Fatalf("%d files measured again", n)
	}
	facts, err := s.titleFacts(t.Context())
	if err != nil || len(facts) != films || facts[core.MovieKey(1)].length != 100*time.Minute {
		t.Fatalf("%d lengths known (%v)", len(facts), err)
	}
}

// A series listed with twice the length of its files gets the real one as soon as
// three files agree on the proportion, also when they are measured one by one. A
// single short file stays in doubt, also when it is opened itself.
func TestSeriesListedWithAWrongLength(t *testing.T) {
	s := testService(t, Options{})
	wanted := map[core.RatingKey]Item{}
	for n := range 5 {
		for _, show := range []int64{1, 2} {
			key := core.EpisodeKey(show, 1, n+1)
			wanted[key] = Item{Key: key, DurationMS: (22 * time.Minute).Milliseconds()}
		}
	}
	learn := func(show int64, episode int, length time.Duration) map[core.RatingKey]titleFact {
		t.Helper()
		known, err := s.titleFacts(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if err := s.keepFileLengths(t.Context(), wanted, known, map[core.RatingKey][]time.Duration{core.EpisodeKey(show, 1, episode): {length}}); err != nil {
			t.Fatal(err)
		}
		if known, err = s.titleFacts(t.Context()); err != nil {
			t.Fatal(err)
		}
		return known
	}
	learn(1, 1, 11*time.Minute)
	if facts := learn(1, 2, 11*time.Minute+20*time.Second); facts[core.EpisodeKey(1, 1, 1)].length != 0 {
		t.Fatal("two files are enough")
	}
	learn(1, 5, 3*time.Minute) // cut off
	learn(2, 1, 11*time.Minute)
	facts := learn(1, 3, 10*time.Minute+50*time.Second)
	for n, want := range []time.Duration{11 * time.Minute, 11*time.Minute + 20*time.Second, 10*time.Minute + 50*time.Second, 0, 0} {
		if got := facts[core.EpisodeKey(1, 1, n+1)].length; got != want {
			t.Errorf("episode %d has %v, want %v", n+1, got, want)
		}
	}
	short := core.EpisodeKey(2, 1, 1)
	if real, err := s.learnLength(t.Context(), wanted[short], 11*time.Minute, "its release"); err != nil || real || facts[short].length != 0 {
		t.Fatalf("one short file is believed (%v)", err)
	}
}
