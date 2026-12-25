// Package playback implements core.Playback: it binds a user, a client and a
// title to a resolved, open release, enforces stream limits, serves the
// source to clients (direct play) and to ffmpeg (a loopback HTTP server),
// fails over to another release mid-stream when articles go missing, and
// protects the releases of live and in-progress titles in the segment cache.
//
// Sessions are internal and mutable; every PlaySession handed out is a
// snapshot. Read media bytes through ServeRange or InputURL rather than a
// snapshot's Source, which is closed when a failover swaps it.
package playback

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/codes"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/telemetry"
	"github.com/braedonsaunders/ether/internal/vault"
)

// Deps are the components playback orchestrates. Resolver, Engine,
// Transcoder, Catalog and SelectProfile are required.
type Deps struct {
	QueueVideoLoudness     func(core.VideoLoudnessInput)
	AwaitingDigitalRelease func(context.Context, core.Title) bool
	OpenResolution         func(context.Context, *core.Resolution) (core.MediaSource, error)
	CheckResolution        func(context.Context, *core.Resolution) error
	AugmentMedia           func(context.Context, *core.Title, *core.User, *core.Resolution, core.MediaSource, *core.MediaInfo) // synchronous enrichment before publishing a generation
	OnDetailTracks         func(*core.Title, *core.User, core.ClientCaps, core.Release, core.MediaInfo)
	// OnPlayTracks reports the file of a Plex Play as soon as its tracks are known.
	OnPlayTracks func(*core.Title, *core.User, core.ClientCaps, core.Release, core.MediaInfo)
	// NativeProbe, when set, reads stream parameters straight from the
	// source's container headers before falling back to Transcoder.Probe.
	// It must return an error unless every decision-relevant field is
	// exact. NativeTrailer later fills facts kept at the file tail.
	NativeProbe   func(context.Context, core.MediaSource) (*core.MediaInfo, error)
	NativeTrailer func(context.Context, core.MediaSource, *core.MediaInfo) bool
	// ReadMatroskaTracks supplies the independent track inventory when the
	// playback transcoder's fallback probe has missing subtitle facts.
	ReadMatroskaTracks func(context.Context, io.ReaderAt, int64) []core.StreamInfo
	Resolver           core.Resolver
	Engine             core.Engine
	Transcoder         core.Transcoder
	Catalog            core.Catalog
	// Cache, when set, receives pins for live and in-progress releases.
	Cache core.SegmentCache
	// State, when set, tells which titles are in progress (cache protection).
	State core.State
	// SelectProfile picks the quality profile for the title's media and client.
	SelectProfile func(caps core.ClientCaps, user *core.User, media string) core.QualityProfile
	// SelectTitleProfile shares library-aware policy with resolution and version lists.
	SelectTitleProfile func(caps core.ClientCaps, user *core.User, key core.RatingKey) core.QualityProfile
	// SelectTitleProfileContext can consume library facts already loaded for a page.
	SelectTitleProfileContext func(context.Context, core.ClientCaps, *core.User, core.RatingKey) core.QualityProfile
	// HLSLookup finds the HLS session fed by a playback session, for
	// mid-stream failover. Defaults to Transcoder.Session(sessionID).
	HLSLookup func(sessionID string) (core.HLSSession, bool)
	// FetchNZB optionally downloads an alternate's NZB so failover can try
	// Resolution.Alternates directly; without it failover asks the resolver
	// again with the tried releases excluded.
	FetchNZB           func(ctx context.Context, r core.Release) ([]byte, error)
	UnreachableRelease func(core.Release) error
	// Aligner, when set, maps failover timestamps between releases by
	// dialogue timing; it gets a short timeout and any miss falls back to
	// duration-based AlignTime.
	Aligner core.TimelineAligner
	// DB holds the playback_resume table; nil disables resume records.
	DB       *sql.DB
	Logger   *slog.Logger
	Timeline func(TimelineEvent)
	// Cluster, when set (clustered nodes only; requires DB), mirrors this
	// node's sessions into playback_live_sessions and applies stream limits
	// across the cluster. Nil keeps everything in this process.
	Cluster clusterbus.Node
	// DescribeGroup optionally describes a live TV viewing unit reserved
	// with BeginChannel for other nodes' status pages.
	DescribeGroup func(group string) *core.PlaySession
	// Availability, when set (clustered nodes), is the node's view of
	// database reachability: resume records the database cannot take are
	// held and written later, and admission skips the cluster-wide check
	// while the database is down (failing open) instead of waiting on it.
	Availability *store.Availability
	// SeasonRevealer reuses cached episode evidence off the detail request path.
	SeasonRevealer func(core.RatingKey)
	// Vault holds already-stored NZBs and probed tracks (never triggers grabs).
	Vault vault.Store
	// OpenVaulted opens a vaulted Usenet release for low-priority header
	// probing without touching any indexer. Returns (nil, nil, nil) when absent.
	OpenVaulted func(ctx context.Context, rel core.Release) (core.MediaSource, []byte, error)
	// OpenCachedDebrid opens a debrid-cached or non-on-demand HTTP release for
	// low-priority header probing without touching any indexer or adding
	// uncached torrents. Returns (nil, nil) when not freely reachable.
	OpenCachedDebrid func(ctx context.Context, rel core.Release) (core.MediaSource, error)
	// DebridFileMeta returns already-fetched debrid file path and size from
	// memory without any database or API calls.
	DebridFileMeta func(rel core.Release) (path string, size int64, ok bool)
	// ExternalMediaInfo returns indexed facts for native local files.
	ExternalMediaInfo func(title *core.Title, rel core.Release, filePath string) (core.MediaInfo, bool)
	// RemuxDBMediaInfo supplies display facts for a selected torrent file.
	RemuxDBMediaInfo func(context.Context, *core.User, *core.Title, core.SelectedReleaseFile) (core.MediaInfo, bool)
	// ArrPlaybackFacts returns indexed stream facts and whether a recording
	// is Arr-managed, including when its import has yet to fill in facts.
	ArrPlaybackFacts func(context.Context, core.Release) (core.MediaInfo, bool)
	// ProbeDeferredLocal reads media facts for a local release on first use.
	ProbeDeferredLocal func(context.Context, core.Release) (core.MediaInfo, bool)
	// ContentIDOf maps a release ID to its known W116 content ID in memory.
	ContentIDOf func(releaseID string) string
	// OnVersionProbed notifies listeners when probe facts are recorded for a release.
	OnVersionProbed func(key core.RatingKey, rel core.Release)
	// OnChaptersProbed reports chapter facts from an existing probe. It must
	// return without waiting for storage or ranking.
	OnChaptersProbed func(rel core.Release, hasChapters bool)
	// ResolveViewerLanguages applies the viewer's saved language rules to
	// the user passed to source ranking and probe validation.
	ResolveViewerLanguages func(context.Context, *core.User) *core.User
	// HeaderProbeBudget bounds bytes read per low-priority container header
	// probe (0 uses transcode.DefaultHeaderProbeBudget).
	HeaderProbeBudget int
	// Events receives playback domain events when non-nil.
	Events *events.Bus
	// EnrichEventContext optionally enriches PlaybackSessionContext with
	// app-level metadata (library, viewer tags, transcode HW, network locality).
	EnrichEventContext func(ps *core.PlaySession, title *core.Title, base events.PlaybackSessionContext) events.PlaybackSessionContext
	// CachedMarkers optionally supplies cached marker spans for a title/media
	// without performing network or blocking I/O.
	CachedMarkers func(key core.RatingKey, info core.MediaInfo) []MarkerSpan
	// AddonSecrets optionally supplies installed plugin source URLs and secret
	// values for add-on redirect credential checks. Errors fail closed.
	AddonSecrets func(context.Context) (urls []string, secrets []string, err error)
}

// Options tune the manager. Zero values take the defaults noted.
type Options struct {
	EtherVersion string // deterministic media failures are specific to this build
	// SessionSurface maps adapter identities to their session namespace.
	SessionSurface func(string) string
	// DataDir is where NZBs of resumable releases are kept (DataDir/playback/nzb).
	DataDir string
	// IdleTimeout ends sessions without viewer activity (default 2m).
	IdleTimeout time.Duration
	// PauseRetention bounds how long an explicitly paused session is kept
	// before expiring. Zero follows Server.PausedStreamMinutes (default 30m).
	PauseRetention time.Duration
	// StreamActivityTimeout is how long a session without active reads or
	// segment requests continues to count against stream limits and active
	// session listings (default 12s).
	StreamActivityTimeout time.Duration
	// WriteStallTimeout fails a direct-play write that makes no progress
	// for this long, so a client that stopped reading releases its source
	// (default IdleTimeout: a paused player is not cut off before its
	// session would be reaped anyway).
	WriteStallTimeout time.Duration
	// StoppedGrace ends a session this long after a "stopped" timeline (default 1m).
	StoppedGrace time.Duration
	// PrepareTimeout bounds resolve+open+probe (default 90s). Viewer starts can use a shorter deadline.
	PrepareTimeout time.Duration
	// AbandonedPrepareGrace keeps a Prepare running this long after its
	// last caller gave up (default 30s; negative cancels at once). A Plex
	// client that drops its decision request follows it with start.mpd,
	// start.m3u8 or a retry, which joins the same preparation instead of
	// inheriting its cancellation (#304). A compatible retry can retain a
	// completed source until its replacement finishes.
	AbandonedPrepareGrace time.Duration
	// ProbeTimeout bounds one Transcoder.Probe (default 30s).
	ProbeTimeout time.Duration
	// VerifyNativeProbe runs ffprobe in the background after every native
	// probe and logs disagreements (soak testing; off by default).
	VerifyNativeProbe bool
	// TracePlayback logs every loopback and direct-play range request and,
	// through the same ETHER_TRACE_PLAYBACK switch, Plex HLS/transcode requests.
	TracePlayback bool
	// FailoverTimeout bounds a background (loopback-triggered) failover (default 90s).
	FailoverTimeout time.Duration
	// ConnectionsPerStream derives the server-wide stream cap from the total
	// Usenet connections when Server.MaxStreams is 0 (default 8).
	ConnectionsPerStream int
	// MaxAttempts bounds how many releases one Prepare or failover tries.
	// Zero (the default) tries candidates until one plays, the candidate pool
	// is exhausted, or PrepareTimeout / FailoverTimeout / caller context expires.
	MaxAttempts int
	// MaxFailovers per session before giving up (default 6).
	MaxFailovers int
	// PayloadReplayGrace keeps a just-released source protected in memory so the
	// next open of the same payload does not commit a new ownership row. Zero
	// retires ownership before Open's finish returns.
	PayloadReplayGrace time.Duration
	// ChunkSize is the copy buffer size (default 1 MiB); ReadAhead the number
	// of chunks read ahead of the writer (default 4).
	ChunkSize int
	ReadAhead int
	// PinInterval is how often in-progress pins are reconciled (default 5m).
	PinInterval time.Duration
	// ResumeRetention drops resume records of titles no longer in progress
	// after this long (default 30 days).
	ResumeRetention time.Duration
	// IndexTimeout bounds the background container keyframe-index read
	// after a generation is published (default 60s). Play never waits on it.
	IndexTimeout time.Duration
	// SpeedCheckInterval is how often effective source-read delivery is compared
	// with media bitrate (default 2s). Speed checks during SpeedGrace after
	// a start, seek or failover are ignored (default 20s). Delivery staying
	// below SpeedThreshold (default 0.8) of its media bitrate for
	// SpeedSlowChecks consecutive checks (default 3) down-fails over, at
	// most MaxDownFailovers times (default 2; negative disables). A try
	// that finds no lower-bitrate release counts the same as a swap. When
	// the cap is reached, adaptation stops and the current source remains.
	// HLS replacements must copy video into the existing stream contract.
	SpeedCheckInterval time.Duration
	SpeedGrace         time.Duration
	SpeedThreshold     float64
	SpeedSlowChecks    int
	MaxDownFailovers   int
	// LoopbackAddr is the source server's listen address (default 127.0.0.1:0).
	LoopbackAddr string
	// Listen, when set, opens the source server's listener in place of
	// net.Listen. Tests that run the server on a fake clock use it.
	Listen func(network, address string) (net.Listener, error)
	// SessionHeartbeat is how often a clustered node refreshes its shared
	// session rows (default 10s); SessionTTL is how long a row counts
	// without a refresh (default 45s).
	SessionHeartbeat time.Duration
	SessionTTL       time.Duration
	// ValidatePublicURL verifies a direct-delivery redirect destination resolves
	// only to public addresses (defaults to safefetch.ValidatePublicURL).
	ValidatePublicURL func(context.Context, string) error
	// DeliveryOutboundPolicy supplies the live routing policy for redirect
	// decisions (defaults to egress.Current).
	DeliveryOutboundPolicy func() egress.Policy
	// Now is the clock (tests).
	Now func() time.Time
}

func (o *Options) defaults() {
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	def(&o.IdleTimeout, 2*time.Minute)
	def(&o.StreamActivityTimeout, 12*time.Second)
	def(&o.WriteStallTimeout, o.IdleTimeout)
	def(&o.StoppedGrace, time.Minute)
	def(&o.PrepareTimeout, 90*time.Second)
	if o.AbandonedPrepareGrace == 0 {
		o.AbandonedPrepareGrace = 30 * time.Second
	}
	def(&o.ProbeTimeout, 30*time.Second)
	def(&o.FailoverTimeout, 90*time.Second)
	def(&o.PinInterval, 5*time.Minute)
	def(&o.ResumeRetention, 30*24*time.Hour)
	def(&o.IndexTimeout, 60*time.Second)
	def(&o.SpeedCheckInterval, 2*time.Second)
	def(&o.SpeedGrace, 20*time.Second)
	if o.SpeedThreshold <= 0 {
		o.SpeedThreshold = 0.8
	}
	if o.SpeedSlowChecks <= 0 {
		o.SpeedSlowChecks = 3
	}
	if o.MaxDownFailovers == 0 {
		o.MaxDownFailovers = 2
	}
	def(&o.SessionHeartbeat, 10*time.Second)
	def(&o.SessionTTL, 45*time.Second)
	if o.ConnectionsPerStream <= 0 {
		o.ConnectionsPerStream = defaultConnectionsPerStream
	}
	if o.MaxFailovers <= 0 {
		o.MaxFailovers = 6
	}
	if o.ChunkSize <= 0 {
		o.ChunkSize = 1 << 20
	}
	if o.ReadAhead <= 0 {
		o.ReadAhead = 4
	}
	if o.LoopbackAddr == "" {
		o.LoopbackAddr = "127.0.0.1:0"
	}
	if o.Now == nil {
		o.Now = time.Now
	}
}

