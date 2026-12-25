// Package config is Ether's owner-editable settings, stored as JSON in the
// data directory. The web UI edits it through internal/admin; components get
// a snapshot at construction and subscribe for changes.
package config

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
)

type Vela struct {
	ChannelURL string `json:"channelURL,omitempty"`
}

type Config struct {
	sourceFileLocks *SourceFileLocks
	operatorPolicy  operatorpolicy.Policy
	Vela            Vela `json:"vela,omitempty"`
	// Frontends selects protocol listeners by their registered ID.
	Frontends map[string]Frontend `json:"frontends,omitempty"`
	// FrontendPorts are node-local listener port overrides.
	FrontendPorts map[string]int `json:"frontendPorts,omitempty"`
	Posters       Posters        `json:"posters"`
	Availability  Availability   `json:"availability"`
	// SharedCache is the cluster-wide NAS policy. Mount paths stay in Cache.
	SharedCache *Cache    `json:"sharedCache,omitempty"`
	Server      Server    `json:"server"`
	Plex        Plex      `json:"plex"`
	Usenet      Usenet    `json:"usenet"`
	Indexers    []Indexer `json:"indexers"`
	// PluginIndexers places installed plugins' release sources in the one
	// indexer search order, on the same Priority scale as Indexers. A plugin
	// source without an entry is searched after every placed row (see
	// UnplacedPluginPriority).
	PluginIndexers []PluginIndexer `json:"pluginIndexers,omitempty"`
	// ClientIdentity is the client Ether presents to Newznab/Torznab
	// indexers. Zero value keeps the Ether identity.
	ClientIdentity ClientIdentity `json:"clientIdentity"`
	// Prowlarr is the saved connection for indexer sync. Empty means the
	// owner has not saved one. The API key is a secret, redacted like indexer keys.
	Prowlarr      Prowlarr      `json:"prowlarr,omitempty"`
	Cache         Cache         `json:"cache"`
	Catalog       Catalog       `json:"catalog"`
	Resolver      Resolver      `json:"resolver"`
	Quality       Quality       `json:"quality"`
	Transcode     Transcode     `json:"transcode"`
	DiscMenus     DiscMenus     `json:"discMenus,omitempty"`
	Trakt         Trakt         `json:"trakt"`
	Simkl         Simkl         `json:"simkl"`
	MDBList       MDBList       `json:"mdblist"`
	MediUX        MediUX        `json:"mediux"`
	PlexServers   PlexServers   `json:"plexServers"`
	OpenSubtitles OpenSubtitles `json:"openSubtitles"`
	SubDL         SubDL         `json:"subdl"`
	SubSource     SubSource     `json:"subsource"`
	Napisy24      Napisy24      `json:"napisy24"`
	NapiProjekt   NapiProjekt   `json:"napiprojekt"`

	ArrIntegrations []ArrIntegration `json:"arrIntegrations,omitempty"`

	// Subtitles is the ordered subtitle provider list (OpenSubtitles and
	// Stremio subtitle add-ons). Empty means OpenSubtitles alone, as before.
	Subtitles Subtitles `json:"subtitles,omitempty"`
	// LiveTV holds owner Live TV options (logo index, health sweep).
	LiveTV          LiveTV           `json:"liveTV,omitempty"`
	LLM             LLM              `json:"llm"`
	Updates         Updates          `json:"updates"`
	SignInProviders []SignInProvider `json:"signInProviders,omitempty"`
	Plugins         Plugins          `json:"plugins,omitempty"`
	Spike           Spike            `json:"spike"`
	Downloads       Downloads        `json:"downloads"`
	Markers         Markers          `json:"markers"`
	RemuxDB         RemuxDB          `json:"remuxdb"`
	// Telemetry is the optional OpenTelemetry export.
	Telemetry   Telemetry   `json:"telemetry"`
	Personalize Personalize `json:"personalize"`
	Extras      Extras      `json:"extras"`
	Debrid      Debrid      `json:"debrid"`
	// Clients holds owner overrides of the capability registry.
	Clients ClientCompatibility `json:"clients"`
	// Database is node-local storage selection (SQLite or PostgreSQL).
	Database     Database     `json:"database"`
	IndexerSites IndexerSites `json:"indexerSites"`
	// Outbound is this computer's optional proxy for source traffic.
	Outbound      Outbound `json:"outbound"`
	SetupComplete bool     `json:"setupComplete"`
}

// MediUX controls importing and updating artwork from the public service.
// Older configurations default to allowing it.
type MediUX struct {
	Disabled bool `json:"disabled"`
}

// DiscMenus contains the global disc-menu preference and optional runtimes.
// Enabled is a pointer so existing configurations keep the default-on
// behaviour when the field is absent.
type DiscMenus struct {
	Enabled *bool `json:"enabled,omitempty"`
	Java    bool  `json:"java,omitempty"`
}

func (d DiscMenus) On() bool { return d.Enabled == nil || *d.Enabled }

// Frontend holds the enabled state of a protocol front end.
type Frontend struct {
	// AppearanceRevision survives restarts so Vela clients can reject stale looks.
	AppearanceRevision uint64 `json:"appearanceRevision,omitempty"`
	// CapabilitiesRevision survives restarts so Vela clients can observe capability changes.
	CapabilitiesRevision uint64 `json:"capabilitiesRevision,omitempty"`
	Enabled              bool   `json:"enabled"`
	// PublicURL is kept for backwards compatibility with configs that stored a
	// single per-app public address; new saves write PublishedAddresses.
	PublicURL string `json:"publicUrl,omitempty"`
	// PublishedAddresses is the optional list of URLs Ether hands out for this
	// app when there is no app-scoped request in hand (QR codes, invites,
	// console share links). Both subdomain (https://jellyfin.example.com) and
	// path (https://example.com/jellyfin) forms are supported. Plex ignores it
	// and uses Plex.CustomURLs.
	PublishedAddresses []string       `json:"publishedAddresses,omitempty"`
	Settings           map[string]any `json:"settings,omitempty"`
}

