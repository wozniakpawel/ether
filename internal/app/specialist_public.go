package app

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/clusterplayback"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/lane"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/startup"
	"github.com/braedonsaunders/ether/internal/vault"
)

// runPublicRole is the explicit lifecycle for constructed server/delivery
// specialists.
func (a *App) runPublicRole(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	a.bindRestart(ctx, cancel)
	clusterStarted := a.startupStep("cluster and private listener")
	if err := a.startCluster(ctx); err != nil {
		return err
	}
	stopPlacement := a.startLiveTVPlacement(ctx)
	defer a.stopStep("live TV placement", startup.StopWork{Kind: "live_tv"}, stopPlacement)
	defer a.stopCluster()
	a.claimFromEnvironment(ctx)
	stopPrivate, err := a.startPrivateRuntime(ctx)
	if err != nil {
		return err
	}
	defer a.stopStep("private services", startup.StopWork{Kind: "services"}, stopPrivate)
	clusterStarted()
	var background backgroundGroup
	defer a.stopStep("background jobs", startup.StopWork{Kind: "jobs"}, background.Wait)
	defer cancel()
	background.start(func() { lane.Run(ctx, a.log.With("component", "lane")) })
	background.start(func() { debrid.RunClaimShadow(ctx, a.log.With("component", "debrid")) })
	background.start(func() { a.runNodeControl(ctx) })
	background.start(func() { a.refreshHomeNetworks(ctx) })
	if a.certs != nil {
		background.start(func() { a.certs.RunSharedSync(ctx, plextv.DefaultCertSyncInterval) })
	}
	cfg := a.cfg.Read()
	if cfg.Plex.SecureConnections == "required" {
		var info plextv.CertInfo
		if a.certs != nil {
			info = a.certs.Info()
		}
		now := time.Now()
		if !info.Present || now.Before(info.NotBefore) || !now.Before(info.NotAfter) {
			return errors.New("public delivery certificate is not ready")
		}
	}
	listenersOpened := a.startupStep("bind public and client listeners")
	front := a.opts.front
	if front == nil {
		front = newFrontDoorWithProxyAuth(a.tracker, a.log.With("component", "frontdoor"), a.proxyAuth)
		front.lanRefusals = &a.lanRefusals
		defer front.close()
	}
	a.front.Store(front)
	if !front.bound() {
		ln, err := a.listen(cfg)
		if err != nil {
			return err
		}
		front.serve(ln)
	}
	if a.certs != nil {
		front.setTLS(a.certs.TLSConfig)
	} else {
		front.setTLS(nil)
	}
	front.setProxies(a.cfg.TrustedProxyCIDRs)
	front.setRemote(a.cfg.AllowRemoteConsole)
	front.reconcileConsole(cfg.Server)
	if a.frontends != nil {
		a.frontends.start(ctx, front.ln.Addr())
		defer a.stopStep("frontend discovery", startup.StopWork{Kind: "clients"}, a.frontends.stop)
		a.frontends.setConsoleAddr(front.consoleAddr(), front.consoleOnMain.Load())
	}
	front.dbOutage.Store(a.dbOutage)
	front.open(a.publicRoleHandler(), a.consoleHandler)
	a.markPublicReady()
	background.start(func() { a.runUpdates(ctx) })
	stopUpgrade := a.startUpgradeWorkers(ctx, &background)
	defer stopUpgrade()
	background.start(func() { a.runDeferredPostgresIndexes(ctx) })
	listenersOpened()
	if a.cfg.Get().Server.NodeRoles.Has(config.RoleServer) {
		a.catalog.WarmSearch(ctx)
		a.startServerWorkers(ctx, &background)
	}

	if a.cfg.Get().Server.NodeRoles.Has(config.RoleServer) {
		if a.registrar != nil {
			a.registrar.ListenerReady()
			background.start(func() { a.refreshPlexOwner(ctx) })
		}
		background.start(func() { a.runRegistrarAsLeader(ctx) })
		background.start(func() { a.registrar.RunPortMapping(ctx) })
		background.start(func() { a.registrar.RunCertTrust(ctx) })
		background.start(func() { a.runNodeReachability(ctx) })
	}
	var result error
	select {
	case <-ctx.Done():
	case result = <-a.specialistPrivateErrors():
	case result = <-a.clusterFatal:
	case result = <-front.errc:
	}
	a.startWatchShutdown(true)
	a.stopStep("shutdown marker and companion", startup.StopWork{Kind: "services"}, func() {
		if ctx.Err() != nil {
			a.problemsService().StopRequested()
		}
		if a.frontends != nil {
			a.frontends.plex.StopCompanion()
		}
	})
	a.stopStep("private playback and lease drain", startup.StopWork{Kind: "plays"}, a.drainPrivate)
	a.drainHTTP(front, 10*time.Second)
	a.stopStep("public readiness and Plex registrar", startup.StopWork{Kind: "clients"}, func() {
		a.deployment.publicReady.Store(false)
		a.deployment.ready.Store(false)
		a.recordPrivateReadiness(privateReadinessSnapshot{reason: readinessPublic, errorClass: privateReadinessError(result)})
		if a.registrar != nil {
			a.registrar.Stop()
		}
	})

	if errors.Is(result, http.ErrServerClosed) {
		result = nil
	}
	if result != nil {
		return result
	}
	return a.runResult()
}

