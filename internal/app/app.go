// Package app wires Ether's components into one running server: the Plex
// front end and the owner UI on one port, and the background services
// (catalogue sync, plex.tv registration, prefetch, LAN discovery) behind it.
package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/braedonsaunders/ether/internal/clusterbus"
	"golang.org/x/sync/semaphore"
	"golang.org/x/sync/singleflight"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/admins"
	"github.com/braedonsaunders/ether/internal/arrdownload"
	"github.com/braedonsaunders/ether/internal/artwork"
	artworkservice "github.com/braedonsaunders/ether/internal/artwork/service"
	"github.com/braedonsaunders/ether/internal/auditlog"
	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/availability"
	"github.com/braedonsaunders/ether/internal/backup"
	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/cachefill"
	"github.com/braedonsaunders/ether/internal/calendar"
	"github.com/braedonsaunders/ether/internal/cardigann"
	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/clusterplayback"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/diagnostics"
	"github.com/braedonsaunders/ether/internal/disc/bdj"
	"github.com/braedonsaunders/ether/internal/discovery"
	"github.com/braedonsaunders/ether/internal/diskroom"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/episodeorder"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/extras"
	"github.com/braedonsaunders/ether/internal/favorites"
	"github.com/braedonsaunders/ether/internal/flows"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/plextimeline"
	"github.com/braedonsaunders/ether/internal/frontends/vela"
	"github.com/braedonsaunders/ether/internal/handles/capability"
	"github.com/braedonsaunders/ether/internal/hoststat"
	"github.com/braedonsaunders/ether/internal/httpclient"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/match"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/lane"
	"github.com/braedonsaunders/ether/internal/langfeat"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/lifecycle"
	"github.com/braedonsaunders/ether/internal/liveevents"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/llm"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/logfile"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/loudness"
	"github.com/braedonsaunders/ether/internal/markers"
	"github.com/braedonsaunders/ether/internal/mdblist"
	"github.com/braedonsaunders/ether/internal/mediaservers"
	"github.com/braedonsaunders/ether/internal/migrate"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/notify"
	"github.com/braedonsaunders/ether/internal/notinterested"
	"github.com/braedonsaunders/ether/internal/onair"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
	"github.com/braedonsaunders/ether/internal/overlays"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/personalize"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/plexguid"
	plexmeta "github.com/braedonsaunders/ether/internal/plexmeta"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/plexwatch"
	"github.com/braedonsaunders/ether/internal/pluginitems"
	"github.com/braedonsaunders/ether/internal/prefetch"
	"github.com/braedonsaunders/ether/internal/prerolls"
	"github.com/braedonsaunders/ether/internal/ramcache"
	"github.com/braedonsaunders/ether/internal/ratings"
	"github.com/braedonsaunders/ether/internal/recommend"
	"github.com/braedonsaunders/ether/internal/releasehealth"
	"github.com/braedonsaunders/ether/internal/remote"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/safefetch"
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/screens"
	"github.com/braedonsaunders/ether/internal/segcache"
	"github.com/braedonsaunders/ether/internal/service"
	"github.com/braedonsaunders/ether/internal/sessions"
	"github.com/braedonsaunders/ether/internal/simkl"
	"github.com/braedonsaunders/ether/internal/spike"
	"github.com/braedonsaunders/ether/internal/startup"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/stats"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/stream"
	"github.com/braedonsaunders/ether/internal/stremio"
	"github.com/braedonsaunders/ether/internal/subtitles"
	"github.com/braedonsaunders/ether/internal/sysload"
	"github.com/braedonsaunders/ether/internal/telemetry"
	"github.com/braedonsaunders/ether/internal/tmdb"
	"github.com/braedonsaunders/ether/internal/trackprefs"
	"github.com/braedonsaunders/ether/internal/trakt"
	"github.com/braedonsaunders/ether/internal/transcode"
	"github.com/braedonsaunders/ether/internal/trickplay"
	"github.com/braedonsaunders/ether/internal/updater"
	"github.com/braedonsaunders/ether/internal/uploadbudget"
	"github.com/braedonsaunders/ether/internal/usenet"
	"github.com/braedonsaunders/ether/internal/vault"
	"github.com/braedonsaunders/ether/internal/veladist"
	"github.com/braedonsaunders/ether/internal/viewerlang"
	"github.com/braedonsaunders/ether/internal/viewerpolicy"
	"github.com/braedonsaunders/ether/internal/watchlist"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Options configure a run.
type Options struct {
	clusterSetup *clusterSetup
	// NotificationExecutable enables the independent crash watcher for executable runs.
	NotificationExecutable string
	DataDir                string
	// searchInMemory keeps the names that search asks in memory, where a search
	// takes in what was just written. Tests that search right after a write
	// set it; a server's search is seconds behind.
	searchInMemory bool
	Version        string
	// Logger receives everything; the admin log ring is teed onto it.
	Logger *slog.Logger
	// LogLevel controls the process handler, including existing child loggers.
	LogLevel *slog.LevelVar
	// Spike forces spike mode (local files, no Usenet) on top of config.
	Spike bool
	// SpikeFiles are extra local files for spike mode.
	SpikeFiles []string
	// DBRetryMin / DBRetryMax bound the backoff while a clustered node
	// waits at startup for an unreachable PostgreSQL server (1s / 30s).
	DBRetryMin, DBRetryMax time.Duration
	// FixtureMedia, when set, is the resolver indexer, release health checker,
	// and playback engine. Production leaves it nil.
	FixtureMedia interface {
		core.Indexer
		core.HealthChecker
		core.Engine
	}
	// FixtureTranscoder, when set, replaces the ffmpeg manager so every
	// protocol shares one transcode budget without an encoder binary.
	FixtureTranscoder core.Transcoder
	// CatalogNow, when set, is the catalog clock from construction. Tests
	// pin it so a minute snapshot cannot expire while a background browse runs.
	CatalogNow func() time.Time
	// fixtureCluster, when set, replaces the cluster runtime buildCluster
	// selected before any background work can read it. Tests use it to run
	// handlers against a controlled membership; production leaves it nil.
	fixtureCluster func(cluster.Cluster) cluster.Cluster
	// fixtureNow supplies a shared clock to time-sensitive fixture services.
	fixtureNow func() time.Time
	// fixtureMediUXTransport supplies recorded API and CDN responses to tests.
	fixtureMediUXTransport http.RoundTripper
	// fixtureLibraryNow controls the library snapshot clock independently.
	fixtureLibraryNow    func() time.Time
	fixturePerfTracePath string
	// fixtureSweepNotifications tracks the playback-failure bridge's enqueue
	// completions for the route sweep's post-response trace.
	fixtureSweepNotifications bool
	// fixtureEphemeralFrontendPorts binds each dedicated fixture listener to
	// an OS-assigned loopback port at startup.
	fixtureEphemeralFrontendPorts bool
	// moveChunkRows and moveAfterChunk tune an online database move's copy
	// (store.OnlineMoveOptions); tests use them to stop a move part way.
	moveChunkRows  int
	moveAfterChunk func(ctx context.Context, table string, rows int64) error
	// fixtureDisableAvailability lets catalog-only fixtures ignore provider availability from startup.
	fixtureDisableAvailability bool
	// fixtureDisablePluginScheduler keeps plugin scheduling and marketplace refreshes out of response fixtures.
	fixtureDisablePluginScheduler bool
	// fixtureBeforeListening runs as the server starts listening, before
	// anything held for that moment is released (startup guardrail).
	fixtureBeforeListening func()
	// fixtureDisablePluginWriteChunkBudget lets catalogue fixture writes use
	// the test context without the bulk writer's per-transaction timer.
	fixtureDisablePluginWriteChunkBudget bool
	// fixtureStartupSubtitleWait overrides the broker's foreground wait in tests.
	fixtureStartupSubtitleWait time.Duration
	// fixtureListen, when set, opens the server's internal listeners in
	// place of net.Listen, so a test can run the whole server on a fake
	// clock (testing/synctest), where a socket wait would stop time.
	fixtureListen func(network, address string) (net.Listener, error)
	// fixtureDial, when set, is how the server reaches its own listeners
	// (the watchdog's probe) when fixtureListen opened them.
	fixtureDial func(ctx context.Context, network, address string) (net.Conn, error)
	// fixtureFakeClock runs Run inside a synctest bubble: it leaves out the
	// two process-wide shadow loggers (lane and debrid claims), whose
	// channels exist before any bubble, and the Plex GDM responder, whose
	// UDP sockets cannot be faked: either would stop the bubble's clock.
	// None of them touches the database. An unfinished upgrade goes on
	// without waiting for the start to settle.
	fixtureFakeClock bool
	// fixtureListenPacket, when set, opens the shared LAN discovery socket
	// in place of a UDP socket.
	fixtureListenPacket func() (net.PacketConn, error)
	// FlowActions optionally injects a Flows action registry; nil creates an
	// empty registry ready for dynamic built-in and plugin action registration.
	FlowActions flows.ActionRegistry
	// plextvHTTP, when set, is the HTTP client used by the plex.tv client in tests.
	plextvHTTP *http.Client
	// debridProviderOptions points provider calls at loopback fixtures in tests.
	debridProviderOptions debrid.ProviderOptions
	// urlImages, when set, replaces the untrusted remote image fetcher in tests.
	urlImages frontend.UntrustedImageFetcher
	// diskUsage, when set, replaces the cache volume measurement behind the
	// segment cache's free-space floor, so tests never depend on the free
	// space of the machine running them.
	diskUsage segcache.DiskUsageFunc
	// liveTVGuide, when set, makes this node read Live TV guide snapshots
	// from it instead of building them, as a passive cluster node does, so
	// tests can hold a guide in its warming state.
	liveTVGuide func(context.Context, string) (livetv.PlacedGuideSnapshot, error)
	// front is Serve's listener, bound before the database opens; nil
	// when an App is run on its own (tests), which then binds in Run.
	front *frontDoor
	// lock is Serve's hold on the data directory, kept across starts; nil
	// when an App is run on its own, which then takes it itself.
	lock *instanceLock
	// setupCode carries the first-run setup code across the Apps Serve
	// starts in one process; nil when an App is run on its own.
	setupCode *setupCodeCarry
}

// setupCodeCarry keeps one first-run setup code for the whole process. A
// database switch from the setup wizard replaces the App in place, and a
// browser admitted by the code must stay admitted, exactly as without the
// restart: a new code could not be redeemed once Plex is claimed.
type setupCodeCarry struct{ code *admin.SetupCode }

