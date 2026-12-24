package frontend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/appprefs"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/diagnostics"
	"github.com/braedonsaunders/ether/internal/frontend/kit/clientnet"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

// ConnectStep identifies a translated owner-console connection instruction.
type ConnectStep string

// CertifiedApp contains only verified native clients, with their connection steps.
type CertifiedApp struct {
	Name  string        `json:"name"`
	Steps []ConnectStep `json:"steps"`
}

type Descriptor struct {
	// Auth declares the authentication mode; none_lan requires an owner-selected viewer.
	Auth              string   `json:"auth,omitempty"`
	PathPrefix        string   `json:"pathPrefix,omitempty"`
	Pairing           bool     `json:"pairing,omitempty"`
	PairingCodeLength int      `json:"-"`
	ID                Protocol `json:"id"`
	Name              string   `json:"name"`
	Logo              string   `json:"logo,omitempty"`
	// ProtocolHint is a plugin adapter's declared protocol (opds|subsonic|custom),
	// so the console can show the protocol's mark when the adapter has none.
	ProtocolHint   string         `json:"protocolHint,omitempty"`
	Version        string         `json:"version,omitempty"`
	DocsURL        string         `json:"docsUrl,omitempty"`
	DefaultPort    int            `json:"defaultPort,omitempty"`
	Clients        []string       `json:"clients,omitempty"`
	CertifiedApps  []CertifiedApp `json:"certifiedApps,omitempty"`
	SettingsSchema any            `json:"settingsSchema,omitempty"`
}
type ListenerSpec struct {
	Address    string `json:"address"`
	PathPrefix string `json:"pathPrefix,omitempty"`
	TLS        bool   `json:"tls"`
	// Shared mounts PathPrefix on the main listener without binding a new port.
	Shared bool `json:"shared,omitempty"`
	// SharedOnDedicated mounts PathPrefix on other frontends' dedicated
	// listeners without binding a new port.
	SharedOnDedicated bool `json:"sharedOnDedicated,omitempty"`
}

// DedicatedSharedRouteMatcher limits a shared mount on another frontend's
// dedicated listener to paths the sharing frontend owns. It does not authorize
// requests; the selected handler still performs all access checks.
type DedicatedSharedRouteMatcher interface {
	MatchesDedicatedSharedRoute(path string) bool
}

type Status struct {
	WebPlayerReady     bool      `json:"webPlayerReady,omitempty"`
	Mounted            bool      `json:"mounted"`
	Addresses          []string  `json:"addresses"`
	ConnectURLs        []string  `json:"connectUrls,omitempty"`
	ObservedAddresses  []string  `json:"observedAddresses,omitempty"`
	PublishedAddresses []string  `json:"publishedAddresses,omitempty"`
	LAN                string    `json:"lan"`
	LANReason          string    `json:"lanReason,omitempty"`
	LANCheckedAt       time.Time `json:"lanCheckedAt,omitzero"`
	WAN                string    `json:"wan"`
	WANReason          string    `json:"wanReason,omitempty"`
	WANAddress         string    `json:"wanAddress,omitempty"`
	WANCheckedAt       time.Time `json:"wanCheckedAt,omitzero"`
	Clients24h         int       `json:"clients24h"`
	Clients24hKnown    bool      `json:"clients24hKnown"`
	LiveStreams        int       `json:"liveStreams"`
	LiveStreamsKnown   bool      `json:"liveStreamsKnown"`
	TargetVersion      string    `json:"targetVersion"`
	Conformance        string    `json:"conformance"`
	BusyPort           int       `json:"busyPort,omitempty"`
	ActualPort         int       `json:"actualPort,omitempty"`
	BusyPortHolder     string    `json:"busyPortHolder,omitempty"`
	Error              string    `json:"error,omitempty"`
	Warnings           []string  `json:"warnings,omitempty"`
}
type Announcer interface {
	Start(context.Context) error
	Close() error
}
type Frontend interface {
	Describe() Descriptor
	Mount(context.Context, Host) (Instance, error)
}

// SettingsValidator lets a frontend validate its own protocol-specific options.
// The host also checks common listener options before persistence.
type SettingsValidator interface{ ValidateSettings(Settings) error }

// Shutdowner is optionally implemented by a Frontend that retains process-owned
// state across mounts so the host can release it once on runtime shutdown.
type Shutdowner interface{ Shutdown(context.Context) error }

// DerivedPruner is optionally implemented by a Frontend or Instance that owns
// derived rows or caches pruned during background maintenance.
type DerivedPruner interface {
	Prune(context.Context) (int64, error)
}

// OwnerSessionStopper is optionally implemented by a mounted Instance that
// delivers an owner stream-termination message to the client's timeline.
type OwnerSessionStopper interface {
	NoteOwnerStop(sessionID, reason string)
}

// LiveLineupObserver is optionally implemented by a mounted Instance that
// notifies connected clients when the Live TV lineup changes. A non-positive
// viewerID broadcasts to all viewers.
type LiveLineupObserver interface {
	NotifyLiveLineupChanged(viewerID int64)
}

// ViewerDiagnostics is optionally implemented by a mounted Instance that
// contributes protocol-specific viewer facts to owner support bundles.
type ViewerDiagnostics interface {
	SupportViewer(context.Context, *core.User) (diagnostics.ViewerFacts, error)
}

// BackgroundWorker is optionally implemented by a mounted Instance that runs
// asynchronous work behind requests.
type BackgroundWorker interface {
	BackgroundBusy() int
}

