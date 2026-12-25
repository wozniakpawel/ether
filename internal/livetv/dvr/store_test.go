package dvr

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type fakeGuide map[int64][]Programme

func (g fakeGuide) DVRGuide(_ context.Context, userID int64, from, until time.Time) ([]Programme, error) {
	if ps, ok := g[userID]; ok {
		return ps, nil
	}
	return nil, errors.New("no guide")
}

func TestStoreRulesAndPlanner(t *testing.T) {
	ctx := context.Background()
	st := NewStore(store.OpenTest(t), func() time.Time { return t0 })
	rule := Rule{UserID: 7, Title: "The Show", SlotMinute: -1, Enabled: true, PostPad: 5 * time.Minute}
	if err := st.SaveRule(ctx, &rule); err != nil {
		t.Fatal(err)
	}
	if rule.ID == "" || rule.Keep.Mode != KeepUntilSpace || !rule.Created.Equal(t0) {
		t.Fatalf("saved = %+v", rule)
	}
	rule.Priority = 3
	if err := st.SaveRule(ctx, &rule); err != nil {
		t.Fatal(err)
	}
	other := rule
	other.UserID = 8
	if err := st.SaveRule(ctx, &other); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("another user's rule saved: %v", err)
	}
	rules, err := st.Rules(ctx, 7)
	if err != nil || len(rules) != 1 || rules[0].Priority != 3 {
		t.Fatalf("rules = %+v, %v", rules, err)
	}

	ep1 := episode(airing("a", "The Show", 2*time.Hour, time.Hour), 1, 1)
	ep2 := episode(airing("a", "The Show", 26*time.Hour, time.Hour), 1, 2)
	planner := &Planner{Store: st, Guide: fakeGuide{7: {ep1, ep2}}, Location: time.UTC, Now: func() time.Time { return t0 }}
	plan, err := planner.Run(ctx)
	if err != nil || len(plan.Insert) != 2 {
		t.Fatalf("first plan = %+v, %v", plan, err)
	}
	// A second run changes nothing.
	if plan, err = planner.Run(ctx); err != nil || !plan.Empty() {
		t.Fatalf("second plan = %+v, %v", plan, err)
	}
	jobs, err := st.Jobs(ctx, JobQuery{UserID: 7, Statuses: []JobStatus{JobScheduled}})
	if err != nil || len(jobs) != 2 || jobs[0].PostPad != 5*time.Minute || jobs[0].Priority != 3 {
		t.Fatalf("jobs = %+v, %v", jobs, err)
	}

	// Cancelling a rule airing skips it for good.
	if j, err := st.CancelJob(ctx, jobs[0].ID); err != nil || j.Status != JobSkipped {
		t.Fatalf("cancel = %+v, %v", j, err)
	}
	if plan, err = planner.Run(ctx); err != nil || !plan.Empty() {
		t.Fatalf("cancelled airing rescheduled: %+v, %v", plan, err)
	}

	// A recording job is not cancelled here, and the planner leaves it.
	running := jobs[1]
	running.Status = JobRecording
	if err := st.UpdateJob(ctx, &running); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CancelJob(ctx, running.ID); !errors.Is(err, ErrRunning) {
		t.Fatalf("cancel running = %v", err)
	}

	// Deleting the rule removes its pending and skipped jobs only.
	if err := st.DeleteRule(ctx, rule.ID); err != nil {
		t.Fatal(err)
	}
	left, err := st.Jobs(ctx, JobQuery{UserID: 7})
	if err != nil || len(left) != 1 || left[0].ID != running.ID {
		t.Fatalf("after delete = %+v, %v", left, err)
	}
	if owner, err := st.RemovedOwner(ctx, "rule", rule.ID); err != nil || owner != rule.UserID {
		t.Fatalf("removed rule owner = %d, %v", owner, err)
	}
	if owner, err := st.RemovedOwner(ctx, "job", jobs[0].ID); err != nil || owner != jobs[0].UserID {
		t.Fatalf("removed job owner = %d, %v", owner, err)
	}
	if _, err := st.RemovedOwner(ctx, "job", running.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("active job was marked removed: %v", err)
	}
}

