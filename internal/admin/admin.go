// Package admin is Ether's owner-facing HTTP surface: the JSON API under
// /ether/api/ and the embedded React SPA (setup wizard, dashboard,
// settings, logs, resolver traces) served under /ether/.
//
// The package deliberately depends only on internal/config, internal/core
// (for types) and the small interfaces/funcs declared in Deps; internal/app
// wires the real implementations. The SPA is embedded in the same binary,
// so every endpoint it calls is always present: the component deps in Deps
// are required, and a handler only reaches the deps its routes use.
//
// Mounting:
//
//	mux.Handle("/ether/", admin.New(admin.Deps{Config: store, ...}))
//
// The handler accepts both "/ether/..." paths and paths already stripped
// of the prefix (http.StripPrefix style).
//
// Logging: pass a shared ring buffer so the Logs page can tail the server:
//
//	buf := admin.NewLogBuffer(2000)
//	logger := slog.New(admin.TeeHandler(slog.NewTextHandler(os.Stderr, nil), buf))
//	h := admin.New(admin.Deps{Config: store, Logs: buf, Logger: logger, ...})
package admin

import (
	"context"
	"embed"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/admins"
	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/auditlog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/diagnostics"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/llm"
	"github.com/braedonsaunders/ether/internal/mediaservers"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/speedtest"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/veladist"
	"github.com/go-chi/chi/v5/middleware"
)

//go:embed all:dist
var distFS embed.FS

//go:embed placeholder.html
var placeholderHTML []byte

// RedactedSecret is the placeholder shown in place of a stored secret.
// A PUT that sends it back unchanged preserves the stored value.
const RedactedSecret = "••••"

// PlexAuth is the plex.tv sign-in/claim surface the wizard needs.
// Implemented by internal/plextv.
type PlexAuth interface {
	// StartPIN begins the PIN flow: id is the poll handle, code is the
	// 4-character code shown to the owner, authURL is the plex.tv page to open.
	StartPIN(ctx context.Context) (id, code, authURL string, err error)
	// PollPIN reports whether the owner has approved the PIN yet. When done
	// is true the implementation has recorded the owner account for Claim.
	PollPIN(ctx context.Context, id string) (done bool, err error)
	// Claim claims this server to the signed-in account.
	Claim(ctx context.Context) error
	// Status returns a JSON-able snapshot (claimed, owner, connections...).
	Status() any
}

// PlexFriendSyncer is an optional capability on PlexAuth for refreshing shared
// Plex users and their server access tokens on demand.
type PlexFriendSyncer interface {
	SyncFriends(ctx context.Context) error
}

// SignIn is a plex.tv PIN sign-in that, unlike PlexAuth, changes nothing on
// the server: it only yields the signed-in account's token so the admin UI
// can authenticate as that account.
type SignIn interface {
	// StartPIN creates a PIN; forwardURL is where plex.tv sends the browser
	// after approval.
	StartPIN(ctx context.Context, forwardURL string) (id, code, authURL string, err error)
	// PINToken returns the account token once approved, "" while pending.
	PINToken(ctx context.Context, id string) (string, error)
}

// Sessions issues and revokes owner console sessions (satisfied by
// *auth.Service). Sign-in hands the browser a session that only opens this
// API, never the owner's plex.tv account token.
type Sessions interface {
	// IssueOwnerSession exchanges an owner credential for a session. It
	// fails with core.ErrUnauthorized unless credential is the owner's.
	IssueOwnerSession(ctx context.Context, credential string) (token string, expires time.Time, err error)
	// RevokeOwnerSession ends a session; other tokens are ignored.
	RevokeOwnerSession(ctx context.Context, token string) error
}

// UserStore is the user-administration surface (satisfied by core.Auth
// implementations; only the admin methods are required here).
type UserStore interface {
	Users(ctx context.Context) ([]core.User, error)
	// UpdateUser saves the settings including the libraries; an empty list
	// opens every library.
	UpdateUser(ctx context.Context, u core.User) error
	// UpdateUserLimits saves the settings and leaves the libraries as stored.
	UpdateUserLimits(ctx context.Context, u core.User) error
}

// StatusFunc returns a JSON-able status blob for a dashboard card. It may
// return (any, error) shaped values via StatusFuncE; StatusFunc never fails.
type StatusFunc func(ctx context.Context) any

// StatusFuncE is a StatusFunc that can fail.
type StatusFuncE func(ctx context.Context) (any, error)

// ConsoleListenerStatus describes the active state of the optional dedicated
// owner console listener, including bind-failure fallback to the main port.
type ConsoleListenerStatus struct {
	ConfiguredPort int    `json:"configuredPort"`
	ActivePort     int    `json:"activePort"`
	MainPort       int    `json:"mainPort"`
	OnMainPort     bool   `json:"onMainPort"`
	Fallback       bool   `json:"fallback"`
	Error          string `json:"error,omitempty"`
}

// Deps are the dependencies of the admin handler. The component
// dependencies (Plex sign-in, testers, traces, users, personalization,
// collections, catalogue helper, image proxy) are required. Only the
// tuning knobs, Logger/Logs, the dashboard status providers, Extensions,
// ValidateExtra, DiskUsage and UI have defaults or may be left empty.
// IndexerTestReport carries credential-free identity and route diagnostics for
// an indexer or identity test.
type IndexerTestReport struct {
	Profile     string                `json:"profile,omitempty"`
	RuleID      string                `json:"ruleId,omitempty"`
	UserAgent   string                `json:"userAgent,omitempty"`
	RequestType string                `json:"requestType,omitempty"`
	Route       string                `json:"route,omitempty"`
	Note        *core.IndexerTestNote `json:"note,omitempty"`
}

