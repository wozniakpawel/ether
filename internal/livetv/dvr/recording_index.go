package dvr

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	const schema = `
CREATE INDEX livetv_dvr_recordings_user_page ON livetv_dvr_recordings(user_id,created_ms,id);
CREATE INDEX livetv_dvr_recordings_rule_retention ON livetv_dvr_recordings(rule_id,created_ms,id) WHERE protect=0 AND status IN ('completed','partial');
CREATE INDEX livetv_dvr_recordings_match ON livetv_dvr_recordings(user_id, match_key) WHERE status='completed';
CREATE INDEX livetv_dvr_recordings_job ON livetv_dvr_recordings(job_id);
CREATE INDEX livetv_dvr_jobs_page ON livetv_dvr_jobs(start_ms,id);
CREATE INDEX livetv_dvr_jobs_rule_page ON livetv_dvr_jobs(rule_id,start_ms,id);
CREATE UNIQUE INDEX livetv_dvr_jobs_rule_airing ON livetv_dvr_jobs(rule_id,match_key,start_ms) WHERE rule_id<>'';
CREATE INDEX livetv_dvr_jobs_active_airing ON livetv_dvr_jobs(user_id,channel_id,start_ms) WHERE status IN ('scheduled','conflict','recording');
CREATE INDEX livetv_dvr_jobs_channel_page ON livetv_dvr_jobs(channel_id,start_ms,id);
CREATE INDEX livetv_dvr_jobs_pending_end ON livetv_dvr_jobs(status, end_ms);
CREATE TABLE livetv_dvr_totals(user_id BIGINT PRIMARY KEY, count BIGINT NOT NULL, bytes BIGINT NOT NULL);
INSERT INTO livetv_dvr_totals SELECT user_id, COUNT(*), SUM(size_bytes) FROM livetv_dvr_recordings GROUP BY user_id;
INSERT INTO livetv_dvr_totals SELECT 0, COUNT(*), COALESCE(SUM(size_bytes),0) FROM livetv_dvr_recordings;
CREATE TABLE livetv_dvr_rule_usage(rule_id TEXT PRIMARY KEY, count BIGINT NOT NULL);
INSERT INTO livetv_dvr_rule_usage SELECT rule_id,COUNT(*) FROM livetv_dvr_recordings GROUP BY rule_id;
CREATE TABLE livetv_dvr_latest(rule_id TEXT PRIMARY KEY, revision BIGINT NOT NULL DEFAULT 1);
CREATE TABLE livetv_dvr_projection(id TEXT PRIMARY KEY, revision BIGINT NOT NULL DEFAULT 1, data TEXT NOT NULL, deleted INTEGER NOT NULL);
INSERT INTO livetv_dvr_projection(id,data,deleted) SELECT id,data,0 FROM livetv_dvr_recordings WHERE status IN ('completed','partial');
`
	const add = `
INSERT INTO livetv_dvr_totals(user_id,count,bytes) VALUES (0,1,NEW.size_bytes),(NEW.user_id,1,NEW.size_bytes)
ON CONFLICT(user_id) DO UPDATE SET count=livetv_dvr_totals.count+1,bytes=livetv_dvr_totals.bytes+excluded.bytes;
INSERT INTO livetv_dvr_rule_usage(rule_id,count) VALUES (NEW.rule_id,1)
ON CONFLICT(rule_id) DO UPDATE SET count=livetv_dvr_rule_usage.count+1;
`
	const subtract = `UPDATE livetv_dvr_totals SET count=count-1,bytes=bytes-OLD.size_bytes WHERE user_id IN (0,OLD.user_id);
UPDATE livetv_dvr_rule_usage SET count=count-1 WHERE rule_id=OLD.rule_id;`
	const project = `INSERT INTO livetv_dvr_projection(id,data,deleted) SELECT NEW.id,NEW.data,0 WHERE NEW.status IN ('completed','partial')
ON CONFLICT(id) DO UPDATE SET revision=livetv_dvr_projection.revision+1,data=excluded.data,deleted=0;`
	const unproject = `DELETE FROM livetv_dvr_rule_usage WHERE rule_id=OLD.rule_id AND count=0;
INSERT INTO livetv_dvr_projection(id,data,deleted) SELECT OLD.id,OLD.data,1 WHERE OLD.status IN ('completed','partial')
ON CONFLICT(id) DO UPDATE SET revision=livetv_dvr_projection.revision+1,data=excluded.data,deleted=1;`
	const enqueue = ` ON CONFLICT(rule_id) DO UPDATE SET revision=livetv_dvr_latest.revision+1;`
	ruleLatest := func(mode string) string {
		return `INSERT INTO livetv_dvr_latest(rule_id) SELECT NEW.id WHERE ` + mode + `='latest'` + enqueue
	}
	recLatest := func(mode string) string {
		return `INSERT INTO livetv_dvr_latest(rule_id) SELECT rule.id FROM livetv_dvr_rules rule
WHERE rule.id=NEW.rule_id AND ` + mode + `='latest' AND NEW.status IN ('completed','partial')` + enqueue
	}
	store.Register(component, 3, schema+
		`CREATE INDEX livetv_dvr_rules_timed ON livetv_dvr_rules(json_extract(data,'$.keep.mode'));
CREATE TRIGGER livetv_dvr_rule_latest AFTER UPDATE ON livetv_dvr_rules BEGIN `+ruleLatest("json_extract(NEW.data,'$.keep.mode')")+` END;
CREATE TRIGGER livetv_dvr_recording_insert AFTER INSERT ON livetv_dvr_recordings BEGIN `+add+project+recLatest("json_extract(rule.data,'$.keep.mode')")+` END;
CREATE TRIGGER livetv_dvr_recording_update AFTER UPDATE ON livetv_dvr_recordings BEGIN `+subtract+add+` END;
CREATE TRIGGER livetv_dvr_recording_finish AFTER UPDATE OF status ON livetv_dvr_recordings WHEN OLD.status<>NEW.status BEGIN `+project+recLatest("json_extract(rule.data,'$.keep.mode')")+` END;
CREATE TRIGGER livetv_dvr_recording_delete AFTER DELETE ON livetv_dvr_recordings BEGIN `+subtract+unproject+` END;`)
	store.RegisterDialect(component, 3, store.Postgres, schema+
		`CREATE INDEX livetv_dvr_rules_timed ON livetv_dvr_rules((data::jsonb->'keep'->>'mode'));
CREATE FUNCTION livetv_dvr_rule_latest() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  `+ruleLatest("(NEW.data::jsonb->'keep'->>'mode')")+`
  RETURN NEW;
END; $$;
CREATE TRIGGER livetv_dvr_rule_latest AFTER UPDATE ON livetv_dvr_rules FOR EACH ROW EXECUTE FUNCTION livetv_dvr_rule_latest();
CREATE FUNCTION livetv_dvr_recording_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP <> 'INSERT' THEN `+subtract+` END IF;
  IF TG_OP = 'DELETE' THEN `+unproject+` RETURN OLD; END IF;
  `+add+`
  IF TG_OP = 'INSERT' OR OLD.status <> NEW.status THEN
    `+project+recLatest("(rule.data::jsonb->'keep'->>'mode')")+`
  END IF;
  RETURN NEW;
END; $$;
CREATE TRIGGER livetv_dvr_recording_change AFTER INSERT OR UPDATE OR DELETE ON livetv_dvr_recordings FOR EACH ROW EXECUTE FUNCTION livetv_dvr_recording_change();`)

	// Reproject older recordings with their guide ratings and show GUIDs,
	// including recordings acknowledged after a failed registration.
	store.Register(component, 4, `
INSERT INTO livetv_dvr_projection(id,data,deleted)
SELECT id,data,0 FROM livetv_dvr_recordings WHERE status IN ('completed','partial')
ON CONFLICT(id) DO NOTHING;
`)

	// Keep retention tied to finishing a recording. Corrections to an already
	// finished row only refresh its library projection.
	const finishedUpdate = `OLD.status=NEW.status AND NEW.status IN ('completed','partial')`
	const hintsChanged = `OLD.path<>NEW.path OR OLD.duration_ms<>NEW.duration_ms OR OLD.size_bytes<>NEW.size_bytes`
	const recordingMatch = `
DROP INDEX livetv_dvr_recordings_match;
CREATE INDEX livetv_dvr_recordings_match ON livetv_dvr_recordings(user_id,match_key) WHERE status='completed' AND size_bytes>0;
`
	// Requeue affected older imports through the existing bounded projection
	// queue so they get the same playback flags and season as new recordings.
	requeue := func(episode, season, mediaType string) string {
		return `
INSERT INTO livetv_dvr_projection(id,data,deleted)
SELECT id,data,0 FROM livetv_dvr_recordings
WHERE status IN ('completed','partial') AND (
  size_bytes<=0 OR duration_ms<=0 OR
  (COALESCE(` + episode + `,0)>0 AND COALESCE(` + season + `,0)<=0 AND COALESCE(` + mediaType + `,'')<>'movie')
)
ON CONFLICT(id) DO NOTHING;
`
	}
	store.Register(component, 9, recordingMatch+
		`CREATE TRIGGER livetv_dvr_recording_correct AFTER UPDATE ON livetv_dvr_recordings
WHEN `+finishedUpdate+` AND (`+hintsChanged+` OR json_extract(OLD.data,'$.programme') IS NOT json_extract(NEW.data,'$.programme'))
BEGIN `+project+` END;`+
		requeue("json_extract(data,'$.programme.episode')", "json_extract(data,'$.programme.season')", "json_extract(data,'$.programme.mediaType')"))
	store.RegisterDialect(component, 9, store.Postgres, recordingMatch+
		`CREATE FUNCTION livetv_dvr_recording_correct() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  `+project+`
  RETURN NEW;
END; $$;
CREATE TRIGGER livetv_dvr_recording_correct AFTER UPDATE ON livetv_dvr_recordings FOR EACH ROW
WHEN (`+finishedUpdate+` AND (`+hintsChanged+` OR (OLD.data::jsonb->'programme') IS DISTINCT FROM (NEW.data::jsonb->'programme')))
EXECUTE FUNCTION livetv_dvr_recording_correct();`+
		requeue("(data::jsonb->'programme'->>'episode')::bigint", "(data::jsonb->'programme'->>'season')::bigint", "data::jsonb->'programme'->>'mediaType'"))

	// The libraries hold the guide's genres since version 12. A recording made
	// before has them in its own record, so it goes through the queue once more.
	store.Register(component, 12, store.BackfillPending(recordingRequeue))
	store.RegisterBackfill(recordingRequeue, component, 12, requeueRecordings(false), requeueRecordings(true))
	// Until it is through, viewers with a blocked genre see no recording.
	store.RegisterOnlineFirst(recordingRequeue, 1)
	// A backup may come from before that, or from the middle of it.
	store.RegisterRestore(recordingRequeue, func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			if !store.RestoreImportedTable(ctx, "livetv_dvr_recordings") {
				return nil
			}
			chunk := requeueRecordings(store.RestoreDialect(ctx) == store.Postgres)
			for cursor, done := "", false; !done; {
				var err error
				if cursor, done, err = chunk(ctx, tx, cursor); err != nil {
					return err
				}
			}
			return nil
		}, nil
	})
}