// App is a running Ether server.
type App struct {
	homeSettingsNamed    atomic.Pointer[namedHomeSettings]
	setupHomeMu          sync.Mutex
	streamScopes         streamScopes // provider scope per open vault stream
	scopeMu              sync.Mutex   // orders provider scope updates
	rechecker            *vault.Rechecker
	scopeSynced          bool
	syncedScope          string
	catalogueAdmission   *semaphore.Weighted
	catalogueBulkReserve *semaphore.Weighted
	settled              chan struct{}         // closed once the start has settled; nil where nothing waits for it
	keepReaders          func(context.Context) // of SQLite, while nobody asks
	sqliteReadGate       *store.CatalogueReadGate
	pageBuilds           atomic.Int64 // Homes that are being built for somebody (beginPageBuild)
	sqliteBulkAdmission  *semaphore.Weighted
	sqliteBulkRender     *semaphore.Weighted

	badReleaseWake   chan struct{}
	badReleaseBus    *clusterbus.Invalidator
	background       appWork // finite work observed by quiesce
	startupWork      lifecycle.Activity
	workers          appWork // server lifetime work, joined at Close
	mediaScan        mediaScanQueue
	proxyAuth        *admin.ProxyAuth
	adminRoutes      *admin.Handler
	deployment       *deploymentRuntime
	brokerPlayback   core.Playback
	bdjRuntime       *bdj.BundleManager
	brokerTranscoder core.Transcoder
	perf             *perfObserver // per-request database cost, budgets and trace
	availability     *availability.Service
	// availabilityLive publishes availability to background workers (the
	// personalization builder) that start before buildAvailability runs.
	availabilityLive atomic.Pointer[availability.Service]
	// built is closed once build has constructed every service, releasing
	// background builders (personalization) that read them.
	built          chan struct{}
	opts           Options
	log            *slog.Logger
	baseLog        *slog.Logger
	lanRefusals    lanRefusalLogLimiter
	logs           *admin.LogBuffer
	playLogs       *stats.SessionLogSink
	support        *diagnostics.Recorder
	cfg            *config.Store
	savedSecrets   savedSecrets // of cfg, for the diagnostics recorder
	noClientIPLog  lanRefusalLogLimiter
	proxyMu        sync.Mutex
	pluginLiveTVMu sync.Mutex
	iptvSyncMu     sync.Mutex
	arrMu          sync.Mutex
	arrDownloads   *arrdownload.Service
	arrSweeps      map[string]*arrCataloguePass // guarded by arrMu
	arrStatesTried map[string]time.Time         // guarded by arrMu
	arrEvents      chan queuedArrEvent
	catalogueWake  chan struct{}
	keptSyncMu     sync.Mutex
	prowlarrMu     sync.Mutex
	apiKeysMu      sync.Mutex
	apiKeys        *identity.APIKeys
	prowlarrHealth config.Prowlarr
	prowlarrState  string
	prowlarrKept   bool
	proxyGen       uint64
	proxyReady     bool
	proxyPrefixes  []netip.Prefix
	proxyEntries   []string
	proxyNamed     bool

	arrReportedRoots atomic.Pointer[arrReportedRoots]

	// seenFamilies records a client family policy once per process. Playback
	// does not take a write lock to refresh last_seen.
	seenFamilies       map[frontendFamilyKey]string
	familyWrites       *store.Outbox[frontendFamilyKey, frontendFamilyObservation]
	familyMu           sync.Mutex
	familyClosed       bool
	personalHomeWrites *store.Outbox[personalHomeKey, personalHomeWrite]
	personalHomeHashes *personalHomeStored
	// homeArtwork holds the titles Home showed (keepArtwork).
	homeArtwork   homeArtworkTitles
	db            *sql.DB
	sqliteMonitor *store.SQLiteMonitor
	// databaseURL is the cluster database, placed in join tokens
	// (cluster_settings.go); empty on a standalone server.
	databaseURL string
	dbConfig    config.Database

	// cluster is Solo on SQLite and Postgres on a shared database; peers
	// caches the other nodes' URIs for the plex.tv publisher.
	cluster            cluster.Cluster
	plays              *clusterplayback.PlayStore
	peers              *peerSet
	plexRegistrarEpoch atomic.Int64
	remoteCheck        singleflight.Group
	egress             *egressIP // this node's public address, heartbeated when clustered
	outboundDial       string    // last Usenet dial identity; a change drops warm connections
	// clusterFatal receives the error that ended this node's cluster
	// membership (a duplicate node identity); nil on a standalone server.
	clusterFatal chan error
	// dbAvail is this node's view of shared-database reachability: the
	// dedicated monitor updates it for the outboxes and owner status.
	// Nil for SQLite.
	dbAvail  *store.Availability
	dbOutage *startup.DatabaseOutage
	// draining is set while this node drains before installing an update
	// (heartbeated; see rolling.go).
	drainMu     sync.Mutex
	draining    atomic.Bool
	carried     carriedSessions
	doorDrain   doorDrain
	drainOwners atomic.Uint32
	newRoles    atomic.Pointer[config.NodeRoles] // wait for the next restart
	// serving is set once the public listener serves requests and cleared
	// when Run returns. A full server without a deployment file reports
	// cluster readiness from it (see fullServerDiagnostics).
	serving atomic.Bool

	tmdb                 *tmdb.Client
	tvmaze, keepTVmaze   tvmazeVerification
	libraries            *libraries.Service
	localMedia           *localmedia.Service
	localRunnerMu        sync.Mutex
	localFilesRunner     *localmedia.Runner
	localRunnerClosed    bool
	localRootMu          sync.Mutex
	arrFileMigrationDone atomic.Bool
	manualFileBrowser    manualFileBrowser
	libProfiles          *libraryProfiles
	seasonRules          seasonRuleCache // library season rules (season_rules.go)
	catalog              *catalog.Catalog
	catalogJobs          context.Context
	metadataSources      *core.MetadataSources

	catalogStatusSnapshot atomic.Pointer[catalog.Stats]
	// catalogStatusAt is when the snapshot was last sampled (unix nanos);
	// catalogStatusWanted asks the sampler for a fresh one.
	catalogStatusAt     atomic.Int64
	catalogStatusWanted chan struct{}
	// titleRefresh serves app "Refresh metadata" requests (title_refresh.go).
	titleRefresh     *titleRefresher
	titleRefreshOnce sync.Once
	collections      *collections.Service
	images           *artwork.Images
	// titlePosterRenderer draws generated posters (titlePosters).
	titlePosterOnce     sync.Once
	titlePosterRenderer *artwork.Renderer
	favorites           *favorites.Service
	viewerLanguages     *viewerlang.Store
	notInterested       *notinterested.Service
	playlists           core.Playlists
	state               *state.State
	trakt               *trakt.Client
	simklDevice         *simkl.DeviceManager
	mdblistTokens       *mdblist.TokenStore
	llm                 *llm.Service
	llmHealth           llm.HealthTracker
	recommend           *recommend.Recommender
	personalize         *personalize.Engine
	subtitles           *subtitles.Service
	lang                *langfeat.Service
	fetcher             *usenet.Fetcher
	cache               *segcache.Cache
	cacheEvictionMu     sync.Mutex
	memoryCache         *ramcache.Cache
	diskRoom            *diskroom.Room // what waits for the cache disk, of both engines
	mediaFiles          *blobcache.Cache
	cacheConfig         atomic.Pointer[config.Cache]
	cacheBudgetMu       sync.Mutex
	previewDisk         *transcode.PreviewDisk
	previewThumbnails   *transcode.Thumbnails
	cacheStartupIssue   *cacheStartupIssue
	engine              *stream.Engine
	vault               vault.Store
	providerSpeedRuns   sync.Map
	indexers            *newznab.Manager
	sites               *cardigann.Service // built-in indexer sites from owner-installed definitions
	addons              *stremio.Service   // Stremio stream addons configured as indexers

	cacheSnapshots cacheSnapshots

	// Debrid: torrent releases stream through owner debrid accounts. The
	// wrappers dispatch on the payload and delegate Usenet to engine and
	// indexers, so every consumer uses media and sources.
	keepRunner    runner.Runner
	keepLooks     keptLooks       // lists that changed, to be told to it
	keepMirror    *keep.Mirror    // Ready kept titles; built before the vault and resolver report to it
	keepNotes     *keep.PlayNotes // kept-open notes Play hands over; written in the background
	keepNZBNotes  *nzbNotes
	keepNZBTurn   *match.NZBTurn
	debrid        *debrid.Service
	media         *debrid.Engine  // core.Engine + core.HealthChecker over engine
	sources       *debrid.Indexer // core.Indexer over indexers
	resolver      *resolver.Service
	releaseHealth *releasehealth.Service
	guides        *resolver.TrashGuides
	dictionarry   *resolver.Dictionarry
	qualitySync   *resolver.QualitySyncer
	transcoder    *transcode.Manager
	sourceProber  *transcode.SourceProber
	clusterVideo  atomic.Bool
	trickplay     *trickplay.Owner
	load          *sysload.Sampler // machine load for the Overview
	playback      *playback.Manager
	// pinUpkeepWake wakes the preferred pin upkeep schedule.
	pinUpkeepWake pinUpkeepWake
	uploadBudget  *uploadbudget.Manager
	tracePlayback bool // ETHER_TRACE_PLAYBACK, set in buildPlayback
	prefetch      *prefetch.Prefetcher
	cachefill     *cachefill.Manager
	plextv        *plextv.Client
	plexGUID      *plexguid.Service
	// artworkIdle reports the shared artwork queues' pending work, for
	// waitForIdle.
	artworkIdle         []func() <-chan struct{}
	plexMeta            *plexmeta.Service
	plexWatch           *plexwatch.Service
	plexServers         *plexwatch.Servers
	mediaServers        *mediaservers.Service
	users               *auth.Service
	sessionEvents       *sessions.EventBus
	sessionCoordination *sessions.Coordination

	certs     *plextv.CertManager
	registrar *plextv.Registrar
	gdm       *remote.GDMResponder

	episodeorder      *episodeorder.Service
	watchlist         *watchlist.Service
	ratings           *ratings.Service
	overlays          *overlays.Service
	discoveryPersonal *personalize.Discovery
	discoveryFeatures *discovery.Features
	wideArt           *wideArt
	stats             *stats.Service
	hostResources     *hoststat.Resources
	notifications     *notify.Service
	livetv            *livetv.Service
	liveTVWorker      atomic.Bool
	// liveTVReleased: this server gave Live TV up and reads nothing of it.
	liveTVReleased atomic.Bool
	endLiveTV      func() // ends Live TV placement; nil on a server without a cluster
	// liveTVStandIn: this full server serves Live TV while the dedicated
	// node is not a live placement candidate. liveTVLockWait: Live TV is
	// wanted here but another node still holds the placement lock.
	liveTVStandIn      atomic.Bool
	liveTVAlone        atomic.Bool // no other live node could serve Live TV, as last seen
	liveTVLockWait     atomic.Bool
	placeServers       atomic.Pointer[[]cluster.Node] // who else could use the providers' connections
	placeRound         atomic.Pointer[placeRound]
	databaseSeen       atomic.Pointer[time.Time]   // when another server last reached it in an outage
	members            atomic.Pointer[keptMembers] // as last read
	lastMembers        atomic.Pointer[[]cluster.Node]
	placesAnswered     usedOnce
	relayedPlays       relayedPlays
	livePlays          sync.Map // public ID -> *routedPlay
	retiringLive       sync.Map // superseded worker IDs awaiting Stop
	liveTVActivityAt   atomic.Int64
	liveTVRequests     atomic.Pointer[lifecycle.Group]
	liveTVOwnerHandler http.Handler
	liveTVOnAirHandler http.Handler
	liveDVRLibrary     *dvrLibrary
	recordingGenres    recordingGenres
	calendar           *calendar.Service
	trackprefs         *trackprefs.Service
	markers            *markers.Service
	extras             *extras.Service
	prerolls           *prerolls.Service
	pluginContent      *onair.PluginContentCache
	onair              *onair.Service
	backups            *backup.Service
	migration          *migrate.Service
	safety             *safety.Service
	updates            *updateState
	frontends          *frontendRuntime
	clientLogs         *logfile.ClientLogs
	clientsDirOnce     sync.Once
	clientsDir         config.ClientsDirInfo
	velaOnce           sync.Once
	velaDist           *veladist.Manager
	velaSkinsOnce      sync.Once
	velaSkins          *vela.SkinStore
	velaSkinHTTP       *http.Client
	frontendClients    *frontendClients
	artwork            *artworkservice.Source
	mediuxOnce         sync.Once
	mediuxService      *ownerMediUX
	downloadRemuxer    core.DownloadRemuxer
	plexMetaMu         sync.Mutex
	plexMetaClose      func()
	spikeLibrary       *spike.Library
	handler            http.Handler
	consoleHandler     http.Handler
	front              atomic.Pointer[frontDoor]
	instanceLock       *instanceLock
	closers            []func()
	closeOnce          sync.Once
	// lateClosers stops services built on first use after startup.
	lateClosers       lateClosers
	fallbackItemsOnce sync.Once
	fallbackItems     *pluginitems.Service
	consoleServices   consoleServices
	stopPrewarm       context.CancelFunc
	prewarmDone       chan struct{}
	// tracker reports this start's progress on the startup status page.
	tracker   *startup.Tracker
	shutdown  *shutdownProgress
	watchStop watchShutdown
	// restored is the report of a restore applied (or rolled back) at this
	// start; boundNow is set when this start bound the front door.
	restored *backup.Report
	boundNow bool
	// dumpImported is set when this start imported a restored dump.
	dumpImported bool
	// readPending reads the restore record (backup.ReadPending when nil).
	readPending func(dataDir string) (*backup.Pending, error)
	// integrity is the database's last integrity check (SQLite).
	integrity         atomic.Pointer[store.Integrity]
	integrityChecking atomic.Bool
	shrink            atomic.Pointer[databaseShrink]
	firstSyncRuns     atomic.Bool // a new server's first catalogue sync
	// checkRun is the database check that maintenance may end, nil while none
	// runs (database_check.go).
	checkRun            atomic.Pointer[checkRun]
	checkLimits         store.CheckLimits // zero: store.DefaultCheckLimits
	upgradeCheck        atomic.Bool       // checkRun is the one after an upgrade
	upgradeSpacePending atomic.Bool
	// integrityCheckFailed is why the console's last database check could
	// not run, nil after one that ran.
	integrityCheckFailed atomic.Pointer[string]
	listening            listenLatch // opens when the server listens (listening.go)
	maintenance          maintenanceControl
	vaultCompact         func(context.Context) error

	// compaction is the owner's "Compact database" action (dbcompact.go).
	compaction databaseCompaction
	// restart is an owner-requested restart (restart.go).
	restart restartState
	// Extensibility (docs/extend/SPEC.md). Each runtime type lives in its own
	// file and is owned by one workstream: extend.go, console_stream.go,
	// plugins.go and agent.go.
	extendRT           *extendRuntime
	streamRT           *consoleStreamRuntime
	pluginsRT          *pluginRuntime
	loudness           *loudness.Service
	screenPublish      *screens.PublishStore
	agentRT            *agentRuntime
	eventBus           *events.Bus
	plexWebhooks       *plextv.WebhookDelivery
	eventRegistry      *events.Registry
	adminRolesOnce     sync.Once
	adminRoles         *admins.Store
	auditlogOnce       sync.Once
	auditlog           *auditlog.Store
	problemsRT         problemsRuntime
	libraryRulesMu     sync.Mutex // one note of a library's rules at a time
	libraryRulesPause  func()     // a test's own, between two tries (publishLibraryRules)
	systemEvents       *systemEventHooks
	flowsRT            *flowsRuntime
	liveEvents         *liveevents.Hub
	liveWatchMatcher   *liveevents.WatchMatcher
	liveAlertEngine    *liveevents.AlertEngine
	liveAlertScheduler *liveevents.AlertScheduler
	pluginLiveOnce     sync.Once
	pluginLive         *PluginLiveService
}