type Deps struct {
	// Kept serves /api/kept; nil answers 503.
	Kept *keep.Service
	// OwnRequests are the titles that a viewer asked for; nil for none.
	OwnRequests   func(ctx context.Context, viewer int64) ([]OwnRequest, error)
	ConsoleStream *StreamHub
	SignInPlugins func(context.Context) ([]SignInChoice, error)
	SQLiteHealth  func() *store.SQLiteHealth
	// ReadyCheck reports whether this node is ready to accept new traffic.
	// Optional; nil reports ready.
	ReadyCheck         func(context.Context) (bool, string)
	ProxyAuth          *ProxyAuth
	SetupCode          *SetupCode
	ViewerCatalogRules ViewerCatalogRules
	Vela               *veladist.Manager
	VelaSkins          VelaSkinAdmin
	UploadVelaWordmark func(context.Context, io.Reader) (VelaWordmark, error)
	UploadVelaIcon     func(context.Context, io.Reader) (VelaAppIcon, error)
	Frontends          FrontendAdmin
	PeerWebPlayers     func(context.Context) map[string]string
	FrontendAPIKeys    FrontendAPIKeys
	FavoritesMirror    FavoritesMirror
	HeartWatchlist     HeartWatchlist
	ViewerReports      ViewerReports
	NotInterested      NotInterestedPortal
	ViewerContacts     ViewerContacts
	MetadataLanguage   MetadataLanguages
	ViewerAlerts       ViewerAlertPreferences
	ActiveViewer       func(context.Context, int64) (*core.User, error)
	AppAddress         func(context.Context, frontend.Protocol, *http.Request, bool) (string, error)
	ConsoleListener    func() ConsoleListenerStatus
	ViewerPortalURL    func(context.Context, *http.Request) (string, error)
	StremioPortalURL   func(context.Context, *http.Request) (string, error)
	// MyKids backs a parent's "My kids" section on /ether/me. Nil hides it.
	ProfileDetails      ProfileDetails
	IsKidProfile        func(int64) bool
	ParentGroupKids     func(context.Context) (map[string][]int64, error)
	ClearProfileHistory func(context.Context, int64) error
	MyKids              MyKids
	AppSettings         frontend.AppSettings
	WatchTogether       WatchTogetherRooms
	CreateDLNAGuest     func(context.Context) (*core.Viewer, error)
	LocalIdentity       *identity.Local
	IdentityGrants      *identity.Grants
	OwnerAPIReady       func(context.Context) error
	IdentityLimiter     *identity.LoginLimiter
	// OwnerCredentialChanged runs after an owner local sign-in, setup and
	// any local password change (the app refreshes the owner's recovery
	// sign-in from it). Nil does nothing.
	OwnerCredentialChanged func(context.Context)
	OwnerResetAvailable    func(*http.Request) bool
	OwnerReset             http.HandlerFunc
	PollLimiter            *identity.LoginLimiter
	QuickConnect           *identity.QuickConnect
	Invites                *identity.Invite
	RefreshViewers         func(context.Context) error
	OwnerConfigured        func(context.Context) bool
	SeedInitialHome        func(context.Context) error
	LocalOwnerConfigured   func(context.Context) bool
	// OwnMedia reports what the server plays without any account: folders of
	// the owner's and Live TV channels.
	OwnMedia func(context.Context) OwnMedia
	// Lifecycle backs pause, resume, sign-out, remove and merge for a
	// viewer (satisfied by *auth.Service). Nil answers those routes 503.
	Lifecycle        ViewerLifecycle
	AuthenticatePlex func(context.Context, string) (*core.User, error)
	LinkPlex         func(context.Context, int64, string) error

	// HasSeasons reports whether any enabled plugin contributes seasonal
	// occasions. Optional; when false or nil, UI surfaces make no season requests.
	HasSeasons func(ctx context.Context) bool
	// Season returns the seasonal occasion a surface shows for a viewer
	// (plugins.ActiveSeason), or nil. Optional.
	Season func(ctx context.Context, viewerID int64, surface string) any
	// SeasonPrefs reads what a viewer switched off for themselves and the
	// occasions they may choose from; SaveSeasonPrefs stores it. Optional.
	SeasonPrefs     func(ctx context.Context, viewerID int64) (SeasonPrefs, any, error)
	SaveSeasonPrefs func(ctx context.Context, viewerID int64, prefs SeasonPrefs) (SeasonPrefs, error)

	// Extensions are owner-authenticated API subtrees keyed by relative path.
	Extensions map[string]http.Handler
	// PublicExtensions are API subtrees that authorise each request
	// themselves (the add-on settings relay takes a short-lived token).
	PublicExtensions map[string]http.Handler
	ValidateExtra    func(config.Config, []string) []FieldError
	// ValidateSaved reports supplemental persisted problems without external I/O.
	ValidateSaved func(config.Config, []string) []FieldError
	// Config is the owner settings store. Required.
	Config *config.Store
	// Logger defaults to slog.Default().
	Logger *slog.Logger
	// EventBus receives structured auth events (sign-in success/failure).
	EventBus *events.Bus
	// AuditLog stores console changes and notable events for the audit log at
	// /ether/api/audit-log. Nil turns the audit log off.
	AuditLog *auditlog.Store
	// Problems serves the /ether/api/problems routes. Nil answers them with
	// an empty list.
	Problems http.Handler
	// Admins holds the console's administrator roles. Nil keeps the console owner-only.
	Admins *admins.Store
	// Logs is the in-memory log ring served at /ether/api/logs. A fresh
	// 2000-entry buffer is created when nil (retrieve it via
	// Handler.Logs()); pass a shared one to tail server logs.
	Logs *LogBuffer
	// LogDir holds the on-disk logs offered by GET /api/logs/download;
	// empty offers the in-memory buffer instead.
	LogDir string
	// Support is the in-memory problem-capture recorder. Nil answers the
	// support routes with the same not-found result as an unknown path.
	Support *diagnostics.Recorder
	// RecordedProblem saves a finished recording as a problem and returns
	// its id. Nil skips it.
	RecordedProblem func(ctx context.Context, capture diagnostics.CaptureView) (string, error)
	// Version is reported by /ether/api/bootstrap ("dev" when empty).
	Version string
	// UI overrides the embedded console bundle (tests). Nil serves the
	// embedded internal/admin/dist directory.
	UI fs.FS

	// PlexAuth drives wizard step 1 (plex.tv PIN sign-in and claim).
	PlexAuth PlexAuth

	PlexWebhookStatus func() string

	// SignIn powers "Sign in with Plex" on the admin login screen.
	SignIn SignIn
	// PlexOwnerConfigured reports whether the active owner has a Plex identity
	// even when Ether is no longer claimed.
	PlexOwnerConfigured func() bool

	// IsOwnerToken reports whether a bearer token (an owner credential or
	// a console session) belongs to the owner.
	IsOwnerToken func(ctx context.Context, token string) bool
	// ResolveOwnerToken is the identity-aware form used by the console.
	ResolveOwnerToken func(ctx context.Context, token string) (*core.User, error)
	// ResolveHistoryOwnerToken admits existing credentials without database writes.
	ResolveHistoryOwnerToken func(ctx context.Context, token string) (*core.User, error)

	// Sessions backs console sign-in and sign-out.
	Sessions Sessions

	// Provider/integration testers used by the wizard and settings pages.
	TestProviderSpeed   func(context.Context, string, string) speedtest.Result
	TestUsenet          func(ctx context.Context, p config.UsenetProvider) error
	TestIndexer         func(ctx context.Context, ix config.Indexer) error
	TestIndexerDetailed func(ctx context.Context, ix config.Indexer) (IndexerTestReport, error)
	// TestIndexerIdentity runs a single caps request through the resolved
	// identity for ix under policy.
	TestIndexerIdentity         func(ctx context.Context, ix config.Indexer, policy config.ClientIdentity) (config.Identity, error)
	TestIndexerIdentityDetailed func(ctx context.Context, ix config.Indexer, policy config.ClientIdentity) (IndexerTestReport, error)
	// IndexerPreview renders the masked sample requests for a rule or indexer draft.
	IndexerPreview    func(req IndexerPreviewRequest) (any, error)
	TestDebrid        func(ctx context.Context, p config.DebridProvider) error
	TestTMDB          func(ctx context.Context, key string) error
	TestOpenSubtitles func(ctx context.Context, cfg config.OpenSubtitles) error
	TestSubDL         func(ctx context.Context, cfg config.SubDL) error
	TestSubSource     func(ctx context.Context, cfg config.SubSource) error
	TestNapisy24      func(ctx context.Context) error
	TestNapiProjekt   func(ctx context.Context) error
	LLMHealth         *llm.HealthTracker
	TestLLM           func(ctx context.Context, cfg config.LLM) error
	// LLMModels lists the models the provider in cfg offers.
	LLMModels func(ctx context.Context, cfg config.LLM) ([]LLMModel, error)
	TestTrakt func(ctx context.Context, cfg config.Trakt) error
	// TestIntroDB probes TheIntroDB with the posted key, or the stored key
	// when the post is empty or still redacted.
	TestIntroDB func(ctx context.Context, apiKey string) error
	// TestSkipDB probes SkipDB with the posted key, or the stored key when
	// the post is empty or still redacted. Reading is open, so an empty key
	// probes the public API.
	TestSkipDB func(ctx context.Context, apiKey string) error

	// Dashboard status providers. Each non-nil provider appears on the
	// dashboard and at /ether/api/status/{name}.
	SessionsStatus  StatusFunc // "sessions" — now playing
	CacheStatus     StatusFunc // "cache" — usage; {used,budget} renders as a bar
	ProvidersStatus StatusFunc // "providers" — Usenet provider health
	IndexersStatus  StatusFunc // "indexers" — budgets remaining
	CatalogStatus   StatusFunc // "catalog" — catalogue sync/stats
	// PauseTierMigration pauses (true) or resumes the one-off library-tier
	// migration shown in the catalogue status.
	PauseTierMigration  func(ctx context.Context, paused bool) error
	StartCatalogSync    func(ctx context.Context) error
	ResumeCatalogRetier func()
	CatalogBarsChanged  func(prev, next config.Catalog)
	CheckPlexRemote     func(context.Context) (any, error)
	RemoteStatus        StatusFunc // "remote" — remote access
	HWAccelStatus       StatusFunc // "hwaccel" — transcoding hardware
	RetestHardware      func()

	// CacheRestartRequired reports whether the saved folder/storage differs
	// from the running cache, including changes made during initial setup.
	CacheRestartRequired func() bool
	// SystemLoad is this machine's recent CPU, memory, network and GPU
	// load, served on its own route because only the Overview polls it.
	SystemLoad StatusFunc
	// ExtraStatus adds/overrides named status providers generically. The
	// "widget" entry, when provided, backs GET /ether/api/status.
	ExtraStatus map[string]StatusFunc

	// DatabaseCheck starts an owner-requested integrity check in the
	// background, or joins the one that runs, and returns the database status
	// at once. Optional for offline consoles.
	DatabaseCheck StatusFuncE
	// DatabaseCompactStatus reports what compacting the database would take
	// and any compaction running; DatabaseCompact starts one. Both optional.
	DatabaseCompactStatus StatusFuncE
	MaintenanceStatus     StatusFuncE
	RunMaintenance        func(context.Context, string, bool) (any, error)
	DatabaseCompact       StatusFuncE

	// ResolverTraces backs GET /ether/api/traces.
	ResolverTraces StatusFuncE

	// Users backs the user-administration and viewer endpoints.
	Users UserStore

	// ViewerDirectory lists stored identities for owner administration, including
	// imported or inactive viewers. It must never be used for authentication.
	// Nil preserves the active-user fallback for smaller integrations.
	ViewerDirectory func(context.Context) ([]ViewerRecord, error)
	// ViewerRecordByID reads one stored identity under the same owner scope.
	ViewerRecordByID func(int64) (ViewerRecord, error)

	// TestTimeout bounds each wizard test call (default 20s).
	TestTimeout time.Duration
	// StatusTimeout bounds each status provider call (default 5s).
	StatusTimeout time.Duration

	// DiskUsage overrides free-space reporting (tests). Nil → OS statfs.
	DiskUsage func(path string) (total, free int64, err error)

	// ---- Personalization engine (viewers, Recommendations, insights) ----

	// Personalization backs /api/viewers/*, /api/pages/*,
	// /api/row-sources/* and /api/insights/* (internal/personalize.Engine).
	// Viewers are listed from Users.
	Personalization Personalization
	// ActivityStats backs GET /api/insights/activity from observed playback
	// telemetry (stats_plays) so Overview matches Activity › Viewing. Nil
	// falls back to Personalization.Activity.
	ActivityStats ActivityStats

	// Collections backs /api/collections* (Collection Studio).
	Collections           CollectionStudio
	CollectionViewerCount func(context.Context, *core.User, core.LibraryID, core.CollectionSpec) (int, error)
	// AddonCatalogImports backs /api/collections/addon-imports*.
	AddonCatalogImports AddonCatalogImporter
	// CatalogHelper backs /api/catalog/*.
	CatalogHelper CatalogHelper
	// CatalogTags backs the owner tag routes under /api/catalog (the
	// catalog, not the collections service behind CatalogHelper). Nil falls
	// back to CatalogHelper.
	CatalogTags     any
	TitleManagement CatalogTitleManagement
	MetadataSources *core.MetadataSources
	// PluginTitleDetail resolves plugin-library rating keys for
	// GET /api/catalog/title/{key}. Optional; nil answers plugin keys 404.
	PluginTitleDetail func(context.Context, core.RatingKey) (*core.Title, error)
	PluginArtwork     func(context.Context, string, string) ([]byte, string, error)
	// TitleSchedules backs the catalogue drawer's episode and release tabs;
	// nil disables them.
	TitleSchedules TitleSchedules
	// OwnEpisodeFile reports that one of the owner's files plays this episode.
	OwnEpisodeFile      func(ctx context.Context, show core.RatingKey, season, episode int) bool
	CatalogVisibility   func(context.Context, []core.LibraryExclusion, string, core.LibraryID) (any, error)
	LibraryBrowseFilter func(context.Context, core.LibraryID, core.Filter) (core.Filter, error)
	// WaitingReleaseKeys are in-window movies still hidden from viewers.
	// Nil leaves the waiting catalog filter empty.
	WaitingReleaseKeys func(context.Context) []core.RatingKey
	// Images backs the TMDB image proxy at /api/image.
	Images        ImageProxy
	CatalogPoster func(context.Context, core.RatingKey, int) ([]byte, string, error)
	MediUX        MediUXService
	// OwnerArtwork manages uploads independently of the catalog.
	OwnerArtwork interface {
		OwnerStatus() (int, time.Time, bool, error)
		ClearOwner() (bool, error)
	}
	// TitlePosters draws a poster for a title with no artwork.
	TitlePosters interface {
		Title(context.Context, artwork.TitlePoster) ([]byte, string, error)
	}

	// PlexWatch is the per-viewer Plex account watch-state integration.
	// Nil hides the routes.
	PlexWatch PlexWatch

	// Trakt is the per-viewer Trakt OAuth device-code integration.
	// Nil answers 503.
	Trakt Trakt
	// TraktWatchlistFull reports whether a viewer's Trakt watchlist is marked
	// full. It is read only for the signed-in viewer on /api/me/trakt.
	// Optional.
	TraktWatchlistFull func(context.Context, int64) (bool, error)

	// Prerolls backs /api/admin/prerolls*. Nil hides the routes.
	Prerolls Prerolls

	// PlexServers is watch sync with owner-run Plex Media Servers. Nil
	// hides the routes.
	PlexServers  PlexServers
	MediaServers *mediaservers.Service

	// SharePlexViewer grants library access on plex.tv to the given username,
	// email or user ID for this server. Nil ignores cloud library sharing.
	SharePlexViewer func(ctx context.Context, usernameOrEmail string, userID int64) error

	// SharePlexViewerNoSync grants library access on plex.tv without triggering
	// an immediate friend sync; used by bulk import to sync once at the end.
	SharePlexViewerNoSync func(ctx context.Context, usernameOrEmail string, userID int64) error

	// SyncPlexFriends refreshes Ether's plex.tv friend list once after batch sharing.
	SyncPlexFriends func(ctx context.Context) error

	// ListPlexUsers returns the owner's plex.tv friends and home users so PMS
	// imports can resolve display names / account IDs to full Plex profiles.
	ListPlexUsers func(ctx context.Context) ([]plextv.SharedUser, error)

	// EnsurePlexFriend upserts a resolved plex.tv friend/home user into auth_users
	// and returns its viewer ID.
	EnsurePlexFriend func(ctx context.Context, user plextv.SharedUser) (int64, error)

	// Flows backs /api/flows/* (owner-authenticated) and /api/flows/hooks/{token}
	// (incoming webhook ingress outside console auth). Nil hides the routes
	// unless mounted explicitly via Extensions / PublicExtensions.
	Flows *FlowsDeps
}

