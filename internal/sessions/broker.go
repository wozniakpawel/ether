package sessions

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/clusterplayback/playstate"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/disc"
	disccache "github.com/braedonsaunders/ether/internal/disc/cache"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/handles/capability"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/mediacheck"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/transcode"
	"github.com/braedonsaunders/ether/internal/trickplay"
	"github.com/braedonsaunders/ether/internal/uploadbudget"
)

// BrokerDeps are the explicit dependencies shared by all protocol surfaces.
type BrokerDeps struct {
	Plays *playstate.PlayStore
	// PublishDeviceID records the compact device identity used by session lists.
	PublishDeviceID   func(context.Context, string)
	VersionIDKey      []byte
	ResolveTitleAlias func(context.Context, core.RatingKey) (core.RatingKey, error)
	PreviewAvailable  func() bool
	ExtraLookup       func(core.RatingKey) (frontend.Extra, bool)
	ExtraSource       func(context.Context, *core.Viewer, *core.Title, core.RatingKey, string) (PreviewSource, error)
	PreviewSource     func(context.Context, *core.Viewer, *core.Title, string) (PreviewSource, error)
	SurfacePolicy     func(frontend.Protocol) core.SessionPolicy
	// OnActualPlaying runs the shared automatic subtitle worker for playback.
	OnActualPlaying func(context.Context, *Broker, PlayingSubtitleSession)
	// StartupSubtitleWait bounds the foreground wait. Zero uses 300 ms.
	StartupSubtitleWait time.Duration
	// DistributedHLS is opt-in; unsupported plans stay local before reservation.
	DistributedHLS DistributedHLS
	Coordination   *Coordination
	// MaxPendingStarts bounds active or waiting neutral stream starts.
	// Zero selects the default; the broker rejects values above 4096.
	MaxPendingStarts int
	DB               *sql.DB
	Cluster          clusterbus.Node
	// ForwardSession answers a request by another server of the cluster. It has
	// written nothing when it returns an error.
	ForwardSession   func(w http.ResponseWriter, r *http.Request, node, session string, protocol frontend.Protocol) error
	SessionHeartbeat time.Duration
	Logger           *slog.Logger
	Downloads        core.DownloadRemuxer
	DecisionTraces   core.DecisionTraceSource
	Live             LiveBackend
	Variants         func(context.Context, *core.Viewer, *core.Title, core.ClientCaps) ([]core.ReleaseVariant, error)
	DiscVariants     func(context.Context, *core.Viewer, *core.Title, core.ClientCaps, string, []string) ([]core.ReleaseVariant, error)
	SelectTracks     func(context.Context, *core.Viewer, *core.Title, core.MediaInfo, core.DecideOptions, bool, bool) (core.DecideOptions, error)
	// LookupVersionRelease retrieves title-scoped metadata for a stored release.
	LookupVersionRelease func(context.Context, core.RatingKey, string) (core.Release, bool)
	// ProjectVersionSlots reconstructs the cheap list projection on a play request.
	ProjectVersionSlots func(context.Context, core.ResolveRequest, int, bool) ([]core.ReleaseVariant, error)
	// VersionSourceUnavailable reports a copy that is known to be broken.
	VersionSourceUnavailable func(core.RatingKey, core.Release) bool
	VersionDiscoveryOnPlay   func(context.Context, frontend.Protocol, *core.Viewer, *core.Title) bool
	// SelectScopedTracks receives the authenticated device as well. If present,
	// it replaces SelectTracks and must preserve the unscoped behavior.
	SelectScopedTracks func(context.Context, *core.Viewer, core.Device, *core.Title, core.MediaInfo, core.DecideOptions, bool, bool) (core.DecideOptions, error)
	Lookup             func(context.Context, *core.Viewer, core.Device, core.RatingKey) (*core.Title, error)
	// StartAllowed asks the rules of the catalogue, the server's and the viewer's own, for
	// a title that Lookup or MediaLookup found and that is about to play. It is asked when
	// playing starts and not again while it goes on. It returns core.ErrNotFound for a title
	// that the rules hide.
	StartAllowed func(context.Context, *core.Viewer, *core.Title) error
	// ContentGuideDecision checks only locally cached guide facts and is used
	// only for actual playback plans and opens, never for browse visibility.
	ContentGuideDecision func(context.Context, *core.Viewer, *core.Title) error
	// KindSource, when set, supplies non-catalogue plugin kind items: the
	// projected title and an opener for its bytes. A plugin key in Plan is
	// prepared through KindPlayback so it shares the decision, HLS and
	// stream-limit machinery with catalogue titles (spec §15.1).
	KindSource func(context.Context, *core.Viewer, core.RatingKey) (*core.KindInput, error)
	// IsKindKey reports whether a RatingKey is a non-catalogue kind item
	// (plugin kind items and personal local-file items). When nil, defaults
	// to core.RatingKey.IsPluginKey.
	IsKindKey func(core.RatingKey) bool
	// KindVersions, when set with KindSource, lists the version menu of a
	// plugin kind item (Auto slot + one entry per /resolve source) so plugin
	// keys get the same version surface as catalogue titles.
	KindVersions func(context.Context, *core.Viewer, core.RatingKey) ([]core.ReleaseVariant, error)
	// KindRememberedRelease returns the release ID of the viewer's remembered
	// version for a plugin kind item ("" for none). A plain start (no
	// version requested) prefers it, as catalogue titles do in the resolver.
	KindRememberedRelease func(userID int64, key core.RatingKey) string
	// CurrentMediaLookup checks already admitted playback using local facts.
	// When nil, MediaLookup retains its historical behavior. MediaLookup checks
	// admission policy, including lazy issuance. Neither lookup may resolve a
	// release or refresh remote metadata. If MediaLookup is nil, Lookup must
	// satisfy that same local-only requirement.
	StoredTitle          func(context.Context, core.RatingKey) (*core.Title, error)
	CurrentMediaLookup   func(context.Context, *core.Viewer, core.Device, core.RatingKey) (*core.Title, error)
	MediaLookup          func(context.Context, *core.Viewer, core.Device, core.RatingKey) (*core.Title, error)
	Playback             core.Playback
	HasPlaybackPin       func(core.RatingKey) bool
	ArrLibraryDownloaded func(context.Context, core.RatingKey) bool
	Transcoder           core.Transcoder
	Progress             ProgressWriter
	SourceHistory        SourceHistoryWriter
	ActiveViewer         func(context.Context, int64) (*core.Viewer, error)
	// DeviceSignedIn reports whether the viewer is still signed in to the
	// surface on the device. Without it no ended session's subtitle address
	// answers.
	DeviceSignedIn      func(context.Context, int64, frontend.Protocol, string) (bool, error)
	CanPlay             func(*core.Viewer, bool, time.Time) bool
	PlaybackAccessError func(*core.Viewer, bool, time.Time) error
	// CurrentPlay rechecks a running item without imposing bedtime.
	CurrentPlay func(context.Context, *core.Viewer, bool, time.Time) (*core.Viewer, error)
	// FreshPlay re-reads fenced policy before admission. ErrPolicyUnconfirmed
	// keeps the cached decision for an unrestricted viewer.
	FreshPlay func(context.Context, *core.Viewer, bool, time.Time) (*core.Viewer, error)
	// PreviewPlay reads policy without fencing when no playback is admitted.
	PreviewPlay func(context.Context, *core.Viewer, bool, time.Time, bool) (*core.Viewer, error)
	// ReceiptCurrent rechecks the acceptance Plex stored for this request.
	ReceiptCurrent func(context.Context, auth.Acceptance) error
	BitrateLimit   func(*core.Viewer) int
	// ApplyRuleLimits applies quality-rule limits (MaxHeight, MaxBitrateKbps,
	// StereoAudio) for viewer and title (title == nil for pre-title / Live TV).
	ApplyRuleLimits     func(ctx context.Context, caps core.ClientCaps, viewer *core.Viewer, title *core.Title) core.ClientCaps
	StreamLimit         func(*core.Viewer) int
	RemoteBitrateLimit  func() int
	RemoteUploadCap     func(ctx context.Context, sessionID string, caps core.ClientCaps, allowTranscoding bool, existingCapKbps int, demandKbps int) (capKbps int, fromBudget bool)
	ReserveUploadCap    func(ctx context.Context, sessionID string, caps core.ClientCaps, allowTranscoding bool, existingCapKbps, demandKbps int, ttl time.Duration) (int, bool, *uploadbudget.Reservation)
	RecordUploadCap     func(sessionID string, capKbps int, fromBudget bool)
	VideoTranscodingOff func() bool
	// ViewerVideoTranscodingOff is the per-viewer form of VideoTranscodingOff.
	ViewerVideoTranscodingOff func(*core.Viewer) bool
	OnTimeline                func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string)
	OnTimelineContext         func(context.Context, *core.Viewer, core.RatingKey, time.Duration, time.Duration, string)
	Events                    *EventBus
	DomainEvents              *events.Bus
	OnEventError              func(error)
	// OnProfileDiagnostic is an optional fixture hook. Values are closed enums
	// only; the callback receives no media, identity or client-supplied data.
	OnProfileDiagnostic func(ProfileDiagnostic)
	// SourceMarkers returns a complete marker set for the exact source revision.
	SourceMarkers           func(context.Context, *core.Viewer, core.RatingKey, string, core.MediaInfo) ([]frontend.Marker, bool, error)
	OpenSubtitle            func(string, string) (io.ReadCloser, string, error)
	OpenSubtitleFrom        func(string, string, string) (io.ReadCloser, string, error)
	OpenStartupSubtitle     func(string, string, string) (io.ReadCloser, string, error)
	OpenPreparedSubtitle    func(context.Context, *core.PlaySession, string, string) (io.ReadCloser, string, error)
	StartPreparedSubtitle   func(playID, revision, id string)
	MatchesPreparedSubtitle func(*core.PlaySession, string) bool
	ExtractSubtitle         func(context.Context, string, int, string, io.Writer) error
	// Trickplay is borrowed from the runtime owner (internal/trickplay/owner.go).
	// It is the same provider Plex uses. The broker releases its own leases;
	// only the runtime owner may Close the provider.
	Trickplay core.TrickplayProvider
	Now       func() time.Time
	// DiscCacheDir stores bounded, release-keyed disc navigation and rendered
	// menu results beneath the configured cache root.
	DiscCacheDir string
	// DiscPrewarmAllowed is rechecked while speculative work is running. An
	// empty format asks for the global disc-menu switch; BDJ additionally asks
	// for the effective Java-menu setting and policy.
	DiscPrewarmAllowed func(disc.DiscFormat) bool
}

// versionAdmission holds the limits and delivery options before source-specific admission.
type versionAdmission struct {
	caps core.ClientCaps
	opts core.DecideOptions
}

type brokerPlan struct {
	uploadReservation *uploadbudget.Reservation
	versionAdmission  versionAdmission
	request           frontend.PlanRequest
	source            *core.PlaySession
	decision          core.Decision
	created           time.Time
	// requested is when the play request that made this plan arrived.
	requested time.Time
	// began is when a Plex opening arrived; it orders the sealed record.
	began         time.Time
	etag          string
	live          bool
	discAuthored  bool
	exactRelease  string
	versionHandle string
	opening       bool
	pinned        bool
	runtimePin    bool
	// autoRelease: exactRelease is the client's Auto entry, which may fail
	// over after admission like any automatic session.
	autoRelease bool
	// external is a Plex admission: the adapter already prepared the source.
	external      bool
	budgetCapKbps int
	baseMaxHeight int
	clientCap     clientCapPolicy
}

// clientCapPolicy tracks Vela's own streaming cap (client.maxBitrate, together
// with maxWidth/maxHeight) alongside owner caps so only the client's cap can
// be lifted for an explicit original choice or last-resort fallback.
type clientCapPolicy struct {
	clientKbps  int
	ownerKbps   int
	ownerHeight int
}
type brokerSession struct {
	began                   time.Time // the latest Plex opening, see brokerPlan
	playRecord              playstate.PlayRecord
	adapterPlan             json.RawMessage
	piece                   *mediacheck.Play
	lazyKeys                []string // the links that read it; see Piece
	piecePlay               string
	xtreamLease             *xtreamLease
	uploadReservation       *uploadbudget.Reservation
	firstRenditionRequested bool // guarded by Broker.mu
	versionAdmission        versionAdmission
	// queued is a prefetched next item (PlayIntent.Queued) not yet observed
	// playing: it supersedes nothing until activateQueued.
	queued bool
	// outgoing is the item a queued successor took over from, still playing
	// out (a crossfade) for at most OutgoingHandover: its reads keep serving,
	// it no longer owns the device, and its reports write nothing.
	outgoing bool
	// qualityCapped records that a quality pick turned off copying, so a
	// later Auto pick turns it back on.
	qualityCapped          bool
	observedSourceRevision string
	audio                  *audioRendition
	audioGeneration        uint64

	manualSubtitle        bool
	autoSubtitleIdentity  *int
	autoSubtitleQueued    bool
	autoSubtitleEpoch     uint64
	subtitleStartEpoch    uint64
	startupSubtitle       *startupSubtitle
	startupSubtitleID     string
	startupMissed         bool // the play answer left before its startup track
	startupEarly          *earlyStartupSubtitle
	autoSubtitleCancel    context.CancelFunc
	distributed, restored bool
	distributedSaved      time.Time
	trickplay             *trickplay.Holder
	previewFollow         previewFollow
	public                frontend.Session
	grant                 string
	playID                string
	clientID              string
	playbackID            string
	startupRetryFailure   *startupRetryFailure
	startOver             bool
	confirmedPlayback     bool // accepted playing timeline for this binding
	playbackInfoAt        time.Time
	caps                  core.ClientCaps
	opts                  core.DecideOptions
	decision              core.Decision
	allowTranscoding      *bool
	format                frontend.StreamFormat
	streamReplacing       chan struct{}
	streamOutgoing        *hlsSeekHandover
	httpExt               string
	streamPosition        time.Duration
	adaptiveHLS           bool
	adaptiveMaxBitrate    int
	segmentDuration       time.Duration
	live                  bool
	discAuthored          bool
	directLive            *frontend.DirectLiveTarget
	multiviewGroup        string
	multiviewTile         int
	baseMaxHeight         int
	fixedQualityRung      string
	retiredVelaMedia      []retiredVelaPresentation // guarded by Broker.mu
	velaMediaRetries      map[string]uint8          // guarded by Broker.mu
	clientCap             clientCapPolicy
	knownVideoHeight      int
	sequence              uint64
	history               *sourceHistorySession
	historyEpoch          int64
	historySequence       int64
	versionHandle         string
	detailSource          string
	exactRelease          string
	autoRelease           bool
	sourcePinned          bool
	runtimePin            bool // the pin is for a player that reads the original file
	sourceETag            string

	originalFailure, originalReplaced bool
	originalAwaitingProgress          bool
	originalSubstituted               bool
	originalPosition                  *time.Duration
	originalResumeAt                  time.Duration
	originalAudio, originalSubtitle   *int

	// transferBarrier is this session's admission ticket. A later open of the
	// same title, part and device reuses it. Stop drops it once no live
	// session still holds it; an unverified retirement leaves it until the
	// next admission evicts that idle ticket instead of refusing the viewer.
	// lazyHolds protect a source until its backend retirement succeeds.
	transferBarrier *capability.Header
	lazyHolds       []capability.Header
	// servingReads is one tracker per in-flight media request. Stop and
	// supersede wait until those producers release; the signal does not
	// itself free a source or capability claim.
	servingReads []*core.ReadRetirement
	// deliveryToken is this session's admission order. A later session can
	// replace the durable authority; an older token cannot.
	deliveryToken      int64
	deliveryGeneration int64
	deliverySession    string
	deliveryRelease    string
	deliveryOrder      uint64
}

type retiredSession struct {
	viewerID int64
	protocol frontend.Protocol
	deviceID string
	item     core.RatingKey
	until    time.Time
	// replacedAt is set only when a newer playback on the same device
	// superseded the session; see replacedMedia.
	replacedAt time.Time
	// grant is kept for a superseded session. A Jellyfin or Emby one keeps it,
	// and the revision of the file that played, however it ended: its subtitle
	// addresses outlive it; see succeedingSubtitle.
	grant      string
	sourceETag string
}

// Broker coordinates playback admission for every protocol, including Plex.
type Broker struct {
	velaDelivery     map[velaDeliveryKey]velaDeliveryLimit // guarded by mu
	discTitles       map[discTitleKey]discTitle
	discReleaseFacts map[discReleaseKey]discTitle
	discBDJ          map[discReleaseKey]time.Time
	timelineReserved int
	timelineEffects  []timelineEffect
	timelineRunning  bool
	timelineCancel   context.CancelFunc
	timelineDone     chan struct{}

	previews            map[string]previewSession
	storedIndexes       map[string]storedIndex // by playback, guarded by mu
	previewWaits        map[string]int         // held frame requests by playback, guarded by mu
	shortMediaMu        sync.Mutex
	shortMedia          map[string]shortMediaDelivery
	endedPreviews       map[string]endedPreview
	previewPreparations map[previewSlot]*previewPreparation
	previewWG           sync.WaitGroup
	autoSubtitleWG      sync.WaitGroup
	autoSubtitleRunning int
	sampleLimit         int
	deps                BrokerDeps
	startSlots          chan struct{}
	shutdownTimeout     time.Duration
	// life ends when Close's shutdown ends. Writes that must outlive the
	// request that started them, but never the broker, are bounded by it.
	life                 context.Context
	endLife              context.CancelFunc
	mu                   sync.Mutex
	plans                map[string]brokerPlan
	openingGuidePreviews map[string]*openingGuidePreview
	sessions             map[string]*brokerSession
	multiviewGroups      map[string]*multiviewGroup
	nonGroupEpoch        map[string]uint64
	adapterActivities    map[string]*PlaybackActivity
	adapterActivityNext  int
	retired              map[string]retiredSession
	lazySessions         map[string]lazySession
	lazyCleanup          map[string]lazyCleanupEntry
	lazyCleanupRunning   bool
	lazyCleanupWait      time.Duration
	lazyCleanupReserved  int
	lazyHeartbeatCount   int
	lazyTransfers        map[string]map[*lazyTransfer]context.CancelFunc
	lazyCleanupCancel    context.CancelFunc
	lazyCleanupDone      chan struct{}
	versionOffersShown   *lru.Cache[versionOfferScope, core.ReleaseVariant]
	devices              map[deviceKey]frontend.SessionCapabilities
	playCapsWriteMu      sync.Mutex
	playCapsByDevice     map[deviceKey]rememberedPlayCaps
	owners               *PlaybackOwners
	gates                *Lifecycle
	bindings             *BindingTable[frontend.PlayIntent]
	closed               bool
	pendingPlans         int
	pendingByViewer      map[int64]int
	sourceLeases         map[string]*sourceLease
	planSweepStop        chan struct{}
	planSweepDone        chan struct{}
	planSweepEvery       time.Duration
	detailPlans          map[string]*detailFlight
	cluster              *brokerCluster
	adapterStreams       *StreamTable
	historyQueue         chan sourceHistorySample
	historyPending       map[sourceHistoryKey]sourceHistorySample
	historyCancel        context.CancelFunc
	historyDone          chan struct{}
	sessionBarriers      *store.Outbox[string, sessionBarrierWrite]
	lazyWriteMu          sync.Mutex
	subtitleIntentMu     sync.Mutex
	lazyWrites           *store.Outbox[string, lazyWrite]

	versionKey           []byte
	deliveryWrites       *store.Outbox[string, func(context.Context) error]
	sourceOfferMu        sync.Mutex
	sourceOfferWrites    *store.Outbox[string, sourceOfferWrite]
	detailSourceMu       sync.Mutex
	detailSourceWrites   *store.Outbox[string, detailSourceWrite]
	lazyFlightWrites     *store.Outbox[string, lazyFlightWrite]
	localLazyFlights     map[string]capability.Header
	localLazyFlightsDone chan struct{}
	xtreamWriteMu        sync.Mutex
	xtreamNumber         int64 // the last one given here; guarded by xtreamWriteMu
	noPeer               sync.Once
	xtreamWrites         *store.Outbox[xtreamLeaseKey, xtreamLeaseWrite]
	deliveryOrder        uint64
	holdMu               sync.Mutex
	holds                map[string]*capabilityHold
	discMenuStills       map[discMenuStillKey]discMenuStill
	discMenuStillBytes   int
	discMenuStillFlight  map[discMenuStillKey]*discMenuStillCall
	discCache            *disccache.Store
	discPrewarms         map[int64]*discPrewarm
	discPrewarmFailures  *lru.Cache[versionOfferScope, time.Time]
	deliveryHops         directDeliveryHopStore

	queueVersionMutations bool
}

