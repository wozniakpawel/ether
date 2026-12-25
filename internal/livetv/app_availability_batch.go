package livetv

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	availabilityViewerBatch = 64
	availabilityGuideBatch  = 128
	availabilityGuideKeys   = 4 * availabilityGuideBatch
	availabilityOrigin      = "live tv app availability"
)

type appAvailabilityBatchKey struct{}

// These inputs belong to one check batch on the availability worker. Individual
// channel admission, virtual schedules, and Home ranking still run per viewer.
type appAvailabilityBatch struct {
	channels   []Channel
	groups     *ownerGroupIndex
	policies   map[int64]string
	at         time.Time
	validUntil time.Time
	lineup     time.Time
	guide      map[guideKey]guideNowNextRows

	// Filled lazily by the worker if at least one viewer reaches Home ranking.
	liveScoresLoaded bool
	liveHistory      map[int64]liveHomeHistory
	liveTrending     map[string]float64
}

// AppAvailabilityMany queues the usual checks for a managed user page. It
// returns the same immediately available flags as AppAvailability.
func (s *Service) AppAvailabilityMany(ctx context.Context, viewers []*core.User) map[int64]bool {
	visible := make(map[int64]bool, len(viewers))
	if len(viewers) == 0 {
		return visible
	}
	inputs, err := s.appAvailabilityInputs(ctx)
	cache := &s.appAvailability
	app := core.LiveApp(ctx)
	for page := range slices.Chunk(viewers, availabilityViewerBatch) {
		var fresh []int64
		cache.mu.Lock()
		for _, viewer := range page {
			if viewer != nil && cache.entries[availabilityAudience(ctx, viewer)] == nil {
				fresh = append(fresh, viewer.ID)
			}
		}
		cache.mu.Unlock()
		var last map[int64]*liveOffer
		if err == nil && inputs.available {
			// Without the saved answers the viewers get those without a memory.
			last, _ = s.loadOffers(ctx, app, fresh)
		}
		cache.mu.Lock()
		var work []appAvailabilityWork
		for _, viewer := range page {
			if viewer == nil {
				continue
			}
			if err != nil || !inputs.available {
				visible[viewer.ID] = inputs.available
				continue
			}
			value, _, _ := s.readAppAvailabilityLocked(viewer, availabilityAudience(ctx, viewer), inputs.revision, last[viewer.ID], func(check appAvailabilityWork) {
				work = append(work, check)
			})
			visible[viewer.ID] = value.visible
		}
		if len(work) > 0 {
			cache.enqueueLocked(func() { s.runAvailabilityBatch(ctx, work) })
		}
		cache.mu.Unlock()
	}
	return visible
}

func (s *Service) runAvailabilityBatch(requester context.Context, work []appAvailabilityWork) {
	var batch *appAvailabilityBatch
	if len(work) > 1 && s.appAvailabilityContext.Err() == nil {
		base := store.CarryQueryStats(perftrace.WithOrigin(s.appAvailabilityContext, availabilityOrigin), requester)
		ctx, cancel := context.WithTimeout(base, 10*time.Second)
		batch = s.loadAppAvailabilityBatch(ctx, work)
		cancel()
	}
	for _, check := range work {
		if batch != nil {
			now := s.o.Now()
			if now.Before(batch.at) || !now.Before(batch.validUntil) || !s.LineupChanged().Equal(batch.lineup) {
				batch = nil
			}
		}
		s.runAvailabilityCheck(requester, check, batch)
	}
}