func TestStoreScheduleOnceAndGuideErrors(t *testing.T) {
	ctx := context.Background()
	st := NewStore(store.OpenTest(t), func() time.Time { return t0 })
	p := airing("a", "Match", 3*time.Hour, 2*time.Hour)
	j, err := st.ScheduleOnce(ctx, 9, p, time.Minute, time.Minute, 10)
	if err != nil || j.ID == "" || j.RuleID != "" || j.Status != JobScheduled {
		t.Fatalf("once = %+v, %v", j, err)
	}
	again, err := st.ScheduleOnce(ctx, 9, p, 0, 0, 0)
	if err != nil || again.ID != j.ID {
		t.Fatalf("second schedule made a new job: %+v, %v", again, err)
	}
	if _, err := st.ScheduleOnce(ctx, 9, airing("a", "Old", -3*time.Hour, time.Hour), 0, 0, 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("ended programme err = %v, want ErrInvalid", err)
	}
	// The user's guide is unavailable: nothing changes and the error is
	// reported.
	planner := &Planner{Store: st, Guide: fakeGuide{}, Location: time.UTC, Now: func() time.Time { return t0 }}
	if plan, err := planner.Run(ctx); err == nil || !plan.Empty() {
		t.Fatalf("plan = %+v, %v", plan, err)
	}
	if c, err := st.CancelJob(ctx, j.ID); err != nil || c.Status != JobCancelled {
		t.Fatalf("cancel = %+v, %v", c, err)
	}
	if _, err := st.Job(ctx, "missing"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("missing job: %v", err)
	}
}

func TestStorePlannerSerializesWithScheduleOnce(t *testing.T) {
	ctx := context.Background()
	st := NewStore(store.OpenTest(t), func() time.Time { return t0 })
	ep := episode(airing("a", "The Show", 2*time.Hour, time.Hour), 1, 1)
	rule := Rule{UserID: 7, Title: "The Show", SlotMinute: -1, Enabled: true}
	if err := st.SaveRule(ctx, &rule); err != nil {
		t.Fatal(err)
	}
	// The guide was read before ScheduleOnce inserted a one-off for the same
	// airing. Reconciliation must see the committed one-off.
	guide := []Programme{ep}
	once, created, err := st.ScheduleOnceResult(ctx, 7, ep, 0, 0, 100)
	if err != nil || !created {
		t.Fatalf("ScheduleOnceResult = %+v, %v, %v", once, created, err)
	}
	planner := Planner{Store: st, Location: time.UTC}
	if _, err := planner.reconcile(ctx, t0, JobQuery{UserID: 7}, guide, nil); err != nil {
		t.Fatalf("reconcile = %v", err)
	}
	jobs, err := st.Jobs(ctx, JobQuery{UserID: 7, Statuses: []JobStatus{JobScheduled, JobConflict, JobRecording}})
	if err != nil || len(jobs) != 1 || jobs[0].ID != once.ID {
		t.Fatalf("duplicate active jobs created: %+v, %v", jobs, err)
	}
}

