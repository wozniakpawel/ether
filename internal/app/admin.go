package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/admins"
	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/contactinfo"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/hoststat"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/llm"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/markers"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/notify"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/subtitles"
	"github.com/braedonsaunders/ether/internal/tmdb"
	"github.com/braedonsaunders/ether/internal/trakt"
	"github.com/braedonsaunders/ether/internal/transcode"
	"github.com/braedonsaunders/ether/internal/usenet"
	"golang.org/x/sync/semaphore"
)

// administrators are the roles of those who are not the owner.
func (a *App) administrators() *admins.Store {
	a.adminRolesOnce.Do(func() { a.adminRoles = admins.NewStore(a.db) })
	return a.adminRoles
}

func (a *App) buildAdmin() http.Handler {
	local, _ := identity.NewLocal(a.db)
	grants, _ := identity.NewGrants(a.db, a.users, 30*24*time.Hour, nil, a.cfg)
	limiter, _ := identity.NewLoginLimiter(a.db, 15*time.Minute, 30, 8, nil)
	pollLimiter, _ := identity.NewPollLimiter(a.db, time.Minute, 120, 60, nil)
	quick, _ := identity.NewQuickConnect(a.db, 10*time.Minute, 30*24*time.Hour, nil)
	invites, _ := identity.NewInvite(a.db, 24*time.Hour, 30*24*time.Hour, nil)
	a.wireSignInProviders(local, grants)
	quick.SetViewerRecheck(grants.RecheckSignIn)
	a.wireIdentityLocal(local)
	a.wireIdentityGrants(grants)
	a.wireIdentityLimiter(limiter, "login")
	a.wireIdentityLimiter(pollLimiter, "poll")
	a.wireIdentityQuickConnect(quick)
	a.wireIdentityInvite(invites)
	var frontends admin.FrontendAdmin
	if a.frontends.control != nil {
		frontends = a.frontends.control
	}
	deps := admin.Deps{
		SeedInitialHome: a.seedInitialHome,
		DiskUsage: func(path string) (int64, int64, error) {
			if a.cache != nil && path == a.cache.Directory() {
				if usage := a.cache.NASDiskUsage(); usage != nil {
					return usage()
				}
			}
			return admin.DiskUsage(path)
		},
		SignInPlugins:    a.signInPluginChoices,
		SQLiteHealth:     a.sqliteLiveness,
		ReadyCheck:       a.readyCheck,
		EventBus:         a.eventBus,
		AuditLog:         a.auditLog(),
		Problems:         a.problemsHandler(),
		Admins:           a.administrators(),
		Kept:             a.keptService(),
		OwnRequests:      a.ownRequests,
		HasSeasons:       a.hasSeasons,
		Season:           a.seasonFor,
		SeasonPrefs:      a.seasonPrefs,
		SaveSeasonPrefs:  a.saveSeasonPrefs,
		Flows:            a.flowsAdminDeps(),
		FavoritesMirror:  a.favorites,
		HeartWatchlist:   a.favorites,
		ViewerReports:    viewerReports{a},
		NotInterested:    notInterestedPortal{a},
		ViewerContacts:   contactinfo.Store{DB: a.db},
		MetadataLanguage: a.viewerLanguages,
		ViewerAlerts:     &notify.ViewerAlerts{DB: a.db, Active: a.users.ActiveUser},
		ActiveViewer:     a.users.PolicyUser,
		AppAddress:       a.frontends.appAddress,
		ConsoleListener:  a.consoleListenerStatus,
		ViewerPortalURL:  a.frontends.viewerPortalURL,
		StremioPortalURL: a.frontends.viewerPortalSecureURL,
		WatchTogether:    a.frontends.watchTogether,
		MyKids:           myKidsPortal{a},
		AppSettings:      appSettingsHost{a},
		ProfileDetails:   a.users,
		IsKidProfile:     func(id int64) bool { return a.safety != nil && a.safety.Get(id).KidProfile },
		ParentGroupKids: func(ctx context.Context) (map[string][]int64, error) {
			if a.safety == nil {
				return nil, nil
			}
			return a.safety.ParentGroupKids(ctx)
		},
		ClearProfileHistory: a.clearProfileHistory,
		CreateDLNAGuest:     a.createDLNAGuest,
		Invites:             invites,
		Lifecycle:           a.users,
		OwnMedia:            a.ownMedia,
		LocalOwnerConfigured: func(ctx context.Context) bool {
			owner, err := a.users.Owner(ctx)
			if err != nil {
				return false
			}
			configured, err := local.HasLocalLink(ctx, owner.ID)
			// Preserve the last available setup behavior if identity storage is unavailable.
			return err != nil || configured
		},
		AuthenticatePlex: a.users.Authenticate, LinkPlex: a.users.LinkPlex, LocalIdentity: local, IdentityGrants: grants, IdentityLimiter: limiter, OwnerCredentialChanged: a.syncOwnerRecovery, PollLimiter: pollLimiter, QuickConnect: quick, RefreshViewers: a.users.RefreshViewers, OwnerConfigured: func(ctx context.Context) bool { _, err := a.users.Owner(ctx); return err == nil },
		Config:           a.cfg,
		OwnerAPIReady:    a.ownerAPIUnderstood,
		Frontends:        frontends,
		PeerWebPlayers:   a.peerWebPlayers,
		FrontendAPIKeys:  a.mustAPIKeyStore(),
		Vela:             a.velaManager(),
		VelaSkins:        a.velaSkinsAdmin(),
		Extensions:       a.extensionHandlers(),
		PublicExtensions: a.publicExtensionHandlers(),
		ValidateExtra:    a.validateExtraScoped,
		ValidateSaved:    playbackConfigProblems,
		Logger:           a.log.With("component", "admin"),
		Logs:             a.logs,
		Support:          a.support,
		RecordedProblem:  a.recordedProblem,
		LogDir:           filepath.Join(a.opts.DataDir, "logs"),
		Version:          a.opts.Version,
		PlexAuth:         &plexAuth{app: a, pins: map[string]*plextv.PIN{}},
		SignIn:           &plexSignIn{app: a, pins: map[string]*plextv.PIN{}},

		PlexWebhookStatus: a.plexWebhookStatus,
		PlexOwnerConfigured: func() bool {
			viewer := a.users.ActivePlexUserByPlexID(a.users.OwnerPlexID())
			return viewer != nil && viewer.IsOwner
		},
		ResolveOwnerToken:        a.users.ReadOwner,
		ResolveHistoryOwnerToken: a.users.ReadOwner,
		Sessions:                 a.users,
		TestProviderSpeed:        a.testProviderSpeed,
		TestUsenet: func(ctx context.Context, p config.UsenetProvider) error {
			if a.fetcher != nil {
				return a.fetcher.TestProvider(ctx, p)
			}
			return usenet.TestProvider(ctx, p)
		},
		TestIndexer: func(ctx context.Context, ix config.Indexer) error {
			if ix.IsStremio() {
				if a.addons == nil {
					return core.ErrNotAvailable
				}
				return a.addons.Test(ctx, ix)
			}
			if ix.IsBuiltin() {
				if a.sites == nil {
					return core.ErrNotAvailable
				}
				if res := a.sites.Test(ctx, ix, false); !res.OK {
					return errors.New(res.Error)
				}
				return nil
			}
			if a.indexers != nil {
				cfg := a.cfg.Read()
				return a.indexers.TestIndexer(ctx, cfg.IndexerWithProwlarrKey(ix), cfg.ClientIdentity)
			}
			return newznab.Test(ctx, ix, a.cfg.Get().ClientIdentity)
		},
		TestIndexerIdentity: func(ctx context.Context, ix config.Indexer, policy config.ClientIdentity) (config.Identity, error) {
			if a.indexers != nil {
				return a.indexers.TestIndexerCaps(ctx, a.cfg.Read().IndexerWithProwlarrKey(ix), policy)
			}
			return newznab.TestCaps(ctx, ix, policy)
		},
		TestIndexerDetailed: func(ctx context.Context, ix config.Indexer) (admin.IndexerTestReport, error) {
			if ix.IsStremio() {
				if a.addons == nil {
					return admin.IndexerTestReport{}, core.ErrNotAvailable
				}
				return admin.IndexerTestReport{}, a.addons.Test(ctx, ix)
			}
			if ix.IsBuiltin() {
				if a.sites == nil {
					return admin.IndexerTestReport{}, core.ErrNotAvailable
				}
				if res := a.sites.Test(ctx, ix, false); !res.OK {
					return admin.IndexerTestReport{}, errors.New(res.Error)
				}
				return admin.IndexerTestReport{}, nil
			}
			if a.indexers != nil {
				cfg := a.cfg.Read()
				rep, err := a.indexers.TestIndexerDetailed(ctx, cfg.IndexerWithProwlarrKey(ix), cfg.ClientIdentity)
				return toAdminTestReport(rep), err
			}
			cfg := a.cfg.Get()
			rep, err := newznab.TestDetailedWithOptions(ctx, ix, newznab.Options{
				ClientIdentity: cfg.ClientIdentity,
				ProwlarrURL:    cfg.Prowlarr.URL,
			})
			return toAdminTestReport(rep), err
		},
		TestIndexerIdentityDetailed: func(ctx context.Context, ix config.Indexer, policy config.ClientIdentity) (admin.IndexerTestReport, error) {
			if a.indexers != nil {
				rep, err := a.indexers.TestIndexerCapsDetailed(ctx, a.cfg.Read().IndexerWithProwlarrKey(ix), policy)
				return toAdminTestReport(rep), err
			}
			cfg := a.cfg.Get()
			rep, err := newznab.TestCapsDetailedWithOptions(ctx, ix, newznab.Options{
				ClientIdentity: policy,
				ProwlarrURL:    cfg.Prowlarr.URL,
			})
			return toAdminTestReport(rep), err
		},
		IndexerPreview: func(req admin.IndexerPreviewRequest) (any, error) {
			cfg := a.cfg.Get()
			return newznab.PreviewRequestIdentity(newznab.PreviewInput{
				Rule:          req.Rule,
				Rules:         req.Rules,
				HasRules:      req.HasRules,
				Indexer:       req.Indexer,
				SavedIndexers: cfg.Indexers,
				SavedPolicy:   cfg.ClientIdentity,
			})
		},
		TestDebrid: func(ctx context.Context, p config.DebridProvider) error {
			if a.debrid == nil {
				return core.ErrNotAvailable
			}
			return a.debrid.Test(ctx, p)
		},
		TestTMDB: func(ctx context.Context, key string) error {
			if a.tmdb != nil {
				return a.tmdb.TestKey(ctx, key)
			}
			c := tmdb.New(key, a.log.With("component", "tmdb"))
			defer c.Close()
			_, err := c.Configuration(ctx)
			return err
		},
		TestOpenSubtitles: subtitles.Test,
		TestSubDL:         subtitles.TestSubDL,
		TestSubSource:     subtitles.TestSubSource,
		TestNapisy24:      subtitles.TestNapisy24,
		TestNapiProjekt:   subtitles.TestNapiProjekt,
		TestTrakt:         trakt.Test,
		TestIntroDB: func(ctx context.Context, apiKey string) error {
			return markers.Probe(ctx, "", apiKey)
		},
		TestSkipDB: func(ctx context.Context, apiKey string) error {
			return markers.ProbeSkipDB(ctx, "", apiKey)
		},
		LLMHealth: &a.llmHealth,
		TestLLM: func(ctx context.Context, c config.LLM) error {
			c.Enabled = true // test the settings before the owner switches them on
			_, err := llm.NewClient(llm.ClientOptions{Health: &a.llmHealth, Config: c, Logger: a.log.With("component", "llm")}).Chat(ctx,
				[]llm.Message{{Role: "user", Content: "Reply with the word ok."}}, false)
			return err
		},
		LLMModels: func(ctx context.Context, c config.LLM) ([]admin.LLMModel, error) {
			models, err := llm.NewClient(llm.ClientOptions{Config: c, Logger: a.log.With("component", "llm")}).Models(ctx)
			out := make([]admin.LLMModel, len(models))
			for i, m := range models {
				out[i] = admin.LLMModel{ID: m.ID, Label: m.Label}
			}
			return out, err
		},
		SessionsStatus: func(ctx context.Context) any {
			return a.ownerSessionStatusesWithBudget((ownerPlayback{Playback: a.playback, app: a}).consoleSessions(ctx))
		},
		CacheStatus:          a.cacheStatus,
		CacheRestartRequired: a.cacheRestartRequired,
		ProvidersStatus: func(context.Context) any {
			if a.fetcher == nil {
				return nil
			}
			return a.fetcher.Stats()
		},
		IndexersStatus: func(ctx context.Context) any {
			if a.indexers == nil {
				return nil
			}
			r, err := a.indexers.Remaining(ctx)
			if err != nil {
				return map[string]string{"error": err.Error()}
			}
			if len(r) == 0 {
				return []any{} // reported, and none is set up
			}
			return r
		},
		CatalogStatus:      a.catalogStatus,
		PauseTierMigration: a.catalog.SetTierMigrationPaused,
		StartCatalogSync: func(ctx context.Context) error {
			return a.catalog.StartFullSync(ctx, a.catalogJobs)
		},
		ResumeCatalogRetier: func() { a.catalog.ResumeRetier(a.catalogJobs) },
		CatalogBarsChanged: func(prev, next config.Catalog) {
			ctx, cancel := context.WithTimeout(a.catalogJobs, 5*time.Second)
			defer cancel()
			if err := a.catalog.BrowseBarsChanged(ctx, a.catalogJobs, prev, next); err != nil {
				a.log.Warn("catalog: queue browse re-tier", "err", err)
			}
		},
		CheckPlexRemote: func(ctx context.Context) (any, error) { return a.checkRemoteAccess(ctx) },
		RemoteStatus:    func(ctx context.Context) any { return a.remoteStatus(ctx) },
		SystemLoad:      a.systemLoadStatus,
		RetestHardware:  a.retestHardware,
		HWAccelStatus: func(context.Context) any {
			if a.transcoder == nil {
				return map[string]string{"error": "ffmpeg not found"}
			}
			accel := a.transcoder.CurrentHWAccel()
			limit := a.transcoder.EncoderLimitStatus()
			hw := map[string]any{"os": runtime.GOOS, "arch": runtime.GOARCH, "hwaccel": accel, "ffmpeg": a.transcoder.Version(), "enhancement": a.transcoder.EnhancementStatus(),
				"videoEncoderLimit": limit.Effective, "videoEncoderLimitAutomatic": limit.Automatic, "videoEncoderLimitMeasured": limit.Measured}
			if vendor := transcode.GPUVendor(accel.Device); vendor != "" {
				hw["vendor"] = vendor
			}
			cap := a.transcoder.Capability()
			if cap.Reason != "" {
				hw["reason"] = cap.Reason
			}
			if cap.Testing {
				hw["testing"] = true
			}
			if cap.Notice != "" {
				hw["notice"] = cap.Notice
				hw["noticeInformational"] = cap.NoticeInformational
			}
			if cap.PlaybackError != "" {
				hw["playbackError"] = cap.PlaybackError
			}
			if cap.HardwareToneMap != nil {
				hw["hardwareToneMap"] = *cap.HardwareToneMap
			}
			if len(cap.ToneMap) > 0 {
				hw["toneMap"] = cap.ToneMap
			}
			if len(cap.Colour) > 0 {
				hw["colour"] = cap.Colour
			}
			hw["filtersProbed"] = cap.FiltersProbed
			hw["hardwareVerdicts"] = a.transcoder.HardwareVerdicts()
			return hw
		},
		DatabaseCheck:         a.checkDatabase,
		DatabaseCompactStatus: a.compactionStatus,
		MaintenanceStatus:     a.maintenanceStatus,
		RunMaintenance:        a.requestMaintenance,
		DatabaseCompact:       a.startCompaction,
		ExtraStatus: map[string]admin.StatusFunc{
			"catalog-jobs": a.catalog.JobsStatus,
			"stream": func(context.Context) any {
				if a.engine == nil {
					return nil
				}
				return a.engine.Stats()
			},
			"widget": a.widgetStatus,
			"prefetch": func(context.Context) any {
				if a.prefetch == nil {
					return nil
				}
				return a.prefetch.Stats()
			},
			"debrid": a.debridStatus,
			"keep":   a.keepStatus,
			"sources": func(context.Context) any {
				if a.resolver == nil {
					return nil
				}
				return map[string]any{"startup": a.resolver.SourceStartups()}
			},
			"database":      a.databaseStatus,
			"upload-budget": a.uploadBudgetStatus,
			"updates":       a.updateStatus,
			"storage":       a.storageStatus,
			"clients":       a.clientsStatus,
			"artwork":       a.artworkStatus,
		},
		ResolverTraces: func(context.Context) (any, error) {
			if a.resolver == nil {
				return nil, nil
			}
			return a.resolver.ConsoleTraces(), nil
		},
		Users:            a.users,
		ViewerDirectory:  a.viewerDirectory,
		ViewerRecordByID: a.viewerRecordByID,
		Personalization:  a.personalize,
		Collections:      a.collections,
		CollectionViewerCount: func(ctx context.Context, viewer *core.User, library core.LibraryID, sp core.CollectionSpec) (int, error) {
			if a.frontends == nil || a.frontends.velaExperience == nil {
				return 0, core.ErrNotAvailable
			}
			return a.frontends.velaExperience.Service.CollectionViewerCount(ctx, viewer, library, sp)
		},
		AddonCatalogImports: func() admin.AddonCatalogImporter {
			if a.pluginsRT == nil || a.pluginsRT.catalogImports == nil {
				return nil
			}
			return a.pluginsRT.catalogImports
		}(),
		CatalogHelper:      a.collections,
		CatalogTags:        a.catalog,
		TitleManagement:    a,
		MetadataSources:    a.metadataSources,
		PluginTitleDetail:  a.pluginTitleDetail,
		PluginArtwork:      a.readPluginArtworkForPlugin,
		ViewerCatalogRules: a.catalog,
		TitleSchedules:     a.catalog,
		OwnEpisodeFile: func(ctx context.Context, show core.RatingKey, season, episode int) bool {
			media := a.localMediaService()
			return media != nil && media.HasLocalFile(ctx, localmedia.IdentityFromIDs(core.IDs{TMDB: show.TMDB()}, "episode"), season, episode)
		},
		WaitingReleaseKeys: func(ctx context.Context) []core.RatingKey {
			if a.availability == nil {
				return nil
			}
			return a.availability.HiddenMovies(ctx)
		},
		CatalogVisibility: func(ctx context.Context, specs []core.LibraryExclusion, fallback string, libraryID core.LibraryID) (any, error) {
			if libraryID > 0 && a.libraries != nil {
				lib, err := a.libraries.Get(ctx, libraryID)
				if err != nil {
					return nil, err
				}
				if lib.Source == core.LibraryPlugin {
					if a.pluginsRT == nil || a.pluginsRT.pluginitems == nil {
						return nil, core.ErrNotFound
					}
					return a.pluginsRT.pluginitems.PreviewVisibility(ctx, lib, specs, fallback)
				}
				sf := libraryScopeFilter(lib, core.Filter{RuleVisibility: "all"})
				return a.catalog.PreviewVisibilityScoped(ctx, specs, fallback, &sf)
			}
			return a.catalog.PreviewVisibilityPolicy(ctx, specs, fallback)
		},
		LibraryBrowseFilter: func(ctx context.Context, libraryID core.LibraryID, req core.Filter) (core.Filter, error) {
			if a.libraries == nil {
				return req, core.ErrNotFound
			}
			lib, err := a.libraries.Get(ctx, libraryID)
			if err != nil {
				return req, err
			}
			return libraryScopeFilter(lib, req), nil
		},
		Images: a.images,
		CatalogPoster: func(ctx context.Context, key core.RatingKey, width int) ([]byte, string, error) {
			title, err := a.catalog.StoredPosterTitle(ctx, key)
			if err != nil || title == nil || title.PosterPath == "" || key.IsPluginKey() ||
				(title.Type != core.TypeMovie && title.Type != core.TypeShow) {
				return nil, "", core.ErrNotFound
			}
			return a.images.GetCatalogPoster(ctx, title, title.PosterPath, title.Language, width)
		},
		TitlePosters:          a.titlePosters(),
		MediUX:                a.mediuxArtwork(),
		OwnerArtwork:          a.artwork,
		PlexWatch:             a.plexWatchAPI(),
		Trakt:                 a.traktAPI(),
		TraktWatchlistFull:    a.traktWatchlistFull,
		PlexServers:           a.plexServersAPI(),
		MediaServers:          a.mediaServers,
		SharePlexViewer:       a.sharePlexViewer,
		SharePlexViewerNoSync: a.sharePlexViewerNoSync,
		SyncPlexFriends:       a.syncPlexFriends,
		ListPlexUsers:         a.listPlexUsers,
		Prerolls:              a.prerollAdmin(),
	}
	if a.stats != nil {
		deps.ActivityStats = a.stats
	}
	if a.users != nil {
		deps.EnsurePlexFriend = a.users.EnsurePlexFriend
	}
	// Optional role-owned dependencies stay absent until a real local or private
	// service supplies them. This preserves console/auth/config/catalog without
	// constructing provider transports on a server-only node.
	if a.fetcher == nil {
		deps.TestUsenet = nil
		deps.ProvidersStatus = nil
	}
	if a.indexers == nil {
		deps.TestIndexer = nil
		deps.TestIndexerDetailed = nil
		deps.IndexersStatus = nil
	}
	if a.debrid == nil {
		deps.TestDebrid = nil
		delete(deps.ExtraStatus, "debrid")
	}
	if a.cache == nil {
		deps.CacheStatus = nil
		deps.CacheRestartRequired = nil
		delete(deps.ExtraStatus, "storage")
	}
	if a.engine == nil {
		delete(deps.ExtraStatus, "stream")
	}
	if a.playback == nil {
		delete(deps.ExtraStatus, "widget")
	}
	if a.prefetch == nil {
		delete(deps.ExtraStatus, "prefetch")
	}
	if a.resolver == nil {
		deps.ResolverTraces = nil
		delete(deps.ExtraStatus, "sources")
	}
	if a.load == nil {
		deps.SystemLoad = nil
	}
	a.remoteSourceAdminDeps(&deps)
	deps.ProxyAuth = a.proxyAuth
	if local != nil && grants != nil {
		reset := &ownerConsoleReset{
			codes: newRecovery(a.opts.DataDir, nil, a.baseLog),
			app:   a, local: local, grants: grants,
		}
		deps.OwnerResetAvailable = reset.available
		deps.OwnerReset = reset.serve
	}
	cfg := a.cfg.Read()
	if carry := a.opts.setupCode; carry != nil && carry.code != nil && a.proxyAuth == nil && !cfg.SetupComplete {
		deps.SetupCode = carry.code
	} else {
		deps.SetupCode = admin.NewSetupCode(a.opts.DataDir, a.log,
			a.proxyAuth == nil && !cfg.SetupComplete && !cfg.Plex.Claimed && !deps.OwnerConfigured(context.Background()))
		if carry != nil {
			carry.code = deps.SetupCode
		}
	}
	if a.streamRT != nil {
		deps.ConsoleStream = a.streamRT.hub
	}
	h := admin.NewHandler(deps)
	a.adminRoutes = h
	if a.streamRT != nil {
		a.streamRT.SetDashboard(h.SnapshotDashboard)
		if a.cfg != nil {
			a.cfg.Subscribe(func(config.Config) {
				a.publishDashboard()
			})
		}
	}
	a.startCatalogStatus()
	// A preview can wait for a fresh personalization model. Reserve the
	// client catalogue slots for interactive pages even while previews run.
	console := catalogueDeadline("console", consoleSaves(sourceOwnerContext(h)), semaphore.NewWeighted(1), nil, nil, nil)
	if a.proxyAuth != nil {
		return console
	}
	return lanOnly(a.log, a.lanRefusalLimiter(), console, a.cfg.TrustedProxyCIDRs, a.cfg.AllowRemoteConsole, h.RemoteSetupAccess)
}