// PublishedLibrarySection describes a library section advertised to external
// account directories.
type PublishedLibrarySection struct {
	ID       int
	Type     MediaType
	Title    string
	UUID     string
	Language string
}

// PublishedLibraryProvider is optionally implemented by a mounted Instance
// that exposes canonical library sections for remote directory registration.
type PublishedLibraryProvider interface {
	PublishedLibraries() []PublishedLibrarySection
}

type Instance interface {
	Handler() http.Handler
	Listeners() []ListenerSpec
	Discovery() []Announcer
	Status(context.Context) Status
	Close(context.Context) error
}

// SurfaceIdentity is bound to one protocol by the host factory. Quick Connect
// approval requires a viewer obtained from a successfully authenticated session;
// frontends must not construct a viewer from untrusted request data.
type SurfaceIdentity interface {
	Resolve(context.Context, string) (*core.Viewer, error)
	// ViewerTimes revalidates the surface credential and allows only the same
	// viewer or an active owner to read another active viewer's timestamps.
	ViewerTimes(context.Context, string, int64) (ViewerTimes, error)
	PublicViewers(context.Context) ([]PublicViewer, error)
	SignIn(context.Context, string, string, core.Device) (string, error)
	SignInWithPlex(context.Context, string, core.Device) (string, error)
	IssueRefresh(context.Context, string, core.Device) (string, error)
	Refresh(context.Context, string, core.Device) (string, string, error)
	QuickConnectInitiate(context.Context, core.Device) (code, secret string, err error)
	QuickConnectStatus(context.Context, string) (approved bool, err error)
	QuickConnectDetails(context.Context, string) (QuickConnectDetails, error)
	QuickConnectPoll(context.Context, string) (string, error)
	QuickConnectApprove(context.Context, *core.Viewer, string) error
	Revoke(context.Context, string) error
	SetupComplete() bool
	Accept(context.Context, string) (*core.Viewer, CredentialAcceptance, error)
	ReceiptCurrent(context.Context, CredentialAcceptance) error
	IssueDelegation(context.Context, int64) (string, error)
	ActiveUser(context.Context, int64) (*core.User, error)
	Users(context.Context) ([]core.User, error)
}

type quietIdentityKey struct{}

// WithQuietIdentity tells credential resolution to skip activity writes.
// Sign-in uses it so the response is not waiting on viewer-times bookkeeping.
func WithQuietIdentity(ctx context.Context) context.Context {
	return context.WithValue(ctx, quietIdentityKey{}, true)
}

// QuietIdentity reports whether activity writes should be skipped.
func QuietIdentity(ctx context.Context) bool {
	quiet, _ := ctx.Value(quietIdentityKey{}).(bool)
	return quiet
}

// ViewerTimes contains observed events; a zero time means unknown.
type ViewerTimes struct {
	LastLogin, LastActivity time.Time
}

// QuickConnectDetails is returned only to the holder of the polling secret.
type QuickConnectDetails struct {
	Approved     bool
	Code, Secret string
	Device       core.Device
	CreatedAt    time.Time
	ExpiresAt    time.Time
}

type clientIPKey struct{}

// WithClientIP supplies the verified network peer for authentication rate
// limits. A frontend must derive it from the transport and trusted proxies,
// never an untrusted forwarding header. Missing or invalid addresses fail closed.
func WithClientIP(ctx context.Context, ip netip.Addr) context.Context {
	return context.WithValue(ctx, clientIPKey{}, ip.Unmap())
}

// ClientIP returns the verified peer carried by WithClientIP.
func ClientIP(ctx context.Context) (netip.Addr, bool) {
	ip, ok := ctx.Value(clientIPKey{}).(netip.Addr)
	return ip, ok && ip.IsValid()
}

type mountPrefixKey struct{}

type mountPrefixBinding struct {
	id     Protocol
	prefix string
}

// WithMountPrefix records the shared-listener path prefix (or "" for root /
// dedicated listeners) matched before the frontend handler stripped it.
func WithMountPrefix(ctx context.Context, id Protocol, prefix string) context.Context {
	return context.WithValue(ctx, mountPrefixKey{}, mountPrefixBinding{id: id, prefix: prefix})
}

// MountPrefix returns the matched mount prefix recorded for id by WithMountPrefix.
func MountPrefix(ctx context.Context, id Protocol) (string, bool) {
	if ctx == nil {
		return "", false
	}
	b, ok := ctx.Value(mountPrefixKey{}).(mountPrefixBinding)
	if !ok || b.id != id {
		return "", false
	}
	return b.prefix, true
}

// BindIdentity prevents a frontend from choosing a different authentication surface.
func BindIdentity(resolver core.Identity, surface Protocol) SurfaceIdentity {
	return boundIdentity{resolver: resolver, surface: surface}
}

type boundIdentity struct {
	resolver core.Identity
	surface  Protocol
}

func (b boundIdentity) Resolve(ctx context.Context, credential string) (*core.Viewer, error) {
	if b.resolver == nil || b.surface == "" {
		return nil, errors.New("identity surface unavailable")
	}
	return b.resolver.Resolve(ctx, string(b.surface), credential)
}

func (boundIdentity) ViewerTimes(context.Context, string, int64) (ViewerTimes, error) {
	return ViewerTimes{}, ErrIdentityUnavailable
}

func (boundIdentity) IssueRefresh(context.Context, string, core.Device) (string, error) {
	return "", ErrIdentityUnavailable
}
func (boundIdentity) Refresh(context.Context, string, core.Device) (string, string, error) {
	return "", "", ErrIdentityUnavailable
}