// Manager implements core.Playback.
type Manager struct {
	detailBursts      core.DetailBurstTracker
	deliveryMu        sync.Mutex
	deliveryHosts     map[string]redirectHost
	identityLogs      identityRejectionLogs
	identityFailures  playbackIdentityFailures
	fileFailures      map[string]string
	openFailures      map[core.RatingKey]map[string]bool
	stalledMu         sync.Mutex
	stalledRanges     map[stalledReleaseKey]map[stalledFileRange]uint64
	stalledVersion    uint64
	subtitleScheduled map[string]bool
	subtitleRunning   bool
	channelWarmActive int
	sourceAccounting  sourceAccounting
	throughputMu      sync.Mutex
	throughputSamples []throughputSample
	// sourceCleanupBudget, when set, is the shutdown wait for in-flight
	// source cleanup. Production leaves it nil and uses
	// sourceCleanupShutdownWait. Tests install an already-expired context
	// so a blocked backend Close is detected by ordering, not by a timer
	// that can lose to a loaded machine.
	sourceCleanupBudget context.Context
	events              eventBus
	damageReports       damageReports
	deps                Deps
	opts                Options
	log                 *slog.Logger
	now                 func() time.Time
	warmProbeTimer      func(time.Duration) (<-chan time.Time, func())
	resume              *resumeStore
	resumeSaveMu        sync.Mutex
	resumeSaves         int
	resumeSaveIdle      chan struct{}
	playingResumes      *store.Outbox[resumeKey, playingResumeWrite]
	reg                 *registry // nil on a standalone server
	// titleInval broadcasts title invalidations (nil standalone).
	titleInval           *clusterbus.Invalidator
	bufs                 sync.Pool
	analysisBufs         sync.Pool
	swapLatency          swapLatencyWindow
	reserveConfigVersion atomic.Uint64
	readAheadLeadMu      sync.Mutex // before Manager.mu or session.mu; serializes shared lead changes
	warmBytes            atomic.Int64
	remoteDelivery       atomic.Pointer[func(RemoteDeliveryEvent)]
	articlePrefix        atomic.Bool // config Usenet.ServeArticlePrefix

	cfgMu sync.RWMutex
	cfg   config.Config

	mu             sync.Mutex
	draining       bool // SetDraining: refuse new sessions
	closed         bool
	standbyActive  int
	reserveActive  int
	sessions       map[string]*session
	byIdent        map[identity]*session
	tokens         map[string]*generation
	encoderInputs  map[string]*encoderInputScope
	previewInputs  sync.Map // scoped extraction URLs, removed at process exit
	flights        map[flightKey]*flight
	pending        map[int64]int
	pendingN       int
	reservations   map[identity]viewingReservation
	usenetClaims   map[*session]int
	channelGroups  map[identity]string
	velaReplays    map[identity]*velaReplay
	externalGroups map[string]externalGroup
	lastCaps       map[int64]core.ClientCaps
	warm           map[identity]*warmEntry
	warmRequests   map[warmBudgetKey][]time.Time
	warmFocus      *lru.Cache[warmViewerDevice, warmForegroundFocus]
	warmPlayProbes map[identity]int
	warmMisses     map[identity]time.Time // warm-ups that ended without a source (warmMissTTL)

	cancelAvailabilityVerify context.CancelFunc // guarded by mu
	pendingVersionSwitches   int                // guarded by mu

	abandonedPrepares map[*flight]flightKey
	cooldownFailures  *lru.Cache[flightKey, *core.PlaybackCooldownError]

	// onDemandWarmAt / onDemandWarmByAddon budget add-on streams opened
	// by warm-ups (onDemandWarmAdmit); lazily created under mu.
	onDemandWarmAt      map[int64]time.Time
	onDemandWarmByAddon map[string][]time.Time
	stalePrefers        map[stalePreferKey]stalePreference         // picked releases that fell back (stalePreferTTL)
	audioFallbacks      map[audioFallbackKey]time.Time             // releases accepted as audio fallback after exhausting candidates (audioFallbackTTL)
	namesake            *lru.Cache[core.RatingKey, namesakeAnswer] // cached namesake lookups (namesake.go)
	probedRuntimes      map[core.RatingKey]probedRuntime           // probed runtimes overriding stale metadata (namesake.go)
	episodeRuntimes     map[core.RatingKey]episodeRuntimeObservation

	pinReconcileMu sync.Mutex // serializes reconciliation through resume and payload cleanup
	pinSchedMu     sync.Mutex
	pinSched       pinSchedule // the last complete reconcile (see pinsSettled)
	// pinSweptWrites is the resume mutation count the last orphan sweep ran
	// after.
	pinSweptWrites atomic.Uint64
	pinMu          sync.Mutex
	livePins       map[string]int
	progressPins   map[string]bool
	pinsSwept      bool
	pinKick        chan struct{}

	// sharedMu guards one backend open per release payload. Distinct
	// sessions keep their own ids and stop independently.
	sharedMu sync.Mutex
	shared   map[string]*sharedHold

	plexMusicProbes sync.Map // keyed by track, selected source and byte size

	releaseProbeMu   sync.RWMutex
	releaseProbes    *lru.Cache[string, core.MediaInfo]
	releaseProbeKeys *lru.Cache[string, string]

	versionProbeMu       sync.Mutex
	versionProbeClosed   bool
	versionProbes        map[core.RatingKey]bool
	versionProbeAttempts map[versionProbeCandidate]versionProbeAttempt
	versionProbeCancel   context.CancelFunc
	versionProbeSem      chan struct{}
	versionProbeWG       sync.WaitGroup

	playbackWrites *store.Outbox[string, func(context.Context) error]

	versionPrechecks versionPrecheckRuns // picked-version checks run ahead of Play (version_precheck.go)

	srv     *http.Server
	baseURL string

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

var (
	_ core.Playback        = (*Manager)(nil)
	_ core.Prewarmer       = (*Manager)(nil)
	_ core.VariantPlayback = (*Manager)(nil)
	_ core.RemuxRequirer   = (*Manager)(nil)
)

// flightKey separates a plain Prepare from a PrepareVariant for a picked
// release: they must not share one resolution.
type flightKey struct {
	reuseID           string
	offerID           string
	offerAudio        string
	id                identity
	prefer            string
	exact             bool
	deferSupersession bool
	detail            bool
	unattended        bool
	discPrewarm       bool
	noVideoTranscode  bool
	clientCopyOnly    bool
	checkVideoCopy    bool
	fullKindProbe     bool
	kindAllowStereo   bool
	kindStereoMode    string
	copyMaxHeight     int
	copyMaxKbps       int
}

type warmBudgetKey struct {
	userID int64
	reason string
}

// activeFlightLocked returns an in-flight Prepare for id, if any.
func (m *Manager) activeFlightLocked(id identity) *flight {
	for k, f := range m.flights {
		match := k.id
		if !id.replacement {
			match.replacement = false
		}
		if match == id && !k.detail && !k.unattended && !k.discPrewarm {
			return f
		}
	}
	return nil
}

// hasFlightLocked reports whether any Prepare for id is in flight.
func (m *Manager) hasFlightLocked(id identity) bool {
	return m.activeFlightLocked(id) != nil
}

// flight is one in-progress Prepare shared by concurrent callers.
type flight struct {
	sources   *sourceLifetime
	addonPlay *core.OnDemandPlay
	done      chan struct{}
	sourced   chan struct{} // closed when Prepare starts opening a resolved release
	headers   plexHeaderProbe
	cancel    context.CancelFunc
	waiters   int
	detached  bool
	// playRequest: a play request (Prepare, or a bounded PrepareWithin
	// wait) joined, so the flight outlives its callers for a grace
	// (abandonFlightLocked). Surface plans and detail pages cancel at once.
	playRequest    bool
	warmForeground bool // Manager.mu
	preroll        bool
	// playAt is when the first play request joined (experience start time).
	playAt time.Time
	// attemptAt and canceledAt track the shared flight's first real play
	// request and when its last caller left. They are guarded by Manager.mu.
	attemptAt    time.Time
	attemptTrace string
	canceledAt   time.Time
	title        *core.Title // set by the prepare worker
	// abandoned counts the times the last caller left; a grace timer
	// acts only if no caller joined since it was armed.
	abandoned       int
	abandonDeadline time.Time
	abandonTimer    *time.Timer
	fallbackWaiters int
	sess            *session
	reused          *core.PlaySession // matched active source at admission
	failedSess      *session
	err             error

	deadlineExceeded bool // published with err when done closes
	// kind, when set, makes this flight open a non-catalogue plugin item
	// instead of resolving a catalogue title (spec §15.1).
	kind *core.KindInput
	// play marks the flight's work as a viewer's explicit Play
	// (core.ExplicitPlay) once a Play starts or joins it.
	play func()
}

// releaseLabel prefers the release name and falls back to the indexer.
func releaseLabel(r core.Release) string {
	if r.Name != "" {
		return r.Name
	}
	return r.Indexer
}

// attemptAllowed reports whether a zero-based candidate attempt is within
// Options.MaxAttempts (or unrestricted when MaxAttempts <= 0).
func (m *Manager) attemptAllowed(attempt int) bool {
	return m.opts.MaxAttempts <= 0 || attempt < m.opts.MaxAttempts
}

// cacheTitle is the display title stored with cache metadata.
func cacheTitle(t core.Title) string {
	if part, ok := t.AudiobookPart(); ok {
		label := t.Title
		if part.Number > 0 {
			label = fmt.Sprintf("Part %d", part.Number)
		}
		var chunks []string
		for _, value := range []string{part.Author, part.Book, label} {
			if value != "" {
				chunks = append(chunks, value)
			}
		}
		return strings.Join(chunks, " · ")
	}
	if t.HasEpisodeNumbering() {
		return fmt.Sprintf("%s · S%02dE%02d · %s", t.ShowTitle, t.Season, t.Episode, t.Title)
	}
	return t.Title
}

// noteCause records a coarse cache reason when the cache supports provenance.
func (m *Manager) noteCause(releaseID, cause string) {
	if releaseID == "" {
		return
	}
	if rec, ok := m.deps.Cache.(core.CacheProvenanceRecorder); ok {
		rec.RecordProvenance(core.CacheProvenance{ReleaseID: releaseID, Cause: cause})
	}
}

// noteWarmCause records the source and reason a speculative open established.
func (m *Manager) noteWarmCause(res *core.Resolution, src core.MediaSource, reason, title string) {
	if res == nil || src == nil {
		return
	}
	var cause string
	switch reason {
	case core.PrewarmDetail:
		cause = core.CacheCauseDetailWarm
	case core.PrewarmTrailer:
		cause = core.CacheCauseTrailerWarm
	case core.PrewarmPostPlay:
		cause = core.CacheCausePostPlay
	case core.PrewarmBrowse:
		cause = core.CacheCauseBrowseWarm
	case core.PrewarmNextEpisode:
		cause = core.CacheCauseNextEpisode
	default:
		return
	}
	if rec, ok := m.deps.Cache.(core.CacheProvenanceRecorder); ok {
		rec.RecordProvenance(core.CacheProvenance{ReleaseID: res.Release.ID, RatingKey: res.Title, File: src.Name(), Size: src.Size(), Source: releaseLabel(res.Release), Indexer: res.Release.Indexer, Origin: sourceOrigin(src, res.Release), Title: title, Cause: cause})
	}
}

// Pin reasons used with core.SegmentCache.
const (
	PinReasonLive       = "playback:live"
	PinReasonInProgress = "playback:inprogress"
)

// New starts a Manager: the loopback source server and its background
// loops (idle expiry, pin reconciliation). Call Close to stop it.
func New(deps Deps, cfg config.Config, opts Options) (*Manager, error) {
	switch {
	case deps.Resolver == nil:
		return nil, errors.New("playback: Resolver is required")
	case deps.Engine == nil:
		return nil, errors.New("playback: Engine is required")
	case deps.Transcoder == nil:
		return nil, errors.New("playback: Transcoder is required")
	case deps.Catalog == nil:
		return nil, errors.New("playback: Catalog is required")
	case deps.SelectProfile == nil:
		return nil, errors.New("playback: SelectProfile is required")
	}
	opts.defaults()
	if deps.Logger == nil {
		deps.Logger = slog.Default()
	}
	if deps.HLSLookup == nil {
		tr := deps.Transcoder
		deps.HLSLookup = func(id string) (core.HLSSession, bool) { return tr.Session(id) }
	}
	m := &Manager{
		deps:     deps,
		opts:     opts,
		log:      deps.Logger.With("component", "playback"),
		now:      opts.Now,
		cfg:      cfg,
		sessions: map[string]*session{},
		byIdent:  map[identity]*session{},
		tokens:   map[string]*generation{},
		flights:  map[flightKey]*flight{},
		pending:  map[int64]int{},
		lastCaps: map[int64]core.ClientCaps{},
		warm:     map[identity]*warmEntry{}, warmRequests: map[warmBudgetKey][]time.Time{}, warmMisses: map[identity]time.Time{},
		livePins:         map[string]int{},
		progressPins:     map[string]bool{},
		pinKick:          make(chan struct{}, 1),
		releaseProbes:    lru.New(lru.Options[string, core.MediaInfo]{MaxEntries: maxReleaseProbeCache}),
		releaseProbeKeys: lru.New(lru.Options[string, string]{MaxEntries: maxReleaseProbeCache}),
		versionProbes:    map[core.RatingKey]bool{},
		versionProbeSem:  make(chan struct{}, 1),
	}
	m.articlePrefix.Store(cfg.Usenet.ServeArticlePrefix)
	chunk := opts.ChunkSize
	m.bufs.New = func() any { b := make([]byte, chunk); return &b }
	m.analysisBufs.New = func() any { b := make([]byte, 8<<20); return &b }
	if deps.DB != nil {
		if opts.DataDir == "" {
			return nil, errors.New("playback: DataDir is required with DB")
		}
		rs, err := newResumeStore(deps.DB, opts.DataDir)
		if err != nil {
			return nil, err
		}
		if deps.Availability != nil {
			rs.hold(deps.Availability, m.log)
		}
		m.resume = rs
		m.registerReleaseProbeCache()
	}
	if deps.Cluster != nil {
		if deps.DB == nil {
			return nil, errors.New("playback: Cluster requires DB")
		}
		m.reg = newRegistry(m, deps.DB, deps.Cluster)
		m.startTitleInvalidation(deps.Cluster)
	}

	listen := opts.Listen
	if listen == nil {
		listen = net.Listen
	}
	ln, err := listen("tcp", opts.LoopbackAddr)
	if err != nil {
		if m.resume != nil {
			m.resume.close(context.Background())
		}
		m.titleInval.Close()
		return nil, fmt.Errorf("playback: loopback listen: %w", err)
	}
	m.baseURL = "http://" + ln.Addr().String()
	mux := http.NewServeMux()
	mux.HandleFunc("/src/{session}/{token}", m.serveLoopback)
	m.srv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          slog.NewLogLogger(m.log.Handler(), slog.LevelDebug),
	}
	// The manager's own loops (janitor, pins, speed checks) and the work
	// sessions detach onto it are named for the database census.
	m.ctx, m.cancel = context.WithCancel(perftrace.WithOrigin(context.Background(), "playback"))
	if m.resume != nil && m.resume.payload.asyncReservations {
		m.playingResumes = store.NewOutbox(store.OutboxOptions[resumeKey, playingResumeWrite]{
			SQLiteDB: m.resume.db,
			Name:     "active playback resume", Logger: m.log, Cap: maxHeldResumes,
			Timeout: 2 * time.Second, MinBackoff: 100 * time.Millisecond, MaxBackoff: 500 * time.Millisecond,
			Merge: mergePlayingResume, Retry: transientDatabaseOpen,
			Apply: func(ctx context.Context, _ resumeKey, w playingResumeWrite) error {
				return m.resume.putWithProbe(ctx, w.rec, w.nzb, w.info.Keyframes, w.info)
			},
		})
		m.playbackWrites = store.NewOutbox(store.OutboxOptions[string, func(context.Context) error]{
			SQLiteDB: m.resume.db,
			Name:     "playback metadata", Logger: m.log, Cap: 256,
			MinBackoff: 100 * time.Millisecond, MaxBackoff: 500 * time.Millisecond,
			Apply: func(ctx context.Context, _ string, write func(context.Context) error) error { return write(ctx) },
		})
	}

	m.wg.Add(4)
	go func() {
		defer m.wg.Done()
		if err := m.srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			m.log.Error("loopback server stopped", "err", err)
		}
	}()
	go func() { defer m.wg.Done(); m.janitor() }()
	go func() { defer m.wg.Done(); m.pinLoop() }()
	go func() { defer m.wg.Done(); m.speedLoop() }()
	if m.reg != nil {
		m.reg.start()
	}
	m.log.Info("loopback source server listening", "addr", ln.Addr().String())
	return m, nil
}

// Close stops every session, the loopback server and background loops.
func (m *Manager) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	m.cancel()
	inputs := make([]*encoderInputScope, 0, len(m.encoderInputs))
	for _, scope := range m.encoderInputs {
		inputs = append(inputs, scope)
	}
	for f := range m.abandonedPrepares {
		if f.abandonTimer != nil {
			f.abandonTimer.Stop()
			f.abandonTimer = nil
		}
	}
	clear(m.abandonedPrepares)
	if m.cooldownFailures != nil {
		m.cooldownFailures.Clear()
	}
	ids := make([]string, 0, len(m.sessions))
	for id := range m.sessions {
		ids = append(ids, id)
	}
	flights := make([]*flight, 0, len(m.flights))
	for _, f := range m.flights {
		flights = append(flights, f)
	}
	m.mu.Unlock()
	for _, f := range flights {
		f.cancel()
	}
	// No new inputs can be reserved after closed is set. Revoke existing
	// inputs outside m.mu because draining removes them from the registry.
	for _, scope := range inputs {
		scope.SealInput()
	}
	for _, id := range ids {
		m.Stop(id)
	}
	m.cancel()
	m.closeVersionProbes()
	err := m.srv.Close()
	// Loops exit on cancellation. Source cleanup is a separate budget: it
	// must not be extended by pin reconcile, registry sync, or resume flush,
	// and it must not wait for a backend Close that is still blocked.
	m.wg.Wait()
	m.versionProbeWG.Wait()
	cleanupCtx, cleanupCancel := m.sourceCleanupContext()
	cleanupErr := m.drainSourceCleanup(cleanupCtx)
	// Canceling the budget makes Err return Canceled even when the deadline
	// has not fired. An expired budget is the error from before that cancel.
	expired := cleanupCtx.Err()
	cleanupCancel()
	if cleanupErr != nil {
		err = errors.Join(err, fmt.Errorf("playback: source cleanup unfinished: %w", cleanupErr))
	}
	// A background fill can drop its generation ref, and therefore enter
	// Close, after the retirement goroutine has already released the cleanup
	// counter. An expired budget still has to report that blocked Close.
	// A live budget lets the fast drop finish before ownership is judged.
	if expired == nil {
		m.waitUntilSourcesSettled(sourceCleanupShutdownWait)
	} else if !m.sourcesSettled() && !errors.Is(err, expired) {
		err = errors.Join(err, fmt.Errorf("playback: source cleanup unfinished: %w", expired))
	}
	if m.reg != nil {
		m.reg.close()
	}
	m.titleInval.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	err = errors.Join(err, m.waitResumeProducers(ctx))
	cancel()
	if m.playingResumes != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err = errors.Join(err, m.playingResumes.Close(ctx))
		cancel()
	}
	if m.resume != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if herr := m.resume.close(ctx); herr != nil {
			m.log.Warn("playback: resume records outstanding at shutdown", "err", herr)
			err = errors.Join(err, herr)
		}
		cancel()
	}
	if m.playbackWrites != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err = errors.Join(err, m.playbackWrites.Close(ctx))
		cancel()
	}
	m.sourceAccounting.mu.Lock()
	pending := m.sourceAccounting.owners
	m.sourceAccounting.mu.Unlock()
	if pending != 0 {
		err = errors.Join(err, fmt.Errorf("playback: %d source responsibilities remain protected", pending))
	}
	return err
}

