package livetv

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const guideImportBatch = 100

// Guide imports and cleanup have their own short SQLite writer turns.
// Start with a small sample and learn the cost from time inside the writer,
// including commit. A slow turn cuts the next batch immediately.
const (
	guideImportStartRows  = 8
	guideImportHoldTarget = 100 * time.Millisecond
	// A batch that held the writer for guideImportSlow met a part of the guide that
	// had to come from a slow disk. The next guideImportCareful batches stay at the
	// starting size, whatever the ones in between cost: the size is learned from
	// pages at hand, and a cold part would make every row of a grown batch pay.
	guideImportSlow    = time.Second
	guideImportCareful = 100
)

type guideImportPace struct {
	next int
	// bulk keeps the write-ahead log within its budget (store.RunChunkTx),
	// however long that takes. An import, which somebody may be waiting for,
	// waits only guideImportLogWait for it.
	bulk    bool
	held    time.Duration // the last batch's turn
	careful int           // so many batches stay small yet
}

// guideLogRule is how an import waits for the write-ahead log. The log is held while
// it is copied back into the database, or while a copy, backup or check of the whole
// database reads. A refresh waits for as long as that takes, with its own time as the
// end: one that wrote on would keep the log from ever being cut, and on a slow disk it
// grew by half a gigabyte a minute. What it has written stays, and the next refresh
// goes on from there. The zero value never waits.
type guideLogRule struct {
	// wait is how long an import waits in total beside such an announced read, which
	// can take hours, or as the first guide of a source, for which somebody waits.
	wait  time.Duration
	first bool
	// most is up to which size of the log it then writes on.
	most int64
}

const (
	guideImportLogWait = 2 * time.Minute
	guideImportLogMost = 512 << 20
	guideImportLogLook = time.Second // how often a waiting import looks again
)

// await returns when the import may write its next batch.
func (r guideLogRule) await(ctx context.Context, db *sql.DB, waited *time.Duration, pace *guideImportPace) error {
	for r.wait > 0 {
		limited := r.first || store.LongReadHoldsWAL(ctx, db)
		look, goesOn := guideImportLogLook, false
		if limited && *waited >= r.wait {
			if size, err := store.WALSize(ctx, db); err == nil && size < r.most {
				look, goesOn = 10*time.Millisecond, true
			}
		}
		began := time.Now()
		short, cancel := context.WithTimeout(ctx, look)
		err := store.WaitWALBudget(short, db)
		cancel()
		if limited {
			*waited += time.Since(began)
		}
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case !errors.Is(err, context.DeadlineExceeded):
			return err // nothing holds the log, or the server stops
		case goesOn:
			pace.careful = guideImportCareful // beside a held log in small turns
			return nil
		}
	}
	return nil
}

func (p *guideImportPace) rows() int {
	if p.next == 0 {
		return guideImportStartRows
	}
	return p.next
}

func (p *guideImportPace) observe(rows int, held time.Duration) {
	next := rows + (rows+1)/2
	if held > 0 {
		next = min(next, int(int64(rows)*int64(guideImportHoldTarget)/int64(held)))
	}
	most := guideImportBatch
	if p.careful > 0 {
		p.careful--
		most = guideImportStartRows
	}
	if held >= guideImportSlow {
		p.careful, most = guideImportCareful, guideImportStartRows
	}
	p.next = min(max(next, 1), most)
}

// A source has one guide, which a refresh changes in place. Betas of 0.4.2
// stored a whole new guide beside it on SQLite for every larger refresh: the
// published one is the active generation here, and it stays the one a refresh
// changes. The others, and the guide of a deleted source, are removed. The
// generations occupy the source_id key space of the guide's tables.
const guideGenerationSchema = `
CREATE TABLE livetv_guide_generations (
 storage_id TEXT PRIMARY KEY,
 source_id TEXT NOT NULL,
 active INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX livetv_guide_generations_source ON livetv_guide_generations(source_id, active);
CREATE INDEX livetv_guide_generations_retired ON livetv_guide_generations(source_id) WHERE active=0;
CREATE UNIQUE INDEX livetv_guide_generations_active ON livetv_guide_generations(source_id) WHERE active=1;
CREATE INDEX livetv_numbers_seen ON livetv_numbers(seen_ms);
`

func init() {
	sqliteDDL := guideGenerationDDL(false)
	store.Register("livetv", 41, sqliteDDL)
	store.RegisterDialect("livetv", 41, store.Postgres, guideGenerationDDL(true))
}

func guideGenerationDDL(postgres bool) string {
	ddl := guideGenerationSchema
	guideColumns := "guide_id, name, logo, names"
	if postgres {
		guideColumns += ", search_name, search_id, search_names"
	}
	for _, table := range []struct{ name, columns string }{
		{"programmes", "channel_id, start_ms, end_ms, data, title_key"},
		{"guide_channels", guideColumns},
	} {
		physical := "livetv_" + table.name
		ddl += fmt.Sprintf(`
CREATE VIEW livetv_active_%s AS
 SELECT p.source_id, %s FROM %s p
 WHERE NOT EXISTS (SELECT 1 FROM livetv_guide_generations g WHERE g.storage_id=p.source_id)
 AND NOT EXISTS (SELECT 1 FROM livetv_guide_generations g WHERE g.source_id=p.source_id AND g.active=1)
 UNION ALL
 SELECT g.source_id, %s FROM livetv_guide_generations g
 JOIN %s p ON p.source_id=g.storage_id WHERE g.active=1;
`, table.name, table.columns, physical, table.columns, physical)
	}
	return ddl
}