// ErrIdentityUnavailable means this host does not implement credential issuance.
var ErrIdentityUnavailable = errors.New("frontend identity operation unavailable")

// ErrRateLimited means the verified network peer has exceeded an identity limit.
var ErrRateLimited = errors.New("frontend identity rate limited")

// ErrQuickConnectPending means the code has not yet been approved.
var ErrQuickConnectPending = errors.New("frontend quick connect pending")

// ErrQuickConnectExpired means the code was real and its approval window closed.
var ErrQuickConnectExpired = errors.New("frontend quick connect expired")

// ErrQuickConnectUsed means the code was already approved or redeemed.
var ErrQuickConnectUsed = errors.New("frontend quick connect already used")

// BindIdentity alone binds resolution; app-hosted implementations additionally
// provide credential issuance and Quick Connect operations.
func (boundIdentity) PublicViewers(context.Context) ([]PublicViewer, error) {
	return nil, ErrIdentityUnavailable
}
func (boundIdentity) SignIn(context.Context, string, string, core.Device) (string, error) {
	return "", ErrIdentityUnavailable
}
func (boundIdentity) SignInWithPlex(context.Context, string, core.Device) (string, error) {
	return "", ErrIdentityUnavailable
}
func (boundIdentity) QuickConnectInitiate(context.Context, core.Device) (string, string, error) {
	return "", "", ErrIdentityUnavailable
}
func (boundIdentity) QuickConnectStatus(context.Context, string) (bool, error) {
	return false, ErrIdentityUnavailable
}
func (boundIdentity) QuickConnectDetails(context.Context, string) (QuickConnectDetails, error) {
	return QuickConnectDetails{}, ErrIdentityUnavailable
}
func (boundIdentity) QuickConnectPoll(context.Context, string) (string, error) {
	return "", ErrIdentityUnavailable
}
func (boundIdentity) QuickConnectApprove(context.Context, *core.Viewer, string) error {
	return ErrIdentityUnavailable
}
func (boundIdentity) Revoke(context.Context, string) error { return ErrIdentityUnavailable }
func (boundIdentity) SetupComplete() bool                  { return false }
func (b boundIdentity) Accept(ctx context.Context, token string) (*core.Viewer, CredentialAcceptance, error) {
	u, err := b.Resolve(ctx, token)
	return u, CredentialAcceptance{}, err
}
func (boundIdentity) ReceiptCurrent(context.Context, CredentialAcceptance) error {
	return core.ErrUnauthorized
}
func (boundIdentity) IssueDelegation(context.Context, int64) (string, error) {
	return "", core.ErrUnauthorized
}
func (boundIdentity) ActiveUser(context.Context, int64) (*core.User, error) {
	return nil, ErrIdentityUnavailable
}
func (boundIdentity) Users(context.Context) ([]core.User, error) {
	return nil, ErrIdentityUnavailable
}

// BindAuth adapts a core.Auth into a SurfaceIdentity for standalone servers and tests.
func BindAuth(auth core.Auth) SurfaceIdentity {
	if auth == nil {
		return nil
	}
	return boundAuth{auth: auth}
}

type boundAuth struct {
	auth core.Auth
}

func (b boundAuth) UnwrapAuth() core.Auth { return b.auth }

func (b boundAuth) Resolve(ctx context.Context, credential string) (*core.Viewer, error) {
	if b.auth == nil {
		return nil, core.ErrUnauthorized
	}
	return b.auth.Authenticate(ctx, credential)
}

func (b boundAuth) Accept(ctx context.Context, token string) (*core.Viewer, CredentialAcceptance, error) {
	if b.auth == nil {
		return nil, CredentialAcceptance{}, core.ErrUnauthorized
	}
	if acc, ok := b.auth.(CredentialAcceptor); ok {
		return acc.Accept(ctx, token)
	}
	u, err := b.auth.Authenticate(ctx, token)
	return u, CredentialAcceptance{}, err
}

func (b boundAuth) ReceiptCurrent(ctx context.Context, receipt CredentialAcceptance) error {
	if acc, ok := b.auth.(CredentialAcceptor); ok {
		return acc.ReceiptCurrent(ctx, receipt)
	}
	return core.ErrUnauthorized
}

func (b boundAuth) IssueDelegation(ctx context.Context, userID int64) (string, error) {
	if del, ok := b.auth.(DelegationAuth); ok {
		return del.IssueDelegation(ctx, userID)
	}
	return "", core.ErrUnauthorized
}

func (b boundAuth) ActiveUser(ctx context.Context, id int64) (*core.User, error) {
	if b.auth == nil {
		return nil, core.ErrUnauthorized
	}
	if a, ok := b.auth.(ActiveUserSource); ok {
		return a.ActiveUser(ctx, id)
	}
	users, err := b.auth.Users(ctx)
	if err != nil {
		return nil, err
	}
	for _, u := range users {
		if u.ID == id {
			return &u, nil
		}
	}
	return nil, core.ErrNotFound
}

func (b boundAuth) Users(ctx context.Context) ([]core.User, error) {
	if b.auth == nil {
		return nil, nil
	}
	return b.auth.Users(ctx)
}

func (b boundAuth) User(ctx context.Context, id int64) (*core.User, error) {
	if b.auth == nil {
		return nil, core.ErrNotFound
	}
	if src, ok := b.auth.(UserLookupSource); ok {
		return src.User(ctx, id)
	}
	return nil, core.ErrNotFound
}

