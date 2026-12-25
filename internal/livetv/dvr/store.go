package dvr

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The DVR has its own migration component so its versions never collide
// with the Live TV service's, which other branches also extend.
const component = "livetv_dvr"

func init() {
	store.Register(component, 1, `CREATE TABLE livetv_dvr_rules(id TEXT PRIMARY KEY, user_id BIGINT NOT NULL, enabled INTEGER NOT NULL DEFAULT 1, priority INTEGER NOT NULL DEFAULT 0, data TEXT NOT NULL, created_ms BIGINT NOT NULL, updated_ms BIGINT NOT NULL);
CREATE INDEX livetv_dvr_rules_user ON livetv_dvr_rules(user_id);
CREATE TABLE livetv_dvr_jobs(id TEXT PRIMARY KEY, user_id BIGINT NOT NULL, rule_id TEXT NOT NULL DEFAULT '', match_key TEXT NOT NULL, channel_id TEXT NOT NULL, start_ms BIGINT NOT NULL, end_ms BIGINT NOT NULL, status TEXT NOT NULL, data TEXT NOT NULL, created_ms BIGINT NOT NULL, updated_ms BIGINT NOT NULL);
CREATE INDEX livetv_dvr_jobs_due ON livetv_dvr_jobs(status, start_ms);
CREATE INDEX livetv_dvr_jobs_rule ON livetv_dvr_jobs(rule_id, match_key);
CREATE INDEX livetv_dvr_jobs_user ON livetv_dvr_jobs(user_id, start_ms);
CREATE TABLE livetv_dvr_recordings(id TEXT PRIMARY KEY, user_id BIGINT NOT NULL, job_id TEXT NOT NULL, rule_id TEXT NOT NULL DEFAULT '', match_key TEXT NOT NULL, path TEXT NOT NULL, status TEXT NOT NULL, size_bytes BIGINT NOT NULL DEFAULT 0, duration_ms BIGINT NOT NULL DEFAULT 0, protect INTEGER NOT NULL DEFAULT 0, data TEXT NOT NULL, created_ms BIGINT NOT NULL, updated_ms BIGINT NOT NULL);
CREATE INDEX livetv_dvr_recordings_user ON livetv_dvr_recordings(user_id, match_key);
CREATE INDEX livetv_dvr_recordings_rule ON livetv_dvr_recordings(rule_id, created_ms);
CREATE TABLE livetv_dvr_leases(job_id TEXT PRIMARY KEY, holder TEXT NOT NULL, until_ms BIGINT NOT NULL);`)
	// Recordings are listed newest first a page at a time.
	store.Register(component, 2, `CREATE INDEX livetv_dvr_recordings_created ON livetv_dvr_recordings(created_ms, id);`)
	// Serialize recording requests from the same viewer across nodes.
	store.Register(component, 5, `CREATE TABLE livetv_dvr_requests(user_id BIGINT PRIMARY KEY);`)
	store.Register(component, 6, `ALTER TABLE livetv_dvr_leases ADD COLUMN generation TEXT NOT NULL DEFAULT '';`)
	store.Register(component, 10, `CREATE TABLE livetv_dvr_removed (
		kind TEXT NOT NULL, id TEXT NOT NULL, user_id BIGINT NOT NULL, PRIMARY KEY(kind,id));
		CREATE INDEX livetv_dvr_removed_user ON livetv_dvr_removed(user_id);`)
	store.RegisterViewerTable(component, "livetv_dvr_removed", "user_id", store.ViewerMergeUnion)
	store.RegisterViewerTable(component, "livetv_dvr_requests", "user_id", store.ViewerMergeDrop)
	// DVR IDs are unique across viewers. Keep both viewers' rows and update
	// the owner in the stored payload as well as the indexed column.
	for _, table := range []string{"livetv_dvr_jobs", "livetv_dvr_recordings", "livetv_dvr_rules"} {
		store.RegisterViewerPurge(component, []string{table}, func(ctx context.Context, tx *sql.Tx, viewerID int64) error {
			_, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE user_id=?", viewerID)
			return err
		})
		store.RegisterViewerMerge(component, []string{table}, func(ctx context.Context, tx *sql.Tx, fromID, intoID int64) error {
			return mergeViewerRows(ctx, tx, table, fromID, intoID)
		})
	}
	// Recording triggers update both viewers' totals before this removes the old row.
	store.RegisterViewerTable(component, "livetv_dvr_totals", "user_id", store.ViewerMergeDrop)
}