// Read fresh policies for the queued viewers and use the same lineup epoch for
// the channel snapshot and owner-group index. If a shared read fails, let the
// ordinary checks handle errors independently.
func (s *Service) loadAppAvailabilityBatch(ctx context.Context, work []appAvailabilityWork) *appAvailabilityBatch {
	lineup := s.LineupChanged()
	ids := make([]int64, len(work))
	for i, check := range work {
		ids[i] = check.viewer.ID
	}
	payload, err := json.Marshal(ids)
	if err != nil {
		return nil
	}
	oldGen, groups := s.getOwnerGroupCacheState()
	reader := store.CatalogueReader(ctx, s.o.DB)
	s.policyReads.Add(1)
	rows, err := store.QueryRead(ctx, reader, `WITH wanted(id) AS (`+guideStringSet(s.o.DB)+`)
SELECT CAST(w.id AS BIGINT), COALESCE(p.data,''), e.generation,
 CASE WHEN e.generation=? THEN '' ELSE COALESCE((SELECT data FROM livetv_owner_groups WHERE id=1),'[]') END
FROM wanted w CROSS JOIN livetv_channel_epoch e
LEFT JOIN livetv_policies p ON p.user_id=CAST(w.id AS BIGINT)
WHERE e.id=1`, string(payload), oldGen)
	if err != nil {
		return nil
	}
	defer rows.Close()
	policies := make(map[int64]string, len(ids))
	var epoch int64
	var rawGroups string
	for rows.Next() {
		var id int64
		var raw string
		if err := rows.Scan(&id, &raw, &epoch, &rawGroups); err != nil {
			return nil
		}
		policies[id] = raw
	}
	if rows.Err() != nil || len(policies) == 0 {
		return nil
	}
	channels, err := s.chanSnap.read(ctx, reader, epoch, s.o.DB)
	if err != nil {
		return nil
	}
	if groups == nil || epoch != oldGen {
		groups, err = s.loadOwnerGroupIndex(ctx, epoch, rawGroups)
		if err != nil {
			return nil
		}
		s.setOwnerGroupCacheState(epoch, groups)
	}
	now := s.o.Now()
	batch := &appAvailabilityBatch{channels: channels, groups: groups, policies: policies, at: now, validUntil: now.Add(10 * time.Second), lineup: lineup}
	batch.loadGuide(ctx, s)
	return batch
}

func (b *appAvailabilityBatch) loadGuide(ctx context.Context, s *Service) {
	keys := make([][2]string, 0, min(len(b.channels), availabilityGuideKeys))
	seen := make(map[guideKey]bool)
	for _, channel := range b.channels {
		if !channel.Enabled || channel.Kind == "virtual" {
			continue
		}
		key := guideKey{guideSource(channel), channel.GuideID}
		if seen[key] {
			continue
		}
		seen[key] = true
		keys = append(keys, [2]string{key.source, key.guide})
		if len(keys) == availabilityGuideKeys {
			break
		}
	}
	b.guide = make(map[guideKey]guideNowNextRows, len(keys))
	for chunk := range slices.Chunk(keys, availabilityGuideBatch) {
		rows, err := s.readGuideNowNext(ctx, chunk, b.at, b.at.Add(24*time.Hour))
		if err != nil {
			continue
		}
		for key, row := range rows {
			b.guide[key] = row
			// Later checks must read afresh if a slot starts or finishes
			// while this page is being checked.
			var current, next Programme
			if row.current != nil && decodeAiring(row.current, &current) == nil {
				b.stopAt(current.Start)
				b.stopAt(current.End)
			}
			if row.next != nil && decodeAiring(row.next, &next) == nil {
				b.stopAt(next.Start)
			}
		}
	}
}

func (b *appAvailabilityBatch) stopAt(at time.Time) {
	if at.After(b.at) && at.Before(b.validUntil) {
		b.validUntil = at
	}
}

func (b *appAvailabilityBatch) loadLiveHomeScores(ctx context.Context, s *Service) {
	if b.liveScoresLoaded {
		return
	}
	b.liveScoresLoaded = true
	history, err := s.liveHomeHistories(ctx, slices.Sorted(maps.Keys(b.policies)), b.at)
	if err != nil {
		return
	}
	trending, err := s.liveHomeTrending(ctx, b.at)
	if err == nil {
		b.liveHistory, b.liveTrending = history, trending
	}
}

func (s *Service) availabilityNow(ctx context.Context) time.Time {
	if batch, _ := ctx.Value(appAvailabilityBatchKey{}).(*appAvailabilityBatch); batch != nil {
		return batch.at
	}
	return s.o.Now()
}