func (b boundAuth) KnownUsers(ctx context.Context) ([]core.User, error) {
	if b.auth == nil {
		return nil, nil
	}
	if src, ok := b.auth.(KnownUsersSource); ok {
		return src.KnownUsers(ctx)
	}
	return b.auth.Users(ctx)
}

func (boundAuth) ViewerTimes(context.Context, string, int64) (ViewerTimes, error) {
	return ViewerTimes{}, ErrIdentityUnavailable
}
func (boundAuth) PublicViewers(context.Context) ([]PublicViewer, error) {
	return nil, ErrIdentityUnavailable
}
func (boundAuth) SignIn(context.Context, string, string, core.Device) (string, error) {
	return "", ErrIdentityUnavailable
}
func (boundAuth) SignInWithPlex(context.Context, string, core.Device) (string, error) {
	return "", ErrIdentityUnavailable
}
func (boundAuth) IssueRefresh(context.Context, string, core.Device) (string, error) {
	return "", ErrIdentityUnavailable
}
func (boundAuth) Refresh(context.Context, string, core.Device) (string, string, error) {
	return "", "", ErrIdentityUnavailable
}
func (boundAuth) QuickConnectInitiate(context.Context, core.Device) (string, string, error) {
	return "", "", ErrIdentityUnavailable
}
func (boundAuth) QuickConnectStatus(context.Context, string) (bool, error) {
	return false, ErrIdentityUnavailable
}
func (boundAuth) QuickConnectDetails(context.Context, string) (QuickConnectDetails, error) {
	return QuickConnectDetails{}, ErrIdentityUnavailable
}
func (boundAuth) QuickConnectPoll(context.Context, string) (string, error) {
	return "", ErrIdentityUnavailable
}
func (boundAuth) QuickConnectApprove(context.Context, *core.Viewer, string) error {
	return ErrIdentityUnavailable
}
func (boundAuth) Revoke(context.Context, string) error { return ErrIdentityUnavailable }
func (boundAuth) SetupComplete() bool                  { return false }

type Settings map[string]any

// AdvertisedName is the household name a frontend shows. The app fills
// serverName from the general server name; a frontend does not keep its own.
func AdvertisedName(settings Settings) string {
	if name, ok := settings["serverName"].(string); ok {
		if name = strings.TrimSpace(name); name != "" {
			return name
		}
	}
	return "Ether"
}

// Subscriber delivers events across nodes until the context is cancelled.
type Subscriber interface {
	Subscribe(context.Context, EventScope) (<-chan Event, error)
}

// Images serves TMDB artwork via GET or HEAD with query parameters path and w.
// Frontends must authorize access to the item before calling it.
type Images interface {
	ServeHTTP(http.ResponseWriter, *http.Request)
}

// ViewerReports gives client frontends access to recent plays and release reports.
type ViewerReports interface {
	ReportablePlays(context.Context, int64) ([]core.ReportablePlay, error)
	ReportPlay(context.Context, *Viewer, string, string, string) error
}

// AppSettings reads and changes a viewer's app settings (package
// appprefs): what Vela shows under Settings, and what Jellyfin and Emby
// clients read from the user's configuration where they support it.
type AppSettings interface {
	AppSettings(ctx context.Context, viewerID int64) (appprefs.Reply, error)
	// AppSettingsMany reads the settings of a page's viewers at once, with
	// the defaults for a viewer who never saved any.
	AppSettingsMany(ctx context.Context, viewerIDs []int64) (map[int64]appprefs.Document, error)
	// SaveAppSettings applies a change to any subset of the fields. A
	// change that breaks a rule is an appprefs.Invalid.
	SaveAppSettings(ctx context.Context, viewerID int64, change json.RawMessage) (appprefs.Reply, error)
	// SaveFirstAppSettings is SaveAppSettings while nothing is stored for
	// the viewer. Otherwise it changes nothing and answers what is stored.
	SaveFirstAppSettings(ctx context.Context, viewerID int64, settings json.RawMessage) (appprefs.Reply, error)
}

// VelaPlayback joins a public Vela session and device to its current play.
type VelaPlayback struct {
	SessionID string
	DeviceID  string
	Playback  *PlaySession
}

