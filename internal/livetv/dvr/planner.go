package dvr

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// Guide supplies the airings one user may record: the channels they can
// see, from the Live TV guide.
type Guide interface {
	DVRGuide(ctx context.Context, userID int64, from, until time.Time) ([]Programme, error)
}

// MovedGuide is a Guide whose programmes can move further than DriftWindow. It
// tells what ID a programme has now.
type MovedGuide interface {
	PlanMoves(channelID string) bool
	MovedProgrammeID(id string) string
}

// Planner expands every user's rules into jobs. The Live TV service runs it
// after a guide refresh, after a rule changes and on a timer.
type Planner struct {
	Store    *Store
	Guide    Guide
	Location *time.Location
	Now      func() time.Time
}

// lookback keeps recent jobs in an expansion so an episode just recorded,
// failed or skipped is not scheduled again at a nearby airing.
const lookback = 48 * time.Hour

// returning is how long a one-off waits for a programme that left the guide.
const returning = 30 * 24 * time.Hour

// Run expands all rules. A user whose guide cannot be read is left as it
// is; the error is returned after the other users are planned.
func (p *Planner) Run(ctx context.Context) (Plan, error) {
	now := time.Now()
	if p.Now != nil {
		now = p.Now()
	}
	rules, err := p.Store.Rules(ctx, 0)
	if err != nil {
		return Plan{}, err
	}
	byUser := map[int64][]Rule{}
	for _, r := range rules {
		byUser[r.UserID] = append(byUser[r.UserID], r)
	}
	pending, err := p.Store.pendingOneOffUsers(ctx, now)
	if err != nil {
		return Plan{}, err
	}
	for _, u := range pending {
		if _, ok := byUser[u]; !ok {
			byUser[u] = nil
		}
	}
	users := make([]int64, 0, len(byUser))
	for u := range byUser {
		users = append(users, u)
	}
	sort.Slice(users, func(i, j int) bool { return users[i] < users[j] })
	var total Plan
	var firstErr error
	for _, u := range users {
		plan, err := p.runUser(ctx, now, u, byUser[u])

		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("dvr: plan user %d: %w", u, err)
			}
			continue
		}
		total.Insert = append(total.Insert, plan.Insert...)
		total.Update = append(total.Update, plan.Update...)
	}
	return total, firstErr
}

// RunViewer reconciles a single viewer's schedule using the same planning
// and locking rules as the background planner.
func (p *Planner) RunViewer(ctx context.Context, userID int64) error {
	now := time.Now()
	if p.Now != nil {
		now = p.Now()
	}
	rules, err := p.Store.Rules(ctx, userID)
	if err != nil {
		return err
	}
	_, err = p.runUser(ctx, now, userID, rules)
	return err
}

func (p *Planner) runUser(ctx context.Context, now time.Time, userID int64, rules []Rule) (Plan, error) {
	from, until := now.Add(-12*time.Hour), now.Add(Horizon)
	query := JobQuery{UserID: userID, From: now.Add(-lookback), Until: until, Returning: now.Add(-returning)}
	for attempt := 0; attempt < 2; attempt++ {
		var guide []Programme
		var ids []string
		var err error
		if scoped, ok := p.Guide.(interface {
			DVRGuideForChannels(context.Context, int64, time.Time, time.Time, []string) ([]Programme, error)
		}); ok {
			jobs, jobsErr := p.Store.Jobs(ctx, query)
			if jobsErr != nil {
				return Plan{}, jobsErr
			}
			ids = planChannels(rules, jobs)
			if ids == nil || len(ids) > 0 {
				guide, err = scoped.DVRGuideForChannels(ctx, userID, from, until, ids)
				if err != nil {
					return Plan{}, err
				}
			}
		} else {
			guide, err = p.Guide.DVRGuide(ctx, userID, from, until)
			if err != nil {
				return Plan{}, err
			}
		}
		plan, err := p.reconcile(ctx, now, query, guide, ids)
		if !errors.Is(err, errGuideScopeChanged) {
			return plan, err
		}
		rules, err = p.Store.Rules(ctx, userID)
		if err != nil {
			return Plan{}, err
		}
	}
	return Plan{}, errGuideScopeChanged
}

var errGuideScopeChanged = errors.New("recording channels changed while loading the guide")