// consoleSaves lets whatever somebody saves in the console wait for the database:
// settings, users, libraries, collections, plugins and all else.
func consoleSaves(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			r = r.WithContext(store.WithPersonSave(r.Context()))
		}
		next.ServeHTTP(w, r)
	})
}

func (a *App) plexWatchAPI() admin.PlexWatch {
	if a.plexWatch == nil {
		return nil
	}
	return plexWatchAdmin{a.plexWatch}
}

func (a *App) sharePlexViewerNoSync(ctx context.Context, usernameOrEmail string, userID int64) error {
	if a.plextv == nil {
		return errors.New("plextv: client not initialized")
	}
	cfg := a.cfg.Get()
	token := cfg.Plex.Token
	if token == "" {
		return errors.New("plextv: plex token not configured")
	}
	if cfg.Server.MachineIdentifier == "" {
		return errors.New("plextv: server machine identifier not configured")
	}
	return a.plextv.ShareServer(ctx, token, usernameOrEmail, userID, nil)
}

func (a *App) syncPlexFriends(ctx context.Context) error {
	if a.registrar == nil {
		return nil
	}
	return a.registrar.SyncFriendsNow(ctx)
}

func (a *App) listPlexUsers(ctx context.Context) ([]plextv.SharedUser, error) {
	if a.plextv == nil {
		return nil, nil
	}
	var (
		mu              sync.Mutex
		dir             = plextv.NewSharedUserDirectory()
		accountCount    int
		serverUserCount int
		sharedCount     int
		homeCount       int
		pmsCount        int
		communityCount  int
		communityList   []plextv.CommunityFriend
	)
	cfg := a.cfg.Get()
	etherToken := cfg.Plex.Token
	ownerUsername := strings.TrimSpace(cfg.Plex.OwnerUsername)
	ownerPlexID := cfg.Plex.OwnerPlexID

	var wg sync.WaitGroup
	seenAccountTokens := make(map[string]bool)
	fetchAccountSources := func(tok, label string, includeHomeAdmin bool) {
		if tok == "" || seenAccountTokens[tok] {
			return
		}
		seenAccountTokens[tok] = true

		wg.Go(func() {
			if users, err := a.plextv.AccountUsers(ctx, tok); err == nil {
				mu.Lock()
				accountCount += len(users)
				mu.Unlock()
				dir.Merge(users...)
			} else {
				a.log.Warn("list plex.tv account users error", "source", label, "err", err)
			}
		})
		wg.Go(func() {
			if users, err := a.plextv.SharedServerUsers(ctx, tok); err == nil {
				mu.Lock()
				sharedCount += len(users)
				mu.Unlock()
				dir.Merge(users...)
			} else {
				a.log.Warn("list plex.tv shared server users error", "source", label, "err", err)
			}
		})
		wg.Go(func() {
			if homes, err := a.plextv.HomeUsers(ctx, tok); err == nil {
				mapped := make([]plextv.SharedUser, 0, len(homes))
				for _, h := range homes {
					if h.ID <= 0 {
						continue
					}
					if !includeHomeAdmin && h.HomeAdmin {
						continue
					}
					if ownerPlexID > 0 && h.ID == ownerPlexID {
						continue
					}
					mapped = append(mapped, plextv.SharedUser{
						PlexID:       h.ID,
						UUID:         h.UUID,
						Username:     h.Username,
						Title:        h.Title,
						FriendlyName: h.Friendly,
						Thumb:        h.Thumb,
						Home:         true,
						Restricted:   h.Restricted,
					})
				}
				mu.Lock()
				homeCount += len(mapped)
				mu.Unlock()
				dir.Merge(mapped...)
			} else {
				a.log.Warn("list plex.tv home users error", "source", label, "err", err)
			}
		})
	}

	if etherToken != "" {
		fetchAccountSources(etherToken, "ether", false)
		wg.Go(func() {
			if users, err := a.plextv.Users(ctx, etherToken); err == nil {
				mu.Lock()
				serverUserCount += len(users)
				mu.Unlock()
				dir.Merge(users...)
			} else {
				a.log.Warn("list ether plex.tv users error", "err", err)
			}
		})
		wg.Go(func() {
			cFriends, err := a.plextv.CommunityFriends(ctx, etherToken)
			if err != nil {
				a.log.Debug("list plex community friends error", "err", err)
				return
			}
			if len(cFriends) == 0 {
				return
			}
			mu.Lock()
			communityList = cFriends
			communityCount = len(cFriends)
			mu.Unlock()
		})
	}

	if a.plexServers != nil {
		if err := a.plexServers.ForEachServerCredential(ctx, func(serverID int64, machineID, ownerName, pmsToken string) {
			sameOwner := ownerName != "" && ownerUsername != "" && strings.EqualFold(strings.TrimSpace(ownerName), ownerUsername)
			fetchAccountSources(pmsToken, "pms", !sameOwner)
			if machineID == "" {
				return
			}
			id := a.plextv.Identity()
			id.ClientIdentifier = machineID
			pmsClient := a.plextv.WithIdentity(id)
			wg.Go(func() {
				if users, err := pmsClient.Users(ctx, pmsToken); err == nil {
					mu.Lock()
					pmsCount += len(users)
					mu.Unlock()
					dir.Merge(users...)
				} else {
					a.log.Warn("list pms plex.tv users error", "serverId", serverID, "err", err)
				}
			})
		}); err != nil {
			a.log.Warn("list connected pms servers error", "err", err)
		}
	}

	wg.Wait()

	dir.EnrichCommunity(communityList)
	out := dir.Users()

	a.log.Debug("resolved plex.tv user directory",
		"total", len(out),
		"accountUsers", accountCount,
		"serverUsers", serverUserCount,
		"sharedServerUsers", sharedCount,
		"homeUsers", homeCount,
		"pmsServerUsers", pmsCount,
		"communityFriends", communityCount,
	)
	return out, nil
}