func NewBroker(d BrokerDeps) (*Broker, error) {
	if d.Lookup == nil || d.Playback == nil || d.ActiveViewer == nil || d.Events == nil || d.CanPlay == nil || d.BitrateLimit == nil || d.Progress == nil || (d.OnTimeline == nil && d.OnTimelineContext == nil) {
		return nil, errors.New("sessions: missing required dependency")
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	coord := d.Coordination
	if coord == nil {
		coord = NewCoordination()
	}
	if coord.Owners == nil || coord.Gates == nil {
		return nil, errors.New("sessions: invalid coordination")
	}
	limit := d.MaxPendingStarts
	if limit <= 0 {
		limit = 128
	}
	if limit > 4096 {
		return nil, errors.New("sessions: max pending starts exceeds 4096")
	}
	b := &Broker{sampleLimit: 100000, deps: d, startSlots: make(chan struct{}, limit), shutdownTimeout: 10 * time.Second, lazyCleanupWait: 5 * time.Second, planSweepEvery: 5 * time.Second, plans: make(map[string]brokerPlan), pendingByViewer: make(map[int64]int), sourceLeases: make(map[string]*sourceLease), sessions: make(map[string]*brokerSession), adapterActivities: make(map[string]*PlaybackActivity), retired: make(map[string]retiredSession), devices: make(map[deviceKey]frontend.SessionCapabilities), playCapsByDevice: make(map[deviceKey]rememberedPlayCaps), owners: coord.Owners, gates: coord.Gates, bindings: NewBindingTable[frontend.PlayIntent](), adapterStreams: NewStreamTable(), discCache: disccache.New(d.DiscCacheDir, 256<<20), discPrewarms: make(map[int64]*discPrewarm)}
	if d, ok := b.deps.DistributedHLS.(interface {
		BindDelivery(func(http.ResponseWriter, *http.Request, string)) error
	}); ok {
		if err := d.BindDelivery(func(w http.ResponseWriter, r *http.Request, p string) { b.ServeMediaFor(frontend.Protocol(p), w, r) }); err != nil {
			return nil, err
		}
	}
	if d.DB != nil && d.Cluster != nil {
		var err error
		b.cluster, err = startBrokerCluster(b, d.DB, d.Cluster)
		if err != nil {
			return nil, err
		}
	}

	if d.SourceHistory != nil {
		ctx, cancel := context.WithCancel(context.Background())
		b.historyCancel = cancel
		b.historyQueue = make(chan sourceHistorySample, 256)
		b.historyDone = make(chan struct{})
		go func() { defer close(b.historyDone); b.runSourceHistory(ctx) }()
	}

	b.life, b.endLife = context.WithCancel(context.Background())
	if remote, ok := b.deps.DistributedHLS.(neutralControl); ok {
		if err := remote.BindNeutralControl(b.neutralControl); err != nil {
			return nil, err
		}
	}
	if d.DB != nil && d.Cluster == nil {
		// Wait for the journal mode however long a busy database takes to
		// answer: it is one pragma, and a broker that gave up after a fixed
		// time would fail the server's start on a slow disk.
		wal, err := store.SQLiteWAL(context.Background(), d.DB)
		if err != nil {
			b.Close(context.Background())
			return nil, err
		}
		if wal {
			b.queueVersionMutations = true
			b.sessionBarriers = store.NewOutbox(store.OutboxOptions[string, sessionBarrierWrite]{
				SQLiteDB: d.DB,
				Name:     "session admission", Cap: sessionBarrierLimit, MinBackoff: 100 * time.Millisecond, MaxBackoff: 500 * time.Millisecond,
				Apply: b.applySessionBarrier,
			})
			b.deliveryWrites = store.NewOutbox(store.OutboxOptions[string, func(context.Context) error]{
				SQLiteDB: d.DB,
				Name:     "playback delivery", Cap: sessionBarrierLimit, MinBackoff: 100 * time.Millisecond, MaxBackoff: 500 * time.Millisecond,
				Apply: func(ctx context.Context, _ string, write func(context.Context) error) error { return write(ctx) },
			})
			b.lazyWrites = store.NewOutbox(store.OutboxOptions[string, lazyWrite]{
				SQLiteDB: d.DB,
				Name:     "lazy playback tickets", Cap: maxLazyCapabilities, Timeout: time.Second,
				MinBackoff: 100 * time.Millisecond, MaxBackoff: 500 * time.Millisecond, Apply: persistQueuedLazy,
			})
			b.xtreamWrites = store.NewOutbox(store.OutboxOptions[xtreamLeaseKey, xtreamLeaseWrite]{
				SQLiteDB: d.DB,
				Name:     "Xtream playback connections", Cap: sessionBarrierLimit, Timeout: time.Second,
				MinBackoff: 100 * time.Millisecond, MaxBackoff: 500 * time.Millisecond,
				Apply: func(ctx context.Context, _ xtreamLeaseKey, row xtreamLeaseWrite) error {
					return saveXtreamLease(ctx, d.DB, row)
				},
			})
			b.lazyFlightWrites = store.NewOutbox(store.OutboxOptions[string, lazyFlightWrite]{
				SQLiteDB: d.DB,
				Name:     "lazy stream transfers", Cap: sessionBarrierLimit, Timeout: time.Second,
				MinBackoff: 100 * time.Millisecond, MaxBackoff: 500 * time.Millisecond,
				Apply: b.saveLazyFlight,
			})
			b.detailSourceWrites = store.NewOutbox(store.OutboxOptions[string, detailSourceWrite]{
				SQLiteDB: d.DB,
				Name:     "playback detail sources", Cap: maxDetailSources, Timeout: time.Second,
				MinBackoff: 100 * time.Millisecond, MaxBackoff: 500 * time.Millisecond, Apply: b.saveDetailSource,
			})
			b.sourceOfferWrites = store.NewOutbox(store.OutboxOptions[string, sourceOfferWrite]{
				SQLiteDB: d.DB,
				Name:     "Silo source offers", Cap: maxSourceOffers, Timeout: time.Second,
				MinBackoff: 100 * time.Millisecond, MaxBackoff: 500 * time.Millisecond, Apply: b.saveSourceOffer,
			})
		}
	}
	return b, nil
}
func (b *Broker) isKindKey(key core.RatingKey) bool {
	if b != nil && b.deps.IsKindKey != nil {
		return b.deps.IsKindKey(key)
	}
	return key.IsPluginKey()
}
func (b *Broker) viewer(ctx context.Context, v *core.Viewer) (*core.Viewer, error) {
	if v == nil || v.ID <= 0 {
		return nil, core.PlaybackViewerMissing
	}
	active, err := b.deps.ActiveViewer(ctx, v.ID)
	var refusal core.PlaybackRefusal
	if errors.As(err, &refusal) {
		return nil, err
	}
	// No row is an answer: the viewer has been deleted.
	if errors.Is(err, sql.ErrNoRows) {
		return nil, core.PlaybackViewerMissing
	}
	if err != nil && !errors.Is(err, core.ErrUnauthorized) {
		return nil, core.PlaybackPolicyUnavailable
	}
	if err != nil || active == nil || active.ID != v.ID {
		return nil, core.PlaybackViewerInactive
	}
	return active, nil
}

// confirm applies a fenced playback policy when one is installed. The returned
// viewer is the one later lookups must use.
func (b *Broker) confirm(ctx context.Context, v *core.Viewer, caps core.ClientCaps) (*core.Viewer, error) {
	return b.confirmPolicy(ctx, v, caps, b.deps.FreshPlay)
}

func (b *Broker) confirmPreview(ctx context.Context, v *core.Viewer, caps core.ClientCaps, admission bool) (*core.Viewer, error) {
	if b.deps.PreviewPlay == nil {
		if admission {
			return b.confirm(ctx, v, caps)
		}
		return b.confirmCurrent(ctx, v, caps)
	}
	return b.confirmPolicy(ctx, v, caps, func(ctx context.Context, u *core.Viewer, remote bool, at time.Time) (*core.Viewer, error) {
		return b.deps.PreviewPlay(ctx, u, remote, at, admission)
	})
}

// Current item checks deliberately exclude bedtime: an admitted item can finish.
func (b *Broker) confirmCurrent(ctx context.Context, v *core.Viewer, caps core.ClientCaps) (*core.Viewer, error) {
	fresh := b.deps.CurrentPlay
	if fresh == nil {
		fresh = b.deps.FreshPlay
	}
	return b.confirmPolicy(ctx, v, caps, fresh)
}
func (b *Broker) confirmPolicy(ctx context.Context, v *core.Viewer, caps core.ClientCaps, freshPlay func(context.Context, *core.Viewer, bool, time.Time) (*core.Viewer, error)) (*core.Viewer, error) {
	if v == nil || v.ID <= 0 {
		return nil, core.PlaybackViewerMissing
	}
	at := time.Now()
	if b.deps.Now != nil {
		at = b.deps.Now()
	}
	if freshPlay != nil {
		fresh, err := freshPlay(ctx, v, caps.Remote, at)
		if err == nil && fresh != nil && fresh.ID == v.ID {
			return fresh, nil
		}
		if err != nil && !errors.Is(err, core.ErrPolicyUnconfirmed) {
			var refusal core.PlaybackRefusal
			if errors.As(err, &refusal) || (errors.Is(err, core.ErrUnauthorized) && err != core.ErrUnauthorized) ||
				errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}
			return nil, core.PlaybackPolicyDenied
		}
	}
	if b.deps.PlaybackAccessError != nil {
		if err := b.deps.PlaybackAccessError(v, caps.Remote, at); err != nil {
			return nil, err
		}
	} else if b.deps.CanPlay != nil && !b.deps.CanPlay(v, caps.Remote, at) {
		return nil, core.PlaybackPolicyDenied
	}
	return v, nil
}

// ConfirmAdmission is the fenced policy check a Plex plan uses.
// planPlexAdmission already calls confirm with the request caps. This is
// the same check when the caller has only the remote bit.
func (b *Broker) ConfirmAdmission(ctx context.Context, v *core.Viewer, remote bool) (*core.Viewer, error) {
	caps := core.ClientCaps{Remote: remote}
	confirmed, err := b.confirm(ctx, v, caps)
	if err != nil {
		b.emitAdmissionDenied(v, 0, "", caps, core.Device{}, "plex", false, err)
	}
	return confirmed, err
}

func (b *Broker) publish(ctx context.Context, event frontend.Event) {
	if err := b.deps.Events.Publish(ctx, event); err != nil && b.deps.OnEventError != nil {
		b.deps.OnEventError(err)
	}
}
func clientKey(protocol frontend.Protocol, device core.Device) string {
	return frontend.PlaybackClientID(protocol, device.ID)
}

func copyRequest(r frontend.PlanRequest) frontend.PlanRequest {
	r.Intent.OriginalPlayback = r.Intent.OriginalPlayback.Clone()
	r.Caps.OriginalPlayback = r.Caps.OriginalPlayback.Clone()

	if r.Intent.AudioOrdinal != nil {
		ordinal := *r.Intent.AudioOrdinal
		r.Intent.AudioOrdinal = &ordinal
	}
	if r.Intent.SubtitleOrdinal != nil {
		index := *r.Intent.SubtitleOrdinal
		r.Intent.SubtitleOrdinal = &index
	}
	if r.Intent.AllowTranscoding != nil {
		allowed := *r.Intent.AllowTranscoding
		r.Intent.AllowTranscoding = &allowed
	}
	if r.DirectLive != nil {
		d := *r.DirectLive
		d.Headers = maps.Clone(d.Headers)
		r.DirectLive = &d
	}
	if r.Multiview != nil {
		mv := *r.Multiview
		r.Multiview = &mv
	}
	r.Caps.VideoCodecs = slices.Clone(r.Caps.VideoCodecs)
	r.Caps.AudioCodecs = slices.Clone(r.Caps.AudioCodecs)
	r.Caps.TranscodeVideoCodecs = slices.Clone(r.Caps.TranscodeVideoCodecs)
	r.Caps.TranscodeAudioCodecs = slices.Clone(r.Caps.TranscodeAudioCodecs)
	r.Caps.AudioLimits = slices.Clone(r.Caps.AudioLimits)
	r.Caps.BroadcastExclude = slices.Clone(r.Caps.BroadcastExclude)
	r.Caps.Containers = slices.Clone(r.Caps.Containers)
	r.Caps.HLSContainers = slices.Clone(r.Caps.HLSContainers)
	r.Caps.SubtitleCodecs = slices.Clone(r.Caps.SubtitleCodecs)
	r.Caps.HDRFormats = slices.Clone(r.Caps.HDRFormats)
	r.Caps.DVProfiles = slices.Clone(r.Caps.DVProfiles)
	r.Caps.DVProfileVariants = slices.Clone(r.Caps.DVProfileVariants)
	r.Caps.VideoLevels = maps.Clone(r.Caps.VideoLevels)
	r.Caps.VideoMaxHeights = maps.Clone(r.Caps.VideoMaxHeights)
	r.Caps.VideoMaxBitrates = maps.Clone(r.Caps.VideoMaxBitrates)
	r.Caps.VideoProfiles = maps.Clone(r.Caps.VideoProfiles)
	for k, v := range r.Caps.VideoProfiles {
		r.Caps.VideoProfiles[k] = slices.Clone(v)
	}
	r.Caps.Profiles = cloneClientProfiles(r.Caps.Profiles)
	r.Intent.Options.AudioFilters = slices.Clone(r.Intent.Options.AudioFilters)
	if r.Intent.Hints != nil {
		p := *r.Intent.Hints
		if p.SubtitleStream != nil {
			s := copyStream(*p.SubtitleStream)
			p.SubtitleStream = &s
		}
		r.Intent.Hints = &p
	}
	return r
}
func copyStream(stream core.StreamInfo) core.StreamInfo {
	for _, field := range []**bool{&stream.DefaultDisposition, &stream.ForcedDisposition, &stream.HearingImpaired, &stream.Original, &stream.VisualImpaired, &stream.Commentary, &stream.Dub, &stream.HDR10Plus, &stream.DolbyVisionBLPresent, &stream.DolbyVisionELPresent, &stream.DolbyVisionRPUPresent, &stream.ProbedInterlaced, &stream.DolbyVisionConfigurationPresent, &stream.DolbyVisionBLCompatibilityIDPresent} {
		*field = clonePtr(*field)
	}
	for _, field := range []**int{&stream.NALLengthSize, &stream.ReferenceFrames, &stream.VideoDelay, &stream.BitsPerRawSample, &stream.ProbedLevel, &stream.ProbedDolbyVisionProfile, &stream.ProbedDolbyVisionLevel} {
		*field = clonePtr(*field)
	}
	stream.AverageFrameRate = clonePtr(stream.AverageFrameRate)
	stream.ReferenceFrameRate = clonePtr(stream.ReferenceFrameRate)
	stream.Rotation = clonePtr(stream.Rotation)
	stream.AACConfigPTS = clonePtr(stream.AACConfigPTS)
	stream.AACSourceStart = clonePtr(stream.AACSourceStart)
	return stream
}

func cloneMedia(info core.MediaInfo) core.MediaInfo {
	info.Streams = slices.Clone(info.Streams)
	for i := range info.Streams {
		info.Streams[i] = copyStream(info.Streams[i])
	}
	info.Chapters = slices.Clone(info.Chapters)
	info.Keyframes = slices.Clone(info.Keyframes)
	info.Has64bitOffsets = clonePtr(info.Has64bitOffsets)
	info.OptimizedForStreaming = clonePtr(info.OptimizedForStreaming)
	info.FormatStartTime = clonePtr(info.FormatStartTime)
	info.CopyTimeline = clonePtr(info.CopyTimeline)
	return info
}

func clearMediaURLs(info *core.MediaInfo) {
	for i := range info.Streams {
		info.Streams[i].ExternalURL = ""
	}
}

func publicMedia(info core.MediaInfo) core.MediaInfo {
	info = cloneMedia(info)
	clearMediaURLs(&info)
	return info
}

// prepareSurface honors a caller's shorter wait budget when set. Otherwise
// the caller joins the flight under playback's preparation deadline.
func (b *Broker) prepareSurface(ctx context.Context, playback core.SurfaceScopedPlayback, v *core.User, key core.RatingKey, caps core.ClientCaps, release string, exact bool) (*core.PlaySession, error) {
	if deadline, ok := ctx.Value(prepareDeadlineKey{}).(time.Time); ok {
		wait := time.Until(deadline)
		if wait <= 0 {
			return nil, core.ErrPrepareSlow
		}
		if bounded, ok := playback.(core.SurfacePrepareWithin); ok {
			return bounded.PrepareSurfaceWithin(ctx, wait, v, key, caps, release, exact)
		}
	}
	return playback.PrepareSurface(ctx, v, key, caps, release, exact)
}

func (b *Broker) hasPlaybackPin(key core.RatingKey) bool {
	return b.deps.HasPlaybackPin != nil && b.deps.HasPlaybackPin(key)
}

// titleUnreleased uses the same release admission rule for plans and delivery.
func (b *Broker) titleUnreleased(ctx context.Context, title *core.Title) bool {
	return title.IsFutureRelease(b.deps.Now()) && !b.hasPlaybackPin(title.Key) &&
		(b.deps.ArrLibraryDownloaded == nil || !b.deps.ArrLibraryDownloaded(ctx, title.Key))
}

// startAllowed is the one place that says whether the rules of the catalogue let a title
// start: for a plan, a disc, a trailer, a source offer and a link that is opened. What a
// request already opened or asked for is not asked again.
func (b *Broker) startAllowed(ctx context.Context, viewer *core.Viewer, title *core.Title) error {
	if b.deps.StartAllowed == nil || core.TitleAdmitted(ctx, viewer, title.Key) {
		return nil
	}
	if err := b.deps.StartAllowed(ctx, viewer, title); err != nil {
		return err
	}
	core.AdmitTitle(ctx, viewer, title.Key)
	return nil
}

type waitForPreparationKey struct{}

// WithPreparationCompletion lets an in-process caller join preparation until
// it completes or the context is canceled, under playback's service deadline.
func WithPreparationCompletion(ctx context.Context) context.Context {
	return context.WithValue(ctx, waitForPreparationKey{}, true)
}

// Plan plans a frontend's request. Its source preparation is a viewer's
// explicit Play only when the frontend set PlayIntent.ViewerPlay and the
// plan is not a queued next item.
func (b *Broker) Plan(ctx context.Context, req frontend.PlanRequest) (frontend.PlayPlan, error) {
	return b.plan(core.WithAdmissionItem(ctx, req.Item), req, !core.PrerollPreparation(ctx))
}