func TestStoreSetOneOffPaddingPreservesDriftAndChecksRunning(t *testing.T) {
	ctx := context.Background()
	st := NewStore(store.OpenTest(t), func() time.Time { return t0 })
	p := airing("a", "Match", 3*time.Hour, time.Hour)
	job, err := st.ScheduleOnce(ctx, 9, p, time.Minute, time.Minute, 100)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate concurrent planner drift moving the start time by 10m and flipping to conflict.
	drifted := job
	drifted.Programme.Start = p.Start.Add(10 * time.Minute)
	drifted.Programme.End = p.End.Add(10 * time.Minute)
	drifted.Status = JobConflict
	if err := st.UpdateJob(ctx, &drifted); err != nil {
		t.Fatal(err)
	}
	// Caller holds stale job snapshot with new padding.
	edit := job
	edit.PrePad, edit.PostPad = 5*time.Minute, 10*time.Minute
	if err := st.SetOneOffPadding(ctx, edit); err != nil {
		t.Fatalf("SetOneOffPadding = %v", err)
	}
	got, err := st.Job(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.PrePad != 5*time.Minute || got.PostPad != 10*time.Minute || !got.Programme.Start.Equal(drifted.Programme.Start) || got.Status != JobConflict {
		t.Fatalf("drift lost or padding not updated: %+v", got)
	}
	// Once leased, SetOneOffPadding must return ErrRunning (not ErrNotFound).
	if ok, err := st.AcquireLease(ctx, job.ID, "node-a", t0.Add(time.Minute)); err != nil || !ok {
		t.Fatalf("AcquireLease = %v, %v", ok, err)
	}
	if err := st.SetOneOffPadding(ctx, edit); !errors.Is(err, ErrRunning) {
		t.Fatalf("leased SetOneOffPadding = %v, want ErrRunning", err)
	}
}

func TestStoreRecordingsAndLeases(t *testing.T) {
	ctx := context.Background()
	clock := t0
	st := NewStore(store.OpenTest(t), func() time.Time { return clock })
	rec := Recording{UserID: 3, JobID: "j", MatchKey: "ep:x:1:1", Path: "/r/x.ts", Status: JobRecording}
	if err := st.SaveRecording(ctx, &rec); err != nil {
		t.Fatal(err)
	}
	if has, err := st.HasRecording(ctx, 3, "ep:x:1:1"); err != nil || has {
		t.Fatalf("an unfinished recording counted as recorded: %v %v", has, err)
	}
	rec.Status, rec.SizeBytes = JobCompleted, 42
	if err := st.SaveRecording(ctx, &rec); err != nil {
		t.Fatal(err)
	}
	if has, err := st.HasRecording(ctx, 3, "ep:x:1:1"); err != nil || !has {
		t.Fatalf("recorded keys = %v %v", has, err)
	}
	if got, err := st.Recording(ctx, rec.ID); err != nil || got.SizeBytes != 42 {
		t.Fatalf("recording = %+v %v", got, err)
	}

	if ok, err := st.AcquireLease(ctx, "job", "a", clock.Add(time.Minute)); err != nil || !ok {
		t.Fatalf("first lease: %v %v", ok, err)
	}
	if ok, _ := st.AcquireLease(ctx, "job", "b", clock.Add(time.Minute)); ok {
		t.Fatal("a held lease was taken")
	}
	if ok, _ := st.AcquireLease(ctx, "job", "a", clock.Add(2*time.Minute)); !ok {
		t.Fatal("the holder could not renew")
	}
	if _, err := st.db.ExecContext(ctx, `UPDATE livetv_dvr_leases SET until_ms=0 WHERE job_id='job'`); err != nil {
		t.Fatal(err)
	}
	if ok, _ := st.AcquireLease(ctx, "job", "b", clock.Add(time.Minute)); !ok {
		t.Fatal("an expired lease was not taken over")
	}
	if err := st.DeleteRecording(ctx, rec.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteRecording(ctx, rec.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("second delete: %v", err)
	}
}

// Recordings come a page at a time, newest first, with ties on the creation
// time broken by id, and the totals are summed without loading the rows.
func TestRecordingsPageAndTotals(t *testing.T) {
	ctx := context.Background()
	st := NewStore(store.OpenTest(t), func() time.Time { return t0 })
	created := []time.Duration{5 * time.Hour, 4 * time.Hour, 4 * time.Hour, 2 * time.Hour, time.Hour}
	for i, age := range created {
		user := int64(1)
		if i == 0 {
			user = 2
		}
		r := Recording{UserID: user, JobID: "j", MatchKey: "k", Path: "/r", Status: JobCompleted, SizeBytes: int64(10 * (i + 1)), Created: t0.Add(-age)}
		if err := st.SaveRecording(ctx, &r); err != nil {
			t.Fatal(err)
		}
	}
	var got []Recording
	cursor, pages := "", 0
	for {
		page, err := st.RecordingsPage(ctx, 0, 2, cursor)
		if err != nil {
			t.Fatal(err)
		}
		pages++
		if len(page.Items) > 2 {
			t.Fatalf("page of %d", len(page.Items))
		}
		got = append(got, page.Items...)
		if page.Next == "" {
			break
		}
		cursor = page.Next
	}
	if pages != 3 || len(got) != len(created) {
		t.Fatalf("%d pages, %d recordings", pages, len(got))
	}
	seen := map[string]bool{}
	for i, r := range got {
		if seen[r.ID] {
			t.Fatalf("recording %s listed twice", r.ID)
		}
		seen[r.ID] = true
		if i > 0 && (r.Created.After(got[i-1].Created) || r.Created.Equal(got[i-1].Created) && r.ID > got[i-1].ID) {
			t.Fatalf("out of order at %d: %+v after %+v", i, r, got[i-1])
		}
	}
	mine, err := st.RecordingsPage(ctx, 1, 0, "")
	if err != nil || len(mine.Items) != 4 || mine.Next != "" {
		t.Fatalf("user page = %+v, %v", mine, err)
	}
	if _, err := st.RecordingsPage(ctx, 0, 2, "nonsense"); err == nil {
		t.Fatal("bad cursor accepted")
	}
	all, err := st.Totals(ctx, 0)
	if err != nil || all != (RecordingTotals{Count: 5, Bytes: 150}) {
		t.Fatalf("totals = %+v, %v", all, err)
	}
	one, err := st.Totals(ctx, 1)
	if err != nil || one != (RecordingTotals{Count: 4, Bytes: 140}) {
		t.Fatalf("user totals = %+v, %v", one, err)
	}
}

type movingGuide struct{ programmes []Programme }

func (g movingGuide) DVRGuide(context.Context, int64, time.Time, time.Time) ([]Programme, error) {
	return g.programmes, nil
}
func (movingGuide) PlanMoves(string) bool             { return true }
func (movingGuide) MovedProgrammeID(id string) string { return id }

// A one-off whose title left an own channel comes back with it, but not when the
// viewer asked for the same title since, whatever became of that.
func TestOneOffReturnsUnlessWishedForAgain(t *testing.T) {
	for _, second := range []JobStatus{"", JobScheduled, JobCompleted, JobCancelled} {
		t.Run("then "+string(second), func(t *testing.T) {
			now := t0
			s := NewStore(store.OpenTest(t), func() time.Time { return now })
			film, other := airing("a", "Film", 5*time.Hour, 2*time.Hour), airing("a", "Other", 5*time.Hour, 2*time.Hour)
			first, err := s.ScheduleOnce(t.Context(), 1, film, 0, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			run := func(guide ...Programme) {
				t.Helper()
				if err := (&Planner{Store: s, Guide: movingGuide{guide}, Location: time.UTC, Now: func() time.Time { return now }}).RunViewer(t.Context(), 1); err != nil {
					t.Fatal(err)
				}
			}
			status := func(id string) JobStatus {
				t.Helper()
				job, err := s.Job(t.Context(), id)
				if err != nil {
					t.Fatal(err)
				}
				return job.Status
			}
			run(other)
			if got := status(first.ID); got != JobSkipped {
				t.Fatalf("its place has another film, and it is %s", got)
			}
			now = now.Add(20 * time.Hour)
			if second != "" {
				again, err := s.ScheduleOnce(t.Context(), 1, airing("a", "Film", 40*time.Hour, 2*time.Hour), 0, 0, 0)
				if err != nil {
					t.Fatal(err)
				}
				again.Status = second
				if err := s.UpdateJob(t.Context(), &again); err != nil {
					t.Fatal(err)
				}
			}
			now = now.Add(5 * 24 * time.Hour)
			back := airing("a", "Film", 7*24*time.Hour, 2*time.Hour)
			run(back)
			want := JobSkipped
			if second == "" {
				want = JobScheduled
			}
			if got := status(first.ID); got != want {
				t.Errorf("it is %s, want %s", got, want)
			}
		})
	}
}