// Handler is the admin HTTP handler. Use NewHandler when you need access
// to the log buffer the handler created.
type Handler struct {
	deps           Deps
	log            *slog.Logger
	logs           *LogBuffer
	mux            *route.Mux
	openAPI        map[string][]byte
	version        string
	ui             fs.FS
	scriptCSP      string
	pins           *pinHandles
	portalPins     *pinHandles
	linkPins       *pinHandles
	authLimit      *authLimiter
	ownerAPILimit  ownerAPILimiter
	loginBodySlots chan struct{}
	proxyHintNames proxyHintCache
	imports        providerImports
	rebuilds       collectionRebuilds
	pagePreviews   pagePreviewCache
	viewerCuration [64]sync.Mutex
}

// NewHandler builds the admin handler. It panics when Deps.Config is nil.
func NewHandler(deps Deps) *Handler {
	if deps.Config == nil {
		panic("admin: Deps.Config is required")
	}
	if deps.Logger == nil {
		deps.Logger = slog.Default()
	}
	if deps.Logs == nil {
		deps.Logs = NewLogBuffer(2000)
	}
	if deps.TestTimeout <= 0 {
		deps.TestTimeout = 20 * time.Second
	}
	if deps.StatusTimeout <= 0 {
		deps.StatusTimeout = 5 * time.Second
	}
	version := deps.Version
	if version == "" {
		version = "dev"
	}
	scriptCSP := consoleScriptPolicy()
	if deps.UI != nil {
		index, _ := fs.ReadFile(deps.UI, "index.html")
		scriptCSP = scriptPolicy(index)
	}
	h := &Handler{deps: deps, log: deps.Logger, logs: deps.Logs, version: version, ui: deps.UI, scriptCSP: scriptCSP, pins: newPINHandles(), portalPins: newPINHandles(), linkPins: newPINHandles(), authLimit: newAuthLimiter(), loginBodySlots: make(chan struct{}, 32)}
	h.mux = h.routes()
	return h
}

