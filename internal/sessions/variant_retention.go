package sessions

import (
	"context"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// The table holds the Part numbers that versions up to 0.4.1 gave out, one row
// for each version of each title that any app ever listed: a crawl of a large
// library left twenty million. Nothing adds to it any more. A configured slot
// has a number that is worked out from its title, a release one of its own
// table, so no number of this one is ever given to another version. A row goes
// when nobody can still know its number.
func init() {
	// variants is not pinned by the upgrade boundary tests. Existing rows
	// count as seen at upgrade, so nothing is pruned for variantRetention.
	const base = `ALTER TABLE variants_ids ADD COLUMN last_seen INTEGER NOT NULL DEFAULT 0;
CREATE INDEX variants_ids_last_seen ON variants_ids(last_seen);
`
	store.Register("variants", 2, base+`UPDATE variants_ids SET last_seen=CAST(strftime('%s','now') AS INTEGER);`)
	store.RegisterDialect("variants", 2, store.Postgres, store.TranslateDDL(base)+`UPDATE variants_ids SET last_seen=CAST(EXTRACT(EPOCH FROM now()) AS BIGINT);`)
	store.Register("variants", 3, `
ALTER TABLE variants_ids ADD COLUMN retired INTEGER NOT NULL DEFAULT 0;
`)
	// Betas marked rows as retired instead of deleting them.
	store.RegisterPostgresIndexDrop("variants", 4, "variants_ids_active_seen")
	store.RegisterDialect("variants", 4, store.SQLite, `DROP INDEX IF EXISTS variants_ids_active_seen;`)
	// A row that is no number keeps the time of the update.
	store.Register("variants", 5, `INSERT INTO variants_ids(media_id,rating_key,release_id,last_seen) VALUES(0,0,'',CAST(strftime('%s','now') AS INTEGER)) ON CONFLICT DO NOTHING;`)
	store.RegisterDialect("variants", 5, store.Postgres, `INSERT INTO variants_ids(media_id,rating_key,release_id,last_seen) VALUES(0,0,'',CAST(EXTRACT(EPOCH FROM now()) AS BIGINT)) ON CONFLICT DO NOTHING;`)
}

const (
	// variantTouchEvery bounds last_seen writes to one per id per day.
	variantTouchEvery = int64(24 * time.Hour / time.Second)
	// variantRetention is how long an id nobody lists or resolves is kept.
	variantRetention = 90 * 24 * time.Hour
	// slotRetention is how long after the update the old number of a fixed slot,
	// nearly all of the rows, still plays. Listings show the one of today from the
	// update on, and the server keeps the old one nowhere: queues, playlists,
	// downloads and resume points name the title. Only a page that was open
	// before the update can still ask for it.
	slotRetention = 3 * 24 * time.Hour
	// variantHandover is how long before its end a release's number is no longer listed.
	// An app that has it from an open page still plays with it meanwhile.
	variantHandover = 7 * 24 * time.Hour
	// variantTouchFlush is how often queued touches are written.
	variantTouchFlush   = time.Minute
	variantWriteTimeout = time.Second
	// maxVariantTouches bounds queued touches; past it a touch is dropped
	// unstamped and the next use retries.
	maxVariantTouches = 8192
	// variantTouchChunk bounds the ids in one statement.
	variantTouchChunk = 200
)

// touchLocked queues a last_seen write for id when its stamp is a day old.
// It never blocks or writes; the caller holds r.mu.
func (r *VariantIDs) touchLocked(id int64) {
	if r.db == nil {
		return
	}
	e, ok := r.byID[id]
	if !ok {
		return
	}
	now := r.now().Unix()
	if now-e.seen < variantTouchEvery {
		return
	}
	if _, queued := r.pending[id]; !queued && len(r.pending) >= maxVariantTouches {
		return
	}
	r.pending[id] = e.ref
	e.seen = now
	r.byID[id] = e
}

// start runs the touch flusher until ctx ends, flushing once more on the way
// out. A registry without a database has nothing to flush.
func (r *VariantIDs) Start(ctx context.Context, wg *sync.WaitGroup) {
	if r == nil || r.db == nil {
		return
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		t := time.NewTicker(variantTouchFlush)
		defer t.Stop()
		defer func() {
			fctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = store.RetryWrite(fctx, variantWriteTimeout, r.Flush)
		}()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				fctx, cancel := context.WithTimeout(ctx, variantWriteTimeout)
				_ = r.Flush(fctx)
				cancel()
			}
		}
	}()
}

