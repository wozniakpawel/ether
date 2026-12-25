package plex

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/writequeue"
)

const (
	shelfPendingLimit = 256 // plus at most one equally bounded active batch
	shelfCoalesce     = 20 * time.Millisecond
	shelfWriteTimeout = time.Second
)

// shelfKeysInOneRow is the member_count of a shelf whose keys are only in keys_json. A
// row for each of them in plex_shelf_members, and two indexes, took twelve times the
// space: three quarters of what the database of a server in use grew by. The rows of
// older shelves are read until they expire.
const shelfKeysInOneRow = -1

type shelfWrite struct {
	generation, scope, path string
	keys                    []frontend.RatingKey
	expires                 int64
	hubID, hubPresentation  string
	hubSection              int
	hubParent               frontend.RatingKey
	hubPublishedAt          int64
}

type publishedShelfScope struct {
	scope, id string
	section   int
	parent    frontend.RatingKey
}
type shelfBatchKey struct{}
type shelfBatch struct{ records map[string]shelfWrite }
type shelfPersistence struct {
	mu          sync.Mutex
	pending     map[string]shelfWrite
	interrupted map[string]shelfWrite
	active      map[string]bool
	wake        chan struct{}
	idle        chan struct{} // closed after the last pending batch finishes, if observed
	commits     atomic.Uint64
	rows        atomic.Uint64
	dropped     atomic.Uint64
}

func (s *Server) stageShelf(ctx context.Context, record shelfWrite) {
	if batch, ok := ctx.Value(shelfBatchKey{}).(*shelfBatch); ok {
		if batch.records == nil {
			batch.records = map[string]shelfWrite{}
		}
		batch.records[record.generation] = record
		return
	}
	s.enqueueShelves(map[string]shelfWrite{record.generation: record})
}

// One screen is offered atomically. Queue admission never waits for SQL or
// capacity: coalesce duplicate identities and drop a new batch on overload.
func (s *Server) enqueueShelves(records map[string]shelfWrite) bool {
	w := s.shelfWriter
	if len(records) == 0 || s.runtimeDB() == nil || w == nil || s.ctx.Err() != nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if s.ctx.Err() != nil {
		return false
	}
	added := 0
	for key := range records {
		if _, ok := w.pending[key]; !ok && !w.active[key] {
			added++
		}
	}
	if len(w.pending)+added > shelfPendingLimit {
		w.dropped.Add(uint64(added))
		s.log.Warn("Plex shelf persistence queue full", "generations", added)
		return false
	}
	for key, record := range records {
		if w.active[key] {
			continue
		}
		if prior, ok := w.pending[key]; !ok || prior.expires < record.expires || prior.hubPublishedAt < record.hubPublishedAt {
			w.pending[key] = record
		}
	}
	if len(w.pending) > 0 {
		select {
		case w.wake <- struct{}{}:
		default:
		}
	}
	return true
}

func (s *Server) writeShelves() {
	defer s.wg.Done()
	w := s.shelfWriter
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-w.wake:
		}
		timer := time.NewTimer(shelfCoalesce)
		select {
		case <-s.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		w.mu.Lock()
		batch := w.pending
		w.pending = map[string]shelfWrite{}
		for key := range batch {
			w.active[key] = true
		}
		select {
		case <-w.wake:
		default:
		}
		w.mu.Unlock()
		if len(batch) == 0 {
			continue
		}
		err := s.retryShelfBatch(s.ctx, batch)
		if err != nil && s.ctx.Err() == nil {
			s.log.Warn("persist shelf batch", "generations", len(batch), "err", err)
		}
		w.mu.Lock()
		if err != nil && s.ctx.Err() != nil {
			w.interrupted = batch
		}
		for key := range batch {
			delete(w.active, key)
		}
		if len(w.pending) == 0 && w.idle != nil {
			close(w.idle)
			w.idle = nil
		}
		w.mu.Unlock()
	}
}

func (s *Server) retryShelfBatch(ctx context.Context, batch map[string]shelfWrite) error {
	return writequeue.Retry(ctx, shelfWriteTimeout, func(attempt context.Context) error {
		return s.persistShelfBatch(attempt, batch)
	})
}