// Routes returns the owner API and any enumerable mounted extension routes.
func (h *Handler) Routes() []route.Route {
	return h.registeredRoutes(route.Registered)
}

// RoutesWithImplicitHEAD includes the HEAD methods supplied by ServeMux.
func (h *Handler) RoutesWithImplicitHEAD() []route.Route {
	return h.registeredRoutes(route.RegisteredWithImplicitHEAD)
}

func (h *Handler) registeredRoutes(register func(http.Handler) ([]route.Route, bool)) []route.Route {
	routes, _ := register(h.mux)
	for _, extensions := range []map[string]http.Handler{h.deps.Extensions, h.deps.PublicExtensions} {
		for name, handler := range extensions {
			registered, ok := register(handler)
			if !ok {
				continue
			}
			prefix := "/api/" + name
			for _, r := range registered {
				r.Pattern = prefix + r.Pattern
				routes = append(routes, r)
			}
		}
	}
	return routes
}

// Logs returns the log ring served by this handler.
func (h *Handler) Logs() *LogBuffer { return h.logs }

// ServeHTTP implements http.Handler.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Accept both /ether/... and prefix-stripped paths.
	if p := r.URL.Path; len(p) >= 6 && p[:6] == "/ether" && (len(p) == 6 || p[6] == '/') {
		r2 := r.Clone(r.Context())
		r2.URL.Path = p[6:]
		if r2.URL.Path == "" {
			r2.URL.Path = "/"
		}
		// Keep the escaped form in step, or StripPrefix rejects encoded
		// paths such as /api/plugins/studio%3Aid/views/overview.
		if raw := r.URL.RawPath; strings.HasPrefix(raw, "/ether/") {
			r2.URL.RawPath = raw[6:]
		} else {
			r2.URL.RawPath = ""
		}
		r = r2
	}
	var admitted bool
	r, admitted = h.admitProxyConsole(w, r)
	if !admitted {
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "same-origin")
	if r.URL.Query().Has("setup") {
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cache-Control", "no-store")
	}
	h.frameHeaders(w.Header())
	w.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
	if strings.HasPrefix(r.URL.Path, "/api/") {
		w.Header().Set("Cache-Control", "no-store")
		if identity.IsOwnerAPICredential(tokenFromRequest(r)) {
			r = h.admitOwnerAPI(w, r)
			if r == nil {
				return
			}
		}
	}
	h.mux.ServeHTTP(w, r)
}