// plan serves Plan and DetailPlan; play is false for a detail plan.
func (b *Broker) plan(ctx context.Context, req frontend.PlanRequest, play bool) (planned frontend.PlayPlan, planErr error) {
	ctx = core.WithPress(ctx)
	planReqStarted := time.Now()
	requested := b.deps.Now()
	if at := core.PlaybackRequestTime(ctx); !at.IsZero() && !at.After(requested) && play {
		requested = at
	}
	req = copyRequest(req)
	req.Caps.ClientAttemptID = cmp.Or(req.Caps.ClientAttemptID, req.Intent.PlaybackID)
	var failureTitle *core.Title
	v := req.Viewer
	if play {
		defer func() {
			failureReq := req
			failureReq.Viewer = v
			b.reportPlaybackFailure(ctx, "plan", failureReq, failureTitle, planErr, requested)
		}()
	}
	confirmedViewer, err := b.viewer(ctx, req.Viewer)
	if err != nil {
		return frontend.PlayPlan{}, err
	}
	v = confirmedViewer
	targets := 0
	if req.Item != 0 {
		targets++
	}
	if req.Channel != "" {
		targets++
	}
	if req.DirectLive != nil {
		targets++
	}
	if req.Device.ID == "" {
		return frontend.PlayPlan{}, core.PlaybackClientMissing
	}
	if req.Protocol == "" || targets != 1 {
		return frontend.PlayPlan{}, core.PlaybackRequestInvalid
	}
	if req.Protocol == "silo" && req.Intent.ClientSessionID != "" && !canonicalUUID(req.Intent.ClientSessionID) {
		return frontend.PlayPlan{}, core.PlaybackSessionIDInvalid
	}
	if req.Protocol == "vela" {
		req.Caps.OriginalPlayback = nil
		if req.Item != 0 && req.Intent.Options.DirectPlay && !core.DiscNavigation(ctx) {
			req.Caps.OriginalPlayback = req.Intent.OriginalPlayback
		}
	}
	if b.policy(req.Protocol).ExternalAdmission {
		if admit, ok := frontend.PlanAdmissionFrom(ctx); ok {
			return b.planPlexAdmission(ctx, req, admit)
		}
	}
	if core.PrerollPreparation(ctx) || (play && req.Intent.ViewerPlay && !req.Intent.Queued && !req.Intent.Estimate) {
		ctx = core.WithExplicitPlay(ctx)
		if play && (req.Protocol == "jellyfin" || req.Protocol == "emby") {
			// PlaybackInfo can anticipate a queue item before the player
			// has opened its stream. Keep its extra hint lookup disabled.
			ctx = core.WithoutPlayCacheHints(ctx)
		}
	}
	conversionForbidden := req.Intent.AllowTranscoding != nil && !*req.Intent.AllowTranscoding
	if conversionForbidden {
		ctx = core.WithClientConversionDisabled(ctx)
		defer func() { planErr = frontend.WithoutPlaybackConversion(planErr) }()
	}

	// Plex-specific version and stream identifiers remain on the existing Plex
	// path until its adapter can translate them into neutral selections.
	if req.Intent.Hints != nil {
		return frontend.PlayPlan{}, core.ErrNotAvailable
	}
	b.mu.Lock()
	closed := b.closed
	b.mu.Unlock()
	if closed {
		return frontend.PlayPlan{}, core.ErrNotAvailable
	}
	confirm := b.confirm
	if req.Intent.Estimate || (!play && frontend.QuietIdentity(ctx)) {
		confirm = func(ctx context.Context, u *core.Viewer, caps core.ClientCaps) (*core.Viewer, error) {
			return b.confirmPreview(ctx, u, caps, true)
		}
	}
	confirmed, err := confirm(ctx, v, req.Caps)
	if err != nil {
		if !req.Intent.Estimate {
			b.emitAdmissionDenied(v, req.Item, "", req.Caps, req.Device, string(req.Protocol), false, err)
		}
		return frontend.PlayPlan{}, err
	}
	v = confirmed
	viewerCopy := *v
	req.Viewer = &viewerCopy
	if req.Item != 0 {
		if req.Intent.DeclaredCaps {
			b.rememberPlayCaps(ctx, v, req.Protocol, req.Device, req.Item, req.Caps)
		}
	}
	// clientCap tracks Vela's own streaming cap (client.maxBitrate, together
	// with maxWidth/maxHeight) alongside every owner cap so only the client's
	// streaming cap can be lifted for an explicit original choice or fallback.
	var clientCap clientCapPolicy
	if req.Protocol == "vela" {
		if req.Item != 0 {
			clientCap.clientKbps = req.Intent.Options.MaxBitrateKbps
			if clientCap.clientKbps > 0 {
				if c := req.Caps.MaxBitrateKbps; c > 0 && c < clientCap.clientKbps {
					clientCap.ownerKbps = c
				}
				if req.Caps.MaxHeight > 0 && req.Caps.MaxHeightSource != "" {
					clientCap.ownerHeight = req.Caps.MaxHeight
				}
			}
		}
		// Never let an owner quality rule with a higher ceiling raise Caps
		// above Vela's declared maxHeight or maxBitrate (including live starts,
		// which read Caps directly).
		if h := req.Intent.Options.MaxHeight; h > 0 && (req.Caps.MaxHeight == 0 || h < req.Caps.MaxHeight) {
			req.Caps.MaxHeight = h
		}
		if k := req.Intent.Options.MaxBitrateKbps; k > 0 && (req.Caps.MaxBitrateKbps == 0 || k < req.Caps.MaxBitrateKbps) {
			req.Caps.MaxBitrateKbps = k
		}
	}
	req.Caps = b.playCaps(v, req.Protocol, req.Device, req.Caps)
	req.Caps = b.applyRuleLimits(ctx, req.Caps, &req.Intent.Options, v, nil)
	if req.Item != 0 && conversionForbidden {
		// Carry the request limit into release ranking, preparation and source
		// recovery without saving it as a device capability.
		req.Caps.NoVideoTranscode = true
		if req.Protocol == "vela" && req.Intent.Options.DirectPlay && req.Intent.OriginalPlayback.Valid() {
			req.Caps.DeferSourceCodecValidation = true
		}
	}
	if b.deps.BitrateLimit != nil {
		limit := b.deps.BitrateLimit(v)
		if limit > 0 && (req.Intent.Options.MaxBitrateKbps == 0 || limit < req.Intent.Options.MaxBitrateKbps) {
			req.Intent.Options.MaxBitrateKbps = limit
		}
		clientCap.ownerKbps = stricterLimit(clientCap.ownerKbps, limit)
	}
	if req.Caps.Remote && b.deps.RemoteBitrateLimit != nil {
		clientCap.ownerKbps = stricterLimit(clientCap.ownerKbps, b.deps.RemoteBitrateLimit())
	}
	budgetCapKbps := 0
	var uploadReservation *uploadbudget.Reservation
	defer func() {
		if planErr != nil || planned.ID == "" {
			uploadReservation.Release()
		}
	}()
	if req.Caps.Remote && !req.Intent.Estimate {
		allowTC := (req.Channel != "" || req.DirectLive != nil || !b.videoOff(req.Caps)) &&
			(req.Intent.AllowTranscoding == nil || *req.Intent.AllowTranscoding)
		existing := stricterLimit(stricterLimit(req.Caps.MaxBitrateKbps, req.Intent.Options.MaxBitrateKbps), clientCap.ownerKbps)
		capKbps, fromBudget, reservation := b.planUploadCap(ctx, req.Intent.ClientSessionID, req.Caps, allowTC, existing, 0, play)
		uploadReservation = reservation
		if fromBudget && capKbps > 0 {
			budgetCapKbps = capKbps
			req.Caps.UploadBudgetCapKbps = capKbps
			clientCap.ownerKbps = stricterLimit(clientCap.ownerKbps, capKbps)
			if req.Caps.MaxBitrateKbps == 0 || capKbps < req.Caps.MaxBitrateKbps {
				req.Caps.MaxBitrateKbps = capKbps
			}
			if req.Intent.Options.MaxBitrateKbps == 0 || capKbps < req.Intent.Options.MaxBitrateKbps {
				req.Intent.Options.MaxBitrateKbps = capKbps
			}
		}
	}
	if req.Multiview != nil && req.Channel == "" {
		return frontend.PlayPlan{}, frontend.ErrInvalidMultiview
	}
	if req.Channel != "" || req.DirectLive != nil {
		if req.Version != "" || req.Intent.ExactVersion || req.ExpectedSourceETag != "" || req.DetailSource != "" {
			return frontend.PlayPlan{}, core.ErrNotAvailable
		}
		return b.planLive(ctx, req, v, uploadReservation)
	}
	if b.isKindKey(req.Item) && b.deps.KindSource != nil {
		// Detail sources and source ETags are catalogue-only; a rejected
		// release ETag has no plugin analogue. Version selection (the /resolve
		// per-source menu) is honoured in planKind.
		if req.ExpectedSourceETag != "" || req.DetailSource != "" {
			return frontend.PlayPlan{}, core.ErrNotAvailable
		}
		return b.planKind(core.WithLiveApp(ctx, string(req.Protocol)), req, v, clientCap, requested, play, &failureTitle, uploadReservation)
	}
	appCtx := core.WithLiveApp(ctx, string(req.Protocol))
	title, err := b.deps.Lookup(appCtx, v, req.Device, req.Item)
	failureTitle = title
	if err != nil {
		if errors.Is(err, core.ErrUnauthorized) {
			b.emitAdmissionDenied(v, req.Item, "", req.Caps, req.Device, string(req.Protocol), true, err)
		}
		return frontend.PlayPlan{}, err
	}
	if title == nil || title.Key != req.Item {
		return frontend.PlayPlan{}, core.ErrNotFound
	}
	_, opensDisc := ctx.Value(discOpenKey{}).(*discOpenAttempt)
	_, inDisc := ctx.Value(discSelectionKey{}).(core.KindInput) // which was asked for when it opened
	if (play || opensDisc || core.PrerollPreparation(ctx)) && !inDisc {
		if err := b.startAllowed(appCtx, v, title); err != nil {
			return frontend.PlayPlan{}, err
		}
	}
	if play && b.deps.ContentGuideDecision != nil {
		if err := b.deps.ContentGuideDecision(ctx, v, title); err != nil {
			return frontend.PlayPlan{}, err
		}
	}
	if b.titleUnreleased(ctx, title) {
		err := &core.UnreleasedError{Title: title.Title, Date: title.Released}
		b.emitAdmissionDenied(v, req.Item, title.Title, req.Caps, req.Device, string(req.Protocol), false, err)
		return frontend.PlayPlan{}, err
	}
	b.applyTitleRuleLimits(ctx, &req, &clientCap, v, title)
	var detail *detailSourceRecord
	if req.DetailSource != "" {
		if req.Version != "" || req.Intent.ExactVersion {
			return frontend.PlayPlan{}, core.ErrNotAvailable
		}
		record, err := b.resolveDetailSource(ctx, frontend.VersionScope{Viewer: v, Device: req.Device, Protocol: req.Protocol, Caps: req.Caps}, req.DetailSource)
		if err != nil {
			return frontend.PlayPlan{}, err
		}
		if record.item != req.Item || (req.ExpectedSourceETag != "" && req.ExpectedSourceETag != record.revision) {
			return frontend.PlayPlan{}, frontend.ErrSourceGone
		}
		req.ExpectedSourceETag = record.revision
		detail = &record
	}
	if req.Intent.Estimate && (req.Intent.AudioOrdinal != nil || req.Intent.SubtitleOrdinal != nil) {
		return frontend.PlayPlan{}, frontend.ErrTrackSourceUnavailable
	}
	if req.Intent.Estimate && req.Intent.ExactVersion {
		info := b.deps.Playback.Estimate(ctx, title, req.Caps)
		dec := core.Decision{Kind: core.DecisionDirectPlay, VideoCopy: !info.AudioOnly(), AudioCopy: true, Container: info.Container}
		if b.deps.Transcoder != nil {
			dec = b.deps.Transcoder.Decide(info, req.Caps, req.Intent.Options)
		}
		return frontend.PlayPlan{Estimated: true, Media: publicMedia(info), Decision: dec}, nil
	}
	versionHandle := ""
	var chosen *core.ReleaseVariant
	discAttempt, discStart := ctx.Value(discOpenKey{}).(*discOpenAttempt)
	autoDiscRelease := false
	allowListedLookup := req.Intent.AllowVersionFallback && !req.Intent.Estimate && !discStart && req.ExpectedSourceETag == ""
	if discStart && req.Version == "" && (b.deps.DiscVariants != nil || b.deps.Variants != nil) {
		var variants []core.ReleaseVariant
		var err error
		// An automatic disc open is a distinct progressive lookup. Do not let
		// an ordinary version snapshot choose a ranked disc backup and bypass
		// the first eligible authored-disc offer arriving from discovery.
		if b.deps.DiscVariants != nil {
			variants, err = b.deps.DiscVariants(ctx, v, title, req.Caps, "", discAttempt.excluded)
		} else if b.deps.Variants != nil {
			variants, err = b.deps.Variants(ctx, v, title, req.Caps)
		}
		if err != nil {
			return frontend.PlayPlan{}, err
		}
		chosen = firstDiscOfferExcluding(variants, "", discAttempt.excluded)
		autoDiscRelease = chosen != nil
		if !autoDiscRelease {
			return frontend.PlayPlan{}, disc.ErrUnsupported
		}
	}
	if req.Intent.ExactVersion && req.ResolvedRelease != "" {
		if req.Version == "" || b.deps.DB == nil || len(req.ResolvedRelease) > 512 {
			return frontend.PlayPlan{}, core.ErrNotAvailable
		}
		h := b.versionHandles(req.Protocol)
		scope := frontend.VersionScope{Viewer: v, Device: req.Device, Protocol: req.Protocol, Caps: req.Caps}
		release := req.ResolvedRelease
		if err := h.verifyResolvedVersion(ctx, scope, req.Item, req.Version, release); err != nil {
			return frontend.PlayPlan{}, err
		}
		versionHandle, req.Version = normalizeVersionHandle(req.Version), release
		if !core.IsExplicitVersionSlotSelector(release) {
			chosen = &core.ReleaseVariant{ID: release}
		}
	} else if req.Intent.ExactVersion {
		if req.Version == "" || b.deps.DB == nil {
			return frontend.PlayPlan{}, core.ErrNotAvailable
		}
		h := b.versionHandles(req.Protocol)
		scope := frontend.VersionScope{Viewer: v, Device: req.Device, Protocol: req.Protocol, Caps: req.Caps, Playback: play && allowListedLookup}
		item, release, err := h.resolveItemVersion(ctx, scope, req.Item, req.Version, allowListedLookup || discStart && b.deps.DiscVariants != nil)
		if err == nil && item == req.Item && discStart && b.deps.DiscVariants != nil {
			if core.IsAutoVersionSelector(release) || core.IsExplicitVersionSlotSelector(release) {
				item, release, err = h.resolveItemVersion(ctx, scope, req.Item, req.Version, false)
			} else {
				discAttempt.release = release
				// Disc discovery is authoritative for concrete disc handles. The
				// normal version snapshot may omit backups still being discovered.
				offers, offerErr := b.deps.DiscVariants(ctx, v, title, req.Caps, release, nil)
				if offerErr != nil {
					return frontend.PlayPlan{}, offerErr
				}
				chosen = firstDiscOffer(offers, release)
				if chosen == nil {
					return frontend.PlayPlan{}, core.ErrSourceUnavailable
				}
			}
		}
		if errors.Is(err, core.ErrNotFound) {
			if parent, _, lerr := h.lookupRow(ctx, scope, req.Version); lerr == nil && parent == req.Item {
				return frontend.PlayPlan{}, core.ErrVersionUnavailable
			}
		}
		if err != nil {
			return frontend.PlayPlan{}, err
		}
		if item != req.Item {
			return frontend.PlayPlan{}, core.ErrNotFound
		}
		versionHandle, req.Version = normalizeVersionHandle(req.Version), release
	}
	viewportWidth, viewportHeight := req.Intent.Options.SDRViewportMaxWidth, req.Intent.Options.SDRViewportMaxHeight
	if req.Intent.ExactVersion && !core.IsAutoVersionSelector(req.Version) {
		clearSDRViewport(&req.Intent.Options)
	}
	if req.ListedRelease != "" {
		if versionHandle == "" || req.Protocol != "silo" || core.IsAutoVersionSelector(req.ListedRelease) || core.IsExplicitVersionSlotSelector(req.ListedRelease) {
			return frontend.PlayPlan{}, core.ErrNotFound
		}
		// Keep the original slot for playback history and open the exact
		// release named by the scoped file offer.
		offer := b.shownVersionOffer(req.Protocol, v.ID, req.Device.ID, versionHandle)
		if offer.Release.ID != req.ListedRelease {
			offer = core.ReleaseVariant{Release: core.Release{ID: req.ListedRelease}}
		}
		offer.ID = req.Version
		chosen = &offer
		req.Intent.AutoVersion = core.IsAutoVersionSelector(req.Version)
		req.Version = req.ListedRelease
	} else if allowListedLookup && versionHandle != "" {
		offer := b.shownVersionOffer(req.Protocol, v.ID, req.Device.ID, versionHandle)
		if core.IsExplicitVersionSlotSelector(req.Version) {
			// The issued slot handle can outlive the in-memory offer or reach
			// another node. Recover the slot's local pick before allowing fallback.
			if offer.Release.ID == "" && b.deps.ProjectVersionSlots != nil {
				local := core.WithLocalResponse(core.WithColdDetail(ctx, title.Key))
				slots, _ := b.deps.ProjectVersionSlots(local, core.ResolveRequest{Title: title, Client: req.Caps, User: v}, core.MaxVariants, true)
				for _, slot := range slots {
					if slot.ID == req.Version {
						offer = slot
						break
					}
				}
			}
		} else if offer.ID == "" {
			offer.ID = req.Version
		}
		chosen = &offer
	}
	if chosen == nil && req.Version != "" {
		if b.deps.Variants == nil {
			return frontend.PlayPlan{}, core.ErrNotAvailable
		}
		variants, err := b.deps.Variants(ctx, v, title, req.Caps)
		if err != nil {
			return frontend.PlayPlan{}, err
		}
		for j := range variants {
			if variants[j].ID == req.Version || variants[j].Release.ID == req.Version {
				chosen = &variants[j]
				break
			}
		}
		if chosen == nil && versionHandle != "" {
			offer := b.shownVersionOffer(req.Protocol, v.ID, req.Device.ID, versionHandle)
			offer.ID = req.Version
			chosen = &offer
		}
		if chosen != nil && chosen.Availability == core.VersionUnavailable && !core.IsAutoVersionSelector(req.Version) && !core.IsExplicitVersionSlotSelector(req.Version) {
			return frontend.PlayPlan{}, core.ErrVersionUnavailable
		}
		if chosen == nil {
			return frontend.PlayPlan{}, core.ErrNotFound
		}
	}
	offered := b.shownVersionOffer(req.Protocol, v.ID, req.Device.ID, versionHandle)
	if req.ListedRelease != "" && offered.Release.ID != req.ListedRelease {
		offered = core.ReleaseVariant{}
	}
	if req.Intent.ExactVersion && (!req.Intent.AutoVersion || req.ListedRelease != "") && !discStart && !req.Intent.Estimate && !core.IsAutoVersionSelector(req.Version) {
		if _, err := b.checkVersionDelivery(req, versionDeliveryFacts(chosen, offered), clientCap); err != nil {
			return frontend.PlayPlan{}, err
		}
	}
	if req.Intent.Estimate {
		var info core.MediaInfo
		if chosen != nil {
			info = chosen.PlaybackFacts()
		} else {
			info = b.deps.Playback.Estimate(ctx, title, req.Caps)
		}
		dec := core.Decision{Kind: core.DecisionDirectPlay, VideoCopy: !info.AudioOnly(), AudioCopy: true, Container: info.Container}
		if b.deps.Transcoder != nil {
			dec = b.deps.Transcoder.Decide(info, req.Caps, req.Intent.Options)
		}
		return frontend.PlayPlan{Estimated: true, Media: publicMedia(info), Decision: dec}, nil
	}
	if !core.PrerollPreparation(ctx) {
		if !b.reservePlan(v.ID) {
			if play {
				b.recordPlanLimit(ctx, v, title, req.Caps, requested)
			}
			return frontend.PlayPlan{}, core.ErrStreamLimit
		}
		defer b.releasePlanReservation(v.ID)
		unlock, err := b.gates.Acquire(ctx, fmt.Sprintf("broker/owner/%d/%s", v.ID, req.Caps.ClientID))
		if err != nil {
			return frontend.PlayPlan{}, err
		}
		defer unlock()
	}
	playback, ok := b.deps.Playback.(core.SurfaceScopedPlayback)
	if !ok {
		return frontend.PlayPlan{}, core.ErrNotAvailable
	}
	release := ""
	prepareExact := req.Intent.ExactVersion || autoDiscRelease
	selector := req.Version
	if chosen != nil {
		if selector != "" && core.IsAutoVersionSelector(selector) {
			prepareExact = false
			req.Intent.ExactVersion = false
		} else {
			release = selector
			if release == "" {
				release = chosen.ID
				if autoDiscRelease {
					release = chosen.Release.ID
				}
			}
		}
	}
	if discStart && release != "" {
		discAttempt.release = release
		if chosen != nil {
			discAttempt.expected = chosen.DiscFormat
		}
	}
	if core.IsExplicitVersionSlotSelector(release) {
		release = core.ExactVersionRelease(release, versionDeliveryFacts(chosen, offered))
		if release == "" {
			release = selector
		}
	}
	discSelection, selectedDisc := ctx.Value(discSelectionKey{}).(core.KindInput)
	rememberedFallback := false
	if remembered, rememberErr := b.rememberedDeliveryRelease(ctx, v.ID, string(req.Protocol), req.Device.ID, req.Item, req.Intent.ClientSessionID); rememberErr != nil {
		return frontend.PlayPlan{}, rememberErr
	} else if !selectedDisc && remembered != "" && release == "" && !prepareExact {
		release, prepareExact, rememberedFallback = remembered, true, true
	}
	// A client can echo the release it was shown as Auto after an owner
	// changes the pin. Re-select before making a new exact source binding.
	// A listed Silo file keeps its exact admission and fallback rules even
	// when it filled Auto. A later pin must not silently change that file.
	autoRelease := req.Intent.AutoVersion && detail == nil && req.ListedRelease == ""
	if release != "" && !selectedDisc && !discStart && req.ExpectedSourceETag == "" && (autoRelease || rememberedFallback) {
		if pins, ok := b.deps.Playback.(interface {
			AutomaticSourceMatchesPin(context.Context, *core.Title, *core.User, core.ClientCaps, string) bool
		}); ok && !pins.AutomaticSourceMatchesPin(ctx, title, v, req.Caps, release) {
			release, prepareExact, rememberedFallback = "", false, false
			selector = ""
			req.Intent.ExactVersion = false
		}
	}
	findSource := playback.SessionForSurface
	if reads, ok := playback.(interface {
		SessionForStaticRead(string, int64, string, core.RatingKey, string, bool) (*core.PlaySession, bool)
	}); ok && req.Caps.StaticRead {
		findSource = reads.SessionForStaticRead
	}
	previous, existed := findSource(string(req.Protocol), v.ID, req.Caps.ClientID, req.Item, release, prepareExact)
	if detail != nil {
		if cached := b.localDetailSource(v.ID, req.Device.ID, req.Protocol, req.Item, *detail); cached != nil && cached.Client.StaticRead == req.Caps.StaticRead {
			previous, existed = cached, true
		}
	}
	useCachedDetail := detail != nil && existed && previous != nil && sourceRevision(previous) == detail.revision && previous.Resolution != nil && previous.Resolution.Release.ID == detail.release
	if detail != nil && !useCachedDetail {
		release, prepareExact, rememberedFallback = detail.release, true, false
		previous, existed = findSource(string(req.Protocol), v.ID, req.Caps.ClientID, req.Item, release, prepareExact)
	}
	if req.ExpectedSourceETag != "" && detail == nil && (!existed || previous == nil || sourceRevision(previous) != req.ExpectedSourceETag) {
		return frontend.PlayPlan{}, frontend.ErrSourceGone
	}
	if !req.Intent.Queued && !req.Intent.AudioSet && !req.Intent.SubtitleSet &&
		req.Intent.AudioOrdinal == nil && req.Intent.SubtitleOrdinal == nil && detail == nil &&
		req.ExpectedSourceETag == "" {
		ctx = b.withSourceDecision(ctx, req, title)
	}
	if conversionForbidden && req.Protocol == "vela" && req.Intent.Options.DirectPlay && req.Intent.OriginalPlayback.Valid() {
		ctx = b.withOriginalSource(ctx, copyRequest(req), title)
	}
	var ps *core.PlaySession
	automatic := detail == nil && (release == "" || autoRelease || rememberedFallback)
	if play && automatic && !selectedDisc && !discStart && !req.Intent.ExactVersion &&
		req.ExpectedSourceETag == "" && b.videoOff(req.Caps) {
		ctx = b.withVideoCopyAdmission(ctx, req, title, clientCap)
	}
	if autoDiscRelease || (req.Intent.AutoVersion && detail == nil) || rememberedFallback {
		ctx = core.WithAutomaticVersion(ctx)
	}
	prepStarted := time.Now()
	if selectedDisc {
		kind, ok := b.deps.Playback.(core.KindPlayback)
		if !ok {
			return frontend.PlayPlan{}, core.ErrNotAvailable
		}
		discSelection.Title = title
		automatic = false
		ps, err = kind.PrepareKind(ctx, v, discSelection, req.Caps)
	} else if useCachedDetail {
		if liveness, ok := b.deps.Playback.(interface{ SessionActive(string) bool }); ok && !liveness.SessionActive(previous.ID) {
			ps, err = b.prepareSurface(ctx, playback, v, req.Item, req.Caps, release, prepareExact)
		} else {
			ps = previous
		}
	} else {
		waitForPreparation, _ := ctx.Value(waitForPreparationKey{}).(bool)
		foregroundPlay := req.Intent.ViewerPlay && !req.Intent.Queued
		if req.Protocol == "vela" && play && !discStart && !foregroundPlay && !waitForPreparation {
			// Let queued preparation yield while the source flight continues.
			// Foreground Play waits for the result under the service deadline.
			ctx = withPrepareWait(ctx, 750*time.Millisecond)
		}
		prepareCtx := ctx
		if prepareExact && versionHandle != "" && !autoRelease && !discStart {
			// The listing names the viewer's choice even if the search now
			// ranks a different release for the same slot.
			prepareCtx, offered = b.exactVersionContext(ctx, req.Item, release, versionDeliveryFacts(chosen, offered))
			// A slot's listed release opens exactly, but it is still that
			// slot's pick: playback records the slot, so the pick stays
			// behind its own entry and Auto keeps its own choice.
			if slot := pickedSlotFor(release, chosen, offered); slot != "" {
				prepareCtx = core.WithPickedVersionSlot(prepareCtx, release, slot)
			}
		}
		if discStart && prepareExact && chosen != nil && chosen.DiscFormat != "" {
			prepareCtx = core.WithExactReleaseChoice(prepareCtx, chosen.Release)
		}
		if req.Protocol == "vela" && req.Intent.ViewerPlay && !req.Intent.Queued && b.deps.Logger != nil {
			b.deps.Logger.DebugContext(prepareCtx, "Vela Play admission ready for source preparation",
				"title_key", req.Item, "admission_ms", b.deps.Now().Sub(requested).Milliseconds())
		}
		openCtx := prepareCtx
		givesWay := play && allowListedLookup && !req.Intent.KeepVersion && prepareExact && versionHandle != "" &&
			!autoRelease && !core.IsAutoVersionSelector(selector)
		var picked core.Release
		if givesWay {
			picked = offered.Release
			picked.ID = release
			var endPatience context.CancelFunc
			openCtx, endPatience = b.withPickPatience(prepareCtx, v, title, req, picked)
			defer endPatience()
		}
		ps, err = b.prepareSurface(openCtx, playback, v, req.Item, req.Caps, release, prepareExact)
		if err != nil && !errors.Is(err, core.ErrPrepareSlow) && allowListedLookup && !req.Intent.KeepVersion && prepareExact && versionHandle != "" && !autoRelease && !core.IsAutoVersionSelector(selector) &&
			!(givesWay && b.titleSilent(v, req)) { // copies of it hang: Auto comes next and waits for each only briefly
			audio := req.Intent.AudioLanguage
			if track, _ := selectedOfferedAudio(&req.Intent, offered.PlaybackFacts()); track != nil {
				audio = track.Language
			}
			copyCtx := ctx
			if givesWay {
				copyCtx = openCtx
			}
			ps, err = core.RetryVersionCopy(copyCtx, offered, audio, err, func(copyCtx context.Context, slot string) (*core.PlaySession, error) {
				return b.prepareSurface(copyCtx, playback, v, req.Item, req.Caps, slot, true)
			})
			if err == nil && ps != nil {
				release = ps.Resolution.Release.ID
				forgetPickedSubtitle(&req.Intent)
			}
		}
		if err != nil && givesWay && ctx.Err() == nil && (openCtx.Err() != nil || core.VersionGivesWay(err)) {
			// One press ends in an error only when nothing plays at all.
			autoCtx := core.WithAutomaticVersion(core.WithTriedVersion(ctx, picked.ID))
			if b.noteSilentPick(v, req, picked, err) {
				autoCtx = core.WithSilentCopy(autoCtx)
			}
			if b.videoOff(req.Caps) {
				autoCtx = b.withVideoCopyAdmission(autoCtx, req, title, clientCap)
			}
			if instead, autoErr := b.prepareSurface(autoCtx, playback, v, req.Item, req.Caps, "", false); autoErr == nil && instead != nil && instead.Resolution != nil {
				if b.deps.Logger != nil {
					b.deps.Logger.InfoContext(ctx, "picked version does not open, playing the automatic one", "title_key", req.Item, "protocol", req.Protocol, "err", err)
				}
				ps, err = instead, nil
				release = ps.Resolution.Release.ID
				req.Version, req.Intent.ExactVersion = release, false
				prepareExact, autoRelease = false, true
				forgetPickedSubtitle(&req.Intent)
			} else if autoErr != nil && openCtx.Err() != nil {
				err = autoErr // the pick only ran out of its time
			}
		}
		_, boundedPrepare := ctx.Value(prepareDeadlineKey{}).(time.Time)
		// Automatic choices can reopen without a version constraint. A source
		// still preparing (ErrPrepareSlow) is not a failed choice: its flight
		// keeps running for the retry, so no other release is started here.
		if err != nil && !(boundedPrepare && errors.Is(err, core.ErrPrepareSlow)) && !discStart && detail == nil && req.ExpectedSourceETag == "" && (rememberedFallback || autoRelease) {
			if fallbackPS, fallbackErr := b.prepareSurface(core.WithTriedVersion(ctx, release), playback, v, req.Item, req.Caps, "", false); fallbackErr == nil && fallbackPS != nil {
				ps, err = fallbackPS, nil
				prepareExact, rememberedFallback = false, false
				req.Intent.ExactVersion = false
				if ps.Resolution != nil && ps.Resolution.Release.ID != "" {
					req.Version = ps.Resolution.Release.ID
					release = ps.Resolution.Release.ID
				}
			} else if (boundedPrepare && errors.Is(fallbackErr, core.ErrPrepareSlow)) || errors.Is(fallbackErr, core.ErrVideoTranscodingDisabled) || errors.As(fallbackErr, new(*core.RequiredAudioLanguageError)) {
				err = fallbackErr
			}
		}
		if conversionForbidden && clientCap.clientKbps > 0 && !discStart &&
			errors.Is(err, core.ErrVideoTranscodingDisabled) {
			// Try the existing over-preset copy fallback only after searching
			// within the preset. Household and network limits still apply.
			lifted := clientCapLifted(req, clientCap.ownerKbps, clientCap.ownerHeight)
			liftedCtx := b.withSourceDecision(prepareCtx, lifted, title)
			if lifted.Intent.Options.DirectPlay && lifted.Intent.OriginalPlayback.Valid() {
				liftedCtx = b.withOriginalSource(liftedCtx, copyRequest(lifted), title)
			}
			if rememberedFallback || autoRelease {
				liftedCtx = core.WithAutomaticVersion(liftedCtx)
				release, prepareExact, rememberedFallback = "", false, false
				req.Intent.ExactVersion = false
			}
			ps, err = b.prepareSurface(liftedCtx, playback, v, req.Item, lifted.Caps, release, prepareExact)
			if err == nil && autoRelease && ps != nil && ps.Resolution != nil {
				req.Version, release = ps.Resolution.Release.ID, ps.Resolution.Release.ID
			}
		}
	}
	resolveOpenDur := time.Since(prepStarted)
	if os.Getenv("ETHER_TRACE_PLAYBACK") != "" {
		slog.Info("playback trace: broker.Plan PrepareSurface",
			"item", req.Item,
			"protocol", req.Protocol,
			"release_req", release,
			"exact", prepareExact,
			"cached_detail", useCachedDetail,
			"existed", existed,
			"prepare_ms", time.Since(prepStarted).Milliseconds(),
			"err", err,
		)
	}
	if err != nil {
		if detail != nil && (errors.Is(err, core.ErrNotFound) || errors.Is(err, core.ErrSourceChanged)) {
			return frontend.PlayPlan{}, frontend.ErrSourceGone
		}
		if req.Intent.ExactVersion && !autoRelease && !discStart && !(conversionForbidden && errors.Is(err, core.ErrVideoTranscodingDisabled)) {
			err = exactVersionOpenError(err)
		}
		return frontend.PlayPlan{}, err
	}
	if ps == nil {
		return frontend.PlayPlan{}, core.ErrNotAvailable
	}
	if core.PrerollPreparation(ctx) {
		if req.Intent.ExactVersion && !ps.Resolution.AcceptsVersion(release) {
			return frontend.PlayPlan{}, core.ErrVersionUnavailable
		}
		return frontend.PlayPlan{PrerollSource: ps.ID}, nil
	}
	if req.ListedRelease != "" && req.Intent.AutoVersion {
		autoRelease = true
	}
	// The binding controls recovery independently of who chose the file.
	if prepareExact && detail == nil {
		binding := core.SourceBindingExplicit
		if rememberedFallback {
			binding = core.SourceBindingRemembered
		} else if autoRelease && !(req.ListedRelease != "" && req.Intent.KeepVersion) {
			binding = core.SourceBindingAuto
		}
		if binder, ok := b.deps.Playback.(core.SourceBinder); ok {
			binder.BindSource(ps.ID, binding)
		}
	}
	// Keep the selected source identifiable when delivery negotiation fails.
	// In particular, an owner pin must explain why it cannot be delivered
	// without concealing which release was kept instead of substituting one.
	defer func() {
		var noPath *frontend.NoCompatiblePathError
		if errors.As(planErr, &noPath) && ps.Resolution != nil && ps.Resolution.Release.ID != "" {
			planErr = fmt.Errorf("release %s: %w", ps.Resolution.Release.ID, planErr)
		}
	}()
	if req.Intent.ExactVersion && !ps.Resolution.AcceptsVersion(release) {
		if !existed || previous == nil || previous.ID != ps.ID {
			b.deps.Playback.Stop(ps.ID)
		}
		return frontend.PlayPlan{}, core.ErrVersionUnavailable
	}
	if detail != nil && (ps.Resolution == nil || ps.Resolution.Release.ID != detail.release) {
		if !existed || previous == nil || previous.ID != ps.ID {
			b.deps.Playback.Stop(ps.ID)
		}
		return frontend.PlayPlan{}, frontend.ErrSourceGone
	}
	existed = existed && previous != nil && previous.ID == ps.ID
	b.acquirePlanSource(ps.ID, !existed)
	stored := false
	pinned := false
	defer func() {
		if !stored {
			b.releasePlanSource(ps.ID, pinned)
		}
	}()
	if !selectedDisc && !discStart {
		b.rememberDiscTitle(v.ID, req.Item, ps)
	}
	if attempt, ok := ctx.Value(discOpenKey{}).(*discOpenAttempt); ok {
		if err := attempt.capture(ps); err != nil {
			return frontend.PlayPlan{}, err
		}
		return frontend.PlayPlan{}, disc.ErrUnsupported
	}
	if selectedDisc {
		if obs, ok := ctx.Value(discInfoObserverKey{}).(func(core.MediaInfo)); ok && obs != nil {
			obs(core.CloneMediaInfo(ps.Info))
		}
		if audioOnly, _ := ctx.Value(discAudioOnlyKey{}).(bool); audioOnly {
			ps.Info = audioOnlyMediaInfo(ps.Info)
			if !ps.Info.HasPlayableMedia() {
				return frontend.PlayPlan{}, &frontend.NoCompatiblePathError{
					RejectedPaths: []frontend.RejectedPlaybackPath{{Path: "audio", Reasons: []string{"no playable audio track"}}},
				}
			}
		}
	}
	b.clearRememberedSDRViewport(ctx, &req.Intent.Options, ps.Resolution, title, v.ID)
	admission := versionAdmission{caps: req.Caps, opts: req.Intent.Options}
	// A later switch to Auto uses the viewport declared on the original request.
	admission.opts.SDRViewportMaxWidth = viewportWidth
	admission.opts.SDRViewportMaxHeight = viewportHeight
	var pinErr error
	if ps.Resolution != nil && offered.Release.ID != "" && offered.Release.ID != ps.Resolution.Release.ID {
		remapOfferedAudio(&req.Intent, offered.Info, ps.Info)
	}
	// Even explicit picks can give way to another copy on corrupt input.
	// Keep the listed revision when Silo forbids that substitution.
	if req.ListedRelease != "" && req.Intent.KeepVersion && req.ExpectedSourceETag == "" {
		req.ExpectedSourceETag = sourceRevision(ps)
		if req.ExpectedSourceETag == "" {
			return frontend.PlayPlan{}, frontend.ErrSourceGone
		}
	}
	ps, pinned, pinErr = b.pinRequestedTracks(ctx, &req, ps)
	if pinErr != nil {
		return frontend.PlayPlan{}, pinErr
	}
	if err := bindSourceTracks(&req.Intent, ps.Info); err != nil {
		return frontend.PlayPlan{}, err
	}
	// A per-language version the viewer picked defaults to that
	// language's track on the opened (probed) source, ahead of the
	// session's fallback defaults and the viewer's general rules.
	chosenID, fulfilled := "", ""
	if chosen != nil {
		chosenID = chosen.ID
	}
	if ps.Resolution != nil {
		fulfilled = ps.Resolution.VersionSelector
	}
	if pickedLanguageTrack(req.Intent, ps.Info) < 0 {
		applyLanguageSlotAudio(&req.Intent, ps.Info, fulfilled, chosenID, selector, req.Version)
	}
	if err := b.selectPlanTracks(ctx, &req, title, ps); err != nil {
		return frontend.PlayPlan{}, err
	}
	planClientCap := clientCap
	if selectedDisc {
		// Authored disc playback delivers virtual Blu-ray/DVD clips over HLS
		// and never lifts the client's declared bitrate or resolution limits
		// into an over-cap copy when conversion cannot be admitted.
		planClientCap = clientCapPolicy{}
		req.Intent.AdaptiveHLS = false
	}
	sourceChosenAt := b.deps.Now()
	admit := b.admitPlanDecision
	if play && !selectedDisc {
		retry := b.noteClientStartupRetry(req, ps, req.Intent.RetrySessionID)
		admit = b.startupAdmission(retry)
	}
	decideStarted := time.Now()
	dec, originalChoice, err := b.admitWithClientCap(ps, &req, planClientCap, admit)
	decideDur := time.Since(decideStarted)
	decisionAt := b.deps.Now()
	if err != nil {
		if req.Protocol == "vela" && req.Intent.ExactVersion && !discStart {
			if refusal := versionIneligibility(err); refusal != nil {
				return frontend.PlayPlan{}, refusal
			}
		}
		return frontend.PlayPlan{}, err
	}
	tracksPinned := pinned
	ps, pinned, pinErr = b.pinOriginalRuntime(ctx, &req, ps, dec, pinned)
	if pinErr != nil {
		return frontend.PlayPlan{}, pinErr
	}
	etag := sourceRevision(ps)
	if req.Intent.ReadChapters && etag != "" && !ps.Info.ChaptersProbed && len(ps.Info.Chapters) == 0 {
		if probe, ok := b.deps.Playback.(interface {
			ProbeChapters(context.Context, string, string) ([]core.Chapter, bool)
		}); ok {
			if chapters, ok := probe.ProbeChapters(ctx, ps.ID, etag); ok {
				updated := *ps
				updated.Info.Chapters, updated.Info.ChaptersProbed = chapters, true
				ps = &updated
			}
		}
	}
	id := rand.Text()
	if req.Intent.SubtitleSet || (req.Intent.Hints != nil && req.Intent.Hints.ManualSubtitle) {
		if err := b.recordStartSubtitleIntent(ctx, v.ID, req.Item); err != nil {
			return frontend.PlayPlan{}, err
		}
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return frontend.PlayPlan{}, core.ErrNotAvailable
	}
	exactRelease := ""
	// The selected logical slot was validated above. Pin its admitted
	// concrete release for Open and all later source-revision checks.
	if (req.Intent.ExactVersion || versionHandle != "") && ps.Resolution != nil && ps.Resolution.Release.ID != "" {
		exactRelease = ps.Resolution.Release.ID
	}
	if detail != nil {
		exactRelease = detail.release
	}
	uploadReservation.Update(plannedUploadDemand(ps.Info, dec), "", planLifetime)
	b.plans[id] = brokerPlan{uploadReservation: uploadReservation, versionAdmission: admission, request: req, source: ps, decision: dec, created: b.deps.Now(), requested: requested, etag: etag, exactRelease: exactRelease, autoRelease: autoRelease, versionHandle: versionHandle, pinned: pinned, runtimePin: pinned && !tracksPinned, budgetCapKbps: budgetCapKbps, clientCap: planClientCap, discAuthored: selectedDisc}
	if budgetCapKbps > 0 && b.deps.RecordUploadCap != nil && ps != nil && ps.ID != "" {
		constrained := req.Caps.MaxBitrateKbps == budgetCapKbps && req.Intent.Options.MaxBitrateKbps == budgetCapKbps &&
			(ps.Info.BitrateKbps <= 0 || ps.Info.BitrateKbps > budgetCapKbps)
		b.deps.RecordUploadCap(ps.ID, budgetCapKbps, constrained)
	}
	stored = true
	b.mu.Unlock()
	direct, remux, transcoding := b.planAlternatives(ps, req)
	hls, hlsContainer, hlsEncode := b.hlsPlanDelivery(ps, req, dec)
	httpOK, httpContainer := b.httpPlanOutput(ps, req, dec)
	var relID string
	var autoReason core.AutoSelectionReason
	if ps.Resolution != nil {
		relID = ps.Resolution.Release.ID
		if req.Protocol == "vela" && !pinned && (automatic || ps.Resolution.AutoSelectionReason == core.AutoSourceBelow4K) {
			switch {
			case rememberedFallback && relID == release:
				autoReason = core.AutoResumeSource
			default:
				autoReason = admittedAutoReason(ps.Resolution)
			}
		}
	}
	var versionCaps *core.ClientCaps
	if req.Protocol == "vela" && ps.Client.Protocol == "vela" {
		caps := ps.Client
		versionCaps = &caps
	}
	if play && b.deps.Logger != nil {
		b.deps.Logger.Info("session plan timing",
			"protocol", string(req.Protocol),
			"plan", id,
			"decision", string(dec.Kind),
			"container", dec.Container,
			"video_copy", dec.VideoCopy,
			"resolve_open_ms", resolveOpenDur.Milliseconds(),
			"decide_ms", decideDur.Milliseconds(),
			"total_ms", time.Since(planReqStarted).Milliseconds(),
		)
	}
	return frontend.PlayPlan{AutoSelectionReason: autoReason, SourceChosenAt: sourceChosenAt, DecisionAt: decisionAt, ID: id, Media: publicMedia(ps.Info), Decision: dec, SelectedSubtitle: sideSubtitleStream(ps, req, dec), DirectPlay: direct, DirectStream: remux, Transcoding: transcoding, VideoTranscodingOff: req.Channel == "" && b.videoOff(req.Caps), HLS: hls, HLSContainer: hlsContainer, HLSEncodesVideo: hlsEncode, HTTP: httpOK, HTTPContainer: httpContainer, ETag: etag, VersionHandle: versionHandle, VersionCaps: versionCaps, ReleaseID: relID, ReleaseName: frontend.PlayingReleaseName(ps), SourceOrigin: frontend.PlayingSourceOrigin(ps), OriginalOverClientCap: originalChoice}, nil
}
func (b *Broker) Open(ctx context.Context, req frontend.OpenRequest) (openedSession frontend.Session, openErr error) {
	openStarted := time.Now()
	opened := b.deps.Now()
	v, err := b.viewer(ctx, req.Viewer)
	if err != nil {
		// Attribute an inactive viewer's Open only if the plan matches the
		// requesting viewer, device and protocol.
		if req.Viewer != nil && req.Device.ID != "" {
			b.mu.Lock()
			p, ok := b.plans[req.PlanID]
			b.mu.Unlock()
			if ok && p.request.Viewer.ID == req.Viewer.ID && p.request.Device.ID == req.Device.ID && p.request.Protocol == req.Protocol {
				b.reportPlaybackFailure(ctx, "open", p.request, nil, err, opened)
			}
		}
		return frontend.Session{}, err
	}
	b.mu.Lock()
	p, ok := b.plans[req.PlanID]
	if b.closed {
		ok = false
	}
	var refusal error
	switch {
	case !ok || p.opening:
		refusal = core.ErrUnauthorized
	case p.request.Viewer.ID != v.ID:
		refusal = core.PlaybackSessionViewerClash
	case req.Device.ID == "":
		refusal = core.PlaybackClientMissing
	case p.request.Device.ID != req.Device.ID:
		refusal = core.PlaybackSessionClientClash
	case p.request.Protocol != req.Protocol:
		refusal = core.PlaybackSessionProtocolClash
	}
	var openEpoch uint64
	if refusal == nil {
		p.opening = true
		b.plans[req.PlanID] = p
		openEpoch = b.nonGroupEpoch[ownerGateKey(v.ID, p.request.Caps.ClientID)]
	}
	b.mu.Unlock()
	if refusal != nil {
		if refusal == core.PlaybackClientMissing && p.request.Protocol == req.Protocol {
			failureReq := p.request
			failureReq.Caps.ClientID = ""
			failureReq.Device = req.Device
			b.reportPlaybackFailure(ctx, "open", failureReq, nil, refusal, opened)
		}
		return frontend.Session{}, refusal
	}
	if p.request.Intent.AllowTranscoding != nil && !*p.request.Intent.AllowTranscoding {
		defer func() { openErr = frontend.WithoutPlaybackConversion(openErr) }()
	}
	var failureTitle *core.Title
	var failureReason error
	if p.source != nil {
		failureTitle = &core.Title{Title: p.source.TitleName}
	}
	gateKey := ownerGateKey(v.ID, p.request.Caps.ClientID)
	if p.live && p.request.Multiview != nil && p.request.Multiview.GroupID != "" {
		gateKey = tileGateKey(v.ID, p.request.Caps.ClientID, p.request.Multiview.GroupID, p.request.Multiview.Tile)
	}
	if p.live && p.request.Caps.GuidePreview && p.request.Caps.ClientID != "" {
		var done func()
		ctx, done = b.beginGuidePreview(ctx, gateKey)
		defer done()
	}
	defer func() {
		b.reportPlaybackFailure(ctx, "open", p.request, failureTitle, cmp.Or(failureReason, openErr), opened)
	}()
	gateCtx, cancelGate := context.WithTimeout(ctx, 10*time.Second)
	unlock, err := b.gates.Acquire(gateCtx, gateKey)
	cancelGate()
	if err != nil {
		// Keep the scoped reference for the bounded sweeper; it must acquire
		// the owner gate before releasing a potentially shared source.
		b.mu.Lock()
		if current, exists := b.plans[req.PlanID]; exists && current.opening {
			current.uploadReservation.Release()
			current.opening = false
			current.created = b.deps.Now().Add(-planLifetime - time.Nanosecond)
			b.plans[req.PlanID] = current
		}
		b.mu.Unlock()
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			return frontend.Session{}, &frontend.SessionBusyError{RetryAfter: time.Second}
		}
		return frontend.Session{}, err
	}
	defer unlock()
	b.mu.Lock()
	current, exists := b.plans[req.PlanID]
	if exists && current.opening {
		delete(b.plans, req.PlanID)
	}
	b.mu.Unlock()
	if !exists || !current.opening {
		return frontend.Session{}, core.ErrNotAvailable
	}
	defer func() {
		if openErr != nil {
			p.uploadReservation.Release()
		}
	}()
	transferred := false
	defer func() {
		if !transferred && p.source != nil {
			b.releasePlanSource(p.source.ID, p.pinned)
		}
	}()
	if b.deps.Now().Sub(p.created) > planLifetime {
		return frontend.Session{}, core.PlaybackPlanExpired
	}
	v, err = b.viewer(ctx, req.Viewer)
	if err != nil {
		return frontend.Session{}, err
	}
	v, err = b.confirm(ctx, v, p.request.Caps)
	if err != nil {
		return frontend.Session{}, err
	}
	if limit := b.deps.BitrateLimit(v); limit > 0 && (p.request.Caps.MaxBitrateKbps == 0 || p.request.Caps.MaxBitrateKbps > limit) {
		return frontend.Session{}, core.PlaybackBitrateChanged
	}
	if p.request.Caps.Remote && b.deps.RemoteBitrateLimit != nil {
		if limit := b.deps.RemoteBitrateLimit(); limit > 0 && (p.request.Caps.MaxBitrateKbps == 0 || p.request.Caps.MaxBitrateKbps > limit) {
			return frontend.Session{}, core.PlaybackBitrateChanged
		}
	}
	if b.deps.ApplyRuleLimits != nil {
		probe := p.request.Caps
		probe.MaxBitrateKbps = 0
		if limit := b.deps.ApplyRuleLimits(ctx, probe, v, nil).MaxBitrateKbps; limit > 0 && (p.request.Caps.MaxBitrateKbps == 0 || p.request.Caps.MaxBitrateKbps > limit) {
			return frontend.Session{}, core.PlaybackBitrateChanged
		}
	}
	if p.live {
		return b.openLive(ctx, req, p, v, openEpoch)
	}
	var title *core.Title
	defer func() {
		if title != nil {
			failureTitle = title
		}
	}()

	if b.isKindKey(p.request.Item) && b.deps.KindSource != nil {
		if in, kerr := b.deps.KindSource(core.WithLiveApp(ctx, string(p.request.Protocol)), v, p.request.Item); kerr == nil && in != nil {
			title = in.Title
		}
	} else {
		var lerr error
		title, lerr = b.deps.Lookup(core.WithLiveApp(ctx, string(p.request.Protocol)), v, req.Device, p.request.Item)
		if lerr != nil {
			return frontend.Session{}, lerr
		}
	}
	if title == nil || title.Key != p.request.Item {
		return frontend.Session{}, core.ErrNotFound
	}
	if b.deps.ContentGuideDecision != nil {
		if err := b.deps.ContentGuideDecision(ctx, v, title); err != nil {
			return frontend.Session{}, err
		}
	}
	if b.titleUnreleased(ctx, title) {
		failureReason = &core.UnreleasedError{Title: title.Title, Date: title.Released}
		return frontend.Session{}, core.ErrNotFound
	}
	if remote, ok := b.deps.Playback.(interface {
		RevalidateSession(context.Context, string) error
	}); ok {
		if err := remote.RevalidateSession(ctx, p.source.ID); err != nil {
			return frontend.Session{}, err
		}
	}
	ps, ok := b.deps.Playback.Session(p.source.ID)
	if !ok || ps == nil || ps.UserID != v.ID || ps.ClientID != p.request.Caps.ClientID || ps.Key != p.request.Item {
		return frontend.Session{}, core.ErrNotAvailable
	}
	if p.exactRelease != "" && (ps.Resolution == nil || ps.Resolution.Release.ID != p.exactRelease) {
		return frontend.Session{}, core.ErrNotAvailable
	}
	// A plan's tag must not describe a source that failed over before Open.
	// Ask the frontend to re-plan instead of handing it a stale revision.
	if p.etag != "" && sourceRevision(ps) != p.etag {
		if p.pinned {
			return frontend.Session{}, frontend.ErrSourceGone
		}
		return frontend.Session{}, core.ErrNotAvailable
	}
	if req.Protocol == "plex" && p.external && core.PlexDecisionHEAD(ctx) {
		id := p.request.Intent.ClientSessionID
		unlockID, err := b.gates.Acquire(ctx, "broker/external/"+id)
		if err != nil {
			return frontend.Session{}, err
		}
		defer unlockID()
		p.uploadReservation.Release()
		probe, _, err := b.reusePlexSession(ctx, v, req, p, ps, id)
		return probe, err
	}
	if reused, ok := b.reuseDirectFileSession(v, req, p, ps); ok {
		// The deferred release drops the plan's own source reference; the
		// kept session holds its own.
		return reused, nil
	}
	if remote, ok := b.deps.Playback.(interface {
		OpenRemoteSource(context.Context, string) error
	}); ok {
		if err := remote.OpenRemoteSource(ctx, p.source.ID); err != nil {
			return frontend.Session{}, err
		}
	}
	id, err := sessionID(req.Protocol)
	if err != nil {
		return frontend.Session{}, err
	}
	if binding, ok := b.deps.Playback.(interface {
		BindClientSession(context.Context, string, string) error
	}); ok {
		if err := binding.BindClientSession(ctx, id, ps.ID); err != nil {
			return frontend.Session{}, err
		}
	} else if b.policy(req.Protocol).DistributedBindings {
		if binding, ok := b.deps.DistributedHLS.(interface {
			BindLocalClientSession(context.Context, string, *core.PlaySession) error
		}); ok {
			if err := binding.BindLocalClientSession(ctx, id, ps); err != nil {
				return frontend.Session{}, err
			}
		}
	}
	if b.policy(req.Protocol).ExternalAdmission && p.external {
		if !validPlexTranscodeID(p.request.Intent.ClientSessionID) {
			return frontend.Session{}, core.ErrNotAvailable
		}
		id = p.request.Intent.ClientSessionID
		unlockID, err := b.gates.Acquire(ctx, "broker/external/"+id)
		if err != nil {
			return frontend.Session{}, err
		}
		defer unlockID()
		if reused, ok, reuseErr := b.reusePlexSession(ctx, v, req, p, ps, id); ok || reuseErr != nil {
			if ok {
				transferred = true
			}
			return reused, reuseErr
		}
	}
	grant := rand.Text()
	playbackID := p.request.Intent.PlaybackID
	if playbackID == "" && !b.policy(req.Protocol).ExternalAdmission {
		playbackID = id
	}
	session := frontend.Session{StaticRead: p.request.Caps.StaticRead, ID: id, MediaPath: "/sessions/media/" + id + "/" + grant + "/file", Protocol: req.Protocol, ViewerID: v.ID, Device: p.request.Device, Item: p.request.Item, StartedAt: b.deps.Now(), PlayMethod: playMethod(p.decision.Kind)}
	if req.Protocol == "silo" {
		session.ClientSessionID = p.request.Intent.ClientSessionID
	} else if b.policy(req.Protocol).ExternalAdmission {
		session.ClientSessionID = playbackID
	}
	if err := b.enrichCapabilities(ctx, &session); err != nil {
		return frontend.Session{}, err
	}
	b.publishSessionDeviceID(ctx, cmp.Or(p.request.Caps.App, session.Device.ID))
	deliverySession := p.request.Intent.ClientSessionID
	if deliverySession == "" {
		deliverySession = id
	}
	s := &brokerSession{began: p.began, versionAdmission: p.versionAdmission, startOver: p.request.Intent.StartOver, autoSubtitleIdentity: new(int), manualSubtitle: p.request.Intent.SubtitleSet || (p.request.Intent.Hints != nil && p.request.Intent.Hints.ManualSubtitle), public: copySession(session), grant: grant, playID: ps.ID, clientID: p.request.Caps.ClientID, playbackID: playbackID, caps: p.request.Caps, opts: p.request.Intent.Options, decision: p.decision, allowTranscoding: p.request.Intent.AllowTranscoding, versionHandle: p.versionHandle, detailSource: normalizeDetailSource(p.request.DetailSource), exactRelease: p.exactRelease, autoRelease: p.autoRelease, sourcePinned: p.pinned, runtimePin: p.runtimePin, sourceETag: p.etag, clientCap: p.clientCap, deliverySession: deliverySession}
	s.discAuthored = p.discAuthored
	if p.request.Intent.PlaybackInfoPlay {
		s.playbackInfoAt = session.StartedAt
	}
	if b.sessionBarriers == nil {
		barrier, barrierErr := b.admitSessionBarrier(ctx, v.ID, string(req.Protocol), p.request.Device.ID, p.request.Item, ps.ID, id)
		if barrierErr != nil {
			if errors.Is(barrierErr, errTransferCommitUnknown) {
				// The durable row may exist. Keep the prepared source; do not Stop it.
				transferred = true
			}
			return frontend.Session{}, barrierErr
		}
		s.transferBarrier = barrier
	}
	s.queued = p.request.Intent.Queued && !p.live && p.request.Multiview == nil
	if b.cluster != nil {
		if err := b.cluster.store.putPlayback(ctx, session, ps.ID, *v, b.deps.Now(), s.queued); err != nil {
			return frontend.Session{}, err
		}
	}
	// Snapshot the open generation before it can be retired. CurrentSource
	// copies the admitted source's in-memory observation.
	var openedSource core.PlaybackSourceObservation
	trackSource := b.historyQueue != nil && !b.policy(session.Protocol).ExternalAdmission
	if trackSource {
		if snapshotter, ok := b.deps.Playback.(core.PlaybackSourceSnapshot); ok {
			openedSource, _ = snapshotter.CurrentSource(ctx, ps.ID)
		}
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		if b.cluster != nil {
			_ = b.cluster.store.remove(ctx, session.ID)
		}
		if s.transferBarrier != nil {
			transferred = true
		}
		return frontend.Session{}, core.ErrNotAvailable
	}
	if b.sessionBarriers != nil {
		barrier, err := b.localSessionBarrierLocked(s)
		if err != nil {
			b.mu.Unlock()
			return frontend.Session{}, err
		}
		s.transferBarrier = barrier
	}
	if !p.external {
		if scoped, ok := b.deps.Playback.(core.SurfaceScopedPlayback); !ok || !scoped.MarkSurfaceOpened(ps.ID) {
			b.mu.Unlock()
			if b.cluster != nil {
				_ = b.cluster.store.remove(ctx, session.ID)
			}
			return frontend.Session{}, core.ErrNotAvailable
		}
	} else if scoped, ok := b.deps.Playback.(core.SurfaceScopedPlayback); ok && !scoped.MarkSurfaceOpened(ps.ID) {
		b.mu.Unlock()
		if b.cluster != nil {
			_ = b.cluster.store.remove(ctx, session.ID)
		}
		if s.transferBarrier != nil {
			transferred = true
		}
		return frontend.Session{}, core.ErrNotAvailable
	}
	b.bindings.Put(&Binding[frontend.PlayIntent]{ID: id, UserID: v.ID, ClientID: s.clientID, Key: session.Item, PlayID: ps.ID, PlaybackID: s.playbackID, Requested: p.request.Intent, Decision: p.decision, Info: ps.Info, Caps: s.caps, Opts: s.opts, UpdatedAt: b.deps.Now()})
	// A queued next item opens beside the playing session; it takes over the
	// device (ownership, supersession) only once it is observed playing.
	var superseded []*brokerSession
	if s.queued {
		superseded = b.collectStaleQueuedLocked(s)
	} else {
		b.owners.BindFor(s.ownerSurface(), v.ID, s.clientID, session.Item, s.playbackID, ps.ID, true, b.deps.Now())
		superseded = b.collectSupersededLocked(s)
	}
	s.uploadReservation = p.uploadReservation
	s.uploadReservation.Update(plannedUploadDemand(ps.Info, p.decision), ps.ID, planLifetime)
	startedEvent := activePlaybackEvent("SessionStarted", s, nil)
	b.sessions[id] = s
	if trackSource {
		b.startSourceHistoryLocked(s, openedSource)
	}
	if b.sessionBarriers != nil && s.transferBarrier != nil {
		b.sessionBarriers.Enqueue(s.transferBarrier.Digest, sessionBarrierWrite{header: *s.transferBarrier})
	}
	if !s.queued && !session.StaticRead {
		b.bumpNonGroupEpochLocked(v.ID, s.clientID)
	}
	b.transferPlanSourceLocked(ps.ID)
	transferred = true
	b.mu.Unlock()
	if noter, ok := b.deps.Playback.(interface{ NotePlayRequest(string, time.Time) }); ok {
		// The play request is the plan's (Jellyfin PlaybackInfo plans and
		// opens in one request); a plan made earlier counts from this open.
		at := p.requested
		if at.IsZero() {
			at = opened
		}
		noter.NotePlayRequest(ps.ID, at)
	}
	if noter, ok := b.deps.Playback.(interface{ NoteStartPosition(string, time.Duration) }); ok {
		noter.NoteStartPosition(ps.ID, p.request.Intent.Position)
	}

	b.finishSuperseded(ctx, superseded, ps.ID)
	if !s.queued {
		b.retireAbandonedSources(s, session.StartedAt)
	}
	if b.cluster != nil {
		b.cluster.ownershipChanged(ctx)
	}
	b.publish(ctx, startedEvent)
	if b.deps.Logger != nil {
		b.deps.Logger.InfoContext(ctx, "session open timing",
			"protocol", string(req.Protocol),
			"session", id,
			"decision", string(p.decision.Kind),
			"total_ms", time.Since(openStarted).Milliseconds(),
		)
	}
	return session, nil
}
func (b *Broker) access(ctx context.Context, a frontend.SessionAccess, id string) (*brokerSession, *core.Viewer, error) {
	return b.accessSession(ctx, a, id, true)
}

