package app

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/availability"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
	"github.com/braedonsaunders/ether/internal/store"
)

func (a *App) buildAvailability(upgradeState func() availability.FeedUpgradeState) error {
	if a.resolver != nil {
		a.catalog.SetPlaybackPins(a.resolver.HasPlaybackPin)
	}
	if a.opts.fixtureDisableAvailability {
		return nil
	}

	const discoveryDemandTopic = "availability.discovery-demand"
	var reportDiscoveryDemand func(context.Context)
	if a.clustered() {
		reportDiscoveryDemand = func(ctx context.Context) {
			if a.cluster.IsLeader() {
				return
			}
			if err := a.cluster.Publish(ctx, discoveryDemandTopic, nil); err != nil && ctx.Err() == nil {
				a.log.Debug("availability discovery demand publish failed", "error", err)
			}
		}
	}
	// A followed season's next look scheduled on any node wakes the
	// leader's follow timer.
	const seasonRevisitTopic = "availability.season-revisit"
	var reportSeasonRevisit func(context.Context)
	if a.clustered() {
		reportSeasonRevisit = func(ctx context.Context) {
			if a.cluster.IsLeader() {
				return
			}
			if err := a.cluster.Publish(ctx, seasonRevisitTopic, nil); err != nil && ctx.Err() == nil {
				a.log.Debug("availability season revisit publish failed", "error", err)
			}
		}
	}
	s, err := availability.New(availability.Deps{Settled: a.settled, FeedUpgradeState: upgradeState, Clustered: a.clustered(), DB: a.db, Config: a.cfg.Read, ConfigGeneration: a.cfg.Generation, Feeds: a.indexers, Catalog: a.catalog, Validator: a.resolver,
		CacheCheck: a.debrid.CheckCached, CacheCheckFiles: a.debrid.CheckCachedFiles, CachedRelease: a.debrid.KnownCachedRelease, PackFiles: a.debrid.CachedPackMatcher, Search: availability.IndexerSearch(func(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
			if a.indexers == nil {
				return nil, nil
			}
			return a.indexers.Search(ctx, req)
		}), Active: a.somebodyWatches,
		VerifyContext: a.playback.AvailabilityVerifyContext,
		Seal:          func(raw string) (string, error) { return a.cfg.Seal("availability-release", []byte(raw)) },
		Open: func(raw string) (string, error) {
			b, e := a.cfg.Unseal("availability-release", raw)
			return string(b), e
		},
		Logger:                a.log.With("component", "availability"),
		ReportDiscoveryDemand: reportDiscoveryDemand,
		ReportSeasonRevisit:   reportSeasonRevisit,
		// Section and home loads can start policy seeding, then read the
		// published and provisional evidence while the worker runs.
		Async: true,
		// Background requests to one indexer stay at least this far apart.
		Pace: 3 * time.Second,
	})
	a.availability = s
	a.availabilityLive.Store(s)
	if err == nil {
		a.closers = append(a.closers, s.Close)
		if reportDiscoveryDemand != nil {
			a.closers = append(a.closers, a.cluster.Subscribe(discoveryDemandTopic, func([]byte) {
				if a.cluster.IsLeader() {
					s.RequestDiscoverySeed()
				}
			}))
		}
		if reportSeasonRevisit != nil {
			wake := func([]byte) {
				if a.cluster.IsLeader() {
					s.WakeSeasonRevisits()
				}
			}
			a.closers = append(a.closers, a.cluster.Subscribe(seasonRevisitTopic, wake), a.cluster.Subscribe(config.ResyncTopic, wake))
		}
	}
	return err
}

func (a *App) watchesAvailabilityUpgrade() bool {
	return a.clustered() && store.DialectOf(a.db) == store.Postgres
}

const availabilityUpgradeBackoff = time.Minute

// availabilityUpgradeState reads where the availability upgrade stands
// from its markers alone, the same few rows on any library. Evidence not
// rekeyed yet is read under the generation it was written with: the legacy
// spelling, or the first result fingerprints where those were written.
func (a *App) availabilityUpgradeState(ctx context.Context) (availability.FeedUpgradeState, error) {
	done, err := availability.FeedPolicyMigrated(ctx, a.db)
	if err != nil {
		return availability.FeedUpgradeWaitingForPeers, err
	}
	if done {
		if err := a.restoreAvailabilityAddonSources(ctx); err != nil {
			return availability.FeedUpgradeWaitingForPeers, err
		}
		return availability.FeedUpgradeComplete, nil
	}
	firstResults, err := availability.FirstResultFingerprintsActive(ctx, a.db)
	if firstResults {
		return availability.FeedUpgradeWaitingForFirstResultPeers, err
	}
	return availability.FeedUpgradeWaitingForPeers, err
}

// availabilityRetries reports whether the availability upgrade is left for
// after the server listens.
func (a *App) availabilityRetries(state *atomic.Uint32) bool {
	return !a.opts.fixtureDisableAvailability && availability.FeedUpgradeState(state.Load()) != availability.FeedUpgradeComplete
}