func (a *App) fixtureClock() func() time.Time {
	if a.opts.fixtureNow != nil {
		return a.opts.fixtureNow
	}
	return parityClock()
}

// newLogStack builds the app logger: base's sink, the in-memory buffer and the
// per-play sink, all behind one redaction layer.
func newLogStack(base *slog.Logger, logs *admin.LogBuffer, playLogs *stats.SessionLogSink, support ...*diagnostics.Recorder) *slog.Logger {
	return slog.New(logredact.Around(base.Handler(), func(sink slog.Handler) slog.Handler {
		handler := playLogs.Wrap(admin.TeeHandler(sink, logs))
		if len(support) > 0 {
			handler = support[0].WrapServerLogs(handler)
		}
		return handler
	}))
}

// serverStoreOptions is how a server opens its database. With background,
// only the schema is applied before the server listens: backfills, index
// builds and the copy from before the upgrade finish in serveOnlineWork and
// runUpgradeWork. Without it (a restore was just applied, or the database is
// being moved) the open finishes everything itself. The upgrade guardrail
// test opens its databases with these options.
func serverStoreOptions(background bool) store.Options {
	options := store.Options{
		DeferPlannerStats: true, DeferPostgresIndexes: true,
		DeferMigrationScan: background, OnlineUpgrade: background,
	}
	return options
}