type Host struct {
	// VelaPlayback reads visible Vela activity for the authenticated requester.
	VelaPlayback            func(context.Context, *Viewer) []VelaPlayback
	HomePlaylists           HomePlaylistReader
	ReportHomeSourceFailure func(HomeSourceIssue)
	ViewerReports           ViewerReports
	AppSettings             AppSettings
	// AwaitingDigitalRelease reads local evidence for release-date messaging.
	AwaitingDigitalRelease  func(context.Context, Title) bool
	AwaitingDigitalReleases func(context.Context, []Title) (map[RatingKey]bool, error)
	ClientLaunch            ClientLaunch
	// Support is an owner-initiated, bounded capture; nil disables recording.
	Support           *diagnostics.Recorder
	ClientDiagnostics ClientDiagnostics
	// KeepClientLog stores an uploaded client log and returns its file name.
	// Nil keeps none; an error must not fail the upload.
	KeepClientLog func(context.Context, ClientLog) (string, error)
	Experience    Experience
	TitleNames    *TitleNameSearch
	// TitleDetails supplies optional plugin-owned detail sections on item pages.
	TitleDetails       TitleDetailSource
	ReleaseCalendar    ReleaseCalendar
	EpisodeAlerts      EpisodeAlerts
	ViewerCapabilities ViewerCapabilitiesFunc
	ViewerPolicy       ViewerPolicy
	ViewerAdmin        ViewerAdmin
	Capabilities       Capabilities
	Preferences        Preferences
	TrackPreferences   TrackPreferenceService
	LiveTV             LiveTV
	LiveEventLink      LiveEventLinker
	LibraryLive        LibraryLive
	LiveEvents         LiveEvents
	Screens            Screens
	VirtualPaths       VirtualPaths
	LibraryScanner     LibraryScanner
	Sessions           Sessions
	// ForwardSession answers a request by the server of the cluster that holds
	// the playback session with this ID. False without an error: nobody does, or
	// it belongs to another frontend.
	ForwardSession   func(http.ResponseWriter, *http.Request, string) (bool, error)
	LastPlayedSource LastPlayedSourceReader
	SourceOffers     SourceOffers
	VersionHandles   VersionHandles
	// Editions lists locally probed copies of one title. It is empty when the
	// process has no local media manifest, and it must not search the network.
	Editions Editions
	// TitleRefresh refreshes one title's metadata for an owner's app request.
	// Nil answers the request without refreshing.
	TitleRefresh TitleRefresher
	TitleMatch   TitleMatcher
	TitleEditor  OwnerTitleEditor
	LazyStreams  LazyStreams
	LANStreams   LANLazyStreams
	// KindStreams opens byte-addressable media and lists playable leaves for
	// plugin-provided content kinds. Nil means plugin kind media is unavailable.
	KindStreams KindStreams
	// OfflineDownloads opens originals without using playback capacity.
	OfflineDownloads OfflineDownloadSources
	// NewPreparedDownloads starts the optional conversion service for a mount.
	NewPreparedDownloads func(context.Context) (PreparedDownloads, error)
	// Loudness answers measured loudness for audio titles; nil sends none.
	Loudness LoudnessReader
	// SkipMarkers reads cached intro/credits ranges for playback plans; nil
	// sends none.
	SkipMarkers CachedMarkerRanges
	Identity    SurfaceIdentity
	IDs         ids.Codecs
	Events      Subscriber
	// WatchRefresh subscribes a mounted frontend to committed watch-state changes.
	WatchRefresh WatchRefreshSubscriber
	// HomeInvalidation subscribes a mounted frontend to committed state changes
	// that invalidate a viewer's home screen.
	HomeInvalidation HomeInvalidationSubscriber
	// ConnectionKey is the host secret for scoping saved measurements to a
	// network path without storing the client address.
	ConnectionKey []byte
	Tickets       Tickets
	// WatchParty is the shared Silo and Jellyfin room. Nil leaves both off.
	WatchParty WatchParty
	Images     Images
	// RemoteUploadCap computes the dynamic remote upload budget bitrate cap
	// (kbps) for a newly starting stream. LAN streams (remote == false) pass
	// through untouched; nil disables the shared upload budget.
	RemoteUploadCap func(ctx context.Context, sessionID string, caps core.ClientCaps, allowTranscoding bool, existingCapKbps int, demandKbps int) (capKbps int, fromBudget bool)
	ImageGrants     ImageGrants
	// Artwork serves the same composited poster bytes the other frontends
	// grant. DLNA has no credential, so it reads this after LANViewer.
	Artwork Artwork
	// ExtraStreams opens a playable trailer or extra. Nil means extras are not
	// configured; listing routes still authorize the parent and return nothing.
	ExtraStreams ExtraStreams
	Themes       Themes
	// ThemeTitle authorizes cached metadata without discovery or detail enrichment.
	ThemeTitle func(context.Context, *Viewer, RatingKey) (*Title, error)
	// DirectProxy selects the proxy for trailer fetches. Nil follows the
	// process environment. The app wires the direct route so frontends do
	// not import the egress policy.
	DirectProxy func(*http.Request) (*url.URL, error)
	// MetadataHTTP fetches remote artwork when shared Artwork is not mounted.
	// Nil uses a 20 s HTTP client.
	MetadataHTTP *http.Client
	// Cinema lists preroll trailers of other movies. Nil means cinema intros
	// are not wired; the intros route returns an empty page after authorization.
	Cinema CinemaIntros
	// Prerolls lists the owner's pre-roll as an intro. Nil means pre-rolls
	// are off and intros are unchanged.
	Prerolls Prerolls
	// Subtitles searches and downloads a sidecar only after an explicit pick.
	// Nil or Enabled false tells clients the server will not fetch one.
	Subtitles  SubtitleCatalog
	Config     func() Settings
	HostConfig func() HostConfig
	Now        func() time.Time
	// TracePlayback logs HLS/transcode diagnostics when ETHER_TRACE_PLAYBACK=1.
	TracePlayback bool
	// ServerIdentity describes how this server presents its machine and build identity.
	ServerIdentity ServerIdentity
	// OwnerSubscription returns the current owner entitlement snapshot.
	OwnerSubscription func() (active bool, features []string)
	// MetadataLanguage is the catalog language (config catalog.language).
	// Empty skips that step of the no-list audio chain.
	MetadataLanguage func() string
	// ViewerTitles returns titles with names and descriptions in the language
	// the viewer chose. The input is not modified. Nil means every viewer
	// reads the catalogue language.
	ViewerTitles func(context.Context, *Viewer, []Title) []Title
	// ViewerLanguage is the language the viewer chose for titles, or "" for one
	// who follows the server.
	ViewerLanguage func(context.Context, *Viewer) string
	// ViewerGenres maps a title's genre names to the names the viewer reads,
	// for display only: filters, ids and links keep the title's own names. A
	// name that is not in the map is shown as it is. The map is read only.
	// Nil means every viewer reads the catalogue language.
	ViewerGenres func(context.Context, *Viewer) map[string]string
	// CatalogRegion is the server's configured country (config catalog.region,
	// ISO 3166-1 alpha-2). Empty falls back to US.
	CatalogRegion func() string
	// AudioOrder is the shared no-choice language chain. Frontends call it
	// instead of importing the track-preference package. Nil keeps the
	// caller's own fallback.
	AudioOrder func(audio []string, server, original string, preferOriginal bool) []string
	// PickAudio returns a stream position in MediaInfo, or -1 when no audio
	// stream exists. Nil keeps the caller's own fallback.
	PickAudio func(MediaInfo, []string) int
	Log       *slog.Logger
	// LogEnabled reports whether the configured sink accepts this level.
	// Diagnostic buffers can accept DEBUG independently of that sink.
	LogEnabled func(context.Context, slog.Level) bool
	// ViewerPortalURL returns a reachable owner-selected viewer portal URL for this client.
	ViewerPortalURL func(context.Context, *http.Request) (string, error)
	// Season returns the seasonal occasion a surface shows for a viewer (0
	// for server-wide output such as Jellyfin Web branding), or nil.
	Season func(ctx context.Context, viewerID int64, surface string) *Season
	// SecureOrigins returns trusted published HTTPS base origins, preferred first.
	// It never probes the network or derives hosts from request headers.
	SecureOrigins func(context.Context, *http.Request) []string
	// SecurePortalURL selects a verified reachable HTTPS portal address.
	SecurePortalURL func(context.Context, *http.Request) (string, error)
	// SurfaceURL returns a reachable, verified base for this frontend's routes.
	SurfaceURL func(context.Context, *http.Request) (string, error)
	// PublicOrigin returns this server's published public WAN origin, or "" when unavailable.
	PublicOrigin func() string
	// RepoFileURL returns an immutable public URL for a committed repository file, or "".
	RepoFileURL func(path string) string
	// LANViewer resolves the selected viewer under the surface's LAN policy.
	// Plex uses it for direct, credential-free requests only.
	LANViewer func(context.Context, *http.Request) (*Viewer, error)
	// ClientSeen reports an authenticated client's protocol-specific device ID.
	ClientSeen func(deviceID string)
	// RemoteClientSeen records authenticated inbound remote connectivity.
	RemoteClientSeen func(address string)
	// ClientIP resolves the transport peer using the configured trusted proxies.
	ClientIP func(*http.Request) (netip.Addr, bool)
	// RequestOrigin derives the client-visible scheme, host and optional
	// X-Forwarded-Prefix from r, honouring forwarding headers only from trusted proxies.
	RequestOrigin func(*http.Request) (clientnet.RequestOrigin, bool)
	// PageFreshness invalidates cached browse bodies. Nil disables the cache.
	// LineupPolicy returns the viewer's cached rules revision and whether
	// catalogue changes can alter the policy's admission decisions.
	LineupPolicy       func(viewerID int64) (revision int64, judged bool)
	LineupBoundary     func(context.Context, time.Time) (time.Time, error)
	BrowseBoundary     func(context.Context, time.Time) (time.Time, error)
	ObserveLineupBuild func(context.Context, func(context.Context) error) error
	PageFreshness      func() PageFreshness
	// SavedPageInputs names the libraries and the viewer's limits by what
	// they are, and the saved layout of Home. The counters of PageFreshness begin anew
	// with each start, so a page that was saved before is compared with these. Nil keeps
	// no page beyond the end of the server.
	SavedPageInputs func(context.Context, *Viewer) (rights, layout string, err error)
	// SavedPageTitles names, as the database counts them, all changes that can take a title
	// from a viewer with limits. A saved page with the same name shows nothing they may not
	// see now, except for ratings that Plex gave since (RatingsSince).
	SavedPageTitles func(context.Context) (string, error)
	RatingsSince    func(ctx context.Context, since time.Time, keys []RatingKey) (bool, error)
	// RatedAbove returns those of keys that have a rating from Plex above maxRating, also one
	// that doesn't count because the title isn't proven to be the one Plex means.
	RatedAbove func(ctx context.Context, keys []RatingKey, maxRating string) ([]RatingKey, error)
	// ShownRows names for each row of a Home that was made before what the owner's layout
	// has for it now, without its place. One that is not on it any more has no name, and one
	// that was changed has another. layout is that of SavedPageInputs.
	ShownRows func(ctx context.Context, viewer *Viewer, ids []string) (names map[string]string, layout string)
	// StrictViewer reports a viewer with limits or rules of their own, for whom a
	// change to a title can mean that they may no longer see it. Nil: unknown.
	StrictViewer func(*Viewer) bool
	// BeginPageBuild counts a page that is being built as a waiting client until
	// done is called, also when its request has ended. Nil counts nothing.
	BeginPageBuild         func() (done func())
	RecommendationRevision func(viewerID int64) uint64
	// CollectionRevision changes independently of the catalogue generation.
	CollectionRevision func(context.Context) (string, error)
	ProfileRowPages    ProfileRowPages
	// CacheDir is a node-local directory this frontend alone may fill with
	// files it can regenerate. It may be emptied between mounts. Empty
	// disables on-disk caches.
	CacheDir string
	// ClientsDir is a persistent node-local directory for downloaded
	// third-party client builds. Unlike CacheDir it is never emptied between
	// mounts: a completed download must survive restarts. Empty disables
	// runtime client downloads.
	ClientsDir string
	// ClientsDirReadOnly is true when ClientsDir comes from a read-only
	// environment directory (ETHER_CLIENTS_DIR) and runtime downloads must be
	// disabled.
	ClientsDirReadOnly bool
	// PersonalHomes keeps the last personalized library list so the first
	// UserViews after a restart can include it. Nil keeps that list in memory.
	PersonalHomes PersonalHomeStore
}

