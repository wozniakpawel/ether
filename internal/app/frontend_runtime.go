package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/builtinfrontends"
	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/diagnostics"
	"github.com/braedonsaunders/ether/internal/egress"
	experiencepkg "github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/compactids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/authhdr"
	"github.com/braedonsaunders/ether/internal/frontend/kit/clientnet"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontends/plex"
	"github.com/braedonsaunders/ether/internal/frontends/vela"
	"github.com/braedonsaunders/ether/internal/frontends/xtream"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/mediacheck"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/sessions"
	"github.com/braedonsaunders/ether/internal/startup"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/trackprefs"
	"github.com/braedonsaunders/ether/internal/updater"
	"github.com/braedonsaunders/ether/internal/watchparty"
)

// plexDiscovery is the injected discovery responder for the main listener.
type plexDiscovery interface {
	Start(context.Context) error
	Stop()
}

// frontendRuntime keeps the owner listener independent from protocol mounts.
type frontendRuntime struct {
	app            *App
	registry       *frontend.Registry
	siloExperience *surfaceExperience
	velaExperience *surfaceExperience

	// The Designer reads the same row service without a client’s presentation settings.
	designerExperience *surfaceExperience
	parties            atomic.Pointer[watchparty.Engine]

	plex           plex.Frontend
	control        *frontendControl
	events         *sessions.EventBus
	broker         *sessions.Broker
	pollLimiter    *identity.LoginLimiter
	stateUnsub     func()
	artworkWait    func()
	authReader     *sql.DB
	ctx            context.Context
	cancel         context.CancelFunc
	mu             sync.Mutex
	lifecycleMu    sync.Mutex
	lan            lanCheck
	lanChecking    bool
	lanGeneration  uint64
	discoveryError string
	runCtx         context.Context
	mainAddr       net.Addr
	consoleAddr    net.Addr
	consoleOnMain  bool
	gdmRunning     bool
	discovery      plexDiscovery
	newDiscovery   func() plexDiscovery
	closed         bool
}

// pieceWait is how long a piece of a running play waits for a database that
// hangs. The outage monitor needs seconds to be sure of one, and a piece can be
// a second long.
const pieceWait = 500 * time.Millisecond

// pieceKeeper lets the pieces of a running play go on with their last answers.
func (a *App) pieceKeeper() mediacheck.Keeper {
	return mediacheck.Keeper{Down: a.dbAvail.Down, Alone: func() bool { return a.liveTVAloneNow() || a.databaseAwayForAll() }, Window: livetv.LoginPlaceFor, Patience: pieceWait, Now: time.Now, Reach: func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		return a.db.PingContext(ctx)
	}}
}

