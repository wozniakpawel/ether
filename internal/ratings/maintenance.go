package ratings

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Bound each maintenance run so other tasks get a turn. Provider responses
// control daily limits and backoff separately.
const (
	backfillEvery = 10 * time.Minute
	backfillBatch = 4
	backfillScan  = 200
	// Row traffic shares only this many slots with direct title requests.
	visibleQueueLimit = 4
)

type queueRetry struct {
	source sourceFingerprint
	until  time.Time
}

type maintenanceLookup struct{}

// RefreshMissing refreshes one batch within the caller's maintenance context.
// A title whose reply is unusable is passed over until the scan comes round
// again; the run fails only if no title got an answer. Any other failure ends
// the run and leaves the title next in line for the next tick.
func (s *Service) RefreshMissing(ctx context.Context) error {
	var unusable error
	answered := false
	err := s.backfill(ctx, func(t core.Title) (bool, error) {
		_, err := s.Refresh(context.WithValue(ctx, maintenanceLookup{}, true), &t)
		var failure *ProviderError
		if ctx.Err() == nil && errors.As(err, &failure) && failure.Code == ProviderUnavailable {
			s.o.Log.Warn("ratings lookup failed", "title", int64(t.Key), "imdb", t.IDs.IMDB, "tmdb", t.IDs.TMDB,
				"provider", failure.Name(), "reason", failure.Reason)
			if failure.Unusable {
				unusable = err
				return true, nil
			}
		}
		answered = answered || err == nil
		return err == nil, err
	})
	if err == nil && !answered {
		return unusable
	}
	return err
}

// Backfill submits one batch to the title queue.
func (s *Service) Backfill(ctx context.Context) {
	_ = s.backfill(ctx, func(t core.Title) (bool, error) {
		return s.enqueue(t, false), nil
	})
}

func (s *Service) backfill(ctx context.Context, refresh func(core.Title) (bool, error)) error {
	if s.o.Unrated == nil {
		return nil
	}
	s.backfillMu.Lock()
	defer s.backfillMu.Unlock()
	ctx = s.WithSettingsSnapshot(ctx)
	cfg, err := s.settings(ctx)
	if err != nil || !cfg.Enabled {
		return err
	}
	start := s.backfillAfter
	wrapped := start == 0
	scanned, handled := 0, 0
	for scanned < backfillScan && handled < backfillBatch {
		if err := ctx.Err(); err != nil {
			return err
		}
		limit := min(50, backfillScan-scanned)
		titles, err := s.o.Unrated(ctx, s.backfillAfter, limit)
		if err != nil {
			return err
		}
		for _, t := range titles {
			if wrapped && start != 0 && t.Key > start {
				return nil
			}
			scanned++
			row, err := s.readCache(ctx, t.Key, cacheProvider(cfg))
			if err != nil {
				return err
			}
			source := sourceOf(&t)
			pending := row.entry.Source != nil && *row.entry.Source == source && row.entry.Pending
			fresh := row.fresh(cfg, source, s.o.Now())
			backupDue := row.entry.BackupRetryAt != 0 && s.o.Now().Unix() >= row.entry.BackupRetryAt
			if pending || (!fresh && (eligible(&t, cfg.Provider) || eligible(&t, cfg.BackupProvider))) || (fresh && backupDue) {
				accepted, err := refresh(t)
				if err != nil || !accepted {
					return err
				}
				handled++
			}
			s.backfillAfter = t.Key
			if scanned == backfillScan || handled == backfillBatch {
				return nil
			}
		}
		if len(titles) < limit {
			if wrapped {
				return nil
			}
			s.backfillAfter = 0
			wrapped = true
		}
	}
	return ctx.Err()
}

// Queue is bounded, deduplicated and nonblocking. The channel carries a
// title's slot, and queued holds the latest inputs for that slot.
func (s *Service) Queue(t core.Title) { s.enqueue(t, false) }

// QueueVisible submits a low-priority lookup for a displayed poster. Leave
// room for title opens and never replace the inputs of work already underway.
func (s *Service) QueueVisible(t core.Title) bool { return s.enqueue(t, true) }

func (s *Service) enqueue(t core.Title, visible bool) bool {
	s.qmu.Lock()
	defer s.qmu.Unlock()
	if visible {
		_, queued := s.queued[t.Key]
		if len(s.queued) >= visibleQueueLimit || queued || s.active[t.Key] != nil {
			return false
		}
	}
	source := sourceOf(&t)
	if state := s.active[t.Key]; state != nil {
		state.update(source)
	}
	if _, pending := s.queued[t.Key]; pending {
		s.queued[t.Key] = t
		return true
	}
	if retry := s.retryAt[t.Key]; retry.source == source && s.o.Now().Before(retry.until) {
		return false
	}
	select {
	case s.queue <- t:
		s.queued[t.Key] = t
		return true
	default:
		return false
	}
}

func (s *Service) Run(ctx context.Context) {
	backfill := time.NewTicker(backfillEvery)
	defer backfill.Stop()
	s.run(ctx, backfill.C)
}

// RunQueue serves title-specific requests. Bulk backfill is scheduled separately.
func (s *Service) RunQueue(ctx context.Context) { s.run(ctx, nil) }

func (s *Service) run(ctx context.Context, backfill <-chan time.Time) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-backfill:
			_ = s.RefreshMissing(ctx)
		case slot := <-s.queue:
			s.runQueuedTitle(ctx, slot.Key)
		}
	}
}

func (s *Service) runQueuedTitle(ctx context.Context, key core.RatingKey) {
	for ctx.Err() == nil {
		s.qmu.Lock()
		t, queued := s.queued[key]
		generation := s.generation
		s.qmu.Unlock()
		if !queued {
			return
		}
		job, cancel := context.WithTimeout(ctx, 20*time.Second)
		_, err := s.refreshQueued(job, &t)
		cancel()
		s.qmu.Lock()
		latest := s.queued[key]
		if sourceOf(&latest) != sourceOf(&t) {
			s.qmu.Unlock()
			continue
		}
		delete(s.queued, key)
		if generation == s.generation {
			if err != nil {
				if len(s.retryAt) >= 2048 {
					clear(s.retryAt)
				}
				s.retryAt[key] = queueRetry{sourceOf(&t), s.o.Now().Add(retryDelay)}
			} else {
				delete(s.retryAt, key)
			}
		}
		s.qmu.Unlock()
		return
	}
	s.qmu.Lock()
	delete(s.queued, key)
	s.qmu.Unlock()
}