func (b *Broker) accessSession(ctx context.Context, a frontend.SessionAccess, id string, enforcePlaybackPolicy bool) (*brokerSession, *core.Viewer, error) {
	return b.accessSessionBinding(ctx, a, id, enforcePlaybackPolicy, true)
}

func (b *Broker) accessSessionBinding(ctx context.Context, a frontend.SessionAccess, id string, enforcePlaybackPolicy, restore bool) (*brokerSession, *core.Viewer, error) {
	viewer, err := b.viewer(ctx, a.Viewer)
	if err != nil {
		return nil, nil, err
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil, nil, core.ErrNotAvailable
	}
	s, ok := b.sessions[id]
	if ok {
		copy := *s
		s = &copy
	}
	b.mu.Unlock()
	if !ok {
		if !restore {
			return nil, nil, core.ErrNotFound
		}
		if err := b.restoreNeutralBinding(ctx, id, &a, "", string(a.Protocol)); err != nil {
			return nil, nil, err
		}
		b.mu.Lock()
		s = b.sessions[id]
		if s != nil {
			copy := *s
			s = &copy
		}
		b.mu.Unlock()
		if s == nil {
			return nil, nil, core.ErrNotFound
		}
	}
	if !b.neutralCurrent(ctx, s) {
		return nil, nil, core.ErrNotAvailable
	}
	owner := a.Owner && viewer.IsOwner && !viewer.Delegated
	if !owner && (s.public.ViewerID != viewer.ID || s.public.Protocol != a.Protocol || a.Device.ID == "" || s.public.Device.ID != a.Device.ID) {
		return nil, nil, core.ErrUnauthorized
	}
	if a.Owner && !owner {
		return nil, nil, core.ErrUnauthorized
	}
	if enforcePlaybackPolicy && !owner {
		confirmed, err := b.confirmCurrent(ctx, viewer, s.caps)
		if err != nil {
			return nil, nil, err
		}
		viewer = confirmed
	}
	return s, viewer, nil
}
func (b *Broker) Events(ctx context.Context, scope frontend.EventScope) (<-chan frontend.Event, error) {
	return b.deps.Events.Subscribe(ctx, scope)
}
func (b *Broker) Recover(ctx context.Context, id, url string, at time.Duration) error {
	return Recover(ctx, b.bindings, b.deps.Playback, id, url, at)
}