func newFrontendRuntime(a *App, cfg config.Config) (*frontendRuntime, error) {
	// The sealer opens app-login passwords for clients that prove them with
	// a salted hash token (query-credential frontend adapters).
	grants, err := identity.NewGrants(a.db, a.users, 30*24*time.Hour, nil, a.cfg)
	if err != nil {
		return nil, err
	}
	local, err := identity.NewLocal(a.db)
	if err != nil {
		return nil, err
	}
	apiKeys, err := a.apiKeyStore()
	if err != nil {
		return nil, err
	}
	login, err := identity.NewLoginLimiter(a.db, 15*time.Minute, 30, 8, nil)
	if err != nil {
		return nil, err
	}
	appLogin, err := identity.NewAppLoginLimiter(a.db, 15*time.Minute, 30, 8, nil)
	if err != nil {
		return nil, err
	}
	poll, err := identity.NewPollLimiter(a.db, time.Minute, 120, 60, nil)
	if err != nil {
		return nil, err
	}
	quick, err := identity.NewQuickConnect(a.db, 10*time.Minute, 30*24*time.Hour, nil)
	if err != nil {
		return nil, err
	}
	a.wireSignInProviders(local, grants)
	quick.SetViewerRecheck(grants.RecheckSignIn)
	a.wireIdentityLocal(local)
	a.wireIdentityGrants(grants)
	a.wireIdentityLimiter(login, "login")
	a.wireIdentityLimiter(appLogin, "app-login")
	a.wireIdentityLimiter(poll, "poll")
	a.wireIdentityQuickConnect(quick)
	times := grants.ViewerTimes()
	resolver, err := identity.NewResolver(map[string]identity.Authenticator{"plex": a.users}, grants)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &frontendRuntime{app: a, ctx: ctx, cancel: cancel, events: a.sessionEvents, consoleOnMain: true, pollLimiter: poll, discovery: a.gdm, newDiscovery: func() plexDiscovery { return a.newGDMResponder() }}
	initialized := false
	defer func() {
		if !initialized {
			r.close()
		}
	}()

	r.broker, err = a.newSessionBroker(r.events, grants)
	if err != nil {
		return nil, err
	}
	if a.sqliteMonitor != nil {
		reader, err := store.OpenSQLiteReader(filepath.Join(a.opts.DataDir, "ether.db"), 4)
		if err != nil {
			return nil, fmt.Errorf("open credential reader: %w", err)
		}
		r.authReader = reader
		grants.SetAuthenticationReader(reader)
	}
	r.stateUnsub = subscribeSessionState(a.state, r.events, func(err error) { a.log.Warn("user data event publication failed", "err", err) })
	compact, err := compactids.New(a.db)
	if err != nil {
		return nil, err
	}
	var artwork frontend.Artwork
	var channelArtwork func(*core.Viewer, livetv.Channel) frontend.Image
	var programmeArtwork func(*core.Viewer, livetv.Programme) []frontend.Image
	if a.tmdb != nil {
		source, wait := a.newSharedArtwork(ctx)
		a.artwork = source
		r.artworkWait = wait
		artwork = source
		channelArtwork = source.ChannelImage
		programmeArtwork = source.ProgrammeImages
	}

	experiences := make(map[frontend.Protocol]frontend.Experience)
	for _, protocol := range []frontend.Protocol{"plex", "jellyfin", "emby", "silo", "vela"} {
		surfaceArtwork := artwork
		if source, ok := artwork.(interface {
			WithHostPolicy(core.FrontendHostPolicy) frontend.Artwork
		}); ok {
			surfaceArtwork = source.WithHostPolicy(frontendHostPolicy(protocol))
		}
		experience, err := a.newSurfaceExperience(protocol, surfaceArtwork)
		if err != nil {
			return nil, err
		}
		if scoped, ok := experience.(*surfaceExperience); ok {
			scoped.playability = func(ctx context.Context, req frontend.ItemRequest) *bool {
				return detailCanPlay(ctx, req, protocol, surfaceCapabilities{app: a, surface: protocol, policy: frontendHostPolicy(protocol)}, r.broker)
			}
			switch protocol {
			case "silo":
				r.siloExperience = scoped
			case "vela":
				r.velaExperience = scoped
			}
		}
		experiences[protocol] = experience
	}
	designer, err := a.newSurfaceExperience(designerProtocol, artwork)
	if err != nil {
		return nil, err
	}
	r.designerExperience, _ = designer.(*surfaceExperience)
	parties := watchparty.New(watchparty.Options{
		Allow: func(ctx context.Context, protocol frontend.Protocol, viewer *core.Viewer, item core.RatingKey) error {
			exp := experiences[protocol]
			if exp == nil || viewer == nil {
				return core.ErrNotFound
			}
			_, err := exp.Item(ctx, frontend.ItemRequest{Viewer: viewer, Key: item})
			return err
		},
		Streams: func(ctx context.Context, protocol frontend.Protocol, viewer *core.Viewer, device core.Device, item core.RatingKey) error {
			if r.broker == nil || viewer == nil || viewer.StreamLimit <= 0 {
				return nil
			}
			rows, err := sessions.BindSurface(r.broker, protocol, sessionPolicy(protocol)).Sessions(ctx, frontend.SessionAccess{Viewer: viewer, Device: device, Protocol: protocol})
			if err != nil {
				return err
			}
			for _, row := range rows {
				if row.Item == item && row.ViewerID == viewer.ID {
					return nil
				}
			}
			if len(rows) >= viewer.StreamLimit {
				return core.ErrStreamLimit
			}
			return nil
		},
		ItemID: ids.RatingKeyGUID,
	})
	r.parties.Store(parties)
	repoFile := repoFileURL(sourceRef(updater.Version, updater.Commit, buildRevision()))
	metadataHTTP := egress.Client(egress.CapMetadata, 20*time.Second)
	testLibraryRunning := a.spikeLibrary != nil
	watchRefresh := experiencepkg.BindWatchRefresh(a.state)
	var homeInvalidation frontend.HomeInvalidationSubscriber
	if a.db != nil {
		homeInvalidation = experiencepkg.BindHomeInvalidation(a.state)
	}
	preparedDownloads := a.velaPreparedDownloads(r.broker.Playback())
	r.registry = frontend.NewRegistry(func(id frontend.Protocol) frontend.Host {
		if frontendHostPolicy(id).ExternalIdentity {
			_ = a.ensurePlexAccountServices()
		}
		settings := func() frontend.Settings {
			value, err := r.control.Settings(r.ctx, id)
			if err != nil || value == nil {
				value = frontend.Settings{}
			}
			name := "Ether"
			if a.cfg != nil {
				if trimmed := strings.TrimSpace(a.cfg.Read().Server.FriendlyName); trimmed != "" {
					name = trimmed
				}
			}
			out := make(frontend.Settings, len(value)+1)
			for k, v := range value {
				if k != "serverName" {
					out[k] = v
				}
			}
			out["serverName"] = name
			return out
		}
		var hostConfig func() frontend.HostConfig
		if a.cfg != nil {
			// Domain construction fixes the spike library for this runtime;
			// live config reads reflect current identity and settings without
			// switching the underlying library mid-run.
			hostConfig = func() frontend.HostConfig {
				c := a.cfg.Read()
				c.Spike.Enabled = testLibraryRunning
				return c
			}
		}
		currentCfg := cfg
		if hostConfig != nil {
			currentCfg = hostConfig()
		}
		serverIdentity := frontend.ServerIdentity{
			MachineID:    currentCfg.Server.MachineIdentifier,
			FriendlyName: currentCfg.Server.FriendlyName,
			Version:      plextv.DefaultServerVersion,
			EtherVersion: updater.Version,
			Platform:     plexPlatform(),
		}
		ownerSub := func() (bool, []string) {
			if a.registrar == nil {
				return false, nil
			}
			st := a.registrar.Status()
			return st.PlexPass, st.OwnerFeatures
		}
		publicOrigin := func() string {
			if a.registrar == nil {
				return ""
			}
			return publicPlexOrigin(a.registrar.Status().Connections)
		}
		artwork := artwork
		if source, ok := artwork.(interface {
			WithHostPolicy(core.FrontendHostPolicy) frontend.Artwork
		}); ok {
			artwork = source.WithHostPolicy(frontendHostPolicy(id))
		}
		experience := experiences[id]
		if experience == nil {
			var err error
			experience, err = a.newSurfaceExperience(id, artwork)
			if err != nil {
				a.log.Error("frontend experience unavailable", "surface", id, "err", err)
			}
			if scoped, ok := experience.(*surfaceExperience); ok {
				scoped.playability = func(ctx context.Context, req frontend.ItemRequest) *bool {
					return detailCanPlay(ctx, req, id, surfaceCapabilities{app: a, surface: id, policy: frontendHostPolicy(id)}, r.broker)
				}
			}
		}
		if scoped, ok := experience.(*surfaceExperience); ok && scoped.artwork != nil {
			artwork = scoped.artwork
		}
		guideArtwork, _ := experience.(frontend.ItemArtworkPage)
		tickets, _ := identity.NewTicketService(a.db, id, grants, nil)
		var lanViewer func(context.Context, *http.Request) (*core.Viewer, error)
		credentialFree := false
		if descriptor, ok := r.control.descriptor(id); ok && descriptor.Auth == "none_lan" {
			credentialFree = true
			lanViewer = func(ctx context.Context, req *http.Request) (*core.Viewer, error) {
				return a.lanViewer(ctx, req, settings())
			}
		} else if id == "plex" {
			// Plex signs local requests without a token in as the owner's
			// chosen viewer, when one is chosen (off by default).
			lanViewer = func(ctx context.Context, req *http.Request) (*core.Viewer, error) {
				return a.plexLANViewer(ctx, req, settings())
			}
		}
		var lanStreams frontend.LANLazyStreams
		if lanViewer != nil && credentialFree {
			var err error
			lanStreams, err = sessions.NewLANLazyStreams(a.db, r.broker, a.frontendClientIP, lanViewer, time.Hour)
			if err != nil {
				a.log.Error("LAN lazy streams unavailable", "err", err)
			}
		}
		lazy, lazyErr := sessions.NewLazyStreams(a.db, r.broker, id, grants, time.Hour, func(req *http.Request) bool { ip, ok := a.frontendClientIP(req); return !ok || !a.playbackLAN(ip) })
		if (id == "stremio" || id == "m3u" || id == "xtream") && lazyErr == nil {
			lazyErr = sessions.EnableStatelessLazyLinks(lazy, a.cfg.DerivedKey("ether-lazy-direct-ticket-v1"))
			if lazyErr != nil {
				lazy = nil
			}
		}
		if setter, ok := lazy.(interface {
			SetClientIP(func(*http.Request) (netip.Addr, bool), func(netip.Addr) bool)
		}); ok {
			setter.SetClientIP(a.frontendClientIP, a.playbackLAN)
		}
		versionHandles, handleErr := sessions.NewVersionHandles(a.db, r.broker, id, a.cfg.DerivedKey("ether-version-id-v1"))
		if handleErr != nil {
			a.log.Error("version handles unavailable", "surface", id, "err", handleErr)
		}
		if (id == "jellyfin" || id == "emby") && lazyErr == nil && handleErr == nil {
			lazyErr = sessions.EnableMediaBrowserDirectTickets(lazy, versionHandles, a.cfg.DerivedKey("ether-lazy-direct-ticket-v1"))
			if lazyErr != nil {
				lazy = nil
			}
		}
		var sourceOffers frontend.SourceOffers
		if id == "silo" {
			var err error
			sourceOffers, err = sessions.NewSourceOffers(a.db, r.broker, id)
			if err != nil {
				a.log.Error("source offers unavailable", "surface", id, "err", err)
			}
		}
		if lazyErr != nil {
			a.log.Error("lazy streams unavailable", "surface", id, "err", lazyErr)
		}
		clientLaunch := a.frontendClientLaunch(id, experience)
		var imageGrants frontend.ImageGrants
		var imageRevision func() uint64
		if !frontendHostPolicy(id).ExternalIdentity {
			imageOptions := identity.ImageGrantOptions{
				LibraryLiveThumbs: surfaceLibraryLive{app: a, surface: string(id)},
				PluginImages:      pluginImages{app: a},
			}
			imageOptions.ClientResume, _ = clientLaunch.(frontend.ClientResumeArtwork)
			if frontendHostPolicy(id).PublicContentTags {
				imageOptions.Token = authhdr.MediaBrowserToken
				imageOptions.PublicContentTags = true
			}
			var svc *identity.ImageGrantService
			var err error
			if artwork != nil {
				svc, err = identity.NewArtworkImageGrantService(a.db, id, grants, func() frontend.Experience { return experience }, artwork, 10*time.Minute, nil, imageOptions)
			} else {
				svc, err = identity.NewImageGrantService(a.db, id, grants, func() frontend.Experience { return experience }, a.images, 10*time.Minute, nil, imageOptions)
			}
			if err == nil && svc != nil {
				if a.cfg != nil {
					svc.SetImageKey(a.cfg.DerivedKey("ether-image-page-grant-v1"))
				}
				svc.SetImageGeneration(func() uint64 {
					var gen uint64
					if a.catalog != nil {
						gen = a.catalog.WriteGeneration()
					}
					if a.cfg != nil {
						gen ^= a.cfg.Generation()
					}
					if a.libraries != nil {
						gen ^= a.libraries.Generation()
					}
					if a.pluginsRT != nil && a.pluginsRT.pluginitems != nil {
						gen ^= a.pluginsRT.pluginitems.Generation()
					}
					return gen
				})
				imageGrants = svc
				imageRevision = svc.Generation
			}
		}
		var extraPlay frontend.ExtraStreams
		var cinema frontend.CinemaIntros
		if a.extras != nil {
			extraPlay = extraSurface{extras: a.extras, broker: r.broker}
		}
		if a.extras != nil && a.catalog != nil && experience != nil {
			cinemaExp := cinemaExperience(experience)
			if scoped, ok := experience.(*surfaceExperience); ok {
				cinemaExp = scoped.Service
			}
			cinema = cinemaSurface{exp: cinemaExp, extras: a.extras, titles: a.catalog.CachedGetMany}
		}
		var prerollIntros frontend.Prerolls
		if a.prerolls != nil {
			prerollIntros = prerollSurface{svc: a.prerolls, state: a.state}
		}
		var subtitleCatalog frontend.SubtitleCatalog
		if a.subtitles != nil {
			subtitleCatalog = subtitleSurface{app: a, exp: experience, surface: string(id)}
		}
		var kindStreams frontend.KindStreams
		if a.pluginsRT != nil && a.pluginsRT.kindResolver != nil {
			kindStreams = surfaceKindStreams{inner: a.pluginsRT.kindResolver, surface: string(id)}
		}
		var viewerAdmin frontend.ViewerAdmin
		if id == "jellyfin" || id == "emby" {
			viewerAdmin = a.viewerAdmin(local, grants)
		}
		stepAside := a.newStepAsideFor(core.Protocol(id))
		pageFreshness := func() frontend.PageFreshness {
			f := a.browseFreshness()
			f.StepAside = stepAside.Revision()
			if id == "jellyfin" || id == "emby" || id == "plex" || id == "vela" {
				f.Catalog = a.catalog.ContentGeneration()
				if a.availability != nil {
					f.Availability = a.availability.PublishedVisibilityGeneration()
				}
			}
			if (id == "xtream" || id == "webdav") && a.availability != nil {
				f.Availability = a.availability.VisibilityGeneration()
			}
			if (id == "xtream" || id == "jellyfin" || id == "emby" || id == "webdav") && a.episodeorder != nil {
				f.EpisodeOrder = a.episodeorder.Generation()
			}
			if imageRevision != nil {
				f.Images = imageRevision()
			}
			if grants != nil {
				f.Grants = grants.Revocations()
			}
			if apiKeys != nil {
				f.Grants ^= apiKeys.Generation()
			}
			return f
		}
		now := a.fixtureClock()
		var newPreparedDownloads func(context.Context) (frontend.PreparedDownloads, error)
		if id == "vela" && preparedDownloads != nil {
			newPreparedDownloads = func(ctx context.Context) (frontend.PreparedDownloads, error) {
				return a.mountVelaPreparedDownloads(ctx, preparedDownloads, hostConfig, now)
			}
		}
		var clientDiagnostics frontend.ClientDiagnostics
		if a.support != nil {
			clientDiagnostics = frontendClientDiagnostics{recorder: a.support}
		}
		titleNames := &frontend.TitleNameSearch{Matcher: catalog.TitleNameMatcher, Ranker: catalog.RankTitleNames, Leader: catalog.TitleNameLeads}
		viewerPolicy := surfaceViewerPolicy{app: a, stepAside: stepAside}
		var velaPlayback func(context.Context, *frontend.Viewer) []frontend.VelaPlayback
		if id == "plex" {
			velaPlayback = a.velaPlaybackReader(r.broker)
		}
		return frontend.Host{VelaPlayback: velaPlayback, ReportHomeSourceFailure: a.reportHomeSourceFailure, HomePlaylists: frontendHomePlaylists{app: a}, TitleNames: titleNames, NewPreparedDownloads: newPreparedDownloads, ViewerReports: frontendViewerReports{viewerReports{a}}, AppSettings: appSettingsHost{a}, AwaitingDigitalRelease: a.awaitingDigitalRelease, AwaitingDigitalReleases: a.availability.AwaitingDigitalReleases, ClientLaunch: clientLaunch, Support: a.support, ClientDiagnostics: clientDiagnostics, KeepClientLog: a.keepClientLog, ProfileRowPages: a.personalize, IDs: ids.Codecs{Allocator: compact}, DirectProxy: egress.ProxyFunc(egress.CapExtras), MetadataHTTP: metadataHTTP, Experience: experience, TitleDetails: surfaceTitleDetails{app: a}, ReleaseCalendar: a.viewerReleaseCalendar(experience), EpisodeAlerts: a.frontendEpisodeAlerts, KindStreams: kindStreams, OfflineDownloads: sessions.NewOfflineDownloadSourcesForKind(r.broker.Playback(), a.kindSourceFunc(), a.isKindPlaybackKey), Loudness: a.frontendLoudness(), SkipMarkers: a.frontendSkipMarkers(), LastPlayedSource: surfaceLastPlayedSource{experience: experience, state: a.state, broker: r.broker}, VersionHandles: versionHandles, SourceOffers: sourceOffers, Editions: surfaceEditions{app: a, surface: string(id)}, LibraryScanner: a, TitleRefresh: a.appTitleRefresher(), TitleMatch: a, VirtualPaths: surfaceVirtualPaths{background: &a.background, experience: experience, index: &pathIndex{}, stamp: func(v *core.Viewer) string {
			if v == nil || a.catalog == nil || a.cfg == nil {
				return ""
			}
			return fmt.Sprintf("%v|%d|%s|%v", pageFreshness().VirtualPathGeneration(), v.ID, v.MaxContentRating, v.AllowedLibraries)
		}, enabled: func() bool { _, ok := r.registry.Instance("webdav"); return ok }, base: func(ctx context.Context, req *http.Request) (string, error) { return r.surfaceURL(ctx, "webdav", req) }}, ViewerCapabilities: a.viewerCapabilities(local, experience), ViewerPolicy: viewerPolicy, ViewerAdmin: viewerAdmin, ImageGrants: imageGrants, Artwork: artwork, ExtraStreams: extraPlay, Themes: a.extras, ThemeTitle: func(ctx context.Context, viewer *core.Viewer, key core.RatingKey) (*core.Title, error) {
			return a.themeTitle(core.WithLiveApp(ctx, string(id)), viewer, key)
		}, Cinema: cinema, Prerolls: prerollIntros, Subtitles: subtitleCatalog, Preferences: surfacePreferences{Preferences: identity.NewPreferences(a.db, id), app: a}, TrackPreferences: surfaceTrackPreferences{app: a}, LiveTV: surfaceLiveTV{app: a, surface: string(id), channelArtwork: channelArtwork, programmeArtwork: programmeArtwork, artwork: artwork, guideArtwork: guideArtwork}, LibraryLive: surfaceLibraryLive{app: a, surface: string(id)}, LiveEvents: surfaceLiveEvents{app: a}, LiveEventLink: surfaceLiveEventLink{app: a}, Screens: surfaceScreens{app: a, surface: string(id)}, Sessions: scorecardSessions(a, sessions.BindSurface(r.broker, id, sessionPolicy(id))), ForwardSession: func(w http.ResponseWriter, req *http.Request, session string) (bool, error) {
			return r.broker.ForwardSession(w, req, session, id)
		}, LazyStreams: lazy, LANStreams: lanStreams, Capabilities: surfaceCapabilities{app: a, surface: id, policy: frontendHostPolicy(id)}, Identity: surfaceIdentity{app: a, policy: frontendHostPolicy(id), settings: settings, hostConfig: hostConfig, surface: id, users: a.users, resolver: resolver, local: local, grants: grants, apiKeys: apiKeys, quick: quick, login: login, poll: poll, appLogin: appLogin, times: times}, Events: sessions.BindEvents(r.events, id), WatchRefresh: watchRefresh, HomeInvalidation: homeInvalidation, ConnectionKey: a.cfg.DerivedKey("ether-silo-playback-connection-v1"), Tickets: tickets, WatchParty: parties, Images: frontendImages{source: a.images}, RemoteUploadCap: a.remoteUploadCap, Log: a.log.With("frontend", id), LogEnabled: func(ctx context.Context, level slog.Level) bool {
			if a.baseLog != nil {
				return a.baseLog.Enabled(ctx, level)
			}
			return a.log.Enabled(ctx, level)
		}, ClientSeen: func(deviceID string) { a.frontendClients.observe(id, deviceID) }, RemoteClientSeen: func(address string) {
			if a.registrar != nil {
				a.registrar.ObserveRemoteClient(address)
			}
		}, ClientIP: a.frontendClientIP, RequestOrigin: func(req *http.Request) (clientnet.RequestOrigin, bool) {
			return clientnet.Origin(req, a.trustedProxyPrefixes()...)
		}, ViewerPortalURL: r.viewerPortalURL, Season: a.frontendSeason, SecurePortalURL: r.viewerPortalSecureURL, SecureOrigins: func(ctx context.Context, req *http.Request) []string {
			return r.secureOriginsFor(ctx, id, req)
		}, SurfaceURL: func(ctx context.Context, req *http.Request) (string, error) {
			return scorecardSurfaceURL(ctx, r, id, req)
		}, PublicOrigin: publicOrigin, RepoFileURL: repoFile, TracePlayback: a.tracePlayback, ServerIdentity: serverIdentity, OwnerSubscription: ownerSub, LANViewer: lanViewer, LineupPolicy: func(id int64) (int64, bool) {
			u, _ := a.users.ActiveUser(context.Background(), id)
			revision, judged := a.catalog.ViewerRulesJudge(u)
			return revision, judged || a.safety.Restricted(u)
		}, LineupBoundary: func(ctx context.Context, now time.Time) (time.Time, error) {
			return a.catalog.NextLineupBoundary(ctx, now, a.cfg.Read().Availability)
		}, BrowseBoundary: func(ctx context.Context, now time.Time) (time.Time, error) {
			hasPluginItems := a.pluginsRT != nil && a.pluginsRT.pluginitems != nil
			var revision uint64
			if hasPluginItems {
				revision = a.pluginsRT.pluginitems.Generation()
			}
			return a.catalog.NextBrowseBoundary(ctx, now, a.cfg.Read().Availability, hasPluginItems, revision)
		}, ObserveLineupBuild: func(ctx context.Context, build func(context.Context) error) error {
			return a.perf.observeLineupBuild(ctx, build)
		}, PageFreshness: pageFreshness, BeginPageBuild: a.beginPageBuild, StrictViewer: a.liveTitlesRestricted, SavedPageInputs: a.savedPageInputs, SavedPageTitles: a.savedPageTitles, RatingsSince: a.ratingsSince, RatedAbove: a.ratedAbove, ShownRows: a.shownRows, RecommendationRevision: a.recommendationRevision, CollectionRevision: func(ctx context.Context) (string, error) {
			if a.collections == nil {
				return "", nil
			}
			mode, revision, err := a.collections.CollectionTabState(ctx)
			return string(mode) + ":" + revision, err
		}, Config: settings, HostConfig: hostConfig, Now: now, MetadataLanguage: func() string {
			if a.cfg == nil {
				return ""
			}
			return a.cfg.Read().Catalog.Language
		}, ViewerTitles: a.viewerTitles, ViewerGenres: a.viewerGenres, ViewerLanguage: a.viewerLanguage, CatalogRegion: func() string {
			if a.cfg == nil {
				return ""
			}
			return a.cfg.Read().Catalog.Region
		}, TitleEditor: a, AudioOrder: trackprefs.AudioOrder, PickAudio: experiencepkg.PickAudio, PersonalHomes: a.personalHomeDisk(), CacheDir: a.frontendCacheDir(id), ClientsDir: a.frontendClientsDir(), ClientsDirReadOnly: a.clientsDirReadOnly()}
	})
	r.control = newFrontendControl(r.registry, a.cfg)
	if a.plays != nil {
		r.control.listeners.drain = a.carryDuringDrain
	}
	r.control.listeners.ephemeralPorts = a.opts.fixtureEphemeralFrontendPorts
	r.control.listeners.listen = a.opts.fixtureListen
	if a.opts.front != nil {
		r.control.listeners.keep = a.opts.front.keeper
	}
	r.control.db = a.db
	r.control.plexViewer = a.users.PolicyUser
	r.control.inUse = func() bool { return a.restartActive() > 0 }
	r.control.portChanged = func() {
		time.AfterFunc(time.Second, func() { a.requestRestart("listening port changed") })
	}
	r.control.listeners.log = a.log.With("component", "frontend-listeners")
	r.control.listeners.perf = a.perf
	r.plex = plex.NewFrontend()
	if a.dbOutage == nil {
		a.dbOutage = startup.NewDatabaseOutage()
		a.dbOutage.MediaOnly = true
		if a.opts.front != nil {
			a.opts.front.dbOutage.Store(a.dbOutage)
		}
	}
	keeper := a.pieceKeeper()
	a.dbOutage.SetMedia(func(next http.Handler, w http.ResponseWriter, req *http.Request) bool {
		if a.answerPlaces(w, req) {
			return true
		}
		if req.Method != "GET" && req.Method != "HEAD" || req.URL.RawPath != "" {
			return false
		}
		ip, ok := a.frontendClientIP(req)
		remote := !ok || !a.playbackLAN(ip)
		p, key := r.broker.Piece(req)
		if p == nil {
			p, key = r.plex.Piece(req, remote)
		}
		if p == nil && a.livetv != nil {
			p, key = a.livetv.Piece(req)
		}
		if p != nil {
			return keeper.Serve(next, w, req, p, key, remote)
		}
		if id, credential := livetv.MediaCredential(req); credential != "" && a.liveSessionRemote(id) {
			return a.relayedPlays.serve(keeper, next, w, req, id, credential, remote)
		}
		return false
	})
	r.control.listeners.databaseOutage = a.dbOutage
	r.control.listeners.catalogueAdmission = a.catalogueAdmission
	if a.clustered() && a.catalog != nil {
		r.control.listeners.prepareCatalogue = a.catalog.PrepareCatalogueRequest
	}
	r.control.listeners.catalogueBulkReserve = a.catalogueBulkReserve
	r.control.listeners.sqliteBulkAdmission = a.sqliteBulkAdmission
	r.control.listeners.sqliteBulkRender = a.sqliteBulkRender
	r.control.listeners.sqliteReadGate = a.sqliteReadGate
	r.control.listeners.pageBuilds = &a.pageBuilds
	r.control.listeners.trustedProxies = a.trustedProxyPrefixes
	r.control.listeners.discovery = newSharedDiscovery(r.ctx)
	if a.opts.fixtureListenPacket != nil {
		r.control.listeners.discovery.listen = a.opts.fixtureListenPacket
	}
	r.control.listeners.discoveryEndpoint = r.discoveryEndpoint
	r.control.clientCounts = a.frontendClients.counts
	r.control.streamCounts = func(ctx context.Context) (map[frontend.Protocol]int, bool) {
		if a.playback == nil {
			return nil, false
		}
		return countFrontendStreams((ownerPlayback{Playback: a.playback, app: a}).Sessions(ctx)), true
	}
	r.control.sharedStatus = r.sharedStatus

	cfgFrontends := builtinfrontends.Config{
		Plex:      r.plex,
		MachineID: cfg.Server.MachineIdentifier,
		Version:   a.opts.Version,
		Vela:      vela.Frontend{QueuePlaybackReplays: !a.clustered() && store.DialectOf(a.db) == store.SQLite, AssetsDir: filepath.Join(a.frontendClientsDir(), "vela"), DB: a.db, ReplayKey: a.cfg.DerivedKey("vela-idempotency-v0"), Skins: a.velaSkinsStore(), DiscSources: r.broker, NewDiscSessions: a.discSessionFactory(), DiscMenusEnabled: a.discMenusEnabled, AttachedSubtitles: a.velaAttachedSubtitles(r.broker)},
	}
	for _, f := range builtinfrontends.Frontends(cfgFrontends) {
		if err := r.registry.Register(f); err != nil {
			return nil, err
		}
	}
	// Plugin-provided protocol surfaces (spec §6.5): register one generic
	// adapter frontend per declaration and keep them in step with plugin
	// lifecycle. OnSync replays every installed plugin, so this also does
	// the initial registration.
	_, err = a.buildAdapterController(r.registry, quick)
	a.optionalStartup(ctx, "addon-clients", "Add-on client connections", err)
	if cfg.Frontends == nil || cfg.Frontends["plex"].Enabled {
		err := r.control.listeners.start(ctx, "plex")
		a.optionalStartup(ctx, "plex-connections", "Plex connections", err)
		if err == nil {
			r.publishLibrarySections()
		}
	}
	if a.deployment != nil {
		handler := r.plexHandler()
		a.deployment.setDeliveryHandlers(handler, handler)
		if pb := a.deployment.getPlayback(); pb != nil {
			// Resolve the current protocol mounts through the original public dispatcher.
			if receiver, ok := pb.(interface{ BindMediaBrowserDelivery(http.Handler) error }); ok {
				if err := receiver.BindMediaBrowserDelivery(handler); err != nil {
					return nil, err
				}
			}
			if receiver, ok := pb.(interface{ BindPlexDelivery(http.Handler) error }); ok {
				// Replay the entire public protocol handler, including current auth/grant
				// middleware and dynamic mount. Never bind a bare representation callback.
				if err := receiver.BindPlexDelivery(handler); err != nil {
					return nil, err
				}
			}
		}
	}
	initialized = true
	return r, nil
}

