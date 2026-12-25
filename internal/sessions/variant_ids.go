package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/partids"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("variants", 1, `
CREATE TABLE variants_ids (
  media_id INTEGER PRIMARY KEY,
  rating_key INTEGER NOT NULL,
  release_id TEXT NOT NULL
);
CREATE UNIQUE INDEX variants_ids_pair ON variants_ids(rating_key, release_id);`)
}

const (
	variantIDBase  = frontend.VariantIDBase
	variantIDSpace = frontend.VariantIDSpace

	maxVariantIDs = 200_000
)

// ---------------------------------------------------------------------------
// Variant Media/Part ids

// variantEntry is a registry id's mapping and its last_seen as last read
// or touched (Unix seconds; see variants_retention.go).
type variantEntry struct {
	ref  VariantRef
	seen int64
}

type VariantIDs struct {
	mu     sync.Mutex
	db     *sql.DB
	byID   map[int64]variantEntry
	byPair map[VariantRef]int64
	// pending holds ids whose last_seen write is queued for the flusher.
	pending map[int64]VariantRef
	flushMu sync.Mutex
	now     func() time.Time
}

func NewVariantIDs(db *sql.DB, now func() time.Time) *VariantIDs {
	if now == nil {
		now = time.Now
	}
	r := &VariantIDs{db: db, byID: map[int64]variantEntry{}, byPair: map[VariantRef]int64{}, pending: map[int64]VariantRef{}, now: now}
	return r
}

// Persisted mappings are fetched by indexed key on demand. Browsing one
// page must never load the registry for the entire library.
func (r *VariantIDs) loadIDLocked(id int64) {
	if _, ok := r.byID[id]; ok || r.db == nil {
		return
	}
	if ref, ok := r.pending[id]; ok {
		r.cacheLocked(id, variantEntry{ref: ref, seen: r.now().Unix()})
		return
	}
	var rk, seen int64
	var release string
	if err := r.db.QueryRow(`SELECT rating_key,release_id,last_seen FROM variants_ids WHERE media_id=?`, id).Scan(&rk, &release, &seen); err == nil {
		ref := VariantRef{Key: core.RatingKey(rk), ReleaseID: release}
		r.cacheLocked(id, variantEntry{ref: ref, seen: seen})
	}
}

// VariantHash lives in internal/frontend (host_sessions_experience.go).
var VariantHash = frontend.VariantHash

// cacheLocked bounds both indexes, including when a reverse lookup loads an
// entry. Pending touches retain their own references across generations.
func (r *VariantIDs) cacheLocked(id int64, entry variantEntry) {
	if len(r.byID) >= maxVariantIDs {
		r.byID = make(map[int64]variantEntry)
		r.byPair = make(map[VariantRef]int64)
	}
	if old, ok := r.byID[id]; ok && old.ref != entry.ref {
		delete(r.byPair, old.ref)
	}
	if old, ok := r.byPair[entry.ref]; ok && old != id {
		delete(r.byID, old)
	}
	r.byID[id] = entry
	r.byPair[entry.ref] = id
}

// isVariantID reports whether id is in the block VariantHash and
// nextVariantID assign from.
func isVariantID(id int64) bool {
	return id > variantIDBase && id <= variantIDBase+variantIDSpace
}

func nextVariantID(id int64) int64 {
	if id >= variantIDBase+variantIDSpace {
		return variantIDBase + 1
	}
	return id + 1
}

// IDFor returns the stable Media/Part id of a non-Auto variant, or zero
// when the durable registry is unavailable.
func (r *VariantIDs) IDFor(key core.RatingKey, releaseID string) int64 {
	ref := VariantRef{Key: key, ReleaseID: releaseID}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ids, err := r.idsFor(ctx, []VariantRef{ref}, true)
	if err != nil || r.Flush(ctx) != nil {
		return 0
	}
	return ids[ref]
}

// ReadIDs resolves published release bindings and fixed configured slots.
func (r *VariantIDs) ReadIDs(ctx context.Context, refs []VariantRef) (map[VariantRef]int64, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	if r.db == nil {
		return r.idsFor(ctx, refs, false)
	}
	type lookup struct {
		Key      int64   `json:"k"`
		Selector string  `json:"s"`
		Release  *string `json:"r"`
		Ordinal  int64   `json:"o"`
		Ending   int64   `json:"e"`
	}
	// A release's number whose row goes soon is not listed any more.
	ending := r.now().Add(variantHandover - variantRetention).Unix()
	wanted := make([]lookup, len(refs))
	anchors := false
	for i, ref := range refs {
		item := lookup{Key: int64(ref.Key), Selector: ref.ReleaseID}
		item.Ordinal = fixedSlot(ref)
		if item.Ordinal != 0 {
			anchors = true
		} else {
			item.Ending = ending
		}
		if !core.IsExplicitVersionSlotSelector(ref.ReleaseID) {
			raw := strings.TrimPrefix(ref.ReleaseID, partids.ReleaseChoicePrefix)
			item.Release = &raw
		}
		wanted[i] = item
	}
	data, err := json.Marshal(wanted)
	if err != nil {
		return nil, err
	}
	source := `SELECT json_extract(value,'$.k'),json_extract(value,'$.s'),
		json_extract(value,'$.r'),json_extract(value,'$.o'),json_extract(value,'$.e') FROM json_each(?)`
	// Registries used without a catalogue can still read issued IDs. A slot
	// has its old number only while its title has no anchor yet, which the
	// backfill after an update gives it.
	anchorColumn, anchorJoin, hasAnchor, unanchored := "CAST(NULL AS BIGINT)", "", "", ""
	if anchors {
		anchorColumn, hasAnchor, unanchored = "a.id", " OR a.id IS NOT NULL", " AND a.id IS NULL"
		anchorJoin = `LEFT JOIN catalog_plex_part_anchors a ON w.ordinal<>0 AND a.rating_key=w.key
		`
	}
	bindings := `LEFT JOIN variants_ids v ON v.rating_key=w.key AND v.release_id=w.selector AND NOT (v.last_seen BETWEEN 1 AND w.ending)` + unanchored + `
		LEFT JOIN plex_release_parts p ON v.media_id IS NULL AND p.rating_key=w.key AND p.release_id=w.raw_id`
	postgres := store.DialectOf(r.db) == store.Postgres
	if postgres {
		source = `SELECT k,s,r,o,e FROM jsonb_to_recordset(CAST(? AS JSONB)) AS item(k BIGINT,s TEXT,r TEXT,o BIGINT,e BIGINT)`
		// Keep the unique-key lookups driven by the requested Parts. OFFSET 0
		// prevents PostgreSQL from flattening them into joins that can scan
		// unrelated bindings. Test the fallback condition inside each lookup.
		bindings = `LEFT JOIN LATERAL (
			SELECT media_id FROM variants_ids WHERE rating_key=w.key AND release_id=w.selector AND NOT (last_seen BETWEEN 1 AND w.ending)` + unanchored + ` OFFSET 0
		) v ON TRUE
		LEFT JOIN LATERAL (
			SELECT id FROM plex_release_parts
			WHERE v.media_id IS NULL AND rating_key=w.key AND release_id=w.raw_id OFFSET 0
		) p ON TRUE`
		if anchors {
			anchorJoin = `LEFT JOIN LATERAL (
			SELECT id FROM catalog_plex_part_anchors WHERE w.ordinal<>0 AND rating_key=w.key OFFSET 0
		) a ON TRUE
		`
		}
	}
	rows, err := r.db.QueryContext(ctx, `WITH wanted(key,selector,raw_id,ordinal,ending) AS (`+source+`)
		SELECT w.key,w.selector,w.raw_id,w.ordinal,v.media_id,p.id,`+anchorColumn+` FROM wanted w
		`+anchorJoin+bindings+`
		WHERE v.media_id IS NOT NULL OR p.id IS NOT NULL`+hasAnchor, string(data))
	if err != nil {
		return nil, fmt.Errorf("read Plex Parts: %w", err)
	}
	defer rows.Close()
	out := make(map[VariantRef]int64, len(refs))
	for rows.Next() {
		var ref VariantRef
		var release sql.NullString
		var ordinal int64
		var issued, stored, anchor sql.NullInt64
		if err := rows.Scan(&ref.Key, &ref.ReleaseID, &release, &ordinal, &issued, &stored, &anchor); err != nil {
			return nil, err
		}
		if issued.Valid {
			out[ref] = issued.Int64
			continue
		}
		if stored.Valid {
			if id := partids.EncodeRelease(stored.Int64, release.String != ref.ReleaseID); id != 0 {
				out[ref] = id
				continue
			}
		}
		if anchor.Valid && anchor.Int64 < core.ConfiguredVersionPartEnd/core.ConfiguredVersionPartStride {
			out[ref] = anchor.Int64*core.ConfiguredVersionPartStride + ordinal
		}
	}
	return out, rows.Err()
}

func (r *VariantIDs) IDsFor(ctx context.Context, refs []VariantRef) (map[VariantRef]int64, error) {
	if r.db == nil {
		return r.idsFor(ctx, refs, false)
	}
	known, err := r.ReadIDs(ctx, refs)
	if err != nil {
		return nil, err
	}
	if len(known) == len(refs) {
		return known, nil
	}
	missing := make([]VariantRef, 0, len(refs)-len(known))
	for _, ref := range refs {
		if _, ok := known[ref]; !ok {
			missing = append(missing, ref)
		}
	}
	if len(missing) == 0 {
		return known, nil
	}
	ids, err := r.idsFor(ctx, missing, false)
	if err != nil {
		return nil, err
	}
	maps.Copy(known, ids)
	return known, nil
}

func (r *VariantIDs) idsFor(ctx context.Context, refs []VariantRef, admitting bool) (map[VariantRef]int64, error) {
	if core.DetailEnrichment(ctx) {
		// A different request can hold the allocation lock through a DB write.
		// An optional shelf can be omitted when the registry is busy.
		if !r.mu.TryLock() {
			return nil, core.ErrNotAvailable
		}
	} else {
		r.mu.Lock()
	}
	defer r.mu.Unlock()
	out := make(map[VariantRef]int64, len(refs))
	if r.db == nil {
		for _, ref := range refs {
			if _, ok := out[ref]; ok {
				continue
			}
			id, ok := r.byPair[ref]
			if !ok {
				id = VariantHash(ref.Key, ref.ReleaseID)
				for {
					if _, occupied := r.byID[id]; !occupied {
						break
					}
					id = nextVariantID(id)
				}
				r.cacheLocked(id, variantEntry{ref: ref})
			}
			out[ref] = id
		}
		return out, nil
	}
	missing := make(map[VariantRef]int64)
	for _, ref := range refs {
		if id, ok := r.byPair[ref]; ok {
			out[ref] = id
			if admitting {
				r.touchLocked(id)
			}
		} else {
			missing[ref] = VariantHash(ref.Key, ref.ReleaseID)
		}
	}
	for len(missing) > 0 {
		batch := make([]VariantRef, 0, variantTouchChunk)
		for ref := range missing {
			batch = append(batch, ref)
			if len(batch) == cap(batch) {
				break
			}
		}
		read := func() error {
			return r.readPairs(ctx, batch, func(id int64, e variantEntry) {
				r.cacheLocked(id, e)
				out[e.ref] = id
				delete(missing, e.ref)
				if admitting {
					r.touchLocked(id)
				}
			})
		}
		if err := read(); err != nil {
			return nil, err
		}
		args := make([]any, 0, 4*len(batch))
		pending := batch[:0]
		seen := r.now().Unix()
		for _, ref := range batch {
			if id, ok := missing[ref]; ok {
				args = append(args, id, int64(ref.Key), ref.ReleaseID, seen)
				pending = append(pending, ref)
			}
		}
		batch = pending
		if len(batch) == 0 {
			continue
		}
		values := strings.TrimSuffix(strings.Repeat("(?,?,?,?),", len(batch)), ",")
		inserted, err := r.db.ExecContext(ctx, `INSERT INTO variants_ids(media_id,rating_key,release_id,last_seen) VALUES `+values+` ON CONFLICT DO NOTHING`, args...)
		if err != nil {
			return nil, err
		}
		if n, err := inserted.RowsAffected(); err == nil && n == int64(len(batch)) {
			// Every proposed mapping was inserted. Look up the durable winner
			// only if a concurrent writer or an ID collision rejected a row.
			for _, ref := range batch {
				id := missing[ref]
				r.cacheLocked(id, variantEntry{ref: ref, seen: seen})
				out[ref] = id
				delete(missing, ref)
			}
			continue
		}
		if err := read(); err != nil {
			return nil, err
		}
		for _, ref := range batch {
			if id, ok := missing[ref]; ok {
				missing[ref] = nextVariantID(id)
			}
		}
	}
	return out, nil
}

func (r *VariantIDs) readPairs(ctx context.Context, refs []VariantRef, visit func(int64, variantEntry)) error {
	if len(refs) == 0 {
		return nil
	}
	rows, err := r.queryPairs(ctx, refs)
	if err != nil {
		return fmt.Errorf("read variant IDs: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var e variantEntry
		if err := rows.Scan(&id, &e.ref.Key, &e.ref.ReleaseID, &e.seen); err != nil {
			return err
		}
		visit(id, e)
	}
	return rows.Err()
}

// queryPairs builds a bounded indexed join using one parameter on both stores.
func (r *VariantIDs) queryPairs(ctx context.Context, refs []VariantRef) (*sql.Rows, error) {
	type pair struct {
		Key     int64  `json:"rating_key"`
		Release string `json:"release_id"`
	}
	keys := make([]pair, len(refs))
	for i, ref := range refs {
		keys[i] = pair{Key: int64(ref.Key), Release: ref.ReleaseID}
	}
	encoded, err := json.Marshal(keys)
	if err != nil {
		return nil, err
	}
	requested := `SELECT CAST(json_extract(value,'$.rating_key') AS BIGINT),json_extract(value,'$.release_id') FROM json_each(?)`
	join := `JOIN variants_ids v ON v.rating_key=w.rating_key AND v.release_id=w.release_id`
	if store.DialectOf(r.db) == store.Postgres {
		requested = `SELECT rating_key,release_id FROM jsonb_to_recordset(CAST(? AS JSONB)) AS k(rating_key BIGINT,release_id TEXT)`
		join = `CROSS JOIN LATERAL (
			SELECT media_id,rating_key,release_id,last_seen FROM variants_ids
			WHERE rating_key=w.rating_key AND release_id=w.release_id OFFSET 0
		) v`
	}
	return r.db.QueryContext(ctx, `WITH wanted(rating_key,release_id) AS (`+requested+`)
		SELECT v.media_id,v.rating_key,v.release_id,v.last_seen FROM wanted w `+join, string(encoded))
}

func (r *VariantIDs) Lookup(id int64) (VariantRef, bool) {
	if partids.IsReleasePart(id) {
		ctx, cancel := context.WithTimeout(context.Background(), variantWriteTimeout)
		defer cancel()
		key, release, ok := partids.LookupRelease(ctx, r.db, id)
		return VariantRef{Key: key, ReleaseID: release}, ok
	}
	if core.IsConfiguredVersionPartID(id) {
		return configuredPartRef(r.db, id)
	}
	if !isVariantID(id) {
		// Every registry id is a VariantHash, probed forward within the
		// variant block. A rating key or other id outside it is never one,
		// so a Plex metadata batch does not read the registry once per key.
		return VariantRef{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.loadIDLocked(id)
	e, ok := r.byID[id]
	return e.ref, ok
}

type VariantRef = frontend.VariantRef