// waitUntilSourcesSettled polls until payload ownership and source
// responsibilities have drained, or d elapses. A blocked backend Close still
// reports as protected after the budget; a close that already left the wait
// group is not reported as lost.
func (m *Manager) waitUntilSourcesSettled(d time.Duration) {
	deadline := time.Now().Add(d)
	for {
		if m.sourcesSettled() || !time.Now().Before(deadline) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (m *Manager) sourcesSettled() bool {
	m.sourceAccounting.mu.Lock()
	owners := m.sourceAccounting.owners
	m.sourceAccounting.mu.Unlock()
	if owners != 0 {
		return false
	}
	return m.resume == nil || m.resume.payload.pendingError() == nil
}

// SetDraining stops (true) or resumes (false) admitting new playback
// sessions on this node. A draining node — about to restart for an update
// — keeps serving its existing sessions and their seeks, but a new Prepare
// or live TV tune fails with core.ErrStreamLimit so the client retries,
// reaching another node through another published connection.
func (m *Manager) SetDraining(draining bool) {
	m.mu.Lock()
	changed := m.draining != draining
	m.draining = draining
	if draining && m.cancelAvailabilityVerify != nil {
		m.cancelAvailabilityVerify()
	}
	m.mu.Unlock()
	if changed {
		if draining {
			m.log.Info("playback: draining: no new sessions on this node")
		} else {
			m.log.Info("playback: no longer draining")
		}
	}
}

// Draining reports whether SetDraining(true) is in effect.
func (m *Manager) Draining() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.draining
}

// ResumeOutboxStatus reports resume records held through a database
// outage; ok is false when records are written synchronously.
func (m *Manager) ResumeOutboxStatus() (st store.OutboxStatus, ok bool) {
	_ = m.waitResumeProducers(context.Background())
	if m.resume == nil || m.resume.held == nil {
		return st, false
	}
	return m.resume.held.Status(), true
}

func (m *Manager) beginResumeSave() {
	m.resumeSaveMu.Lock()
	if m.resumeSaves == 0 {
		m.resumeSaveIdle = make(chan struct{})
	}
	m.resumeSaves++
	m.resumeSaveMu.Unlock()
}

func (m *Manager) endResumeSave() {
	m.resumeSaveMu.Lock()
	m.resumeSaves--
	if m.resumeSaves == 0 {
		close(m.resumeSaveIdle)
		m.resumeSaveIdle = nil
	}
	m.resumeSaveMu.Unlock()
}

func (m *Manager) waitResumeProducers(ctx context.Context) error {
	m.resumeSaveMu.Lock()
	idle := m.resumeSaveIdle
	m.resumeSaveMu.Unlock()
	if idle == nil {
		return nil
	}
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// waitResumeSaves includes active selection replay for callers that inspect
// persisted resume state immediately after playback.
func (m *Manager) waitResumeSaves() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if m.waitResumeProducers(ctx) != nil || m.playingResumes == nil {
		return
	}
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for m.playingResumes.Depth() > 0 {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// errDraining is returned for new sessions while the node drains.
var errDraining = fmt.Errorf("%w: this server is restarting for an update; try again", core.ErrStreamLimit)

// SetConfig applies a new config snapshot (stream limits).
func (m *Manager) SetConfig(cfg config.Config) {
	m.readAheadLeadMu.Lock()
	defer m.readAheadLeadMu.Unlock()
	m.cfgMu.Lock()
	previousReadAhead := m.cfg.Cache.PlaybackReadAhead()
	previousDebridReadAhead := m.cfg.Debrid.ReadAheadChunks
	previousDebridChunk := m.cfg.Debrid.ChunkBytes
	m.cfg = cfg
	m.articlePrefix.Store(cfg.Usenet.ServeArticlePrefix)
	version := m.reserveConfigVersion.Add(1)
	m.cfgMu.Unlock()
	m.mu.Lock()
	for _, entry := range m.warm {
		entry.abort()
	}
	m.warm = map[identity]*warmEntry{}
	var sessions []*session
	if cfg.Cache.Mode == "off" || cfg.Cache.PlaybackReadAhead() < previousReadAhead || cfg.Debrid.ReadAheadChunks != previousDebridReadAhead || cfg.Debrid.ChunkBytes != previousDebridChunk {
		for _, s := range m.sessions {
			sessions = append(sessions, s)
		}
	}
	m.mu.Unlock()
	for _, s := range sessions {
		s.mu.Lock()
		s.reserve.mu.Lock()
		if s.reserve.configVersion < version {
			s.reserve.clearLocked(false)
		}
		s.reserve.mu.Unlock()
		if s.cur != nil && (cfg.Cache.Mode == "off" || cfg.Cache.PlaybackReadAhead() < previousReadAhead) {
			withdrawReadAheadLead(s.cur.src)
		}
		s.mu.Unlock()
	}
}

func (m *Manager) config() config.Config {
	m.cfgMu.RLock()
	defer m.cfgMu.RUnlock()
	return m.cfg
}

// UserStreamLimit is the number of concurrent streams a user may hold: the
// user's own limit, else the server default; 0 means unlimited.
func UserStreamLimit(cfg config.Config, u *core.User) int {
	switch {
	case u != nil && u.StreamLimit > 0:
		return u.StreamLimit
	case u != nil && u.StreamLimit < 0:
		return 0
	case cfg.Server.DefaultStreamLimit > 0:
		return cfg.Server.DefaultStreamLimit
	}
	return 0
}

// Article fetches borrow shared pool connections. Eight is a planning
// estimate for parallel reads, not a minimum number of sockets per stream.
const defaultConnectionsPerStream = 8

// PrimaryUsenetConnections is the configured capacity available for normal playback.
func PrimaryUsenetConnections(cfg config.Config) int {
	total := 0
	for _, p := range cfg.Usenet.Providers {
		if p.Enabled && !p.Backfill && p.Connections > 0 {
			total += p.Connections
		}
	}
	return total
}

// ServerStreamLimit returns the explicit cap or the Usenet-only estimate,
// rounded up so a partial group still gets a stream. Zero means unlimited.
func ServerStreamLimit(cfg config.Config, connsPerStream int) int {
	if cfg.Server.MaxStreams > 0 {
		return cfg.Server.MaxStreams
	}
	if connsPerStream <= 0 {
		connsPerStream = defaultConnectionsPerStream
	}
	total := PrimaryUsenetConnections(cfg)
	limit := total / connsPerStream
	if total%connsPerStream != 0 {
		limit++
	}
	return limit
}

type viewingReservation struct {
	core.PlaySession
	localOnly bool
}

// reserve claims a stream slot for a Prepare, enforcing per-user and
// server-wide limits. Sessions of the same user and client generally count as
// replaceable. WebDAV counts each file separately. A clustered node then
// checks the same limits against the whole cluster (see registry.admit).
func (m *Manager) reserve(ctx context.Context, user *core.User, caps core.ClientCaps, id identity) error {
	cfg := m.config()
	userLimit := UserStreamLimit(cfg, user)
	serverLimit := cfg.Server.MaxStreams
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return errors.New("playback: shutting down")
	}
	if m.draining {
		m.mu.Unlock()
		return errDraining
	}
	userN, total, children := m.reservationCountsLocked(id)
	group := m.channelGroups[id]
	if strings.HasPrefix(group, "broadcast-") {
		userLimit = 0
	} // Viewer admission already reserved this output.
	if group != "" && children >= 3 {
		m.mu.Unlock()
		return fmt.Errorf("%w: channel source overlap limit", core.ErrStreamLimit)
	}
	if userLimit > 0 && userN >= userLimit {
		m.mu.Unlock()
		m.emitConcurrencyExceeded(user, caps, id.key, userLimit, userN)
		return &core.ViewerStreamLimitError{Viewer: userLabel(user), InUse: userN, Limit: userLimit}
	}
	if serverLimit > 0 && total >= serverLimit {
		m.mu.Unlock()
		m.emitConcurrencyExceeded(user, caps, id.key, serverLimit, total)
		return &core.ServerStreamLimitError{Limit: serverLimit}
	}
	if m.reservations == nil {
		m.reservations = map[identity]viewingReservation{}
	}
	node := ""
	if m.reg != nil {
		node = m.reg.self
	}
	pending := core.PlaySession{
		ID: pendingID(node, id), Key: id.key, UserID: user.ID, Username: user.Username,
		ClientID: caps.ClientID, Client: caps, StartedAt: m.now(), PlaybackGroup: group,
		Liveness: core.SessionLivenessStarting, PreparedOnly: true,
		IndependentRead: id.staticRead || id.discNavigation,
	}
	localOnly := id.decisionHead || core.PlexDecision(ctx) && userLimit <= 0 && serverLimit <= 0
	m.reservations[id] = viewingReservation{PlaySession: pending, localOnly: localOnly}
	m.pending[user.ID]++
	m.pendingN++
	if m.cancelAvailabilityVerify != nil {
		m.cancelAvailabilityVerify()
	}
	m.mu.Unlock()
	// Yield any background version header probes immediately so playback
	// preparation never competes for connections or I/O.
	m.cancelVersionProbes()
	if m.reg == nil {
		return nil
	}
	if localOnly && !id.decisionHead {
		return nil
	}
	// A source joining this node's own channel group adds no unit.
	if group != "" && children > 0 {
		if !id.decisionHead {
			m.reg.pokeContext(ctx)
		}
		return nil
	}
	claim := unitRow{id: pending.ID, user: id.userID, client: clusterClientID(id), grp: group, kind: unitPending, data: sharedSnapshot(&pending), started: pending.StartedAt.UnixMilli()}
	if err := m.reg.admit(ctx, user, id, claim, userN, total, userLimit, serverLimit); err != nil {
		m.mu.Lock()
		m.unreserveLocked(id)
		m.mu.Unlock()
		if !core.PlexDecision(ctx) {
			m.reg.pokeContext(ctx)
		}
		if errors.Is(err, core.ErrStreamLimit) {
			lim, active := userLimit, userN
			if lim <= 0 {
				lim, active = serverLimit, total
			}
			m.emitConcurrencyExceeded(user, caps, id.key, lim, active)
		}
		return err
	}
	return nil
}

func (m *Manager) unreserveLocked(id identity) {
	userID := id.userID
	delete(m.reservations, id)
	if m.pending[userID]--; m.pending[userID] <= 0 {
		delete(m.pending, userID)
	}
	m.pendingN--
}

func userLabel(u *core.User) string {
	if u.Username != "" {
		return u.Username
	}
	if u.Title != "" {
		return u.Title
	}
	return fmt.Sprintf("user %d", u.ID)
}

func (m *Manager) prepareIdentity(userID int64, key core.RatingKey, caps core.ClientCaps, prefer string, exact, deferSupersession bool) identity {
	id := identity{userID: userID, clientID: caps.ClientID, key: key, surface: m.playbackSurface(string(caps.Protocol)), staticRead: caps.StaticRead}
	id.broadcastPreloadHeight = caps.ChannelPreloadMaxHeight()
	if caps.OpensReadyUHDChannelSource() {
		id.broadcastReadyRelease = caps.BroadcastReadyRelease
	}
	if deferSupersession && (exact || !isAutoVersionSelector(prefer)) {
		id.variant, id.exact = prefer, exact
	}
	return id
}

// Prepare resolves and opens a source for the user and client, enforcing
// stream limits, or returns the existing session for the same user, client
// and title. Concurrent calls for the same session share one resolution.
func (m *Manager) Prepare(ctx context.Context, user *core.User, key core.RatingKey, caps core.ClientCaps) (*core.PlaySession, error) {
	return m.prepareEntry(ctx, user, key, caps, "", false, false)
}

// PrepareSurface keeps a prepared source until its owning session opens or expires.
func (m *Manager) PrepareSurface(ctx context.Context, user *core.User, key core.RatingKey, caps core.ClientCaps, releaseID string, exact bool) (*core.PlaySession, error) {
	return m.PrepareSurfaceWithin(ctx, 0, user, key, caps, releaseID, exact)
}

// PrepareSurfaceWithin is PrepareSurface with the caller's wait bound. When the
// shared preparation is still running after a positive wait, it returns
// ErrPrepareSlow and the flight keeps running detached, so a retry joins it or
// reuses its result. A non-positive wait joins until completion or cancellation.
func (m *Manager) PrepareSurfaceWithin(ctx context.Context, wait time.Duration, user *core.User, key core.RatingKey, caps core.ClientCaps, releaseID string, exact bool) (*core.PlaySession, error) {
	if exact && releaseID == "" {
		return nil, core.ErrNotAvailable
	}
	ps, _, err := m.prepareOwnedWithin(ctx, wait, user, key, caps, releaseID, exact, true, false, "")
	return ps, err
}

// prepareEntry is Prepare plus an optional picked release (prefer != "").
// An existing session on a different release is replaced, never reused.
func (m *Manager) prepareEntry(ctx context.Context, user *core.User, key core.RatingKey, caps core.ClientCaps, prefer string, exact, deferSupersession bool) (*core.PlaySession, error) {
	ps, _, err := m.prepareOwnedEntry(ctx, user, key, caps, prefer, exact, deferSupersession)
	return ps, err
}

func (m *Manager) prepareOwnedEntry(ctx context.Context, user *core.User, key core.RatingKey, caps core.ClientCaps, prefer string, exact, deferSupersession bool) (*core.PlaySession, core.SourceRetirement, error) {
	return m.prepareOwnedWithin(ctx, 0, user, key, caps, prefer, exact, deferSupersession, false, "")
}

// PrepareWithin leaves a timed-out flight running for a subsequent retry.
// A non-positive wait joins until completion or client cancellation; the shared
// flight remains bounded by PrepareTimeout. This is still an explicit Play.
// The prepared source does not supersede the client's current session.
func (m *Manager) PrepareWithin(ctx context.Context, wait time.Duration, user *core.User, key core.RatingKey, caps core.ClientCaps, release string, exact bool) (*core.PlaySession, error) {
	if exact && release == "" {
		return nil, core.ErrNotAvailable
	}
	ps, _, err := m.prepareOwnedWithin(ctx, wait, user, key, caps, release, exact, true, true, "")
	return ps, err
}

// PrepareVersionSwitch uses regular source admission, retaining the active
// playback session if the admitted file has the same revision.
func (m *Manager) PrepareVersionSwitch(ctx context.Context, wait time.Duration, user *core.User, key core.RatingKey, caps core.ClientCaps, release string, exact bool, active string) (*core.PlaySession, error) {
	if exact && release == "" {
		return nil, core.ErrNotAvailable
	}
	ps, _, err := m.prepareOwnedWithin(ctx, wait, user, key, caps, release, exact, true, true, active)
	return ps, err
}

func (m *Manager) prepareOwnedWithin(ctx context.Context, wait time.Duration, user *core.User, key core.RatingKey, caps core.ClientCaps, prefer string, exact, deferSupersession, playRequested bool, reuseID string) (prepared *core.PlaySession, retired core.SourceRetirement, prepareErr error) {
	prepareStarted := time.Now()
	preroll := core.PrerollPreparation(ctx)
	if user == nil {
		return nil, nil, core.ErrUnauthorized
	}
	var storedTitle *core.Title
	if lookup, ok := m.deps.Catalog.(core.StoredTitleLookup); ok {
		if title, err := lookup.StoredTitle(ctx, key); err == nil && title != nil {
			storedTitle = title
			if title.IsFutureRelease(m.now()) && !m.HasPlaybackPin(key) && !m.arrLibraryDownloaded(ctx, key) {
				err := &core.UnreleasedError{Title: title.Title, Date: title.Released}
				if !preroll && (!deferSupersession || playRequested || core.ExplicitPlay(ctx) || core.IsPlaybackDelivery(ctx)) {
					m.ReportPlaybackFailure(ctx, user, key, title, caps, err)
				}
				return nil, nil, err
			}
		}
	}
	if prefer != "" && !exact && !m.HasPlaybackPin(key) && m.titleReleaseRejected(ctx, key, core.Release{ID: prefer}) {
		prefer = ""
	}
	id := m.prepareIdentity(user.ID, key, caps, prefer, exact, deferSupersession)
	id.decisionHead = core.PlexDecisionHEAD(ctx)
	id.discNavigation = core.DiscNavigation(ctx)
	id.automaticVersion = exact && core.AutomaticVersion(ctx)
	picked := prefer
	offer := core.PlaybackVersionOfferDetails(ctx, prefer)
	offerID := offer.Release.ID
	if reuseID != "" && exact && offer.ExactChoice {
		// The concrete target is already part of the switch identity.
		// Newly indexed facts about it must not start a second flight.
		offerID = ""
	}
	arrived, play := m.now(), !preroll && (!deferSupersession || playRequested)
	recordRefusal := play || core.ExplicitPlay(ctx) || core.IsPlaybackDelivery(ctx)
	if starts, ok := m.deps.Transcoder.(interface{ PlayStarts() func() }); ok && core.ExplicitPlay(ctx) &&
		!core.SpeculativeIndexerWork(ctx) && !core.IsBackgroundCheck(ctx) && !core.IsBackgroundAnalysis(ctx) {
		defer starts.PlayStarts()()
	}
	// A new Auto start must revisit local files after a passive preparation
	// or a stopped session. A paused seek or resume can reuse its source.
	recheckLocal := recordRefusal && !core.DiscNavigation(ctx) &&
		!core.SpeculativeIndexerWork(ctx) && !core.IsBackgroundCheck(ctx) && !core.IsBackgroundAnalysis(ctx) &&
		storedTitle != nil && m.mayHaveLocalFile(ctx, core.ResolveRequest{Title: storedTitle, Client: caps, User: user})
	selection, _ := core.PlaybackSourceDecision(ctx)
	var refusedSources map[*generation]bool
	fits := func(s *session, prefer string) bool {
		if !m.sessionFitsSelection(ctx, s, caps, prefer, exact) {
			return false
		}
		g := s.current()
		if refusedSources[g] {
			return false
		}
		if g != nil && g.filePlaybackFailure.Load() != nil && !caps.Download && !caps.StaticRead && !core.DiscNavigation(ctx) {
			return false
		}
		if g != nil && m.releaseNeedsStallVerification(key, g.releaseID()) && !caps.Download && !caps.StaticRead && s.id != reuseID {
			return false
		}
		if !recheckLocal || exact || !isAutoVersionSelector(prefer) || s.id == reuseID ||
			!m.ownerPinAllows(s, "") {
			return true
		}
		if g != nil && m.ownerChoiceCovers(s, g.releaseID()) {
			return true
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.checkedLocalFiles && s.viewerState != "stopped" && s.stopAt.IsZero() && !s.stoppedBySurface
	}
	matchesOffer := func(s *session) bool {
		return offerID == "" || (s.offer.Release.ID == offerID && s.offer.AudioLanguage == offer.AudioLanguage)
	}
	for {
		id.replacement = false
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return nil, nil, errors.New("playback: shutting down")
		}
		var promotedReplaced []string
		if !deferSupersession && picked != "" {
			variantID := id
			variantID.variant, variantID.exact = picked, exact
			if prep := m.byIdent[variantID]; prep != nil && matchesOffer(prep) {
				stale := !exact && m.pickedPreferenceStaleLocked(ctx, key, picked, m.now())
				if fits(prep, picked) || (stale && prep.prefer == picked && fits(prep, "")) {
					promotedReplaced = m.promotePreparedLocked(id, variantID, prep, caps.Protocol != "plex")
				}
			}
		}
		if prefer != "" && !exact && m.pickedPreferenceStaleLocked(ctx, key, prefer, m.now()) {
			entry := m.stalePrefers[stalePreferKey{key, prefer}]
			latchedPick := prefer
			retry := entry.ttl - m.now().Sub(entry.at)
			// Record after admission, outside m.mu, including when Auto reused
			// an existing session and never called Resolve.
			defer func() {
				entry.played = ""
				if prepared != nil && prepared.Resolution != nil {
					entry.played = prepared.Resolution.Release.ID
				}
				if prepareErr != nil {
					entry.reason += "; automatic preparation: " + prepareErr.Error()
				}
				m.recordPreferenceFallback(ctx, key, latchedPick, entry, retry, true)
			}()
			// The picked version fell back moments ago: this open is the
			// automatic choice (stale_prefer.go).
			prefer = ""
			if deferSupersession {
				id.variant = ""
			}
		}
		m.lastCaps[user.ID] = caps
		s := m.byIdent[id]
		if id.variant == "" && !id.exact && !id.discNavigation && id.clientID != "" && m.channelGroups[id] == "" &&
			isAutoVersionSelector(prefer) && !fits(s, prefer) {
			staged := id
			staged.replacement = true
			candidate := m.byIdent[staged]
			stage := candidate != nil || m.hasFlightLocked(staged)
			if s != nil {
				s.mu.Lock()
				stage = stage || !s.preparedOnly
				s.mu.Unlock()
			}
			if deferSupersession && stage {
				// An Auto re-decision can reject the current source on a tighter
				// cap. Keep that source addressable until the replacement is
				// admitted, including when the new search fails or is canceled.
				id, s = staged, candidate
			} else if !deferSupersession && fits(candidate, prefer) {
				promotedReplaced = append(promotedReplaced, m.promotePreparedLocked(id, staged, candidate, caps.Protocol != "plex")...)
				s = candidate
			}
		}
		if s == nil && deferSupersession && id.variant != "" {
			// Admission may already have promoted this exact selection.
			admittedID := id
			admittedID.variant, admittedID.exact = "", false
			if def := m.byIdent[admittedID]; fits(def, prefer) && matchesOffer(def) {
				s = def
			}
		}
		if s != nil {
			if fits(s, prefer) && matchesOffer(s) {
				s.setNoVideoTranscode(caps.NoVideoTranscode)
				s.notePickedSlot(ctx, prefer)
				now := m.now()
				if reuseID == "" && !m.sessionCountsForLimit(s, now) {
					cfg := m.config()
					userLimit := UserStreamLimit(cfg, user)
					serverLimit := cfg.Server.MaxStreams
					userN, total, _ := m.reservationCountsLocked(id)
					automaticUsenet := serverLimit == 0 && s.current().usesUsenet()
					if automaticUsenet {
						serverLimit = ServerStreamLimit(cfg, m.opts.ConnectionsPerStream)
						total = m.usenetCountLocked(id)
					}
					if userLimit > 0 && userN >= userLimit {
						m.mu.Unlock()
						m.stopReplaced(ctx, promotedReplaced)
						m.emitConcurrencyExceeded(user, caps, key, userLimit, userN)
						err := &core.ViewerStreamLimitError{Viewer: userLabel(user), InUse: userN, Limit: userLimit}
						if recordRefusal && !preroll {
							m.noteStreamRefusal(ctx, user, key, s.title, caps, arrived, err)
						}
						return nil, nil, err
					}
					if serverLimit > 0 && total >= serverLimit {
						m.mu.Unlock()
						m.stopReplaced(ctx, promotedReplaced)
						m.emitConcurrencyExceeded(user, caps, key, serverLimit, total)
						err := &core.ServerStreamLimitError{Limit: serverLimit}
						if automaticUsenet {
							err.UsenetConnectionsPerStream = m.opts.ConnectionsPerStream
						}
						if recordRefusal && !preroll {
							m.noteStreamRefusal(ctx, user, key, s.title, caps, arrived, err)
						}
						return nil, nil, err
					}
				}
				if !deferSupersession {
					promotedReplaced = append(promotedReplaced, m.promotePreparedLocked(id, id, s, caps.Protocol != "plex")...)
				}
				if play && s.id != reuseID {
					s.mu.Lock()
					restarting := s.viewerState == "paused" || s.viewerState == "stopped" || !s.stopAt.IsZero() || s.stoppedBySurface
					// A paused player with no viewer action for the away
					// threshold is "away": a re-request (a sleeping laptop's
					// tab waking and asking for a decision again) continues
					// this session instead of starting a new play. Keep its
					// paused state, action clock, and paused source intact;
					// a real playing timeline or media pull drives any
					// transition out of it.
					actionRef := s.lastActionAt
					if s.pausedAt.After(actionRef) {
						actionRef = s.pausedAt
					}
					away := core.PausedSessionAway(s.viewerState, actionRef, now)
					if (restarting && !away) || s.preparedOnly || (s.viewerState == "" && !s.claimed) {
						s.resetStartupDeliveryLocked()
					}
					if restarting && !away {
						// This is a new play, not another step in the old
						// recovery chain. Proven permanent failures remain
						// in openFailures and the resolver's bad-source store.
						s.invalidateDirectRetryLocked()
						s.resetTriedForNewPlayLocked()
						if s.viewerState != "paused" || s.stoppedBySurface {
							s.addonPlay.Cancel()
							s.addonPlay = &core.OnDemandPlay{}
						}
						s.setViewerStateLocked("", now)
						s.failovers, s.downFailovers, s.stallContinues = 0, 0, 0
						s.inputFailureReason = ""
						s.deliveredOutput, s.deliveredOutputAt = nil, time.Time{}
						if s.cur != nil {
							s.cur.loopbackFailure.Store(nil)
							s.alternates = s.cur.res.Alternates
						}
						// Its start counts from this Play. The earliest
						// request of an attempt that was paused or stopped
						// before a picture is not this Play's start.
						s.exp.newPlay(arrived)
					}
					s.mu.Unlock()
				}
				if recordRefusal && !preroll {
					m.admitForegroundWarmLocked(id)
					s.warmForeground = true
				}
				s.claimed = true
				if c := core.ClientQualityCapFrom(ctx); c.Set() {
					s.mu.Lock()
					s.clientCap = c
					s.mu.Unlock()
				}
				m.mu.Unlock()
				m.stopReplaced(ctx, promotedReplaced)
				// Track preferences and profile negotiation may take locks or
				// read storage. Check warm sources outside the manager lock.
				if selection.CheckVideoCopy != nil {
					if g := s.current(); g != nil && g.res != nil {
						if refusal := m.sourceCopyRejection(ctx, g.infoSnapshot(), g.res, caps); refusal != nil {
							if refusedSources == nil {
								refusedSources = make(map[*generation]bool)
							}
							refusedSources[g] = true
							m.recordTimelineContext(ctx, s, TimelineEvent{
								Kind:    "candidate",
								Level:   "info",
								Message: "Skipped candidate " + timelineReleaseName(g.res.Release),
								Detail:  refusal.Error(),
							})
							continue
						}
					}
				}
				s.touch(now)
				if play && s.id != reuseID {
					s.mu.Lock()
					s.exp.noteRequest(arrived)
					s.mu.Unlock()
				}
				if !core.PlexDecision(ctx) {
					m.reg.pokeContext(ctx)
				}
				return m.snapshotForAdmission(ctx, s, caps, prepareStarted, wait)
			}
			old := s.id
			m.mu.Unlock()
			m.stopReplaced(ctx, promotedReplaced)
			m.log.DebugContext(ctx, "source selection changed; replacing session", "session", old, "prefer", prefer)
			m.recordTimelineContext(ctx, s, TimelineEvent{
				Kind:    "quality",
				Level:   "info",
				Message: "Switching playback quality or version",
				Detail:  timelineStartDetail(ctx, caps, prefer),
			})
			m.stop(ctx, old)
			continue
		}
		break
	}
	// A chapter read can open an existing source but cannot trial-add one.
	// Play must be able to resolve independently if the read found nothing.
	detail := core.IndexerPurpose(ctx) == core.IndexerPurposeDetail
	unattended := core.UnattendedIndexerSearch(ctx)
	discPrewarm := core.DiscPrewarm(ctx)
	fk := flightKey{id: id, reuseID: reuseID, prefer: prefer, exact: exact, deferSupersession: deferSupersession, detail: detail, unattended: unattended, discPrewarm: discPrewarm, offerID: offerID, offerAudio: offer.AudioLanguage, noVideoTranscode: caps.NoVideoTranscode, clientCopyOnly: core.ClientConversionDisabled(ctx), checkVideoCopy: selection.CheckVideoCopy != nil}
	if fk.noVideoTranscode {
		fk.copyMaxHeight, fk.copyMaxKbps = caps.MaxHeight, caps.MaxBitrateKbps
	}
	f := m.flights[fk]
	if f == nil && !deferSupersession {
		// Join the bounded decision wait (PrepareWithin) already preparing
		// this selection rather than resolving and opening a second source.
		alt := fk
		alt.deferSupersession = true
		alt.id = m.prepareIdentity(user.ID, key, caps, prefer, exact, true)
		alt.id.discNavigation = id.discNavigation
		alt.id.automaticVersion = id.automaticVersion
		if f = m.flights[alt]; f != nil {
			fk = alt
		}
	}
	if f == nil && deferSupersession && reuseID == "" && !id.replacement {
		// An immediate admission may already be opening this same selection.
		alt := fk
		alt.deferSupersession = false
		alt.id.variant, alt.id.exact = "", false
		if f = m.flights[alt]; f != nil {
			fk = alt
		}
	}
	if f == nil && picked != prefer {
		// The open that found the pick stale is still preparing the
		// automatic choice under the pick's flight: join it.
		alt := fk
		alt.prefer = picked
		if deferSupersession {
			alt.id.variant = picked
		}
		if f = m.flights[alt]; f != nil {
			fk = alt
		} else if !deferSupersession {
			alt.deferSupersession = true
			alt.id.variant, alt.id.exact = picked, exact
			if f = m.flights[alt]; f != nil {
				fk = alt
			}
		}
	}
	if f == nil && m.cooldownFailures != nil {
		cacheKey := cooldownFlightKey(fk)
		if failure, ok := m.cooldownFailures.Get(cacheKey); ok {
			if m.now().Before(failure.Until) {
				m.mu.Unlock()
				return nil, nil, failure
			}
			m.cooldownFailures.Remove(cacheKey)
		}
	}
	warmForeground := recordRefusal && !detail && !unattended && !preroll
	if warmForeground {
		m.admitForegroundWarmLocked(id)
	}
	if f == nil {
		parent := context.WithoutCancel(ctx)
		if detail || unattended || discPrewarm || caps.BroadcastBitrateKbps > 0 {
			parent = ctx
		}
		wctx, cancel := m.startupContext(parent, caps, !detail && !unattended && !preroll)
		wctx, play := core.WithExplicitPlayLatch(wctx)
		f = &flight{addonPlay: &core.OnDemandPlay{}, sources: newSourceLifetime(user.ID, string(caps.Protocol), caps.ClientID), done: make(chan struct{}), sourced: make(chan struct{}), cancel: cancel, play: play, preroll: preroll}
		m.flights[fk] = f
		u := *user
		m.startFlight(wctx, f, fk, &u, caps)
	}
	if f.play != nil && core.ExplicitPlay(ctx) {
		f.play()
	}
	var prior *flight
	if play && caps.Protocol == "plex" && caps.ClientID != "" && !detail {
		prior = m.holdAbandonedPrepareLocked(ctx, id, f, caps, prefer, exact)
		if prior != nil {
			defer m.releaseAbandonedPrepare(prior)
		}
	}
	f.waiters++
	f.playRequest = f.playRequest || (recordRefusal && !detail && !unattended)
	f.warmForeground = f.warmForeground || warmForeground
	if play && f.playAt.IsZero() {
		f.playAt = arrived
	}
	// Intro preparation uses explicit source acquisition, but a real play
	// is the only waiter that can start the clock or record a failed start.
	if !preroll {
		f.noteAttempt(ctx, caps, recordRefusal, arrived)
	}
	m.mu.Unlock()
	var timeout <-chan time.Time
	if wait > 0 {
		remaining := wait
		if caps.Protocol == "webdav" {
			remaining -= time.Since(prepareStarted)
		}
		timer := time.NewTimer(remaining)
		defer timer.Stop()
		timeout = timer.C
	}

	select {
	case <-f.done:
		if f.err != nil {
			if f.preroll && !preroll {
				// The source work inherited the intro's request. Its miss
				// cannot answer Play, even if Play joined before it finished.
				if err := ctx.Err(); err != nil {
					return nil, nil, err
				}
				if wait > 0 {
					wait -= time.Since(prepareStarted)
					if wait <= 0 {
						return nil, nil, core.ErrPrepareSlow
					}
				}
				return m.prepareOwnedWithin(ctx, wait, user, key, caps, picked, exact, deferSupersession, playRequested, reuseID)
			}
			if wait > 0 && caps.Protocol == "webdav" && f.deadlineExceeded {
				if err := ctx.Err(); err != nil {
					return nil, f.sources, err
				}
				return nil, f.sources, core.ErrPrepareSlow
			}
			if prior != nil && canReuseAfterPrepareFailure(f.err) &&
				m.claimAbandonedPrepare(ctx, prior, id, user, caps, prefer, exact, deferSupersession, arrived) {
				return m.snapshotForAdmission(ctx, prior.sess, caps, prepareStarted, wait)
			}
			return nil, f.sources, f.err
		}
		if f.reused != nil {
			return f.reused, nil, ctx.Err()
		}
		if !deferSupersession && f.sess != nil {
			m.mu.Lock()
			replaced := m.promotePreparedLocked(id, f.sess.ident, f.sess, caps.Protocol != "plex")
			f.sess.claimed = true
			m.mu.Unlock()
			m.stopReplaced(ctx, replaced)
			m.reg.pokeContext(ctx)
		}
		if play {
			f.sess.mu.Lock()
			f.sess.exp.noteRequest(arrived)
			f.sess.mu.Unlock()
		}
		return m.snapshotForAdmission(ctx, f.sess, caps, prepareStarted, wait)
	case <-ctx.Done():
		m.mu.Lock()
		f.waiters--
		if f.waiters == 0 && !f.detached {
			f.noteCancellation(ctx.Err(), m.now())
			if caps.BroadcastBitrateKbps > 0 {
				m.cancelFlightLocked(fk, f)
			} else {
				m.abandonFlightLocked(fk, f)
			}
		}
		m.mu.Unlock()
		return nil, f.sources, ctx.Err()
	case <-timeout:
		m.mu.Lock()
		f.waiters--
		f.detached = true
		m.mu.Unlock()
		return nil, f.sources, core.ErrPrepareSlow
	}
}

// abandonFlightLocked handles a flight whose last caller gave up. One
// play request's cancellation must not decide for the next: the flight
// keeps running for AbandonedPrepareGrace so a following start or retry
// joins it. Only then, still unwanted, is it cancelled, or its prepared session
// released. A cancelled flight leaves m.flights at once, so a later
// caller starts a new one instead of inheriting context.Canceled.
func (m *Manager) abandonFlightLocked(fk flightKey, f *flight) {
	if !f.playRequest || m.opts.AbandonedPrepareGrace < 0 {
		m.cancelFlightLocked(fk, f)
		return
	}
	f.abandoned++
	gen := f.abandoned
	f.abandonDeadline = time.Now().Add(m.opts.AbandonedPrepareGrace)
	if fk.deferSupersession && f.kind == nil && fk.id.surface == m.playbackSurface("plex") {
		if m.abandonedPrepares == nil {
			m.abandonedPrepares = make(map[*flight]flightKey)
		}
		m.abandonedPrepares[f] = fk
	}
	if f.abandonTimer != nil {
		f.abandonTimer.Stop()
	}
	f.abandonTimer = time.AfterFunc(m.opts.AbandonedPrepareGrace, func() { m.expireAbandonedFlight(fk, f, gen) })
}

func (m *Manager) cancelFlightLocked(fk flightKey, f *flight) {
	delete(m.abandonedPrepares, f)
	if f.abandonTimer != nil {
		f.abandonTimer.Stop()
		f.abandonTimer = nil
	}
	if m.flights[fk] == f {
		delete(m.flights, fk)
	}
	f.addonPlay.Cancel()
	f.cancel()
}

func (m *Manager) expireAbandonedFlight(fk flightKey, f *flight, gen int) {
	m.mu.Lock()
	if f.abandoned != gen || f.fallbackWaiters > 0 {
		m.mu.Unlock()
		return
	}
	delete(m.abandonedPrepares, f)
	f.abandonTimer = nil
	if f.waiters > 0 || f.detached {
		m.mu.Unlock()
		return
	}
	select {
	case <-f.done:
	default:
		m.cancelFlightLocked(fk, f)
		m.mu.Unlock()
		return
	}
	s := f.sess
	if s == nil || s.claimed || m.sessions[s.id] != s {
		m.mu.Unlock()
		return
	}
	g := m.detachSessionLocked(s)
	m.mu.Unlock()
	ctx := perftrace.WithOrigin(context.Background(), "abandoned playback preparation")
	m.log.DebugContext(ctx, "abandoned preparation was not claimed; releasing it", "session", s.id, "key", fk.id.key)
	m.finishSessionStop(ctx, s, g)
}

// Keep the result long enough for a feature to follow its trailers.
const prerollHandoffWindow = 10 * time.Minute

func cooldownFlightKey(fk flightKey) flightKey {
	fk.deferSupersession = false
	fk.id.replacement = false
	fk.id.exact = false // fk.exact preserves explicit version selection.
	fk.id.variant = ""  // fk.prefer preserves the picked release.
	return fk
}

func (m *Manager) startFlight(ctx context.Context, f *flight, fk flightKey, user *core.User, caps core.ClientCaps) {
	done := perftrace.BeginBackgroundWork(ctx)
	go func() {
		defer done()
		m.runFlight(ctx, f, fk, user, caps)
	}()
}

func (m *Manager) runFlight(ctx context.Context, f *flight, fk flightKey, user *core.User, caps core.ClientCaps) {
	ctx = catalog.WithEpisodeTitleReads(ctx)
	ctx, reportThrottle := events.DeferThrottleImpact(ctx)
	defer reportThrottle(false)
	defer func() {
		if r := recover(); r != nil {
			m.mu.Lock()
			if m.flights[fk] == f {
				delete(m.flights, fk)
			}
			if m.byIdent[fk.id] == nil {
				delete(m.channelGroups, fk.id)
			}
			m.mu.Unlock()
			f.sess = nil
			f.err = fmt.Errorf("playback: prepare panic: %v", r)
			f.sources.seal()
		}
		f.cancel()
		close(f.done)
	}()
	s, err := m.prepare(ctx, fk.id, user, caps, fk.prefer, fk.exact, fk.deferSupersession, f.kind, f, fk.reuseID)
	f.deadlineExceeded = errors.Is(ctx.Err(), context.DeadlineExceeded)
	if errors.Is(context.Cause(ctx), core.ErrPlaybackSourceTimeout) && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
		err = core.ErrPlaybackSourceTimeout
	}
	if err != nil && core.ClientConversionDisabled(ctx) {
		err = frontend.ReportClientConversionRefusal(err, m.videoTranscodingOff())
	}
	m.mu.Lock()
	if m.flights[fk] == f {
		delete(m.flights, fk)
		var cooldown *core.PlaybackCooldownError
		if errors.As(err, &cooldown) && m.now().Before(cooldown.Until) && fk.id.clientID != "" &&
			!fk.detail && !f.preroll && (f.playRequest || !f.attemptAt.IsZero()) &&
			// A source that names no time lets a viewer ask again soon. The long
			// wait is what background work was told, and must not hold a Play.
			(!cooldown.Assumed || cooldown.Until.Sub(m.now()) <= time.Minute) {
			if m.cooldownFailures == nil {
				m.cooldownFailures = lru.New(lru.Options[flightKey, *core.PlaybackCooldownError]{MaxEntries: 512})
			}
			m.cooldownFailures.Add(cooldownFlightKey(fk), cooldown)
		}

	}
	if err != nil && m.byIdent[fk.id] == nil {
		delete(m.channelGroups, fk.id)
	}
	if err != nil {
		delete(m.abandonedPrepares, f)
		if f.abandonTimer != nil {
			f.abandonTimer.Stop()
			f.abandonTimer = nil
		}
	}
	if s != nil && f.warmForeground {
		s.warmForeground = true
	}
	playAt, attemptAt, canceledAt, preroll := f.playAt, f.attemptAt, f.canceledAt, f.preroll
	attemptTrace := f.attemptTrace
	m.mu.Unlock()
	reportThrottle(f.failedSess != nil && !preroll && !attemptAt.IsZero() && canceledAt.IsZero() && !core.SourceRetryAt(err).IsZero())
	if s != nil && (preroll || !playAt.IsZero() || !attemptAt.IsZero()) {
		s.mu.Lock()
		s.preparedForPreroll = preroll
		if !playAt.IsZero() {
			s.exp.noteRequest(playAt)
		}
		// A bounded surface prepare can return ErrPrepareSlow and the
		// client polls until a retry finds the session. Only the first
		// poll is the viewer's Play, and it is recorded as the attempt,
		// not as playAt; without it the start time would count from the
		// last poll. This also covers a real play joining an intro's
		// source flight while preparation is still in progress.
		if !attemptAt.IsZero() {
			s.exp.noteRequest(attemptAt)
		}
		s.mu.Unlock()
	}
	f.sess, f.err = s, err
	if err != nil {
		f.sources.seal()
		if preroll {
			return // Only the feature request can establish a failed start.
		}
		attemptCtx := ctx
		if attemptTrace != "" {
			attemptCtx = core.WithPlaybackRequestTrace(ctx, attemptTrace)
		}
		if s == nil && f.failedSess == nil && errors.Is(err, core.ErrStreamLimit) {
			title := f.title
			if f.kind != nil {
				title = f.kind.Title
			}
			m.noteStreamRefusal(attemptCtx, user, fk.id.key, title, caps, attemptAt, err)
			return
		}
		pending := errors.Is(err, core.ErrPrepareSlow) || errors.Is(err, core.ErrPreparing) ||
			errors.Is(err, core.ErrDownloadQueued) || errors.Is(err, core.ErrJobsBusy)
		// A settled exact choice that had to be queued could not start
		// on this Play. Keep the queue reason in History even though the
		// client can retry the same choice later.
		queuedChoice := errors.Is(err, core.ErrDownloadQueued) && core.PlaybackVersionOfferDetails(ctx, fk.prefer).ExactChoice
		if s == nil && !canceledAt.IsZero() {
			// The request may have stopped waiting while the shared source
			// flight was finishing. Keep only a settled result for History.
			if !pending || queuedChoice {
				m.notePlaybackAttempt(attemptCtx, user, fk.id.key, f.title, caps, attemptAt, canceledAt, err)
			}
			return
		}
		errSess := s
		if errSess == nil && f.failedSess != nil && !attemptAt.IsZero() && !cancellationOnly(err) && !pending {
			errSess = f.failedSess
			errSess.mu.Lock()
			errSess.preparedOnly = false
			errSess.exp.noteRequest(attemptAt)
			errSess.exp.failure = OwnerError(err)
			if events.DetailedPlaybackFailure(err) {
				errSess.exp.failure = events.PlaybackStartOutcome("open", err, errSess.title, errSess.exp.failure, user).Detail
			}
			errSess.mu.Unlock()
		}
		if errSess == nil && !attemptAt.IsZero() {
			m.reportPlaybackFailure(ctx, user, fk.id.key, f.title, caps, err, attemptAt)
			if (!pending || queuedChoice) && (m.deps.Events == nil || !events.DetailedPlaybackFailure(err)) {
				m.notePlaybackAttempt(attemptCtx, user, fk.id.key, f.title, caps, attemptAt, m.now(), err)
			}
		}
		m.emitEventContext(ctx, "error", errSess, err)
	}
}

func (m *Manager) prepare(ctx context.Context, id identity, user *core.User, caps core.ClientCaps, prefer string, exact, deferSupersession bool, kind *core.KindInput, f *flight, reuseID string) (_ *session, prepareErr error) {
	if caps.Download || caps.OriginalDownload {
		ctx = core.WithoutStartupArticle(ctx)
	}
	prepareAt := time.Now()
	if telemetry.Enabled() {
		spanCtx, span := telemetry.Start(ctx, telemetry.Interactive, "playback.prepare")
		ctx = spanCtx
		defer func() {
			if prepareErr != nil {
				span.SetStatus(codes.Error, "")
			}
			span.End()
		}()
	}
	sources := f.sources
	log := m.log.With("user", userLabel(user), "client", caps.ClientID, "key", id.key)
	reserved := reuseID == ""
	if reserved {
		if err := m.reserve(ctx, user, caps, id); err != nil {
			log.Info("stream limit", "err", err)
			return nil, err
		}
	} else {
		m.mu.Lock()
		if err := m.checkVersionSwitchLocked(reuseID, id); err != nil {
			m.mu.Unlock()
			return nil, err
		}
		m.pendingVersionSwitches++
		if m.cancelAvailabilityVerify != nil {
			m.cancelAvailabilityVerify()
		}
		m.mu.Unlock()
		defer func() {
			m.mu.Lock()
			m.pendingVersionSwitches--
			m.mu.Unlock()
		}()
		m.cancelVersionProbes()
	}
	registered := false
	defer func() {
		if reserved && !registered {
			m.releaseReservation(ctx, id)
		}
	}()

	var title *core.Title
	if kind != nil {
		// A plugin kind item is not in the catalogue: its projected Title
		// travels with the input.
		title = kind.Title
		if title == nil || title.Key != id.key {
			return nil, core.ErrNotFound
		}
	} else {
		var err error
		title, err = m.deps.Catalog.Get(ctx, id.key)
		if err != nil {
			return nil, fmt.Errorf("playback: title %s: %w", id.key, err)
		}
	}
	f.title = title
	if title == nil {
		return nil, core.ErrUnreleased
	}
	if title.IsFutureRelease(m.now()) && !m.HasPlaybackPin(title.Key) && !m.arrLibraryDownloaded(ctx, title.Key) {
		return nil, &core.UnreleasedError{Title: title.Title, Date: title.Released}
	}
	if title.Type == core.TypeShow || title.Type == core.TypeSeason {
		return nil, fmt.Errorf("playback: %s is a %s, not a playable item: %w", id.key, title.Type, core.ErrNotFound)
	}
	profile := m.selectProfile(caps, user, title.Key)
	s := newSession(randomID(16), id, user, caps, title, profileKey(profile), m.now())
	if !caps.NoPlaybackTelemetry && !core.IsBackgroundAnalysis(ctx) && !core.IsPlaybackProbe(ctx) && !id.decisionHead && !deferSupersession {
		ctx = core.WithPlaybackRead(ctx, core.PlaybackRead{
			PlayID: s.id, TitleKey: id.key.String(), TitleName: title.Title,
			ViewerID: s.user.ID, ViewerName: cmp.Or(s.user.Title, s.user.Username),
			DeviceID: caps.ClientID, DeviceName: cmp.Or(caps.DeviceName, caps.Device),
		})
	}
	s.threeDMode = profile.ThreeDMode
	s.profileAudioLanguage = m.profileAudioLanguage(profile, title)
	s.qualityOrder = profile.QualityOrder
	if f.addonPlay != nil {
		s.addonPlay = f.addonPlay
	}
	s.timelineEnabled = !core.IsBackgroundAnalysis(ctx)
	if core.PlexDecision(ctx) {
		s.decisionPending.Store(true)
		ctx = core.WithPlexDecisionHistory(ctx, s.retainDecisionHistory)
		ctx = core.WithPlexDecisionLogs(ctx, &s.decisionLogs)
		if m.resume != nil && !id.decisionHead {
			s.decisionSelectionVersion = m.resume.nextSelectionVersion(s.startedAt)
		}
	}
	timelineCtx := ctx
	ctx = core.WithLocalStartupWaitObserver(ctx, func(waited time.Duration) {
		if waited >= startupStallEvidence {
			m.recordTimelineContext(timelineCtx, s, TimelineEvent{
				Kind: "local_disk_wait", Level: "info",
				Message: fmt.Sprintf("Waited %d s for the disk", waited.Round(time.Second)/time.Second),
				Detail:  strconv.FormatInt(int64(waited.Round(time.Second)/time.Second), 10),
			})
		}
	})
	log = log.With("session", s.id)
	if kind != nil {
		s.kindOpen = kind.Open
		s.kindOpenCandidate = kind.OpenCandidate
		s.kindSourceID = kind.SourceID
	}
	s.sources = sources
	if kind == nil && !id.staticRead && !caps.Download && !core.PrerollPreparation(ctx) {
		s.trials = debrid.NewPlaybackTrials(m.protectPlayTrial(s))
	}
	defer func() {
		if !registered {
			sources.seal()
			if s.trials != nil {
				s.trials.Finish(nil, nil)
			}
		}
	}()
	s.preparedOnly = deferSupersession
	s.discPrewarm = core.DiscPrewarm(ctx)
	s.switchFrom = reuseID
	s.checkedLocalFiles = !core.SpeculativeIndexerWork(ctx) && !core.IsBackgroundCheck(ctx) && !core.IsBackgroundAnalysis(ctx)
	s.prefer = prefer
	s.clientCap = core.ClientQualityCapFrom(ctx)
	if selection, ok := core.PlaybackSourceDecision(ctx); ok && selection.Options.AllowStreamSizeLimit {
		s.sourceMaxWidth, s.sourceMaxHeight = selection.Options.MaxWidth, selection.Options.MaxHeight
	}
	s.offer = core.PlaybackVersionOfferDetails(ctx, prefer)
	s.notePickedSlot(ctx, prefer)
	s.exact = exact
	s.resetSpeed(m.now(), m.opts.SpeedGrace)
	m.mu.Lock()
	s.playbackGroup = m.channelGroups[id]
	m.mu.Unlock()
	m.recordTimelineContext(ctx, s, TimelineEvent{
		At:      s.startedAt,
		Kind:    "started",
		Level:   "info",
		Message: "Playback requested",
		Detail:  timelineStartDetail(ctx, caps, prefer),
	})

	openStart := time.Now()
	var g *generation
	var err error
	releaseClaim := func() {}
	admit := func(g *generation) error {
		if reuseID != "" {
			if active := m.matchVersionSwitchSource(s, g, reuseID); active != nil {
				f.reused = active
			}
			// A source being prepared for an existing player is not a
			// viewing unit. Claim capacity when the broker admits it.
			return nil
		}
		var err error
		releaseClaim, err = m.claimUsenetStream(ctx, s, g)
		return err
	}
	if kind != nil {
		g, err = m.openKindInitial(ctx, s, admit)
	} else {
		ctx = context.WithValue(ctx, prepareSourceReadyKey{}, sync.OnceFunc(func() { close(f.sourced) }))
		if caps.Protocol == "plex" {
			ctx = context.WithValue(ctx, plexHeaderProbeKey{}, &f.headers)
		}
		if caps.Protocol == "vela" && core.ExplicitPlay(ctx) {
			log.DebugContext(ctx, "Vela Play source preparation ready to resolve",
				"prepare_to_resolve_ms", openStart.Sub(prepareAt).Milliseconds())
		}
		g, err = m.selectInitial(allowStagedHealth(ctx, s), s, profile, admit)
	}
	if os.Getenv("ETHER_TRACE_PLAYBACK") != "" {
		var relID string
		var dur time.Duration
		if g != nil {
			relID = g.releaseID()
			dur = g.infoSnapshot().Duration
		}
		log.InfoContext(ctx, "playback trace: prepare.openInitial",
			"prefer", prefer,
			"exact", exact,
			"release", relID,
			"duration_s", int(dur.Seconds()),
			"open_ms", time.Since(openStart).Milliseconds(),
			"err", err,
		)
	}
	if err != nil {
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
		if !errors.Is(err, core.ErrStreamLimit) {
			f.failedSess = s
		}
		switch {
		case errors.Is(err, core.ErrForegroundOnly) && !core.ExplicitPlay(ctx):
			log.DebugContext(ctx, "speculative preparation left the source to Play", "err", err)
		case core.SourceRetryAt(err).IsZero():
			log.InfoContext(ctx, "prepare failed", "err", err)
		}
		if !exact && digitalReleaseSearchExhausted(err) &&
			m.deps.AwaitingDigitalRelease != nil && m.deps.AwaitingDigitalRelease(ctx, *title) &&
			!m.HasPlaybackPin(title.Key) && !m.arrLibraryDownloaded(ctx, title.Key) {
			var date time.Time
			if title.HomeReleased.After(m.now()) {
				date = title.HomeReleased
			}
			err = fmt.Errorf("%w: %w", &core.UnreleasedError{Title: title.Title, Date: date, ExpectedDigital: true}, err)
		}
		return nil, err
	}
	if f.reused != nil {
		if s.offer.SameTier {
			if core.PlexDecision(ctx) {
				m.recordTimelineContext(ctx, m.lookup(f.reused.ID), versionCopyTimelineEvent())
			} else {
				m.recordTimelineByID(ctx, f.reused.ID, versionCopyTimelineEvent())
			}
		}
		m.dropGeneration(g)
		return nil, nil
	}
	defer releaseClaim()

	s.adopt(g)
	// Pin before the session becomes visible: a Stop racing registration
	// (a replacing Prepare, Close) must find the pin it releases, or the
	// pin taken afterwards would never be dropped.
	m.pinLive(g.releaseID())

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		m.dropGeneration(g)
		m.unpinLive(g.releaseID())
		return nil, errors.New("playback: shutting down")
	}
	if reuseID != "" {
		if err := m.checkVersionSwitchLocked(reuseID, id); err != nil {
			m.mu.Unlock()
			m.dropGeneration(g)
			m.unpinLive(g.releaseID())
			return nil, err
		}
	}
	// Distinct picked-release flights can race to register the same
	// user/client/title. Keep the first completed session and discard the
	// losing source instead of overwriting byIdent and leaking a live stream.
	if existing := m.byIdent[id]; existing != nil {
		m.mu.Unlock()
		m.dropGeneration(g)
		m.unpinLive(g.releaseID())
		// Concurrent flights with different exactness must never let an exact
		// caller inherit a fallback-enabled session, even for the same release.
		current := existing.current()
		if existing.exact != exact || (prefer != "" && (current == nil || (current.releaseID() != prefer && (exact || existing.prefer != prefer)))) {
			return nil, core.ErrNotAvailable
		}
		return existing, nil
	}
	var replaced []string
	// Nobody waits for an abandoned flight: it must not end the client's
	// other playback, which may be the title it went on to.
	abandoned := f.waiters == 0 && !f.detached
	for _, o := range m.sessions {
		// Plex leaves cross-title supersession to the broker, which knows
		// whether the requests describe separate players on the same device.
		if caps.Protocol != "plex" && !deferSupersession && !abandoned && o.ident.userID == id.userID && o.ident.clientID == id.clientID && o.ident.surface == id.surface && o.ident.key != id.key {
			replaced = append(replaced, o.id)
		}
	}
	if reserved {
		m.unreserveLocked(id)
	}
	registered = true
	m.sessions[s.id] = s
	m.byIdent[id] = s
	s.mu.Lock()
	s.registered = true
	s.mu.Unlock()
	m.mu.Unlock()

	for _, old := range replaced {
		log.Debug("client switched titles; replacing session", "old", old)
		m.stop(ctx, old)
	}
	if !id.decisionHead {
		m.reg.pokeContext(ctx)
	}
	ginfo := g.infoSnapshot()
	if s.caps.ForcedOverrideApplied {
		log.Debug("forced device override replaced a runtime declaration", "device", s.caps.Device, "product", s.caps.Product)
	}
	if !s.discPrewarm {
		if core.PlexDecision(ctx) {
			if g.res != nil {
				m.noteSelectionProbe(s.ident.key, g.res, ginfo)
			}
			if s.ident.key.IsPluginKey() {
				m.noteItemProbeMemory(s.ident.key, ginfo)
			}
		} else {
			m.recordPreparedSource(ctx, s, g)
		}
		log.DebugContext(ctx, "playback session started", "release", g.res.Release.Name,
			"container", ginfo.Container, "size", g.src.Size(), "duration", ginfo.Duration, "estimated", ginfo.Estimated)
		m.emitEventContext(ctx, "start", s, nil)
	}
	m.watchStagedHealth(s, g)
	return s, nil
}

