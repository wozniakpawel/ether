package app

import (
	"context"
	"errors"
	"fmt"
	"github.com/braedonsaunders/ether/internal/core"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterplayback"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/mcp"
	"github.com/braedonsaunders/ether/internal/schedule"
	"github.com/braedonsaunders/ether/internal/store"
)

// pruner deletes expired or out-of-retention derived rows for one component
// and reports how many rows it removed.
type pruner struct {
	name  string
	prune func(context.Context) (int64, error)
}

// pruners lists every component with a retention policy. User data (plays,
// watch state, history, playlists, catalogue titles) is never pruned.
func (a *App) pruners() []pruner {
	var ps []pruner
	add := func(name string, ok bool, fn func(context.Context) (int64, error)) {
		if ok {
			ps = append(ps, pruner{name, fn})
		}
	}
	add("auth_delegations", a.users != nil, func(ctx context.Context) (int64, error) { return a.users.PruneDelegations(ctx) })
	add("availability", a.availability != nil, func(ctx context.Context) (int64, error) { return a.availability.Prune(ctx) })
	add("catalog", a.catalog != nil, func(ctx context.Context) (int64, error) { return a.catalog.Prune(ctx) })
	add("markers", a.markers != nil, func(ctx context.Context) (int64, error) { return a.markers.Prune(ctx) })
	add("resolver", a.resolver != nil, func(ctx context.Context) (int64, error) { return a.resolver.Prune(ctx) })
	add("newznab", a.indexers != nil, func(ctx context.Context) (int64, error) { return a.indexers.Prune(ctx) })
	add("stats", a.stats != nil, func(ctx context.Context) (int64, error) { return a.stats.Prune(ctx) })
	add("ratings", a.ratings != nil, func(ctx context.Context) (int64, error) { return a.ratings.Prune(ctx) })
	add("collections", a.collections != nil, func(ctx context.Context) (int64, error) { return a.collections.Prune(ctx) })
	add("plexmeta", a.plexMeta != nil, func(ctx context.Context) (int64, error) { return a.plexMeta.Prune(ctx) })
	add("extras", a.extras != nil, func(ctx context.Context) (int64, error) { return a.extras.Prune(ctx) })
	add("livetv", a.livetv != nil, func(ctx context.Context) (int64, error) {
		if a.liveTVRemote() {
			return callLiveTVWorker[int64](ctx, a, "prune", liveTVWorkRequest{})
		}
		if !a.liveTVWorkAllowed() {
			return 0, core.ErrNotAvailable
		}
		return a.livetv.Prune(ctx)
	})
	add("state_sync", a.state != nil, func(ctx context.Context) (int64, error) { return 0, a.state.CompactSync(ctx, time.Now()) })
	add("identity", a.db != nil, func(ctx context.Context) (int64, error) {
		grants, err := identity.NewGrants(a.db, a.users, 30*24*time.Hour, nil)
		if err != nil {
			return 0, err
		}
		return grants.Prune(ctx)
	})
	add("agent", a.agentRT != nil && a.agentRT.svc != nil, func(ctx context.Context) (int64, error) { return a.agentRT.svc.Prune(ctx) })
	add("plugins", a.pluginsRT != nil && a.pluginsRT.mgr != nil, func(ctx context.Context) (int64, error) { return a.pluginsRT.mgr.Prune(ctx) })
	add("plugin_shelf_publications", a.pluginsRT != nil && a.pluginsRT.pluginitems != nil, func(ctx context.Context) (int64, error) {
		return a.pluginsRT.pluginitems.PruneShelfPublications(ctx)
	})
	add("migrate", a.migration != nil, func(ctx context.Context) (int64, error) { return a.migration.Prune(ctx) })
	add("debrid", a.debrid != nil, func(ctx context.Context) (int64, error) { return a.debrid.Prune(ctx) })
	add("experience", a.db != nil, func(ctx context.Context) (int64, error) { return experience.PruneRowViews(ctx, a.db) })
	add("mcp", a.db != nil, func(ctx context.Context) (int64, error) { return mcp.PruneOAuth(ctx, a.db) })
	add("sessions", a.frontends != nil && a.frontends.broker != nil, func(ctx context.Context) (int64, error) { return a.frontends.broker.Prune(ctx) })
	add("segcache", a.cache != nil, func(ctx context.Context) (int64, error) { return a.cache.Prune(ctx) })
	add("watchlist", a.watchlist != nil, func(ctx context.Context) (int64, error) { return a.watchlist.Prune(ctx) })
	add("notify", a.notifications != nil, func(ctx context.Context) (int64, error) { return a.notifications.Prune(ctx) })
	add("artwork_cache", a.cfg != nil && a.opts.DataDir != "", a.pruneArtworkCache)
	add("client_logs", a.clientLogs != nil, func(context.Context) (int64, error) { return a.clientLogs.Prune() })
	add("frontend_devices", a.db != nil, func(ctx context.Context) (int64, error) {
		return store.PruneBatched(ctx, store.BackgroundDB(a.db), `DELETE FROM frontend_clients_seen WHERE (surface,device_hash) IN (SELECT surface,device_hash FROM frontend_clients_seen WHERE last_seen<? ORDER BY last_seen LIMIT ?)`, time.Now().Add(-30*24*time.Hour).Unix())
	})
	add("artwork", a.artwork != nil, func(ctx context.Context) (int64, error) { return a.artwork.Prune(ctx) })
	add("pre-rolls", a.prerolls != nil, func(ctx context.Context) (int64, error) { return 0, a.prerolls.Prune(ctx) })
	add("flows", a.flowsRT != nil && a.flowsRT.engine != nil, func(ctx context.Context) (int64, error) { return 0, a.flowsRT.engine.Prune(ctx) })
	add("recommendations", a.personalize != nil, func(ctx context.Context) (int64, error) { return a.personalize.Prune(ctx) })
	if pb := a.deployment.getPlayback(); pb != nil {
		if retained, ok := pb.(interface {
			PruneRetained(context.Context, clusterplayback.RetentionOptions) (clusterplayback.RetentionReport, error)
		}); ok {
			add("cluster_playback_history", true, func(ctx context.Context) (int64, error) {
				report, err := retained.PruneRetained(ctx, clusterplayback.RetentionOptions{})
				return int64(report.Sessions + report.Routes + report.Receipts), err
			})
		}
	}
	// Last, since an update can leave it work for hours: millions of old numbers.
	add("plex", a.frontends != nil, func(ctx context.Context) (int64, error) { return a.frontends.prune(ctx, "plex") })
	return ps
}

