package plex

import (
	"context"
	"database/sql"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

type variantRef struct {
	key       frontend.RatingKey
	releaseID string
}

const maxUnboundVariantParts = 16_384

type variantIDRegistry struct {
	shared frontend.VariantIDs

	mu      sync.Mutex
	unbound map[int64]variantRef
	misses  map[missingVariantPart]struct{}
}

type missingVariantPart struct {
	id  int64
	key frontend.RatingKey
}

func (r *variantIDRegistry) rememberUnbound(ref frontend.VariantRef, id int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.unbound == nil || len(r.unbound) >= maxUnboundVariantParts {
		r.unbound = make(map[int64]variantRef)
	}
	next := variantRef{ref.Key, ref.ReleaseID}
	if prior, exists := r.unbound[id]; exists && prior != next {
		// Defer to the item's issued menu if the hashes collide.
		next = variantRef{}
	}
	r.unbound[id] = next
}

func (r *variantIDRegistry) noteMissingPart(key frontend.RatingKey, id int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	miss := missingVariantPart{id, key}
	if _, seen := r.misses[miss]; seen {
		return false
	}
	if r.misses == nil || len(r.misses) >= maxUnboundVariantParts {
		r.misses = make(map[missingVariantPart]struct{})
	}
	r.misses[miss] = struct{}{}
	return true
}

func newVariantIDRegistry(rt frontend.SessionRuntime, db *sql.DB) *variantIDRegistry {
	return newVariantIDRegistryAt(rt, db, time.Now)
}
func newVariantIDRegistryAt(rt frontend.SessionRuntime, db *sql.DB, now func() time.Time) *variantIDRegistry {
	return &variantIDRegistry{shared: rt.NewVariantIDs(db, now)}
}
func variantHash(key frontend.RatingKey, release string) int64 {
	return frontend.VariantHash(key, release)
}
func (r *variantIDRegistry) idFor(key frontend.RatingKey, release string) int64 {
	return r.shared.IDFor(key, release)
}
func (r *variantIDRegistry) lookup(id int64) (variantRef, bool) {
	if isUnboundVariantPart(id) {
		r.mu.Lock()
		defer r.mu.Unlock()
		ref := r.unbound[id]
		return ref, ref.key != 0
	}
	ref, ok := r.shared.Lookup(id)
	return variantRef{ref.Key, ref.ReleaseID}, ok
}
func (r *variantIDRegistry) start(ctx context.Context, wg *sync.WaitGroup) {
	if r != nil {
		r.shared.Start(ctx, wg)
	}
}
func (r *variantIDRegistry) flush(ctx context.Context) error { return r.shared.Flush(ctx) }
func (r *variantIDRegistry) prune(ctx context.Context, ids []int64, refs []variantRef) (int64, error) {
	if r == nil {
		return 0, nil
	}
	shared := make([]frontend.VariantRef, 0, len(refs))
	for _, ref := range refs {
		shared = append(shared, frontend.VariantRef{Key: ref.key, ReleaseID: ref.releaseID})
	}
	return r.shared.Prune(ctx, ids, shared)
}

// liveVariantIDs lists the Media ids and versions every play identity still
// holds: live and admitting sessions, frozen pre-play flows and the version
// lists recently issued to a client.
func (p *playIdentities) liveVariantIDs() ([]int64, []variantRef) {
	if p == nil {
		return nil, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var ids []int64
	var refs []variantRef
	for k, e := range p.m {
		if e.selected != 0 {
			ids = append(ids, e.selected)
		}
		for id := range e.media {
			ids = append(ids, id)
		}
		for _, v := range e.variants {
			if !v.Auto {
				refs = append(refs, variantRef{key: k.key, releaseID: versionPartIdentity(v)})
			}
		}
	}
	return ids, refs
}

// Prune deletes the handover of a restart after a day and the old numbers of
// versions. A live session or a pinned version list keeps its numbers.
func (s *Server) Prune(ctx context.Context) (int64, error) {
	if s == nil || s.variantIDs == nil {
		return 0, nil
	}
	var removed int64
	if db := s.runtimeDB(); db != nil && s.clusterNode() == nil {
		result, err := db.ExecContext(ctx, `DELETE FROM plex_restart_hls WHERE saved_at<?`, s.now().Add(-24*time.Hour).UnixMilli())
		if err != nil {
			return 0, err
		}
		if removed, err = result.RowsAffected(); err != nil {
			return 0, err
		}
	}
	ids, refs := s.playIDs.liveVariantIDs()
	count, err := s.variantIDs.prune(ctx, ids, refs)
	return removed + count, err
}