// HasBinding reports whether this broker owns an encoder ID.
func (b *Broker) HasBinding(id string) bool { _, ok := b.bindings.Get(id); return ok }

// PlayIDFor maps a public or encoder session ID to its underlying playback session ID.
func (b *Broker) PlayIDFor(id string) string {
	if b == nil || id == "" {
		return ""
	}
	if binding, ok := b.bindings.Get(id); ok {
		return binding.PlayID
	}
	return ""
}

// EncoderPlayback returns the viewer and device behind a bound encoder.
func (b *Broker) EncoderPlayback(id string) *core.PlaySession {
	binding, ok := b.bindings.Get(id)
	if !ok || binding.PlayID == "" {
		return nil
	}
	return &core.PlaySession{
		ID: binding.PlayID, UserID: binding.UserID, ClientID: binding.ClientID,
		Key: binding.Key, Client: binding.Caps,
	}
}

func (b *Broker) TranscodeFor(_ context.Context, id string) (core.HLSSession, bool) {
	// Neutral frontends use the public session ID, which is also the encoder
	// ID. Do not interpret it as a playback source ID: those are distinct.
	if b.HasBinding(id) {
		return b.transcodeSession(id)
	}
	for _, encoderID := range b.bindings.ByPlayID(id) {
		if hs, ok := b.transcodeSession(encoderID); ok && hs != nil {
			return hs, true
		}
	}
	return nil, false
}
func (b *Broker) publishSessionDeviceID(ctx context.Context, deviceID string) {
	if b.deps.PublishDeviceID != nil && deviceID != "" {
		b.deps.PublishDeviceID(ctx, deviceID)
	}
}