// The worker has stopped before the server hands its active and queued
// batches over to the shutdown drain.
func (s *Server) drainShelves() {
	w := s.shelfWriter
	if w == nil {
		return
	}
	w.mu.Lock()
	interrupted, pending := w.interrupted, w.pending
	w.interrupted, w.pending = nil, nil
	w.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var err error
	for _, batch := range []map[string]shelfWrite{interrupted, pending} {
		if len(batch) != 0 {
			err = errors.Join(err, s.retryShelfBatch(ctx, batch))
		}
	}
	if err != nil {
		s.log.Warn("Plex shelves still pending at shutdown", "err", err)
	}
}

// Expire durable and resident cuts together when the writer has work.
func expireShelves(ctx context.Context, tx *sql.Tx, cutoff int64) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM plex_shelf_generations WHERE expires_at<?`, cutoff)
	return err
}

// sweepShelves also allows an explicit expiry pass without publishing a row.
func (s *Server) sweepShelves() {
	db := s.runtimeDB()
	if db == nil {
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, shelfWriteTimeout)
	defer cancel()
	cutoff := s.now().Unix()
	tx, err := db.BeginTx(ctx, nil)
	if err == nil {
		defer tx.Rollback()
		if err = expireShelves(ctx, tx, cutoff); err == nil {
			err = tx.Commit()
		}
	}
	if err != nil {
		if s.ctx.Err() == nil {
			s.log.Warn("expire Plex shelves", "err", err)
		}
		return
	}
	s.expireShelfCache(cutoff)
}

func (s *Server) expireShelfCache(cutoff int64) {
	s.shelfMu.Lock()
	defer s.shelfMu.Unlock()
	for key, generation := range s.shelfGenerations {
		if generation.expires < cutoff {
			s.shelfBytes -= generation.bytes
			delete(s.shelfGenerations, key)
		}
	}
	for key, cut := range s.shelfCuts {
		if _, ok := s.shelfGenerations[cut.generation]; !ok {
			delete(s.shelfCuts, key)
		}
	}
}

func (s *Server) noteShelfPersistence(record shelfWrite, expires int64) {
	s.shelfMu.Lock()
	if g, ok := s.shelfGenerations[record.generation]; ok {
		g.persisted = true
		g.expires = expires
		s.shelfGenerations[record.generation] = g
	}
	s.shelfMu.Unlock()
}

// Read first: after a restart or eviction, an unknown local generation can
// already exist in the shared store. Such a batch must not acquire the writer.
func (s *Server) persistShelfBatch(ctx context.Context, batch map[string]shelfWrite) error {
	if len(batch) == 0 {
		return nil
	}
	cutoff := s.now().Unix()
	args := make([]any, 0, len(batch)+2)
	args = append(args, cutoff, cutoff)
	for key := range batch {
		args = append(args, key)
	}
	type storedGeneration struct {
		expires, publishedAt, newestAt int64
	}
	existing := map[string]int64{}
	stored := map[string]storedGeneration{}
	rows, err := s.runtimeDB().QueryContext(ctx, `