type variantRow struct {
	id  int64
	ref VariantRef
}

// flush writes queued touches. A row another node's prune removed while
// this node still serves it is restored, so the table never loses an id a
// registry hands out. Failed writes are queued again.
func (r *VariantIDs) Flush(ctx context.Context) error {
	r.flushMu.Lock()
	defer r.flushMu.Unlock()
	r.mu.Lock()
	rows := make([]variantRow, 0, len(r.pending))
	for id, ref := range r.pending {
		rows = append(rows, variantRow{id: id, ref: ref})
	}
	r.mu.Unlock()
	now := r.now().Unix()
	for i := 0; i < len(rows); i += variantTouchChunk {
		chunk := rows[i:min(i+variantTouchChunk, len(rows))]
		if err := r.writeSeen(ctx, chunk, now); err != nil {
			return err
		}
		r.mu.Lock()
		for _, row := range chunk {
			if r.pending[row.id] == row.ref {
				delete(r.pending, row.id)
			}
		}
		r.mu.Unlock()
	}
	return nil
}

func (r *VariantIDs) writeSeen(ctx context.Context, rows []variantRow, now int64) error {
	marks := strings.TrimSuffix(strings.Repeat("?,", len(rows)), ",")
	upd := make([]any, 0, len(rows)+2)
	upd = append(upd, now, now)
	ins := make([]any, 0, 4*len(rows))
	for _, row := range rows {
		upd = append(upd, row.id)
		ins = append(ins, row.id, int64(row.ref.Key), row.ref.ReleaseID, now)
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE variants_ids SET last_seen=? WHERE last_seen<? AND media_id IN (`+marks+`)`, upd...); err != nil {
		return err
	}
	values := strings.TrimSuffix(strings.Repeat("(?,?,?,?),", len(rows)), ",")
	if _, err := tx.ExecContext(ctx, `INSERT INTO variants_ids(media_id, rating_key, release_id, last_seen) VALUES `+values+` ON CONFLICT DO NOTHING`, ins...); err != nil {
		return err
	}
	return tx.Commit()
}

// Prune deletes the old numbers of slots and IDs unseen for their retention,
// except those in live (ids still held by a play identity: a live or admitting
// session, a pinned version list), which are touched first. It then drops them
// from memory.
func (r *VariantIDs) Prune(ctx context.Context, liveIDs []int64, liveRefs []VariantRef) (int64, error) {
	if r == nil || r.db == nil {
		return 0, nil
	}
	now := r.now()
	// Flush pending touches before pruning. Live mappings may have been
	// evicted, so protect them by their durable IDs or pairs.
	if err := r.Flush(ctx); err != nil {
		return 0, err
	}
	ids := append([]int64(nil), liveIDs...)
	for refs := range store.Chunks(liveRefs, variantTouchChunk) {
		if err := r.readPairs(ctx, refs, func(id int64, _ variantEntry) {
			ids = append(ids, id)
		}); err != nil {
			return 0, err
		}
	}
	for chunk := range store.Chunks(ids, variantTouchChunk) {
		marks := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		args := make([]any, 0, len(chunk)+2)
		args = append(args, now.Unix(), now.Unix())
		for _, id := range chunk {
			args = append(args, id)
		}
		if _, err := r.db.ExecContext(ctx, `UPDATE variants_ids SET last_seen=? WHERE last_seen<? AND media_id IN (`+marks+`)`, args...); err != nil {
			return 0, err
		}
	}
	// Rows written without last_seen (a node still on the previous release
	// during a rolling upgrade) count as seen now.
	if _, err := r.db.ExecContext(ctx, `UPDATE variants_ids SET last_seen=? WHERE last_seen=0`, now.Unix()); err != nil {
		return 0, err
	}
	var early bool
	if err := r.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM variants_ids WHERE media_id=0 AND last_seen>?)`, now.Add(-slotRetention).Unix()).Scan(&early); err != nil || early {
		return 0, err
	}
	n, err := r.deleteUnseen(ctx, now)
	if err != nil {
		return n, err
	}
	return n, r.forgetPruned(ctx, now.Unix())
}