func (a *App) sharePlexViewer(ctx context.Context, usernameOrEmail string, userID int64) error {
	if err := a.sharePlexViewerNoSync(ctx, usernameOrEmail, userID); err != nil {
		return err
	}
	_ = a.syncPlexFriends(ctx)
	return nil
}

// debridStatus is provider health, counters and latency EWMAs plus the
// streaming engine's counters.
// artworkStatus describes only the node serving this dashboard snapshot.
func (a *App) artworkStatus(context.Context) any {
	status := struct {
		Failing []artwork.HostHealth `json:"failing"`
		Node    string               `json:"node,omitempty"`
	}{Failing: a.images.FailingHosts()}
	if a.clustered() {
		self := a.cluster.Self()
		status.Node = self.Name
		if status.Node == "" {
			status.Node = self.ID
		}
	}
	return status
}

func (a *App) readyCheck(context.Context) (bool, string) {
	if a.nodeDraining() {
		return false, "draining"
	}
	// A balancer that takes a server out ends its plays, which go on without the
	// database. So a server leaves only for one that has said it reaches it.
	if a.dbAvail != nil && a.dbAvail.Down() && (!a.clustered() || a.databaseElsewhere()) {
		return false, "database_unavailable"
	}
	if p := a.deployment; p != nil && !p.settings.Roles.FullServer() && !p.ready.Load() {
		if loss := p.readinessLoss.Load(); loss != nil && loss.reason != "" {
			return false, string(loss.reason)
		}
		return false, "not_ready"
	}
	return true, ""
}