func (b *Broker) Sessions(ctx context.Context, a frontend.SessionAccess) ([]frontend.Session, error) {
	v, err := b.viewer(ctx, a.Viewer)
	if err != nil {
		return nil, err
	}
	owner := a.Owner && v.IsOwner && !v.Delegated
	if a.Owner && !owner {
		return nil, core.ErrUnauthorized
	}
	if err = b.restoreNeutralScope(ctx, a); err != nil {
		return nil, err
	}
	b.mu.Lock()
	livenessState, checkState := b.deps.Playback.(interface {
		SessionLiveness(string) core.SessionLivenessState
	})
	visChecker, checkVisible := b.deps.Playback.(interface{ SessionVisible(string) bool })
	liveness, checkLiveness := b.deps.Playback.(interface{ SessionActive(string) bool })
	var out []frontend.Session
	isolated := map[string]bool{}
	b.prunePreviewsLocked()
	for _, s := range b.previews {
		if owner || s.public.ViewerID == v.ID {
			out = append(out, s.public)
			isolated[s.public.ID] = true
		}
	}
	for _, s := range b.sessions {
		if !s.live && s.playID != "" {
			if a.VisibleOnly {
				if checkVisible {
					if !visChecker.SessionVisible(s.playID) {
						continue
					}
				} else if checkLiveness && !liveness.SessionActive(s.playID) {
					continue
				}
			} else if checkState {
				// Keep freshly opened Starting sessions reachable for follow-up
				// stream/subtitle/control lookups right after PlaybackInfo, while
				// excluding Idle and Stopped sessions.
				st := livenessState.SessionLiveness(s.playID)
				if st != core.SessionLivenessStarting && st != core.SessionLivenessPlaying && st != core.SessionLivenessPaused && st != core.SessionLivenessAway {
					continue
				}
			} else if checkVisible {
				if !visChecker.SessionVisible(s.playID) {
					continue
				}
			} else if checkLiveness && !liveness.SessionActive(s.playID) {
				continue
			}
		}
		if owner || s.public.ViewerID == v.ID {
			pub := s.public
			if !s.live && s.format == "" {
				// A session whose stream has not been started yet is not
				// serving /file; keep alias callers on StartStream.
				pub.MediaPath = ""
			}
			out = append(out, pub)
		}
	}
	b.mu.Unlock()
	localCount := len(out)
	if b.cluster != nil {
		remote, err := b.cluster.remote(ctx)
		if err != nil {
			return nil, err
		}
		for _, r := range remote {
			if owner || r.session.ViewerID == v.ID {
				out = append(out, r.session)
			}
		}
	}
	visible := out[:0]
	for i := range out {
		if !isolated[out[i].ID] && out[i].Purpose != "preview" && b.cluster != nil {
			var active bool
			var err error
			if !b.policy(out[i].Protocol).ExternalAdmission {
				active, err = b.cluster.store.current(ctx, out[i].ID)
			} else if i < localCount {
				active, err = b.cluster.store.ownsExternal(ctx, out[i].ID)
			} else {
				active = true // Remote entries were filtered by the cluster query.
			}
			if err != nil {
				return nil, err
			}
			if !active {
				continue
			}
		}
		if err := b.enrichCapabilities(ctx, &out[i]); err != nil {
			return nil, err
		}
		visible = append(visible, out[i])
	}
	return visible, nil
}
func (b *Broker) Report(ctx context.Context, a frontend.SessionAccess, id string, t frontend.Timeline) error {
	// A server's own report of a play that has moved is stale: it records nothing.
	if !frontend.IsByViewer(ctx) && b.playMoved(ctx, a.Protocol, id) {
		return frontend.ErrPlayMoved
	}
	if handled, err := b.previewControl(ctx, a, id, t.State == "stopped"); handled {
		return err
	}
	if t.State == "stopped" {
		if handled, err := b.stopUnloadedFilm(ctx, a, id, &t); handled {
			return err
		}
		if frontend.IsByViewer(ctx) {
			ctx = context.WithValue(ctx, explicitStop{}, id)
		}
	}
	if handled, err := b.queueFilmProgress(ctx, a, id, t); handled {
		return err
	}
	if _, handled, err := b.forwardNeutralControl(ctx, a, id, "report", t, frontend.StreamRequest{}); handled {
		return err
	}
	// Resolve ownership first. Reconfirm playback policy under the owner
	// gate only if this report will actually apply session effects.
	s, _, err := b.accessSessionBinding(ctx, a, id, false, frontend.IsByViewer(ctx))
	if errors.Is(err, core.ErrNotFound) && (b.cluster == nil || !b.policy(a.Protocol).ExternalAdmission) {
		item, retired, retiredErr := b.retiredAccess(ctx, a, id)
		if retiredErr != nil {
			return retiredErr
		}
		if retired {
			// Static playback opens a second session and retires the one
			// PlaybackInfo minted. Infuse keeps reporting that first id.
			// A bare stop still does not rewind a resume point.
			if item != 0 && b.policy(a.Protocol).DistributedBindings && !mediaBrowserStopWithoutProgress(a.Protocol, t) && (t.Position > 0 || t.Duration > 0) {
				viewer, err := b.viewer(ctx, a.Viewer)
				if err != nil || viewer == nil {
					return core.ErrUnauthorized
				}
				return b.recordItemTimeline(ctx, a, viewer, id, item, &t)
			}
			return nil
		}
	}
	if errors.Is(err, core.ErrNotFound) && b.cluster != nil {
		return b.cluster.forwardReport(ctx, a, id, t)
	}
	if err != nil {
		return err
	}
	gate := ownerGateKey(s.public.ViewerID, s.clientID)
	var unlock func()
	if t.State == "buffering" && frontend.TimelineStored(ctx) && t.Sequence == 0 && ctx.Value(sampleReportKey{}) == nil {
		// The adapter already committed this unsequenced buffering report.
		// Avoid waiting for a source transition to report its liveness. The next
		// heartbeat observes whichever session won the transition.
		var acquired bool
		unlock, acquired = b.gates.TryAcquire(gate)
		if !acquired {
			return ctx.Err()
		}
	} else if a.Protocol == "vela" && t.Sequence > 0 {
		// A version command can hold the owner gate while opening a source.
		// Return a retryable response before writing any progress so this
		// observation cannot land on a source that replaced its generation.
		var acquired bool
		unlock, acquired = b.gates.TryAcquire(gate)
		if !acquired {
			return &frontend.SessionBusyError{RetryAfter: time.Second}
		}
	} else {
		unlock, err = b.gates.Acquire(ctx, gate)
		if err != nil {
			return err
		}
	}
	defer unlock()
	s, v, err := b.accessSession(ctx, a, id, t.State != "stopped")
	if err != nil {
		return err
	}
	if b.cluster != nil && b.policy(s.public.Protocol).ExternalAdmission {
		owned, err := b.cluster.store.ownsExternal(ctx, id)
		if err != nil {
			return err
		}
		if !owned {
			return b.cluster.forwardReport(ctx, a, id, t)
		}
	}
	if a.Item != 0 && a.Item != s.public.Item {
		return nil
	}
	if v.ID != s.public.ViewerID {
		if v, err = b.viewer(ctx, &core.Viewer{ID: s.public.ViewerID}); err != nil {
			return err
		}
	}
	// A revoked session may still stop and release resources, but cannot write
	// further progress after its title or channel becomes inaccessible.
	if err := b.mayGoOn(ctx, v, s); err != nil {
		if t.State == "stopped" {
			return b.stopLocked(ctx, s)
		}
		return err
	}
	if t.Started && s.public.StaticRead {
		if err := b.retireOtherItemsForStart(ctx, a, s.public.ViewerID, s.public.Item); err != nil {
			return err
		}
	}
	// A queued item takes over only after an authorized playback report.
	if s.queued && (t.State == "playing" || t.State == "paused" || t.State == "buffering") {
		if err := b.activateQueued(ctx, id); err != nil {
			return err
		}
		s, _, err = b.accessSession(ctx, a, id, true)
		if err != nil {
			return err
		}
	}
	if s.queued && t.State == "stopped" {
		return b.stopLocked(ctx, s)
	}
	if s.outgoing {
		// Playing out after its successor took over: already recorded as
		// played; its stop ends it, other reports change nothing.
		if t.State == "stopped" {
			b.retireOutgoing(ctx, s.public.ID, "")
		}
		return nil
	}
	if b.cluster != nil && !b.policy(s.public.Protocol).ExternalAdmission {
		active, updated, err := b.cluster.store.brokerRowState(ctx, s.public.ID)
		if err != nil {
			return err
		}
		if active == 3 {
			b.adoptOutgoing(ctx, s.public.ID, updated.Add(OutgoingHandover))
			if t.State == "stopped" {
				b.retireOutgoing(ctx, s.public.ID, "")
			}
		}
		// A media read loads a lost play without claiming it. The viewer's
		// report claims it, which only the server that now coordinates may.
		if active == -1 && s.restored && frontend.IsByViewer(ctx) && b.claimRestored(ctx, id) {
			active = 1
		}
		if active != 1 {
			return nil
		}
	}
	report, sequenced := ctx.Value(sampleReportKey{}).(*sampleReport)
	accepted, rollbackSequence := true, func() {}
	if !sequenced {
		accepted, rollbackSequence, err = b.acceptSequence(ctx, s, t.Sequence)
	}
	if err != nil {
		return err
	}
	if !accepted {
		if s.live && s.public.Protocol == "silo" && ctx.Value(forwardedBrokerControl{}) == nil {
			return frontend.ErrStaleLiveReport
		}
		return nil
	}
	if err := b.enrichCapabilities(ctx, &s.public); err != nil && b.deps.OnEventError != nil {
		b.deps.OnEventError(err)
	}
	if (s.originalFailure || s.originalAwaitingProgress) && t.State == "stopped" {
		if t.SourceError {
			b.notePlayerFailure(s, true)
		}
		return b.stopLocked(ctx, s)
	}
	if !s.live {
		reportedID := t.PlaybackID
		if reportedID == s.public.ID {
			reportedID = s.playbackID
		}
		if b.owners.StaleFor(s.ownerSurface(), s.public.ViewerID, s.clientID, s.public.Item, reportedID) {
			rollbackSequence()
			if b.owners.StaleFor(s.ownerSurface(), s.public.ViewerID, s.clientID, s.public.Item, s.playbackID) {
				if t.SourceError {
					b.notePlayerFailure(s, true)
				}
				return b.stopLocked(ctx, s)
			}
			return nil
		}
	}
	if t.StartupStalled && s.public.Protocol == "plex" && t.State == "stopped" {
		if playback, ok := b.deps.Playback.(interface{ NoteStalledStart(string) }); ok {
			playback.NoteStalledStart(s.playID)
		}
		return b.stopLocked(ctx, s)
	}
	if t.State == "stopped" && (t.SourceError || t.DecoderError || mediaBrowserStopWithoutProgress(s.public.Protocol, t)) {
		b.applyJellyfinTimeline(s, t)
	}
	if t.SourceError || t.DecoderError {
		terminal := t.State == "stopped" || t.State == "ended"
		if s.public.Protocol == "vela" && t.DecoderError {
			b.keepStartupFailure(s, b.startupVideoFailure(s, false), "player reported startup failure")
		}
		if t.SourceError {
			b.notePlayerFailure(s, terminal)
		} else if terminal {
			if playback, ok := b.deps.Playback.(interface{ NotePlayerFailure(string) }); ok {
				playback.NotePlayerFailure(s.playID)
			}
		} else if !s.live {
			// An error report can still echo "playing" from the attempt
			// that just failed. Let the next valid sample confirm playback.
			return nil
		}
	}
	if s.live {
		if (s.public.Protocol == "vela" || s.public.Protocol == "silo") && (t.State == "playing" || t.State == "paused" || t.State == "buffering") {
			if live, ok := b.deps.Live.(interface {
				TouchLiveSession(context.Context, *core.Viewer, string) error
			}); ok {
				liveCtx := core.WithLiveApp(ctx, string(s.public.Protocol))
				// TouchLiveSession uses the state to distinguish a paused viewer from one waiting for media.
				liveCtx = core.WithVelaLivePlayback(liveCtx, core.VelaLivePlayback{State: t.State, Position: t.Position, Sequence: t.Sequence})
				if s.public.Protocol == "vela" && t.AudioShaping != nil {
					liveCtx = core.WithLiveAudioShaping(liveCtx, &core.LiveAudioShapingReport{State: *t.AudioShaping, Sequence: t.Sequence})
				}
				if err := live.TouchLiveSession(liveCtx, v, s.playID); err != nil {
					rollbackSequence()
					return err
				}
			}
		}
		b.publish(ctx, activePlaybackEvent("SessionUpdated", s, &t))
		if t.State == "stopped" {
			return b.stopLocked(ctx, s)
		}
		return nil
	}
	if mediaBrowserStopWithoutProgress(s.public.Protocol, t) {
		return b.stopLocked(ctx, s)
	}
	if err := b.observeSubtitleSelection(ctx, s, t); err != nil && !errors.Is(err, core.ErrSourceChanged) {
		rollbackSequence()
		return err
	}
	saveProgress := !t.SuppressWatch
	if source, ok := b.deps.Playback.Session(s.playID); ok && source != nil {
		if saveProgress && s.format == frontend.StreamDirect && s.public.Protocol != "plex" &&
			(source.Decision == "" || source.Decision == core.DecisionDirectPlay) {
			saveProgress = b.redirectTimelineDelivered(source, &t)
		}
		if source.Info.Duration > 0 && (t.Duration <= 0 || !source.Info.Estimated) {
			t.Duration = source.Info.Duration
		}
	}
	// Keep active broker ownership alive when Plex's shared v39 history
	// expires idle entries. Never refresh a superseded binding.
	if !b.owners.StaleFor(s.ownerSurface(), s.public.ViewerID, s.clientID, s.public.Item, s.playbackID) {
		b.owners.BindFor(s.ownerSurface(), s.public.ViewerID, s.clientID, s.public.Item, s.playbackID, s.playID, false, b.deps.Now())
	}
	originSession := s.public.ID
	if b.policy(s.public.Protocol).ExternalAdmission && s.playbackID != "" {
		originSession = s.playbackID
	}
	ctx = state.WithOrigin(ctx, state.Origin{Surface: s.public.Protocol, SessionID: originSession, StartOver: s.startOver, ClientID: s.public.Device.ID, App: s.caps.App})
	if s.discAuthored {
		ctx = core.WithDiscNavigation(ctx)
	}
	var notify func()
	reserved := false
	if s.public.Protocol == "vela" {
		b.mu.Lock()
		if b.closed || b.timelineReserved >= 256 {
			b.mu.Unlock()
			rollbackSequence()
			return errors.New("sessions: timeline effects capacity reached")
		}
		b.timelineReserved++
		b.mu.Unlock()
		reserved = true
		defer func() {
			if reserved {
				b.mu.Lock()
				b.timelineReserved--
				b.mu.Unlock()
			}
		}()
	}
	if sequenced {
		err = b.deps.Progress.(receiptProgress).ProgressWithReceipt(ctx, s.public.ViewerID, s.public.Item, t.Position, t.Duration, t.State, b.sampleReceipt(ctx, s, report))
	} else if !saveProgress {
		// Keep timeline and stop handling for a start that delivered no media.
	} else if progress, ok := b.deps.Progress.(interface {
		AcceptProgress(context.Context, int64, core.RatingKey, time.Duration, time.Duration, string) (func(), error)
	}); ok && s.public.Protocol == "vela" && s.public.Item.Kind() != core.KindExtra {
		notify, err = progress.AcceptProgress(ctx, s.public.ViewerID, s.public.Item, t.Position, t.Duration, t.State)
	} else if !mediaBrowserStartAtZero(s.public.Protocol, t) {
		err = RecordProgress(ctx, b.deps.Progress, s.public.ViewerID, s.public.Item, t.Position, t.Duration, t.State)
	}
	if err != nil {
		rollbackSequence()
		if b.policy(s.public.Protocol).ExternalAdmission && t.State == "stopped" {
			return errors.Join(err, b.stopLocked(ctx, s))
		}
		if sequenced && errors.Is(err, errSampleNotApplied) && report.outcome == frontend.ReportReplayed && report.sample.Stop {
			return b.stopLocked(ctx, s)
		}
		return err
	}
	if sequenced {
		report.outcome = frontend.ReportApplied
	}
	if t.State == "playing" || t.State == "paused" || t.State == "buffering" {
		b.mu.Lock()
		if live := b.sessions[id]; live != nil {
			position := t.Position
			live.originalPosition = &position
			if t.State == "playing" && saveProgress {
				live.originalAwaitingProgress = false
				live.confirmedPlayback = true
			}
			if t.AudioStreamIndex != nil {
				index := *t.AudioStreamIndex
				live.originalAudio = &index
			}
			if t.SubtitleStreamIndex != nil {
				index := *t.SubtitleStreamIndex
				live.originalSubtitle = &index
			}
		}
		b.mu.Unlock()
	}

	if s.public.Protocol == "vela" && t.AudioShaping != nil {
		if playback, ok := b.deps.Playback.(interface {
			ObserveAudioShaping(string, core.AudioShapingState)
		}); ok {
			playback.ObserveAudioShaping(s.playID, *t.AudioShaping)
		}
	}
	if s.format != "" {
		b.recordSourceHistory(ctx, s)
	}
	if toucher, ok := b.deps.Playback.(interface{ Touch(string) }); ok && (t.State == "playing" || t.State == "paused") {
		toucher.Touch(s.playID)
	}
	if s.public.Protocol != "vela" {
		b.applyTimelineEffects(ctx, s, v, t)
		b.publish(ctx, activePlaybackEvent("SessionUpdated", s, &t))
	} else {
		b.enqueueTimelineEffect(s, v, t, notify)
		reserved = false
	}
	if t.State == "stopped" {
		return b.stopLocked(ctx, s)
	}
	if err = b.saveNeutralBinding(ctx, id, true); err != nil {
		return err
	}
	if s.public.Protocol != "vela" {
		if t.State == "playing" {
			b.enqueueSubtitleWork(s)
		}
	}
	return nil
}

