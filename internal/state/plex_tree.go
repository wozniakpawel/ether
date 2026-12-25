package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// writePlexTree uses a fixed number of statements for a show's or season's
// descendants. The watch rows, history and account-sync intent commit together.
func (s *State) writePlexTree(ctx context.Context, user int64, keys []core.RatingKey, parents map[core.RatingKey]bool, watched bool) error {
	if err := s.lockWrites(ctx); err != nil {
		return err
	}
	now := s.now().UTC()
	var events []Event
	var err error
	for attempt := 0; attempt < maxUpdateAttempts; attempt++ {
		events, err = s.writePlexTreeTx(ctx, user, keys, parents, watched, now)
		if !retryWatchUpdate(err) {
			break
		}
	}
	if err == nil {
		s.gen.Add(1)
	}
	s.unlockWrites()
	if err != nil {
		return err
	}
	queryStats := store.CarryQueryStats(context.Background(), ctx)
	for i := range events {
		events[i].queryStats = queryStats
	}
	s.publishWatchEvents(ctx, events, true)
	return nil
}

func (s *State) writePlexTreeTx(ctx context.Context, user int64, keys []core.RatingKey, parents map[core.RatingKey]bool, watched bool, now time.Time) ([]Event, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	watchWriteBegan(ctx)
	pg := store.DialectOf(s.db) == store.Postgres
	if s.requireViewer {
		query := `SELECT id FROM auth_users WHERE id=?`
		if pg {
			query += ` FOR KEY SHARE`
		}
		var id int64
		if err := tx.QueryRowContext(ctx, query, user).Scan(&id); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, core.ErrUnauthorized
			}
			return nil, err
		}
	}
	if receipt, ok := ctx.Value(progressReceiptKey{}).(func(*sql.Tx) error); ok {
		if err := receipt(tx); err != nil {
			return nil, err
		}
	}
	var aliases map[core.RatingKey]core.RatingKey
	if s.resolveTitleAliases != nil {
		aliases, err = s.resolveTitleAliases(ctx, tx, keys)
		if err != nil {
			return nil, err
		}
	}
	// Keep event order and count duplicate marks, while upserting each
	// canonical watch row once. A parent touch preserves playback state.
	counts := make(map[core.RatingKey]int, len(keys))
	var history []int64
	events := make([]Event, 0, len(keys))
	kind := EventUnscrobble
	if watched {
		kind = EventScrobble
	}
	for _, key := range keys {
		if canonical := aliases[key]; canonical != 0 {
			key = canonical
		} else if s.resolveTitleAliases == nil && s.resolveTitleAlias != nil && key.Allocated() {
			key, err = s.resolveTitleAlias(ctx, tx, key)
			if err != nil {
				return nil, err
			}
		}
		if watched && parents[key] {
			counts[key] += 0
			continue
		}
		counts[key]++
		if watched && key.Kind() == core.KindMovie {
			history = append(history, int64(key))
		}
		events = append(events, Event{Kind: kind, UserID: user, Key: key, Completed: watched, At: now, Origin: originFrom(ctx)})
	}
	rows := make([][2]int64, 0, len(counts))
	for key, count := range counts {
		rows = append(rows, [2]int64{int64(key), int64(count)})
	}
	data, err := json.Marshal(rows)
	if err != nil {
		return nil, err
	}
	source := `SELECT CAST(json_extract(value,'$[0]') AS BIGINT) AS key, CAST(json_extract(value,'$[1]') AS BIGINT) AS marks FROM json_each(?)`
	if pg {
		source = `SELECT CAST(value->>0 AS BIGINT) AS key, CAST(value->>1 AS BIGINT) AS marks FROM json_array_elements(CAST(? AS JSON))`
	}
	at := now.UnixNano()
	last := int64(0)
	if watched {
		last = at
	}
	mark := store.BoolInt(watched)
	if _, err := tx.ExecContext(ctx, `WITH entries AS (`+source+`)
INSERT INTO state_watch(user_id, rating_key, view_count, counted, last_viewed_at, updated_at, watch_at, version)
SELECT CAST(? AS BIGINT), key, CASE WHEN ?>0 THEN marks ELSE 0 END,
 CASE WHEN ?>0 AND marks>0 THEN 1 ELSE 0 END, CAST(? AS BIGINT), CAST(? AS BIGINT), CAST(? AS BIGINT), CASE WHEN marks>0 THEN marks-1 ELSE 0 END
FROM entries WHERE TRUE ORDER BY key
ON CONFLICT(user_id, rating_key) DO UPDATE SET
 view_offset_ns=CASE WHEN ?>0 AND excluded.counted=0 THEN state_watch.view_offset_ns ELSE 0 END,
 view_count=CASE WHEN ?>0 THEN state_watch.view_count+excluded.view_count ELSE 0 END,
 counted=CASE WHEN ?>0 AND excluded.counted=0 THEN state_watch.counted ELSE excluded.counted END,
 last_viewed_at=excluded.last_viewed_at, updated_at=excluded.updated_at, watch_at=excluded.watch_at,
 version=state_watch.version+excluded.version+1`,
		string(data), user, mark, mark, last, at, at, mark, mark, mark); err != nil {
		return nil, err
	}
	if len(history) > 0 {
		data, err := json.Marshal(history)
		if err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO state_history(user_id, rating_key, viewed_at, completed, view_type, device_id, snapshot)
SELECT CAST(? AS BIGINT), key, CAST(? AS BIGINT), 1, CAST(? AS BIGINT), CAST(? AS BIGINT), CAST(? AS TEXT)
FROM (`+plexTreeKeySource(pg)+`) AS keys ORDER BY ordinal`, user, at, historyViewType(ctx), originFrom(ctx).DeviceID, historySnapshot(ctx), string(data)); err != nil {
			return nil, err
		}
	}
	if err := s.journalPlexTree(ctx, tx, user, events, pg, now, watched); err != nil {
		return nil, err
	}
	return events, tx.Commit()
}

func plexTreeKeySource(pg bool) string {
	if pg {
		return `SELECT CAST(value AS BIGINT) AS key, ordinal FROM json_array_elements_text(CAST(? AS JSON)) WITH ORDINALITY AS input(value, ordinal)`
	}
	return `SELECT CAST(j.value AS BIGINT) AS key, j.key AS ordinal FROM json_each(?) j`
}

func (s *State) journalPlexTree(ctx context.Context, tx *sql.Tx, user int64, events []Event, pg bool, now time.Time, watched bool) error {
	s.mu.RLock()
	fault, gate := s.journalFault, s.journalGate
	s.mu.RUnlock()
	if fault != nil {
		if err := fault(); err != nil {
			return err
		}
	}
	if len(events) == 0 {
		return nil
	}
	var generation int64
	if gate != nil {
		gen, ok, err := gate(ctx, tx, user)
		if err != nil || !ok {
			return err
		}
		generation = gen
	}
	// The original journal superseded earlier intents even when the same
	// key appeared twice in this command. Publish its surviving intent at
	// the position of the last mark.
	last := make(map[core.RatingKey]int, len(events))
	for i, event := range events {
		last[event.Key] = i
	}
	keys := make([]int64, 0, len(last))
	for i, event := range events {
		if last[event.Key] == i {
			keys = append(keys, int64(event.Key))
		}
	}
	data, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	source := plexTreeKeySource(pg)
	if _, err := tx.ExecContext(ctx, `UPDATE state_sync_journal SET superseded=1, claimed_by='', claimed_at=0
WHERE user_id=? AND rating_key IN (SELECT key FROM (`+source+`) AS keys)
AND aspect IN (?,?) AND delivered_at=0 AND superseded=0 AND dead=0`, user, string(data), string(SyncWatch), string(SyncOffset)); err != nil {
		return err
	}
	kind := SyncUnplayed
	if watched {
		kind = SyncComplete
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO state_sync_journal(user_id,rating_key,aspect,kind,rating,occurred_at,bulk,consent_generation,never_sent,offset_ms,duration_ms,next_attempt)
SELECT CAST(? AS BIGINT),key,CAST(? AS TEXT),CAST(? AS TEXT),0,CAST(? AS BIGINT),CAST(? AS BIGINT),CAST(? AS BIGINT),1,0,0,0
FROM (`+source+`) AS keys ORDER BY ordinal`, user, string(SyncWatch), kind, now.UnixNano(), store.BoolInt(len(events) > 1), generation, string(data))
	return err
}
