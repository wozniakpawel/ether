package livetv

import (
	"context"
	"time"
)

func (s *Service) refreshDemandedTimelineGuide(ctx context.Context) error {
	return s.buildTimelineGuide(ctx, true)
}

func (s *Service) buildTimelineGuide(ctx context.Context, demandedOnly bool) error {
	if err := s.virtualGuide.build.acquire(ctx); err != nil {
		return err
	}
	defer s.virtualGuide.build.release()
	var epoch int64
	if err := s.o.DB.QueryRowContext(ctx, `SELECT generation FROM livetv_channel_epoch WHERE id=1`).Scan(&epoch); err != nil {
		return err
	}
	now := s.o.Now()
	var channels []Channel
	var err error
	if demandedOnly {
		channels, err = s.demandedChannels(ctx, now, true)
	} else {
		channels, _, err = s.channelSnapshot(ctx)
	}
	if err != nil {
		return err
	}
	s.virtualGuide.mu.Lock()
	if epoch > s.virtualGuide.epoch {
		s.virtualGuide.epoch = epoch
	}
	revision := s.virtualGuide.revision
	s.virtualGuide.mu.Unlock()
	return s.refreshTimelineSnapshots(ctx, channels, now, epoch, revision)
}

// Timeline warming follows the regular guide refresh.
// One worker and the existing compact compile cache bound transient expansion;
// timeline reads only slice these tables and never expand a schedule.
func (s *Service) refreshTimelineSnapshots(ctx context.Context, channels []Channel, now time.Time, epoch int64, revision uint64) error {
	compiled := &guideCompileCache{}
	seen := map[string]bool{}
	for _, c := range channels {
		if c.Kind != "virtual" || c.Personal != nil {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		seen[c.ID] = true
		s.ensureChannelReels(ctx, c)
		var err error
		if c.lengths, err = s.channelLengths(ctx, c.ID, epoch); err != nil {
			return err
		}
		recipe := compiled.fingerprint(s, c, revision, now)
		s.virtualGuide.mu.RLock()
		prior := s.virtualGuide.timeline[c.ID]
		s.virtualGuide.mu.RUnlock()
		var entry *virtualGuideSnapshot
		if prior != nil && prior.recipe == recipe && !now.Before(prior.built) && !prior.until.Before(now.Add(28*24*time.Hour)) {
			updated := *prior
			updated.channel = c
			updated.playbackChannel = refreshSnapshotMetadata(prior.playbackChannel, c)
			entry = &updated
			if shareableGuide(c) {
				compiled.remember(recipe, entry)
			}
		} else {
			entry, err = s.buildVirtualSnapshot(ctx, c, now, revision, compiled, true)
			if err != nil {
				return err
			}
		}
		published := *entry
		published.epoch = epoch
		s.virtualGuide.mu.Lock()
		if s.virtualGuide.timeline == nil {
			s.virtualGuide.timeline = map[string]*virtualGuideSnapshot{}
		}
		s.virtualGuide.timeline[c.ID] = &published
		s.virtualGuide.mu.Unlock()
	}
	s.virtualGuide.mu.Lock()
	for id := range s.virtualGuide.timeline {
		if !seen[id] {
			delete(s.virtualGuide.timeline, id)
		}
	}
	s.virtualGuide.mu.Unlock()
	return nil
}