func (m *Manager) recordPreparedSource(ctx context.Context, s *session, g *generation) {
	m.saveResume(ctx, s, g)
	if rec, ok := m.deps.Cache.(core.CacheProvenanceRecorder); ok {
		rec.RecordProvenance(core.CacheProvenance{ReleaseID: g.releaseID(), RatingKey: s.title.Key, File: g.src.Name(), Size: g.src.Size(), Source: releaseLabel(g.res.Release), Indexer: g.res.Release.Indexer, Origin: sourceOrigin(g.src, g.res.Release), Title: cacheTitle(*s.title), Cause: core.CacheCausePlaying, Play: true})
	} else if c, ok := m.deps.Cache.(core.CachePlayRecorder); ok {
		c.RecordPlay(g.releaseID(), cacheTitle(*s.title), g.src.Size())
	}
}

// Check the opened file, not the cached menu entry, before returning the
// active session to a switch. The candidate never enters the live registry.
// A release-date hint applies only to a search with no eligible sources.
func digitalReleaseSearchExhausted(err error) bool {
	var language *core.RequiredAudioLanguageError
	var pin *core.PinnedReleaseError
	return searchExhausted(err) && !errors.As(err, &language) && !errors.As(err, &pin) &&
		!errors.Is(err, core.ErrVersionUnavailable) && !errors.Is(err, core.ErrStereoRequiresVersion) &&
		!errors.Is(err, core.ErrVideoTranscodingDisabled) && !errors.Is(err, core.ErrReleaseIdentity)
}