// EffectivePublishedAddresses returns the configured published addresses for
// this frontend, falling back to legacy PublicURL when the list is empty.
func (f Frontend) EffectivePublishedAddresses() []string {
	if len(f.PublishedAddresses) > 0 {
		out := make([]string, 0, len(f.PublishedAddresses))
		for _, raw := range f.PublishedAddresses {
			if s := strings.TrimSpace(raw); s != "" {
				out = append(out, s)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	if s := strings.TrimSpace(f.PublicURL); s != "" {
		return []string{s}
	}
	return nil
}

// upgradeFrontendPublishedAddresses migrates legacy per-frontend publicUrl
// values into publishedAddresses and removes the retired key.
func upgradeFrontendPublishedAddresses(doc map[string]any) bool {
	frontends, ok := doc["frontends"].(map[string]any)
	if !ok {
		return false
	}
	changed := false
	for id, rawEntry := range frontends {
		entry, ok := rawEntry.(map[string]any)
		if !ok {
			continue
		}
		rawPub, hasLegacy := entry["publicUrl"]
		if !hasLegacy {
			continue
		}
		changed = true
		delete(entry, "publicUrl")
		if id == "plex" {
			continue
		}
		s, _ := rawPub.(string)
		s = strings.TrimRight(strings.TrimSpace(s), "/")
		if s == "" {
			continue
		}
		var existing []any
		if list, ok := entry["publishedAddresses"].([]any); ok {
			existing = list
		}
		dup := false
		for _, item := range existing {
			if prev, ok := item.(string); ok && strings.TrimRight(strings.TrimSpace(prev), "/") == s {
				dup = true
				break
			}
		}
		if !dup {
			entry["publishedAddresses"] = append(existing, s)
		}
	}
	return changed
}

type Server struct {
	MediaDelivery string `json:"mediaDelivery"`
	// NodeRoles is node-local; empty retains every full-server responsibility.
	NodeRoles NodeRoles `json:"nodeRoles,omitempty"`
	// InternalAddress is the authenticated private transport origin, never a
	// Plex connection URL. Empty means remote transport is unconfigured.
	InternalAddress string `json:"internalAddress,omitempty"`
	// StartupAnimation controls the owner console splash for all administrators.
	StartupAnimation bool `json:"startupAnimation"`
	// TrustedProxyCIDRs are proxy peer networks whose forwarding headers are trusted.
	TrustedProxyCIDRs []string `json:"trustedProxyCIDRs,omitempty"`
	// HomeNetworks marks additional client networks as local for playback.
	HomeNetworks []string `json:"homeNetworks,omitempty"`
	// AllowRemoteConsole lets the owner console (/ether/) answer clients
	// outside the home network (through a domain or reverse proxy). Off by
	// default; sign-in still admits only the owner's Plex account.
	AllowRemoteConsole bool `json:"allowRemoteConsole,omitempty"`
	// PortExplicit preserves an owner-selected 32400 when PMS is installed.
	PortExplicit bool `json:"portExplicit,omitempty"`
	// Port for the Plex API and web UI. PMS uses 32400.
	Port int `json:"port"`
	// ConsolePort, when non-zero, binds an optional dedicated listener for
	// the owner console (/ether) and its API. Zero keeps the console on Port.
	ConsolePort int `json:"consolePort,omitempty"`
	// DisableConsoleOnMainPort stops serving /ether on Port while ConsolePort
	// is bound. Ignored if ConsolePort is unset or fails to bind so the owner
	// is never locked out.
	DisableConsoleOnMainPort bool `json:"disableConsoleOnMainPort,omitempty"`
	// PrivatePort, when non-zero, pins the TCP port used by the auto-managed
	// private mTLS listener for cluster transcode offload (useful when
	// publishing a fixed port from Docker or across a firewall). Zero picks an
	// ephemeral port.
	PrivatePort  int    `json:"privatePort,omitempty"`
	BindAddress  string `json:"bindAddress"`
	FriendlyName string `json:"friendlyName"`
	// ResumeAfterSeconds is how far into a title a viewer must be before
	// their position is kept as a resume point. 0 keeps the app defaults,
	// one minute for Plex and 5% of the title for shared progress.
	ResumeAfterSeconds int `json:"resumeAfterSeconds,omitempty"`
	// PausedStreamMinutes is how long a paused stream is kept before Ether
	// closes it (2–1440 minutes; effective minimum is about 2 minutes).
	// 0 keeps the default, 30 minutes.
	PausedStreamMinutes int `json:"pausedStreamMinutes,omitempty"`
	// The Movies / TV Shows library names live on libraries 1/2 in
	// internal/libraries (v0.3.8); the old moviesLibraryName /
	// tvShowsLibraryName keys were migrated there and deleted here.
	// MachineIdentifier is generated on first run and never changes.
	MachineIdentifier string `json:"machineIdentifier"`
	LogLevel          string `json:"logLevel"`
	// DefaultStreamLimit applies to users without their own limit.
	DefaultStreamLimit int `json:"defaultStreamLimit"`
	MaxStreams         int `json:"maxStreams"` // server-wide cap, 0 = derived from Usenet connections
	// ClusterWeight is this node's weight when a cluster divides
	// account-wide budgets (Usenet provider connections) among live nodes;
	// a node with weight 2 gets twice the share of a node with weight 1.
	// 0 means 1. Node-local; ignored on a standalone server.
	ClusterWeight int `json:"clusterWeight,omitempty"`
	// WebFrameOrigins permits embedding the owner UI in these exact HTTP(S)
	// origins (for example a dashboard). Empty denies framing everywhere.
	WebFrameOrigins []string     `json:"webFrameOrigins,omitempty"`
	Contact         OwnerContact `json:"contact,omitzero"`
}

// PausedStreamRetention returns the configured paused-stream retention, or 0
// when the built-in default (core.PausedSessionRetention) applies.
func (s Server) PausedStreamRetention() time.Duration {
	if s.PausedStreamMinutes <= 0 {
		return 0
	}
	return time.Duration(s.PausedStreamMinutes) * time.Minute
}

type Plex struct {
	// SetupOwnerRetained keeps setup owner-only after Start fresh.
	SetupOwnerRetained bool  `json:"setupOwnerRetained,omitempty"`
	LANViewerID        int64 `json:"lanViewerId,omitempty"`
	// FileCheckTimeout bounds background availability checks requested by Plex.
	// Zero uses 2s. This does not change playback preparation deadlines.
	FileCheckTimeout           Duration `json:"fileCheckTimeout,omitempty"`
	CompatibilityVersion       string   `json:"compatibilityVersion,omitempty"`
	LatestCompatibilityVersion string   `json:"latestCompatibilityVersion,omitempty"`
	// TrackLatestVersion advertises the newest public PMS release instead of
	// the version Ether's responses were verified against. Plex apps enable
	// features by server version, so tracking can reach endpoints Ether lacks.
	TrackLatestVersion bool `json:"trackLatestVersion,omitempty"`
	// Token is the owner's plex.tv token from sign-in; the server token.
	Token                  string `json:"token"`
	ClientIdentifier       string `json:"clientIdentifier"` // X-Plex-Client-Identifier Ether uses towards plex.tv
	OwnerPlexID            int64  `json:"ownerPlexId"`
	OwnerUsername          string `json:"ownerUsername"`
	Claimed                bool   `json:"claimed"`
	ClaimedFromEnvironment bool   `json:"claimedFromEnvironment,omitempty"`
	// UsePlexMetadata serves cached Plex metadata-provider fields to Plex
	// apps when a title has a verified plex:// guid. On by default (nil);
	// the owner can turn it off.
	// Other frontends and the owner console keep TMDB. Viewer limits use
	// the safer (more mature) of the TMDB and Plex content ratings; Plex
	// apps still display Plex's own rating. Date-added stays the catalogue
	// release/air date.
	UsePlexMetadata *bool `json:"usePlexMetadata,omitempty"`
	// ShowUnwatchedEpisodeCounts defaults to on for existing configurations.
	ShowUnwatchedEpisodeCounts *bool `json:"showUnwatchedEpisodeCounts,omitempty"`
	DisableWebhooks            bool  `json:"disableWebhooks,omitempty"`
	// Remote access
	RemoteAccess bool     `json:"remoteAccess"`
	UseUPnP      bool     `json:"useUpnp"`
	PublicPort   int      `json:"publicPort"` // manual port forward; 0 = same as Server.Port
	PublicHost   string   `json:"publicHost"` // override detected WAN IP
	CustomURLs   []string `json:"customUrls"`
	// TLS certificate for *.plex.direct (or a self-signed fallback).
	CertFile          string `json:"certFile"`
	KeyFile           string `json:"keyFile"`
	CertHash          string `json:"certHash"`          // plex.direct subdomain hash
	SecureConnections string `json:"secureConnections"` // "required", "preferred", "disabled"
}

type Usenet struct {
	ReleaseHealth ReleaseHealth    `json:"releaseHealth"`
	Repair        Repair           `json:"repair"`
	Providers     []UsenetProvider `json:"providers"`
	// MinIdle is how many connections per primary (non-backfill) provider
	// are kept warm (dialled, authenticated, DATE-pinged) at all times so
	// Play never pays a cold handshake. 0 = default (2); negative = off
	// (connections are dialled lazily and expire when idle). A provider's
	// own MinIdle overrides this.
	MinIdle int `json:"minIdle"`
	// LoadMode says how the primary (non-backfill) providers share
	// requests. "" or UsenetLoadInOrder: strict priority order, a lower
	// provider only takes overflow (see usenet/spill.go). UsenetLoadBalanced:
	// every primary is one tier, so each request goes to the least busy one
	// and every account carries load. Backfill accounts are never balanced.
	LoadMode string `json:"loadMode,omitempty"`

	// Streaming download parallelism. These follow this node's network, not
	// the accounts, so they are node-local (see scope.go). Each fetch holds
	// one provider connection while it downloads one article, so a stream's
	// download speed is roughly fetches in flight times the speed of one
	// connection (typically 1-3 MB/s). Zero takes the built-in default;
	// changes apply live. See docs/user-guide.md, "Usenet streaming speed".

	// ReadAheadParallel is the least number of articles each playing stream
	// fetches at once just ahead of the viewer (0 = 8). Ether raises it on
	// its own when a high-bitrate title needs more, up to 64, and shares the
	// providers' connections fairly between streams. The buffer fill below
	// uses at most half of a stream's current read-ahead.
	ReadAheadParallel int `json:"readAheadParallel,omitempty"`
	// ReadParallel is how many articles one read waits on at once: the first
	// bytes of a play, a seek into a part not downloaded yet, and probing a
	// release (0 = 16).
	ReadParallel int `json:"readParallel,omitempty"`
	// PrefetchParallel is how many articles each stream fetches at once to
	// fill the playback buffer (cache.playbackReadAheadMinutes) and to warm
	// the opening of the next episode (0 = 4). Filling the buffer uses at
	// most half of the stream's current read-ahead (ReadAheadParallel, more
	// for a high bitrate, less when streams share few connections); warming
	// the next episode uses this value as is. Both yield to viewers' reads.
	PrefetchParallel int `json:"prefetchParallel,omitempty"`
	// PrefetchSharePercent is the share of each provider's connections that
	// buffer filling and other background downloads may hold at once
	// (0 = 25, otherwise 5 to 90). The rest stays free for viewers' reads.
	PrefetchSharePercent int `json:"prefetchSharePercent,omitempty"`
	// ServeArticlePrefix lets direct playback, WebDAV, and Arr streams return
	// the decoded start of the first article they read while the rest arrives,
	// before the article's CRC is checked (off by default). The rest of the
	// response and anything cached still wait for the check; if the checked
	// article differs from what was sent, the response is ended.
	ServeArticlePrefix bool `json:"serveArticlePrefix,omitempty"`
	// StagedHealth lets Play start after the first part of a release's
	// health check (off by default). The opening articles, the BODY probes,
	// the last article and a share of the spread sample are checked before
	// Play; the rest of the same sample is checked in the background, and a
	// release whose background check finds a missing article is marked
	// damaged exactly as a failed check would be. When the check's trust
	// (6 h) expired after a full pass, a smaller quick re-check gates Play
	// and the full sample again runs in the background. Playback waits for
	// the background verdict before a file can be played directly; a
	// session Ether transcodes may switch to another release mid-play.
	StagedHealth bool `json:"stagedHealth,omitempty"`
}

// Streaming parallelism defaults and bounds (Usenet.ReadAheadParallel,
// ReadParallel, PrefetchParallel, PrefetchSharePercent).
const (
	DefaultUsenetReadAheadParallel    = 8
	DefaultUsenetReadParallel         = 16
	DefaultUsenetPrefetchParallel     = 4
	DefaultUsenetPrefetchSharePercent = 25
	MaxUsenetReadAheadParallel        = 64
	MaxUsenetReadParallel             = 64
	MaxUsenetPrefetchParallel         = 32
	MinUsenetPrefetchSharePercent     = 5
	MaxUsenetPrefetchSharePercent     = 90
)

// StreamParallelism is the effective streaming parallelism: each zero (or
// negative) setting replaced by its default, each value clamped to its bound.
func (u Usenet) StreamParallelism() (readAhead, read, prefetch int) {
	pick := func(v, def, hi int) int {
		if v <= 0 {
			return def
		}
		return min(v, hi)
	}
	return pick(u.ReadAheadParallel, DefaultUsenetReadAheadParallel, MaxUsenetReadAheadParallel),
		pick(u.ReadParallel, DefaultUsenetReadParallel, MaxUsenetReadParallel),
		pick(u.PrefetchParallel, DefaultUsenetPrefetchParallel, MaxUsenetPrefetchParallel)
}

// WithoutStreamParallelism is u without the node-local streaming
// parallelism (ReadAheadParallel, ReadParallel, PrefetchParallel,
// PrefetchSharePercent). How fast a node downloads changes neither which
// sources suit a title nor the policy cluster nodes share, so policy stamps
// and comparisons use this view.
func (u Usenet) WithoutStreamParallelism() Usenet {
	u.ReadAheadParallel, u.ReadParallel, u.PrefetchParallel, u.PrefetchSharePercent = 0, 0, 0, 0
	return u
}

// PrefetchFraction is PrefetchSharePercent as a fraction of 1 (default 0.25).
func (u Usenet) PrefetchFraction() float64 {
	p := u.PrefetchSharePercent
	if p <= 0 {
		p = DefaultUsenetPrefetchSharePercent
	}
	return float64(min(max(p, MinUsenetPrefetchSharePercent), MaxUsenetPrefetchSharePercent)) / 100
}

// Usenet.LoadMode values.
const (
	UsenetLoadInOrder  = "inOrder"
	UsenetLoadBalanced = "balanced"
)

// Balanced reports whether the primaries share load (LoadMode "balanced").
func (u Usenet) Balanced() bool { return u.LoadMode == UsenetLoadBalanced }

// Repair bounds opportunistic PAR2 reconstruction. Disabled until the owner
// opts in; the live benchmark enables it explicitly without editing config.
type Repair struct {
	AdaptiveSummaries bool     `json:"adaptiveSummaries"`
	Enabled           bool     `json:"enabled"`
	WholeSlices       bool     `json:"wholeSlices,omitempty"`
	SummaryRows       int      `json:"summaryRows"`
	MaxDownloadBytes  int64    `json:"maxDownloadBytes"`
	LiveWait          Duration `json:"liveWait"`
	AheadWait         Duration `json:"aheadWait"`
}

type UsenetProvider struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Host        string `json:"host"`
	Port        int    `json:"port"`
	TLS         bool   `json:"tls"`
	Username    string `json:"username"`
	Password    string `json:"password"`
	Connections int    `json:"connections"`
	// Priority: lower is tried first.
	Priority int  `json:"priority"`
	Backfill bool `json:"backfill"` // reserved for misses and throughput escalation
	Metered  bool `json:"metered"`  // throughput escalation only at critical runway
	Enabled  bool `json:"enabled"`
	// MinIdle overrides Usenet.MinIdle for this provider: 0 = inherit the
	// global setting, positive = that many warm connections, negative =
	// no warm floor for this provider. Backfill providers are never kept
	// warm regardless.
	MinIdle int `json:"minIdle,omitempty"`
	// Backbone names the article store this account shares with others
	// (for example "omicron" for Newshosting and its resellers). When one
	// account on a backbone answers "no such article", the others on it
	// are counted as having answered the same and are not asked. Case and
	// surrounding spaces are ignored; empty = the account's own store.
	Backbone string `json:"backbone,omitempty"`
}

type Indexer struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	URL        string `json:"url"` // base URL; /api is appended
	APIKey     string `json:"apiKey"`
	DailyLimit int    `json:"dailyLimit"` // optional cap on searches, caps and grabs per UTC day; 0 = automatic service limits
	// UnlimitedDailyLimit disables local daily API limit and AssumedDailyLimit
	// background/speculative throttling for this indexer (remote 429 Retry-After
	// pauses are still respected).
	UnlimitedDailyLimit bool `json:"unlimitedDailyLimit,omitempty"`
	DailyGrabs          int  `json:"dailyGrabs"` // optional personal NZB cap per UTC day; 0 = automatic service limits
	Priority            int  `json:"priority"`
	Enabled             bool `json:"enabled"`
	// Categories override; empty uses Newznab defaults (2000 movies, 5000 TV).
	MovieCategories []int            `json:"movieCategories"`
	TVCategories    []int            `json:"tvCategories"`
	KindCategories  map[string][]int `json:"kindCategories,omitempty"`
	// Protocol is "usenet" (Newznab, the default when empty) or "torrent"
	// (Torznab; results stream through a debrid provider).
	Protocol string `json:"protocol,omitempty"`
	// Kind selects how the indexer is searched: "" or IndexerKindNewznab
	// for a Newznab/Torznab API at URL, IndexerKindCardigann for a built-in
	// site run from an owner-installed definition, IndexerKindStremio for a
	// Stremio stream add-on (Torrentio and the like). For a built-in site URL
	// is the site address and Protocol follows the definition; for an
	// add-on URL is its install link and results are torrents.
	Kind string `json:"kind,omitempty"`
	// UseAddonOrder keeps a Stremio add-on's own result order among its
	// releases instead of re-ranking them with the quality profile. Hard
	// compatibility, language, reject and health rules still apply; indexer
	// priority orders this source relative to other sources. Valid only when
	// Kind is IndexerKindStremio.
	UseAddonOrder bool `json:"useAddonOrder,omitempty"`
	// Plugin is the installed plugin an IndexerKindAddon row searches. Such
	// rows exist only in the running search manager, never in config.
	Plugin string `json:"plugin,omitempty"`
	// OwnLibrary limits a generated plugin row to category searches from its library.
	OwnLibrary bool `json:"-"`
	// Definition is the installed definition id of a built-in site.
	Definition string `json:"definition,omitempty"`
	// Settings are the definition's setting values by name.
	Settings map[string]string `json:"settings,omitempty"`
	// Language is the owner's Release language for this indexer: the audio
	// language of the releases it returns, as a BCP 47 tag ("pt-BR"). It is
	// evidence for a bare DUAL/MULTI whose name names no dub; an explicit
	// language in a release name always wins. For a built-in site it
	// overrides the definition's own `language` when set; for
	// Newznab/Torznab/Prowlarr/Zilean, which declare none, it is the only
	// source. Empty leaves the definition's language in force (additive).
	Language string `json:"language,omitempty"`
	// SecretSettings are the definition's password-type settings. They are
	// sealed at rest and redacted in API responses like API keys.
	SecretSettings map[string]string `json:"secretSettings,omitempty"`
	// ProwlarrImport is what the last Prowlarr sync wrote into the fields
	// the owner may also edit. A later sync updates a field only while it
	// still holds that value, so owner edits survive syncs. Nil for
	// indexers not imported from Prowlarr.
	ProwlarrImport *IndexerImport `json:"prowlarrImport,omitempty"`
	// ProwlarrTagStopped records an automatic stop independently of the
	// previous import, which may be unknown for a legacy indexer.
	ProwlarrTagStopped bool `json:"prowlarrTagStopped,omitempty"`
	// TimeoutSeconds overrides the per-request HTTP timeout in seconds;
	// 0 uses the default (30s, or 60s for Prowlarr-proxied indexers).
	// Clamped to MaxIndexerTimeoutSeconds to prevent duration overflow.
	TimeoutSeconds int `json:"timeoutSeconds,omitempty"`
}

// PluginIndexer is where one installed plugin's release source sits in the
// indexer search order. The plugin is the source's configuration; this
// entry only records its place, so Indexers stays the owner's own rows.
type PluginIndexer struct {
	Plugin   string `json:"plugin"`
	Priority int    `json:"priority"`
}

// UnplacedPluginPriority is the priority of a plugin source the owner never
// placed: after every owner row and placed plugin, in plugin name order.
// It is how plugin sources were always searched, so an upgrade with no
// placements searches exactly as before.
const UnplacedPluginPriority = 1 << 20

// PluginIndexerPrefix starts the indexer id of a plugin source row.
const PluginIndexerPrefix = "plugin:"

// PluginIndexerID is the indexer id of an installed plugin's source row.
func PluginIndexerID(plugin string) string { return PluginIndexerPrefix + plugin }

// PluginIndexerPriority is the search priority of a plugin's source row.
func (c Config) PluginIndexerPriority(plugin string) (int, bool) {
	for _, p := range c.PluginIndexers {
		if p.Plugin == plugin {
			return p.Priority, true
		}
	}
	return UnplacedPluginPriority, false
}

// MaxIndexerTimeoutSeconds caps per-indexer TimeoutSeconds so a very large
// value cannot overflow time.Duration to zero and disable request deadlines.
const MaxIndexerTimeoutSeconds = 300

// IndexerTimeoutProblem checks a per-indexer request timeout in seconds. 0
// (or unset) means automatic; otherwise it must be 1 to
// MaxIndexerTimeoutSeconds. The console, API and the mounted sources file
// share this check.
func IndexerTimeoutProblem(sec int) string {
	if sec < 0 || sec > MaxIndexerTimeoutSeconds {
		return fmt.Sprintf("must be between 0 and %d", MaxIndexerTimeoutSeconds)
	}
	return ""
}

// IndexerImport is one Prowlarr sync's values for an imported indexer.
type IndexerImport struct {
	// ConnectionKey means the imported gateway uses the Prowlarr connection
	// key. The import never copies an environment credential into this row.
	ConnectionKey       bool `json:"connectionKey,omitempty"`
	DailyLimit          int  `json:"dailyLimit"`
	UnlimitedDailyLimit bool `json:"unlimitedDailyLimit,omitempty"`
	DailyGrabs          int  `json:"dailyGrabs"`
	Priority            int  `json:"priority"`
	Enabled             bool `json:"enabled"`
	// CategoriesKnown distinguishes older imports from a sync with empty lists.
	CategoriesKnown bool  `json:"categoriesKnown,omitempty"`
	MovieCategories []int `json:"movieCategories,omitempty"`
	TVCategories    []int `json:"tvCategories,omitempty"`
}

// Indexer kinds (Indexer.Kind).
const (
	IndexerKindNewznab   = "newznab"
	IndexerKindCardigann = "cardigann"
	IndexerKindStremio   = "stremio"
	// IndexerKindZilean is a self-hosted Zilean (DMM hash index) whose
	// Torznab API is searched like any other torrent indexer; URL is the
	// Zilean base URL, not its Torznab endpoint.
	IndexerKindZilean = "zilean"
	// IndexerKindAddon is an installed plugin's streams (an Ether source
	// plugin or a Stremio add-on installed from Plugins), searched like an
	// indexer. Rows of this kind are made at run time, never saved.
	IndexerKindAddon = "addon"
)

// IsTorrent reports whether the indexer's results are torrents (Torznab,
// a Stremio add-on or a Zilean hash index).
func (ix Indexer) IsTorrent() bool {
	return ix.Protocol == "torrent" || ix.IsStremio() || ix.IsZilean() || ix.IsAddon()
}

// IsProwlarr recognizes current and legacy Prowlarr imports.
func (ix Indexer) IsProwlarr() bool {
	return ix.ProwlarrImport != nil || strings.HasPrefix(ix.ID, "prowlarr-")
}

// EffectiveIndexers applies integration availability without altering stored rows.
func (c Config) EffectiveIndexers() []Indexer {
	indexers := append([]Indexer(nil), c.Indexers...)
	if c.Prowlarr.Disabled {
		for i := range indexers {
			if indexers[i].IsProwlarr() {
				indexers[i].Enabled = false
			}
		}
	}
	return indexers
}

// IsStremio reports whether the indexer is a Stremio stream add-on.
func (ix Indexer) IsStremio() bool { return ix.Kind == IndexerKindStremio }

// IsZilean reports whether the indexer is a self-hosted Zilean instance.
func (ix Indexer) IsZilean() bool { return ix.Kind == IndexerKindZilean }

// IsBuiltin reports whether the indexer is a built-in site.
func (ix Indexer) IsBuiltin() bool { return ix.Kind == IndexerKindCardigann }

// IsAddon reports whether the indexer is an installed add-on's streams.
func (ix Indexer) IsAddon() bool { return ix.Kind == IndexerKindAddon }

// UsesBackend reports whether the indexer is searched through a backend
// rather than the Newznab API: a built-in site, a Stremio add-on or a
// plugin's streams.
func (ix Indexer) UsesBackend() bool { return ix.IsBuiltin() || ix.IsStremio() || ix.IsAddon() }

type Cache struct {
	NASShare string `json:"nasShare,omitempty"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`

	MemoryBytes int64  `json:"memoryBytes,omitempty"` // optional in-process playback retention
	Storage     string `json:"storage,omitempty"`     // local (default) or shared; restart required

	PreloadEnabled         bool   `json:"preloadEnabled,omitempty"`
	PreloadBudgetBytes     int64  `json:"preloadBudgetBytes,omitempty"`
	PreloadMaxTitles       int    `json:"preloadMaxTitles,omitempty"` // shelf cap for smart; per-pass cap for popular and recent
	PreloadRateMiB         int    `json:"preloadRateMiB,omitempty"`
	PreloadDuringPlayback  bool   `json:"preloadDuringPlayback,omitempty"`
	PreloadMinFreeBytes    int64  `json:"preloadMinFreeBytes,omitempty"`
	PreloadSource          string `json:"preloadSource,omitempty"`          // smart (household only, default), popular, recent
	PreloadContent         string `json:"preloadContent,omitempty"`         // mixed (default), movies, tv
	PreloadHouseholdWeight *int   `json:"preloadHouseholdWeight,omitempty"` // 0–100; nil = 65
	PreloadHouseholdScope  string `json:"preloadHouseholdScope,omitempty"`  // home (default), all, viewers
	// PreloadHouseholdViewers are the viewer IDs the shelf learns from when
	// PreloadHouseholdScope is "viewers".
	PreloadHouseholdViewers []int64 `json:"preloadHouseholdViewers,omitempty"`
	PreloadEpisodesAhead    int     `json:"preloadEpisodesAhead,omitempty"` // per-show shelf window; 0 = 3
	PreloadHistoryDays      int     `json:"preloadHistoryDays,omitempty"`   // 0 = 90

	// Mode: empty/demand retains fetched bytes; adaptive favours replayed titles;
	// off bypasses persistent media writes. Zero budget remains unlimited.
	Mode               string `json:"mode,omitempty"`
	RetentionDays      int    `json:"retentionDays,omitempty"`
	ReplayBoostHours   int    `json:"replayBoostHours,omitempty"`
	DisableSpeculation bool   `json:"disableSpeculation,omitempty"`
	// SpeculativeWarming off limits automatic warming to recent viewing, watchlist events and owner pins.
	SpeculativeWarming string           `json:"speculativeWarming,omitempty"`
	KeepWarmTitles     []core.RatingKey `json:"keepWarmTitles,omitempty"`
	DetailWarmup       string           `json:"detailWarmup,omitempty"` // empty/on or off
	DetailBytes        int64            `json:"detailBytes,omitempty"`  // zero warms about 25s of source media, capped at 256 MiB
	// PlaybackReadAheadMinutes is how many minutes of the title being played
	// Usenet streaming keeps downloaded to the cache ahead of the viewer:
	// 0 is off, nil is DefaultPlaybackReadAheadMinutes.
	PlaybackReadAheadMinutes *int `json:"playbackReadAheadMinutes,omitempty"`

	Dir         string `json:"dir"`
	BudgetBytes int64  `json:"budgetBytes"`
	// LibraryBudgetBytes bounds the release library (kept NZBs and torrent
	// records, internal/vault). Zero means no limit; when set, releases
	// never replayed leave first.
	LibraryBudgetBytes int64 `json:"libraryBudgetBytes,omitempty"`
	// Prefetch
	PrefetchNextEpisode bool    `json:"prefetchNextEpisode"`
	PrefetchBytes       int64   `json:"prefetchBytes"` // opening bytes pulled ahead
	KeepInProgressWarm  bool    `json:"keepInProgressWarm"`
	NextEpisodeAt       float64 `json:"nextEpisodeAt"` // fraction of current episode, e.g. 0.8
	// InProgressPinMaxAge: an in-progress title nobody has watched for this
	// long stops pinning its release in the cache (0 = default 30 days).
	InProgressPinMaxAge Duration `json:"inProgressPinMaxAge,omitempty"`
	// InProgressPinPercent caps the share of BudgetBytes that in-progress
	// pins may hold; the least recently watched titles lose their pin first
	// (0 = default 50, max 100).
	InProgressPinPercent int `json:"inProgressPinPercent,omitempty"`
}

// CataloguePreload reports whether the owner opted into catalogue titles.
func (c Cache) CataloguePreload() bool {
	return c.PreloadSource == "popular" || c.PreloadSource == "recent"
}

type Catalog struct {
	// ShowUpcomingEpisodes adds metadata-only scheduled episodes to airing seasons.
	ShowUpcomingEpisodes bool `json:"showUpcomingEpisodes"`
	ShowUpcomingMovies   bool `json:"showUpcomingMovies"`
	// ReleaseMode and HomeReleaseOffsetDays are derived from availability, never independent persisted settings.
	ReleaseMode           string `json:"-"`
	HomeReleaseOffsetDays int    `json:"-"`
	// HideFranchiseCollections hides automatic TMDB groups from Plex's
	// Collections tab. The zero value preserves existing libraries.
	HideFranchiseCollections bool `json:"hideFranchiseCollections"`
	// VisibilityDefault is what a title does when no exclusion rule matches:
	// "show" or "hide". Empty means show, which keeps saved exclusion lists
	// (hide rules, first match) identical to the previous OR of groups.
	VisibilityDefault string                  `json:"visibilityDefault,omitempty"`
	Exclusions        []core.LibraryExclusion `json:"exclusions,omitempty"`
	TVDBKey           string                  `json:"tvdbKey"`
	TMDBKey           string                  `json:"tmdbKey"`      // owner override
	TMDBDisabled      bool                    `json:"tmdbDisabled"` // explicit opt-out, including the bundled key
	TVDBDisabled      bool                    `json:"tvdbDisabled,omitempty"`
	FanartKey         string                  `json:"fanartKey,omitempty"`
	FanartDisabled    bool                    `json:"fanartDisabled,omitempty"`
	// TVDBBuiltIn records that the owner turned TheTVDB on with the key Ether
	// ships. A build's key only makes TheTVDB available: it never turns the
	// source on, so it never changes a server's provider or episode order.
	TVDBBuiltIn     bool     `json:"tvdbBuiltIn,omitempty"`
	Language        string   `json:"language"` // TMDB language, e.g. "en-US"
	Region          string   `json:"region"`
	MinPopularity   float64  `json:"minPopularity"`
	MinVotes        int      `json:"minVotes"`
	IncludeAdult    bool     `json:"includeAdult"`
	RefreshInterval Duration `json:"refreshInterval"`
}

// The library's floor when the owner turns "Hide obscure titles" off
// (0/0): every title with a real audience is listed, and every other
// TMDB title is still found by search (the long-tail index).
const (
	OffFloorPopularity = 2.5
	OffFloorVotes      = 10
)

// Bars is the browse bar the catalogue applies: the owner's own, or the
// Off floor for a saved 0/0. No setting lists every TMDB title.
func (c Catalog) Bars() (minPopularity float64, minVotes int) {
	if c.MinPopularity <= 0 && c.MinVotes <= 0 {
		return OffFloorPopularity, OffFloorVotes
	}
	return c.MinPopularity, c.MinVotes
}

type Resolver struct {
	SearchAllOnTitleOpen bool `json:"searchAllOnTitleOpen,omitempty"`
	// HardSubtitles is empty (prefer clean), exclude, or allow.
	HardSubtitles   string `json:"hardSubtitles,omitempty"`
	HealthRace      int    `json:"healthRace"`      // 0 = ranked checks; >0 = first healthy of bounded concurrent candidates
	OptimisticStart bool   `json:"optimisticStart"` // return top NZB before background health check
	// CustomFormats are the custom format definitions profiles score
	// (QualityProfile.CustomFormatScores).
	CustomFormats      []core.CustomFormat `json:"customFormats,omitempty"`
	HealthSamples      int                 `json:"healthSamples"`
	SearchCacheTTL     Duration            `json:"searchCacheTtl"`
	UnavailableCooloff Duration            `json:"unavailableCooloff"` // hide titles with no release this long
	MaxCandidates      int                 `json:"maxCandidates"`
	// SameQualityAlternatives is how many other releases of the same cut,
	// resolution and HDR type a detail page lists after Auto as Play
	// Versions (0 = none, at most 5; default 1).
	SameQualityAlternatives int `json:"sameQualityAlternatives"`
	// OneVersionPerResolution replaces the extra menu choices with one per tier.
	OneVersionPerResolution bool `json:"oneVersionPerResolution"`
	// AlternativesPerResolution distributes the alternative count across
	// available resolutions while retaining Auto and the shared menu cap.
	AlternativesPerResolution bool `json:"alternativesPerResolution,omitempty"`
	// AlternativesPerSource offers a Remux, a Blu-ray encode and a WEB
	// release at every resolution in Play Version (higher resolutions first
	// when they do not all fit), so a lighter WEB-DL still shows beside a
	// tier full of remuxes. It is SourceVersions with every cell "offer";
	// an explicit SourceVersions replaces it. Auto is unchanged.
	AlternativesPerSource bool `json:"alternativesPerSource,omitempty"`
	// SourceVersions chooses, per resolution, whether Play Version offers,
	// requires or leaves out a Remux, a Blu-ray encode and a WEB release.
	// Nil falls back to AlternativesPerSource (SourceVersionPlan). Auto is
	// unchanged either way.
	SourceVersions *SourceVersions `json:"sourceVersions,omitempty"`
	// LanguageVersions adds, after Auto, the best release for each of the
	// viewer's other audio languages (at most three), ranked by the same
	// profile rules. Off by default; Auto is unchanged either way.
	LanguageVersions bool `json:"languageVersions,omitempty"`
	// PreferDirectVersions controls how Auto weighs a device's ability to copy video.
	PreferDirectVersions string `json:"preferDirectVersions,omitempty"` // off, prefer (default), strong, only
	// OfferHigherVersions lets Play Version list releases taller than the
	// profile ceiling (a 4K copy on a 1080p profile). Off, the default,
	// keeps that ceiling: height, HDR policy and size limits.
	OfferHigherVersions bool     `json:"offerHigherVersions"`
	BlockedGroups       []string `json:"blockedGroups"`
	BlockedTerms        []string `json:"blockedTerms"`
	// SourcePreference orders releases of equivalent quality by source:
	// "auto" (or empty) puts the source that measurably starts faster
	// first, and cached debrid first for popular titles until both
	// sources have measurements. "usenet", "debrid" and "iptv" prefer
	// their respective sources on a tie.
	// Quality is never traded for speed (see resolver/routing.go).
	SourcePreference string `json:"sourcePreference,omitempty"`
	// SourceAlwaysFirst makes the preferred source an override rather than
	// a tie-break. Needs "usenet" or "debrid".
	//   - "usenet" (Always Usenet): only Usenet releases, and local files
	//     on Auto, are used. Other sources are never tried, and owner pins
	//     and saved version choices on them are skipped.
	//   - "debrid" (Always cached debrid): every known-cached debrid
	//     release goes before the rest, even when another release is
	//     better or fits better. The other releases stay as fallbacks.
	SourceAlwaysFirst bool `json:"sourceAlwaysFirst,omitempty"`
	// SourceScoreMargin is how far below the leader's score a release of
	// the same quality tier may be and still be moved first for its
	// source (0 = 25).
	SourceScoreMargin float64 `json:"sourceScoreMargin,omitempty"`
	// OpenOnDemandAddonStreams lets a client's file-availability check on a
	// detail page open on-demand add-on stream links within its existing
	// timeout and concurrency limits. Opening such a link can make the
	// add-on fetch, import or download the release. It applies only to that
	// one check: warm-ups, prefetch, discovery and idle background work keep
	// refusing. Off by default, which leaves behaviour unchanged; when off,
	// an undecided check never hides Play.
	OpenOnDemandAddonStreams bool `json:"openOnDemandAddonStreams,omitempty"`
}

type Quality struct {
	// Profiles say how to rank releases. A profile does nothing until a
	// rule or a default uses it.
	Profiles []core.QualityProfile `json:"profiles"`
	// Rules is the one ordered list that decides who gets which profile:
	// the first matching rule that names a profile picks it, and every
	// matching rule's limits apply (the strictest wins).
	Rules []QualityRule `json:"rules"`
	// Default is the profile when no rule names one; DefaultAway is the
	// one for viewers away from home, "" = same as Default.
	Default           string        `json:"default"`
	DefaultAway       string        `json:"defaultAway,omitempty"`
	DefaultLimits     QualityLimits `json:"defaultLimits,omitzero"`
	DefaultAwayLimits QualityLimits `json:"defaultAwayLimits,omitzero"`
	// Databases are the owner's custom Profilarr-format databases.
	Databases []ProfileDatabase `json:"databases,omitempty"`
	Sync      QualitySync       `json:"sync,omitempty"`
	// MigratedRules marks the one-time move of the v0.3.20 mapping
	// (per-media defaults, library profiles, remote and viewer caps) into
	// rules as done, so cluster peers do not repeat it.
	MigratedRules  int `json:"migratedRules,omitempty"`
	FormatDefaults int `json:"formatDefaults,omitempty"`
	// RulesMigration is the v0.3.20 mapping config load could not finish
	// alone (it needs the libraries and viewers); the app applies it once
	// at startup and clears it. Delete with the migration.
	RulesMigration *RulesMigration `json:"rulesMigration,omitempty"`
	// MigrationNote records the one-time upgrade notice and its dismissal.
	MigrationNote *QualityMigrationNote `json:"migrationNote,omitempty"`
	// RulesMigrationNote supports consoles from earlier release candidates.
	RulesMigrationNote bool `json:"rulesMigrationNote,omitempty"`
}

// QualityLimits can only lower playback capabilities. Zero values leave
// the corresponding capability alone.
type QualityLimits struct {
	MaxHeight      int  `json:"maxHeight,omitempty"`
	MaxBitrateKbps int  `json:"maxBitrateKbps,omitempty"`
	StereoAudio    bool `json:"stereoAudio,omitempty"`
}

func (l QualityLimits) HasLimits() bool {
	return l.MaxHeight > 0 || l.MaxBitrateKbps > 0 || l.StereoAudio
}

type QualityMigrationNote struct {
	At        time.Time `json:"at"`
	Dismissed bool      `json:"dismissed"`
}

type QualityRuleOrigin struct {
	Kind string `json:"kind"`
	Name string `json:"name,omitempty"`
	// Reason says why the upgrade had to shape the rule this way, when it
	// is not plain from Kind: OriginAwayByKind, OriginAwayDefaultWins.
	Reason string `json:"reason,omitempty"`
}

// Reasons an upgraded rule carries in QualityRuleOrigin.Reason.
const (
	// OriginAwayByKind: movies and TV shows had different away profiles in
	// 0.3.20, which the one "Everyone else, away" fallback cannot say, so
	// the away profile stays a Where: Away rule per kind.
	OriginAwayByKind = "awayByKind"
	// OriginAwayDefaultWins: 0.3.20 ranked the away profile above library
	// profiles, so the library rule applies at home and away plays take
	// "Everyone else, away".
	OriginAwayDefaultWins = "awayDefaultWins"
)

// QualitySync keeps imported profiles and their format definitions aligned
// with their source guide on a cadence.
type QualitySync struct {
	Enabled   bool      `json:"enabled"`
	Interval  Duration  `json:"interval,omitempty"` // default 24h
	LastRun   time.Time `json:"lastRun,omitempty"`
	LastError string    `json:"lastError,omitempty"`
}

// Rule conditions.
const (
	WhereHome = "home"
	WhereAway = "away"

	KindMovie   = "movie"
	KindEpisode = "episode"
)

// QualityRule is one row of the ordered rule list. Every condition is
// optional: an empty list means any, and Except inverts its list.
type QualityRule struct {
	ID   string             `json:"id"`             // stable; assigned by the server
	Name string             `json:"name,omitempty"` // optional; otherwise the console shows a summary
	From *QualityRuleOrigin `json:"from,omitempty"`

	Libraries       []int64       `json:"libraries,omitempty"`
	ExceptLibraries bool          `json:"exceptLibraries,omitempty"`
	Viewers         []int64       `json:"viewers,omitempty"`
	ExceptViewers   bool          `json:"exceptViewers,omitempty"`
	Devices         []DeviceMatch `json:"devices,omitempty"`
	ExceptDevices   bool          `json:"exceptDevices,omitempty"`
	Where           string        `json:"where,omitempty"` // "" | "home" | "away"
	Kind            string        `json:"kind,omitempty"`  // "" | "movie" | "episode"

	Profile        string `json:"profile,omitempty"`        // "" = no change (limits only)
	MaxHeight      int    `json:"maxHeight,omitempty"`      // lowers only
	MaxBitrateKbps int    `json:"maxBitrateKbps,omitempty"` // lowers only
	StereoAudio    bool   `json:"stereoAudio,omitempty"`
}

// HasLimits reports whether the rule sets any limit.
func (r QualityRule) HasLimits() bool {
	return r.Limits().HasLimits()
}

func (r QualityRule) Limits() QualityLimits {
	return QualityLimits{MaxHeight: r.MaxHeight, MaxBitrateKbps: r.MaxBitrateKbps, StereoAudio: r.StereoAudio}
}

// DeviceMatch is one device condition; exactly one of Group, Type, App,
// Client and Contains is set. The values are the opaque ids GET
// /api/quality/devices returns.
type DeviceMatch struct {
	Group    string `json:"group,omitempty"`    // "tv" | "mobile" | "computer"
	Type     string `json:"type,omitempty"`     // registry device name: "Apple TV"
	App      string `json:"app,omitempty"`      // "<protocol>:<registry app name>"
	Client   string `json:"client,omitempty"`   // one exact device's client identifier
	Contains string `json:"contains,omitempty"` // product or platform contains (migration, power users)
	Label    string `json:"label,omitempty"`    // name shown to the owner, captured when picked
}

// Field returns the one set field and its value.
func (d DeviceMatch) Field() (string, string) {
	switch {
	case d.Group != "":
		return "group", d.Group
	case d.Type != "":
		return "type", d.Type
	case d.App != "":
		return "app", d.App
	case d.Client != "":
		return "client", d.Client
	case d.Contains != "":
		return "contains", d.Contains
	}
	return "", ""
}

// ProfileDatabase is a custom Profilarr-format Git database.
type ProfileDatabase struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Repo   string `json:"repo"`             // https://github.com/<owner>/<repo>
	Branch string `json:"branch,omitempty"` // default "v2"
}