func (a *App) frontendClientIP(req *http.Request) (netip.Addr, bool) {
	trusted := a.trustedProxyPrefixes()
	ip, _ := identity.ClientNet(req, trusted...)
	if !ip.IsValid() && a.log != nil && a.noClientIPLog.allow(netip.Addr{}) {
		// Without an address an app can neither sign in nor play.
		a.log.Warn("An app's request has no client address: the proxy isn't trusted or its headers can't be read",
			"headers", clientnet.ForwardingHeaders(req), "trusted_proxy", identity.TrustedPeer(req, trusted...))
	}
	return ip, ip.IsValid()
}

func (a *App) playbackLAN(ip netip.Addr) bool {
	return clientnet.PlaybackLAN(ip, a.cfg.Read().Server.HomeNetworks)
}

func (a *App) playbackLocalityReason(ip string, remote bool) string {
	return clientnet.LocalityReason(ip, remote, a.cfg.Read().Server.HomeNetworks...)
}

func (a *App) refreshHomeNetworks(ctx context.Context) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		clientnet.HomePrefixes(a.cfg.Read().Server.HomeNetworks)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// trustedProxyPrefixes caches the parsed trusted-proxy list. Reading it
// used to clone the whole configuration, and a play does that several times.
func (a *App) trustedProxyPrefixes() []netip.Prefix {
	a.proxyMu.Lock()
	gen := a.cfg.Generation()
	if !a.proxyReady || a.proxyGen != gen {
		a.proxyEntries = a.cfg.TrustedProxyCIDRs()
		a.proxyNamed = identity.HasProxyHostNames(a.proxyEntries)
		if !a.proxyNamed {
			a.proxyPrefixes = identity.ProxyPrefixes(a.proxyEntries)
		}
		a.proxyGen = gen
		a.proxyReady = true
	}
	entries, named, prefixes := a.proxyEntries, a.proxyNamed, a.proxyPrefixes
	a.proxyMu.Unlock()
	if named {
		return identity.ProxyPrefixes(entries)
	}
	return prefixes
}