const recordingRequeue = "livetv_dvr_recording_genres"

func (s *Store) requeued(ctx context.Context) (done bool, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE component=? AND version=1)`, recordingRequeue).Scan(&done)
	return done, err
}

// GenresUnknown says which recordings are in the libraries without the genres
// their own record has: every one while the update queues them, and then those
// that still wait. More than most of them count as every one.
func (s *Store) GenresUnknown(ctx context.Context, most int) (ids []string, all bool, err error) {
	queued, err := s.requeued(ctx)
	if err != nil || !queued {
		return nil, true, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM livetv_dvr_projection ORDER BY id LIMIT ?`, most+1)
	if err != nil {
		return nil, true, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, true, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil || len(ids) > most {
		return nil, true, err
	}
	return ids, false, nil
}

// ProjectionLeft counts the queued changes, and says whether the update still
// queues recordings.
func (s *Store) ProjectionLeft(ctx context.Context) (left int, queueing bool, err error) {
	queued, err := s.requeued(ctx)
	if err != nil {
		return 0, true, err
	}
	err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM livetv_dvr_projection`).Scan(&left)
	return left, !queued, err
}

// requeueRecordings queues the next finished recordings, by ID, for the libraries.
func requeueRecordings(postgres bool) store.BackfillChunk {
	return func(ctx context.Context, tx *sql.Tx, after string) (string, bool, error) {
		var last sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT MAX(id) FROM (SELECT id FROM livetv_dvr_recordings WHERE id>? ORDER BY id LIMIT ?) page`,
			after, store.ChunkRows(ctx, 500)).Scan(&last); err != nil || !last.Valid {
			return after, true, err
		}
		lock := ""
		if postgres {
			lock = " FOR SHARE" // a recording deleted meanwhile must not come back
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO livetv_dvr_projection(id,data,deleted)
SELECT id,data,0 FROM livetv_dvr_recordings WHERE id>? AND id<=? AND status IN ('completed','partial')`+lock+`
ON CONFLICT(id) DO NOTHING`, after, last.String)
		return last.String, false, err
	}
}

// ProjectionBatchSize is the maximum number of queued library changes read at once.
const ProjectionBatchSize = 64

// Projection records a change to apply to the playback libraries.
type Projection struct {
	ID        string
	Err       error // the queued record cannot be read
	Recording Recording
	Revision  int64
	Deleted   bool
}

// PendingProjection returns the queued changes after a recording's ID.
func (s *Store) PendingProjection(ctx context.Context, after string) ([]Projection, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,revision,data,deleted FROM livetv_dvr_projection WHERE id>? ORDER BY id LIMIT ?`, after, ProjectionBatchSize)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Projection
	for rows.Next() {
		var p Projection
		var raw string
		var deleted int
		if err := rows.Scan(&p.ID, &p.Revision, &raw, &deleted); err != nil {
			return nil, err
		}
		p.Err = json.Unmarshal([]byte(raw), &p.Recording)
		p.Deleted = deleted != 0
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) AckProjection(ctx context.Context, p Projection) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM livetv_dvr_projection WHERE id=? AND revision=? AND deleted=?`, p.ID, p.Revision, boolInt(p.Deleted))
	return err
}

// LatestWork is pending retention for a rule whose count or recordings changed.
type LatestWork struct {
	RuleID   string
	Revision int64
	RetryMS  int64
}

func (s *Store) PendingLatest(ctx context.Context) ([]LatestWork, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT rule_id,revision,retry_ms FROM livetv_dvr_latest ORDER BY retry_ms,rule_id LIMIT 32`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var work []LatestWork
	for rows.Next() {
		var item LatestWork
		if err := rows.Scan(&item.RuleID, &item.Revision, &item.RetryMS); err != nil {
			return nil, err
		}
		work = append(work, item)
	}
	return work, rows.Err()
}

func (s *Store) AckLatest(ctx context.Context, item LatestWork) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM livetv_dvr_latest WHERE rule_id=? AND revision=?`, item.RuleID, item.Revision)
	return err
}

// RetryLatest moves this revision behind other pending rules. Failures wait
// before retrying, while a successful full batch can continue next tick.
func (s *Store) RetryLatest(ctx context.Context, item LatestWork, failed bool) error {
	delay := time.Duration(0)
	if failed {
		delay = storageRetryDelay
	}
	_, err := s.db.ExecContext(ctx, `UPDATE livetv_dvr_latest SET retry_ms=? WHERE rule_id=? AND revision=?`,
		s.now().Add(delay).UnixMilli(), item.RuleID, item.Revision)
	return err
}