// Origin derives the client-visible scheme, host, and optional trusted-proxy
// prefix for r, falling back to loopback-only proxy trust when RequestOrigin
// was not wired (e.g. in standalone frontend tests).
func (h Host) Origin(r *http.Request) (clientnet.RequestOrigin, bool) {
	if h.RequestOrigin != nil {
		return h.RequestOrigin(r)
	}
	return clientnet.Origin(r)
}

// PersonalHomeStore persists what a frontend shows a viewer first after a start.
// The body is an opaque JSON document owned by that frontend.
type PersonalHomeStore interface {
	LoadPersonalHome(ctx context.Context, protocol string, viewerID int64, config string) ([]byte, error)
	SavePersonalHome(ctx context.Context, protocol string, viewerID int64, config string, body []byte) error
	PersonalHomeViewers(ctx context.Context) ([]core.User, error)
}

// PageFreshness is every input of a cached browse response. A change drops
// the cached body.
type PageFreshness struct {
	Catalog, Config, Layout, Watch, Favorite, Hidden, Listed, Images, Grants, Accounts, Safety, Libraries, KindSync, Screens uint64
	LayoutSettings                                                                                                           uint64 // Saved layout changes, separate from generated row content.
	TitleText                                                                                                                uint64 // Names and descriptions in viewers' languages.
	Availability, EpisodeOrder, PlaybackPins                                                                                 uint64
	// StepAside moves when a title is hidden, or shown again, because a server of the
	// owner's that this app sees as well has it. No other input tells of that.
	StepAside uint64
	// LibraryRights and AccountAccess are Libraries and Accounts without what
	// says nothing about who may see what: other titles in a library, a new
	// picture, another language.
	LibraryRights, AccountAccess uint64
	// HomeLook and HomeLimits name, by content, the settings a Home depends on
	// (config.Config.HomeSettings). Config counts every change to any setting.
	HomeLook, HomeLimits uint64
}