func (m *Manager) matchVersionSwitchSource(candidate *session, g *generation, id string) *core.PlaySession {
	active := m.lookup(id)
	if active == nil || candidate.ident.userID != active.ident.userID || candidate.ident.clientID != active.ident.clientID ||
		candidate.ident.surface != active.ident.surface || candidate.ident.key != active.ident.key {
		return nil
	}
	if currentGen := active.current(); currentGen != nil && currentGen.pluginAudioHeader {
		// A version switch may request conversion on the same file. Keep
		// the newly prepared generation and its request-specific probe.
		return nil
	}
	current := active.snapshot(m.now())
	if current.SourceReleaseID() != g.releaseID() || current.SegmentStart != segmentStart(candidate.title, g.res.Release, g.src, g.infoSnapshot().Duration) {
		return nil
	}
	revision := core.SourceRevision(current)
	if revision == "" || revision != core.SourceRevision(&core.PlaySession{Key: candidate.ident.key, Source: g.src}) {
		return nil
	}
	resolved := *g.res
	current.Resolution = &resolved
	return current
}

func (m *Manager) lookup(id string) *session {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sessions[id]
}

func (m *Manager) pauseRetention() time.Duration {
	if d := m.config().Server.PausedStreamRetention(); d > 0 {
		return d
	}
	if m.opts.PauseRetention > 0 {
		return m.opts.PauseRetention
	}
	return core.PausedSessionRetention
}