// variantPruneBatch and variantPruneYield keep a pass over millions of rows out
// of everybody's way: short writes with a rest between. One that is cut off goes
// on with the next pass.
const (
	variantPruneBatch = 1000
	variantPruneYield = 5 * time.Millisecond
)

// deleteUnseen walks the rows by number and deletes the slots and what was not
// seen for variantRetention. A row touched since now stays.
func (r *VariantIDs) deleteUnseen(ctx context.Context, now time.Time) (int64, error) {
	if store.SQLiteBackgroundWriter(ctx) {
		ctx = store.BulkMaintenanceWrite(ctx)
	}
	cutoff := now.Add(-variantRetention).Unix()
	var total, seen, last int64
	for {
		rows, err := r.db.QueryContext(ctx, `SELECT media_id,last_seen,rating_key,release_id FROM variants_ids
			WHERE media_id>? ORDER BY media_id LIMIT ?`, last, variantPruneBatch)
		if err != nil {
			return total, err
		}
		read, ids := 0, make([]int64, 0, variantPruneBatch)
		for rows.Next() {
			var ref VariantRef
			if err := rows.Scan(&last, &seen, &ref.Key, &ref.ReleaseID); err != nil {
				rows.Close()
				return total, err
			}
			read++
			if seen < cutoff || seen < now.Unix() && fixedSlot(ref) != 0 {
				ids = append(ids, last)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return total, err
		}
		if len(ids) > 0 {
			wanted, arg := store.IntegerKeyRows(store.DialectOf(r.db), ids)
			// The range and the plus keep the batch to its own rows whatever the
			// planner's statistics say; SQLite's may be from an empty table.
			res, err := r.db.ExecContext(ctx, `DELETE FROM variants_ids WHERE +last_seen<? AND media_id BETWEEN ? AND ? AND media_id IN (`+wanted+`)`, now.Unix(), ids[0], ids[len(ids)-1], arg)
			if err != nil {
				return total, err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return total, err
			}
			total += n
		}
		if read < variantPruneBatch {
			return total, nil
		}
		select {
		case <-ctx.Done():
			return total, ctx.Err()
		case <-time.After(variantPruneYield):
		}
		if err := store.WaitWALBudget(ctx, r.db); err != nil {
			return total, err
		}
	}
}

// forgetPruned drops in-memory ids stale by their own stamp whose row is
// gone. A row that is still there refreshes the stamp instead, and an id used
// since the check stays. Go maps never shrink, so after a large drop the maps
// are rebuilt at their new size.
func (r *VariantIDs) forgetPruned(ctx context.Context, cutoff int64) error {
	r.mu.Lock()
	var stale []int64
	for id, e := range r.byID {
		if e.seen < cutoff {
			stale = append(stale, id)
		}
	}
	size := len(r.byID)
	r.mu.Unlock()
	dropped := 0
	defer func() {
		if dropped == 0 || dropped*4 < size {
			return
		}
		r.mu.Lock()
		// maps.Clone keeps the old capacity; copy into right-sized maps.
		byID := make(map[int64]variantEntry, len(r.byID))
		maps.Copy(byID, r.byID)
		byPair := make(map[VariantRef]int64, len(r.byPair))
		maps.Copy(byPair, r.byPair)
		r.byID, r.byPair = byID, byPair
		r.mu.Unlock()
	}()
	for i := 0; i < len(stale); i += variantTouchChunk {
		chunk := stale[i:min(i+variantTouchChunk, len(stale))]
		args := make([]any, len(chunk))
		for j, id := range chunk {
			args[j] = id
		}
		marks := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		rows, err := r.db.QueryContext(ctx, `SELECT media_id, last_seen FROM variants_ids WHERE media_id IN (`+marks+`)`, args...)
		if err != nil {
			return err
		}
		kept := map[int64]int64{}
		for rows.Next() {
			var id, seen int64
			if err := rows.Scan(&id, &seen); err != nil {
				rows.Close()
				return err
			}
			kept[id] = seen
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		r.mu.Lock()
		for _, id := range chunk {
			e, ok := r.byID[id]
			if !ok || e.seen >= cutoff {
				continue
			}
			if seen, found := kept[id]; found {
				e.seen = max(e.seen, seen)
				r.byID[id] = e
				continue
			}
			delete(r.byID, id)
			dropped++
			if r.byPair[e.ref] == id {
				delete(r.byPair, e.ref)
			}
		}
		r.mu.Unlock()
	}
	return nil
}