// plexHandler wires the main protocol mount into the public dispatcher.
func (r *frontendRuntime) plexHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if handler := r.control.listeners.sharedHandler(req.URL.Path); handler != nil {
			handler.ServeHTTP(w, req)
			return
		}
		if xtreamRootPath(req.URL.Path) {
			// Many IPTV apps drop the "/xtream" path from the server URL and
			// call the standard Xtream paths at the root. Plex has none of them.
			if handler := r.control.listeners.sharedHandlerWithPrefix(xtream.MountPath, ""); handler != nil {
				handler.ServeHTTP(w, req)
				return
			}
		}
		if siloProbeMiss(w, req) {
			return
		}
		inst, ok := r.registry.Instance("plex")
		if !ok {
			http.NotFound(w, req)
			return
		}
		r.control.listeners.observe("plex", "", inst.Handler(), nil).ServeHTTP(w, req)
	})
}

func (r *frontendRuntime) sharedStatus(id frontend.Protocol, status *frontend.Status) {
	instance, ok := r.registry.Instance(id)
	if !ok {
		return
	}
	if frontendHostPolicy(id).MainListener {
		mounted := status.Mounted
		errText := status.Error
		observed := status.ObservedAddresses
		*status = r.plexStatus(context.Background())
		status.Mounted = mounted
		status.ObservedAddresses = observed
		if errText != "" {
			status.Error = errText
		}
		return
	}
	r.mu.Lock()
	addr := r.mainAddr
	r.mu.Unlock()
	if addr == nil {
		return
	}
	for _, spec := range instance.Listeners() {
		if !spec.Shared {
			continue
		}
		status.Addresses = append(status.Addresses, addr.String()+spec.PathPrefix)
		addresses, _ := net.InterfaceAddrs()
		status.ConnectURLs = append(status.ConnectURLs, connectionURLs(addr.String(), spec.PathPrefix, addresses)...)
		// Only the first shared prefix is the address owners type into an
		// app; extra shared prefixes are routing aliases (Silo's root
		// /api/v2 and /api/v1 beside its canonical /silo).
		break
	}
}

