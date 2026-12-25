package app

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/store"
)

// firstSync is a new server's first catalogue sync. The scheduled one waits for
// the maintenance window, and until then the library is nearly empty.
type firstSync struct {
	log     *slog.Logger
	ready   func() bool                         // setup is done and TMDB can be asked
	key     func() string                       // that TMDB is asked with
	synced  func(context.Context) (bool, error) // a sync has finished once, ever
	streams func(context.Context) int           // what is being played
	sync    func(context.Context) error
}

// firstSyncRests is the time to the next try after each failure in a row. A key that
// TMDB refuses, or a server without internet, does not change every quarter of an hour.
var firstSyncRests = []time.Duration{maintenanceFailureDelay, time.Hour, 6 * time.Hour}

// run syncs until it has finished once. It steps aside while somebody plays
// something and then goes on where it stopped. After a failure it rests, longer each
// time, but not longer than until the key is changed. It reports whether it finished
// a sync.
func (f firstSync) run(ctx context.Context) bool {
	failures, rested, key := 0, time.Time{}, ""
	for {
		if now := f.key(); now != key {
			failures, rested, key = 0, time.Time{}, now
		}
		if !time.Now().Before(rested) && f.ready() && f.streams(ctx) == 0 {
			synced, err := f.synced(ctx)
			if synced {
				return false
			}
			if err == nil {
				if err = f.once(ctx); err == nil {
					return true
				}
			}
			if ctx.Err() == nil && !errors.Is(err, context.Canceled) && !errors.Is(err, catalog.ErrSyncInProgress) {
				rest := firstSyncRests[min(failures, len(firstSyncRests)-1)]
				failures, rested = failures+1, time.Now().Add(rest)
				f.log.Warn("first catalogue sync", "err", err, "retry_in", rest)
			}
		}
		select {
		case <-time.After(maintenancePoll):
		case <-ctx.Done():
			return false
		}
	}
}

func (f firstSync) once(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	watched := make(chan struct{})
	defer func() { cancel(); <-watched }()
	go func() {
		defer close(watched)
		tick := time.NewTicker(250 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if f.streams(ctx) > 0 {
					cancel()
					return
				}
			}
		}
	}()
	err := f.sync(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func (a *App) runFirstSync(ctx context.Context) {
	if a.catalog == nil || !parityRunCatalogueWorkers() {
		return
	}
	ctx = store.BulkMaintenanceWrite(store.MaintenanceWrite(ctx))
	var started time.Time
	done := firstSync{
		log:     a.log,
		ready:   func() bool { return a.cfg.Read().SetupComplete && a.catalog.TMDBConfigured() },
		key:     func() string { return a.cfg.Read().Catalog.TMDBKey },
		synced:  a.catalog.Synced,
		streams: a.maintenanceStreams,
		sync: func(ctx context.Context) error {
			if started.IsZero() {
				started = time.Now()
				a.log.Info("setup is done: the first catalogue sync starts")
				if a.personalize != nil {
					a.personalize.BuildMissingShared(ctx) // the first Home finds it under way
				}
			}
			a.firstSyncRuns.Store(true)
			defer a.firstSyncRuns.Store(false)
			return a.catalog.MaintainWithRetry(ctx, time.Now().Add(maintenanceFailureDelay))
		},
	}.run(ctx)
	if !done {
		return
	}
	// The next one is due in the window after tonight's.
	if err := a.saveMaintenance(ctx, "catalogue", started, time.Now().Add(a.catalog.MaintenanceInterval()), "", nil); err != nil && ctx.Err() == nil {
		a.log.Warn("record the first catalogue sync", "err", err)
	}
}