SELECT g.generation,g.expires_at,g.hub_published_at,COALESCE((
 SELECT MAX(h.hub_published_at) FROM plex_shelf_generations h
 WHERE h.hub_id<>'' AND h.scope=g.scope AND h.hub_id=g.hub_id AND h.hub_section=g.hub_section
 AND h.hub_parent=g.hub_parent AND h.expires_at>=?
),g.hub_published_at)
FROM plex_shelf_generations g WHERE g.expires_at>=? AND g.generation IN (`+strings.TrimSuffix(strings.Repeat("?,", len(batch)), ",")+`)`, args...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var key string
		var entry storedGeneration
		if err := rows.Scan(&key, &entry.expires, &entry.publishedAt, &entry.newestAt); err != nil {
			rows.Close()
			return err
		}
		stored[key] = entry
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	work := make([]shelfWrite, 0, len(batch))
	hasGenerated := false
	for key, record := range batch {
		if entry, ok := stored[key]; ok {
			// Returning to a retained cut promotes it without copying any
			// ordinals. Repeated reads of the newest cut do no writer work.
			if record.hubID == "" || entry.publishedAt == entry.newestAt || record.hubPublishedAt <= entry.newestAt {
				s.noteShelfPersistence(record, entry.expires)
				continue
			}
		}
		work = append(work, record)
		hasGenerated = hasGenerated || record.hubID != ""
	}
	if len(work) == 0 {
		return nil
	}
	tx, err := s.runtimeDB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Serialize PostgreSQL publishers so a prune sees the generations
	// committed by another node. SQLite already serializes write transactions.
	if hasGenerated && frontend.PostgresDatabase(s.runtimeDB()) {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended(CAST(? AS TEXT), 0))`, "ether:plex-generated-shelves"); err != nil {
			return err
		}
	}
	if err := expireShelves(ctx, tx, cutoff); err != nil {
		return err
	}
	slices.SortFunc(work, func(a, b shelfWrite) int { return cmp.Compare(a.hubPublishedAt, b.hubPublishedAt) })
	generated := map[publishedShelfScope]struct{}{}
	var changed uint64
	for _, record := range work {
		data, err := json.Marshal(record.keys)
		if err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO plex_shelf_generations
 (generation,scope,path,keys_json,expires_at,member_count,hub_id,hub_section,hub_parent,hub_published_at,hub_presentation)
 VALUES(?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(generation) DO NOTHING`,
			record.generation, record.scope, record.path, string(data), record.expires, shelfKeysInOneRow,
			record.hubID, record.hubSection, record.hubParent, record.hubPublishedAt, record.hubPresentation)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			if record.hubID != "" {
				updated, err := tx.ExecContext(ctx, `UPDATE plex_shelf_generations
 SET hub_published_at=?, expires_at=? WHERE generation=? AND EXISTS (
 SELECT MAX(other.hub_published_at) FROM plex_shelf_generations other
 WHERE other.hub_id<>'' AND other.scope=? AND other.hub_id=? AND other.hub_section=? AND other.hub_parent=?
 HAVING MAX(other.hub_published_at)>plex_shelf_generations.hub_published_at AND MAX(other.hub_published_at)<?
 )`, record.hubPublishedAt, record.expires, record.generation, record.scope, record.hubID,
					record.hubSection, record.hubParent, record.hubPublishedAt)
				if err != nil {
					return err
				}
				if promoted, err := updated.RowsAffected(); err != nil {
					return err
				} else if promoted > 0 {
					generated[publishedShelfScope{record.scope, record.hubID, record.hubSection, record.hubParent}] = struct{}{}
				}
			}
			if err := tx.QueryRowContext(ctx, `SELECT expires_at FROM plex_shelf_generations WHERE generation=?`, record.generation).Scan(&record.expires); err != nil {
				return err
			}
		}
		if n > 0 && record.hubID != "" {
			generated[publishedShelfScope{record.scope, record.hubID, record.hubSection, record.hubParent}] = struct{}{}
		}
		existing[record.generation] = record.expires
		changed += uint64(n)
	}
	for hub := range generated {
		rows, err := tx.QueryContext(ctx, `DELETE FROM plex_shelf_generations
 WHERE scope=? AND hub_id=? AND hub_id<>'' AND hub_section=? AND hub_parent=?
 AND generation NOT IN (
  SELECT generation FROM plex_shelf_generations
  WHERE scope=? AND hub_id=? AND hub_id<>'' AND hub_section=? AND hub_parent=?
  ORDER BY hub_published_at DESC,generation DESC LIMIT 2
 ) RETURNING generation`, hub.scope, hub.id, hub.section, hub.parent, hub.scope, hub.id, hub.section, hub.parent)
		if err != nil {
			return err
		}
		for rows.Next() {
			var generation string
			if err := rows.Scan(&generation); err != nil {
				rows.Close()
				return err
			}
			delete(existing, generation)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.expireShelfCache(cutoff)
	s.shelfWriter.commits.Add(1)
	s.shelfWriter.rows.Add(changed)
	for _, record := range work {
		if expires, ok := existing[record.generation]; ok {
			s.noteShelfPersistence(record, expires)
		}
	}
	return nil
}