// plexStatus wires account publication and main-listener reachability into status.
func (r *frontendRuntime) plexStatus(ctx context.Context) frontend.Status {
	r.mu.Lock()
	addr := r.mainAddr
	discoveryError := r.discoveryError
	lan := r.lan
	r.mu.Unlock()
	cfg := r.app.cfg.Read()
	st := frontend.Status{TargetVersion: plextv.PMSVersion(cfg), LAN: "unknown", WAN: "unknown", Conformance: "unknown", LiveStreamsKnown: true}
	targets, machine := r.lanInputs()
	currentLAN := !lan.checked.IsZero() && lan.fingerprint == lanFingerprint(targets, machine)
	if !currentLAN || time.Since(lan.checked) >= 5*time.Minute {
		r.refreshLAN()
	}
	if currentLAN {
		st.LAN = lan.state
		st.LANReason = lan.reason
		st.LANCheckedAt = lan.checked
	}
	if discoveryError != "" {
		st.Warnings = append(st.Warnings, discoveryError)
	}
	if addr != nil {
		st.Addresses = []string{addr.String()}
		addresses, _ := net.InterfaceAddrs()
		st.ConnectURLs = connectionURLs(addr.String(), "", addresses)
	}
	if r.app.registrar != nil {
		remote := r.app.registrar.Status()
		if r.app.clustered() {
			remote = r.app.registrar.NodeStatus(r.app.activePlexLeader())
		}
		// ConnectURLs are the at-home addresses. The public host, custom
		// outside routes and the WAN address belong to Away from home.
		for _, connection := range remote.Connections {
			if connection.Local {
				st.ConnectURLs = append(st.ConnectURLs, connection.URI)
			}
		}
		wan := remote.WANCheck()
		st.WAN, st.WANReason, st.WANAddress, st.WANCheckedAt = wan.State, wan.Reason, wan.Address, wan.CheckedAt
	}
	if snapshot, ok := ctx.Value(frontendStreamCountsKey{}).(frontendStreamCounts); ok {
		st.LiveStreams, st.LiveStreamsKnown = snapshot.counts["plex"], snapshot.known
	} else if r.app.playback != nil {
		st.LiveStreams = countFrontendStreams((ownerPlayback{Playback: r.app.playback, app: r.app}).Sessions(ctx))["plex"]
	}
	return st
}