func (a *App) systemLoadStatus(context.Context) any {
	if a.load == nil {
		return nil
	}
	snapshot := a.load.Snapshot()
	snapshot.MemoryTargetBytes = hoststat.MemoryTargetBytes()
	return snapshot
}

func (a *App) retestHardware() {
	if a.transcoder != nil {
		a.transcoder.RetestHardware()
	}
	if a.deployment != nil && a.deployment.encoder != nil {
		a.deployment.encoder.RetestHardware()
	}
}

func (a *App) debridStatus(context.Context) any {
	if a.debrid == nil {
		return nil
	}
	st := a.debrid.Status()
	if a.media != nil {
		es := a.media.Stats()
		st.Engine = &es
	}
	return st
}

func (a *App) cacheStatus(context.Context) any {
	if a.cache == nil {
		return nil
	}
	used, budget := a.cache.Usage()
	return map[string]any{"used": used, "budget": budget, "mode": a.cfg.Read().Cache.Mode}
}

// plexAuth adapts the plex.tv PIN sign-in and claim flow to the wizard.
type plexAuth struct {
	app       *App
	mu        sync.Mutex
	pins      map[string]*plextv.PIN
	userToken string
}

func (p *plexAuth) client() *plextv.Client { return p.app.registrar.SignInClient() }