// ClientCompatibility stores owner edits of the capability registry.
// An empty list means the embedded defaults. A client declaration still wins.
type ClientCompatibility struct {
	Overrides []core.ClientCapabilityOverride `json:"overrides"`
}

type Transcode struct {
	videoEncodeBlocked bool

	RTXVideo RTXVideo `json:"rtxVideo"`

	SeekPreviews        bool   `json:"seekPreviews"`
	PlexMediaDir        string `json:"plexMediaDir"`     // a Plex server's Media folder; local files use the previews stored there
	VideoTranscoding    string `json:"videoTranscoding"` // "on" (default) or "off" (movies and shows only; Live TV is unaffected)
	FFmpegPath          string `json:"ffmpegPath"`       // empty = bundled, then PATH
	FFprobePath         string `json:"ffprobePath"`
	HWAccel             string `json:"hwAccel"` // "auto", "none", "videotoolbox", "nvenc", "qsv", "vaapi", "amf"
	VAAPIDevice         string `json:"vaapiDevice"`
	TempDir             string `json:"tempDir"`
	PauseReleaseMinutes int    `json:"pauseReleaseMinutes"` // 0 uses the 15-minute default
	MaxTranscodes       int    `json:"maxTranscodes"`       // AutomaticTranscodes, 0 for no limit, or the owner's number
	// AutomaticLimitMigrated records that the former default of 2 became
	// automatic once, so a 2 saved later is the owner's own.
	AutomaticLimitMigrated bool `json:"automaticLimitMigrated,omitempty"`
	// AcceptRemoteTranscodes opts this full-server node into serving video
	// transcodes for other cluster nodes when a working hardware encoder is available.
	AcceptRemoteTranscodes bool `json:"acceptRemoteTranscodes,omitempty"`
	RemoteMaxBitrateKbps   int  `json:"remoteMaxBitrateKbps"`
	RemoteUploadBudgetKbps int  `json:"remoteUploadBudgetKbps"`

	// Adaptive HLS engine (additive). Numeric zero values select the
	// transcode package defaults; see Defaults for the shipped values.
	FastStart          bool     `json:"fastStart"`          // short, quick opening segments
	FastStartSegments  int      `json:"fastStartSegments"`  // opening segments in the ramp (default 2)
	FastStartSegment   Duration `json:"fastStartSegment"`   // ramp segment length (default 2s)
	FastStartMaxHeight int      `json:"fastStartMaxHeight"` // ramp encode height cap (default 720)
	ABRLadder          bool     `json:"abrLadder"`          // multi-rung master playlist / MPD
	ABRLadderUnderCopy bool     `json:"abrLadderUnderCopy"` // soft encode rungs under Direct Stream / video-copy (default on; set false to disable)
	VBVReservoir       bool     `json:"vbvReservoir"`       // constant-quality + generous VBV for capped transcodes
	VBVBufferSeconds   int      `json:"vbvBufferSeconds"`   // VBV buffer depth in seconds of maxrate (default 8)
	// ThrottleSeconds is how far ahead of the player ffmpeg may run before it
	// is paused, for every app (non-live streams; 16–600 seconds). 0 keeps the
	// built-in distances: 16 seconds when the video is re-encoded, two minutes
	// when it is copied.
	ThrottleSeconds    int  `json:"throttleSeconds"`
	SpikeGovernor      bool `json:"spikeGovernor"`      // clamp VBR spikes in copy streams to measured goodput
	SpikeMarginPercent int  `json:"spikeMarginPercent"` // spike threshold over goodput, percent (default 125)
}