func countFrontendStreams(sessions []*core.PlaySession) map[frontend.Protocol]int {
	counts := make(map[frontend.Protocol]int)
	for _, session := range sessions {
		if session == nil {
			continue
		}
		protocol := session.Client.Protocol
		if protocol == "" {
			protocol = "plex"
		}
		counts[frontend.Protocol(protocol)]++
	}
	return counts
}
func (r *frontendRuntime) reconcile(cfg config.Config) {
	r.lifecycleMu.Lock()
	defer r.lifecycleMu.Unlock()
	r.mu.Lock()
	closed, running := r.closed, r.runCtx != nil
	r.mu.Unlock()
	if closed {
		return
	}
	if running {
		r.control.Reconcile(r.ctx, cfg)
	} else {
		desired := cfg.Frontends == nil || cfg.Frontends["plex"].Enabled
		_, mounted := r.registry.Instance("plex")
		if desired && !mounted {
			_ = r.control.listeners.start(r.ctx, "plex")
		}
		if !desired && mounted {
			_ = r.control.listeners.stop(r.ctx, "plex")
		}
	}
	r.publishLibrarySections()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.syncDiscoveryLocked()
}
func (r *frontendRuntime) start(ctx context.Context, addr net.Addr) {
	r.lifecycleMu.Lock()
	defer r.lifecycleMu.Unlock()
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.runCtx = ctx
	r.mainAddr = addr
	r.lan = lanCheck{}
	r.lanGeneration++
	r.mu.Unlock()
	cfg := r.app.cfg.Read()
	if vela, configured := cfg.Frontends["vela"]; configured && !vela.Enabled {
		r.app.log.Info("Vela is turned off in the configuration. To turn it back on, open Apps in the Ether console and select Vela.")
	}
	r.control.Reconcile(r.ctx, cfg)
	r.publishLibrarySections()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.syncDiscoveryLocked()
}
func (r *frontendRuntime) syncDiscoveryLocked() {
	if r.closed || r.runCtx == nil {
		return
	}
	_, enabled := r.registry.Instance("plex")
	if r.app.opts.fixtureFakeClock {
		// GDM answers on UDP sockets, which would stop a fake clock. It
		// never touches the database.
		enabled = false
	}
	if enabled && !r.gdmRunning {
		if r.discovery == nil {
			r.discovery = r.newDiscovery()
		}
		if err := r.discovery.Start(r.runCtx); err != nil {
			r.app.log.Warn("GDM discovery responder", slog.Any("err", err))
			r.discoveryError = err.Error()
			return
		}
		r.gdmRunning = true
		r.discoveryError = ""
	} else if !enabled && r.gdmRunning {
		r.discovery.Stop()
		r.discovery = nil
		r.gdmRunning = false
	}
}
func (r *frontendRuntime) setConsoleAddr(addr net.Addr, onMain bool) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.consoleAddr = addr
	r.consoleOnMain = onMain || addr == nil
	r.mu.Unlock()
}
func (r *frontendRuntime) stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.runCtx = nil
	r.mainAddr = nil
	r.consoleAddr = nil
	r.consoleOnMain = true
	r.lan = lanCheck{}
	r.lanGeneration++
	if r.gdmRunning {
		r.discovery.Stop()
		r.discovery = nil
		r.gdmRunning = false
	}
}
func (r *frontendRuntime) close() {
	r.lifecycleMu.Lock()
	defer r.lifecycleMu.Unlock()
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	r.mu.Unlock()
	if r.app != nil && r.app.stats != nil {
		r.app.stats.BeginShutdown()
	}
	r.plex.PreservePlaybackForShutdown()
	r.stop()
	if r.cancel != nil {
		r.cancel()
	}
	// Keep the joins ahead of database close even if a frontend ignores
	// cancellation. The executable shutdown watchdog bounds each stage.
	stop := func(_ string, _ string, fn func()) func() { return fn }
	if r.app != nil {
		stop = r.app.shutdownCloser
	}
	if r.control != nil && r.control.listeners != nil {
		stop("frontend listeners and mount workers", "clients", func() {
			_ = r.control.listeners.close(context.Background())
		})()
	}
	if r.stateUnsub != nil {
		r.stateUnsub()
	}
	if r.broker != nil {
		stop("playback broker and sessions", "plays", func() {
			r.broker.Close(context.Background())
		})()
	}
	if r.artworkWait != nil {
		stop("frontend artwork workers", "clients", r.artworkWait)()
	}
	if r.registry != nil {
		stop("frontend protocol workers", "clients", func() {
			_ = r.registry.Shutdown(context.Background())
		})()
	}
	if r.authReader != nil {
		_ = r.authReader.Close()
	}
	if r.app != nil {
		r.app.closePlexAccountServices()
	}
}