// recordItemTimeline writes a Jellyfin or Emby watch update without stopping
// the playback that replaced this session.
func (b *Broker) recordItemTimeline(ctx context.Context, a frontend.SessionAccess, viewer *core.Viewer, sessionID string, item core.RatingKey, t *frontend.Timeline) error {
	origin := t.PlaybackID
	if origin == "" {
		origin = sessionID
	}
	ctx = state.WithOrigin(ctx, state.Origin{Surface: a.Protocol, SessionID: origin, ClientID: a.Device.ID})
	saveProgress := true
	if scoped, ok := b.deps.Playback.(core.SurfaceScopedPlayback); ok {
		source, found := scoped.SessionForSurface(string(a.Protocol), viewer.ID, clientKey(a.Protocol, a.Device), item, "", false)
		if found && source != nil && source.Decision == core.DecisionDirectPlay {
			saveProgress = b.redirectTimelineDelivered(source, t)
		}
	}
	if saveProgress && !mediaBrowserStartAtZero(a.Protocol, *t) {
		if err := RecordProgress(ctx, b.deps.Progress, viewer.ID, item, t.Position, t.Duration, t.State); err != nil {
			return err
		}
	}
	if progress, ok := b.deps.Playback.(interface {
		PlaybackProgressAction(int64, string, core.RatingKey, time.Duration, string, bool)
	}); ok {
		progress.PlaybackProgressAction(viewer.ID, clientKey(a.Protocol, a.Device), item, t.Position, t.State, t.UserAction || t.Started)
	} else if progress, ok := b.deps.Playback.(core.PlaybackTimeline); ok {
		progress.PlaybackProgress(viewer.ID, clientKey(a.Protocol, a.Device), item, t.Position, t.State)
	}
	b.onTimeline(ctx, viewer, item, *t)
	return nil
}

// ReportItemProgress records a Jellyfin or Emby timeline that names an item
// instead of a broker session.
// keepItemSessionsActive is what Report does for a session's own timeline:
// the open sessions of this viewer, device and title stay active, and their
// output learns the player is playing or paused. Jellyfin Web reports
// progress without a PlaySessionId, so its reports arrive here; without this
// a player that buffered ahead (or paused) for longer than the idle timeout
// had its stream closed as idle, and its next segment request got a 404.
func (b *Broker) keepItemSessionsActive(ctx context.Context, viewer *core.Viewer, a frontend.SessionAccess, item core.RatingKey, t frontend.Timeline) error {
	type match struct{ id, clientID string }
	b.mu.Lock()
	var active []match
	for id, s := range b.sessions {
		if s.public.ViewerID == viewer.ID && s.public.Protocol == a.Protocol && s.public.Device.ID == a.Device.ID && s.public.Item == item {
			active = append(active, match{id: id, clientID: s.clientID})
		}
	}
	b.mu.Unlock()
	for _, m := range active {
		if err := b.keepItemSessionActive(ctx, viewer, m.id, m.clientID, t); err != nil {
			return err
		}
	}
	return nil
}

// keepItemSessionActive applies an item-only report to one session under the
// owner gate Report holds, so its track observation and automatic subtitle
// start see the session as it is now.
func (b *Broker) keepItemSessionActive(ctx context.Context, viewer *core.Viewer, id, clientID string, t frontend.Timeline) error {
	unlock, err := b.gates.Acquire(ctx, ownerGateKey(viewer.ID, clientID))
	if err != nil {
		return err
	}
	defer unlock()
	b.mu.Lock()
	live := b.sessions[id]
	if live == nil || live.public.ViewerID != viewer.ID {
		b.mu.Unlock()
		return nil
	}
	snapshot := *live
	s := &snapshot
	b.mu.Unlock()
	if toucher, ok := b.deps.Playback.(interface{ Touch(string) }); ok {
		toucher.Touch(s.playID)
	}
	NotifyTranscodeActivity(b.deps.Transcoder, s.public.ID, t.State)
	// Only the current playback takes the report's tracks: a superseded
	// or not yet observed session keeps its own.
	if s.public.Protocol == "vela" || !b.isCurrentStartedSource(s) {
		return nil
	}
	if t.PlaybackID != "" && t.PlaybackID != s.public.ID && t.PlaybackID != s.playbackID {
		return nil
	}
	if !s.matchesMediaSource(t.MediaSourceHandle, t.DefaultSource) {
		return nil
	}
	if s.public.Protocol == "jellyfin" && b.currentMediaPolicy(ctx, viewer, s) {
		b.applyJellyfinTimeline(s, t)
	}
	// The report's audio and subtitle indices follow the rules of a
	// session's own timeline: a changed subtitle vetoes automatic work.
	if err := b.observeSubtitleSelection(ctx, s, t); err != nil {
		if errors.Is(err, core.ErrSourceChanged) {
			return nil
		}
		return err
	}
	// A source switch before the worker starts must not retarget this report.
	if t.State == "playing" {
		if ps, ok := b.deps.Playback.Session(s.playID); ok && ps != nil {
			if revision := core.SourceRevision(ps); revision != "" {
				b.abandonEarlyStartup(s.public.ID)
				b.startSubtitleWork(s, frontend.SessionAccess{Viewer: &core.Viewer{ID: viewer.ID}, Device: s.public.Device, Protocol: s.public.Protocol}, revision, nil, nil, time.Time{})
			}
		}
	}
	return nil
}

func (b *Broker) ReportItemProgress(ctx context.Context, a frontend.SessionAccess, item core.RatingKey, t frontend.Timeline) error {
	if !b.policy(a.Protocol).DistributedBindings {
		return core.ErrUnauthorized
	}
	viewer, err := b.viewer(ctx, a.Viewer)
	if err != nil || a.Device.ID == "" || item == 0 {
		return core.ErrUnauthorized
	}
	if b.deps.ResolveTitleAlias != nil {
		item, err = b.deps.ResolveTitleAlias(ctx, item)
		if err != nil {
			return err
		}
	}
	lookup := b.deps.MediaLookup
	if lookup == nil {
		lookup = b.deps.Lookup
	}
	if lookup == nil {
		return core.ErrNotAvailable
	}
	title, err := lookup(core.WithLiveApp(ctx, string(a.Protocol)), viewer, a.Device, item)
	if err != nil || title == nil || title.Key != item {
		if err != nil {
			return err
		}
		return core.ErrNotFound
	}
	// No session names this report, so its duration is the client's. One far
	// shorter than the title's runtime is a trailer, theme or preview the
	// client attributed to the title: it neither writes the title's progress
	// nor stops the title's own playback.
	if frontend.ForeignMediaDuration(title.Runtime, t.Duration) {
		return nil
	}
	// Emby and Jellyfin can send item-only reports without a runtime.
	// Apply the resume and completion thresholds on the first report too.
	if t.Duration <= 0 {
		t.Duration = title.Runtime
	}
	if t.Started && (a.Protocol == "jellyfin" || a.Protocol == "emby") {
		unlock, err := b.gates.Acquire(ctx, ownerGateKey(viewer.ID, clientKey(a.Protocol, a.Device)))
		if err != nil {
			return err
		}
		err = b.retireOtherItemsForStart(ctx, a, viewer.ID, item)
		unlock()
		if err != nil {
			return err
		}
	}
	if !mediaBrowserStopWithoutProgress(a.Protocol, t) {
		if err := b.recordItemTimeline(ctx, a, viewer, t.PlaybackID, item, &t); err != nil {
			return err
		}
	}
	if t.State == "playing" || t.State == "paused" {
		if err := b.keepItemSessionsActive(ctx, viewer, a, item, t); err != nil {
			return err
		}
	}
	if t.State == "stopped" {
		clientID := clientKey(a.Protocol, a.Device)
		unlock, err := b.gates.Acquire(ctx, fmt.Sprintf("broker/owner/%d/%s", viewer.ID, clientID))
		if err != nil {
			return err
		}
		defer unlock()
		b.mu.Lock()
		var toStop []*brokerSession
		for _, s := range b.sessions {
			if s.public.ViewerID == viewer.ID && s.public.Protocol == a.Protocol && s.public.Device.ID == a.Device.ID && s.public.Item == item {
				toStop = append(toStop, s)
			}
		}
		b.mu.Unlock()
		for _, s := range toStop {
			if s.public.Protocol == "jellyfin" && b.isCurrentStartedSource(s) &&
				(t.PlaybackID == "" || t.PlaybackID == s.public.ID || t.PlaybackID == s.playbackID) &&
				s.matchesMediaSource(t.MediaSourceHandle, t.DefaultSource) && b.currentMediaPolicy(ctx, viewer, s) {
				b.applyJellyfinTimeline(s, t)
			}
			if t.SourceError {
				b.notePlayerFailure(s, true)
			}
			if err := b.stopLocked(ctx, s); err != nil {
				return err
			}
		}
	}
	return nil
}

// ReportProgress records a Plex timeline that has no playback source.
// It does not prepare or stop one.
func (b *Broker) ReportProgress(ctx context.Context, a frontend.SessionAccess, item core.RatingKey, t frontend.Timeline) error {
	viewer, err := b.viewer(ctx, a.Viewer)
	if err != nil || !b.policy(a.Protocol).ExternalAdmission || a.Device.ID == "" || item == 0 {
		return core.ErrUnauthorized
	}
	if !frontend.IsByViewer(ctx) && b.titleMoved(ctx, a.Protocol, viewer.ID, a.Device.ID, item) {
		return frontend.ErrPlayMoved
	}
	ctx = state.WithOrigin(ctx, state.Origin{Surface: a.Protocol, SessionID: t.PlaybackID, ClientID: a.Device.ID})
	if !t.SuppressWatch {
		if err := RecordProgress(ctx, b.deps.Progress, viewer.ID, item, t.Position, t.Duration, t.State); err != nil {
			return err
		}
	}
	if progress, ok := b.deps.Playback.(interface {
		PlaybackProgressAction(int64, string, core.RatingKey, time.Duration, string, bool)
	}); ok {
		progress.PlaybackProgressAction(viewer.ID, a.Device.ID, item, t.Position, t.State, t.UserAction || t.Started)
	} else if progress, ok := b.deps.Playback.(core.PlaybackTimeline); ok {
		progress.PlaybackProgress(viewer.ID, a.Device.ID, item, t.Position, t.State)
	}
	b.onTimeline(ctx, viewer, item, t)
	return nil
}
func (b *Broker) Stop(ctx context.Context, a frontend.SessionAccess, id string) error {
	// Only the viewer ends a play that another server has.
	if !frontend.IsByViewer(ctx) && b.playMoved(ctx, a.Protocol, id) {
		return frontend.ErrPlayMoved
	}
	if handled, err := b.previewControl(ctx, a, id, true); handled {
		return err
	}
	if handled, err := b.stopUnloadedFilm(ctx, a, id, nil); handled {
		return err
	}
	if frontend.IsByViewer(ctx) {
		ctx = context.WithValue(ctx, explicitStop{}, id)
	}
	if _, handled, err := b.forwardNeutralControl(ctx, a, id, "stop", frontend.Timeline{}, frontend.StreamRequest{}); handled {
		return err
	}
	// A server's own stop takes no play over in order to end it.
	s, _, err := b.accessSessionBinding(ctx, a, id, false, frontend.IsByViewer(ctx))
	if errors.Is(err, core.ErrNotFound) {
		return b.forwardStop(ctx, a, id)
	}
	if err != nil {
		return err
	}
	unlock, err := b.gates.Acquire(ctx, fmt.Sprintf("broker/owner/%d/%s", s.public.ViewerID, s.clientID))
	if err != nil {
		return err
	}
	defer unlock()
	s, viewer, err := b.accessSession(ctx, a, id, false)
	if err != nil {
		return err
	}
	if b.cluster != nil && b.policy(s.public.Protocol).ExternalAdmission {
		owned, err := b.cluster.store.ownsExternal(ctx, id)
		if err != nil {
			return err
		}
		if !owned {
			return b.forwardStop(ctx, a, id)
		}
	}
	if a.Item != 0 && a.Item != s.public.Item {
		return nil
	}
	if !s.outgoing && b.cluster != nil && !b.policy(s.public.Protocol).ExternalAdmission {
		active, updated, err := b.cluster.store.brokerRowState(ctx, s.public.ID)
		if err != nil {
			return err
		}
		if active == 3 {
			b.adoptOutgoing(ctx, s.public.ID, updated.Add(OutgoingHandover))
			b.retireOutgoing(ctx, s.public.ID, "")
			return nil
		}
	}
	if s.outgoing {
		b.retireOutgoing(ctx, s.public.ID, "")
		return nil
	}
	if viewer.ID != s.public.ViewerID {
		viewer, err = b.deps.ActiveViewer(ctx, s.public.ViewerID)
	}
	if err == nil && viewer != nil && !s.live && !b.owners.StaleFor(s.ownerSurface(), s.public.ViewerID, s.clientID, s.public.Item, s.playbackID) {
		if s.format != "" {
			if b.currentMediaPolicy(ctx, viewer, s) {
				b.recordSourceHistory(ctx, s)
			}
		} else if stop := a.DecisionStop; stop != nil && !a.Owner && s.public.Protocol == "plex" &&
			(stop.PlaybackID != "" || stop.SourceID != "") &&
			(stop.PlaybackID == "" || stop.PlaybackID == s.playbackID) &&
			(stop.SourceID == "" || stop.SourceID == s.playID) {
			if tracks, ok := b.Playback().(frontend.PlaybackDecisionTracks); ok && b.currentMediaPolicy(ctx, viewer, s) {
				tracks.RememberStoppedDecisionTracks(ctx, s.playID, s.public.ID, s.playbackID)
			}
		}
	}
	return b.stopLocked(ctx, s)
}

func (b *Broker) forwardStop(ctx context.Context, a frontend.SessionAccess, id string) error {
	// Only the viewer's stop is passed on. A quiet app here, or a timer, says
	// nothing of a play on another server.
	if b.cluster == nil || ctx.Value(forwardedBrokerControl{}) != nil || !frontend.IsByViewer(ctx) {
		return nil
	}
	v, err := b.viewer(ctx, a.Viewer)
	if err != nil {
		return err
	}
	owner := a.Owner && v.IsOwner && !v.Delegated
	if a.Owner && !owner {
		return core.ErrUnauthorized
	}
	remote, err := b.cluster.remote(ctx)
	if err != nil {
		return err
	}
	for _, r := range remote {
		if r.session.ID != id {
			continue
		}
		if !owner && (r.session.ViewerID != v.ID || r.session.Protocol != a.Protocol || a.Device.ID == "" || r.session.Device.ID != a.Device.ID) {
			return core.ErrUnauthorized
		}
		if a.Item != 0 && a.Item != r.session.Item {
			return nil
		}
		var decisionStop *frontend.StoppedDecisionSource
		if stop := a.DecisionStop; stop != nil && r.sourceID != "" &&
			(stop.SourceID == "" || stop.SourceID == r.sourceID) &&
			(stop.PlaybackID == "" || stop.PlaybackID == r.session.ClientSessionID) {
			decisionStop = &frontend.StoppedDecisionSource{PlaybackID: r.session.ClientSessionID, SourceID: r.sourceID}
		}
		payload, err := json.Marshal(remoteStop{Node: r.node, ID: id, ActorID: v.ID, DeviceID: a.Device.ID, Protocol: a.Protocol, Owner: owner, Item: a.Item, DecisionStop: decisionStop})
		if err != nil {
			return err
		}
		return b.cluster.node.Publish(ctx, brokerStopTopic, payload)
	}
	return nil
}

func (b *Broker) stopLocked(ctx context.Context, s *brokerSession) error {
	return b.stopSessionLocked(ctx, s, true)
}

func (b *Broker) stopSessionLocked(ctx context.Context, s *brokerSession, retireEncoder bool) error {
	// A hand-off leaves the play to another server, and ends nothing that the
	// apps or that server share.
	handoff := false
	// Only the play that the viewer named is theirs to end. All else that stops
	// here on the way is this server's clean-up.
	viewers := ctx.Value(explicitStop{}) == s.public.ID
	if s.playRecord.Epoch > 0 && viewers {
		if err := b.deps.Plays.Stop(ctx, s.playRecord); err != nil {
			return err
		}
	} else if s.playRecord.Epoch > 0 {
		b.mu.Lock()
		closing, lost := b.closed, b.deps.Plays.Lost(s.playRecord)
		b.mu.Unlock()
		if handoff = closing; !handoff && lost {
			// A play lost because somebody stopped it, on any server, has no
			// record left. This server is then the one that announces the end.
			_, err := b.deps.Plays.Lookup(ctx, s.playRecord.Kind, s.playRecord.ID)
			handoff = !errors.Is(err, core.ErrNotFound)
		} else if !handoff {
			over, err := b.deps.Plays.Retire(ctx, s.playRecord)
			if err != nil {
				return err
			}
			handoff = !over
		}
	} else if s.live && !viewers {
		handoff = b.channelElsewhere(ctx, s.public.ID)
	}
	if err := b.retireAudio(ctx, s); err != nil {
		return err
	}
	if s.autoSubtitleCancel != nil {
		s.autoSubtitleCancel()
	}
	if s.distributed {
		if storage, ok := b.deps.DistributedHLS.(neutralBindingStore); ok {
			if err := storage.DeleteNeutralBinding(ctx, s.public.ID); err != nil {
				return err
			}
		}
	}
	b.mu.Lock()
	current, ok := b.sessions[s.public.ID]
	var hold *trickplay.Holder
	if ok {
		hold = current.trickplay
	}
	stopSource := false
	var reads []*core.ReadRetirement
	if ok {
		s = current
		reads = slices.Clone(s.servingReads)
		delete(b.sessions, s.public.ID)
		b.rememberRetiredLocked(s)
		if !s.live {
			stopSource = b.releaseSessionSourceLocked(s.playID)
		}
	}
	transfers := b.lazyTransfers[s.public.ID]
	delete(b.lazyTransfers, s.public.ID)
	b.mu.Unlock()
	for _, cancel := range transfers {
		cancel()
	}
	waitReadRetirement(reads)
	if hold != nil {
		// Plex applies its own idle rule after the stop, so other sources of
		// the same release keep their thumbnails.
		hold.Close(!b.policy(s.public.Protocol).ExternalAdmission)
	}
	if !ok {
		return nil
	}
	if s.sourcePinned {
		if pins, ok := b.deps.Playback.(core.PlaybackRevisionPin); ok {
			pins.UnpinSourceRevision(s.playID)
		}
	}
	if b.cluster != nil && !handoff {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		if err := b.cluster.store.remove(cleanupCtx, s.public.ID); err != nil && b.deps.OnEventError != nil {
			b.deps.OnEventError(err)
		}
		cancel()
		if !b.policy(s.public.Protocol).ExternalAdmission {
			b.cluster.announceRetired(ctx, s)
		}
	}
	b.bindings.Remove(s.public.ID)
	if s.live {
		stop := frontend.ByServer(ctx)
		if viewers {
			stop = frontend.ByViewer(ctx)
		}
		err := b.deps.Live.Stop(stop, &core.Viewer{ID: s.public.ViewerID}, s.playID)
		// The broker already authenticated and removed this exact session.
		// A live idle reaper may have joined its backend before the next switch;
		// absence is successful retirement, not a failure to start the new item.
		if errors.Is(err, core.ErrNotFound) {
			err = nil
		}
		b.settleRetirement(context.WithoutCancel(ctx), s, err == nil)
		// A channel that another server has goes on: there is no end to announce.
		if !handoff {
			b.cleanupSampleReceipt(ctx, s)
			b.publish(ctx, activePlaybackEvent("SessionStopped", s, nil))
		}
		return err
	}
	if handoff {
		if playback, ok := b.deps.Playback.(core.PlaybackHandover); ok {
			playback.NoteMoved(s.playID)
		}
	}
	// A superseded playback may share the replacement's source.
	if stopSource && b.owners.supersededSharesSource(s) {
		stopSource = false
	}
	if err := b.retireSessionBackends(ctx, s, stopSource, retireEncoder); err != nil && b.deps.OnEventError != nil {
		b.deps.OnEventError(err)
	}
	// The successor still serves this public ID. A cluster-wide
	// SessionStopped would end its Vela plan on the next piece.
	if handoff {
		return nil
	}
	// Receipt retirement must follow encoder release. The queue may have
	// closed during shutdown, when cleanup can fall back to the writer.
	b.cleanupSampleReceipt(ctx, s)
	b.publish(ctx, activePlaybackEvent("SessionStopped", s, nil))
	return nil
}

// CleanupStoppedPlayback retires local broker sessions whose underlying
// playback session has already ended or expired, releasing their encoders,
// lazy bindings, and grants cleanly without issuing a cluster stop command.
func (b *Broker) CleanupStoppedPlayback(ctx context.Context, playID string) bool {
	return b.cleanupStoppedSource(ctx, playID, false)
}

// CleanupStoppedLive retires local broker sessions whose live source has
// stopped, including multiview tiles.
func (b *Broker) CleanupStoppedLive(ctx context.Context, playID string) bool {
	return b.cleanupStoppedSource(ctx, playID, true)
}