// VideoTranscodingOff reports whether video re-encoding is disabled for movies
// and shows. Empty or "on" leaves video transcoding enabled.
// VideoEncodeBlocked reports the operator restriction, including live input.
func (t Transcode) VideoEncodeBlocked() bool { return t.videoEncodeBlocked }

func (t Transcode) VideoTranscodingOff() bool {
	return t.VideoTranscoding == "off"
}

// Downloads controls Plex offline downloads (allowSync + the Download
// Queue API). A download resolves a compact mobile-native release and
// remuxes it (stream copy) to a temporary MP4; nothing is stored
// permanently. Enabled by default for the owner: it is bounded by the
// disk budget, the concurrency caps and the normal stream limits, and
// the owner can turn it off entirely here.
type Downloads struct {
	Enabled bool `json:"enabled"`
	// AllowFriends lets shared (non-owner) users download. Off by
	// default, matching PMS sharing where sync is a separate grant; an
	// AccessPolicy AllowDownloads decision overrides this per user.
	AllowFriends bool `json:"allowFriends"`
	// MaxConcurrent bounds simultaneous remuxes server-wide (default 2),
	// MaxConcurrentPerUser per viewer (default 1).
	MaxConcurrent        int `json:"maxConcurrent"`
	MaxConcurrentPerUser int `json:"maxConcurrentPerUser"`
	// DiskBudgetBytes bounds the temporary remuxed files on disk at any
	// time (default 20 GiB). 0 uses the default.
	DiskBudgetBytes int64 `json:"diskBudgetBytes"`
	// Expiry is how long a finished download stays fetchable before its
	// temp file is deleted (default 24h).
	Expiry Duration `json:"expiry"`
	// MaxHeight caps the download profile's resolution (default 1080).
	MaxHeight int `json:"maxHeight"`
	// The default download limit for every non-owner viewer; a viewer's own
	// policy can replace it. LimitUnit is "" (no limit), "titles" or "gb";
	// LimitPeriod is "day" (default) or "month".
	LimitUnit   string `json:"limitUnit"`
	LimitAmount int    `json:"limitAmount"`
	LimitPeriod string `json:"limitPeriod"`
	// NoTranscode makes every viewer's downloads come only from a release
	// that needs no video re-encode; a viewer's policy can also set it.
	NoTranscode bool `json:"noTranscode"`
}