// New builds every component. Nothing listens until Run.
func New(ctx context.Context, opts Options) (_ *App, err error) {
	if opts.DataDir == "" {
		opts.DataDir = config.DefaultDataDir()
	}
	if opts.Version == "" {
		opts.Version = updater.Version
	}
	a := &App{opts: opts, badReleaseWake: make(chan struct{}, 1), catalogStatusWanted: make(chan struct{}, 1), logs: admin.NewLogBuffer(4000), playLogs: stats.NewSessionLogSink()}
	a.clientLogs = logfile.NewClientLogs(filepath.Join(opts.DataDir, "logs"))
	if opts.front == nil {
		// Not started through Serve: nothing will announce a listening moment.
		a.listening.release()
	}
	base := opts.Logger
	if base == nil {
		if a.opts.LogLevel == nil {
			a.opts.LogLevel = new(slog.LevelVar)
		}
		base = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: a.opts.LogLevel}))
	}
	// The in-memory buffer behind Logs and the per-play session sink get the same scrubbing as the file.
	// Unwrap any outer redaction handler on base so we scrub once before teeing.
	a.support = diagnostics.New(a.supportDeps())
	a.log = newLogStack(base, a.logs, a.playLogs, a.support)
	a.baseLog = base
	slog.SetDefault(a.log)
	// The log buffer always enables Debug, so the default logger can't tell
	// the store whether anyone wants debug output; the configured sink can.
	debuggate.Set(func(ctx context.Context) bool { return base.Handler().Enabled(ctx, slog.LevelDebug) })
	if opts.front != nil {
		a.proxyAuth = opts.front.proxyAuth
	} else {
		a.proxyAuth = admin.LoadProxyAuth(a.log)
	}
	// Serve holds the data directory's lock across starts, so a retried
	// start never lets another instance in; an App run on its own takes it.
	if opts.lock == nil {
		if a.instanceLock, err = acquireInstanceLock(opts.DataDir); err != nil {
			return nil, err
		}
		a.closers = append(a.closers, a.instanceLock.Release)
	}
	a.perf = newPerfObserver(a.log.With("component", "perf"), opts.fixturePerfTracePath)
	a.closers = append(a.closers, a.perf.close)
	started := false
	defer func() {
		if !started {
			a.rollbackPendingRoleChange(err)
			a.Close()
			// A restore applied at this start that cannot start puts the
			// original files back now, with the reason.
			if a.rollbackUnconfirmed(err) {
				err = fmt.Errorf("%w: %w", errRestoreRolledBack, err)
			}
		} else {
			a.confirmPendingRoleChange()
		}
	}()
	if err := config.ValidateOperatorPolicy(); err != nil {
		return nil, startFail(startup.FailConfig, err)
	}
	if err := a.confirmUpdateStartup(); err != nil {
		return nil, err
	}
	a.tracker = startup.NewTracker(opts.Version, time.Now)
	// Provisioning reads and persists the active database selection. Apply
	// a prepared reset/undo before it opens the old PostgreSQL schema.
	pending, _ := backup.ReadPending(opts.DataDir)
	freshRecovery := pending != nil && pending.Fresh
	if freshRecovery {
		if err := a.applyPendingRestore(ctx); err != nil {
			return nil, err
		}
	}
	if err := a.prepareDeployment(ctx); err != nil {
		return nil, err
	}
	if opts.front != nil && (a.deployment == nil || a.deployment.settings.Roles.FullServer()) {
		a.tracker = opts.front.tracker
		a.front.Store(opts.front)
		a.tracker.Begin()
		if err := a.openFrontDoor(); err != nil {
			return nil, err
		}
	}
	// A restore requested before the restart replaces the settings and the
	// database now, before anything has opened them.
	if !freshRecovery {
		if err := a.applyPendingRestore(ctx); err != nil {
			return nil, err
		}
	} else {
		if a.restoreApplied() {
			a.tracker.Restoring(a.restored.Source)
		} else if report, _ := backup.ReadReport(opts.DataDir); report != nil && report.Status == "failed" {
			a.tracker.RestoreFailed(true)
		}
	}

	ctx = store.WithWorkProgress(ctx, a.upgradeProgress)
	a.tracker.Work("settings", 0, 0)
	// Opening the config may rewrite it for this version, so capture the
	// files as they are now: a pre-migrate database snapshot stores them, so
	// the snapshot can be restored together with its matching settings.
	snapshotFiles, snapshotErr := preUpgradeFiles(opts.DataDir)
	if snapshotErr != nil {
		a.log.Warn("pre-upgrade companion files incomplete; database snapshot alone may not restore settings and credentials", "err", snapshotErr)
	}
	openConfig := config.Open
	if a.restoreApplied() && a.restored.Kind != "start_fresh" {
		openConfig = config.OpenAfterRestore
	}
	if a.cfg, err = openConfig(opts.DataDir); err != nil {
		return nil, startFail(startup.FailConfig, fmt.Errorf("config: %w", err))
	}
	a.takeWaitingRoles()
	a.applyOutbound(a.cfg.Read())
	config.SetDebridKindAllowedFunc(a.cfg.OperatorPolicy().AllowsDebridKind)
	a.startTelemetry(ctx)
	// Subscribe independently of playback/source wiring: specialist roles also
	// serve the console. Subscribers receive the effective config, including
	// an environment lock. Keep a startup --log-level flag until an edit.
	if a.opts.LogLevel != nil {
		if opts.Logger == nil {
			level := slog.LevelInfo
			_ = level.UnmarshalText([]byte(a.cfg.Get().Server.LogLevel))
			a.opts.LogLevel.Set(level)
		}
		a.cfg.Subscribe(func(c config.Config) {
			level := slog.LevelInfo
			if c.Server.LogLevel == "" || level.UnmarshalText([]byte(c.Server.LogLevel)) == nil {
				a.opts.LogLevel.Set(level)
			}
		})
	}
	if warning := config.DataDirWarning(opts.DataDir); warning != "" {
		a.log.Warn(warning)
	}
	warnInvalidEnvTrustedProxies(a.log)
	warnInvalidEnvMetadataEndpoints(a.log)
	a.logClientsDirStatus()
	warnInvalidEnvAIDefault(a.log)
	if err := a.keepListeningPort(); err != nil {
		return nil, startFail(startup.FailConfig, err)
	}
	cfg := a.cfg.Read()
	if opts.Spike {
		_ = a.cfg.Update(func(c *config.Config) error {
			c.Spike.Enabled = true
			c.Spike.LocalFiles = appendUnique(c.Spike.LocalFiles, opts.SpikeFiles...)
			return nil
		})
		cfg = a.cfg.Read()
	}
	dbCfg := cfg.Database.Effective(os.Getenv)
	if a.deployment != nil {
		dbCfg = cfg.Database
	}
	a.dbConfig = dbCfg
	a.prepareAutoSpecialistRuntime(cfg, dbCfg)
	if err := a.validateRuntimeSettings(cfg.Server, dbCfg); err != nil {
		return nil, a.runtimeSettingsError(cfg.Server, dbCfg, err)
	}
	a.tracker.SetDatabase(trackedDatabase(dbCfg))
	var dialect store.Dialect
	// A clustered node whose PostgreSQL server is briefly unreachable at
	// boot waits for it here (logging every attempt) rather than exiting
	// and being restarted in a tight loop by the service manager. Only the
	// startup status page answers meanwhile — on purpose: a node that
	// cannot reach the shared database must not answer Plex clients or GDM
	// discovery, and it is out of the published connections because it is
	// not heartbeating. The hang watchdog only starts in Run. Errors
	// retrying cannot fix (bad password, missing database, invalid URL)
	// still fail at once.
	var gate store.MigrationGate
	var selfID string
	if dbCfg.Clustered() {
		id, err := cluster.LoadIdentity(opts.DataDir)
		if err != nil {
			return nil, fmt.Errorf("cluster: %w", err)
		}
		selfID = id.NodeID
		gate = startupMigrationsGate(id.NodeID, cfg.Database.DeferMigrations, clusterLiveAfter, time.Now)
	}
	dbCtx, dbCancel := ctx, func() {}
	if opts.clusterSetup != nil && opts.clusterSetup.move.opening() {
		dbCtx, dbCancel = context.WithTimeout(ctx, 45*time.Second)
	}
	backgroundUpgrade := !a.restoreApplied() && (opts.clusterSetup == nil || !opts.clusterSetup.move.opening())
	storeOptions := serverStoreOptions(backgroundUpgrade)
	storeOptions.Version = opts.Version
	storeOptions.DataDir, storeOptions.Driver, storeOptions.URL = opts.DataDir, dbCfg.Driver, dbCfg.URL
	storeOptions.Logger, storeOptions.MigrationGate = a.log.With("component", "store"), gate
	storeOptions.SnapshotFiles, storeOptions.Progress = snapshotFiles, a.storeProgress
	databaseOpened := a.startupStep("open database and apply schema updates")
	a.db, dialect, err = store.OpenWithRetry(auth.WithAccountLanguage(context.WithValue(dbCtx, arrMigrationDirectory{}, opts.DataDir), cfg.Catalog.Language), storeOptions, store.RetryOptions{
		MinBackoff: a.opts.DBRetryMin, MaxBackoff: a.opts.DBRetryMax,
		OnRetry: func(attempt int, wait time.Duration, err error) {
			if errors.Is(err, store.ErrMigrationDeferred) {
				a.tracker.Waiting(startup.PhaseWaitingCluster, attempt, wait, err)
				if dbCfg.Clustered() {
					a.renewDeferredUpdateLease(dbCtx, dbCfg.URL, selfID, a.opts.Version, err)
				}
				a.log.Warn("database: waiting before migrating the shared schema",
					"attempt", attempt, "retry", wait,
					"blockingNodes", strings.Join(blockingNodesFromMigrationErr(err), ", "),
					"reason", err)
				return
			}
			a.reportDatabaseOpenRetry(dbCfg, attempt, wait, err)
		},
	})
	dbCancel()
	databaseOpened()
	if err != nil {
		a.Close() // libera o instance lock (o db não foi aberto)
		return nil, startFail(openFailure(err, dbCfg.IsPostgres()), fmt.Errorf("database: %w", err))
	}
	a.perf.db = a.db
	if dialect == store.Postgres {
		// Share FIFO admission across frontends, including the catalogue work
		// that still needs the primary pool for authorization and writes.
		a.catalogueAdmission = semaphore.NewWeighted(store.PostgresCatalogueCapacity)
		a.catalogueBulkReserve = semaphore.NewWeighted(store.PostgresCatalogueCapacity - 1)
		a.perf.catalogueReadDB = store.CatalogueReader(store.WithCatalogueRead(ctx), a.db)
	}
	phaseStart := time.Now()
	phase := func(name string) {
		a.log.Info("startup phase", "phase", name, "duration", time.Since(phaseStart))
		phaseStart = time.Now()
	}
	a.closers = append(a.closers, a.closeDatabase, store.TrackBookkeeping(a.db))
	if dialect == store.Postgres {
		if err := a.startDatabaseMonitor(ctx, dbCfg.URL); err != nil {
			a.Close()
			return nil, err
		}
	}
	a.initPersonalHomeWriter()
	if dialect == store.SQLite {
		path := filepath.Join(opts.DataDir, "ether.db")
		a.prepareUpgradeSpace(ctx, path)
		monitor, stop := store.MonitorSQLite(path)
		a.sqliteMonitor = monitor
		a.closers = append(a.closers, stop)
	}
	a.closers = append(a.closers, identity.TrackBackgroundWrites(a.db))
	// The rest of construction writes through the gate in startup steps
	// (restored-dump import, credential sealing, seeding). Hold the gate
	// in maintenance mode until New returns so anything already writing
	// beside it queues instead of failing at 10 s (#407).
	if endHold, herr := store.MaintenanceHold(ctx, a.db); herr != nil {
		a.log.Warn("startup maintenance hold", "err", herr)
	} else {
		defer endHold()
	}
	a.cfg.SetPolicyEpoch(func() error { return a.publishPolicyConfig(context.Background()) })
	a.cfg.SetPolicyTx(a.policyTx())
	a.closers = append(a.closers, func() { a.cfg.SetPolicyEpoch(nil) }) // ends what is tried again
	restoreChecked := a.startupStep("check restored database")
	if err := a.checkRestoredIntegrity(ctx); err != nil {
		return nil, err
	}
	restoreChecked()
	if dialect == store.Postgres {
		a.log.Info("database: using PostgreSQL", "url", dbCfg.Redacted().URL)
		a.warnNewerSchema(ctx)
	}
	if err := a.buildCluster(dialect); err != nil {
		a.Close()
		return nil, fmt.Errorf("cluster: %w", err)
	}
	a.initEventBus()
	// A restored PostgreSQL-style bundle leaves a logical dump to import.
	restoreImported := a.startupStep("import restored data")
	if err := a.importRestoredDump(ctx); err != nil {
		a.Close()
		return nil, err
	}
	if err := a.revokeRestoredOwnerAPI(ctx); err != nil {
		a.Close()
		return nil, err
	}
	restoreImported()
	librariesOpened := a.startupStep("open library settings")
	// Libraries (v0.3.8 §1): seed Movies/TV Shows and move the retired
	// config library names onto libraries 1/2 exactly once.
	libraryNow := opts.fixtureLibraryNow
	if libraryNow == nil {
		libraryNow = opts.fixtureNow
	}
	if a.libraries, err = libraries.New(ctx, a.db, libraries.Options{Logger: a.log.With("component", "libraries"), Now: libraryNow, CatalogueRulesTx: viewerpolicy.OweConfig, CompileCataloguePolicy: func(ctx context.Context, specs []core.LibraryExclusion, fallback string) (*libraryfilter.Filter, error) {
		if a.catalog == nil {
			return nil, fmt.Errorf("catalogue unavailable")
		}
		return a.catalog.CompileLibraryRules(ctx, specs, fallback)
	}, CompilePluginPolicy: func(ctx context.Context, id core.LibraryID, specs []core.LibraryExclusion, fallback string) (*libraryfilter.Filter, error) {
		if a.pluginsRT == nil || a.pluginsRT.pluginitems == nil {
			return nil, fmt.Errorf("plugin items unavailable")
		}
		lib, err := a.libraries.Get(ctx, id)
		if err != nil {
			return nil, err
		}
		if lib.Source == core.LibraryCollection && lib.IsPluginBacked() {
			kind, err := a.pluginsRT.pluginitems.GetKind(ctx, lib.PluginID, lib.KindKey)
			if err != nil {
				return nil, err
			}
			id = kind.LibraryID
		}
		return a.pluginsRT.pluginitems.CompilePolicy(ctx, id, specs, fallback)
	}}); err != nil {
		a.Close()
		return nil, fmt.Errorf("libraries: %w", err)
	}
	if moviesName, showsName := a.cfg.LegacyLibraryNames(); moviesName != "" || showsName != "" {
		if err := a.libraries.MigrateConfigNames(ctx, moviesName, showsName); err != nil {
			a.Close()
			return nil, fmt.Errorf("libraries: migrate config names: %w", err)
		}
		if err := a.cfg.ClearLegacyLibraryNames(); err != nil {
			a.log.Warn("libraries: could not clear migrated library names", "err", err)
		}
	}
	librariesOpened()
	keyChecked := a.startupStep("check credential key")
	if err := a.checkCredentialKey(ctx); err != nil {
		a.Close()
		return nil, startFail(startup.FailCredentialKey, err)
	}
	keyChecked()
	upgradesDone := a.startupStep("upgrade stored credential blobs and settings")
	if err := a.withStartupMigrationLock(ctx, func() error {
		if err := a.migrateCredentialBlobs(ctx); err != nil {
			return fmt.Errorf("convert credential blobs: %w", err)
		}
		if a.clustered() {
			if err := a.attachCluster(ctx, dbCfg.URL); err != nil {
				return err
			}
			cfg = a.cfg.Read()
		}
		if err := a.migrateAppOverrides(); err != nil {
			return fmt.Errorf("migrate app overrides: %w", err)
		}
		cfg = a.cfg.Read()
		if err := a.libraries.MigrateConfigRules(ctx, cfg.Catalog.Exclusions, cfg.Catalog.VisibilityDefault); err != nil {
			return fmt.Errorf("libraries: migrate config rules: %w", err)
		}
		return nil
	}); err != nil {
		a.Close()
		return nil, err
	}
	upgradesDone()
	// Recheck after the shared settings overlay and override migration, before
	// constructing services. Role/address settings remain node-local.
	if err := a.validateRuntimeSettings(cfg.Server, dbCfg); err != nil {
		return nil, a.runtimeSettingsError(cfg.Server, dbCfg, err)
	}
	phase("database setup and credential blobs")
	a.tracker.Set(startup.PhaseStartingServices)
	a.reportSourceStartupIssues(ctx, cfg)
	for _, problem := range append(admin.ValidateConfig(cfg), validatePlaybackConfig(cfg)...) {
		a.log.Warn("saved configuration needs attention", "field", problem.Field, "reason", problem.Message)
	}
	if a.deployment == nil || cfg.Server.NodeRoles.FullServer() || cfg.Server.NodeRoles.Has(config.RoleLiveTV) || cfg.Server.NodeRoles.Has(config.RoleSource) || cfg.Server.NodeRoles.Has(config.RoleTranscode) {
		a.memoryCache = ramcache.New()
		a.memoryCache.SetBudget(cfg.Cache.MemoryBytes)
		a.closers = append(a.closers, a.memoryCache.Close)
	}
	if a.deployment != nil && !cfg.Server.NodeRoles.FullServer() {
		if cfg.Server.NodeRoles.Has(config.RoleLiveTV) {
			if err := a.buildLiveTVRole(ctx, cfg); err != nil {
				return nil, err
			}
			a.startHardwareChecks(ctx)
			started = true
			return a, nil
		}
		if cfg.Server.NodeRoles.Has(config.RoleServer) {
			if a.deployment.autoManaged {
				if err := a.buildAutoSpecialistPrivate(ctx, cfg); err != nil {
					return nil, err
				}
			}
			if err := a.buildServerRole(ctx, cfg); err != nil {
				return nil, err
			}
			a.connectServerHooks()
			a.initUpdates()
			a.wireSystemEvents()
			a.syncOwnerRecovery(ctx)
			if err := a.startPersonalizationWorkers(ctx); err != nil {
				return nil, err
			}
			started = true
			return a, nil
		}
		if cfg.Server.NodeRoles.Has(config.RoleDelivery) {
			if a.deployment.autoManaged {
				if err := a.buildAutoSpecialistPrivate(ctx, cfg); err != nil {
					return nil, err
				}
			}
			if err := a.buildDeliveryRole(ctx, cfg); err != nil {
				return nil, err
			}
			started = true
			return a, nil
		}
		if cfg.Server.NodeRoles.Has(config.RoleTranscode) {
			if err := a.buildPrivateEncoder(cfg); err != nil {
				return nil, err
			}
		}
		if cfg.Server.NodeRoles.Has(config.RoleSource) {
			if err := a.buildSourceRole(ctx, cfg); err != nil {
				return nil, err
			}
		}
		if a.deployment.autoManaged {
			if err := a.buildAutoSpecialistPrivate(ctx, cfg); err != nil {
				return nil, err
			}
		} else {
			if err := a.buildPrivateCredentials(); err != nil {
				return nil, err
			}
			if err := a.buildClusterPlayback(ctx, cfg); err != nil {
				return nil, err
			}
		}
		started = true
		return a, nil
	}
	phase("role selection")
	cfg = a.adoptMountedCache(cfg)
	if err := a.build(ctx, cfg); err != nil {
		a.Close()
		return nil, err
	}
	phase("service construction")
	a.connectClusterHooks()
	a.initUpdates()
	a.wireSystemEvents()
	a.replayNotebook(ctx)
	// Keep the owner's recovery sign-in in step with the database.
	a.syncOwnerRecovery(ctx)
	phase("hooks and recovery")
	if err := a.startPersonalizationWorkers(ctx); err != nil {
		return nil, err
	}
	started = true
	return a, nil
}