func (a *App) publicRoleHandler() http.Handler {
	if a.cfg.Get().Server.NodeRoles.Has(config.RoleDelivery) {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if a.serveSpecialistProbe(w, r) {
				return
			}
			a.handler.ServeHTTP(w, r)
		})
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if clusterplayback.IsPublicRepresentation(r, deliveryPolicy()) {
			http.NotFound(w, r)
			return
		}
		a.handler.ServeHTTP(w, r)
	})
}
func (a *App) startServerWorkers(ctx context.Context, g *backgroundGroup) {
	g.start(func() { a.afterSnapshot(a.catalog.RunSortTitleRepair)(ctx) })
	g.start(func() { a.afterSnapshot(a.repairSourceAliases)(ctx) })
	g.start(func() { a.cluster.RunAsLeader(ctx, "restoring watch state", a.restoreFreshWatchState) })
	// Every node that serves search keeps its own long-tail index.
	g.start(func() { a.catalog.RunTail(ctx) })
	g.start(func() { a.catalog.RunPostgresSearchIndexes(ctx) })
	g.start(func() { vault.RunPostgresSearchIndexes(ctx, a.db, a.log) })
	g.start(func() { a.cluster.RunAsLeader(ctx, "catalogue sync", a.afterSnapshot(a.catalog.RunFeatureWorkers)) })
	if a.catalog != nil && a.collections != nil {
		g.start(func() { a.cluster.RunAsLeader(ctx, "Library catalogue sync", a.runCatalogueSync) })
	}
	if a.tmdb != nil {
		g.start(func() { a.runBudgets(ctx) })
	}
	g.start(func() { a.housekeeping(ctx) })
	if a.stats != nil {
		g.start(func() { a.stats.Run(ctx) })
	}
	if a.notifications != nil {
		g.start(func() { a.cluster.RunAsLeader(ctx, "notification delivery", a.notifications.Run) })
	}
	g.start(func() { a.trakt.Start(ctx) })
	g.start(func() { a.cluster.RunAsLeader(ctx, "first catalogue sync", a.runFirstSync) })
	g.start(func() { a.cluster.RunAsLeader(ctx, "scheduled maintenance", a.runMaintenance) })
	g.start(func() { a.cluster.RunAsLeader(ctx, "poll limiter maintenance", a.maintainPollBuckets) })
	g.start(func() { a.runFlows(ctx) })
	g.start(func() { a.runLiveEvents(ctx) })
	if a.plexWatch != nil {
		g.start(func() { a.plexWatch.Run(ctx) })
		g.start(func() { a.cluster.RunAsLeader(ctx, "plex watch imports", a.plexWatch.RunImports) })
	}
}

func (a *App) connectServerHooks() {
	a.cfg.SetNotifier(a.cluster)
	if a.certs != nil {
		a.certs.SetEventBus(a.cluster)
		a.certs.SetRenewalAllowed(a.cluster.IsLeader)
	}
	bus := a.clusterNode()
	a.users.SetBus(bus)
	a.safety.SetBus(bus)
	a.personalize.SetBus(bus)
	a.collections.SetBus(bus)
	a.episodeorder.SetBus(bus)
	a.closers = append(a.closers, func() {
		a.users.Close()
		a.safety.Close()
		a.personalize.SetBus(nil)
		a.collections.SetBus(nil)
		a.episodeorder.SetBus(nil)
	})
	a.cfg.Subscribe(a.applyServerConfig)
	a.closers = append(a.closers, a.cfg.Close)
}
func (a *App) applyServerConfig(c config.Config) {
	c = admin.RuntimeSourceConfig(c)
	a.tmdb.UpdateConfig(c.Catalog)
	a.catalog.UpdateConfig(c.Catalog)
	a.llmHealth.SetConfig(c.LLM)
	a.llm.UpdateConfig(c.LLM)
	a.trakt.UpdateConfig(c.Trakt)
	a.subtitles.UpdateConfig(c.OpenSubtitles)
	a.subtitles.UpdateSubDL(c.SubDL)
	a.subtitles.UpdateSubSource(c.SubSource)
	a.subtitles.UpdateNapisy24(c.Napisy24)
	a.subtitles.UpdateNapiProjekt(c.NapiProjekt)
	a.subtitles.UpdateProviders(c.Subtitles.Providers)
	a.publishLibrarySections()
	if remote, ok := a.brokerPlayback.(interface{ SetPauseRetention(time.Duration) }); ok {
		remote.SetPauseRetention(c.Server.PausedStreamRetention())
	}
	a.registrar.Trigger()
	if a.frontends != nil {
		a.frontends.reconcile(c)
	}
}