// PlexServers controls watch sync with owner-run servers; server credentials and
// viewer mappings remain stored while disabled.
type PlexServers struct {
	Enabled bool `json:"enabled"`
}

type Simkl struct {
	Enabled      bool   `json:"enabled"`
	ClientID     string `json:"clientId"`
	ClientSecret string `json:"clientSecret"`
}

// MDBList syncs watch history per viewer. Unlike Trakt/Simkl there is no app
// registration: each viewer pastes a personal API key from MDBList
// Preferences, so the section only carries the on/off switch.
type MDBList struct {
	Enabled bool `json:"enabled"`
}

type Trakt struct {
	Enabled      bool   `json:"enabled"`
	ClientID     string `json:"clientId"`
	ClientSecret string `json:"clientSecret"`
}

type OpenSubtitles struct {
	// AutomaticPreferred is opt-in; only authenticated actual playing may fetch.
	AutomaticPreferred bool   `json:"automaticPreferred"`
	Enabled            bool   `json:"enabled"`
	APIKey             string `json:"apiKey"`
	Username           string `json:"username"`
	Password           string `json:"password"`
}

// SubDL is the owner's SubDL subtitle account. Its free API key is enough
// to search and download; the download quota is per key (paid) or per IP
// (anonymous, 300/day).
type SubDL struct {
	Enabled bool   `json:"enabled"`
	APIKey  string `json:"apiKey"`
}

// SubSource is the owner's SubSource (subsource.net) subtitle account.
// Authenticated with the X-API-Key header against api.subsource.net/api/v1.
type SubSource struct {
	Enabled bool   `json:"enabled"`
	APIKey  string `json:"apiKey"`
}

// Napisy24 provides Polish subtitles through its public title search.
type Napisy24 struct {
	Enabled bool `json:"enabled"`
}

// NapiProjekt is the NapiProjekt (napiprojekt.pl) provider of Polish subtitles,
// looked up by the MD5 of a file's first 10 MiB. It needs no account.
type NapiProjekt struct {
	Enabled bool `json:"enabled"`
}

// Subtitle provider kinds (SubtitleProvider.Kind). An installed add-on's
// subtitles are kind "plugin:<id>/subtitles".
const (
	SubtitleProviderOpenSubtitles = "opensubtitles"
	// SubtitleProviderSubDL is the SubDL (subdl.com) subtitle provider.
	SubtitleProviderSubDL = "subdl"
	// SubtitleProviderSubSource is the SubSource (subsource.net) subtitle provider.
	SubtitleProviderSubSource = "subsource"
	// SubtitleProviderNapisy24 is the Napisy24 (napisy24.pl) subtitle provider.
	SubtitleProviderNapisy24 = "napisy24"
	// SubtitleProviderNapiProjekt is the NapiProjekt (napiprojekt.pl) subtitle provider.
	SubtitleProviderNapiProjekt = "napiprojekt"
	// SubtitleProviderStremio is the retired kind of a subtitle add-on
	// entered with its link (URL, sealed at rest and redacted). Such
	// entries are migrated once into installed add-ons and never written.
	SubtitleProviderStremio = "stremio"
)

// SubtitleProvider is one entry of the owner's subtitle provider order.
type SubtitleProvider struct {
	ID      string `json:"id"`
	Name    string `json:"name,omitempty"`
	Kind    string `json:"kind"`
	URL     string `json:"url,omitempty"`
	Enabled bool   `json:"enabled"`
}

// Subtitles holds the owner's subtitle settings. Search results from
// every enabled provider merge into one ranked list; the order breaks
// ties. Empty means OpenSubtitles alone.
type Subtitles struct {
	TranslateMissing bool               `json:"translateMissing"`
	Providers        []SubtitleProvider `json:"providers,omitempty"`
}

// LiveTV holds owner Live TV options.
// LiveTVScreens selects a style's cached Signal screens.
// Empty ApplyTo follows the converted-stream default; "all" opts into encoding.
type LiveTVScreens struct {
	OffAir    string `json:"offAir,omitempty"`
	NoSignal  string `json:"noSignal,omitempty"`
	StationID bool   `json:"stationId"`
	ApplyTo   string `json:"applyTo,omitempty"`
}