// sessionLiveness evaluates s under the shared core liveness rule.
func (m *Manager) sessionLiveness(s *session, now time.Time) core.SessionLiveness {
	if s == nil {
		return core.SessionLiveness{State: core.SessionLivenessStopped, Expired: true}
	}
	s.mu.Lock()
	in := core.SessionLivenessInput{
		Closed:           s.closed,
		PreparedOnly:     s.preparedOnly,
		StoppedBySurface: s.stoppedBySurface,
		BackgroundHeld:   s.preparedOnly && s.backgroundHold.active(now),
		StopAt:           s.stopAt,
		StartedAt:        s.startedAt,
		OpenedAt:         s.openedAt,
		IsHLS:            s.decision == core.DecisionTranscode || s.decision == core.DecisionRemux,
		ViewerState:      s.viewerState,
		PausedAt:         s.pausedAt,
		LastActionAt:     s.lastActionAt,
		LastProgressAt:   s.lastProgressAt,
		HasPosition:      !s.viewerAt.IsZero(),
		ActiveReads:      s.activeReads.Load(),
		MediaBytes:       s.mediaBytes.Load(),
		LastMediaAt:      s.lastMediaAt,
		LastActive:       s.lastActive,
		LastPreroll:      s.lastPreroll,
		StartupGrace:     m.opts.StreamActivityTimeout,
		IdleTimeout:      m.opts.IdleTimeout,
		PauseRetention:   m.pauseRetention(),
	}
	if s.preparedOnly && s.preparedForPreroll {
		// Cinema trailers can outlast the usual abandoned-start window.
		in.AbandonedAfter = prerollHandoffWindow
	}
	encodedOutput := s.encodedOutput
	staged := s.switchFrom != ""
	s.mu.Unlock()
	hasEncoder := false
	if m.deps.HLSLookup != nil {
		if hls, ok := m.deps.HLSLookup(s.id); ok && hls != nil {
			hasEncoder = true
			in.IsHLS = true
			if _, progressive := hls.(core.HTTPSession); !progressive || !encodedOutput {
				var la time.Time
				if tracker, ok := hls.(core.MediaAccessTracker); ok {
					la = tracker.LastMediaAccess()
				} else {
					la = hls.LastAccess()
				}
				if la.After(in.LastMediaAt) {
					in.LastMediaAt = la
				}
			}
		}
	}
	// Progress can arrive before the first segment, or after the encoder
	// has moved to another source. Age those sessions using the media
	// evidence and the existing startup and idle deadlines.
	noMedia := in.ActiveReads == 0 && in.MediaBytes == 0 && in.LastMediaAt.IsZero()
	if (in.IsHLS || encodedOutput) && (!hasEncoder || noMedia) && in.ViewerState != "paused" {
		in.LastProgressAt = time.Time{}
		in.HasPosition = false
		if in.ViewerState == "playing" {
			in.ViewerState = ""
		}
	}
	l := core.EvaluateSessionLiveness(in, now)
	if staged && l.State == core.SessionLivenessStarting {
		l.State = core.SessionLivenessIdle
		return l
	}
	return sourceLiveness(s, l, now)
}

// sessionCountsForLimit reports whether s occupies a stream-limit slot under
// the shared liveness rule and any surface-specific retention.
func (m *Manager) sessionCountsForLimit(s *session, now time.Time) bool {
	return s != nil && !s.rawTicket && !s.ident.decisionHead && m.sessionLiveness(s, now).CountsForLimit()
}

func sourceLiveness(s *session, l core.SessionLiveness, now time.Time) core.SessionLiveness {
	if g := s.current(); g != nil && !l.Expired && l.State == core.SessionLivenessIdle &&
		g.usenetReadUntil.Load() > now.UnixNano() {
		l.State = core.SessionLivenessStarting
	}
	id := s.ident
	// A warm range source can serve its next range without a new Prepare.
	if !l.Expired && (id.surface == "webdav" || id.staticRead) &&
		(l.State == core.SessionLivenessIdle || l.State == core.SessionLivenessPaused) {
		l.State = core.SessionLivenessOpen
	}
	return l
}

// SessionActive reports whether a playback session occupies a stream-limit slot.
func (m *Manager) SessionActive(id string) bool {
	return m.sessionCountsForLimit(m.lookup(id), m.now())
}

// SessionVisible reports whether a playback session is visible in Activity and
// Overview under the shared liveness rule (playing or explicitly paused).
func (m *Manager) SessionVisible(id string) bool {
	return m.sessionLiveness(m.lookup(id), m.now()).Visible()
}

// SessionLiveness reports the current liveness state of a playback session.
func (m *Manager) SessionLiveness(id string) core.SessionLivenessState {
	return m.sessionLiveness(m.lookup(id), m.now()).State
}

// BeginMediaRead records an active client media or segment read and returns
// a function to call when the response ends.
func (m *Manager) BeginMediaRead(id string) func() {
	s := m.lookup(id)
	if s == nil {
		return func() {}
	}
	s.activeReads.Add(1)
	s.touchMedia(m.now())
	return func() {
		s.activeReads.Add(-1)
		s.touchMedia(m.now())
	}
}

// TrackEncodedDelivery attaches an encoder media response to its
// source session. Only successful client writes count as media, and the
// response keeps the session active until the writer is finished.
func (m *Manager) TrackEncodedDelivery(id string) (record func(int), finish func()) {
	return m.TrackEncodedDeliveryContext(context.Background(), id)
}

// TrackEncodedDeliveryContext attributes deferred playback diagnostics to the
// media response that delivers the encoder output.
func (m *Manager) TrackEncodedDeliveryContext(ctx context.Context, id string) (record func(int), finish func()) {
	s := m.lookup(id)
	if s == nil {
		return func(int) {}, func() {}
	}
	s.mu.Lock()
	s.encodedOutput = true
	s.mu.Unlock()
	active := false
	return func(n int) {
			if !active {
				active = true
				s.activeReads.Add(1)
			}
			s.recordMediaBytes(n, m.now())
			if n > 0 {
				m.recordDeliveredRelease(ctx, s, s.current())
			}
		}, func() {
			if active {
				now := m.now()
				m.recordEncodedOutput(s, now)
				s.touchMedia(now)
				s.activeReads.Add(-1)
			}
		}
}

// TrackStartupSegment binds successful segment completion to the source
// active when the response began.
func (m *Manager) TrackStartupSegment(id string) func() {
	s := m.lookup(id)
	if s == nil {
		return func() {}
	}
	g := s.current()
	return func() {
		s.noteStartupMedia(g, m.now())
		s.warm.mu.Lock()
		if s.warm.gen == g && s.warm.lo == 0 && len(s.warm.parts) > 0 {
			s.warm.cancel()
			s.warm.clearPartsFrom(0)
		}
		s.warm.mu.Unlock()
	}
}

// Record output at the shared media response boundary. A new decision or a
// newly spawned encoder alone does not prove that its output reached a viewer.
func (m *Manager) recordEncodedOutput(s *session, at time.Time) {
	hls, ok := m.deps.HLSLookup(s.id)
	if !ok || hls == nil {
		return
	}
	var encoder *core.EncoderStatus
	switch source := hls.(type) {
	case interface{ DeliveredEncoderStatus() *core.EncoderStatus }:
		encoder = source.DeliveredEncoderStatus()
	case interface{ EncoderStatus() *core.EncoderStatus }:
		encoder = source.EncoderStatus()
	}
	if encoder == nil || encoder.Decision.Kind == "" || encoder.Phase == "released" || encoder.Phase == "starting" {
		return
	}
	s.mu.Lock()
	if s.closed || at.Before(s.deliveredOutputAt) || s.cur == nil {
		s.mu.Unlock()
		return
	}
	height := encoder.OutputHeight
	if height == 0 {
		info := s.cur.infoSnapshot()
		height = projectOutput(info, encoder.Decision, true, encoder, 0).VideoHeight
	}
	delivery := core.PlayDelivery{
		Decision: encoder.Decision.Kind, AudioCopy: encoder.Decision.AudioCopy,
		Processor: encoder.Processor, Height: height, SoftwareEncodeReason: encoder.SoftwareEncodeReason,
	}
	changed := s.deliveredOutput == nil || *s.deliveredOutput != delivery
	s.deliveredOutputAt = at
	if changed {
		s.deliveredOutput = &delivery
	}
	s.mu.Unlock()
	if changed {
		m.emitEvent("delivery", s, nil)
	}
}

// ObserveAudioShaping records client telemetry on the active source.
func (m *Manager) ObserveAudioShaping(id string, state core.AudioShapingState) {
	if s := m.lookup(id); s != nil {
		s.mu.Lock()
		s.audioShaping = &state
		s.observedAudioEffects |= state.Effects()
		s.mu.Unlock()
	}
}

// Session returns a snapshot of a live session.
func (m *Manager) Session(id string) (*core.PlaySession, bool) {
	s := m.lookup(id)
	if s == nil {
		return nil, false
	}
	return m.snapshotWithEncoder(s, m.now()), true
}

func (m *Manager) snapshotWithLiveness(s *session, now time.Time) *core.PlaySession {
	ps := s.snapshot(now)
	liveness := m.sessionLiveness(s, now)
	ps.Liveness = liveness.State
	if liveness.Expired {
		ps.Liveness = core.SessionLivenessStopped
	}
	return ps
}

func (m *Manager) snapshotWithEncoder(s *session, now time.Time) *core.PlaySession {
	ps := m.snapshotWithLiveness(s, now)
	if m.deps.HLSLookup == nil {
		return ps
	}
	hls, ok := m.deps.HLSLookup(s.id)
	if !ok || hls == nil {
		return ps
	}
	if source, ok := hls.(interface{ EncoderStatus() *core.EncoderStatus }); ok {
		ps.Encoder = source.EncoderStatus()
		if e := ps.Encoder; e != nil {
			s.mu.Lock()
			if !s.viewerAt.IsZero() {
				p := s.viewerPosition
				e.PlayerPosition = &p
			}
			e.RecoveryReason, e.Runway = s.encoderRecoveryReason, s.encoderRunway
			s.mu.Unlock()
			ps.Decision, ps.DecisionVideoCopy, ps.DecisionAudioCopy = e.Decision.Kind, e.Decision.VideoCopy, e.Decision.AudioCopy
			ps.DecisionReason = e.Decision.Reason
			decision := e.Decision
			ps.DeliveryDecision = &decision
			ps.AudioEffects = decision.AppliedAudioEffects() | ps.AudioShaping.Effects()
		}
	}
	return ps
}