// DispatchOwnerAPI replays an in-process console request with the authority
// of the outer, authenticated owner request. Each nested change gets its own
// audit entry. No credentials or network connection are needed.
func (h *Handler) DispatchOwnerAPI(w http.ResponseWriter, r *http.Request) {
	access, ok := RequestAccess(r.Context())
	if !ok || !access.Owner {
		writeError(w, http.StatusForbidden, "forbidden", "Owner access required")
		return
	}
	ctx := context.WithValue(r.Context(), auditlogKey{}, (*auditNote)(nil))
	h.mux.ServeHTTP(w, r.WithContext(ctx))
}

type requestLogKey struct{}

// serveOwnerAPI runs after the normal authorization check. Only registered
// route patterns and response metadata reach the debug record.
func (h *Handler) serveOwnerAPI(w http.ResponseWriter, r *http.Request, next http.HandlerFunc) {
	path := r.URL.Path
	note, _ := r.Context().Value(auditlogKey{}).(*auditNote)
	if h.deps.AuditLog != nil && auditlog.IsConsoleChangeMethod(r.Method) && strings.HasPrefix(path, "/api/") &&
		note == nil {
		note := &auditNote{}
		rWithAudit := r.WithContext(context.WithValue(r.Context(), auditlogKey{}, note))
		recorder := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
		h.serveOwnerAPI(recorder, rWithAudit, next)
		h.recordConsoleChange(rWithAudit, recorder.Status(), note)
		return
	}
	if !debuggate.Enabled(r.Context(), h.log) || !strings.HasPrefix(path, "/api/") ||
		path == "/api/logs" || strings.HasPrefix(path, "/api/logs/") ||
		r.Context().Value(requestLogKey{}) != nil {
		next.ServeHTTP(w, r)
		return
	}
	pattern := r.Pattern
	if _, route, ok := strings.Cut(pattern, " "); ok {
		pattern = route
	}
	if pattern == "" || pattern == "/api/" {
		pattern = "unmatched"
	}
	start := time.Now()
	recorder := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
	next.ServeHTTP(recorder, r.WithContext(context.WithValue(r.Context(), requestLogKey{}, true)))
	status := recorder.Status()
	if status == 0 {
		status = http.StatusOK
	}
	h.log.DebugContext(r.Context(), "admin: request",
		"method", safeHTTPMethod(r.Method), "route", pattern,
		"status", status, "duration", time.Since(start),
	)
}

func safeHTTPMethod(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodOptions, http.MethodPatch:
		return method
	default:
		return "OTHER"
	}
}