// Reconcile fresh jobs and rules under the same lock used by recording
// requests. A guide fetch runs outside the transaction.
func (p *Planner) reconcile(ctx context.Context, now time.Time, query JobQuery, guide []Programme, channels []string) (Plan, error) {
	s := p.Store
	tx, err := s.lockViewerRequests(ctx, query.UserID)
	if err != nil {
		return Plan{}, err
	}
	defer tx.Rollback()
	rules, err := queryRules(ctx, tx, query.UserID)
	if err != nil {
		return Plan{}, err
	}
	jobs, err := queryJobs(ctx, tx, query)
	if err != nil {
		return Plan{}, err
	}
	if jobs, err = withoutSuperseded(ctx, tx, jobs, now); err != nil {
		return Plan{}, err
	}
	leased, statuses, err := s.lockPlanJobs(ctx, tx, jobs)
	if err != nil {
		return Plan{}, err
	}
	if channels != nil {
		needed := planChannels(rules, jobs)
		if needed == nil || !slices.Equal(needed, channels) {
			return Plan{}, errGuideScopeChanged
		}
	}

	recorded := make(map[string]bool)
	var findRecording func(string) (bool, error)
	var lookupErr error
	moves, _ := p.Guide.(MovedGuide)
	plan := expand(now, p.Location, rules, guide, jobs, leased, func(key string) bool {
		if found, checked := recorded[key]; checked {
			return found
		}
		if lookupErr != nil {
			return false
		}
		if findRecording == nil {
			findRecording, lookupErr = recordingMatcher(ctx, tx, query.UserID)
			if lookupErr != nil {
				return false
			}
		}
		found, err := findRecording(key)
		lookupErr = err
		recorded[key] = found
		return found
	}, moves)
	if lookupErr != nil {
		return Plan{}, lookupErr
	}
	if plan.Empty() {
		return Plan{}, nil
	}
	// Include destinations occupied by jobs outside the planning window.
	occupants, err := readScheduleSlots(ctx, tx, query.UserID, plan.intents)
	if err != nil {
		return Plan{}, err
	}
	for i := range plan.intents.insert {
		plan.intents.insert[i].ID = newID()
	}
	insert, update := reconcileSchedule(plan.intents, occupants)
	plan = Plan{Insert: insert, Update: update}

	for i := range plan.Update {
		j := &plan.Update[i]
		if err := updateJob(ctx, tx, s.now(), j, store.ClockMillisSQL(store.DialectOf(s.db)), statuses[j.ID]); err != nil {
			return Plan{}, err
		}
	}
	for i := range plan.Insert {
		if err := insertJob(ctx, tx, now, &plan.Insert[i]); err != nil {
			return Plan{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Plan{}, err
	}
	return plan, nil
}

// withoutSuperseded drops the one-offs that wait for their programme to return when
// the viewer has asked for the same one since, whatever became of that.
func withoutSuperseded(ctx context.Context, tx *sql.Tx, jobs []Job, now time.Time) ([]Job, error) {
	at := slices.IndexFunc(jobs, returns)
	if at < 0 {
		return jobs, nil
	}
	since, err := queryJobs(ctx, tx, JobQuery{UserID: jobs[at].UserID, From: now.Add(-returning)})
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(jobs, func(j Job) bool {
		return returns(j) && slices.ContainsFunc(since, func(later Job) bool {
			return later.ID != j.ID && later.Created.After(j.Created) && sameContent(later.Programme, j)
		})
	}), nil
}

// The recorder and manual job edits also take the job lease lock. Re-read
// each editable job after acquiring it in case capture or cancellation won.
func (s *Store) lockPlanJobs(ctx context.Context, tx *sql.Tx, jobs []Job) (map[string]bool, map[string]JobStatus, error) {
	leased := make(map[string]bool)
	statuses := make(map[string]JobStatus)
	order := make([]int, 0, len(jobs))
	for i, j := range jobs {
		if j.Status.Pending() || revivable(j) || goesAlong(j) || j.Status == JobRecording {
			order = append(order, i)
		}
	}
	sort.Slice(order, func(i, j int) bool { return jobs[order[i]].ID < jobs[order[j]].ID })
	clock := store.ClockMillisSQL(store.DialectOf(s.db))
	for _, i := range order {
		id := jobs[i].ID
		if err := s.lockJobLease(ctx, tx, id); err != nil {
			return nil, nil, err
		}
		var data string
		var active bool
		err := tx.QueryRowContext(ctx, `SELECT data, EXISTS (SELECT 1 FROM livetv_dvr_leases WHERE job_id=? AND until_ms>`+clock+`)
FROM livetv_dvr_jobs WHERE id=?`, id, id).Scan(&data, &active)
		if errors.Is(err, sql.ErrNoRows) {
			jobs[i] = Job{}
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		var current Job
		if err := json.Unmarshal([]byte(data), &current); err != nil {
			return nil, nil, err
		}
		jobs[i] = current
		leased[id], statuses[id] = active, current.Status
	}
	return leased, statuses, nil
}

// Compare stored values because edits can share the same Updated timestamp.
func sameScheduleRevision(a, b Job) bool {
	before, err := json.Marshal(a)
	if err != nil {
		return false
	}
	after, err := json.Marshal(b)
	return err == nil && string(before) == string(after)
}

func (s *Store) pendingOneOffUsers(ctx context.Context, now time.Time) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT user_id FROM livetv_dvr_jobs WHERE rule_id='' AND (status IN (?,?) AND end_ms>? OR status=? AND end_ms>?)`,
		string(JobScheduled), string(JobConflict), now.UnixMilli(), string(JobSkipped), now.Add(-returning).UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var u int64
		if err := rows.Scan(&u); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// planChannels returns nil for a rule that can match any channel and an
// empty slice when no guide data is needed.
func planChannels(rules []Rule, jobs []Job) []string {
	channels := map[string]bool{}
	for _, rule := range rules {
		if !rule.Enabled {
			continue
		}
		if rule.ChannelID == "" {
			return nil
		}
		channels[rule.ChannelID] = true
	}
	for _, job := range jobs {
		if job.RuleID == "" && (job.Status.Pending() || returns(job)) {
			channels[job.Programme.ChannelID] = true
		}
	}
	ids := make([]string, 0, len(channels))
	for id := range channels {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}