func (r *frontendRuntime) publishLibrarySections() {
	if r == nil || r.app == nil || r.app.registrar == nil || r.registry == nil {
		return
	}
	inst, ok := r.registry.Instance("plex")
	if !ok {
		return
	}
	provider, ok := inst.(frontend.PublishedLibraryProvider)
	if !ok {
		return
	}
	secs := provider.PublishedLibraries()
	libraries := make([]plextv.LibrarySection, 0, len(secs))
	for _, sec := range secs {
		libraries = append(libraries, plextv.LibrarySection{
			Key: sec.ID, Type: string(sec.Type), Title: sec.Title,
			UUID: sec.UUID, Language: sec.Language,
		})
	}
	r.app.registrar.SetLibrarySections(libraries)
}

func (r *frontendRuntime) noteOwnerStop(sessionID, reason string) {
	if r == nil || r.registry == nil {
		return
	}
	for _, d := range r.registry.Descriptors() {
		if inst, ok := r.registry.Instance(d.ID); ok {
			if stopper, ok := inst.(frontend.OwnerSessionStopper); ok {
				stopper.NoteOwnerStop(sessionID, reason)
			}
		}
	}
}

func (r *frontendRuntime) notifyLiveLineup(viewerID int64) {
	if r == nil || r.registry == nil {
		return
	}
	for _, d := range r.registry.Descriptors() {
		if inst, ok := r.registry.Instance(d.ID); ok {
			if obs, ok := inst.(frontend.LiveLineupObserver); ok {
				obs.NotifyLiveLineupChanged(viewerID)
			}
		}
	}
}