func (h *Handler) routes() *route.Mux {
	mux := &route.Mux{}
	var ownerRoutes []route.Route
	mux.HandleFunc("GET /api/web-player", h.webPlayer)
	mux.HandleFunc("POST /api/web-player", h.webPlayer)
	api := func(pattern string, fn http.HandlerFunc) {
		mux.HandleFunc(pattern, h.requireAuth(fn))
		method, path, _ := strings.Cut(pattern, " ")
		ownerRoutes = append(ownerRoutes, route.Route{Method: method, Pattern: path})
	}
	api("GET /api/kept", h.handleKept)
	api("GET /api/kept/{key}", h.handleKept)
	api("PUT /api/kept/{key}", h.handleKept)
	api("DELETE /api/kept/{key}", h.handleKept)
	api("PUT /api/kept/{key}/episodes/{episode}", h.handleKept)
	api("POST /api/kept/{key}/retry", h.handleKept)
	api("POST /api/kept/{key}/search", h.handleKept)
	api("GET /api/kept/{key}/preview", h.handleKept)
	api("GET /api/kept/{key}/candidates", h.handleKept)
	api("POST /api/kept/{key}/candidates", h.handleKept)
	api("GET /api/kept/{key}/season-candidates", h.handleKept)
	api("POST /api/kept/{key}/season-candidates", h.handleKept)
	api("POST /api/kept/{key}/pick", h.handleKept)
	api("DELETE /api/kept/{key}/pick", h.handleKept)
	api("POST /api/kept/confirm-loss", h.handleKept)
	api("GET /api/kept/profiles", h.handleKept)
	api("GET /api/kept-lists", h.handleKept)
	api("PUT /api/kept-lists", h.handleKept)
	api("PUT /api/kept-lists/asks", h.handleKept)
	api("GET /api/kept-lists/{id}/titles", h.handleKept)
	api("DELETE /api/kept-lists/{id}/stopped/{key}", h.handleKept)
	api("POST /api/kept-lists/preview", h.handleKept)
	api("DELETE /api/kept-lists/{id}", h.handleKept)
	api("POST /api/kept-lists/{id}/answer", h.handleKept)
	api("POST /api/kept-lists/{id}/let-go", h.handleKept)
	api("GET /api/kept-requests", h.handleKept)
	api("POST /api/kept-requests/seen", h.handleKept)
	api("POST /api/kept-requests/{id}/answer", h.handleKept)
	api("POST /api/kept-requests/{id}/allow", h.handleKept)
	// Public bootstrap: minimal, non-sensitive; the SPA needs it before auth.
	mux.HandleFunc("GET /api/bootstrap", h.handleBootstrap)
	mux.HandleFunc("GET /api/health", h.handleHealth)
	mux.HandleFunc("GET /api/ready", h.handleReady)
	mux.HandleFunc("POST /api/auth/local", h.handleLocalOwnerLogin)
	if h.deps.OwnerReset != nil {
		mux.HandleFunc("POST /api/auth/owner-reset/{action}", h.handleOwnerReset)
	}
	mux.HandleFunc("POST "+setupCodePath, h.handleSetupCode)
	mux.HandleFunc("POST /api/setup/local", h.handleLocalSetup)
	mux.HandleFunc("POST /api/me/login", h.handleLocalViewerLogin)
	mux.HandleFunc("GET /api/me", h.handleMe)
	mux.HandleFunc("GET /api/me/owner-contact", h.handleOwnerContact)
	mux.HandleFunc("GET /api/me/contact-info", h.handleMeContactInfo)
	mux.HandleFunc("PUT /api/me/contact-info", h.handleMeContactInfo)
	mux.HandleFunc("GET /api/me/metadata-language", h.portalMetadataLanguage)
	mux.HandleFunc("PUT /api/me/metadata-language", h.portalMetadataLanguage)
	mux.HandleFunc("GET /api/me/season", h.handleMeSeason)
	mux.HandleFunc("GET /api/me/season/prefs", h.handleMeSeasonPrefs)
	mux.HandleFunc("GET /api/me/watch-together", h.handleMeWatchTogether)
	mux.HandleFunc("GET /api/me/web-player", h.portalWebPlayer)
	mux.HandleFunc("POST /api/me/web-player", h.portalWebPlayer)
	mux.HandleFunc("PUT /api/me/season/prefs", h.handleMeSeasonPrefs)
	api("GET /api/season", h.handleSeason)
	mux.HandleFunc("GET /api/me/favorite-episode-alert", h.portalFavoriteEpisodeAlert)
	mux.HandleFunc("POST /api/me/favorite-episode-alert", h.portalFavoriteEpisodeAlert)
	mux.HandleFunc("GET /api/me/reports", h.viewerReports)
	mux.HandleFunc("POST /api/me/reports", h.viewerReports)
	mux.HandleFunc("GET /api/me/requests", h.ownRequests)
	mux.HandleFunc("GET /api/me/favorites-mirror", h.portalFavoritesMirror)
	mux.HandleFunc("POST /api/me/favorites-mirror", h.portalFavoritesMirror)
	mux.HandleFunc("GET /api/me/heart-watchlist", h.portalHeartWatchlist)
	mux.HandleFunc("POST /api/me/heart-watchlist", h.portalHeartWatchlist)
	mux.HandleFunc("GET /api/me/apps", h.portalConnectApps)
	mux.HandleFunc("GET /api/me/apps/{surface}/logo", h.portalConnectAppLogo)
	mux.HandleFunc("GET /api/me/kids", h.handleMyKids)
	mux.HandleFunc("PUT /api/me/profile", h.handleOwnProfile)
	api("GET /api/profile-photo/{id}/{tag}", h.handleProfilePhoto)
	api("PUT /api/users/{id}/profile", h.handleOwnerProfile)
	api("DELETE /api/users/{id}/history", h.handleClearProfileHistory)
	api("GET /api/viewers/{id}/app-settings", h.handleViewerAppSettings)
	api("PUT /api/viewers/{id}/app-settings", h.handleViewerAppSettings)
	mux.HandleFunc("GET /api/me/content-guide", h.handleMyContentGuide)
	mux.HandleFunc("PUT /api/me/content-guide", h.handleMyContentGuide)
	mux.HandleFunc("GET /api/me/kids/{id}/policy", h.handleMyKidPolicy)
	mux.HandleFunc("PUT /api/me/kids/{id}/policy", h.handleMyKidPolicy)
	mux.HandleFunc("POST /api/me/kids/{id}/bonus", h.handleMyKidBonus)
	mux.HandleFunc("POST /api/me/kids/{id}/message", h.handleMyKidMessage)
	mux.HandleFunc("POST /api/me/apps/{surface}", h.portalConnectApps)
	mux.HandleFunc("POST /api/me/trakt", h.portalTraktStatus)
	mux.HandleFunc("POST /api/me/trakt/device", h.portalTraktStart)
	mux.HandleFunc("POST /api/me/trakt/poll", h.portalTraktPoll)
	mux.HandleFunc("POST /api/me/trakt/disconnect", h.portalTraktDisconnect)
	mux.HandleFunc("POST /api/me/link/plex", h.limitIdentityAuth(h.handlePlexLinkStart))
	mux.HandleFunc("POST /api/me/link/plex/{handle}", requireCSRF(h.limitIdentityPoll(h.handlePlexLinkPoll)))
	mux.HandleFunc("POST /api/me/invite", h.handleInviteCreate)
	mux.HandleFunc("POST /api/me/invite/redeem", h.handleInviteRedeem)
	mux.HandleFunc("GET /api/me/identities", h.handleMeIdentities)
	mux.HandleFunc("POST /api/me/password", h.handleMePassword)
	mux.HandleFunc("GET /api/me/devices", h.handleMeDevices)
	mux.HandleFunc("POST /api/me/devices/revoke", h.handleMeRevoke)
	mux.HandleFunc("POST /api/me/pin", h.limitIdentityAuth(h.handlePortalPIN))
	mux.HandleFunc("POST /api/me/pin/{handle}", requireCSRF(h.limitIdentityPoll(h.handlePortalPINPoll)))
	mux.HandleFunc("POST /api/me/quickconnect", h.handleApproveQuickConnect)
	// Public sign-in: yields a console session only to the browser that
	// started the PIN, and only if the account owns the server.
	mux.HandleFunc("POST /api/auth/pin", h.limitAuth(h.handleSignInStart))
	mux.HandleFunc("POST /api/auth/pin/{handle}", requireCSRF(h.limitAuth(h.handleSignInPoll)))
	api("GET /api/auth/lockouts", h.handleListLockouts)
	if h.deps.IdentityGrants != nil {
		api("GET /api/owner-api-tokens", h.handleOwnerAPITokens)
		api("POST /api/owner-api-tokens", h.handleOwnerAPITokens)
		api("DELETE /api/owner-api-tokens/{id}", h.handleOwnerAPITokens)
	}
	api("DELETE /api/auth/lockouts", h.handleClearAllLockouts)
	api("DELETE /api/auth/lockouts/{key}", h.handleClearLockout)
	mux.HandleFunc("POST /api/auth/session", h.limitAuth(h.handleSessionCreate))
	mux.HandleFunc("DELETE /api/auth/session", h.limitAuth(h.handleSessionDelete))

	api("POST /api/viewers/{id}/quickconnect", h.handleOwnerQuickConnect)
	api("GET /api/viewers/{id}/not-interested", h.ownerNotInterested)
	api("POST /api/viewers/{id}/not-interested/restore", h.ownerNotInterested)
	api("GET /api/viewers/{id}/favorite-episode-alert", h.ownerFavoriteEpisodeAlert)
	api("GET /api/viewers/{id}/favorites-mirror", h.ownerFavoritesMirror)
	api("POST /api/viewers/{id}/favorites-mirror", h.ownerFavoritesMirror)
	api("GET /api/viewers/{id}/default-vela-skin", h.handleViewerSkin)
	api("PUT /api/viewers/{id}/default-vela-skin", h.handleViewerSkin)
	api("GET /api/viewers/{id}/heart-watchlist", h.ownerHeartWatchlist)
	api("POST /api/viewers/{id}/heart-watchlist", h.ownerHeartWatchlist)
	api("GET /api/viewers/{id}/contact-info", h.handleViewerContactInfo)
	api("PUT /api/viewers/{id}/contact-info", h.handleViewerContactInfo)
	api("GET /api/viewers/{id}/metadata-language", h.ownerMetadataLanguage)
	api("PUT /api/viewers/{id}/metadata-language", h.ownerMetadataLanguage)
	api("GET /api/viewers/{id}/apps", h.ownerConnectApps)
	api("POST /api/viewers/{id}/apps/{surface}", h.ownerConnectApps)
	api("POST /api/frontends/dlna/guest", h.ownerCreateDLNAGuest)
	api("GET /api/frontends", h.frontendList)
	api("GET /api/frontends/qr", h.frontendQR)
	api("GET /api/frontends/{id}/status", h.frontendStatus)
	api("GET /api/frontends/{id}/health", h.frontendHealth)
	api("GET /api/frontends/{id}/settings", h.frontendSettings)
	api("PUT /api/frontends/{id}/settings", h.frontendSettings)
	api("PUT /api/frontends/{id}/enabled", h.frontendToggle)
	api("GET /api/frontends/{id}/api-keys", h.frontendAPIKeys)
	api("POST /api/frontends/{id}/api-keys", h.frontendAPIKeyCreate)
	api("DELETE /api/frontends/{id}/api-keys/{keyId}", h.frontendAPIKeyRevoke)
	api("GET /api/poster-folders", h.posterFolders)
	api("GET /api/posters/status", h.posterStatus)
	api("POST /api/posters/clear", h.clearPosters)
	api("POST /api/provider-import/preview", h.handleProviderImportPreview)
	api("POST /api/provider-import/apply", h.handleProviderImportApply)

	api("GET /api/config", h.handleGetConfig)
	api("GET /api/config/defaults", h.handleGetConfigDefaults)
	api("GET "+ownerAPISpecPath, h.handleOpenAPI)
	api("PUT /api/config", h.handlePutConfig)
	api("GET /api/config/{section}", h.handleGetSection)
	api("PUT /api/config/{section}", h.handlePutSection)
	api("PATCH /api/config/{section}", h.handlePutSection)
	api("GET /api/server/console-listener", h.handleConsoleListener)
	api("GET /api/server/proxy-hint", h.handleProxyHint)

	api("GET /api/setup/status", h.handleSetupStatus)
	api("GET /api/setup/presets/{id}", h.handleSetupPreset)
	api("POST /api/setup/complete", h.handleSetupComplete)
	api("POST /api/setup/reopen", h.handleSetupReopen)

	api("POST /api/plex/pin", h.handlePINStart)
	api("POST /api/plex/pin/{id}", h.handlePINPoll)
	api("POST /api/plex/claim", h.handleClaim)
	api("POST /api/plex/friends/sync", h.handleSyncPlexFriends)
	api("POST /api/plex/remote/check", h.handleCheckPlexRemote)
	api("GET /api/plex/status", h.handlePlexStatus)

	for _, diagnostic := range []struct {
		path    string
		handler http.HandlerFunc
	}{
		{"usenet", h.handleTestUsenet},
		{"{kind}/{id}/speed", h.handleProviderSpeed},
		{"indexer", h.handleTestIndexer},
		{"indexer-identity", h.handleTestIndexerIdentity},
		{"debrid", h.handleTestDebrid},
		{"tmdb", h.handleTestTMDB},
		{"tvdb", h.handleTestTVDB},
		{"fanart", h.handleTestFanart},
		{"opensubtitles", h.handleTestOpenSubtitles},
		{"subdl", h.handleTestSubDL},
		{"subsource", h.handleTestSubSource},
		{"napisy24", h.handleTestNapisy24},
		{"napiprojekt", h.handleTestNapiProjekt},
		{"llm", h.handleTestLLM},
		{"trakt", h.handleTestTrakt},
		{"introdb", h.handleTestIntroDB},
		{"skipdb", h.handleTestSkipDB},
	} {
		api("POST /api/test/"+diagnostic.path, withAuditOperation(auditlog.ConsoleDiagnostic, diagnostic.handler))
	}
	api("POST /api/indexer/preview", h.handleIndexerPreview)
	api("GET /api/metadata/sources", h.handleMetadataSources)
	api("GET /api/llm/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, h.deps.LLMHealth.Snapshot())
	})
	api("GET /api/llm/providers", h.handleLLMProviders)
	api("POST /api/llm/models", h.handleLLMModels)
	api("POST /api/outbound/check", h.handleOutboundCheck)
	api("GET /api/outbound/connection", h.handleOutboundConnection)
	api("PUT /api/outbound/rules", h.handleOutboundRule)

	api("GET /api/dashboard", h.handleDashboard)
	api("GET /api/system/load", h.handleSystemLoad)
	api("GET /api/status", h.handleWidget)
	api("GET /api/status/{name}", h.handleStatus)
	api("POST /api/status/hwaccel/retest", h.handleHardwareRetest)
	api("POST /api/status/database/check", h.handleDatabaseCheck)
	api("GET /api/maintenance", h.handleMaintenance)
	api("POST /api/maintenance/{task}", h.handleMaintenance)
	api("GET /api/status/database/compact", h.handleDatabaseCompact)
	api("POST /api/status/database/compact", h.handleDatabaseCompact)
	api("GET /api/traces", h.handleTraces)
	api("GET /api/disk", h.handleDisk)

	h.profileGroupRoutes(api)
	api("GET /api/users/{id}/identities", h.ownerIdentityManagement)
	api("POST /api/users/{id}/password", h.ownerIdentityManagement)
	api("GET /api/users/{id}/devices", h.ownerIdentityManagement)
	api("POST /api/users/{id}/devices/revoke", h.ownerIdentityManagement)
	api("POST /api/users/{id}/devices/xtream/reveal", h.ownerXtreamLogin)
	api("POST /api/users/{id}/devices/xtream/limit", h.ownerXtreamLogin)
	api("POST /api/users/{id}/invite", h.ownerIdentityManagement)
	api("POST /api/users/local", h.handleCreateLocalViewer)
	api("POST /api/users/invite", h.handleCreateInviteViewer)
	api("POST /api/users/{id}/pause", h.handlePauseViewer)
	api("POST /api/users/{id}/resume", h.handleResumeViewer)
	api("POST /api/users/{id}/signout", h.handleSignOutViewer)
	api("POST /api/users/{id}/merge", h.handleMergeViewer)
	api("DELETE /api/users/{id}", h.handleRemoveViewer)
	api("GET /api/users", h.handleListUsers)
	api("GET /api/users/{id}", h.handleGetUser)
	api("PUT /api/users/{id}", h.handleUpdateUser)
	api("PATCH /api/users/{id}", h.handleUpdateUser)

	api("GET /api/logs", h.handleLogs)
	api("GET /api/audit-log", h.handleAuditLog)
	api("GET /api/problems", h.problems)
	api("GET /api/problems/summary", h.problems)
	api("GET /api/problems/{id}", h.problems)
	api("POST /api/problems/resolve-all", withAuditOperation(auditlog.ConsoleMutation, h.problems))
	api("GET /api/problems/{id}/bundle", h.problems)
	api("POST /api/problems/{id}/resolve", withAuditOperation(auditlog.ConsoleMutation, h.problems))
	api("POST /api/problems/{id}/reopen", h.problems)
	api("POST /api/problems/{id}/mute", h.problems)
	api("POST /api/problems/{id}/ask", h.problems)
	api("POST /api/problems/{id}/actions/{action}", h.problems)
	api("GET /api/admins", h.handleAdmins)
	api("POST /api/admins/roles", h.handleAdminsRoleSave)
	api("PUT /api/admins/roles/{id}", h.handleAdminsRoleSave)
	api("DELETE /api/admins/roles/{id}", h.handleAdminsRoleDelete)
	api("PUT /api/admins/members/{id}", h.handleAdminsMemberSet)
	api("DELETE /api/admins/members/{id}", h.handleAdminsMemberRemove)
	api("GET /api/logs/stream", h.handleLogsStream)
	api("GET /api/logs/download", h.handleLogsDownload)
	api("DELETE /api/logs", h.handleClearLogs)

	api("GET /api/support/devices", h.handleSupportDevices)
	api("POST /api/support/captures", h.handleSupportCreate)
	api("GET /api/support/captures/{id}", h.handleSupportGet)
	api("POST /api/support/captures/{id}/device", h.handleSupportDevice)
	api("PATCH /api/support/captures/{id}/flags", h.handleSupportFlags)
	api("POST /api/support/captures/{id}/finish", h.handleSupportFinish)
	api("DELETE /api/support/captures/{id}", h.handleSupportDiscard)
	api("GET /api/support/captures/{id}/archive", h.handleSupportArchive)

	for path, handler := range h.deps.Extensions {
		prefix := "/api/" + path
		ownerRoutes = appendMountedRoutes(ownerRoutes, prefix, handler)
		handler = route.OpaqueChi(handler)
		mounted := route.StripPrefix(prefix, ownerAPIMount(handler))
		serve := h.requireAuth(mounted.ServeHTTP)
		mux.Handle(prefix+"/", route.Mount(serve))
		if path == "arr-integrations" {
			ownerRoutes = append(ownerRoutes, route.Route{Method: http.MethodPost, Pattern: prefix + "/title"})
			mux.Handle("POST "+prefix+"/title", route.Mount(requireCSRF(func(w http.ResponseWriter, r *http.Request) {
				if core.IsGrantCredential(tokenFromRequest(r)) {
					if viewer, err := h.portalViewer(r); err == nil && viewer != nil && !viewer.IsOwner {
						writeError(w, http.StatusForbidden, "forbidden", "Owner access required")
						return
					}
				}
				serve(w, r)
			})))
		}
		// Serve the subtree root directly. ServeMux's slash redirect otherwise
		// loses the outer /ether prefix after the console strips it.
		mux.Handle(prefix, route.Mount(h.requireAuth(func(w http.ResponseWriter, r *http.Request) {
			next := r.Clone(r.Context())
			u := *r.URL
			u.Path = prefix + "/"
			next.URL = &u
			mounted.ServeHTTP(w, next)
		})))
	}
	for path, handler := range h.deps.PublicExtensions {
		prefix := "/api/" + path
		mux.Handle(prefix+"/", route.StripPrefix(prefix, route.OpaqueChi(handler)))
	}
	h.velaRoutes(api)
	h.velaSkinRoutes(api)
	h.personalizationRoutes(api)
	h.collectionRoutes(mux, api)
	h.prerollRoutes(api)
	h.plexServerRoutes(api)
	h.mediaServerRoutes(api)
	h.viewersPlexImportRoutes(api)
	ownerRoutes = h.flowsRoutes(mux, ownerRoutes)

	mux.HandleFunc("/api/", h.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "not_found", "no such API endpoint")
	}))
	mux.HandleFunc("/", h.handleSPA)
	h.openAPI = map[string][]byte{}
	for _, scope := range []string{"", identity.ScopeRead, identity.ScopeFull} {
		h.openAPI[scope] = buildOpenAPI(h.version, ownerRoutes, scope)
	}
	return mux
}

func (h *Handler) handleConsoleListener(w http.ResponseWriter, r *http.Request) {
	if h.deps.ConsoleListener != nil {
		writeJSON(w, http.StatusOK, h.deps.ConsoleListener())
		return
	}
	var cfg config.Config
	if h.deps.Config != nil {
		cfg = h.deps.Config.Read()
	}
	writeJSON(w, http.StatusOK, ConsoleListenerStatus{
		ConfiguredPort: cfg.Server.ConsolePort,
		ActivePort:     0,
		MainPort:       cfg.Server.Port,
		OnMainPort:     true,
		Fallback:       false,
	})
}