func (p *plexAuth) StartPIN(ctx context.Context) (id, code, authURL string, err error) {
	pin, err := p.client().CreatePIN(ctx)
	if err != nil {
		return "", "", "", err
	}
	id = strconv.FormatInt(pin.ID, 10)
	p.mu.Lock()
	rememberPIN(p.pins, id, pin)
	p.mu.Unlock()
	return id, pin.Code, p.client().AuthURL(pin, ""), nil
}

func (p *plexAuth) PollPIN(ctx context.Context, id string) (bool, error) {
	p.mu.Lock()
	pin := p.pins[id]
	if pin != nil && !pin.ExpiresAt.IsZero() && !time.Now().Before(pin.ExpiresAt) {
		delete(p.pins, id)
		pin = nil
	}
	p.mu.Unlock()
	if pin == nil {
		return false, errors.New("unknown sign-in request; start again")
	}
	got, err := p.client().CheckPIN(ctx, pin.ID, pin.Code)
	if err != nil {
		return false, err
	}
	if got.AuthToken == "" {
		return false, nil
	}
	acct, err := p.client().User(ctx, got.AuthToken)
	if err != nil {
		return false, fmt.Errorf("plex.tv account: %w", err)
	}
	ownerRejected := false
	if err := p.app.cfg.Update(func(c *config.Config) error {
		if c.Plex.Claimed && c.Plex.OwnerPlexID != 0 && c.Plex.OwnerPlexID != acct.ID {
			ownerRejected = true
			return errors.New("this Plex account does not own the server; sign in as the existing owner")
		}
		if !c.Plex.Claimed {
			c.Plex.Token = ""
		}
		c.Plex.OwnerPlexID = acct.ID
		c.Plex.OwnerUsername = acct.Username
		return nil
	}); err != nil {
		if ownerRejected {
			p.mu.Lock()
			delete(p.pins, id)
			p.mu.Unlock()
		}
		return false, err
	}
	p.mu.Lock()
	p.userToken = got.AuthToken
	delete(p.pins, id)
	p.mu.Unlock()
	return true, p.app.users.BootstrapOwner(ctx, p.app.cfg.Get().Plex)
}