// HomeSettings returns HomeLook and HomeLimits. For a host that does not tell them every
// setting is one of the limits.
func (f PageFreshness) HomeSettings() (look, limits uint64) {
	if f.HomeLook|f.HomeLimits == 0 {
		return 0, f.Config
	}
	return f.HomeLook, f.HomeLimits
}

// VirtualPathGeneration selects the inputs shared by both virtual path indexes.
func (f PageFreshness) VirtualPathGeneration() PageFreshness {
	return PageFreshness{
		Catalog: f.Catalog, Config: f.Config, Hidden: f.Hidden, Grants: f.Grants, Accounts: f.Accounts,
		Safety: f.Safety, Libraries: f.Libraries, KindSync: f.KindSync, Availability: f.Availability, EpisodeOrder: f.EpisodeOrder,
	}
}

var ErrNotRegistered = errors.New("frontend not registered")
var ErrAlreadyMounted = errors.New("frontend already mounted")

// Registry serializes lifecycle transitions so a protocol has at most one
// live instance. The host factory must bind identity to the requested surface.
type Registry struct {
	mu      sync.RWMutex
	entries map[Protocol]*entry
	host    func(Protocol) Host
	closed  bool
}
type entry struct {
	frontend   Frontend
	descriptor Descriptor
	instance   Instance
	transition chan struct{}
	generation uint64
}