// The additive schema follows normal startup deferral. The data upgrade
// waits separately while old full servers still use the shared evidence.
func (a *App) upgradeAvailabilityFeeds(ctx context.Context, lastUnreadableWarning *time.Time) (availability.FeedUpgradeState, error) {
	state := availability.FeedUpgradeWaitingForPeers
	done, err := availability.FeedPolicyMigrated(ctx, a.db)
	if err != nil {
		return state, err
	}
	if done {
		if err := a.restoreAvailabilityAddonSources(ctx); err != nil {
			return state, err
		}
		return availability.FeedUpgradeComplete, nil
	}
	err = a.withStartupMigrationLock(ctx, func() error {
		done, err := availability.FeedPolicyMigrated(ctx, a.db)
		if err != nil {
			return err
		}
		if done {
			if err := a.restoreAvailabilityAddonSources(ctx); err != nil {
				return err
			}
			state = availability.FeedUpgradeComplete
			return nil
		}
		if a.watchesAvailabilityUpgrade() {
			peers, err := a.cluster.Nodes(ctx)
			if err != nil {
				return err
			}
			self := a.cluster.Self().ID
			for _, peer := range peers {
				if peer.ID != self && peer.Caps.Roles.FullServer() && peer.Migrations["availability"] < 14 {
					firstResults, err := availability.FirstResultFingerprintsActive(ctx, a.db)
					if firstResults {
						state = availability.FeedUpgradeWaitingForFirstResultPeers
					}
					return err
				}
			}
		}
		saved := a.cfg.Read()
		records, unreadable, err := plugins.LoadSourceUpgradeRecords(ctx, a.db, a.cfg)
		if err != nil {
			return err
		}
		indexers := make([]config.Indexer, 0, len(saved.Indexers))
		for _, row := range saved.Indexers {
			indexers = append(indexers, saved.IndexerWithProwlarrKey(row))
		}
		addons := adapters.PluginSourceRows(records, saved.PluginIndexers, true)
		indexers = adapters.OrderSourceRows(indexers, addons)
		if err := availability.MigrateFeedGenerations(ctx, a.db, newznab.FeedGenerationUpgrades(indexers)); err != nil {
			return err
		}
		state = availability.FeedUpgradePolicyPending
		if unreadable != nil {
			if time.Since(*lastUnreadableWarning) >= availabilityUpgradeBackoff {
				a.log.Warn("Some add-on sources could not be read for the availability upgrade; will retry", "error", unreadable)
				*lastUnreadableWarning = time.Now()
			}
			return nil
		}

		runtime := admin.RuntimeSourceConfig(saved)
		runtime.Indexers = adapters.OrderSourceRows(runtime.Indexers, adapters.PluginSourceRows(records, saved.PluginIndexers, false))
		if err := availability.MigrateFeedPolicy(ctx, a.db, saved, newznab.FeedPolicySources(runtime.EffectiveIndexers())); err != nil {
			return err
		}
		if a.pluginsRT == nil {
			a.applyAddonIndexerConfig(ctx, runtime)
		}
		state = availability.FeedUpgradeComplete
		return nil
	})
	return state, err
}

// A peer may have migrated while this node could not load its plugin host.
// Adopt the marker with the same configured source identities as the peer.
func (a *App) restoreAvailabilityAddonSources(ctx context.Context) error {
	if a.pluginsRT != nil {
		return nil
	}
	records, _, err := plugins.LoadSourceUpgradeRecords(ctx, a.db, a.cfg)
	if err != nil {
		return err
	}
	runtime := admin.RuntimeSourceConfig(a.cfg.Read())
	runtime.Indexers = adapters.OrderSourceRows(runtime.Indexers, adapters.PluginSourceRows(records, runtime.PluginIndexers, false))
	a.applyAddonIndexerConfig(ctx, runtime)
	return nil
}

func (a *App) discoveredReleases(ctx context.Context, t *core.Title) []core.Release {
	if a.availability == nil {
		return nil
	}
	return a.availability.Candidates(ctx, t)
}

func (a *App) savedVersionCandidates(ctx context.Context, t *core.Title) []core.Release {
	if a.availability == nil {
		return nil
	}
	return a.availability.VersionCandidates(ctx, t)
}

func (a *App) beginReleaseObservation(ctx context.Context, t *core.Title, r core.Release) func(context.Context, core.Release) error {
	if a.availability == nil {
		return nil
	}
	return a.availability.BeginObservation(ctx, t, r)
}

func (a *App) invalidatePinVisibility() {
	if a.catalog != nil {
		a.catalog.InvalidatePlaybackPinVisibility()
	}
	if a.availability != nil {
		a.availability.InvalidateTitleMatches()
	}
}

func (a *App) invalidateRelease(ctx context.Context, id string) {
	if a.availability != nil {
		a.availability.Invalidate(ctx, id)
	}
}

func (a *App) observeSearch(ctx context.Context, t *core.Title, rs []core.Release) error {
	if a.availability != nil {
		return a.availability.RecordSearch(ctx, t, rs)
	}
	return nil
}

func (a *App) revealTitleSeason(key core.RatingKey) {
	if a.availability != nil {
		a.availability.RevealTitleSeason(key)
	}
}