// Use this expression with a source already bound by the caller's query.
// Resolving the partition before a keyed read keeps the existing indexes
// usable for point lookups and batched guide windows.
func guideStorageFor(source string) string {
	return `COALESCE((SELECT storage_id FROM livetv_guide_generations
		WHERE source_id=` + source + ` AND active=1),
		CASE WHEN NOT EXISTS (SELECT 1 FROM livetv_guide_generations WHERE storage_id=` + source + `)
		THEN ` + source + ` END)`
}

func guideStorageParam() string {
	return `(SELECT ` + guideStorageFor("ch.source_id") + ` FROM (SELECT CAST(? AS TEXT) AS source_id) ch)`
}

func currentGuideStorage(ctx context.Context, q store.Querier, source string) (string, error) {
	var id string
	err := q.QueryRowContext(ctx, `SELECT COALESCE(
		(SELECT storage_id FROM livetv_guide_generations WHERE source_id=? AND active=1), ?)`, source, source).Scan(&id)
	return id, err
}

// openGuideStorage returns the partition an import writes, and gives a source
// whose only guide is one that is being removed a new one.
func openGuideStorage(ctx context.Context, tx *sql.Tx, source string) (string, error) {
	id, err := currentGuideStorage(ctx, tx, source)
	if err != nil || id != source {
		return id, err
	}
	var retired bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM livetv_guide_generations WHERE storage_id=?)`, source).Scan(&retired); err != nil || !retired {
		return id, err
	}
	id = "guide-generation:" + randomID()
	_, err = tx.ExecContext(ctx, `INSERT INTO livetv_guide_generations(storage_id,source_id,active) VALUES(?,?,1)`, id, source)
	return id, err
}

// retiredGuides lists a source's unpublished partitions. The caller holds the
// refresh lease, so none belongs to an import that is still writing it.
func (s *Service) retiredGuides(ctx context.Context, source string) (ids []string, err error) {
	rows, err := s.o.DB.QueryContext(ctx, `SELECT storage_id FROM livetv_guide_generations WHERE source_id=? AND active=0`, source)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// deleteGuides removes retired partitions, which no import takes up again. Each
// DELETE uses the source_id index and releases the writer promptly.
func (s *Service) deleteGuides(ctx context.Context, source string, ids []string) error {
	db := s.o.DB
	if len(ids) == 0 {
		return nil
	}
	var exists bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM livetv_sources WHERE id=?)`, source).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		// Keep the retirement markers until the deleted source's watch rows
		// are gone, so a later cleanup can resume after interruption.
		if _, err := deleteGuideImportBatches(ctx, db, "livetv_catchup_watch", "guide_source=?", source); err != nil {
			return err
		}
	}
	for _, id := range ids {
		// The airings go with the whole of livetv_programmes, before this.
		for _, table := range []string{"livetv_guide_channels", "livetv_login_streams"} {
			if _, err := deleteGuideImportBatches(ctx, db, table, "source_id=?", id); err != nil {
				return err
			}
		}
		if _, err := db.ExecContext(ctx, `DELETE FROM livetv_guide_generations WHERE storage_id=? AND active=0`, id); err != nil {
			return err
		}
	}
	return nil
}

func deleteGuideImportBatches(ctx context.Context, db *sql.DB, table, where string, key any) (deleted int64, err error) {
	pace := guideImportPace{bulk: true}
	for {
		limit := pace.rows()
		n, err := pace.exec(ctx, db, limit, `DELETE FROM `+table+` WHERE rowid IN
			(SELECT rowid FROM `+table+` WHERE `+where+` LIMIT ?)`, key, limit)
		if err != nil {
			return deleted, err
		}
		deleted += n
		if n < int64(limit) {
			return deleted, nil
		}
		// Leave the disk and the processor to others for as long.
		select {
		case <-ctx.Done():
			return deleted, ctx.Err()
		case <-time.After(pace.held):
		}
	}
}

func batchValues(tuple string, n int) string {
	return strings.TrimSuffix(strings.Repeat(tuple+",", n), ",")
}

func (p *guideImportPace) exec(ctx context.Context, db *sql.DB, rows int, query string, args ...any) (int64, error) {
	var began time.Time
	var changed int64
	run := store.RunBackgroundTx
	if p.bulk {
		run = store.RunChunkTx
	}
	err := run(ctx, db, func(tx *sql.Tx) error {
		began = time.Now()
		result, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return err
		}
		changed, err = result.RowsAffected()
		return err
	})
	if err == nil {
		p.held = time.Since(began)
		p.observe(rows, p.held)
	}
	return changed, err
}