func mergeViewerRows(ctx context.Context, tx *sql.Tx, table string, fromID, intoID int64) error {
	rows, err := tx.QueryContext(ctx, "SELECT id,data FROM "+table+" WHERE user_id=?", fromID)
	if err != nil {
		return err
	}
	defer rows.Close()
	type viewerRow struct{ id, data string }
	var pending []viewerRow
	for rows.Next() {
		var row viewerRow
		if err := rows.Scan(&row.id, &row.data); err != nil {
			return err
		}
		pending = append(pending, row)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, row := range pending {
		var payload map[string]json.RawMessage
		if err := json.Unmarshal([]byte(row.data), &payload); err != nil {
			return err
		}
		if payload == nil {
			return fmt.Errorf("missing DVR data in %s row %s", table, row.id)
		}
		payload["userId"] = json.RawMessage(fmt.Sprintf("%d", intoID))
		data, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, "UPDATE "+table+" SET user_id=?,data=? WHERE id=? AND user_id=? AND data=?",
			intoID, string(data), row.id, fromID, row.data)
		if err != nil {
			return err
		}
		updated, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if updated != 1 {
			return fmt.Errorf("DVR row %s in %s changed during viewer merge", row.id, table)
		}
	}
	return nil
}

// ErrRunning is returned when a change needs a job that is recording to
// stop first. The recorder owns that transition.
var ErrRunning = errors.New("dvr: job is recording")

// ErrInvalid marks a caller validation error (HTTP 400).
var ErrInvalid = errors.New("dvr: invalid request")

type invalidError string

func (e invalidError) Error() string        { return string(e) }
func (e invalidError) Is(target error) bool { return target == ErrInvalid }

// Store keeps rules, jobs and recordings.
type Store struct {
	db  *sql.DB
	now func() time.Time
}

func NewStore(db *sql.DB, now func() time.Time) *Store {
	if now == nil {
		now = time.Now
	}
	return &Store{db: db, now: now}
}

// SaveRule creates the rule when it has no ID, or replaces it. The stored
// rule (with defaults, ID and times) is written back to r.
func (s *Store) SaveRule(ctx context.Context, r *Rule) error {
	if r.UserID == 0 {
		return fmt.Errorf("a rule needs an owner")
	}
	if err := r.Normalize(); err != nil {
		return err
	}
	now := s.now().UTC()
	r.Updated = now
	tx, err := s.lockViewerRequests(ctx, r.UserID)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if r.ID == "" {
		if err := insertRule(ctx, tx, r, now); err != nil {
			return err
		}
		return tx.Commit()
	}
	old, err := readRule(ctx, tx, r.ID)
	if err != nil {
		return err
	}
	if old.UserID != r.UserID {
		return core.ErrNotFound
	}
	r.Created = old.Created
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE livetv_dvr_rules SET enabled=?,priority=?,data=?,updated_ms=? WHERE id=?`, boolInt(r.Enabled), r.Priority, string(data), now.UnixMilli(), r.ID); err != nil {
		return err
	}
	return tx.Commit()
}

func insertRule(ctx context.Context, db execer, r *Rule, now time.Time) error {
	r.ID, r.Created, r.Updated = newID(), now, now
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT INTO livetv_dvr_rules(id,user_id,enabled,priority,data,created_ms,updated_ms) VALUES(?,?,?,?,?,?,?)`, r.ID, r.UserID, boolInt(r.Enabled), r.Priority, string(data), now.UnixMilli(), now.UnixMilli())
	return err
}