// SessionFor finds the live session of a client for a title.
func (m *Manager) SessionFor(userID int64, clientID string, key core.RatingKey) (*core.PlaySession, bool) {
	m.mu.Lock()
	s := m.byIdent[identity{userID: userID, clientID: clientID, key: key}]
	m.mu.Unlock()
	if s == nil {
		return nil, false
	}
	return s.snapshot(m.now()), true
}

// PlexSessionForPart finds the newest Plex source belonging to this viewer.
// A variant part may only reuse the release that it names.
func (m *Manager) PlexSessionForPart(userID int64, key core.RatingKey, release string) (*core.PlaySession, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var best *session
	for _, s := range m.sessions {
		if s.closed || s.ident.decisionHead || s.ident.surface != "" || s.ident.userID != userID || s.ident.key != key {
			continue
		}
		s.mu.Lock()
		prepared := s.preparedOnly
		s.mu.Unlock()
		if prepared {
			continue
		}
		if g := s.current(); g == nil || (release != "" && g.releaseID() != release) {
			continue
		}
		if best == nil || s.startedAt.After(best.startedAt) || (s.startedAt.Equal(best.startedAt) && s.id > best.id) {
			best = s
		}
	}
	if best == nil {
		return nil, false
	}
	return best.snapshot(m.now()), true
}

func (m *Manager) SessionForSurface(surface string, userID int64, clientID string, key core.RatingKey, release string, exact bool) (*core.PlaySession, bool) {
	return m.sessionForSurface(surface, userID, clientID, key, release, exact, false)
}

func (m *Manager) SessionForStaticRead(surface string, userID int64, clientID string, key core.RatingKey, release string, exact bool) (*core.PlaySession, bool) {
	return m.sessionForSurface(surface, userID, clientID, key, release, exact, true)
}

func (m *Manager) sessionForSurface(surface string, userID int64, clientID string, key core.RatingKey, release string, exact, staticRead bool) (*core.PlaySession, bool) {
	surf := m.playbackSurface(surface)
	m.mu.Lock()
	s := m.byIdent[identity{userID: userID, clientID: clientID, key: key, surface: surf, staticRead: staticRead, variant: release, exact: exact}]
	if s == nil && release != "" {
		if def := m.byIdent[identity{userID: userID, clientID: clientID, key: key, surface: surf, staticRead: staticRead}]; def != nil && !def.closed {
			selection := core.SessionSelection{Purpose: core.ReuseSession, Release: release, Exact: exact}
			if g := def.current(); g != nil && selection.Prefers(core.SessionCandidate{Release: g.releaseID()}, nil) {
				s = def
			}
		}
	}
	if s == nil && !exact {
		selection := core.SessionSelection{
			Purpose: core.ReuseSession, Release: release,
			Scope: &core.SessionScope{Surface: surf, Viewer: userID, ClientID: clientID, Title: key},
		}
		var best *core.SessionCandidate
		for id, cand := range m.byIdent {
			if cand == nil || cand.closed || id.decisionHead || id.discNavigation || id.staticRead != staticRead {
				continue
			}
			cand.mu.Lock()
			candidate := core.SessionCandidate{
				ID: cand.id, Surface: id.surface, Viewer: id.userID, ClientID: id.clientID,
				Title: id.key, Opened: !cand.preparedOnly, StartedAt: cand.startedAt,
			}
			g := cand.cur
			cand.mu.Unlock()
			if g != nil {
				candidate.Release = g.releaseID()
				if selection.Prefers(candidate, best) {
					s, best = cand, &candidate
				}
			}
		}
	}
	m.mu.Unlock()
	if s == nil {
		return nil, false
	}
	return s.snapshot(m.now()), true
}

// SessionForSurfaceClient finds the live session for this surface and
// client, including variant-scoped identities that SessionFor misses. A
// client can hold a prepared variant next to the source it opened: the
// opened one wins, and among several the latest started.
func (m *Manager) SessionForSurfaceClient(surface string, userID int64, clientID string, key core.RatingKey) (*core.PlaySession, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	surf := m.playbackSurface(surface)
	now := m.now()
	var best *core.PlaySession
	for _, s := range m.byIdent {
		if s == nil || s.ident.decisionHead || s.ident.userID != userID || s.ident.clientID != clientID || s.ident.key != key || s.ident.surface != surf {
			continue
		}
		snap := s.snapshot(now)
		if best == nil || (best.PreparedOnly && !snap.PreparedOnly) || (best.PreparedOnly == snap.PreparedOnly && snap.StartedAt.After(best.StartedAt)) {
			best = snap
		}
	}
	return best, best != nil
}

// HasLiveSessionWithClientPrefix checks the lifetime of a group of prepared
// client variants using the existing playback session registry.
func (m *Manager) HasLiveSessionWithClientPrefix(prefix string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	for _, s := range m.sessions {
		if strings.HasPrefix(s.ident.clientID, prefix) && !m.sessionLiveness(s, now).Expired {
			return true
		}
	}
	return false
}

// MarkSurfaceOpened changes Activity visibility only after broker admission.
func (m *Manager) MarkSurfaceOpened(id string) bool {
	return m.setSurfacePrepared(id, false)
}

// MarkSurfacePrepared hides a source after its final frontend session stops
// while another scoped plan still holds the source lease.
func (m *Manager) MarkSurfacePrepared(id string) bool {
	return m.setSurfacePrepared(id, true)
}

func (m *Manager) setSurfacePrepared(id string, prepared bool) bool {
	m.mu.Lock()
	s := m.sessions[id]
	if s == nil {
		m.mu.Unlock()
		return false
	}
	now := m.now()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		m.mu.Unlock()
		return false
	}
	if !prepared && s.ident.replacement && m.byIdent[s.ident] == s {
		// The broker has taken ownership. Leave disposal of the old source
		// to its session lease, which may still be serving a handover.
		current := s.ident
		current.replacement = false
		delete(m.byIdent, s.ident)
		m.byIdent[current] = s
		s.alias, s.hasAlias = current, true
	}
	m.noteVelaReplaySurfaceLocked(s, prepared)
	m.mu.Unlock()
	changed := s.preparedOnly != prepared
	if !prepared && (changed || s.stoppedBySurface || !s.stopAt.IsZero() || s.viewerState == "stopped") {
		s.resetStartupDeliveryLocked()
	}
	s.preparedOnly = prepared
	if !prepared {
		s.switchFrom = ""
	}
	if prepared {
		s.reserveRevision++
		s.addonPlay.Cancel()
		s.stoppedBySurface = true
		s.cancelReadAheadPreparationLocked()
		s.reserve.stop()
	} else {
		s.stoppedBySurface = false
		s.openedAt = now
		s.lastActive = now
		s.stopAt = time.Time{}
		if s.viewerState == "stopped" {
			s.setViewerStateLocked("", now)
		}
	}
	g := s.cur
	s.mu.Unlock()
	if prepared {
		m.withdrawSessionReadAheadLead(s, g)
	}
	if !s.decisionPending.Load() {
		m.reg.poke()
	}
	if changed {
		m.emitEvent("surface", s, nil)
	}
	return true
}

// addBuffered reports how far media is ready ahead of the current playhead.
// HLS sessions publish a decoded buffer; direct sources report downloaded
// read-ahead bytes.
func (m *Manager) addBuffered(ps *core.PlaySession) {
	if ps == nil {
		return
	}
	if m.deps.HLSLookup != nil {
		if hls, ok := m.deps.HLSLookup(ps.ID); ok && hls != nil {
			if src, ok := hls.(core.RecoveryBufferSource); ok {
				b := src.RecoveryBuffer()
				if b.ReadyUntil > b.Position {
					ps.BufferedUntil = b.ReadyUntil
					ps.BufferedBytes = bytesForDuration(ps.Info, b.ReadyUntil-b.Position)
					return
				}
			}
		}
	}
	src, ok := ps.Source.(core.BufferedSource)
	if !ok {
		return
	}
	ps.BufferedBytes = src.BufferedAhead()
	if ps.BufferedBytes <= 0 || ps.Info.Size <= 0 || ps.Info.Duration <= 0 {
		return
	}
	ahead := time.Duration(float64(ps.BufferedBytes) / float64(ps.Info.Size) * float64(ps.Info.Duration))
	pos := time.Duration(0)
	if ps.ViewOffset != nil {
		pos = time.Duration(*ps.ViewOffset) * time.Millisecond
	}
	ps.BufferedUntil = pos + ahead
}

// addReserved counts a completed source reserve (reserve.go) as read-ahead
// for direct play, like the engine's own play-ahead. An HLS session keeps its
// published-segment buffer, which is what the player can actually use.
func (m *Manager) addReserved(s *session, ps *core.PlaySession) {
	if ps == nil {
		return
	}
	if m.deps.HLSLookup != nil {
		if hls, ok := m.deps.HLSLookup(ps.ID); ok && hls != nil {
			return
		}
	}
	g := s.current()
	r := &s.reserve
	r.mu.Lock()
	until := r.until
	done := !r.running && r.generation == g && g != nil
	r.mu.Unlock()
	if !done || until <= ps.BufferedUntil {
		return
	}
	pos := time.Duration(0)
	if ps.ViewOffset != nil {
		pos = time.Duration(*ps.ViewOffset) * time.Millisecond
	}
	if until <= pos {
		return
	}
	ps.BufferedUntil = until
	ps.BufferedBytes = max(ps.BufferedBytes, bytesForDuration(ps.Info, until-pos))
}

func bytesForDuration(info core.MediaInfo, d time.Duration) int64 {
	if d <= 0 || info.Size <= 0 || info.Duration <= 0 {
		return 0
	}
	return int64(float64(info.Size) * float64(d) / float64(info.Duration))
}

// PlayingCopies reads current sources for one title from local sessions.
func (m *Manager) PlayingCopies(key core.RatingKey) []core.PlayingCopy {
	m.mu.Lock()
	var sessions []*session
	for _, session := range m.sessions {
		if session.ident.key == key {
			sessions = append(sessions, session)
		}
	}
	m.mu.Unlock()

	now := m.now()
	var copies []core.PlayingCopy
	for _, session := range sessions {
		live := m.sessionLiveness(session, now)
		if live.Expired || live.State != core.SessionLivenessPlaying {
			continue
		}
		session.mu.Lock()
		g := session.cur
		if !session.closed && !session.preparedOnly && session.inputFailureReason == "" && g != nil &&
			core.MediaDelivered(session.mediaBytes.Load(), session.redirect.delivered()) {
			g.mu.Lock()
			info := g.info
			info.Streams = slices.Clone(info.Streams)
			info.Chapters, info.Keyframes, info.CopyTimeline = nil, nil, nil
			g.mu.Unlock()
			copies = append(copies, core.PlayingCopy{
				Resolution: *g.res, Media: info, LastPlayed: session.lastActive,
			})
		}
		session.mu.Unlock()
	}
	return copies
}

// AvailabilityVerifyContext yields checks to the same pending admissions
// that reserve capacity for new playback. The availability cycle owns the
// registration until release, and serializes verification on its run mutex.
func (m *Manager) AvailabilityVerifyContext(ctx context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	m.mu.Lock()
	if m.pendingN > 0 || m.pendingVersionSwitches > 0 || m.closed || m.draining {
		m.mu.Unlock()
		cancel()
		return ctx, cancel
	}
	m.cancelAvailabilityVerify = cancel
	m.mu.Unlock()
	return ctx, func() {
		cancel()
		m.mu.Lock()
		m.cancelAvailabilityVerify = nil
		m.mu.Unlock()
	}
}

// OpenSessions lists every live session, oldest first, without its encoder and
// buffer. Pages use it to see who plays what: it asks no encoder and no source,
// so one Play that is stuck cannot hold up a page.
func (m *Manager) OpenSessions() []*core.PlaySession {
	m.mu.Lock()
	list := make([]*session, 0, len(m.sessions))
	for _, s := range m.sessions {
		if !s.ident.decisionHead {
			list = append(list, s)
		}
	}
	m.mu.Unlock()
	now := m.now()
	out := make([]*core.PlaySession, len(list))
	for i, s := range list {
		out[i] = m.snapshotWithLiveness(s, now)
	}
	sortSessions(out)
	return out
}

// Sessions returns snapshots of every live session, oldest first.
func (m *Manager) Sessions() []*core.PlaySession {
	return m.snapshotSessions(false)
}

// ActivitySessions includes pending admissions in the same snapshot as open sessions.
func (m *Manager) ActivitySessions() []*core.PlaySession {
	rows := m.snapshotSessions(true)
	// Android can read the item URL before PlaybackInfo opens its player
	// binding. The fallback file read then has its own source and may have
	// no product metadata. Once the verified player delivers the same file,
	// report that source once while allowing both media requests to finish.
	type fileKey struct {
		viewer        int64
		client        string
		item          core.RatingKey
		release, path string
	}
	file := func(p *core.PlaySession) (fileKey, bool) {
		if p.Client.Protocol != "jellyfin" || p.ClientID == "" || p.Key == 0 ||
			p.Resolution == nil || p.Resolution.Release.ID == "" || p.Source == nil {
			return fileKey{}, false
		}
		name := p.Source.Name()
		return fileKey{p.UserID, p.ClientID, p.Key, p.Resolution.Release.ID, name}, name != ""
	}
	var players map[fileKey]struct{}
	for _, p := range rows {
		if p.IndependentRead || p.PreparedOnly || p.Client.Product == "" ||
			(!core.SessionActiveStream(p) && !core.SessionPaused(p) && !core.SessionAway(p)) || !p.MediaDelivered() ||
			!(strings.Contains(strings.ToLower(p.Client.Product), "android") || strings.EqualFold(p.Client.Platform, "Android")) {
			continue
		}
		if key, ok := file(p); ok {
			if players == nil {
				players = make(map[fileKey]struct{})
			}
			players[key] = struct{}{}
		}
	}
	if len(players) == 0 {
		return rows
	}
	return slices.DeleteFunc(rows, func(p *core.PlaySession) bool {
		// Item-only progress can also reach the fallback read, so its
		// playhead alone does not establish a second player.
		if !p.Client.StaticRead || p.Client.Product != "" {
			return false
		}
		key, ok := file(p)
		_, playing := players[key]
		return ok && playing
	})
}

func (m *Manager) snapshotSessions(includeReservations bool) []*core.PlaySession {
	m.mu.Lock()
	list := make([]*session, 0, len(m.sessions))
	for _, s := range m.sessions {
		if !s.ident.decisionHead {
			list = append(list, s)
		}
	}
	out := make([]*core.PlaySession, 0, len(list))
	var claims map[*session]int
	if includeReservations {
		out = append(out, m.pendingSessionsLocked()...)
		claims = maps.Clone(m.usenetClaims)
	}
	m.mu.Unlock()
	now := m.now()
	for _, s := range list {
		ps := m.snapshotWithEncoder(s, now)
		if claims[s] > 0 && !core.SessionVisible(ps) {
			ps.Liveness = core.SessionLivenessStarting
		}
		m.addBuffered(ps)
		m.addReserved(s, ps)
		out = append(out, ps)
	}
	sortSessions(out)
	return out
}

func sortSessions(out []*core.PlaySession) {
	sort.Slice(out, func(i, j int) bool {
		if !out[i].StartedAt.Equal(out[j].StartedAt) {
			return out[i].StartedAt.Before(out[j].StartedAt)
		}
		return out[i].ID < out[j].ID
	})
}

// KeepAlive checks an existing session and renews control activity only for
// sessions that have already started or been explicitly paused. An open
// control stream is not media delivery or a new play: it never prevents a
// never-started session from expiring after AbandonedSessionTimeout or a
// client stop from completing.
func (m *Manager) KeepAlive(id string) bool {
	s := m.lookup(id)
	if s == nil {
		return false
	}
	now := m.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	if !s.lastMediaAt.IsZero() || s.mediaDeliveredLocked() || !s.lastProgressAt.IsZero() || !s.viewerAt.IsZero() || s.viewerState == "playing" || s.viewerState == "paused" {
		s.lastActive = now
	}
	return true
}

// KeepPrerollAlive renews the startup deadline for an existing feature.
// It does not start playback, resume a stopped source, or record feature progress.
func (m *Manager) KeepPrerollAlive(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.sessions[id]
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.stoppedBySurface || !s.stopAt.IsZero() || s.viewerState == "paused" ||
		s.viewerState == "stopped" || !s.lastMediaAt.IsZero() || s.viewerPosition != 0 || s.mediaDeliveredLocked() {
		return false
	}
	s.lastPreroll = m.now()
	return true
}

// Stop ends a session: its source is closed once reads finish, its live
// pin is dropped and its HLS session, if any, is stopped.
func (m *Manager) Stop(id string) {
	m.stop(context.Background(), id)
}