// sqliteGuideWriter returns the writer of an import's batches and the size of
// the next one, learned from how long the last ones held the writer. Each
// batch is a background writer's turn, so a request's write goes first.
func (s *Service) sqliteGuideWriter(ctx context.Context, sourceID string, rule guideLogRule) (guideImportWriter, func() int) {
	var pace guideImportPace
	var waited time.Duration
	return func(rows int, write func(*sql.Tx) error) error {
		if err := rule.await(ctx, s.o.DB, &waited, &pace); err != nil {
			return err
		}
		var began time.Time
		err := store.RunBackgroundTx(ctx, s.o.DB, func(tx *sql.Tx) error {
			began = time.Now()
			var exists bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM livetv_sources WHERE id=?)`, sourceID).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return core.ErrNotFound
			}
			return write(tx)
		})
		if err == nil && rows > 0 {
			pace.observe(rows, time.Since(began))
		}
		return err
	}, pace.rows
}

// startGuideCleanup asks guideCleanupLoop for a pass if there is an old guide.
func (s *Service) startGuideCleanup() {
	if store.DialectOf(s.o.DB) != store.SQLite {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if lean, err := store.Applied(ctx, s.o.DB, airingsComponent, 1); err != nil || !lean {
		return // an upgrade is not that far; the next minute asks again
	}
	var old bool
	if err := s.o.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM livetv_guide_generations WHERE active=0) OR EXISTS(SELECT 1 FROM livetv_airing_channels WHERE source_id GLOB '`+removedAirings+`*')`).Scan(&old); err == nil && !old {
		return
	}
	select {
	case s.guideCleanupWake <- struct{}{}:
	default: // a pass is asked for already
	}
}

// guideCleanupLoop removes old guides until none is left. It lives as long as
// the service, not as Live TV: whoever removes the last source has no channels
// any more, but still its guides. It holds no refresh lease while it deletes,
// which can take hours after many refreshes of a large guide, and the retired
// partitions stay marked, so a later pass or start goes on where it ended.
func (s *Service) guideCleanupLoop(ctx context.Context) {
	defer close(s.guideCleanupDone)
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.guideCleanupWake:
			s.reclaimIdleGuides(ctx)
		}
	}
}

func (s *Service) cleanupSQLiteImport(ctx context.Context, src Source, pruneNumbers bool) {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := s.pruneSQLiteCatchUpWatch(ctx, src.ID, src.UpdatedAt); err != nil && ctx.Err() == nil {
		s.logger().Warn("could not prune Live TV catch-up state", "source", src.ID, "error", err)
	}
	if pruneNumbers {
		if err := s.pruneImportedNumbers(ctx, src.UpdatedAt); err != nil && ctx.Err() == nil {
			s.logger().Warn("could not clean up old Live TV channel numbers", "source", src.ID, "error", err)
		}
	}
}

// Reclaim work left by a canceled import, process exit, or source deletion.
// Take the same lease as import to learn which partitions are unpublished.
func (s *Service) reclaimIdleGuides(ctx context.Context) {
	if err := s.reclaimRemovedAirings(ctx); err != nil {
		if ctx.Err() == nil {
			s.logger().Warn("could not remove the guide of a deleted Live TV source", "error", err)
		}
		return
	}
	// A partition's marker says which airings of livetv_programmes are not on
	// show, so it stays until that table is empty.
	if done, err := store.Applied(ctx, s.o.DB, programmesRetired, 1); err != nil || !done {
		return
	}
	for ctx.Err() == nil {
		var source string
		err := s.o.DB.QueryRowContext(ctx, `SELECT g.source_id
			FROM livetv_guide_generations g
			WHERE g.active=0 AND NOT EXISTS (
				SELECT 1 FROM livetv_refresh_leases l WHERE l.id=g.source_id AND l.until_ms>?)
			ORDER BY g.source_id LIMIT 1`, s.o.Now().UnixMilli()).Scan(&source)
		if err != nil {
			return
		}
		release, err := s.acquireRefresh(ctx, source)
		if err != nil {
			return
		}
		ids, err := s.retiredGuides(ctx, source)
		release()
		if err == nil {
			err = s.deleteGuides(ctx, source, ids)
		}
		if err != nil {
			if ctx.Err() == nil {
				s.logger().Warn("could not clean up Live TV guide rows", "source", source, "error", err)
			}
			return
		}
	}
}

// reclaimRemovedAirings removes the airings of deleted sources, a channel's
// rows at a time and in short turns.
func (s *Service) reclaimRemovedAirings(ctx context.Context) error {
	for {
		var id int64
		err := s.o.DB.QueryRowContext(ctx, `SELECT id FROM livetv_airing_channels WHERE source_id GLOB '`+removedAirings+`*' LIMIT 1`).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := deleteGuideImportBatches(ctx, s.o.DB, "livetv_airings", "channel=?", id); err != nil {
			return err
		}
		if _, err := s.o.DB.ExecContext(ctx, `DELETE FROM livetv_airing_channels WHERE id=?`, id); err != nil {
			return err
		}
	}
}