// startupStep logs the name before work starts so an interrupted startup
// still identifies the step in progress.
func (a *App) startupStep(name string) func() {
	started := time.Now()
	a.log.Info("starting startup phase", "phase", name)
	return func() {
		a.log.Info("startup phase", "phase", name, "duration", time.Since(started))
	}
}

func (a *App) build(ctx context.Context, cfg config.Config) error {
	a.prepareAutoPrivateRuntime(ctx)
	if err := a.buildPrivateCredentials(); err != nil {
		return err
	}
	// One guide client serves the import console and the background sync,
	// so a listing fetched by either is cached for the other.
	ua := httpclient.FormatUserAgent(a.opts.Version)
	a.guides = resolver.NewTrashGuides(resolver.TrashOptions{UserAgent: ua})
	a.dictionarry = resolver.NewDictionarry(resolver.DictionarryOptions{
		UserAgent: ua,
		Client:    (&safefetch.Guard{}).Client(egress.Client(egress.CapMetadata, 30*time.Second)),
	})
	a.qualitySync = resolver.NewQualitySyncer(resolver.QualitySyncDeps{
		Guides:      a.guides,
		Dictionarry: a.dictionarry,
		Config:      a.cfg.Read,
		Save:        a.saveValidated,
		Logger:      a.log.With("component", "quality-sync"),
	})
	cfg.Cache = cfg.EffectiveCache()
	var err error
	if a.safety, err = safety.New(ctx, a.db); err != nil {
		return fmt.Errorf("safety: %w", err)
	}
	if err := a.withStartupMigrationLock(ctx, func() error {
		return a.migrateQualityRules(ctx)
	}); err != nil {
		return err
	}
	cfg = a.cfg.Read()
	cfg.Cache = cfg.EffectiveCache()
	a.applyOutbound(cfg)
	// Identity precedes model construction: background builders receive a fully
	// initialized auth service. Scorer consumers are built inside the model's
	// dependency phase before its workers start.
	if cfg.OperatorPolicy().Allows(operatorpolicy.PersistentCache) {
		a.previewDisk = newSeekPreviewDisk(a.opts.DataDir, cfg)
	}
	names := []string{"catalogue", "policy", "identity", "session events", "personalization", "sources", "playback", "cluster playback", "prefetch", "integrations"}
	for phase, build := range []func(context.Context, config.Config) error{
		a.buildCatalogue, func(context.Context, config.Config) error {
			a.safety.SetContextCatalogPolicy(a.catalog.VisibleForViewerContext, a.catalog.DiscoveryVisibleForViewerContext, a.catalog.PrepareVisibilityEvidence)
			a.safety.SetOwnerTags(a.catalog)
			return a.rebuildPolicyInputs(ctx)
		}, a.buildIdentity, a.buildSessionEvents, a.buildPersonalization,
		func(ctx context.Context, effective config.Config) error {
			if err := a.buildSources(ctx, effective); err != nil {
				return err
			}
			cfg.Cache = a.runningCacheConfig()
			return nil
		}, a.buildPlayback, a.buildClusterPlayback, func(ctx context.Context, cfg config.Config) error {
			a.optionalStartup(ctx, "prefetch", "Playback warming", a.buildPrefetch(ctx, cfg))
			return nil
		}, a.buildIntegrations,
	} {
		done := a.startupStep(names[phase])
		err := build(ctx, cfg)
		done()
		if err != nil {
			return err
		}
	}
	a.startHardwareChecks(ctx)
	return nil
}