func NewRegistry(host func(Protocol) Host) *Registry {
	return &Registry{entries: make(map[Protocol]*entry), host: host}
}
func (r *Registry) Register(f Frontend) error {
	if f == nil {
		return errors.New("nil frontend")
	}
	descriptor := f.Describe()
	id := descriptor.ID
	if id == "" {
		return errors.New("empty frontend id")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.entries[id]; ok {
		return fmt.Errorf("frontend %q already registered", id)
	}
	r.entries[id] = &entry{frontend: f, descriptor: cloneDescriptor(descriptor)}
	return nil
}

// ValidateSettings checks settings against the frontend's descriptor
// schema, then delegates protocol-specific settings to the registered
// frontend. The bool reports whether validation beyond the host's common
// checks applies (a schema or a protocol validator).
func (r *Registry) ValidateSettings(id Protocol, settings Settings) (bool, error) {
	r.mu.Lock()
	e, ok := r.entries[id]
	if !ok {
		r.mu.Unlock()
		return false, ErrNotRegistered
	}
	descriptor := e.descriptor
	validator, supported := e.frontend.(SettingsValidator)
	r.mu.Unlock()
	if schema, has := schemaOf(descriptor); has {
		supported = true
		if err := schema.validate(settings); err != nil {
			return true, err
		}
	}
	if validator == nil {
		return supported, nil
	}
	return true, validator.ValidateSettings(settings)
}

// Unregister removes a frontend so a plugin-provided surface can be
// withdrawn without restarting Ether. It refuses while the frontend is
// mounted and waits out any in-flight mount or unmount, then deletes the
// entry under the registry lock so a concurrent Mount sees it gone.
func (r *Registry) Unregister(id Protocol) error {
	for {
		r.mu.Lock()
		e, ok := r.entries[id]
		if !ok {
			r.mu.Unlock()
			return ErrNotRegistered
		}
		if wait := e.transition; wait != nil {
			r.mu.Unlock()
			<-wait
			continue
		}
		if e.instance != nil {
			r.mu.Unlock()
			return ErrAlreadyMounted
		}
		delete(r.entries, id)
		r.mu.Unlock()
		return nil
	}
}

func (r *Registry) Mount(ctx context.Context, id Protocol) (Instance, error) {
	for {
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			return nil, errors.New("frontend registry closed")
		}
		e, ok := r.entries[id]
		if !ok {
			r.mu.Unlock()
			return nil, ErrNotRegistered
		}
		if wait := e.transition; wait != nil {
			r.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if e.instance != nil {
			r.mu.Unlock()
			return nil, ErrAlreadyMounted
		}
		if r.host == nil {
			r.mu.Unlock()
			return nil, errors.New("missing host factory")
		}
		e.generation++
		generation := e.generation
		e.transition = make(chan struct{})
		frontend, host := e.frontend, r.host
		r.mu.Unlock()
		instance, err := frontend.Mount(ctx, host(id))
		if err != nil && instance != nil {
			_ = instance.Close(ctx)
			instance = nil
		}
		if err == nil && instance == nil {
			err = errors.New("frontend returned nil instance")
		}
		r.mu.Lock()
		if r.closed || r.entries[id] != e || e.generation != generation {
			r.mu.Unlock()
			if instance != nil {
				_ = instance.Close(ctx)
			}
			return nil, errors.New("frontend mount superseded")
		}
		if err == nil {
			e.instance = instance
		}
		close(e.transition)
		e.transition = nil
		r.mu.Unlock()
		return instance, err
	}
}
func (r *Registry) Unmount(ctx context.Context, id Protocol) error {
	for {
		r.mu.Lock()
		e, ok := r.entries[id]
		if !ok {
			r.mu.Unlock()
			return ErrNotRegistered
		}
		if wait := e.transition; wait != nil {
			r.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if e.instance == nil {
			r.mu.Unlock()
			return nil
		}
		e.generation++
		generation := e.generation
		e.transition = make(chan struct{})
		instance := e.instance
		r.mu.Unlock()
		err := instance.Close(ctx)
		r.mu.Lock()
		if current := r.entries[id]; current != e || e.generation != generation {
			r.mu.Unlock()
			return errors.New("frontend unmount superseded")
		}
		if err == nil {
			e.instance = nil
		}
		close(e.transition)
		e.transition = nil
		r.mu.Unlock()
		return err
	}
}
func (r *Registry) Instance(id Protocol) (Instance, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e, ok := r.entries[id]
	if !ok || e.instance == nil {
		return nil, false
	}
	return e.instance, true
}
func (r *Registry) Descriptors() []Descriptor {
	r.mu.RLock()
	result := make([]Descriptor, 0, len(r.entries))
	for _, e := range r.entries {
		result = append(result, cloneDescriptor(e.descriptor))
	}
	r.mu.RUnlock()
	sort.Slice(result, func(i, j int) bool { return result[i].ID < result[j].ID })
	return result
}

// Shutdown marks the registry closed and releases process-retained state on
// registered frontends that implement Shutdowner.
func (r *Registry) Shutdown(ctx context.Context) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	r.closed = true
	frontends := make([]Frontend, 0, len(r.entries))
	for _, e := range r.entries {
		frontends = append(frontends, e.frontend)
	}
	r.mu.Unlock()
	var errs []error
	for _, f := range frontends {
		if s, ok := f.(Shutdowner); ok {
			if err := s.Shutdown(ctx); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// Prune runs DerivedPruner on a registered frontend or its mounted instance.
func (r *Registry) Prune(ctx context.Context, id Protocol) (int64, error) {
	if r == nil {
		return 0, nil
	}
	r.mu.RLock()
	e, ok := r.entries[id]
	var fe Frontend
	var inst Instance
	if ok {
		fe = e.frontend
		inst = e.instance
	}
	r.mu.RUnlock()
	if p, ok := fe.(DerivedPruner); ok {
		return p.Prune(ctx)
	}
	if p, ok := inst.(DerivedPruner); ok {
		return p.Prune(ctx)
	}
	return 0, nil
}

func cloneDescriptor(d Descriptor) Descriptor {
	d.Clients = append([]string(nil), d.Clients...)
	d.CertifiedApps = append([]CertifiedApp(nil), d.CertifiedApps...)
	for i := range d.CertifiedApps {
		d.CertifiedApps[i].Steps = append([]ConnectStep(nil), d.CertifiedApps[i].Steps...)
	}
	if schema, ok := d.SettingsSchema.(SettingsSchema); ok {
		sections := append([]SettingsSection(nil), schema.Sections...)
		for i := range sections {
			fields := append([]SettingsField(nil), sections[i].Fields...)
			for j := range fields {
				fields[j].Options = append([]string(nil), fields[j].Options...)
				if fields[j].Min != nil {
					min := *fields[j].Min
					fields[j].Min = &min
				}
				if fields[j].Max != nil {
					max := *fields[j].Max
					fields[j].Max = &max
				}
			}
			sections[i].Fields = fields
		}
		schema.Sections = sections
		d.SettingsSchema = schema
	}
	return d
}