func (p *plexAuth) Claim(ctx context.Context) error {
	p.mu.Lock()
	tok := p.userToken
	p.mu.Unlock()
	if tok == "" {
		tok = p.app.cfg.Get().Plex.Token
	}
	if tok == "" {
		return errors.New("sign in to plex.tv first")
	}
	if _, err := p.app.registrar.Claim(ctx, tok); err != nil {
		return err
	}
	p.mu.Lock()
	if p.userToken == tok {
		p.userToken = ""
	}
	p.mu.Unlock()
	return p.app.users.BootstrapOwner(ctx, p.app.cfg.Get().Plex)
}

func (p *plexAuth) ClaimWithCode(ctx context.Context, code string) error {
	return p.app.registrar.ClaimWithCode(ctx, strings.TrimSpace(code), false)
}

func (p *plexAuth) Status() any { return p.app.registrar.Status() }

func (p *plexAuth) SyncFriends(ctx context.Context) error {
	return p.app.registrar.SyncFriendsNow(ctx)
}

// plexSignIn is the admin login: a plex.tv PIN whose token the admin
// handler accepts only if it belongs to the owner. Unlike plexAuth it
// changes no settings.
type plexSignIn struct {
	app  *App
	mu   sync.Mutex
	pins map[string]*plextv.PIN
}