// The repair cursor is committed with each batch. Retry from it if a
// foreground write or a database outage interrupts the backfill.
func (a *App) repairSourceAliases(ctx context.Context) {
	for ctx.Err() == nil {
		err := a.catalog.RepairSourceAliases(ctx)
		if err == nil || ctx.Err() != nil {
			return
		}
		a.log.Warn("catalog alias repair will retry", "err", err)
		timer := time.NewTimer(5 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// applyConfig pushes an edited config into the running components.
func (a *App) applyConfig(c config.Config) {
	c = admin.RuntimeSourceConfig(c)
	c.Cache = c.EffectiveCache()
	a.applyOutbound(c)
	a.tmdb.UpdateConfig(c.Catalog)
	a.llmHealth.SetConfig(c.LLM)
	a.llm.UpdateConfig(c.LLM)
	providers := a.keepSet()
	a.fetcher.UpdateConfig(c.Usenet)
	providersChanged := a.keepSet() != providers
	a.syncProviderScope()
	a.sites.ApplyConfig(c)
	// Plugin sources join the search manager and the resolver in the one
	// search order, so fan-out and ranking ties follow the same priorities.
	sources := a.withAddonIndexers(c)
	a.indexers.ApplyConfig(sources)
	a.syncVaultSourceNames(context.Background(), c.Indexers)
	a.engine.UpdateRepair(c.Usenet.Repair)
	a.engine.UpdateParallelism(c.Usenet.StreamParallelism())
	a.engine.UpdateArticlePrefix(c.Usenet.ServeArticlePrefix)
	accountsChanged := !reflect.DeepEqual(a.debrid.Config(), c.Debrid)
	a.debrid.UpdateConfig(c.Debrid)
	if accountsChanged {
		a.keepRunner.AccountsChanged(context.Background())
	}
	if accountsChanged || providersChanged {
		a.keepMirror.MarkAll() // the kept list follows it
	}
	if providersChanged && a.keepRunner.Store != nil {
		a.keepRunner.Store.Changed(context.Background()) // nobody has asked these for the kept NZBs
	}
	a.resolver.UpdateConfig(sources)
	a.keptSources(sources)
	previousShelfPolicy := a.catalog.PluginTitleCataloguePolicy(nil)
	a.catalog.UpdateConfig(c.Catalog)
	if previousShelfPolicy.DigitalOnly != (c.Catalog.ReleaseMode == config.ModeDigital) ||
		previousShelfPolicy.AllowUpcoming != c.Catalog.ShowUpcomingMovies {
		a.republishPluginShelfPolicies(context.Background())
	}
	previousCache := a.runningCacheConfig()
	a.configureCache(c.Cache)
	c.Cache = a.runningCacheConfig()
	a.engine.UpdatePlaybackReadAhead(c.Cache.PlaybackReadAhead())
	if a.cachefill != nil && !reflect.DeepEqual(previousCache, c.Cache) {
		a.cachefill.Wake()
	}
	a.playback.SetConfig(c)
	if a.prefetch != nil {
		a.prefetch.SetConfig(c.Cache)
	}
	if a.transcoder != nil {
		a.transcoder.UpdateConfig(c.Transcode)
		a.transcoder.SetPauseRetention(c.Server.PausedStreamRetention())
	}
	if a.state != nil {
		a.state.SetResumeAfter(c.Server.ResumeAfterSeconds)
	}
	timeline.SetResumeAfter(c.Server.ResumeAfterSeconds)
	if a.uploadBudget != nil {
		a.uploadBudget.OnSessionsChanged()
	}
	if a.deployment != nil && a.deployment.encoder != nil {
		a.deployment.encoder.UpdateConfig(privateEncoderConfig(c, a.deployment.settings.Capacity))
		a.deployment.encoder.SetPauseRetention(c.Server.PausedStreamRetention())
	}
	if a.deployment != nil && a.deployment.sharedEncoder != nil {
		a.deployment.sharedEncoder.UpdateConfig(c)
		a.wakePrivateReconcile()
	}
	a.trakt.UpdateConfig(c.Trakt)
	a.subtitles.UpdateConfig(c.OpenSubtitles)
	a.subtitles.UpdateSubDL(c.SubDL)
	a.subtitles.UpdateSubSource(c.SubSource)
	a.subtitles.UpdateNapisy24(c.Napisy24)
	a.subtitles.UpdateNapiProjekt(c.NapiProjekt)
	a.subtitles.UpdateProviders(c.Subtitles.Providers)
	// Re-publish section titles when Movies / TV Shows library names change.
	a.publishLibrarySections()
	if a.availability != nil {
		a.availability.WakeSeasonRevisits()
	}
	a.registrar.Trigger()
	a.publishDashboard()
}

// protectedReleases is every release that must survive cache eviction:
// live sessions (playback pins those itself) plus pinned in-progress titles.
func (a *App) protectedReleases() map[string]bool {
	out := map[string]bool{}
	for _, s := range a.playback.Sessions() {
		if s.Resolution != nil {
			out[s.Resolution.Release.ID] = true
		}
	}
	return out
}

// Handler is the combined Plex + owner UI handler (tests).
func (a *App) Handler() http.Handler { return a.handler }

// warmPlaybackPolicy initializes optional confirmation state after listening.
func (a *App) warmPlaybackPolicy(ctx context.Context) {
	if a.safety != nil && a.users != nil {
		owner, err := a.users.Owner(ctx)
		if err == nil && owner != nil {
			if _, err := a.safety.ConfirmPlayback(ctx, owner, false, time.Now()); err != nil && !errors.Is(err, core.ErrPolicyUnconfirmed) && !errors.Is(err, core.ErrUnauthorized) {
				a.log.Debug("playback confirm warm-up", "err", err)
			}
		}
	}

}

// Config is the settings store.
func (a *App) Config() *config.Store { return a.cfg }

// Run serves until ctx is cancelled.
func (a *App) Run(ctx context.Context) error {
	ctx, done, admitted := a.workers.Enter(ctx)
	if !admitted {
		return context.Canceled
	}
	defer done()
	if a.db != nil && a.resolver != nil && (a.cache != nil || a.playback != nil) {
		workerCtx, stopWorker := context.WithCancel(ctx)
		workerDone := make(chan struct{})
		go func() {
			defer close(workerDone)
			a.runBadReleaseCleanups(perftrace.WithOrigin(workerCtx, "bad release cleanups"))
		}()
		defer func() {
			a.stopStep("bad release cleanups", startup.StopWork{Kind: "jobs"}, func() {
				stopWorker()
				<-workerDone
			})
		}()
	}
	ctx = store.WithWorkProgress(ctx, a.upgradeProgress)
	if a.deployment != nil && !a.cfg.Get().Server.NodeRoles.FullServer() {
		if roles := a.cfg.Get().Server.NodeRoles; roles.Has(config.RoleServer) || roles.Has(config.RoleDelivery) {
			return a.runPublicRole(ctx)
		}
		if a.deployment.autoManaged {
			return a.runAutoSpecialist(ctx)
		}
		return a.runSpecialist(ctx)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	a.bindRestart(ctx, cancel)
	servePprof(ctx, a.log.With("component", "pprof"))
	cfg := a.cfg.Read()

	// Leave the cluster last, after background work has stopped.
	clusterStarted := a.startupStep("cluster and private listener")
	defer a.stopCluster()
	if err := a.startCluster(ctx); err != nil {
		if errors.Is(err, context.Canceled) {
			return a.runResult()
		}
		return err
	}
	a.debrid.StartDeferredClaimCleanup()
	stopPlacement := a.startLiveTVPlacement(ctx)
	defer a.stopStep("live TV placement", startup.StopWork{Kind: "live_tv"}, stopPlacement)
	a.claimFromEnvironment(ctx)
	stopPrivate, err := a.startPrivateRuntime(ctx)
	if err != nil {
		return err
	}
	defer a.stopStep("private services", startup.StopWork{Kind: "services"}, stopPrivate)
	clusterStarted()
	// Seal credentials before consumers begin serving requests.
	credentialsDone := a.startupStep("stored credentials")
	endHold, holdErr := store.MaintenanceHold(ctx, a.db)
	if holdErr != nil {
		a.log.Warn("startup maintenance hold", "err", holdErr)
		endHold = func() {}
	}
	if err := a.withStartupMigrationLock(ctx, func() error {
		return a.migrateCredentials(ctx)
	}); err != nil {
		endHold()
		return fmt.Errorf("convert stored credentials: %w", err)
	}
	endHold()
	credentialsDone()
	var background backgroundGroup
	defer a.stopStep("background jobs", startup.StopWork{Kind: "jobs"}, background.Wait)
	defer cancel()

	listenersOpened := a.startupStep("bind public and client listeners")
	front := a.opts.front
	if front == nil {
		ln, err := a.listen(cfg)
		if err != nil {
			return err
		}
		front = newFrontDoorWithProxyAuth(a.tracker, a.log.With("component", "frontdoor"), a.proxyAuth)
		front.lanRefusals = &a.lanRefusals
		front.serve(ln)
		defer front.close()
	}
	a.front.Store(front)
	addr := front.ln.Addr()
	a.frontends.start(ctx, addr)
	defer a.stopStep("frontend discovery", startup.StopWork{Kind: "clients"}, a.frontends.stop)
	cfg = a.cfg.Read() // the port may have moved off a busy default
	if a.certs != nil {
		front.setTLS(a.certs.TLSConfig)
	} else {
		front.setTLS(nil)
	}
	front.setProxies(a.cfg.TrustedProxyCIDRs)
	front.setRemote(a.cfg.AllowRemoteConsole)
	var consoleLiveMu sync.Mutex
	var consoleLiveStopped bool
	var published service.LocalEndpoints
	defer a.stopStep("console listener settings", startup.StopWork{Kind: "clients"}, func() {
		consoleLiveMu.Lock()
		consoleLiveStopped = true
		consoleLiveMu.Unlock()
	})
	refreshConsole := func() {
		consoleLiveMu.Lock()
		defer consoleLiveMu.Unlock()
		if consoleLiveStopped {
			return
		}
		// Config callbacks can overlap. Reconcile the latest config and
		// publish its listeners as one snapshot for the desktop user.
		front.reconcileConsole(a.cfg.Read().Server)
		a.frontends.setConsoleAddr(front.consoleAddr(), front.consoleOnMain.Load())
		endpoints := service.LocalEndpoints{
			MainURL: listenerBaseURL(addr), ConsoleURL: listenerBaseURL(front.activeConsoleAddr()),
		}
		if endpoints == published {
			return
		}
		if err := service.PublishLocalEndpoints(a.opts.DataDir, endpoints); err != nil {
			a.log.Warn("publish local tray endpoints", "err", err)
			return
		}
		published = endpoints
	}
	a.cfg.Subscribe(func(config.Config) { refreshConsole() })
	refreshConsole()
	listenersOpened()
	recoveryConfirmed := a.startupStep("confirm recovery and database move")
	// A restore applied at this start counts from here: the server is
	// about to serve on it. If it cannot be recorded, nothing is served
	// and Serve puts the original data back.
	if err := a.confirmRestore(); err != nil {
		return err
	}
	if a.clustered() {
		if err := backup.ReleaseFreshFence(ctx, a.db, a.cluster.Self().ID); err != nil {
			a.log.Warn("Could not reopen cluster membership after recovery", "error", err)
		}
	}
	if a.opts.clusterSetup != nil {
		if err := a.opts.clusterSetup.move.confirm(ctx, a); err != nil {
			return err
		}
	}
	recoveryConfirmed()
	front.dbOutage.Store(a.dbOutage)
	front.open(a.handler, a.consoleHandler)
	a.markPublicReady()
	if a.opts.clusterSetup != nil {
		a.opts.clusterSetup.move.serving(a)
	}
	background.run(ctx, "update checks", func(ctx context.Context) { a.runUpdates(ctx) })
	stopUpgrade := a.startUpgradeWorkers(ctx, &background)
	defer stopUpgrade()
	a.catalog.WarmSearch(ctx)
	defer a.serving.Store(false)
	uiURL := fmt.Sprintf("http://localhost:%d/ether/", front.activeConsolePort())
	a.log.Info("Ether listening", "addr", addr.String(), "ui", uiURL,
		"version", a.opts.Version, "spike", a.spikeLibrary != nil)
	if !a.opts.fixtureFakeClock {
		background.run(ctx, "title index", a.warmTitleIndex)
		background.run(ctx, "lane", func(ctx context.Context) { lane.Run(ctx, a.log.With("component", "lane")) })
		background.run(ctx, "debrid claim shadow", func(ctx context.Context) { debrid.RunClaimShadow(ctx, a.log.With("component", "debrid")) })
	}
	background.run(ctx, "search file", a.catalog.RunSearchFile)
	background.run(ctx, "keep", a.keepRunner.Run)
	if run := a.keptRecord(); run != nil {
		background.run(ctx, "kept ready record", func(ctx context.Context) { run(ctx) })
	}
	if run := a.keptNZBNotes(); run != nil {
		background.run(ctx, "kept NZB notes", func(ctx context.Context) { run(ctx) })
	}
	if run := a.keptNotes(); run != nil {
		background.run(ctx, "kept play notes", func(ctx context.Context) { run(ctx) })
	}
	if run := a.keptEvents(); run != nil {
		background.run(ctx, "kept console events", func(ctx context.Context) { run(ctx) })
	}
	background.run(ctx, "recommendations ahead", a.loadHomesAhead)
	background.run(ctx, "live rows ahead", a.prepareLiveHomes)
	if a.keepReaders != nil {
		background.run(ctx, "keep catalogue readers", a.keepReaders)
	}
	background.run(ctx, "warm playback policy", func(ctx context.Context) { a.warmPlaybackPolicy(ctx) })
	background.run(ctx, "catalog sort title repair", a.whenSettled(a.catalog.RunSortTitleRepair))
	background.run(ctx, "repair source aliases", a.whenSettled(a.repairSourceAliases))
	background.run(ctx, "restoring watch state", func(ctx context.Context) {
		a.cluster.RunAsLeader(ctx, "restoring watch state", a.restoreFreshWatchState)
	})
	background.run(ctx, "playback finish startup", func(ctx context.Context) { a.playback.FinishStartup(ctx) })
	background.run(ctx, "import legacy media files", a.afterSnapshot(a.importLegacyMediaFiles))
	background.run(ctx, "local files", func(ctx context.Context) { a.startLocalFiles(ctx) })

	background.run(ctx, "node control", func(ctx context.Context) { a.runNodeControl(ctx) })
	background.run(ctx, "refresh home networks", func(ctx context.Context) { a.refreshHomeNetworks(ctx) })
	background.run(ctx, "ensure vela installed", func(ctx context.Context) { a.ensureVelaInstalled(ctx) })
	background.run(ctx, "watch console sessions", func(ctx context.Context) { a.watchConsoleSessions(ctx) })
	if a.uploadBudget != nil {
		background.run(ctx, "upload budget", func(ctx context.Context) { a.uploadBudget.Run(ctx) })
	}

	// Singleton work runs only on the cluster leader (always, standalone).
	// trakt.Start stays on every node: it delivers this node's own
	// scrobbles, and its import queue is claimed per row.
	// Tracked like every other background loop, so Run returns (and the
	// caller closes the database) only after they have stopped.
	// Every node that serves search keeps its own long-tail index.
	background.run(ctx, "search tail index", func(ctx context.Context) { a.catalog.RunTail(ctx) })
	background.run(ctx, "catalog postgres search indexes", func(ctx context.Context) { a.catalog.RunPostgresSearchIndexes(ctx) })
	background.run(ctx, "deferred postgres indexes", func(ctx context.Context) { a.runDeferredPostgresIndexes(ctx) })
	background.run(ctx, "vault postgres search indexes", func(ctx context.Context) { vault.RunPostgresSearchIndexes(ctx, a.db, a.log) })
	if parityRunCatalogueWorkers() {
		background.run(ctx, "catalogue sync", func(ctx context.Context) {
			a.cluster.RunAsLeader(ctx, "catalogue sync", a.afterSnapshot(a.catalog.RunFeatureWorkers))
		})
		background.run(ctx, "titles in viewers' languages", func(ctx context.Context) { a.catalog.RunTitleTexts(ctx) })
	}
	if a.availability != nil {
		// Every node asks its accounts, and may not for a private torrent.
		background.run(ctx, "stored private torrents", a.availability.RunStoredPrivate)
		background.run(ctx, "release availability", func(ctx context.Context) {
			a.cluster.RunAsLeader(ctx, "release availability", a.afterSnapshot(a.availability.Run))
		})
	}
	background.run(ctx, "trakt", func(ctx context.Context) { a.trakt.Start(ctx) })
	if a.plexWatch != nil {
		background.run(ctx, "plex watch sessions", func(ctx context.Context) { a.plexWatch.Run(ctx) })
		background.run(ctx, "plex watch imports", func(ctx context.Context) { a.cluster.RunAsLeader(ctx, "plex watch imports", a.plexWatch.RunImports) })
	}
	if a.mediaServers != nil {
		var refreshPlex func(context.Context)
		if a.plexServers != nil {
			refreshPlex = a.plexServers.RefreshHeldReachability
		}
		background.run(ctx, "media servers poll", func(ctx context.Context) { a.mediaServers.Poll(ctx, refreshPlex) })
		background.run(ctx, "media server sync", func(ctx context.Context) {
			a.cluster.RunAsLeader(ctx, "media server sync", a.afterSnapshot(func(ctx context.Context) { a.mediaServers.Run(ctx, a.settled) }))
		})
		background.run(ctx, "media server index", func(ctx context.Context) {
			a.cluster.RunAsLeader(ctx, "media server index", func(ctx context.Context) { a.mediaServers.RunIndex(ctx, a.plexStepAsideHeld) })
		})
	}
	if a.plexServers != nil {
		background.run(ctx, "plex media server sync", func(ctx context.Context) {
			a.cluster.RunAsLeader(ctx, "plex media server sync", a.afterSnapshot(func(ctx context.Context) { a.plexServers.Run(ctx, a.settled) }))
		})
	}
	background.run(ctx, "simkl delivery", func(ctx context.Context) {
		a.cluster.RunAsLeader(ctx, "simkl delivery", func(ctx context.Context) {
			simkl.RunDelivery(ctx, a.simklService, a.simklEnabled, a.log.With("component", "simkl"))
		})
	})
	background.run(ctx, "simkl imports", func(ctx context.Context) {
		a.cluster.RunAsLeader(ctx, "simkl imports", func(ctx context.Context) {
			simkl.RunImports(ctx, a.simklService, a.simklEnabled, a.log.With("component", "simkl"))
		})
	})
	background.run(ctx, "mdblist delivery", func(ctx context.Context) {
		a.cluster.RunAsLeader(ctx, "mdblist delivery", func(ctx context.Context) {
			mdblist.RunDelivery(ctx, a.mdblistService, func() bool { return a.cfg.Get().MDBList.Enabled }, a.log.With("component", "mdblist"))
		})
	})
	background.run(ctx, "load sampler", func(ctx context.Context) { a.load.Run(ctx) })
	background.run(ctx, "cache accounting", func(ctx context.Context) { a.cache.RunAccounting(ctx) })
	if a.cachefill != nil && a.cfg.OperatorPolicy().Allows(operatorpolicy.PersistentCache) {
		background.run(ctx, "cachefill", a.whenSettled(a.cachefill.Run))
	}

	background.run(ctx, "housekeeping", func(ctx context.Context) { a.housekeeping(ctx) })
	background.run(ctx, "wal checkpoints", func(ctx context.Context) { a.checkpointWAL(ctx) })
	background.run(ctx, "search tables", func(ctx context.Context) { store.KeepSearchMerged(ctx, a.db, a.settled) })
	background.run(ctx, "size of an old database file", a.watchShrink)
	if a.catalog != nil {
		background.run(ctx, "catalog planner stats", a.whenSettled(a.catalog.RunPlannerStats))
	}
	background.run(ctx, "first catalogue sync", func(ctx context.Context) { a.cluster.RunAsLeader(ctx, "first catalogue sync", a.runFirstSync) })
	background.run(ctx, "scheduled maintenance", func(ctx context.Context) { a.cluster.RunAsLeader(ctx, "scheduled maintenance", a.runMaintenance) })
	background.run(ctx, "poll limiter maintenance", func(ctx context.Context) {
		a.cluster.RunAsLeader(ctx, "poll limiter maintenance", a.maintainPollBuckets)
	})
	background.run(ctx, "stats sampler", func(ctx context.Context) { a.stats.Run(ctx) })
	if a.hostResources != nil {
		background.run(ctx, "host resources", func(ctx context.Context) { a.hostResources.Run(ctx) })
	}
	background.run(ctx, "notification delivery", func(ctx context.Context) { a.cluster.RunAsLeader(ctx, "notification delivery", a.notifications.Run) })
	background.run(ctx, "favorite episode alerts", func(ctx context.Context) {
		a.cluster.RunAsLeader(ctx, "favorite episode alerts", a.whenSettled(a.runFavoriteEpisodeAlerts))
	})
	background.run(ctx, "viewer push delivery", func(ctx context.Context) { a.cluster.RunAsLeader(ctx, "viewer push delivery", a.runViewerPush) })
	background.run(ctx, "quality profile sync", func(ctx context.Context) { a.cluster.RunAsLeader(ctx, "quality profile sync", a.runQualitySync) })
	// Any settings change, here or on another node, may switch the preferred
	// pin upkeep on or end a pass's hold.
	a.cfg.Subscribe(func(config.Config) { a.pinUpkeepWake.poke() })
	background.run(ctx, "preferred pin upkeep", func(ctx context.Context) { a.cluster.RunAsLeader(ctx, "preferred pin upkeep", a.runPinUpkeep) })
	if a.clustered() {
		background.run(ctx, "sample health", func(ctx context.Context) { a.sampleHealth(ctx) })
	}
	if parityRunCatalogueWorkers() {
		if m, ok := a.mediuxArtwork().(*ownerMediUX); ok {
			background.run(ctx, "MediUX library artwork", a.whenSettled(func(ctx context.Context) {
				a.cluster.RunAsLeader(ctx, "MediUX library artwork", m.runMediUXLibraries)
			}))
		}
		background.run(ctx, "watchlist sync", func(ctx context.Context) { a.cluster.RunAsLeader(ctx, "watchlist sync", a.watchlist.Run) })
		background.run(ctx, "watchlist added checks", func(ctx context.Context) { a.watchlist.RunAddedChecks(ctx) })
		background.run(ctx, "release calendar", func(ctx context.Context) { a.cluster.RunAsLeader(ctx, "release calendar", a.calendar.Run) })
	}
	background.run(ctx, "ratings queue", func(ctx context.Context) { a.ratings.RunQueue(ctx) })
	if a.prerolls != nil {
		background.run(ctx, "prerolls", func(ctx context.Context) { a.prerolls.Run(ctx) })
	}
	background.run(ctx, "discovery features", func(ctx context.Context) { a.discoveryFeatures.Run(ctx) })
	background.run(ctx, "cluster sync", func(ctx context.Context) { a.runClusterSync(ctx) })
	background.run(ctx, "budget windows", func(ctx context.Context) { a.runBudgets(ctx) })
	arrRoots := &arrReportedRoots{
		wake:      make(chan struct{}, 1),
		requested: make(map[string]bool),
	}
	a.arrReportedRoots.Store(arrRoots)
	a.cfg.Subscribe(func(config.Config) { arrRoots.signal() })
	background.run(ctx, "arr reported roots", func(ctx context.Context) { a.runArrReportedRoots(ctx, arrRoots) })
	background.run(ctx, "library catalogue sync", func(ctx context.Context) { a.cluster.RunAsLeader(ctx, "Library catalogue sync", a.runCatalogueSync) })
	background.run(ctx, "prowlarr indexer sync", func(ctx context.Context) { a.cluster.RunAsLeader(ctx, "prowlarr indexer sync", a.runProwlarrSync) })
	background.run(ctx, "egress", func(ctx context.Context) { a.runEgress(ctx) })
	background.run(ctx, "system events", func(ctx context.Context) { a.runSystemEvents(ctx) })
	background.run(ctx, "flows", func(ctx context.Context) { a.runFlows(ctx) })
	background.run(ctx, "live events", func(ctx context.Context) { a.runLiveEvents(ctx) })
	// Every node enforces viewers' time limits on its own streams.
	background.run(ctx, "viewer limits", func(ctx context.Context) { a.runViewerLimits(ctx) })

	if next := startupNextStep(cfg, uiURL); next != "" {
		a.log.Info(next)
	}
	if a.registrar != nil {
		a.registrar.ListenerReady()
		background.start(func() { a.refreshPlexOwner(ctx) })
	}
	// Start plex.tv publication and connectivity checks only after the
	// front-end sections are registered and the listener gate is open, so
	// the first servers.xml carries the library list and plex.tv's inbound
	// connectivity probe never races a closed listener.
	if parityRunRegistrar() {
		if a.clustered() {
			background.run(ctx, "plex.tv registrar", func(ctx context.Context) { a.runRegistrarAsLeader(ctx) })
			background.run(ctx, "registrar port mapping", func(ctx context.Context) { a.registrar.RunPortMapping(ctx) })
			background.run(ctx, "registrar cert trust", func(ctx context.Context) { a.registrar.RunCertTrust(ctx) })
			background.run(ctx, "node reachability", func(ctx context.Context) { a.runNodeReachability(ctx) })
		} else if err := a.registrar.Start(ctx); err != nil {
			a.log.Warn("plex.tv registrar", "err", err)
		}
	}
	a.emitServerStarted()
	a.notifyLifecycle("server.started", "Ether is online", cfg.Server.FriendlyName+" is ready for connections.")
	// Hang watchdog: restart via the supervisor if we stop answering.
	watchdogErr := make(chan error, 1)
	background.run(ctx, "watchdog", func(ctx context.Context) {
		watchdog := newWatchdog(probeURL(addr), a.log.With("component", "watchdog"))
		if a.opts.fixtureDial != nil {
			watchdog.probe = httpProbeDial(probeURL(addr), watchdogProbeTimeout, a.opts.fixtureDial)
		}
		probe := watchdog.probe
		watchdog.probe = func(ctx context.Context) error {
			if err := probe(ctx); err != nil {
				return err
			}
			err := a.notifications.Heartbeat(ctx)
			if err != nil && ctx.Err() == nil {
				a.log.Warn("external uptime heartbeat failed")
			}
			if ctx.Err() == nil {
				a.observeHeartbeat(ctx, err)
			}
			return nil
		}
		watchdogErr <- watchdog.run(ctx)
	})
	var runErr error
	var setupStop <-chan struct{}
	if a.opts.clusterSetup != nil {
		setupStop = a.opts.clusterSetup.stop
	}
	select {
	case <-setupStop:
		runErr = errClusterSetup
	case <-ctx.Done():
	case err := <-front.errc:
		if !errors.Is(err, http.ErrServerClosed) {
			runErr = err
		}
	case runErr = <-watchdogErr:
	case runErr = <-a.privateErrors():
	case runErr = <-a.clusterFatal: // nil channel (never ready) when standalone
	}
	if runErr == nil {
		a.beginDoorDrain()
	}
	a.startWatchShutdown(!errors.Is(runErr, errClusterSetup))
	a.stopStep("shutdown notifications and companion", startup.StopWork{Kind: "services"}, func() {
		if runErr == nil {
			a.problemsService().StopRequested()
		}
		a.frontends.plex.StopCompanion()
	})
	if a.deployment != nil {
		a.stopStep("private playback and lease drain", startup.StopWork{Kind: "plays"}, a.drainPrivate)
	}
	var stopNotice <-chan struct{}
	a.stopStep("lifecycle events and leadership handoff", startup.StopWork{Kind: "cluster"}, func() {
		if runErr == nil {
			a.emitServerStopping("shutdown")
			done := make(chan struct{})
			stopNotice = done
			go func() {
				defer close(done)
				a.notifyLifecycle("server.stopping", "Ether is stopping", "The server is shutting down or restarting.")
			}()
		} else if !errors.Is(runErr, errClusterSetup) {
			a.emitServerCrashed(runErr.Error(), "runtime")
		}
		a.stepDownForShutdown()
	})
	a.drainHTTP(front, 10*time.Second)
	a.stopStep("Plex registrar", startup.StopWork{Kind: "clients"}, a.registrar.Stop)
	if stopNotice != nil {
		a.stopStep("shutdown notification delivery", startup.StopWork{Kind: "services"}, func() { <-stopNotice })
	}

	if runErr != nil {
		return runErr
	}
	return a.runResult()
}

// runQualitySync checks once a minute whether the owner's interval is due
// and syncs imported profiles. The guide clients are shared with the import
// console; LastRun and LastError are written by the sync's own save.
func (a *App) runQualitySync(ctx context.Context) {
	if a.qualitySync == nil {
		return
	}
	var lastAttempt time.Time
	run := func(now time.Time) {
		sync := a.cfg.Get().Quality.Sync
		due := resolver.SyncDue(sync, now)
		if sync.LastError != "" {
			// Failed runs keep the last success time. Retry on the same
			// cadence whether or not that success is still within the interval.
			due = sync.Enabled && (lastAttempt.IsZero() || now.Sub(lastAttempt) >= 15*time.Minute)
		}
		if !due {
			return
		}
		lastAttempt = now
		report, err := a.qualitySync.Sync(ctx)
		if err != nil {
			if ctx.Err() == nil {
				a.log.Warn("quality profile sync failed", "err", err)
			}
			return
		}
		if len(report.Warnings) > 0 {
			a.log.Warn("quality profile sync skipped some profiles", "warnings", report.Warnings,
				"profilesUpdated", report.ProfilesUpdated)
			return
		}
		a.log.Info("quality profiles synced", "profilesUpdated", report.ProfilesUpdated,
			"formatsAdded", report.FormatsAdded, "formatsUpdated", report.FormatsUpdated,
			"formatsRemoved", report.FormatsRemoved)
	}
	run(time.Now())
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			run(now)
		}
	}
}

func (a *App) housekeeping(ctx context.Context) {
	// Maintenance writes queue behind requests and online upgrade work.
	ctx = store.WithBackgroundDB(ctx)
	pins := time.NewTicker(5 * time.Minute)
	defer pins.Stop()
	receiptTimer := time.NewTicker(5 * time.Second)
	defer receiptTimer.Stop()
	var receiptSweep headerMaintenance
	// The PMS release check is cluster-wide: leader only. Seen-token
	// flushes are this node's own. Cache pins are the playback manager's:
	// its pin loop reconciles at start, when sessions end, and when a
	// periodic pass would change something.
	lastCompat := time.Now()
	if a.cluster.IsLeader() {
		a.refreshCompatibility(ctx)
	}
	for {
		select {
		case <-ctx.Done():
			if a.users != nil {
				flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				if err := a.users.FlushSeen(flushCtx); err != nil {
					a.log.Debug("Plex activity flush deferred to shutdown", "err", err)
				}
				cancel()
			}
			return
		case <-receiptTimer.C:
			if a.support != nil {
				a.support.Expire()
			}
			if a.pluginsRT != nil && a.pluginsRT.librarySchedules != nil {
				a.pluginsRT.librarySchedules.check()
			}
			if !a.startIsSettled() {
				continue
			}
			err := receiptSweep.pass(ctx, a.cluster.IsLeader(), time.Now, func(ctx context.Context, now time.Time, shard int64) error {
				// Its two seconds are too short to queue behind the long
				// statements of the background pool.
				_, err := experience.PruneReceiptShard(ctx, a.db, now, shard)
				return err
			})
			if err != nil && ctx.Err() == nil {
				a.log.Warn("receipt maintenance failed", "err", err)
			}

		case <-pins.C:
			// Each node can reconcile its own backup directory, including
			// followers that never run the scheduled backup job.
			if a.backups != nil && a.clustered() {
				if err := a.backups.ReconcileSnapshots(ctx); err != nil && ctx.Err() == nil {
					a.log.Warn("reconcile backup files", "error", err)
				}
			}
			if a.cluster.IsLeader() {
				pruneCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				_, err := capability.PruneExpired(pruneCtx, a.db, time.Now())
				cancel()
				if err != nil && ctx.Err() == nil {
					a.log.Warn("ticket maintenance failed", "err", err)
				}
			}
			if a.cluster.IsLeader() && time.Since(lastCompat) > 6*time.Hour {
				lastCompat = time.Now()
				a.refreshCompatibility(ctx)
			}
			if a.users != nil {
				_ = a.users.FlushSeen(ctx)
			}
			if a.catalog != nil {
				a.catalog.DropStaleLists()
			}
			if a.tmdb != nil {
				a.tmdb.DropStale()
			}
			if a.overlays != nil {
				a.overlays.DropUnused()
			}
			if a.images != nil {
				a.images.DropUnused()
			}
		}
	}
}

// Close releases every component in reverse order of construction.
func (a *App) Close() {
	a.closeOnce.Do(func() {
		a.startWatchShutdown(a.front.Load() != nil)
		a.backups.BeginShutdown()
		a.stopStep("app background and request workers", startup.StopWork{Kind: "jobs"}, func() {
			backgroundIdle := a.background.Stop()
			workersIdle := a.workers.Stop()
			a.closeLocalRunner()
			if backgroundIdle != nil {
				<-backgroundIdle
			}
			if workersIdle != nil {
				<-workersIdle
			}
		})
		a.stopStep("local media", startup.StopWork{Kind: "plays"}, func() {
			localMediaMu.Lock()
			defer localMediaMu.Unlock()
			if a.localMedia != nil {
				a.localMedia.Close()
			}
		})
		a.stopStep("console updates and client writes", startup.StopWork{Kind: "clients"}, func() {
			if a.streamRT != nil {
				a.streamRT.closeDashboard()
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := a.closeFrontendFamilies(ctx); err != nil {
				a.log.Warn("frontend client family writes still pending at shutdown", "err", err)
			}
		})
		a.stopStep("search prewarm", startup.StopWork{Kind: "jobs"}, func() {
			if a.stopPrewarm != nil {
				a.stopPrewarm()
			}
			if a.prewarmDone != nil {
				<-a.prewarmDone
			}
		})

		a.stopStep("plugin item services", startup.StopWork{Kind: "jobs"}, a.lateClosers.close)

		// The frontend runtime closes its mounts and joins their workers
		// before the earlier database closer runs.
		for i := len(a.closers) - 1; i >= 0; i-- {
			a.stopCloser(a.closers[i])
		}
	})
}

func appendUnique(xs []string, more ...string) []string {
	seen := map[string]bool{}
	for _, x := range xs {
		seen[x] = true
	}
	for _, m := range more {
		if m = strings.TrimSpace(m); m != "" && !seen[m] {
			xs = append(xs, m)
			seen[m] = true
		}
	}
	return xs
}

// startupNextStep returns a single actionable startup message for the next
// missing configuration step, or "" when setup and a playback source are ready.
func startupNextStep(cfg config.Config, uiURL string) string {
	if !cfg.SetupComplete {
		return fmt.Sprintf("Open %s to finish setup", uiURL)
	}
	if !hasPlaybackSource(cfg) {
		return "Add a debrid or Usenet account in Sources"
	}
	return ""
}

func hasPlaybackSource(cfg config.Config) bool {
	for _, p := range cfg.Usenet.Providers {
		if p.Enabled && strings.TrimSpace(p.Host) != "" {
			return true
		}
	}
	for _, p := range cfg.Debrid.Providers {
		if p.Enabled && strings.TrimSpace(p.APIKey) != "" {
			return true
		}
	}
	for _, ix := range cfg.Indexers {
		if ix.Enabled && ix.IsStremio() && strings.TrimSpace(ix.URL) != "" {
			return true
		}
	}
	return false
}

// startTelemetry turns on OpenTelemetry export when the Telemetry settings
// (or ETHER_OTEL, which locks them) enable it. It reads the settings once:
// a change in the console takes effect after a restart. Closers run in
// reverse order of registration (see Close), and this one is registered
// before every component that may emit spans, so it runs after they close.
func (a *App) startTelemetry(ctx context.Context) {
	cfg := a.cfg.Read().Telemetry
	shutdown, err := telemetry.Init(ctx, a.log, a.opts.Version, telemetry.Settings{Enabled: cfg.Enabled, Endpoint: cfg.Endpoint})
	if err != nil {
		a.log.Warn("telemetry disabled: init failed", "error", err)
		return
	}
	if !telemetry.Enabled() {
		return
	}
	// Outermost, so records logged under a span carry trace_id and span_id.
	a.log = slog.New(telemetry.WrapHandler(a.log.Handler()))
	slog.SetDefault(a.log)
	a.closers = append(a.closers, func() {
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := shutdown(sctx); err != nil {
			a.log.Warn("telemetry shutdown", "error", err)
		}
	})
}