func (a *App) runPruners(ctx context.Context) error {
	var failures []error
	for _, p := range a.pruners() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		n, err := p.prune(ctx)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", p.name, err))
		}
		if n > 0 {
			a.log.Info("pruned stale rows", "component", p.name, "rows", n)
		}
	}
	return errors.Join(failures...)
}

// checkpointWAL copies the SQLite WAL from a background goroutine. A commit
// on a request must not run that checkpoint itself.
func (a *App) checkpointWAL(ctx context.Context) {
	if a.db == nil || store.DialectOf(a.db) != store.SQLite {
		return
	}
	store.RunCheckpointer(ctx, a.db, nil, func(err error) {
		a.log.Warn("wal checkpoint", "err", err)
	})
}

// maintainPollBuckets sweeps expired authentication polling buckets off
// request paths. A failed batch can be retried without modifying admission.
func (a *App) maintainPollBuckets(ctx context.Context) {
	if a.frontends == nil || a.frontends.pollLimiter == nil {
		return
	}
	const batch = 1000
	ctx = store.BulkMaintenanceWrite(ctx)
	for schedule.Wait(ctx, time.Now, time.Minute) {
		for ctx.Err() == nil {
			n, err := a.frontends.pollLimiter.Cleanup(ctx, batch)
			if err != nil {
				if ctx.Err() == nil {
					a.log.Warn("poll limiter maintenance", "err", err)
				}
				break
			}
			if n < batch {
				break
			}
		}
	}
}