func (p *plexSignIn) StartPIN(ctx context.Context, forwardURL string) (id, code, authURL string, err error) {
	c := p.app.registrar.SignInClient()
	pin, err := c.CreatePIN(ctx)
	if err != nil {
		return "", "", "", err
	}
	id = strconv.FormatInt(pin.ID, 10)
	p.mu.Lock()
	rememberPIN(p.pins, id, pin)
	p.mu.Unlock()
	return id, pin.Code, c.AuthURL(pin, forwardURL), nil
}

func (p *plexSignIn) PINToken(ctx context.Context, id string) (string, error) {
	// AuthToken is written under mu by a concurrent poll; read it there too.
	p.mu.Lock()
	pin := p.pins[id]
	var token string
	if pin != nil {
		token = pin.AuthToken
	}
	p.mu.Unlock()
	if pin == nil || (!pin.ExpiresAt.IsZero() && time.Now().After(pin.ExpiresAt)) {
		return "", errors.New("unknown sign-in request")
	}
	if token != "" {
		return token, nil
	}
	got, err := p.app.registrar.SignInClient().CheckPIN(ctx, pin.ID, pin.Code)
	if err != nil {
		return "", err
	}
	if got.AuthToken != "" {
		p.mu.Lock()
		pin.AuthToken = got.AuthToken
		p.mu.Unlock()
	}
	return got.AuthToken, nil
}

// rememberPIN bounds abandoned sign-ins even if the upstream omits an expiry.
// The caller holds the map's mutex. Discard the oldest pending request when
// the cap is reached; its browser can start a new sign-in.
func rememberPIN(pins map[string]*plextv.PIN, id string, pin *plextv.PIN) {
	now := time.Now()
	deadline := now.Add(10 * time.Minute)
	if pin.ExpiresAt.IsZero() || pin.ExpiresAt.After(deadline) {
		pin.ExpiresAt = deadline
	}
	for k, v := range pins {
		if v == nil || (!v.ExpiresAt.IsZero() && !now.Before(v.ExpiresAt)) {
			delete(pins, k)
		}
	}
	const maxPINs = 256
	for len(pins) >= maxPINs {
		oldest := ""
		var at time.Time
		for k, v := range pins {
			if oldest == "" || v.ExpiresAt.Before(at) {
				oldest, at = k, v.ExpiresAt
			}
		}
		delete(pins, oldest)
	}
	pins[id] = pin
}