func (r *frontendRuntime) supportViewer(ctx context.Context, viewer *core.User) (diagnostics.ViewerFacts, error) {
	if r != nil && r.registry != nil {
		if inst, ok := r.registry.Instance("plex"); ok {
			if diag, ok := inst.(frontend.ViewerDiagnostics); ok {
				return diag.SupportViewer(ctx, viewer)
			}
		}
		for _, d := range r.registry.Descriptors() {
			if inst, ok := r.registry.Instance(d.ID); ok {
				if diag, ok := inst.(frontend.ViewerDiagnostics); ok {
					return diag.SupportViewer(ctx, viewer)
				}
			}
		}
	}
	return diagnostics.ViewerFacts{}, errors.New("Plex unavailable")
}

func (r *frontendRuntime) prune(ctx context.Context, id frontend.Protocol) (int64, error) {
	if r == nil || r.registry == nil {
		return 0, nil
	}
	return r.registry.Prune(ctx, id)
}

// frontendCacheDir is the node-local directory a frontend may fill with
// files it regenerates (Xtream's whole-library exports), under the data
// directory's cache, which Kubernetes keeps on the writable data volume.
func (a *App) frontendCacheDir(id frontend.Protocol) string {
	if a == nil || a.opts.DataDir == "" {
		return ""
	}
	return filepath.Join(a.localCacheRoot(), "frontends", string(id))
}

// frontendClientsDir is the persistent directory for third-party client
// builds downloaded at runtime (the official Jellyfin Web build the native
// apps load from /web). It must survive restarts, unlike the node-local
// frontend cache, so a completed download is reused forever.
func (a *App) frontendClientsDir() string {
	return a.clientsDirInfo().Dir
}

// backgroundBusy counts work mounted frontends run behind their
// requests (Plex home/enrichment and Xtream export builds).
func (r *frontendRuntime) backgroundBusy() int {
	if r == nil || r.registry == nil {
		return 0
	}
	busy := 0
	for _, d := range r.registry.Descriptors() {
		if inst, ok := r.registry.Instance(d.ID); ok {
			if b, ok := inst.(frontend.BackgroundWorker); ok {
				busy += b.BackgroundBusy()
			}
		}
	}
	return busy
}

func (a *App) browseFreshness() frontend.PageFreshness {
	var f frontend.PageFreshness
	if a == nil {
		return f
	}
	if a.catalog != nil {
		f.Catalog = a.catalog.WriteGeneration()
		f.PlaybackPins = a.catalog.PlaybackPinGeneration()
		f.TitleText = a.catalog.TitleTextGeneration() + a.viewerLanguages.Generation()
	}
	if a.cfg != nil {
		f.Config = a.cfg.Generation()
		f.HomeLook, f.HomeLimits = a.homeSettings(f.Config)
	}
	if a.state != nil {
		f.Watch = a.state.Generation()
	}
	if a.favorites != nil {
		f.Favorite = a.favorites.Generation()
	}
	if a.notInterested != nil {
		f.Hidden = a.notInterested.Generation()
	}
	if a.watchlist != nil {
		f.Listed = a.watchlist.Generation()
	}
	if a.users != nil {
		f.Accounts, f.AccountAccess = a.users.Generation(), a.users.AccessGeneration()
	}
	if a.safety != nil {
		f.Safety = a.safety.Generation()
	}
	if a.personalize != nil {
		f.Layout = a.personalize.LayoutVersion()
		f.LayoutSettings = a.personalize.HomeLayoutSettingsVersion()
	}
	if a.libraries != nil {
		f.Libraries, f.LibraryRights = a.libraries.Generation(), a.libraries.RightsGeneration()
	}
	if a.pluginsRT != nil && a.pluginsRT.pluginitems != nil {
		f.KindSync = a.pluginsRT.pluginitems.Generation()
	}
	if a.pluginsRT != nil && a.pluginsRT.screens != nil {
		f.Screens = a.pluginsRT.screens.Documents().Generation()
	}
	return f
}

// xtreamRootPath reports a standard Xtream Codes API or stream path at the
// server root: player_api.php, xmltv.php, get.php, or
// /{live,movie,series}/<username>/<password>/<file>, catch-up, and the
// credential-free media capabilities those routes issue.
func xtreamRootPath(path string) bool {
	switch path {
	case "/player_api.php", "/xmltv.php", "/get.php", "/streaming/timeshift.php":
		return true
	}
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	if len(parts) >= 2 && (parts[0] == "sessions" || parts[0] == "image") {
		return true
	}
	if len(parts) == 6 && parts[0] == "timeshift" {
		for _, part := range parts[1:] {
			if part == "" {
				return false
			}
		}
		return true
	}
	if len(parts) != 4 || parts[1] == "" || parts[2] == "" || parts[3] == "" {
		return false
	}
	switch parts[0] {
	case "live", "movie", "series":
		return true
	}
	return false
}