type LiveTV struct {
	// NodeID selects the dedicated Live TV worker for the whole cluster.
	NodeID string `json:"nodeId,omitempty"`
	// ServerNodes preserves an explicit return to the server nodes.
	ServerNodes      bool  `json:"serverNodes,omitempty"`
	OfferToApps      *bool `json:"offerToApps,omitempty"`      // nil offers Live TV by default
	TimeshiftMinutes *int  `json:"timeshiftMinutes,omitempty"` // nil uses 60; zero keeps only the live window
	// LatencyProfile is the owner preference for every Live TV client.
	LatencyProfile string `json:"latencyProfile,omitempty"`

	// Extra act-break scan bandwidth. Zero selects defaults (1 GiB/day,
	// 256 MiB/release including conservative read overhead, 1 GiB large-file
	// threshold). Negative daily/release limits disable pre-air full scans.
	BreakScanDailyBytes        int64 `json:"breakScanDailyBytes,omitempty"`
	BreakScanReleaseBytes      int64 `json:"breakScanReleaseBytes,omitempty"`
	BreakScanLargeReleaseBytes int64 `json:"breakScanLargeReleaseBytes,omitempty"`
	BreakScanAllowLarge        bool  `json:"breakScanAllowLarge,omitempty"`
	// LogoIndexURL is an owner-enabled channel logo index (an
	// iptv-org-style JSON list). Ether ships no list; empty disables
	// logo matching.
	LogoIndexURL string `json:"logoIndexUrl,omitempty"`
	// LogoHosts are owner-approved hosts on the local network (host or
	// host:port, as in "192.168.1.70:3000") that channel logos may load
	// from; no other fetch may use them. Logo fetches otherwise refuse
	// private addresses unless the logo comes from the channel's own source.
	LogoHosts []string `json:"logoHosts,omitempty"`
	// Stability is the server-wide Live TV stability preset: how much
	// provider stream Ether holds in reserve so blips never reach the
	// viewer. "fastest", "balanced" or "rocksolid"; empty means balanced.
	// A channel may override it.
	Stability string `json:"stability,omitempty"`
	// DVR configures scheduled recordings.
	DVR LiveTVDVR `json:"dvr,omitzero"`
}

// LiveTVDVR configures scheduled Live TV recordings.
type LiveTVDVR struct {
	// Path is the recordings folder; empty is <data dir>/recordings.
	Path string `json:"path,omitempty"`
	// PrePadSeconds and PostPadSeconds are the default padding for new
	// rules and one-offs. Zero uses 60 and 120.
	PrePadSeconds  int `json:"prePadSeconds,omitempty"`
	PostPadSeconds int `json:"postPadSeconds,omitempty"`
	// MaxGB caps the size of the recordings folder; 0 is no cap.
	MaxGB int `json:"maxGb,omitempty"`
	// MinFreeGB is the free disk space recordings leave; 0 uses 10 and a
	// negative value keeps none.
	MinFreeGB int `json:"minFreeGb,omitempty"`
}

const (
	DefaultTimeshiftMinutes = 60
	MaxTimeshiftMinutes     = 240
)

// AppsOffered reports whether apps may discover and use Live TV.
func (c LiveTV) AppsOffered() bool {
	return c.OfferToApps == nil || *c.OfferToApps
}

// EffectiveTimeshiftMinutes applies the default and the supported range.
func (c LiveTV) EffectiveTimeshiftMinutes() int {
	if c.TimeshiftMinutes == nil {
		return DefaultTimeshiftMinutes
	}
	return min(max(*c.TimeshiftMinutes, 0), MaxTimeshiftMinutes)
}

// Live TV stability presets (LiveTV.Stability and the per-channel override).
const (
	LiveTVStabilityFastest   = "fastest"
	LiveTVStabilityBalanced  = "balanced"
	LiveTVStabilityRockSolid = "rocksolid"
)

// ValidLiveTVStability reports whether v names a stability preset. Empty is
// valid and means "inherit" (the server default, itself balanced).
func ValidLiveTVStability(v string) bool {
	switch v {
	case "", LiveTVStabilityFastest, LiveTVStabilityBalanced, LiveTVStabilityRockSolid:
		return true
	}
	return false
}

type LLM struct {
	Enabled bool `json:"enabled"` // off by default
	// Provider is an LLMProviders ID; empty means LLMProviderCustom.
	Provider string `json:"provider"`
	// BaseURL overrides the provider's endpoint for local servers and is
	// required for a custom OpenAI-compatible endpoint, e.g.
	// http://localhost:11434/v1. Hosted providers ignore it.
	BaseURL string `json:"baseUrl"`
	APIKey  string `json:"apiKey"`
	Model   string `json:"model"`
	// AnswerTokens is the most one answer may take, thinking included. Zero is
	// no limit but the model's own.
	AnswerTokens int `json:"answerTokens,omitempty"`
	// OwnerConfigured records that the owner explicitly changed, disabled or
	// cleared the language-model settings. Once true, environment defaults
	// (ETHER_AI_BASE_URL, ETHER_AI_API_KEY, ETHER_AI_MODEL) are not applied,
	// including across restarts and backup restores.
	OwnerConfigured bool `json:"ownerConfigured,omitempty"`
	// DefaultApplied records that the environment default AI provider was
	// applied to this untouched instance. No environment URLs or keys are
	// persisted; this flag lets backup restores distinguish an untouched
	// instance using the built-in default from an older backup with AI off.
	DefaultApplied bool `json:"defaultApplied,omitempty"`
	// BuiltIn is true in admin API responses while the effective language model
	// comes from the environment default rather than owner-saved settings. It
	// is derived at response time and never persisted.
	BuiltIn bool `json:"builtIn,omitempty"`
	// Speech is an OpenAI-compatible transcription endpoint (Whisper).
	// It is independent of Enabled: subtitle-from-audio uses it only when
	// an owner turns that feature on and a viewer asks for the track.
	SpeechBaseURL string `json:"speechBaseUrl,omitempty"`
	SpeechAPIKey  string `json:"speechApiKey,omitempty"`
	SpeechModel   string `json:"speechModel,omitempty"`
	// lockedOff is set in live settings when operator policy fixes
	// llm.enabled to false, so the environment default stays off.
	lockedOff bool
}

type Updates struct {
	// Enabled controls automatic release-feed checks (default true).
	Enabled bool   `json:"enabled"`
	Channel string `json:"channel"` // "stable", "beta"
	// AutoUpdate installs updates on their own, at night once nobody is
	// watching (default true for new installs; existing settings without
	// the key keep updates manual).
	AutoUpdate bool   `json:"autoUpdate"`
	FeedURL    string `json:"feedUrl"`
	// MaintenanceStart/End bound scheduled maintenance and automatic
	// update installs in local time ("HH:MM"). The window may wrap
	// midnight; equal values mean "any time".
	MaintenanceStart string `json:"maintenanceStart"`
	MaintenanceEnd   string `json:"maintenanceEnd"`
	// MaxDrain bounds how long a clustered node about to install an update
	// waits for its own playback sessions to end (it admits no new ones
	// meanwhile) before installing anyway inside the window. 0 means 30
	// minutes. Ignored on a standalone server, which waits for idle.
	MaxDrain Duration `json:"maxDrain,omitempty"`
}

// Spike serves local files as a library so the Plex front end can be
// verified against official apps without Usenet.
type Spike struct {
	Enabled    bool     `json:"enabled"`
	LocalFiles []string `json:"localFiles"`
}

// Duration marshals as a Go duration string ("6h").
type Duration time.Duration

func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		var n int64
		if err2 := json.Unmarshal(b, &n); err2 != nil {
			return err
		}
		*d = Duration(n)
		return nil
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}
func (d Duration) D() time.Duration { return time.Duration(d) }

// DefaultDataDir is where Ether keeps config, database and cache. On
// Windows that is %ProgramData%\Ether: the server runs as a LocalSystem
// service, so a per-user directory would depend on who installed it.
func DefaultDataDir() string {
	return defaultDataDir(runtime.GOOS, os.Getenv, os.UserHomeDir, os.Geteuid)
}

func defaultDataDir(goos string, getenv func(string) string, home func() (string, error), euid func() int) string {
	if v := getenv("ETHER_DATA_DIR"); v != "" {
		return v
	}
	switch goos {
	case "windows":
		base := getenv("PROGRAMDATA")
		if base == "" {
			base = `C:\ProgramData`
		}
		// Join with a backslash explicitly so the result is right even
		// when computed (in tests) on a non-Windows host.
		return strings.TrimRight(base, `\/`) + `\Ether`
	case "darwin":
		if h, err := home(); err == nil && (path.IsAbs(h) || filepath.IsAbs(h)) {
			return filepath.Join(h, "Library", "Application Support", "Ether")
		}
		return "/Library/Application Support/Ether"
	case "linux":
		if euid() == 0 {
			return "/var/lib/ether"
		}
		if v := getenv("XDG_DATA_HOME"); v != "" {
			return filepath.Join(v, "ether")
		}
	}
	if h, err := home(); err == nil && (path.IsAbs(h) || filepath.IsAbs(h)) {
		return filepath.Join(h, ".local", "share", "ether")
	}
	return "/var/lib/ether"
}

// Store loads, saves and broadcasts the config.
type Store struct {
	sources        Config
	policyMu       sync.RWMutex
	policyBump     func() error
	policyErr      error
	path           string
	credentialKey  []byte
	mu             sync.RWMutex
	snapshot       atomic.Pointer[Config]
	rawConfig      Config
	operatorPolicy operatorpolicy.Policy
	settingLocks   []settingLock
	// generation changes whenever the live config is replaced, so readers
	// can reuse a derived snapshot until the next successful update.
	generation uint64
	subs       []func(Config)
	// syncDir is the post-rename directory-sync step used by save. Open
	// sets it to syncDirAfterRename (production: skipped on Windows);
	// tests may replace it per Store to inject a post-rename failure.
	syncDir func(string) error

	// keyCreated is set when Open generated the credential key, so data
	// sealed elsewhere (the database) cannot have been sealed with it.
	keyCreated bool

	// legacyLibraryNames holds the pre-v0.3.8 server.moviesLibraryName /
	// tvShowsLibraryName values Open read, captured before any rewrite
	// of config.json can drop them. internal/libraries migrates them
	// onto libraries 1/2 once (LegacyLibraryNames).
	legacyMoviesLibraryName  string
	legacyTVShowsLibraryName string

	// Cluster mode (see shared.go). shared is nil on a standalone server,
	// where config.json is the only source. writeMu sequences writers
	// (Update, refresh) so mu is never held across disk or database writes.
	writeMu     sync.Mutex
	shared      SharedBackend
	sharedVer   int64
	mirrorDirty bool // guarded by writeMu
	sharedOpts  SharedOptions
	notifier    Notifier
	unsubs      []func()
	kick        chan struct{}
	stopWatch   func()
}

// EnsureDataDir creates dataDir owner-only (0700) when it does not exist:
// it holds config.json, the credential key and ether.db. Parents are made
// as usual, and a directory that already exists keeps the mode its owner
// or a package postinstall gave it.
func EnsureDataDir(dataDir string) error {
	if err := os.MkdirAll(filepath.Dir(dataDir), 0o755); err != nil {
		return err
	}
	err := os.Mkdir(dataDir, 0o700)
	if errors.Is(err, fs.ErrExist) {
		return os.MkdirAll(dataDir, 0o700) // nil for a directory, an error for a file
	}
	return err
}

// DataDirWarning returns a warning when the data directory or the
// credential key can be read by other local accounts, or "" (always on
// Windows, where the installer and service install manage ACLs). It never
// changes permissions: an existing directory keeps the mode its owner or a
// package postinstall chose. The message names modes, not paths.
func DataDirWarning(dataDir string) string {
	if runtime.GOOS == "windows" {
		return ""
	}
	var exposed []string
	if fi, err := os.Stat(dataDir); err == nil && fi.Mode().Perm()&0o077 != 0 {
		exposed = append(exposed, fmt.Sprintf("the data directory (mode %04o)", fi.Mode().Perm()))
	}
	if fi, err := os.Stat(filepath.Join(dataDir, CredentialKeyFile)); err == nil && fi.Mode().Perm()&0o077 != 0 {
		exposed = append(exposed, fmt.Sprintf("the credential key (mode %04o)", fi.Mode().Perm()))
	}
	if len(exposed) == 0 {
		return ""
	}
	return "data directory: " + strings.Join(exposed, " and ") + " can be read by other local accounts; it holds the credential key and database. Restrict it to the server account (chmod 700 on the directory, 600 on .credentials-key) unless shared access is deliberate"
}

func Open(dataDir string) (*Store, error) {
	return openStore(dataDir, false)
}

// OpenAfterRestore opens settings just swapped in by a backup restore. Unlike
// Open, it never applies environment AI defaults onto a restored backup whose
// AI settings were off and predated DefaultApplied/OwnerConfigured.
func OpenAfterRestore(dataDir string) (*Store, error) {
	return openStore(dataDir, true)
}