// Keep historical/imported identities visible without changing active membership.
func (a *App) viewerDirectory(ctx context.Context) ([]admin.ViewerRecord, error) {
	stored, err := a.users.AllUsers(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]admin.ViewerRecord, 0, len(stored))
	for _, u := range stored {
		out = append(out, ownerViewerRecord(u))
	}
	return out, nil
}

func (a *App) viewerRecordByID(id int64) (admin.ViewerRecord, error) {
	u, err := a.users.UserInfoByID(id)
	if err != nil {
		return admin.ViewerRecord{}, err
	}
	return ownerViewerRecord(u), nil
}

func ownerViewerRecord(u auth.UserInfo) admin.ViewerRecord {
	return admin.ViewerRecord{User: u.User, Active: u.Active, Origin: u.Origin, Home: u.Home,
		OwnerEnabled: u.OwnerEnabled, PlexShared: u.PlexShared, HasPlex: u.HasPlex}
}

// pluginTitleDetail resolves a plugin-library rating key for the console's
// GET /ether/api/catalog/title/{key} route without triggering live container
// expansion. Child items without their own artwork (such as music tracks under
// an album) inherit HTTP(S) poster/backdrop URLs from their nearest ancestor.
func (a *App) pluginTitleDetail(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	if a == nil || !key.IsPluginKey() || a.pluginsRT == nil || a.pluginsRT.kindCatalog == nil {
		return nil, core.ErrNotFound
	}
	lookupCtx := core.WithNoContainerExpand(ctx)
	piv, err := a.pluginsRT.kindCatalog.Item(lookupCtx, key)
	if err != nil {
		return nil, err
	}
	title := piv.Title
	poster, backdrop := pluginItemArtwork(piv)
	if poster == "" || backdrop == "" {
		seen := map[core.RatingKey]bool{key: true}
		queue := make([]core.RatingKey, 0, len(title.MediaParents)+2)
		enqueueAncestors := func(t core.Title) {
			if t.ParentKey != 0 {
				queue = append(queue, t.ParentKey)
			}
			for _, p := range t.MediaParents {
				if p.Key != 0 {
					queue = append(queue, p.Key)
				}
			}
			if t.ShowKey != 0 {
				queue = append(queue, t.ShowKey)
			}
		}
		enqueueAncestors(title)
		const maxAncestorLookups = 8
		for i := 0; i < len(queue) && len(seen) <= maxAncestorLookups; i++ {
			ancKey := queue[i]
			if !ancKey.IsPluginKey() || seen[ancKey] {
				continue
			}
			seen[ancKey] = true
			anc, aerr := a.pluginsRT.kindCatalog.Item(lookupCtx, ancKey)
			if aerr != nil {
				continue
			}
			ap, ab := pluginItemArtwork(anc)
			if poster == "" && ap != "" {
				poster = ap
			}
			if backdrop == "" && ab != "" {
				backdrop = ab
			}
			if poster != "" && backdrop != "" {
				break
			}
			enqueueAncestors(anc.Title)
		}
	}
	if title.Type == core.TypeEpisode && pluginHTTPURL(title.StillPath) == "" {
		title.StillPath = ""
	}
	if pluginHTTPURL(title.PosterPath) == "" && poster != "" {
		title.PosterPath = poster
	}
	if pluginHTTPURL(title.BackdropPath) == "" && backdrop != "" {
		title.BackdropPath = backdrop
	}
	return &title, nil
}

func pluginHTTPURL(raw string) string {
	u := strings.TrimSpace(raw)
	if strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
		return u
	}
	return ""
}

func pluginItemArtwork(piv experience.PluginItemView) (poster, backdrop string) {
	t := piv.Title
	if t.Type == core.TypeEpisode {
		poster = pluginHTTPURL(t.StillPath)
	}
	if poster == "" {
		poster = pluginHTTPURL(t.PosterPath)
	}
	backdrop = pluginHTTPURL(t.BackdropPath)
	if poster != "" && backdrop != "" {
		return poster, backdrop
	}
	var thumb, fallback string
	for _, img := range piv.Images {
		u := pluginHTTPURL(img.Path)
		if u == "" {
			continue
		}
		switch img.Kind {
		case frontend.ImagePoster:
			if poster == "" {
				poster = u
			}
		case frontend.ImageThumb:
			if thumb == "" {
				thumb = u
			}
		case frontend.ImageBackdrop:
			if backdrop == "" {
				backdrop = u
			}
		case frontend.ImageLogo, frontend.ImageBanner:
		default:
			if fallback == "" {
				fallback = u
			}
		}
	}
	if poster == "" {
		if thumb != "" {
			poster = thumb
		} else if fallback != "" {
			poster = fallback
		}
	}
	return poster, backdrop
}

func toAdminTestReport(rep newznab.TestReport) admin.IndexerTestReport {
	return admin.IndexerTestReport{
		Profile:     rep.Profile,
		RuleID:      rep.RuleID,
		UserAgent:   rep.UserAgent,
		RequestType: rep.RequestType,
		Route:       rep.Route,
		Note:        rep.Note,
	}
}

// ownMedia reports whether the server has folders of the owner's or Live TV.
func (a *App) ownMedia(ctx context.Context) admin.OwnMedia {
	var own admin.OwnMedia
	if a.localMedia != nil {
		own.Folders = a.localMedia.HasFolders(ctx)
	}
	own.LiveTV = a.livetv != nil && a.livetv.Enabled()
	return own
}
