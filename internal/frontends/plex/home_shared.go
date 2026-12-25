package plex

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/homefilter"
	"github.com/braedonsaunders/ether/internal/frontend/kit/lru"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
)

func (s *Server) homeDiscovery(ctx context.Context, pr *Request, count int) ([]frontend.Hub, *homefilter.Snapshot) {
	filter := &homefilter.Snapshot{}
	ctx = homefilter.With(ctx, filter)
	vis := s.visibilityCtx(ctx)
	// The caller attributes candidates to each authorized library block.
	vis.SectionFor = nil
	specs := s.discoveryHubsFor(ctx, pr, count, false, vis)
	rows := make([]frontend.Hub, 0, len(specs))
	for _, spec := range specs {
		rows = append(rows, spec.Hub)
	}
	return rows, filter
}

// A hub page still needs the complete candidate selection for cross-row
// deduplication. Concurrent pages can share that selection, then each applies
// current visibility and produces its own wire response.
type hubCandidateKey struct {
	scope, viewerRevision, client, session, kind string
	hard                                         homeStamp
	soft                                         string
	section, count                               int
}

type hubCandidateResult struct {
	hubs []hubSpec
	work *frontend.HomeWork
}

type hubCandidateSnapshot struct {
	hubs  []hubSpec
	until time.Time
	bytes int64
	// work records which inputs were still being prepared. Such a set
	// is reused only under the home-work epoch it was built in.
	work  *frontend.HomeWork
	epoch uint64
}

func (s *Server) sharedHubCandidates(ctx context.Context, pr *Request, section, count int, kind string, load func(context.Context) ([]hubSpec, error)) ([]hubSpec, error) {
	if pr.User == nil || pr.ClientID == "" {
		return load(ctx)
	}
	rev, supported, err := s.homeRevision(ctx, pr.User)
	if err != nil || !supported {
		return load(ctx)
	}
	hard, soft := s.homeStamps(ctx, pr, rev, "hubs")
	key := hubCandidateKey{
		scope: s.shelfScopeHash(pr, rev), viewerRevision: rev.MembershipStamp(), client: pr.ClientID, session: pr.SessionID,
		// The hard stamp includes the shared RecommendationRevision.
		hard: hard, soft: soft, section: section, count: count, kind: kind,
	}
	shared, err := s.hubCandidates.Do(ctx, key, func(ctx context.Context) (hubCandidateResult, error) {
		s.homeSharedMu.Lock()
		if s.hubCandidateCache == nil {
			s.hubCandidateCache = lru.New(lru.Options[hubCandidateKey, hubCandidateSnapshot]{
				MaxEntries: 16, MaxCost: 8 << 20,
				Cost: func(_ hubCandidateKey, v hubCandidateSnapshot) int64 { return v.bytes },
			})
		}
		entry, hit := s.hubCandidateCache.Get(key)
		s.homeSharedMu.Unlock()
		if hit && time.Now().Before(entry.until) && (!entry.work.Pending() || entry.epoch == frontend.HomeWorkEpoch()) {
			return hubCandidateResult{hubs: entry.hubs, work: entry.work}, nil
		}

		var work frontend.HomeWork
		epoch := frontend.HomeWorkEpochFor(ctx)
		hubs, err := load(work.Observe(ctx))
		result := hubCandidateResult{hubs: hubs, work: &work}
		if err == nil && ctx.Err() == nil && len(hubs) > 0 {
			// The viewer limit can make a fan-out arrive in waves. Keep
			// just enough of the completed candidate set for the next wave.
			if wire, encodeErr := json.Marshal(hubs); encodeErr == nil && len(wire) <= 1<<20 {
				s.homeSharedMu.Lock()
				s.hubCandidateCache.Add(key, hubCandidateSnapshot{
					hubs: hubs, until: time.Now().Add(2 * time.Second), bytes: int64(len(wire)),
					work: result.work, epoch: epoch,
				})
				s.homeSharedMu.Unlock()
			}
		}
		return result, err
	})
	if shared.work != nil && shared.work.Pending() {
		shared.work.Report(ctx)
		responseexpiry.From(ctx).MarkPartial()
	}
	// Each caller gets its own slices for policy projection and painting.
	hubs := slices.Clone(shared.hubs)
	for i := range hubs {
		hubs[i].Items = slices.Clone(hubs[i].Items)
		hubs[i].Backfill = slices.Clone(hubs[i].Backfill)
		hubs[i].Collections = slices.Clone(hubs[i].Collections)
	}
	return hubs, err
}

func (s *Server) sharedRecommendationCandidates(ctx context.Context, pr *Request, sec Section, count int, scoped bool) ([]hubSpec, error) {
	kind := "recommendations"
	if scoped {
		kind = "scoped-recommendations"
	}
	return s.sharedHubCandidates(ctx, pr, sec.ID, count, kind, func(ctx context.Context) ([]hubSpec, error) {
		hc := s.hubContext(pr, sec.ID)
		hc.HomeScoped = scoped
		var hubs []frontend.Hub
		var err error
		if sec.ID == 0 {
			hubs, err = s.recommendHome(ctx, pr, hc, count)
		} else {
			hubs, err = s.recommendSectionFor(ctx, pr, sec, hc, count)
		}
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		out := make([]hubSpec, len(hubs))
		for j, hub := range hubs {
			out[j] = hubSpec{Hub: hub}
		}
		return out, nil
	})
}