func openStore(dataDir string, restored bool) (*Store, error) {
	policy, locks, err := loadOperatorPolicy(dataDir)
	if err != nil {
		return nil, err
	}
	sources, err := loadSourcesFile(locks)
	if err != nil {
		return nil, err
	}
	if err := EnsureDataDir(dataDir); err != nil {
		return nil, err
	}
	s := &Store{sources: sources, path: filepath.Join(dataDir, "config.json"), kick: make(chan struct{}, 1), syncDir: syncDirAfterRename, operatorPolicy: policy, settingLocks: locks}
	cfg := Defaults(dataDir)
	b, err := os.ReadFile(s.path)
	readErr := err
	_, statErr := os.Lstat(filepath.Join(dataDir, CredentialKeyFile))
	key, keyErr := credentialKey(dataDir, b)
	if keyErr != nil {
		return nil, keyErr
	}
	s.credentialKey = key
	s.keyCreated = errors.Is(statErr, fs.ErrNotExist)
	err = readErr
	switch {
	case err == nil:
		plain, stats, err := openDocument(b, s.credentialKey)
		if err != nil {
			return nil, err
		}
		// Capture the retired library-name keys before decode/save can
		// drop them; a malformed extra read never blocks startup.
		var legacyDoc struct {
			Server struct {
				MoviesLibraryName  string `json:"moviesLibraryName"`
				TVShowsLibraryName string `json:"tvShowsLibraryName"`
			} `json:"server"`
		}
		if json.Unmarshal(plain, &legacyDoc) == nil {
			s.legacyMoviesLibraryName = strings.TrimSpace(legacyDoc.Server.MoviesLibraryName)
			s.legacyTVShowsLibraryName = strings.TrimSpace(legacyDoc.Server.TVShowsLibraryName)
		}
		var dropped bool
		previous, _ := os.ReadFile(filepath.Join(dataDir, previousSettingsFile))
		if cfg, dropped, err = decodeStartupConfig(cfg, plain, previous); err != nil {
			return nil, fmt.Errorf("parse %s: %w", s.path, err)
		}
		if err := normalizeArrIntegrations(cfg.ArrIntegrations); err != nil {
			return nil, err
		}
		upgraded := false
		if notes := normalizeQuality(&cfg.Quality); len(notes) > 0 {
			upgraded = true
			slog.Info("config: settled quality profiles", "changes", notes)
		}
		if restored {
			if !cfg.LLM.OwnerConfigured && !cfg.LLM.DefaultApplied && !cfg.LLM.HasOwnerChatSettings() {
				cfg.LLM.OwnerConfigured = true
				upgraded = true
			}
		} else if cfg.LLM.applyEnvDefaultOnce() {
			upgraded = true
		}
		// Seal secrets written in plaintext (by hand, or by a release that
		// predates sealing). Also rewrite a file that still names a server
		// per app.
		if dropped || upgraded || !stats.strict || stats.plaintext > 0 || stats.legacy > 0 {
			if err := s.saveCfg(cfg); err != nil {
				return nil, err
			}
			if !stats.strict || stats.legacy > 0 || stats.plaintext > 0 {
				slog.Info("config: converted stored credentials to v2", "legacy", stats.legacy, "plaintext", stats.plaintext)
			}
		}
	case os.IsNotExist(err):
		if !restored {
			cfg.LLM.applyEnvDefaultOnce()
		}
		if err := s.saveCfg(cfg); err != nil {
			return nil, err
		}
	default:
		return nil, err
	}
	s.setConfigs(cfg)
	return s, nil
}

// LegacyLibraryNames returns the pre-v0.3.8 Movies / TV Shows library
// names this store's config document carried at Open (empty when it
// carried none). App wiring feeds them to
// libraries.Service.MigrateConfigNames exactly once; the config
// fields are retired after the migration succeeds.
func (s *Store) LegacyLibraryNames() (movies, shows string) {
	if s == nil {
		return "", ""
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.legacyMoviesLibraryName, s.legacyTVShowsLibraryName
}

// ClearLegacyLibraryNames retires the stored names after the database
// migration commits. A failed save leaves the names available for retry.
func (s *Store) ClearLegacyLibraryNames() error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	movies, shows := s.legacyMoviesLibraryName, s.legacyTVShowsLibraryName
	s.legacyMoviesLibraryName, s.legacyTVShowsLibraryName = "", ""
	if err := s.save(); err != nil {
		s.legacyMoviesLibraryName, s.legacyTVShowsLibraryName = movies, shows
		return err
	}
	return nil
}

// Read loads dataDir's settings without creating or rewriting anything:
// no directory, no credential key and no re-sealed config.json, unlike
// Open. It is for other processes (the tray) that only look at the
// server's settings and must not race its writes. Sealed credentials need
// the existing credential key.
func Read(dataDir string) (Config, error) {
	policy, locks, err := loadOperatorPolicy(dataDir)
	if err != nil {
		return Config{}, err
	}
	sources, err := loadSourcesFile(locks)
	if err != nil {
		return Config{}, err
	}
	path := filepath.Join(dataDir, "config.json")
	b, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	plain := b
	if ContainsSealed(b) {
		key, err := ReadCredentialKey(dataDir)
		if err != nil {
			return Config{}, fmt.Errorf("config: credential key: %w", err)
		}
		if plain, _, err = openDocument(b, key); err != nil {
			return Config{}, err
		}
	}
	cfg, _, err := decodeOverDefaults(Defaults(dataDir), plain)
	if err != nil {
		return Config{}, fmt.Errorf("parse %s: %w", path, err)
	}
	if err := normalizeArrIntegrations(cfg.ArrIntegrations); err != nil {
		return Config{}, err
	}
	return (&Store{sources: sources, operatorPolicy: policy, settingLocks: locks}).effectiveConfig(cfg), nil
}

// decodeOverDefaults loads the current stored shape without upgrade rewrites.
func decodeOverDefaults(defaults Config, b []byte) (Config, bool, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var file map[string]any
	if err := dec.Decode(&file); err != nil {
		return Config{}, false, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return Config{}, false, fmt.Errorf("invalid data after the top-level value")
	}
	// A retired opt-out flag has no effect; older files remain loadable.
	if plex, ok := file["plex"].(map[string]any); ok {
		delete(plex, "disableVersionTracking")
	}
	stripRetiredLiveTV(file)
	migratePluginLibraryBudget(file)
	upgradeClientIdentity(file)
	upgradeFrontendPublishedAddresses(file)
	keepStoredAutoUpdate(file)
	migrateMediaDelivery(file)
	decodeStoredEncoderLimit(file)
	doc := toDoc(defaults)
	mergeDoc(doc, file)
	cfg, err := fromDoc(doc)
	return cfg, false, err
}

// keepStoredAutoUpdate keeps automatic installs off for stored settings
// that do not say: they predate the on-by-default switch (v0.3.5 and
// earlier defaulted to off), so the new default must not reach an existing
// install through a missing key. Only a brand-new install (no stored
// settings at all) starts with automatic installs on.
func keepStoredAutoUpdate(file map[string]any) {
	updates, ok := file["updates"].(map[string]any)
	if !ok {
		updates = map[string]any{}
		file["updates"] = updates
	}
	if _, set := updates["autoUpdate"]; !set {
		updates["autoUpdate"] = false
	}
}

// AutomaticTranscodes lets Ether work out how many videos it can convert at once.
const AutomaticTranscodes = -1

const automaticTranscodesFallback = 2

// Only persisted settings use a positive fallback and a mode marker. The
// settings API and runtime still use AutomaticTranscodes for Automatic.
func decodeStoredEncoderLimit(file map[string]any) (needsRewrite bool) {
	transcode, _ := file["transcode"].(map[string]any)
	number, _ := transcode["maxTranscodes"].(json.Number)
	automatic, _ := transcode["automaticEncoderLimit"].(bool)
	if number == json.Number(strconv.Itoa(AutomaticTranscodes)) {
		// Re-save files written by the first Automatic implementation.
		return true
	}
	if automatic && number == json.Number(strconv.Itoa(automaticTranscodesFallback)) {
		transcode["maxTranscodes"] = json.Number(strconv.Itoa(AutomaticTranscodes))
	}
	return false
}

// migrateAutomaticLimit turns the former default of 2 into the automatic limit
// once. That default was written to every settings file, so it does not show a
// choice; any other number does, and so does a 2 that replaced one.
func migrateAutomaticLimit(file map[string]any, previous []byte) bool {
	transcode, ok := file["transcode"].(map[string]any)
	if !ok {
		return false
	}
	if done, _ := transcode["automaticLimitMigrated"].(bool); done {
		return false
	}
	transcode["automaticLimitMigrated"] = true
	number := func(v any) string { return fmt.Sprint(v) }
	if v, set := transcode["maxTranscodes"]; set && number(v) != "2" {
		return true
	}
	var before struct {
		Transcode struct {
			MaxTranscodes          *json.Number `json:"maxTranscodes"`
			AutomaticLimitMigrated bool         `json:"automaticLimitMigrated"`
			AutomaticEncoderLimit  bool         `json:"automaticEncoderLimit"`
		} `json:"transcode"`
	}
	if json.Unmarshal(previous, &before) == nil && before.Transcode.MaxTranscodes != nil {
		prior := before.Transcode
		// A rollback writer drops both markers. Its previous-settings
		// copy can still distinguish Automatic from an explicit two.
		if prior.MaxTranscodes.String() != "2" || (prior.AutomaticLimitMigrated && !prior.AutomaticEncoderLimit) {
			return true
		}
	}
	transcode["maxTranscodes"] = json.Number(strconv.Itoa(AutomaticTranscodes))
	return true
}

// migrateExtrasDefaultOn switches stored pre-v0.3.19 configs from the old
// off-by-default extras setting to on-by-default once, recording
// defaultOnMigrated so a later deliberate off stays off.
func migrateExtrasDefaultOn(file map[string]any) bool {
	extras, ok := file["extras"].(map[string]any)
	if !ok {
		return false
	}
	if migrated, _ := extras["defaultOnMigrated"].(bool); migrated {
		return false
	}
	extras["enabled"] = true
	extras["defaultOnMigrated"] = true
	return true
}

// decodeStartupConfig decodes the stored config over defaults. The
// merge happens on the JSON documents (objects recursively, see mergeDoc)
// and the result is decoded into a fresh Config: json.Unmarshal
// straight into defaults would decode a file's array elements into the
// default slice's existing elements, so a saved element would inherit every
// default field the file omits (omitempty zero values) — a saved quality
// rule {"platform":"iOS"} would come back still matching the default rule's
// "Apple TV" product.
// decodeStartupConfig converts stored v0.3.x settings once before Open saves
// the current shape atomically. Read and request decoding never run upgrades.
func decodeStartupConfig(defaults Config, b, previous []byte) (Config, bool, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var file map[string]any
	if err := dec.Decode(&file); err != nil {
		return Config{}, false, err
	}
	// Like json.Unmarshal, reject anything after the document.
	if _, err := dec.Token(); err != io.EOF {
		return Config{}, false, fmt.Errorf("invalid data after the top-level value")
	}
	dropped := migrateMediaDelivery(file)
	if migrateUsenetMetered(file) {
		dropped = true
	}
	if stripFrontendServerNames(file) {
		dropped = true
	}
	if migratePluginLibraryBudget(file) {
		dropped = true
	}
	if stripRetiredLiveTV(file) {
		dropped = true
	}
	keepStoredAutoUpdate(file)
	if server, ok := file["plex"].(map[string]any); ok {
		if _, exists := server["disableVersionTracking"]; exists {
			delete(server, "disableVersionTracking")
			dropped = true
		}
	}
	if resetPreStandardQuality(file) {
		dropped = true
	}
	if notes := normalizeSharedDocument(file); len(notes) > 0 {
		dropped = true
		slog.Info("config: settled quality profiles", "changes", notes)
	}
	if upgradeClientIdentity(file) {
		dropped = true
	}
	if upgradeFrontendPublishedAddresses(file) {
		dropped = true
	}
	if migrateExtrasDefaultOn(file) {
		dropped = true
	}
	if decodeStoredEncoderLimit(file) {
		dropped = true
	}
	if migrateAutomaticLimit(file, previous) {
		dropped = true
	}
	doc := toDoc(defaults)
	if av, ok := file["availability"].(map[string]any); ok {
		if _, present := av["mode"]; !present {
			if _, a := av["disableMovieEvidenceGate"]; a {
				doc["availability"].(map[string]any)["mode"] = ""
			} else if _, b := av["digitalDateEvidence"]; b {
				doc["availability"].(map[string]any)["mode"] = ""
			}
		}
	}
	mergeDoc(doc, file)
	if cat, ok := doc["catalog"].(map[string]any); ok {
		if gate, exists := cat["gateMoviesByHomeRelease"]; exists {
			if gate == true {
				provisional, _ := fromDoc(doc)
				if provisional.Availability.EffectiveMode() == ModeImmediate {
					provisional.Availability.Mode = ModeDigital
					provisional.Availability.ApplyMode()
					doc["availability"] = toDoc(provisional)["availability"]
				}
			}
			delete(cat, "gateMoviesByHomeRelease")
			dropped = true
		}
	}
	cfg, err := fromDoc(doc)
	return cfg, dropped, err
}