func (b *Broker) cleanupStoppedSource(ctx context.Context, playID string, live bool) bool {
	if b == nil || playID == "" {
		return false
	}
	b.mu.Lock()
	var entries []brokerSession
	for _, s := range b.sessions {
		if s.live == live && s.playID == playID {
			entries = append(entries, *s)
		}
	}
	b.mu.Unlock()
	stopped := len(entries) > 0
	for i := range entries {
		if !b.stopSourceSession(ctx, &entries[i], false) {
			stopped = false
		}
	}
	return stopped
}

func (b *Broker) stopSourceSession(ctx context.Context, s *brokerSession, command bool) bool {
	gateKey := ownerGateKey(s.public.ViewerID, s.clientID)
	if s.multiviewGroup != "" {
		gateKey = tileGateKey(s.public.ViewerID, s.clientID, s.multiviewGroup, s.multiviewTile)
	}
	unlock, err := b.gates.Acquire(ctx, gateKey)
	if err != nil {
		return false
	}
	defer unlock()
	// The source can stop while this gate is held by a new Plex open
	// reusing the same public ID. Retire only the source that ended.
	b.mu.Lock()
	current := b.sessions[s.public.ID]
	matches := current != nil && current.live == s.live && current.playID == s.playID && current.public.StartedAt.Equal(s.public.StartedAt)
	b.mu.Unlock()
	if !matches {
		return true
	}
	if command {
		cmd := frontend.Command{Kind: frontend.CommandStop}
		b.publish(ctx, frontend.Event{Type: "SessionCommand", ViewerID: s.public.ViewerID, SessionID: s.public.ID, TargetProtocol: s.public.Protocol, TargetDeviceID: s.public.Device.ID, Command: &cmd})
	}
	if err := b.stopLocked(ctx, s); err != nil {
		if b.deps.OnEventError != nil {
			b.deps.OnEventError(err)
		}
		return false
	}
	return true
}

// StopPlayback stops every local broker session fed by a source ID.
func (b *Broker) StopPlayback(ctx context.Context, playID string) bool {
	b.mu.Lock()
	if preview, ok := b.previews[playID]; ok {
		b.retirePreviewLocked(playID, preview)
		b.mu.Unlock()
		return true
	}
	var entries []brokerSession
	for _, s := range b.sessions {
		if s.playID == playID {
			entries = append(entries, *s)
		}
	}
	b.mu.Unlock()
	if b.stopShortMedia(playID) {
		return true
	}
	stopped := true
	for i := range entries {
		if !b.stopSourceSession(ctx, &entries[i], true) {
			stopped = false
		}
	}
	if len(entries) == 0 && b.cluster != nil {
		remote, err := b.cluster.remote(ctx)
		if err != nil {
			if b.deps.OnEventError != nil {
				b.deps.OnEventError(err)
			}
			return false
		}
		for _, r := range remote {
			if r.sourceID != "" && r.sourceID == playID {
				payload, err := json.Marshal(remoteStop{Node: r.node, SourceID: playID})
				if err == nil {
					err = b.cluster.node.Publish(ctx, brokerStopTopic, payload)
				}
				if err != nil && b.deps.OnEventError != nil {
					b.deps.OnEventError(err)
				}
				return err == nil
			}
		}
	}
	return len(entries) > 0 && stopped
}

// Close stops local broker sessions and prevents new plans or opens.
func (b *Broker) Close(ctx context.Context) {
	b.mu.Lock()
	if b.closed && len(b.sessions) == 0 && len(b.plans) == 0 {
		b.mu.Unlock()
		return
	}
	firstClose := !b.closed
	b.closed = true
	b.multiviewGroups = nil
	b.nonGroupEpoch = nil
	for id, s := range b.previews {
		b.retirePreviewLocked(id, s)
	}
	b.previews = nil
	b.endedPreviews = nil
	var discPrewarms []*discPrewarm
	for _, warm := range b.discPrewarms {
		discPrewarms = append(discPrewarms, warm)
		if warm.timer != nil {
			warm.timer.Stop()
		}
	}
	b.discPrewarms = nil
	for _, job := range b.previewPreparations {
		job.cancel()
		if !job.started {
			job.err = core.ErrNotAvailable
			close(job.done)
		}
	}
	b.previewPreparations = nil
	if firstClose && b.historyQueue != nil {
		close(b.historyQueue)
	}
	if b.timelineCancel != nil {
		b.timelineCancel()
	}
	timelineDone := b.timelineDone
	var transferCancels []context.CancelFunc
	for _, transfers := range b.lazyTransfers {
		for _, cancel := range transfers {
			transferCancels = append(transferCancels, cancel)
		}
	}
	b.lazyTransfers = nil
	lazyCancel, lazyDone := b.lazyCleanupCancel, b.lazyCleanupDone
	var ids, planIDs []string
	seen := make(map[string]bool)
	for _, s := range b.sessions {
		if s.autoSubtitleCancel != nil {
			s.autoSubtitleCancel()
		}
		if s.live {
			if live, ok := any(b).(interface{ detachLive(string) bool }); ok && live.detachLive(s.playID) {
				continue
			}
		}
		if !seen[s.playID] {
			ids = append(ids, s.playID)
			seen[s.playID] = true
		}
	}
	for id := range b.plans {
		planIDs = append(planIDs, id)
	}
	b.mu.Unlock()
	for _, warm := range discPrewarms {
		if warm.source.Close != nil {
			warm.source.Close()
		}
		if warm.cancel != nil {
			warm.cancel()
		}
	}
	for _, cancel := range transferCancels {
		cancel()
	}
	if firstClose {
		b.drainSourceHistory()
	}
	b.autoSubtitleWG.Wait()
	b.previewWG.Wait()
	// Shutdown must still release sessions when its caller has already been
	// canceled; bound the cleanup so an unresponsive gate cannot block forever.
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), b.shutdownTimeout)
	defer cancel()
	if b.deps.Plays != nil {
		if _, err := b.deps.Plays.Release(cleanupCtx); err != nil && b.deps.OnEventError != nil {
			b.deps.OnEventError(err)
		}
	}
	if b.endLife != nil {
		context.AfterFunc(cleanupCtx, b.endLife)
	}
	if timelineDone != nil {
		select {
		case <-timelineDone:
		case <-cleanupCtx.Done():
		}
	}
	if lazyCancel != nil {
		lazyCancel()
	}
	if lazyDone != nil {
		select {
		case <-lazyDone:
		case <-cleanupCtx.Done():
			if b.deps.OnEventError != nil {
				b.deps.OnEventError(fmt.Errorf("sessions: lazy cleanup worker did not stop during shutdown"))
			}
		}
	}
	// The bounded plan sweeper stays alive until outstanding owner gates and
	// in-flight opens release their references, even after this budget expires.
	for _, id := range ids {
		if !b.StopPlayback(cleanupCtx, id) && b.deps.OnEventError != nil {
			b.deps.OnEventError(fmt.Errorf("sessions: could not stop playback %s during shutdown", id))
		}
	}
	for _, id := range planIDs {
		b.dropPlan(cleanupCtx, id, true)
	}
	if firstClose {
		// Stop and retire source owners first, then give queued admissions a
		// separate budget before the application closes the database.
		drainCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		b.waitLocalLazyFlights(drainCtx)
		var drains sync.WaitGroup
		for _, closeQueue := range []func(context.Context) error{
			queueClose(b.deliveryWrites), queueClose(b.sessionBarriers), queueClose(b.lazyWrites), queueClose(b.sourceOfferWrites), queueClose(b.lazyFlightWrites), queueClose(b.xtreamWrites), queueClose(b.detailSourceWrites),
		} {
			if closeQueue != nil {
				drains.Go(func() {
					if err := closeQueue(drainCtx); err != nil && b.deps.OnEventError != nil {
						b.deps.OnEventError(err)
					}
				})
			}
		}
		drains.Wait()
		stop()
	}
	if firstClose && b.cluster != nil {
		b.cluster.close()
	}
}

func queueClose[K comparable, V any](q *store.Outbox[K, V]) func(context.Context) error {
	if q == nil {
		return nil
	}
	return q.Close
}

// admitPlanDecision decides delivery for a resolved source and applies the
// request's admission rules (transcoding policy, delivery modes, and Vela's
// HLS/HTTP output check).
func (b *Broker) admitPlanDecision(ps *core.PlaySession, req *frontend.PlanRequest) (core.Decision, error) {
	dec, err := b.decideTracks(ps, req)
	if err != nil {
		return dec, err
	}
	if req.Channel == "" && b.videoOff(req.Caps) && decisionEncodesVideo(dec, ps.Info) {
		return core.Decision{}, &frontend.NoCompatiblePathError{
			RejectedPaths: []frontend.RejectedPlaybackPath{{Path: "video", Reasons: []string{reasonVideoTranscodingOff}}},
			Cause:         core.ErrVideoTranscodingDisabled,
		}
	}
	if req.Intent.AllowTranscoding != nil && !*req.Intent.AllowTranscoding && decisionEncodes(dec, ps.Info) {
		return core.Decision{}, &frontend.NoCompatiblePathError{RejectedPaths: []frontend.RejectedPlaybackPath{{Path: "transcode", Reasons: []string{"transcode not allowed"}}}}
	}
	if (dec.Kind == core.DecisionDirectPlay && !req.Intent.Options.DirectPlay) || (dec.Kind == core.DecisionRemux && !req.Intent.Options.DirectStream) {
		return core.Decision{}, &frontend.NoCompatiblePathError{RejectedPaths: []frontend.RejectedPlaybackPath{{Path: string(dec.Kind), Reasons: []string{"delivery mode not allowed by client"}}}}
	}
	if decisionEncodesVideo(dec, ps.Info) {
		if err := b.admitPlannedEncoder(ps.Info, dec); err != nil {
			return core.Decision{}, capacityError(err)
		}
	}
	if req.Protocol == "vela" && dec.Kind != core.DecisionDirectPlay {
		hlsAllowed, _ := b.hlsPlanOutput(ps, *req, dec)
		httpAllowed := false
		if ps.Info.Video() == nil && ps.Info.HasPlayableMedia() {
			httpAllowed, _ = b.httpPlanOutput(ps, *req, dec)
		}
		if !hlsAllowed && !httpAllowed {
			outErr := &frontend.NoCompatiblePathError{RejectedPaths: []frontend.RejectedPlaybackPath{{Path: "original", Reasons: b.originalRejection(ps.Info, *req)}, {Path: "hls", Reasons: []string{outputRejection(dec, ps.Info, req.Intent.AllowTranscoding)}}}}
			if req.Channel == "" && b.videoOff(req.Caps) {
				if hlsDec, ok := b.hlsOutputDecision(ps, req.Caps, req.Intent.Options, req.Intent.AllowTranscoding, dec); !ok && decisionEncodesVideo(hlsDec, ps.Info) {
					outErr.RejectedPaths[1].Reasons = []string{reasonVideoTranscodingOff}
					outErr.Cause = core.ErrVideoTranscodingDisabled
				}
			}
			return core.Decision{}, outErr
		}
	}
	return dec, nil
}

func (b *Broker) admitPlannedEncoder(info core.MediaInfo, dec core.Decision) error {
	if admitter, ok := b.deps.Transcoder.(interface {
		AdmitDecision(core.MediaInfo, core.Decision) error
	}); ok {
		return admitter.AdmitDecision(info, dec)
	}
	return nil
}

// admitWithClientCap runs admit under the request's caps. When Vela supplied a
// client streaming cap (client.maxBitrate, together with maxWidth/maxHeight):
//   - If nothing within the cap can play (or only an unconverted copy over the
//     cap), it falls back to the original with only the client's cap lifted
//     (owner bitrate and height caps still apply).
//   - If the client's cap converted an otherwise direct-playable original, it
//     returns that original decision as an unselected explicit choice without
//     starting any work.
func (b *Broker) admitWithClientCap(ps *core.PlaySession, req *frontend.PlanRequest, cap clientCapPolicy, admit func(*core.PlaySession, *frontend.PlanRequest) (core.Decision, error)) (core.Decision, *core.Decision, error) {
	dec, err := admit(ps, req)
	if cap.clientKbps > 0 && (err != nil || (dec.Kind != core.DecisionDirectPlay && !decisionEncodes(dec, ps.Info))) {
		lifted := clientCapLifted(*req, cap.ownerKbps, cap.ownerHeight)
		if liftedDec, liftedErr := admit(ps, &lifted); liftedErr == nil && !decisionEncodes(liftedDec, ps.Info) && (err != nil || liftedDec.Kind == core.DecisionDirectPlay) {
			dec, err, *req = liftedDec, nil, lifted
		}
	}
	if err != nil {
		return core.Decision{}, nil, err
	}
	var originalChoice *core.Decision
	if cap.clientKbps > 0 && dec.Kind != core.DecisionDirectPlay {
		if d, e := b.decideProfile(ps, clientCapLifted(*req, cap.ownerKbps, cap.ownerHeight)); e == nil && d.Kind == core.DecisionDirectPlay {
			originalChoice = &d
		}
	}
	return b.preferHLSForSlowSource(ps, *req, dec, admit), originalChoice, nil
}

func (b *Broker) preferHLSForSlowSource(ps *core.PlaySession, req frontend.PlanRequest, dec core.Decision, admit func(*core.PlaySession, *frontend.PlanRequest) (core.Decision, error)) core.Decision {
	if (dec.Kind != core.DecisionDirectPlay && !dec.VideoCopy) || req.Protocol != "vela" || req.Channel != "" ||
		!req.Intent.Options.DirectStream || req.Caps.NoVideoTranscode || b.videoOff(req.Caps) ||
		(req.Intent.AllowTranscoding != nil && !*req.Intent.AllowTranscoding) || b.deps.Transcoder == nil {
		return dec
	}
	var sourceKbps, outputKbps int
	if !req.VelaClientOpening {
		if budget, ok := b.deps.Playback.(interface {
			SourceRateBudget(*core.PlaySession) (int, int)
		}); ok {
			sourceKbps, outputKbps = budget.SourceRateBudget(ps)
		}
	}
	clientCap, copyPeak, measuredLink := b.clientOpeningBudget(ps, req, dec)
	// The encoder targets an average. Leave room inside the opening
	// budget for its advertised HLS peak and mux overhead.
	clientTarget := clientCap * 4 / 5
	clientOpening := clientTarget > 0 && (outputKbps <= 0 || clientTarget < outputKbps)
	restoreCopy := clientOpening && outputKbps <= 0
	coldOpening := false
	if clientOpening {
		sourceKbps, outputKbps = copyPeak, clientTarget
		coldOpening = true
	} else if !req.VelaClientOpening && outputKbps <= 0 && dec.Kind != core.DecisionDirectPlay {
		if cold, ok := b.deps.Playback.(interface {
			ColdCopyRateBudget(*core.PlaySession) (int, int)
		}); ok {
			sourceKbps, outputKbps = cold.ColdCopyRateBudget(ps)
			coldOpening = outputKbps > 0
		}
	}
	if outputKbps <= 0 {
		return dec
	}
	segmented := req
	segmented.Intent.Options.DirectPlay = false
	segmented.Intent.Options.DirectStream = false
	segmented.Intent.Options.MaxBitrateKbps = stricterLimit(segmented.Intent.Options.MaxBitrateKbps, outputKbps)
	segmented.Intent.Options.BudgetedDolbyVisionEncode = clientOpening && transcode.OutputDynamicRange(ps.Info, dec) == "dv"
	encoded, encodeErr := admit(ps, &segmented)
	if encodeErr != nil || !encoded.EncodesVideo(ps.Info) ||
		segmented.Intent.Options.SubtitleStream != req.Intent.Options.SubtitleStream ||
		(clientOpening && transcode.OutputDynamicRange(ps.Info, dec) != "dv" && transcode.HDROutput(ps.Info, dec) && !transcode.HDROutput(ps.Info, encoded)) {
		return dec
	}
	if clientOpening {
		if restoreCopy {
			encoded.ClientOpeningCapKbps = outputKbps
			encoded.ClientOpeningCopyKbps = copyPeak
		}
		if b.deps.Logger != nil {
			b.deps.Logger.Info("starting HLS with a client delivery budget", "session", ps.ID, "copy_peak_kbps", copyPeak, "output_cap_kbps", outputKbps, "measured_link", measuredLink)
		}
	} else if b.deps.Logger != nil {
		b.deps.Logger.Info("starting HLS with a source delivery budget", "session", ps.ID, "source_kbps", sourceKbps, "output_cap_kbps", outputKbps)
	}
	encoded.ColdSourceOpening = coldOpening
	return encoded
}

func (b *Broker) clientOpeningBudget(ps *core.PlaySession, req frontend.PlanRequest, dec core.Decision) (capKbps, peakKbps int, measured bool) {
	video := ps.Info.Video()
	if !req.Intent.ViewerPlay || req.Intent.Queued || !req.Intent.AdaptiveHLS || req.Intent.Position != 0 ||
		req.Intent.Options.QualityPinned || !dec.VideoCopy || dec.Kind == core.DecisionDirectPlay || ps.Info.Estimated ||
		video == nil || (video.Width < 3800 && video.Height < 2000) {
		return 0, 0, false
	}
	info := ps.Info
	if info.Size > 0 && info.Duration > 0 {
		info.BitrateKbps = max(info.BitrateKbps, int(float64(info.Size)*8/info.Duration.Seconds()/1000))
	}
	peak := transcode.HLSCopyPeakKbps(info, 0)
	estimate, ok := b.deps.Playback.(interface{ ClientOpeningBudgetKbps(*core.PlaySession) int })
	link := 0
	if ok {
		link = estimate.ClientOpeningBudgetKbps(ps)
	}
	if link < 1000 {
		if b.deps.Logger != nil {
			b.deps.Logger.Info("keeping video copy without a measured client delivery limit", "session", ps.ID, "copy_peak_kbps", peak)
		}
		return 0, 0, false
	}
	if peak <= link {
		return 0, 0, true
	}
	return min(link, 30_000), peak, true
}

// clientCapLifted is req without the client's own streaming cap (bitrate and
// width/height box); ownerKbps (viewer limit, away cap, upload budget) and
// ownerHeight (quality rule, app compatibility override) stay.
func clientCapLifted(req frontend.PlanRequest, ownerKbps, ownerHeight int) frontend.PlanRequest {
	req.Intent.Options.MaxBitrateKbps = ownerKbps
	req.Caps.MaxBitrateKbps = ownerKbps
	req.Intent.Options.MaxWidth = 0
	req.Intent.Options.MaxHeight = ownerHeight
	req.Caps.MaxHeight = ownerHeight
	return req
}

func stricterLimit(a, b int) int {
	if a <= 0 || (b > 0 && b < a) {
		return b
	}
	return a
}

// Keep the household limits even when the viewer explicitly chooses Original.
// Evaluate the title rules before intersecting them with the Vela preset, so
// a stricter client preset cannot hide a household limit on the same axis.
func (b *Broker) applyTitleRuleLimits(ctx context.Context, req *frontend.PlanRequest, policy *clientCapPolicy, viewer *core.Viewer, title *core.Title) {
	if policy.clientKbps == 0 || b.deps.ApplyRuleLimits == nil {
		req.Caps = b.applyRuleLimits(ctx, req.Caps, &req.Intent.Options, viewer, title)
		return
	}
	owner := clientCapLifted(*req, policy.ownerKbps, policy.ownerHeight)
	caps := b.applyRuleLimits(ctx, owner.Caps, nil, viewer, title)
	policy.ownerKbps, policy.ownerHeight = caps.MaxBitrateKbps, caps.MaxHeight
	caps.MaxBitrateKbps = stricterLimit(req.Caps.MaxBitrateKbps, caps.MaxBitrateKbps)
	caps.MaxHeight = stricterLimit(req.Caps.MaxHeight, caps.MaxHeight)
	req.Caps = caps
	req.Intent.Options.MaxBitrateKbps = stricterLimit(req.Intent.Options.MaxBitrateKbps, caps.MaxBitrateKbps)
}

func (b *Broker) applyRuleLimits(ctx context.Context, caps core.ClientCaps, opts *core.DecideOptions, v *core.Viewer, title *core.Title) core.ClientCaps {
	if b == nil || b.deps.ApplyRuleLimits == nil {
		return caps
	}
	updated := b.deps.ApplyRuleLimits(ctx, caps, v, title)
	if opts != nil && updated.MaxBitrateKbps > 0 && (opts.MaxBitrateKbps == 0 || updated.MaxBitrateKbps < opts.MaxBitrateKbps) {
		opts.MaxBitrateKbps = updated.MaxBitrateKbps
	}
	return updated
}