func (m *Manager) stop(ctx context.Context, id string) {
	m.mu.Lock()
	s := m.sessions[id]
	if s == nil {
		m.mu.Unlock()
		return
	}
	g := m.detachSessionLocked(s)
	m.mu.Unlock()
	m.finishSessionStop(ctx, s, g)
}

// Caller holds m.mu; no I/O or backend cleanup occurs here.
func (m *Manager) detachSessionLocked(s *session) *generation {
	delete(m.sessions, s.id)
	if m.byIdent[s.ident] == s {
		delete(m.byIdent, s.ident)
		delete(m.channelGroups, s.ident)
	}
	if s.hasAlias && m.byIdent[s.alias] == s {
		delete(m.byIdent, s.alias)
		delete(m.channelGroups, s.alias)
	}
	m.noteVelaReplaySurfaceLocked(s, true)
	s.mu.Lock()
	s.closed = true
	s.addonPlay.Cancel()
	if s.stopCancel != nil {
		s.stopCancel()
	}
	g := s.cur
	s.mu.Unlock()
	if g != nil {
		delete(m.tokens, g.sess.id+"/"+g.token)
	}
	s.sources.seal()
	return g
}

func (m *Manager) finishSessionStop(ctx context.Context, s *session, g *generation) {
	id := s.id
	s.mu.Lock()
	delivered := s.startupMediaDeliveredLocked()
	neverDelivered := !delivered && (s.viewerState != "playing" || s.caps.InferBuffering)
	if !s.exp.requestedAt.IsZero() && s.exp.failure == "" && s.exp.pictureAt.IsZero() &&
		(!s.exp.pausedOpen || s.inputFailureReason != "") &&
		(s.inputFailureReason != "" || neverDelivered || (!delivered && (s.exp.reported || s.caps.Protocol == "jellyfin"))) && !s.caps.NoPlaybackTelemetry &&
		!s.ident.staticRead && !s.analysisSource && s.backgroundHold == nil {
		s.exp.failure = cmp.Or(s.inputFailureReason, AppStoppedWaiting)
	}
	s.mu.Unlock()
	s.reserve.stop()
	m.releaseReadAheadLead(s)
	// Announce detach before source/transcoder cleanup so open consoles and
	// cluster peers drop the ended stream immediately even if Close blocks.
	if !s.ident.decisionHead {
		m.reg.pokeContext(ctx)
	}
	if stopEv, ok := timelineStopEvent(s, m.now()); ok {
		m.recordTimelineContext(ctx, s, stopEv)
	}
	if !s.discPrewarm {
		m.emitEventContext(ctx, "stop", s, nil)
	}
	if g != nil {
		g.retire()
		m.unpinLive(g.releaseID())
	}
	if hls, ok := m.deps.HLSLookup(id); ok && hls != nil {
		m.deps.Transcoder.Stop(hls.ID())
	}
	m.finishPlayTrials(s, g)
	m.kickPins()
	if !s.discPrewarm {
		m.log.DebugContext(ctx, "playback session ended", "session", id, "key", s.ident.key, "bytes", s.bytes.Load())
	}
}

// InputURL is the loopback URL ffmpeg reads the session's current source
// from; "" for an unknown session. The URL changes on failover.
func (m *Manager) InputURL(id string) string {
	s := m.lookup(id)
	if s == nil {
		return ""
	}
	return m.urlFor(s.current())
}

// SourceKey names the release the session currently reads, the same for
// every session of that release, so work derived from the file (an
// extracted subtitle track) can be shared; "" when there is none.
func (m *Manager) SourceKey(id string) string {
	s := m.lookup(id)
	if s == nil {
		return ""
	}
	return s.current().releaseID()
}

// SourceReader is a session-scoped ReaderAt over the current generation.
// The closer releases the generation hold; call it when the read is done.
func (m *Manager) SourceReader(id string) (io.ReaderAt, int64, func(), bool) {
	s := m.lookup(id)
	if s == nil {
		return nil, 0, nil, false
	}
	g := s.current()
	if g == nil || g.src == nil || !g.acquire() {
		return nil, 0, nil, false
	}
	return g.src, g.src.Size(), func() { g.release() }, true
}

// SubtitleInput snapshots the cache identity, FFmpeg URL and indexed reader
// together, so a source switch cannot cache the new track under the old key.
func (m *Manager) SubtitleInput(id, revision string) (string, string, context.Context, func() (io.ReaderAt, int64, func(), bool)) {
	s := m.lookup(id)
	if s == nil {
		return "", "", nil, nil
	}
	g := s.current()
	if g == nil || g.src == nil {
		return "", "", nil, nil
	}
	if revision != "" && core.SourceRevision(&core.PlaySession{Key: s.ident.key, Source: g.src}) != revision {
		return "", "", nil, nil
	}
	return g.releaseID(), m.urlFor(g), g.ctx, func() (io.ReaderAt, int64, func(), bool) {
		if !g.acquire() {
			return nil, 0, nil, false
		}
		return g.src, g.src.Size(), g.release, true
	}
}

// SessionContext is cancelled when the session stops.
func (m *Manager) SessionContext(id string) context.Context {
	s := m.lookup(id)
	if s == nil {
		return nil
	}
	return s.stopCtx
}

func (m *Manager) urlFor(g *generation) string {
	return m.baseURL + "/src/" + g.sess.id + "/" + g.token
}

// SetDecision records the delivery decision actually started for a
// session, shown in Sessions(). The session broker calls it when it (or
// the Plex adapter through it) starts a remux, transcode or direct
// stream, so the reported decision follows the current delivery. A
// remux/transcode decision satisfies a pending RequiresRemux.
func (m *Manager) SetDecision(id string, d core.Decision) {
	m.SetVelaOpeningDecision(id, d, core.VelaOpeningDecision{})
}

// SetVelaOpeningDecision also logs the budgets used to admit a Vela opening.
func (m *Manager) SetVelaOpeningDecision(id string, d core.Decision, opening core.VelaOpeningDecision) {
	m.SetVelaOpeningDecisionContext(context.Background(), id, d, opening)
}

// SetVelaOpeningDecisionContext retains the caller for the playback timeline.
func (m *Manager) SetVelaOpeningDecisionContext(ctx context.Context, id string, d core.Decision, opening core.VelaOpeningDecision) {
	if d.Kind == "" {
		return
	}
	if s := m.lookup(id); s != nil {
		if !core.PlexDecision(ctx) {
			m.activateDecisionSource(ctx, s)
		}
		s.mu.Lock()
		first := s.deliveryDecision == nil
		chapters, chapterSource := 0, "none"
		if first && s.cur != nil {
			s.cur.mu.Lock()
			info := &s.cur.info
			if !info.Estimated && info.Video() != nil && (info.ChaptersProbed || len(info.Chapters) > 0) {
				chapters, chapterSource = len(info.Chapters), "probe"
			}
			s.cur.mu.Unlock()
		}
		if s.directRestartReason != "" && s.cur != nil && d.Kind == core.DecisionTranscode && d.EncodesVideo(s.cur.infoSnapshot()) {
			d.Reason = s.directRestartReason
			if d.StartupAVC {
				d.Reason = core.StartupRecoveryReason + ". " + d.Reason
			}
		}
		changed := s.decision != d.Kind || s.decisionReason != d.Reason
		hasVideo := s.cur == nil || !s.cur.videoAbsent()
		if d.Kind != core.DecisionDirectPlay && s.redirect.pending() {
			s.redirect.relay = true
			m.reg.poke()
		}
		s.decision, s.explicit = d.Kind, true
		if prev := s.deliveryDecision; prev == nil || prev.Kind != d.Kind || prev.VideoCopy != d.VideoCopy ||
			prev.VideoCodec != d.VideoCodec || prev.MaxHeight != d.MaxHeight || prev.BitrateKbps != d.BitrateKbps ||
			prev.Container != d.Container {
			s.reserveRevision++
			s.outputViewing = outputViewingClock{}
		}
		s.deliveryDecision = &d
		s.decisionReason = d.Reason
		s.decisionVideoCopy, s.decisionAudioCopy = hasVideo && d.VideoCopy, d.AudioCopy
		if d.Kind == core.DecisionDirectPlay {
			// Direct play copies existing streams by definition; callers may
			// pass a zero-value Decision beyond the kind.
			s.decisionVideoCopy, s.decisionAudioCopy = hasVideo, true
			s.transcodeNodeID = ""
			if d.AudioStream > 0 {
				s.directAudio = &d.AudioStream // the newest word on it
			}
		}
		if d.Kind == core.DecisionRemux || d.Kind == core.DecisionTranscode {
			s.requiresRemux = false
			s.directRestartAt = 0
			s.directRestartBitrate = 0
			s.replacementRestartHeight = 0
			s.directRestartReason = ""
		}
		g := s.cur
		s.mu.Unlock()
		if d.Kind != core.DecisionDirectPlay {
			m.withdrawSessionReadAheadLead(s, g)
		}
		if first {
			m.log.InfoContext(ctx, "playback chapters", "session", s.id, "client_id", s.ident.clientID,
				"chapters", chapters, "source", chapterSource)
		}
		if changed {
			attrs := []any{"session", s.id, "decision", d.Kind}
			if hasVideo {
				attrs = append(attrs, "videoCopy", d.VideoCopy)
			}
			attrs = append(attrs, "audioCopy", d.AudioCopy, "reason", d.Reason)
			if opening.Reason != "" {
				attrs = append(attrs, "routeKbps", opening.RouteKbps, "openingReason", opening.Reason)
			}
			m.log.InfoContext(ctx, "playback delivery decision", attrs...)
		}
		m.noteDecisionTimeline(ctx, s, d)
		m.emitEvent("update", s, nil)
	}
}

// SetTranscodeNode records the cluster node performing transcoding for a live
// session and emits an update event so snapshots, cluster live sessions, and
// stats_plays reflect the active transcoding node immediately when a transcode
// starts or moves on mid-stream recovery.
func (m *Manager) SetTranscodeNode(playID, nodeID string) {
	if m == nil || playID == "" {
		return
	}
	s := m.lookup(playID)
	if s == nil {
		return
	}
	s.mu.Lock()
	changed := s.transcodeNodeID != nodeID
	s.transcodeNodeID = nodeID
	s.mu.Unlock()
	if changed {
		m.reg.poke()
		m.emitEvent("update", s, nil)
	}
}

// RequiresRemux reports whether the session must be (re)started as a
// zero-encode remux instead of direct play (see core.RemuxRequirer).
func (m *Manager) RequiresRemux(sessionID string) bool {
	s := m.lookup(sessionID)
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requiresRemux
}

// Timeline renews a viewer's lease while playing or paused. Buffering alone
// cannot preserve a failed stream; stopped ends it after Options.StoppedGrace.
func (m *Manager) Timeline(userID int64, key core.RatingKey, state string) {
	now := m.now()
	m.mu.Lock()
	if state == "stopped" {
		for k, f := range m.flights {
			if k.id.userID == userID && k.id.key == key {
				f.addonPlay.Cancel()
			}
		}
	}
	var list []*session
	for _, s := range m.sessions {
		if s.ident.userID == userID && s.ident.key == key {
			list = append(list, s)
		}
	}
	m.mu.Unlock()
	for _, s := range list {
		if state == "stopped" {
			s.mu.Lock()
			s.stopAt = now.Add(m.opts.StoppedGrace)
			s.addonPlay.Cancel()
			s.lastActionAt = now
			s.setViewerStateLocked("stopped", now)
			s.invalidateDirectRetryLocked()
			s.mu.Unlock()
		} else if state == "playing" || state == "paused" {
			s.touchTimeline(now)
			s.mu.Lock()
			if s.viewerState != state {
				s.lastActionAt = now
				s.awayReleased = false
			}
			s.setViewerStateLocked(state, now)
			if state == "paused" {
				s.invalidateDirectRetryLocked()
			}
			s.mu.Unlock()
		}
	}
	if state == "stopped" || state == "paused" {
		for _, s := range list {
			m.releaseReadAheadLead(s)
		}
		m.reg.poke()
		if state == "stopped" {
			m.kickPins()
		}
	}
}

// ClientCaps returns the capabilities to resolve related titles (the next
// episode) with: those of the user's live session for key (live=true), else
// of the user's most recent Prepare.
func (m *Manager) ClientCaps(userID int64, key core.RatingKey) (caps core.ClientCaps, live bool, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var best *session
	for _, s := range m.sessions {
		if s.ident.userID == userID && s.ident.key == key {
			if best == nil || s.startedAt.After(best.startedAt) {
				best = s
			}
		}
	}
	if best != nil {
		return best.caps, true, true
	}
	c, ok := m.lastCaps[userID]
	return c, false, ok
}

// ActiveFor reports whether the user has a live session for the title.
func (m *Manager) ActiveFor(userID int64, key core.RatingKey) bool {
	_, live, _ := m.ClientCaps(userID, key)
	return live
}

// janitor expires idle and stopped sessions.
func (m *Manager) janitor() {
	every := m.opts.IdleTimeout / 4
	if every > 30*time.Second {
		every = 30 * time.Second
	}
	if every < time.Second {
		every = time.Second
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-t.C:
			m.expire()
		}
	}
}

// expire stops sessions that have expired under the shared liveness rule:
// stopped sessions past their grace, never-started sessions past
// AbandonedSessionTimeout (~2m), idle sessions past IdleTimeout, and paused
// sessions past PausedSessionRetention.
func (m *Manager) expire() {
	ctx := perftrace.WithOrigin(context.Background(), "playback session expiry")
	now := m.now()
	m.mu.Lock()
	if m.cooldownFailures != nil {
		m.cooldownFailures.RemoveFunc(func(_ flightKey, failure *core.PlaybackCooldownError) bool {
			return !now.Before(failure.Until)
		})
	}
	list := make([]*session, 0, len(m.sessions))
	for _, s := range m.sessions {
		list = append(list, s)
	}
	m.mu.Unlock()
	for _, s := range list {
		l := m.sessionLiveness(s, now)
		if !l.Expired && l.State == core.SessionLivenessAway {
			m.releaseAwaySession(s)
		}
		if l.Expired {
			m.log.DebugContext(ctx, "session expired", "session", s.id, "liveness", l.State)
			m.mu.Lock()
			s.mu.Lock()
			renewed := !s.lastPreroll.IsZero() && !s.lastPreroll.Before(now) &&
				!s.stoppedBySurface && s.stopAt.IsZero() && s.viewerState != "stopped"
			s.mu.Unlock()
			if m.sessions[s.id] != s || renewed {
				m.mu.Unlock()
				continue
			}
			g := m.detachSessionLocked(s)
			m.mu.Unlock()
			m.finishSessionStop(ctx, s, g)
		}
	}
}

func (m *Manager) releaseAwaySession(s *session) {
	s.mu.Lock()
	if s.closed || s.awayReleased {
		s.mu.Unlock()
		return
	}
	s.awayReleased = true
	s.reserveRevision++
	s.cancelReadAheadPreparationLocked()
	s.releaseSourcePausedBuffersLocked()
	s.reserve.stop()
	id := s.id
	s.mu.Unlock()
	if m.deps.HLSLookup != nil {
		if hls, ok := m.deps.HLSLookup(id); ok && hls != nil {
			if releaser, ok := hls.(core.AwayResourceReleaser); ok {
				releaser.ReleaseAwayResources()
			}
		}
	}
	m.emitEvent("progress", s, nil)
	m.reg.poke()
}

// BackgroundReadMeter snapshots one source generation's byte counter. The
// meter remains readable after source retirement without keeping source I/O open.
func (m *Manager) BackgroundReadMeter(id string) func() int64 {
	s := m.lookup(id)
	if s == nil {
		return func() int64 { return 0 }
	}
	g := s.current()
	if g == nil {
		return func() int64 { return 0 }
	}
	counter := &g.backgroundReadBytes
	return counter.Load
}

// BackgroundErrorMeter remains readable after the held source is retired.
func (m *Manager) BackgroundErrorMeter(id string) func() int64 {
	s := m.lookup(id)
	if s == nil {
		return func() int64 { return 0 }
	}
	g := s.current()
	if g == nil {
		return func() int64 { return 0 }
	}
	counter := &g.backgroundReadErrors
	return counter.Load
}

func (m *Manager) DrainBackgroundSource(ctx context.Context, id string) error {
	s := m.lookup(id)
	if s == nil {
		return core.ErrNotAvailable
	}
	g := s.current()
	if g == nil {
		return core.ErrNotAvailable
	}
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for g.backgroundRequests.Load() > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
	return nil
}

// pendingSessionsLocked reports admission reservations that have no source session yet.
func (m *Manager) pendingSessionsLocked() []*core.PlaySession {
	out := make([]*core.PlaySession, 0, len(m.reservations))
	for id, pending := range m.reservations {
		if !id.decisionHead {
			out = append(out, &pending.PlaySession)
		}
	}
	for s := range m.usenetClaims {
		if m.sessions[s.id] == nil {
			out = append(out, startingUsenetSnapshot(s))
		}
	}
	for group, slot := range m.externalGroups {
		out = append(out, slot.snapshot(group))
	}
	return out
}

func (m *Manager) arrLibraryDownloaded(ctx context.Context, key core.RatingKey) bool {
	catalog, ok := m.deps.Catalog.(interface {
		ArrLibraryDownloaded(context.Context, core.RatingKey) bool
	})
	return ok && catalog.ArrLibraryDownloaded(ctx, key)
}