// stripFrontendServerNames removes a per-app server name. The general
// server name is the only one frontends advertise.
func stripFrontendServerNames(file map[string]any) bool {
	fronts, ok := file["frontends"].(map[string]any)
	if !ok {
		return false
	}
	dropped := false
	for _, raw := range fronts {
		fe, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		settings, ok := fe["settings"].(map[string]any)
		if !ok {
			continue
		}
		if _, ok := settings["serverName"]; ok {
			delete(settings, "serverName")
			dropped = true
		}
	}
	return dropped
}

// DropFrontendServerNames removes a stored per-app server name so a save
// cannot keep a second name beside the general one.
func DropFrontendServerNames(c *Config) {
	for id, fe := range c.Frontends {
		if fe.Settings == nil {
			continue
		}
		if _, ok := fe.Settings["serverName"]; !ok {
			continue
		}
		delete(fe.Settings, "serverName")
		if len(fe.Settings) == 0 {
			fe.Settings = nil
		}
		c.Frontends[id] = fe
	}
}

// mergeDoc overlays src onto dst recursively: objects merge key by key at
// every depth (a key the file lacks keeps its default, however deeply
// nested), while arrays and scalars replace dst's value whole.
func mergeDoc(dst, src map[string]any) {
	for k, v := range src {
		if obj, ok := v.(map[string]any); ok {
			if target, ok := dst[k].(map[string]any); ok {
				mergeDoc(target, obj)
				continue
			}
		}
		dst[k] = v
	}
}

func (s *Store) Path() string { return s.path }

var emptySnapshot Config

// Get returns the current immutable snapshot. Callers must treat it and all
// nested maps, slices and pointers as read-only. Use Clone for a private copy
// or Update to save changes.
func (s *Store) Get() *Config {
	if s != nil {
		if snapshot := s.snapshot.Load(); snapshot != nil {
			return snapshot
		}
	}
	return &emptySnapshot
}

// Clone returns a private copy of the current config for local editing.
func (s *Store) Clone() Config { return clone(s.Read()) }

// AllowRemoteConsole reports the owner's opt-in to reach the console from
// outside the home network.
func (s *Store) AllowRemoteConsole() bool {
	return s.Get().Server.AllowRemoteConsole
}

// TrustedProxyCIDRs is the live trusted-proxy list, from ETHER_TRUSTED_PROXIES
// when it is set. The returned slice is a copy, so a caller cannot change the
// stored configuration.
func (s *Store) TrustedProxyCIDRs() []string {
	return s.Get().Server.EffectiveTrustedProxyCIDRs()
}

// Read returns a shallow value of the current snapshot. Nested maps, slices
// and pointers remain read-only.
func (s *Store) Read() Config { return *s.Get() }

// Generation changes when the live config is replaced. It does not change
// when a save is rolled back, so a snapshot taken at this value stays valid.
func (s *Store) Generation() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.generation
}

// Update applies fn to a copy of the config, saves it and notifies subscribers.
//
// On a cluster node the shared part is written to the database with an
// optimistic version check; when another node changed it first, fn is
// applied again to the fresh settings, so fn must only mutate its argument.
func (s *Store) Update(fn func(*Config) error) error {
	return s.policyUpdate(func() error { return s.update(fn) })
}

func (s *Store) update(fn func(*Config) error) error {
	if s.Clustered() {
		return s.updateClustered(fn)
	}
	s.writeMu.Lock()
	if s.Clustered() {
		s.writeMu.Unlock()
		return s.updateClustered(fn)
	}
	s.mu.RLock()
	raw := s.storedConfig()
	s.mu.RUnlock()
	next, err := s.prepareUpdate(raw, fn)
	if err != nil {
		s.writeMu.Unlock()
		return err
	}
	if !sameConfig(raw, next) {
		if err := s.backupSettings(); err != nil {
			s.writeMu.Unlock()
			return err
		}
	}
	if err := s.saveCfg(next); err != nil {
		s.writeMu.Unlock()
		return err
	}
	s.mu.Lock()
	s.setConfigs(next)
	effective := s.Read()
	s.generation++
	subs := append([]func(Config){}, s.subs...)
	s.mu.Unlock()
	s.writeMu.Unlock()
	for _, f := range subs {
		f(clone(effective))
	}
	return nil
}

func (s *Store) Subscribe(fn func(Config)) {
	s.mu.Lock()
	s.subs = append(s.subs, fn)
	s.mu.Unlock()
}

func (s *Store) save() error {
	return s.saveCfg(s.storedConfig())
}

func (s *Store) saveCfg(cfg Config) error {
	type storedTranscode struct {
		Transcode
		AutomaticEncoderLimit bool `json:"automaticEncoderLimit,omitempty"`
	}
	transcode := storedTranscode{Transcode: cfg.Transcode}
	if transcode.MaxTranscodes == AutomaticTranscodes {
		transcode.MaxTranscodes = automaticTranscodesFallback
		transcode.AutomaticEncoderLimit = true
	}
	// Keep the retired names on disk until the library database has them.
	type legacyServer struct {
		Server
		MoviesLibraryName  string `json:"moviesLibraryName,omitempty"`
		TVShowsLibraryName string `json:"tvShowsLibraryName,omitempty"`
	}
	doc := struct {
		Config
		Server    legacyServer    `json:"server"`
		Transcode storedTranscode `json:"transcode"`
	}{
		Config:    cfg,
		Server:    legacyServer{cfg.Server, s.legacyMoviesLibraryName, s.legacyTVShowsLibraryName},
		Transcode: transcode,
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	b, err = sealDocument(b, s.credentialKey)
	if err != nil {
		return err
	}
	syncDir := s.syncDir
	if syncDir == nil { // Store not built by Open
		syncDir = syncDirAfterRename
	}
	return writeFileAtomicWithDirSync(s.path, b, 0o600, syncDir)
}

// DefaultPlaybackReadAheadMinutes rides out a provider stall several times
// longer than a stream read's 90 s timeout while costing about 3 GiB of
// cache for an 80 Mbit/s 4K remux.
const DefaultPlaybackReadAheadMinutes = 5

// MaxPlaybackReadAheadMinutes bounds PlaybackReadAheadMinutes.
const MaxPlaybackReadAheadMinutes = 30

// PlaybackReadAhead is the media time kept downloaded ahead of a viewer.
func (c Cache) PlaybackReadAhead() time.Duration {
	m := DefaultPlaybackReadAheadMinutes
	if c.PlaybackReadAheadMinutes != nil {
		m = min(max(*c.PlaybackReadAheadMinutes, 0), MaxPlaybackReadAheadMinutes)
	}
	return time.Duration(m) * time.Minute
}

// EffectiveCache combines the shared pool policy with this node's mount path.
func (c Config) EffectiveCache() Cache {
	if c.Cache.Storage == "shared" && c.SharedCache != nil {
		p := *c.SharedCache
		p.Dir, p.Storage, p.MemoryBytes = c.Cache.Dir, "shared", c.Cache.MemoryBytes
		return p
	}
	return c.Cache
}

// SetCachePolicy updates the shared policy only when this node joins the NAS pool.
// Dir, Storage and MemoryBytes stay per node; compileSettingLock mirrors this list.
func (c *Config) SetCachePolicy(p Cache) {
	c.Cache = p
	if p.Storage == "shared" {
		p.Dir, p.Storage, p.MemoryBytes = "", "", 0
		c.SharedCache = &p
		c.Cache.NASShare, c.Cache.Username, c.Cache.Password = "", "", ""
	}
}

// Discard pre-release aggregate plugin caps. The existing media budget already
// describes the owner's disk allocation and must never be increased on upgrade.
func migratePluginLibraryBudget(file map[string]any) bool {
	changed := false
	plugins, _ := file["plugins"].(map[string]any)
	limits, _ := plugins["runtimeLimits"].(map[string]any)
	if _, ok := limits["sharedCacheBytes"]; ok {
		delete(limits, "sharedCacheBytes")
		changed = true
	}
	for _, key := range []string{"cache", "sharedCache"} {
		cache, _ := file[key].(map[string]any)
		if _, ok := cache["pluginLibraryBudgetBytes"]; ok {
			delete(cache, "pluginLibraryBudgetBytes")
			changed = true
		}
	}
	return changed
}

// stripRetiredLiveTV removes global presentation settings; channels own their style.
func stripRetiredLiveTV(file map[string]any) bool {
	live, ok := file["liveTV"].(map[string]any)
	if !ok {
		return false
	}
	dropped := false
	for _, key := range []string{"defaultStyleId", "screens"} {
		if _, exists := live[key]; exists {
			delete(live, key)
			dropped = true
		}
	}
	return dropped
}

// PlexMetadataOn reports whether Plex apps get Plex's metadata. It is on
// unless the owner turned it off.
func (p Plex) PlexMetadataOn() bool { return p.UsePlexMetadata == nil || *p.UsePlexMetadata }

// SetIndexerOrder makes order the one indexer search order. order lists
// owner indexer ids and plugin source ids (PluginIndexerID); each takes
// its position as priority. Owner rows order leaves out keep their old
// relative order after it, and placements of plugins it leaves out are
// dropped, so those sources go back to the end (UnplacedPluginPriority).
// An id that is neither an owner row nor a plugin source id, or one listed
// twice, is an error and changes nothing.
func (c *Config) SetIndexerOrder(order []string) error {
	owner := make(map[string]int, len(c.Indexers))
	for i, ix := range c.Indexers {
		owner[ix.ID] = i
	}
	pos := make(map[string]int, len(order))
	var placed []PluginIndexer
	for i, id := range order {
		if _, dup := pos[id]; dup {
			return fmt.Errorf("%q is listed more than once", id)
		}
		pos[id] = i
		if _, ok := owner[id]; ok {
			continue
		}
		plugin, ok := strings.CutPrefix(id, PluginIndexerPrefix)
		if !ok || strings.TrimSpace(plugin) == "" {
			return fmt.Errorf("%q is not an indexer", id)
		}
		placed = append(placed, PluginIndexer{Plugin: plugin, Priority: i})
	}
	rest := make([]int, 0, len(c.Indexers))
	for i, ix := range c.Indexers {
		if _, ok := pos[ix.ID]; !ok {
			rest = append(rest, i)
		}
	}
	slices.SortStableFunc(rest, func(a, b int) int { return cmp.Compare(c.Indexers[a].Priority, c.Indexers[b].Priority) })
	fullOrder := slices.Clone(order)
	for _, i := range rest {
		fullOrder = append(fullOrder, c.Indexers[i].ID)
	}
	priorities, err := c.indexerOrderPriorities(fullOrder)
	if err != nil {
		return err
	}
	next := slices.Clone(c.Indexers)
	for i := range next {
		if p, ok := pos[next[i].ID]; ok {
			next[i].Priority = priorities[p]
		}
	}
	for k, i := range rest {
		next[i].Priority = priorities[len(order)+k]
	}
	for i := range placed {
		placed[i].Priority = priorities[placed[i].Priority]
	}
	c.Indexers = next
	c.PluginIndexers = placed
	return nil
}