func (s *Store) lockViewerRequests(ctx context.Context, userID int64) (*sql.Tx, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO livetv_dvr_requests(user_id) VALUES(?) ON CONFLICT(user_id) DO UPDATE SET user_id=excluded.user_id`, userID); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	return tx, nil
}

// FindOrCreateRule returns an equivalent existing rule or inserts it atomically.
func (s *Store) FindOrCreateRule(ctx context.Context, r Rule, matches func(Rule) bool) (Rule, bool, error) {
	if err := r.Normalize(); err != nil {
		return Rule{}, false, err
	}
	tx, err := s.lockViewerRequests(ctx, r.UserID)
	if err != nil {
		return Rule{}, false, err
	}
	defer tx.Rollback()
	rules, err := queryRules(ctx, tx, r.UserID)
	if err != nil {
		return Rule{}, false, err
	}
	for _, candidate := range rules {
		if matches(candidate) {
			return candidate, false, nil
		}
	}
	if err := insertRule(ctx, tx, &r, s.now().UTC()); err != nil {
		return Rule{}, false, err
	}
	return r, true, tx.Commit()
}

func (s *Store) Rule(ctx context.Context, id string) (Rule, error) {
	return readRule(ctx, s.db, id)
}

func readRule(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, id string) (Rule, error) {
	var data string
	err := db.QueryRowContext(ctx, `SELECT data FROM livetv_dvr_rules WHERE id=?`, id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return Rule{}, core.ErrNotFound
	}
	if err != nil {
		return Rule{}, err
	}
	var r Rule
	if err := json.Unmarshal([]byte(data), &r); err != nil {
		return Rule{}, err
	}
	return r, nil
}

// Rules lists one user's rules, or everyone's for userID 0, highest
// priority first.
func (s *Store) Rules(ctx context.Context, userID int64) ([]Rule, error) {
	return queryRules(ctx, s.db, userID)
}

func queryRules(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, userID int64) ([]Rule, error) {
	q := `SELECT data FROM livetv_dvr_rules`
	var args []any
	if userID != 0 {
		q += ` WHERE user_id=?`
		args = append(args, userID)
	}
	q += ` ORDER BY priority DESC, created_ms, id`
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Rule{}
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		var r Rule
		if err := json.Unmarshal([]byte(data), &r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// DeleteRule removes a rule and cancels its jobs that have not started.
// Jobs already recording finish; finished jobs and recordings stay.
func (s *Store) DeleteRule(ctx context.Context, id string) error {
	rule, err := s.Rule(ctx, id)
	if err != nil {
		return err
	}
	tx, err := s.lockViewerRequests(ctx, rule.UserID)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `DELETE FROM livetv_dvr_rules WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return core.ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO livetv_dvr_removed(kind,id,user_id) VALUES('rule',?,?)`, id, rule.UserID); err != nil {
		return err
	}
	if err := rememberRemovedJobs(ctx, tx, id, s.now()); err != nil {
		return err
	}
	return tx.Commit()
}

// rememberRemovedJobs records ownership of exactly the rows deleted with a rule.
func rememberRemovedJobs(ctx context.Context, tx *sql.Tx, ruleID string, now time.Time) error {
	rows, err := tx.QueryContext(ctx, `DELETE FROM livetv_dvr_jobs WHERE rule_id=? AND status IN (?,?,?)
AND NOT EXISTS (SELECT 1 FROM livetv_dvr_leases WHERE job_id=livetv_dvr_jobs.id AND until_ms>?)
RETURNING id,user_id`, ruleID, JobScheduled, JobConflict, JobSkipped, now.UnixMilli())
	if err != nil {
		return err
	}
	defer rows.Close()
	type removedJob struct {
		id     string
		userID int64
	}
	var removed []removedJob
	for rows.Next() {
		var job removedJob
		if err := rows.Scan(&job.id, &job.userID); err != nil {
			return err
		}
		removed = append(removed, job)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, job := range removed {
		if _, err := tx.ExecContext(ctx, `INSERT INTO livetv_dvr_removed(kind,id,user_id) VALUES('job',?,?)`, job.id, job.userID); err != nil {
			return err
		}
	}
	return nil
}

// RemovedOwner returns the owner of a deleted DVR resource.
func (s *Store) RemovedOwner(ctx context.Context, kind, id string) (int64, error) {
	var userID int64
	err := s.db.QueryRowContext(ctx, `SELECT user_id FROM livetv_dvr_removed WHERE kind=? AND id=?`, kind, id).Scan(&userID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, core.ErrNotFound
	}
	return userID, err
}

// JobQuery filters jobs. Zero fields match everything. From and Until
// select jobs whose airing overlaps the span.
type JobQuery struct {
	UserID      int64
	RuleID      string
	ChannelID   string
	Statuses    []JobStatus
	From, Until time.Time
	Limit       int
	After       *Job
	// Returning adds one-offs from then on that were skipped because their
	// programme had left the guide.
	Returning time.Time
}

func (s *Store) Jobs(ctx context.Context, q JobQuery) ([]Job, error) {
	return queryJobs(ctx, s.db, q)
}

func queryJobs(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, q JobQuery) ([]Job, error) {
	var where []string
	var args []any
	if q.UserID != 0 {
		where, args = append(where, "user_id=?"), append(args, q.UserID)
	}
	if q.RuleID != "" {
		where, args = append(where, "rule_id=?"), append(args, q.RuleID)
	}
	if q.ChannelID != "" {
		where, args = append(where, "channel_id=?"), append(args, q.ChannelID)
	}
	if len(q.Statuses) > 0 {
		marks := make([]string, len(q.Statuses))
		for i, st := range q.Statuses {
			marks[i] = "?"
			args = append(args, string(st))
		}
		where = append(where, "status IN ("+strings.Join(marks, ",")+")")
	}
	switch {
	case !q.From.IsZero() && !q.Returning.IsZero():
		where = append(where, "(end_ms>? OR (rule_id='' AND status=? AND end_ms>?))")
		args = append(args, q.From.UnixMilli(), string(JobSkipped), q.Returning.UnixMilli())
	case !q.From.IsZero():
		where, args = append(where, "end_ms>?"), append(args, q.From.UnixMilli())
	}
	if !q.Until.IsZero() {
		where, args = append(where, "start_ms<?"), append(args, q.Until.UnixMilli())
	}
	if q.After != nil {
		where = append(where, "(start_ms,id)>(?,?)")
		args = append(args, q.After.Programme.Start.UnixMilli(), q.After.ID)
	}
	query := `SELECT data FROM livetv_dvr_jobs`
	if len(where) > 0 {
		query += ` WHERE ` + strings.Join(where, " AND ")
	}
	query += ` ORDER BY start_ms, id`
	if q.Limit > 0 {
		query += fmt.Sprintf(` LIMIT %d`, q.Limit)
	}
	return queryJobRows(ctx, db, query, args...)
}

// DueJobs selects eligible starts before applying the dispatch limit. Active
// leases are left to their current recorder, including on other nodes.
func (s *Store) DueJobs(ctx context.Context, cutoff time.Time, limit int) ([]Job, error) {
	dialect := store.DialectOf(s.db)
	prePad := store.JSONInt(dialect, "data", "prePad")
	priority := store.JSONInt(dialect, "data", "priority")
	return queryJobRows(ctx, s.db, `SELECT data FROM livetv_dvr_jobs
WHERE status IN ('scheduled','conflict','recording') AND start_ms<=?
AND start_ms-COALESCE(`+prePad+`,0)/1000000<=?
AND NOT EXISTS (SELECT 1 FROM livetv_dvr_leases WHERE job_id=livetv_dvr_jobs.id AND until_ms>?)
ORDER BY COALESCE(`+priority+`,0) DESC, start_ms, id LIMIT ?`,
		cutoff.Add(maxPad).UnixMilli(), cutoff.UnixMilli(), s.now().UnixMilli(), limit)
}

func queryJobRows(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, query string, args ...any) ([]Job, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Job{}
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		var j Job
		if err := json.Unmarshal([]byte(data), &j); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func (s *Store) Job(ctx context.Context, id string) (Job, error) {
	return readJob(ctx, s.db, id)
}

func readJob(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, id string) (Job, error) {
	var data string
	err := db.QueryRowContext(ctx, `SELECT data FROM livetv_dvr_jobs WHERE id=?`, id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return Job{}, core.ErrNotFound
	}
	if err != nil {
		return Job{}, err
	}
	var j Job
	if err := json.Unmarshal([]byte(data), &j); err != nil {
		return Job{}, err
	}
	return j, nil
}

// InsertJob stores a new job. ID and times are filled in.
func (s *Store) InsertJob(ctx context.Context, j *Job) error {
	return insertJob(ctx, s.db, s.now(), j)
}

type execer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func insertJob(ctx context.Context, db execer, now time.Time, j *Job) error {
	if j.UserID == 0 || j.Programme.ChannelID == "" || !j.Programme.End.After(j.Programme.Start) {
		return fmt.Errorf("a job needs an owner, a channel and an airing")
	}
	if j.ID == "" {
		j.ID = newID()
	}
	if j.Status == "" {
		j.Status = JobScheduled
	}
	if j.MatchKey == "" {
		j.MatchKey = EpisodeKey(j.Programme)
	}
	now = now.UTC()
	j.Created, j.Updated = now, now
	data, err := json.Marshal(j)
	if err != nil {
		return err
	}
	q := `INSERT INTO livetv_dvr_jobs(id,user_id,rule_id,match_key,channel_id,start_ms,end_ms,status,data,created_ms,updated_ms) VALUES(?,?,?,?,?,?,?,?,?,?,?)`
	_, err = db.ExecContext(ctx, q,
		j.ID, j.UserID, j.RuleID, j.MatchKey, j.Programme.ChannelID, j.Programme.Start.UnixMilli(), j.Programme.End.UnixMilli(), string(j.Status), string(data), now.UnixMilli(), now.UnixMilli())
	return err
}

// UpdateJob replaces a stored job.
func (s *Store) UpdateJob(ctx context.Context, j *Job) error {
	return updateJob(ctx, s.db, s.now(), j, "", "")
}

func (s *Store) updateUnleasedJob(ctx context.Context, j *Job, expected Job) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.lockJobLease(ctx, tx, j.ID); err != nil {
		return err
	}
	current, err := readJob(ctx, tx, j.ID)
	if err != nil {
		return err
	}
	if !sameScheduleRevision(current, expected) {
		return core.ErrNotFound
	}
	if err := updateJob(ctx, tx, s.now(), j, store.ClockMillisSQL(store.DialectOf(s.db)), expected.Status); err != nil {
		return err
	}
	return tx.Commit()
}

func updateJob(ctx context.Context, db execer, now time.Time, j *Job, leaseClockSQL string, expected JobStatus) error {
	j.Updated = now.UTC()
	data, err := json.Marshal(j)
	if err != nil {
		return err
	}
	q := `UPDATE livetv_dvr_jobs SET rule_id=?,match_key=?,channel_id=?,start_ms=?,end_ms=?,status=?,data=?,updated_ms=? WHERE id=?`
	args := []any{j.RuleID, j.MatchKey, j.Programme.ChannelID, j.Programme.Start.UnixMilli(), j.Programme.End.UnixMilli(), string(j.Status), string(data), j.Updated.UnixMilli(), j.ID}
	if leaseClockSQL != "" {
		q += ` AND status=? AND NOT EXISTS (SELECT 1 FROM livetv_dvr_leases WHERE job_id=livetv_dvr_jobs.id AND until_ms>` + leaseClockSQL + `)`
		args = append(args, expected)
	}
	res, err := db.ExecContext(ctx, q, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return core.ErrNotFound
	}
	return nil
}

// ScheduleOnce records one airing for a user. Asking twice for the same
// airing returns the job already scheduled.
func (s *Store) ScheduleOnce(ctx context.Context, userID int64, p Programme, prePad, postPad time.Duration, priority int) (Job, error) {
	j, _, err := s.ScheduleOnceResult(ctx, userID, p, prePad, postPad, priority)
	return j, err
}

// ScheduleOnceResult also reports whether a new job was inserted.
func (s *Store) ScheduleOnceResult(ctx context.Context, userID int64, p Programme, prePad, postPad time.Duration, priority int) (Job, bool, error) {
	var err error
	if prePad, err = pad(prePad); err != nil {
		return Job{}, false, err
	}
	if postPad, err = pad(postPad); err != nil {
		return Job{}, false, err
	}
	if !p.End.After(s.now()) {
		return Job{}, false, invalidError("the programme has ended")
	}
	tx, err := s.lockViewerRequests(ctx, userID)
	if err != nil {
		return Job{}, false, err
	}
	defer tx.Rollback()
	jobs, err := activeSlotJobs(ctx, tx, userID, scheduleSlot{p.ChannelID, p.Start.UnixMilli()})
	if err != nil {
		return Job{}, false, err
	}
	if len(jobs) > 0 {
		return jobs[0], false, nil
	}
	j := Job{UserID: userID, Programme: p, MatchKey: EpisodeKey(p), PrePad: prePad, PostPad: postPad, Priority: priority}
	if err := insertJob(ctx, tx, s.now(), &j); err != nil {
		return Job{}, false, err
	}
	return j, true, tx.Commit()
}

// CancelJob stops a job from running. A one-off is cancelled; a rule's
// airing is skipped so the rule does not schedule it again. A job that is
// recording returns ErrRunning; finished jobs are left as they are.
func (s *Store) CancelJob(ctx context.Context, id string) (Job, error) {
	for {
		j, err := s.Job(ctx, id)
		if err != nil {
			return Job{}, err
		}
		previous := j
		switch {
		case j.Status == JobRecording:
			return j, ErrRunning
		case !j.Status.Pending():
			return j, nil
		case j.RuleID == "":
			j.Status = JobCancelled
		default:
			j.Status = JobSkipped
		}
		j.Reason = "cancelled"
		err = s.updateUnleasedJob(ctx, &j, previous)
		if !errors.Is(err, core.ErrNotFound) {
			return j, err
		}
		var leased int
		err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM livetv_dvr_leases WHERE job_id=? AND until_ms>`+store.ClockMillisSQL(store.DialectOf(s.db)), id).Scan(&leased)
		if err != nil {
			return Job{}, err
		}
		if leased != 0 {
			current, err := s.Job(ctx, id)
			if err != nil {
				return Job{}, err
			}
			return current, ErrRunning
		}
		// The planner may have changed scheduled to conflict. Re-read
		// the job and try again rather than reporting a remote recording.
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// SetOneOffPadding edits a job only while the scheduler can still move it.
func (s *Store) SetOneOffPadding(ctx context.Context, j Job) error {
	prePad, err := pad(j.PrePad)
	if err != nil {
		return err
	}
	postPad, err := pad(j.PostPad)
	if err != nil {
		return err
	}
	for {
		cur, err := s.Job(ctx, j.ID)
		if err != nil {
			return err
		}
		if cur.RuleID != "" || !cur.Status.Pending() {
			return ErrRunning
		}
		previous := cur
		cur.PrePad, cur.PostPad = prePad, postPad
		err = s.updateUnleasedJob(ctx, &cur, previous)
		if !errors.Is(err, core.ErrNotFound) {
			return err
		}
		var leased int
		err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM livetv_dvr_leases WHERE job_id=? AND until_ms>`+store.ClockMillisSQL(store.DialectOf(s.db)), j.ID).Scan(&leased)
		if err != nil {
			return err
		}
		if leased != 0 {
			return ErrRunning
		}
	}
}
