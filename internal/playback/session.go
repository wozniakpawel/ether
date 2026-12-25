package playback

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

// identity is what makes two Prepare calls the same playback.
type identity struct {
	userID                 int64
	clientID               string
	key                    core.RatingKey
	surface                string
	variant                string
	exact                  bool
	staticRead             bool
	discNavigation         bool
	automaticVersion       bool
	replacement            bool   // staged Auto source while the current delivery is still open
	versionHandover        bool   // capacity reservation for a switch ready to commit
	decisionHead           bool   // a capability probe cannot supply a viewing reservation
	broadcastPreloadHeight int    // separate ordinary, SDR preload and UHD preload sources
	broadcastReadyRelease  string // a ready UHD opening can only reuse its exact release
}

type probeRangeReads struct {
	ranges atomic.Int64
	reads  atomic.Int64
	bytes  atomic.Int64
}

type probeRangeReadsKey struct{}

// generation is one opened source of a session. A failover creates a new
// generation; the old one is retired and closed once in-flight reads end.
type generation struct {
	startupMediaServed bool // guarded by sess.mu

	startupProbeProgress atomic.Pointer[core.SourceProgress]
	probeRangeReads      atomic.Pointer[probeRangeReads]
	filePlaybackFailure  atomic.Pointer[string]
	loopbackFailure      atomic.Pointer[string]
	fileFailureKey       string
	restartAudioStream   *int // selected on an unpublished down-failover generation
	usenetUsed           atomic.Bool
	usenetReadUntil      atomic.Int64
	usenetAdmission      sync.Mutex
	historyRecorded      atomic.Bool
	historyReason        string
	historyFailover      bool
	stalledFromRevision  string // original revision of the encoder grant carried through recovery
	stalledEncoderID     string
	warmReads            *core.WarmReadWindow
	prewarmReads         *core.WarmReadWindow
	backgroundReadBytes  atomic.Int64
	backgroundReadErrors atomic.Int64
	backgroundRequests   atomic.Int64
	indexedMu            sync.Mutex
	indexedHeader        []byte
	hevcCopyMu           sync.Mutex
	hevcCopy             *hevcCopyView
	zeroSeekCluster      int64
	observation          core.PlaybackSourceObservation
	reads                pendingSourceReads
	trialSourceBps       float64      // recorded by candidate admission before selection
	stallTimes           [3]time.Time // guarded by sess.mu
	standby              standbyState
	recovery             recoveryState
	damage               damageState
	sess                 *session
	n                    int
	token                string // loopback path component; unguessable
	src                  core.MediaSource
	share                core.MediaSource // refcount wrapper; nil when src is the backend
	sharedClose          func() error
	finishSource         func(error)
	res                  *core.Resolution
	info                 core.MediaInfo
	pluginAudioHeader    bool // prepared from verified audio headers for original-file delivery
	audioFallback        *core.AudioFallbackTracks
	tmap                 TimeMap

	// indexReady is closed once the container keyframe index has been
	// read (or given up on); the prewarm path waits for it, Play does not.
	// ctx is cancelled on retire so a background index fill stops with
	// the generation instead of holding its source open.
	indexReady    chan struct{}
	indexOnce     sync.Once
	resumeWriteMu sync.Mutex // serializes the initial resume write with the late index write
	fills         sync.WaitGroup
	ctx           context.Context
	cancel        context.CancelFunc

	deliveryVerdict playbackDeliveryVerdict
	downloadFailure sync.Once // marks the release unhealthy once per generation
	deferredHealth  sync.Once
	// articleMissing records that a read hit core.ErrArticleMissing.
	articleMissing         atomic.Bool
	deadRead               atomic.Pointer[sourceRead] // most recent hard stall
	deadReadAttempt        atomic.Pointer[sourceRead] // most recent attempted recovery
	backgroundFailover     atomic.Bool                // at most one recovery worker for this source
	badReadMarked          atomic.Bool                // record permanent read failure once per source
	originalRejected       bool                       // guarded by the failover semaphore
	admissionIndexExtended bool                       // guarded by mu; Android Matroska uses the shared longer window
	admissionIndexDeadline time.Time                  // guarded by mu; shared by repeated admissions
	readFailure            error                      // protected by mu; distinguishes transient failover from bad data
	subtitleCooldown       atomic.Pointer[error]      // last provider cooldown seen while staging a scoped burn track
	retryEpoch             uint64
	retryPending           bool

	mu               sync.Mutex
	needIndex        bool
	indexFillStarted bool // guarded by mu; repeated fill scheduling must leave indexReady to the index worker
	earlyIndexes     *earlyWarms
	needTrailer      bool
	needTrackProbe   bool
	trackProbeDone   chan struct{} // under mu, closed when refreshed tracks are available or the read failed
	arrStoredMedia   bool
	needOpeningWarm  bool
	warmTrackProbe   context.Context
	refs             int
	retired          bool
	closed           bool
	replacement      *core.Resolution // set before retiring a superseded generation
}

// acquire takes a read reference; false once the generation is retired.
func (g *generation) acquire() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.retired {
		return false
	}
	g.refs++
	return true
}

func (g *generation) release() {
	g.mu.Lock()
	g.refs--
	closeNow := g.retired && g.refs == 0 && !g.closed
	if closeNow {
		g.closed = true
	}
	g.mu.Unlock()
	if closeNow {
		g.closeSource()
	}
}

// retire stops new reads and closes the source when the last read ends.
func (g *generation) retire() {
	if g.cancel != nil {
		g.cancel()
	}
	g.mu.Lock()
	if g.retired {
		g.mu.Unlock()
		return
	}
	g.retired = true
	closeNow := g.refs == 0 && !g.closed
	if closeNow {
		g.closed = true
	}
	g.mu.Unlock()
	if closeNow {
		g.closeSource()
	}
}

func (g *generation) closeSource() {
	if g.src == nil && g.sharedClose == nil {
		return
	}
	var err error
	if g.sharedClose != nil {
		err = g.sharedClose()
	} else if g.src != nil {
		err = g.src.Close()
	}
	if err == nil && g.replacement != nil && g.res != nil && g.sess.trials != nil {
		trials := g.sess.trials
		go trials.Reject(g.res.NZB, g.replacement.NZB, g.src)
	}

	if g.finishSource != nil {
		g.finishSource(err)
	}
}

// markIndexReady records that no background index fill is outstanding.
func (g *generation) markIndexReady() {
	g.indexOnce.Do(func() {
		if g.indexReady != nil {
			close(g.indexReady)
		}
	})
}

// setIndex installs keyframe points read in the background, updating the
// generation's TimeMap and published MediaInfo atomically.
func (g *generation) setIndex(points []IndexPoint, source core.KeyframeIndexSource) {
	g.mu.Lock()
	g.tmap.Points = points
	g.info.Keyframes = keyframesOf(points)
	if len(points) > 0 {
		g.info.KeyframesSource = source
	} else {
		g.info.KeyframesSource = ""
	}
	g.mu.Unlock()
}

// videoAbsent distinguishes an audio-only probe from missing probe data.
func (g *generation) videoAbsent() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.info.Streams) > 0 && g.info.Video() == nil
}

// infoSnapshot copies the generation's info under its lock (the background
// index fill may still be updating Keyframes).
func (g *generation) infoSnapshot() core.MediaInfo {
	g.mu.Lock()
	defer g.mu.Unlock()
	return core.CloneMediaInfo(g.info)
}

// publishInfo takes a detached copy before exposing probe/augmentation facts.
// The producer owns info exclusively during this call; retained inputs may be
// mutated after it returns. Later generation updates and snapshots use g.mu.
func (g *generation) publishInfo(info core.MediaInfo, observation core.PlaybackSourceObservation, tmap TimeMap) {
	info = core.CloneMediaInfo(info)
	if observation.HDR != nil {
		hdr := *observation.HDR
		observation.HDR = &hdr
	}
	tmap.Points = slices.Clone(tmap.Points)
	g.mu.Lock()
	g.info = info
	g.observation = observation
	g.tmap = tmap
	g.mu.Unlock()
}

// timeMapSnapshot copies the generation's TimeMap under its lock.
func (g *generation) timeMapSnapshot() TimeMap {
	g.mu.Lock()
	defer g.mu.Unlock()
	tm := g.tmap
	tm.Points = append([]IndexPoint(nil), g.tmap.Points...)
	return tm
}

// resetTriedForNewPlayLocked starts a new play's recovery chain after a pause
// or stop. A preferred release the session tried, or fell back from, stays
// tried, so the running session never returns to it. Callers hold s.mu.
func (s *session) resetTriedForNewPlayLocked() {
	if s.preference != "" && slices.Contains(s.tried, s.preference) {
		s.preferenceFailed = true
	}
	s.tried, s.downTried, s.slowSourceTried = nil, nil, nil
	s.downMisses, s.stallDownAttempts = 0, 0
	s.clientLinkStalls = 0
	if s.cur != nil {
		s.cur.stallTimes = [3]time.Time{}
	}
	if s.preferenceFailed && s.preference != "" {
		s.tried = []string{s.preference}
	}
}

func (g *generation) releaseID() string {
	if g.res == nil {
		return ""
	}
	return g.res.Release.ID
}

// session is the internal, mutable form of a core.PlaySession.
type session struct {
	velaReplay           *velaReplay // immutable after source selection
	sourceMaxWidth       int         // requested dimensions used for source selection
	sourceMaxHeight      int
	observedAudioEffects core.AudioEffects       // guarded by mu
	audioShaping         *core.AudioShapingState // guarded by mu
	trials               *debrid.PlayTrials
	rawTicket            bool // accounting for a raw ticket response that owns its own reader
	adapterReported      bool
	adapterDeviceName    string
	adapterDuration      time.Duration
	rawTicketDuration    time.Duration
	profileAudioLanguage string
	threeDMode           string // selected release profile at admission
	mediaDeliveryReason  string
	redirect             redirectAttempt
	offer                core.VersionOffer // concrete release originally offered for this session's logical slot
	// pickedSlot (a string) is the explicit version slot the viewer picked
	// when this session opened that slot's listed release exactly
	// (core.WithPickedVersionSlot); "" otherwise.
	pickedSlot      atomic.Value
	versionFallback releasepolicy.VersionFallback
	offlineOriginal func(core.MediaInfo) bool
	// alias is the identity a promoted preparation also answers for in
	// byIdent (guarded by Manager.mu); ident itself never changes.
	alias                 identity
	hasAlias              bool
	sources               *sourceLifetime
	reserve               reserveState
	reserveRevision       uint64        // guarded by mu; orders reports and delivery changes
	viewerPosition        time.Duration // guarded by mu, from authenticated Plex timeline
	viewerAt              time.Time
	viewerState           string
	viewing               viewingClock          // guarded by mu
	outputViewing         outputViewingClock    // guarded by mu
	choiceStartSet        bool                  // guarded by mu; tracks real-play duration on an explicit version
	choiceLastPos         time.Duration         // guarded by mu
	choicePlayed          time.Duration         // guarded by mu
	choiceRecorded        bool                  // guarded by mu
	clientCap             core.ClientQualityCap // guarded by mu; latest quality ceiling the client declared
	exp                   experienceState       // guarded by mu
	playbackInfoRead      bool                  // guarded by mu
	clientLinkStallAt     time.Time
	clientLinkSeekAt      time.Time
	clientLinkStalls      int
	clientLinkQuality     string
	stallObserved         int // guarded by mu; timeline stalls evaluated against delivery
	timelineEnabled       bool
	decisionPending       atomic.Bool
	decisionMu            sync.Mutex
	decisionTimeline      []TimelineEvent
	decisionHistory       []func()
	decisionLogs          core.PlexDecisionLogs
	firstMediaRequestSeen bool
	timelineStalls        int
	timelineDecided       bool
	timelineDecision      core.DecisionKind
	timelineReason        string
	timelineBitrate       int
	timelineHeight        int
	encoderRecoveryReason string
	inputFailureReason    string
	deliveredOutput       *core.PlayDelivery // immutable after publication
	deliveredOutputAt     time.Time
	encoderRunway         *time.Duration
	warm                  warmState // the encoder input range being prefetched
	playbackGroup         string
	id                    string
	ident                 identity
	user                  core.User
	caps                  core.ClientCaps
	noVideoTranscode      atomic.Int32 // 0=from caps, 1=off, 2=on
	title                 *core.Title
	titleName             string
	qualityOrder          []core.QualityItem
	profileKey            string // profileKey of the resolving profile
	originalLanguage      string // catalogue language when this session was selected
	startedAt             time.Time
	startupDeadline       time.Time // guarded by mu, survives generation and encoder changes
	startupReady          bool
	startupRecovering     bool
	startupFailed         bool

	decisionTracks           plexDecisionTracks // guarded by mu
	decisionSelectionVersion int64              // allocated before the decision opens a source

	startupDeliveryInterrupted bool   // guarded by mu
	startupDeliveryEpoch       uint64 // guarded by mu

	// kindOpen opens a non-catalogue plugin item's bytes (spec §15.1). When
	// set, the session bypasses resolution/failover and opens this source
	// directly, then runs the normal probe/decision pipeline.
	kindOpen          func(ctx context.Context) (core.MediaSource, error)
	kindOpenCandidate func(ctx context.Context, exclude []string) (core.MediaSource, core.Release, error)
	kindSourceID      string

	// virtual is the byte/time layout of the first generation, fixed for
	// the lifetime of the original direct-play URL.
	virtual     TimeMap
	etag        string
	modTime     time.Time
	contentType string
	container   string
	name        string

	// stopCtx cancels background recovery when playback ends. Unlike a
	// generation context, it survives retiring an input during a healthy swap.
	addonPlay      *core.OnDemandPlay // guarded by mu when the session is reused
	stopCtx        context.Context
	stopCancel     context.CancelFunc
	failSem        chan struct{} // serialises failovers
	failingOver    atomic.Bool   // true while failoverWith holds failSem
	bytes          atomic.Int64
	mediaBytes     atomic.Int64 // client-facing media bytes delivered (excludes ffmpeg loopback / background probes)
	directRangeEnd atomic.Int64 // highest delivered byte offset on direct-play media ranges (-1 = none yet)
	activeReads    atomic.Int32
	startupRanges  atomic.Uint32
	rate           rateMeter

	// claimed (guarded by Manager.mu): a caller took the session over
	// after its flight completed (see abandonFlightLocked).
	claimed        bool
	warmForeground bool // Manager.mu

	mu                 sync.Mutex
	preparedOnly       bool
	discPrewarm        bool
	switchFrom         string // staged source, awaiting the active session handover
	preparedForPreroll bool
	lastPreroll        time.Time
	checkedLocalFiles  bool
	backgroundHold     *backgroundSourceHold
	analysisSource     bool
	stoppedBySurface   bool
	sourcePins         int

	originalRecoveryTried bool
	originalRevision      string

	cur                  *generation
	virtualGen           *generation // generation whose layout virtual mirrors
	gens                 int
	tried                []string
	preference           string // owner's preferred release when the session opened
	preferenceFailed     bool   // the session tried the preference and fell back; survives unpause
	alternates           []core.Release
	altVersionSelector   string // slot selector carried by alternates when a slot pick fails over
	altScreenEncodeLimit bool
	altQualityFallback   string // fallback note carried by alternates when a stepped-down pick fails over
	failovers            int
	downFailovers        int
	// downMisses counts speed-driven down-failovers that found no
	// lower-bitrate release. They count toward MaxDownFailovers so a
	// source that stays too slow cannot retry forever.
	downMisses        int
	downTried         []string       // misses under a measured throughput budget
	slowSourceTried   []core.Release // shared by the delivery standby and live down-failover
	stallDownAttempts int            // bounded separately so telemetry can recover from speed-only misses
	// stallContinues counts times a stall-triggered failover continued
	// this release because every alternate failed fast — the shape of a
	// stalled CDN edge rather than an unhealthy release (bounded by
	// maxStallContinues). The grace is never replenished: one continue
	// total per playback session, even after a fully recovered read or a
	// later generation swap, so a long session's second independent edge
	// glitch escalates as before. A per-outage reset would need sustained
	// healthy progress plus a cumulative starvation cap (issue #169), not
	// merely a new request. Guarded by mu; see takeStallContinue.
	stallContinues           int
	requiresRemux            bool
	directRestartAt          time.Duration
	directRead               directRead
	directAudio              *int // the track an app was given for the original file
	directRestartBitrate     int
	replacementRestartHeight int
	directRestartReason      string
	directBitrateRestart     atomic.Bool
	prefer                   string             // release ID the viewer picked (PrepareVariant); read-only after creation
	exact                    bool               // exact selection must never switch releases
	binding                  core.SourceBinding // why an exact session holds its release: which failures may still replace it
	lastActive               time.Time
	lastRead                 time.Time
	lastMediaAt              time.Time // last client-facing media bytes / segment / direct redirect served (zero until media delivered)
	directFillUntil          time.Time // active initial/post-seek buffer-fill window for direct-play upload-budget metering
	openedAt                 time.Time // last Prepare/MarkSurfaceOpened time for StartupGrace
	pausedAt                 time.Time // set when viewerState enters "paused"
	lastActionAt             time.Time // last real viewer control action or advancing playback position
	awayReleased             bool      // true once away resource release ran for the current pause
	stopAt                   time.Time // set by a "stopped" timeline; expiry after a grace
	decision                 core.DecisionKind
	decisionReason           string
	deliveryDecision         *core.Decision
	transcodeNodeID          string

	// Encoded responses are metered at the client-facing writer.
	encodedOutput bool

	// Whether the current decision copies each stream; a remux with
	// decisionAudioCopy false is transcoding only the audio.
	decisionVideoCopy bool
	decisionAudioCopy bool
	explicit          bool // decision set by SetDecision
	closed            bool
	registered        bool

	// Marker enter/exit tracking for playback.marker.* events (guarded by mu).
	lastProgressAt    time.Time
	markersLoaded     bool
	markersCache      []MarkerSpan
	markersDuration   time.Duration
	markersFirstCheck time.Time
	activeMarkerKind  string
	activeMarkerStart int64
	activeMarkerEnd   int64

	// Speed-coupled down-failover state (guarded by speedMu).
	speedMu     sync.Mutex
	speedSeekAt time.Time
	speedEpoch  uint64
	slowSpeedChecks
	deliverySlowChecks slowSpeedChecks
	speed              speedTracker
	clientWrites       speedTracker
	delivery           deliveryTracker
	genSince           time.Time     // when the current generation started serving
	graceUntil         time.Time     // slow-source checks are ignored before this
	gracePeakBuffer    time.Duration // highest known buffer observed in current grace window
	encoderSampleAt    time.Time
	encoderRunAt       time.Time
	encoderSeekAt      time.Time
	encoderSlowChecks  int
	encoderRetryAt     time.Time
	encoderMisses      int
	lastSrcPos         int64 // latest source read position on the current generation
	expectPos          int64 // next sequential read offset (-1 = unknown)
}

func newSession(id string, ident identity, user *core.User, caps core.ClientCaps, title *core.Title, profileKey string, now time.Time) *session {
	stopCtx, stopCancel := context.WithCancel(context.Background())
	s := &session{
		id:               id,
		sources:          newSourceLifetime(user.ID, string(caps.Protocol), caps.ClientID),
		stopCtx:          stopCtx,
		addonPlay:        &core.OnDemandPlay{},
		stopCancel:       stopCancel,
		ident:            ident,
		user:             *user,
		caps:             caps,
		title:            title,
		titleName:        displayTitle(title),
		profileKey:       profileKey,
		originalLanguage: titleLanguage(title),
		startedAt:        now,
		openedAt:         now,
		lastActive:       now,
		lastActionAt:     now,
		failSem:          make(chan struct{}, 1),
		rate:             rateMeter{},
		genSince:         now,
		graceUntil:       now,
		expectPos:        -1,
	}
	s.directRangeEnd.Store(-1)
	s.setNoVideoTranscode(caps.NoVideoTranscode)
	return s
}

func (s *session) noVideoTranscodeActive() bool {
	if s == nil {
		return false
	}
	switch s.noVideoTranscode.Load() {
	case 1:
		return false
	case 2:
		return true
	default:
		return s.caps.NoVideoTranscode
	}
}

// notePickedSlot records the slot a viewer's pick of release prefer came
// from (see pickedSlot). A later pick of the same release can add it.
func (s *session) notePickedSlot(ctx context.Context, prefer string) {
	if slot := core.PickedVersionSlot(ctx, prefer); slot != "" {
		s.pickedSlot.Store(slot)
	}
}

// pickedVersionSlot is the slot noted by notePickedSlot, or "".
func (s *session) pickedVersionSlot() string {
	slot, _ := s.pickedSlot.Load().(string)
	return slot
}

// recordedSelector is the version selector a viewer's pick records for
// res: the slot it was picked from when res is the release it opened, else
// the pick itself.
func (s *session) recordedSelector(res *core.Resolution) string {
	if slot := s.pickedVersionSlot(); slot != "" && res != nil && res.Release.ID == s.prefer {
		return slot
	}
	return s.prefer
}

func (s *session) setNoVideoTranscode(off bool) {
	if off {
		s.noVideoTranscode.Store(2)
	} else {
		s.noVideoTranscode.Store(1)
	}
}

func (s *session) isKind() bool {
	return s != nil && (s.kindOpen != nil || s.kindOpenCandidate != nil)
}

// adopt makes g the session's first generation and fixes the virtual file.
func (s *session) adopt(g *generation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cur = g
	s.virtualGen = g
	s.gens = g.n + 1
	s.alternates = g.res.Alternates
	s.virtual = g.timeMapSnapshot()
	info := g.infoSnapshot()
	s.container = info.Container
	s.name = g.src.Name()
	s.contentType = contentTypeForInfo(info, s.name, sourceMIME(g.src))
	// Bind ranges to this opening without exposing its loopback token.
	sum := sha1.Sum([]byte(g.token))
	s.etag = `"` + hex.EncodeToString(sum[:10]) + `"`
	s.modTime = g.res.Release.PubDate
	if s.modTime.IsZero() {
		s.modTime = s.startedAt
	}
	s.modTime = s.modTime.UTC().Truncate(time.Second)
	if s.viewerState == "paused" {
		s.setSourcePausedLocked(true)
	}
}

func (s *session) current() *generation {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cur
}

func (s *session) nextGen() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.gens
	s.gens++
	return n
}

func (s *session) isRegistered() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.registered
}

func (s *session) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// invalidateDirectRetryLocked disarms a stalled range's watchdog when the
// viewer leaves playback. A pause is not evidence of a broken source.
// The caller holds s.mu (session locks precede generation locks).
func (s *session) invalidateDirectRetryLocked() {
	if s.cur != nil {
		s.cur.mu.Lock()
		s.cur.retryEpoch++
		s.cur.retryPending = false
		s.cur.mu.Unlock()
	}
}

func (s *session) setSourcePausedLocked(paused bool) {
	if s.cur == nil || s.cur.src == nil {
		return
	}
	type pausableSource interface{ SetPlaybackPaused(bool) }
	if p, ok := s.cur.src.(pausableSource); ok {
		p.SetPlaybackPaused(paused)
		return
	}
	if p, ok := sharedInner(s.cur.src).(pausableSource); ok {
		p.SetPlaybackPaused(paused)
	}
}

func (s *session) releaseSourcePausedBuffersLocked() {
	if s.cur == nil || s.cur.src == nil {
		return
	}
	type bufferReleaser interface{ ReleasePausedBuffers() }
	if r, ok := s.cur.src.(bufferReleaser); ok {
		r.ReleasePausedBuffers()
		return
	}
	if r, ok := sharedInner(s.cur.src).(bufferReleaser); ok {
		r.ReleasePausedBuffers()
	}
}

func (s *session) setViewerStateLocked(state string, now time.Time) {
	s.reserveRevision++
	if state == "paused" || state == "stopped" {
		s.cancelReadAheadPreparationLocked()
	}
	if state != s.viewerState && (state == "paused" || state == "stopped" || s.viewerState == "paused" || s.viewerState == "stopped") {
		s.speedMu.Lock()
		s.gracePeakBuffer = 0
		s.resetSpeedEvidenceLocked()
		s.speedMu.Unlock()
	}
	if state == "paused" {
		if s.viewerState != "paused" || s.pausedAt.IsZero() {
			s.pausedAt = now
			if s.lastActionAt.Before(now) {
				s.lastActionAt = now
			}
		}
		s.setSourcePausedLocked(true)
	} else {
		s.pausedAt = time.Time{}
		s.awayReleased = false
		s.setSourcePausedLocked(false)
	}
	s.viewerState = state
}

func (s *session) touch(now time.Time) {
	s.mu.Lock()
	s.lastActive = now
	s.openedAt = now
	s.stopAt = time.Time{}
	s.stoppedBySurface = false
	if s.viewerState == "stopped" {
		s.setViewerStateLocked("", now)
	}
	s.mu.Unlock()
}

func (s *session) mediaDeliveredLocked() bool {
	return core.MediaDelivered(s.mediaBytes.Load(), s.redirect.confirmed)
}

func (s *session) startupMediaServedLocked() bool {
	return s.cur != nil && s.cur.startupMediaServed
}

func (s *session) startupMediaDeliveredLocked() bool {
	return s.startupMediaServedLocked() || s.redirect.confirmed
}

func (s *session) noteStartupMedia(g *generation, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if g != nil && s.cur == g && !s.closed {
		g.startupMediaServed = true
		if !s.caps.NoPlaybackTelemetry && s.caps.Protocol == "jellyfin" &&
			s.exp.pictureAt.IsZero() && !s.exp.clientStart.IsZero() {
			s.exp.pictureAt, s.exp.failure = now, ""
		}
	}
}

// touchMedia records client-facing media delivery. Unlike touch it must not
// clear a client stop: a player that already reported "stopped" can keep
// draining segments or an open range, and those reads are not the viewer
// coming back (#410). Only a new play (touch) or a playing/paused timeline
// (touchTimeline) cancels a stop.
func (s *session) touchMedia(now time.Time) {
	s.mu.Lock()
	s.lastActive = now
	s.lastRead = now
	s.lastMediaAt = now
	if !s.closed && !s.caps.NoPlaybackTelemetry && s.caps.Protocol == "jellyfin" &&
		s.exp.pictureAt.IsZero() && !s.exp.clientStart.IsZero() && s.startupMediaDeliveredLocked() {
		s.exp.pictureAt, s.exp.failure = now, ""
	}
	s.mu.Unlock()
}

func (s *session) recordMediaBytes(n int, now time.Time) {
	if n <= 0 {
		return
	}
	s.mediaBytes.Add(int64(n))
	s.rate.add(int64(n), now)
	s.touchMedia(now)
}

func (s *session) touchTimeline(now time.Time) {
	s.mu.Lock()
	s.lastActive = now
	s.lastProgressAt = now
	s.stopAt = time.Time{}
	if s.viewerState == "stopped" {
		s.setViewerStateLocked("", now)
	}
	s.mu.Unlock()
}

func (s *session) markDirectPlay() bool {
	s.mu.Lock()
	first := false
	if !s.explicit {
		hasVideo := s.cur == nil || !s.cur.videoAbsent()
		s.decision = core.DecisionDirectPlay
		s.decisionVideoCopy, s.decisionAudioCopy = hasVideo, true
		if !s.timelineDecided {
			s.timelineDecided = true
			s.timelineDecision = core.DecisionDirectPlay
			first = true
		}
	}
	s.mu.Unlock()
	return first
}

func (s *session) snapshot(now time.Time) *core.PlaySession {
	s.mu.Lock()
	defer s.mu.Unlock()
	caps := s.caps
	if s.adapterReported {
		caps.NoPlaybackTelemetry = false
		caps.DeviceName = cmp.Or(s.adapterDeviceName, caps.DeviceName)
	}
	caps.NoVideoTranscode = s.noVideoTranscodeActive()
	ps := &core.PlaySession{
		ObservedAudioEffects:       s.observedAudioEffects,
		StartupMediaServed:         s.startupMediaServedLocked(),
		StartupDeliveryInterrupted: s.startupDeliveryInterrupted,

		PreparedOnly:      s.preparedOnly,
		IndependentRead:   s.ident.staticRead || s.ident.discNavigation,
		OriginalRevision:  s.originalRevision,
		ID:                s.id,
		UserID:            s.ident.userID,
		ClientID:          s.ident.clientID,
		PlaybackGroup:     s.playbackGroup,
		Key:               s.ident.key,
		StartedAt:         s.startedAt,
		TitleName:         s.titleName,
		Username:          s.user.Username,
		Client:            caps,
		Decision:          s.decision,
		DeliveryDecision:  s.deliveryDecision,
		DecisionReason:    s.decisionReason,
		DecisionVideoCopy: s.decisionVideoCopy,
		DecisionAudioCopy: s.decisionAudioCopy,
		InputFailure:      s.inputFailureReason,
		DeliveredOutput:   s.deliveredOutput,
		AudioShaping:      s.audioShaping,
		AudioEffects:      s.deliveryDecision.AppliedAudioEffects() | s.audioShaping.Effects(),
		TranscodeNodeID:   s.transcodeNodeID,
		BytesServed:       s.mediaBytes.Load(),
		SpeedBps:          s.rate.rate(now),
		LastActive:        s.lastActive,
		ViewerState:       s.viewerState,
		PausedAt:          s.pausedAt,
		LastActionAt:      s.lastActionAt,
		Failovers:         s.failovers,
		DownFailovers:     s.downFailovers,
		RequiresRemux:     s.requiresRemux,
		DirectRestartAt:   s.directRestartAt,

		SourceRedirected:        s.redirect.delivered(),
		SourceRedirectPending:   s.redirect.pending(),
		SourceRedirectAbandoned: s.redirect.host != "" && !s.redirect.confirmed && s.redirect.relay,
	}
	ps.RestartBitrateKbps = s.directRestartBitrate
	ps.ReplacementRestartHeight = s.replacementRestartHeight
	if s.requiresRemux && s.cur != nil {
		ps.RestartAudioStream = s.cur.restartAudioStream
	}
	if !s.viewerAt.IsZero() {
		offset := s.viewerPosition.Milliseconds()
		ps.ViewOffset = &offset
	}
	if s.cur == nil && s.rawTicketDuration > 0 {
		ps.Info.Duration = s.rawTicketDuration
	}
	if s.exact && !s.ident.automaticVersion && !isAutoVersionSelector(s.prefer) {
		ps.VersionPick = cmp.Or(s.pickedVersionSlot(), s.prefer)
	}
	ps.Watched, ps.PlayedTo = s.viewing.watched, s.viewing.reached
	ps.OutputWatched = s.outputViewing.watched
	ps.OutputConfirmedAt = s.outputViewing.confirmedAt
	ps.PlaybackInfoRead = s.playbackInfoRead
	if !caps.NoPlaybackTelemetry {
		ps.Experience = s.exp.snapshot(now)
	}
	if s.user.Username == "" {
		ps.Username = s.user.Title
	}
	if g := s.cur; g != nil {
		res := *g.res
		ps.Resolution = &res
		ps.QualityFallback = cmp.Or(s.clientLinkQuality, res.QualityFallback)
		ps.Source = g.src
		ps.SourceGeneration = g.n
		ps.Info = g.infoSnapshot()
		ps.AudioFallback = g.audioFallback
		ps.SegmentStart = segmentStart(s.title, res.Release, g.src, ps.Info.Duration)
		ps.Origin = sourceOrigin(g.src, res.Release)
		ps.SourceIndexer = res.Release.Indexer
		if r, ok := sharedInner(g.src).(core.SessionSourceReporter); ok {
			fetched, cached := r.SessionSourceBytes(s.id)
			ps.SourceServedBytes, ps.SourceCachedBytes = fetched+cached, cached
		}
	}
	if s.adapterDuration > 0 && (ps.Info.Duration <= 0 || ps.Info.Estimated) {
		ps.Info.Duration, ps.Info.Estimated = s.adapterDuration, false
	}
	return ps
}

// sourceOrigin names the service a generation streams from.
func sourceOrigin(src core.MediaSource, release core.Release) string {
	if o, ok := sharedInner(src).(core.OriginSource); ok {
		if name := strings.TrimSpace(o.Origin()); name != "" {
			return name
		}
	}
	return release.DeliveryOrigin()
}

func displayTitle(t *core.Title) string {
	if t == nil {
		return ""
	}
	switch {
	case t.MediaRole == core.MediaRoleTrack || t.MBItemType == "Audio" && t.MediaClass == core.MediaClassMusic:
		artist := playbackCredit(t, "artist")
		if artist == "" {
			for _, parent := range t.MediaParents {
				if parent.Role == core.MediaRoleArtist && parent.Title != "" {
					artist = parent.Title
					break
				}
			}
		}
		if artist == "" && !t.SelfChild {
			artist = t.ShowTitle
		}
		if artist != "" && artist != t.Title {
			return artist + " – " + t.Title
		}
		return t.Title
	case t.MediaClass == core.MediaClassBook || t.MediaClass == core.MediaClassAudiobook || t.MBItemType == "Book" || t.MBItemType == "AudioBook":
		if t.MediaRole == core.MediaRolePart && t.ParentTitle != "" && t.ParentTitle != t.Title {
			return t.ParentTitle + " – " + t.Title
		}
		if author := playbackCredit(t, "author"); author != "" {
			return author + " – " + t.Title
		}
		return t.Title
	}
	if t.HasEpisodeNumbering() {
		show := t.ShowTitle
		if show == "" {
			show = "?"
		}
		return fmt.Sprintf("%s - S%02dE%02d - %s", show, t.Season, t.Episode, t.Title)
	}
	if t.Year > 0 {
		return fmt.Sprintf("%s (%d)", t.Title, t.Year)
	}
	return t.Title
}

func playbackCredit(t *core.Title, role string) string {
	var names []string
	for _, credit := range t.MediaCredits {
		if credit.Role == role && credit.Name != "" {
			names = append(names, credit.Name)
		}
	}
	return strings.Join(names, ", ")
}

// lock acquires a channel semaphore, honouring ctx.
func lock(ctx context.Context, sem chan struct{}) error {
	select {
	case sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func unlock(sem chan struct{}) { <-sem }

func randomID(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("playback: crypto/rand failed: " + err.Error())
	}
	return hex.EncodeToString(b)
}

// rateMeter tracks bytes per second over a short sliding window.
type rateMeter struct {
	mu      sync.Mutex
	buckets [rateWindow + 1]int64
	secs    [rateWindow + 1]int64
}

const rateWindow = 5 // seconds

func (r *rateMeter) add(n int64, now time.Time) {
	sec := now.Unix()
	i := int(sec % int64(len(r.buckets)))
	r.mu.Lock()
	if r.secs[i] != sec {
		r.secs[i], r.buckets[i] = sec, 0
	}
	r.buckets[i] += n
	r.mu.Unlock()
}

// rate is the average over the last rateWindow complete seconds, in bytes
// per second.
func (r *rateMeter) rate(now time.Time) int64 {
	sec := now.Unix()
	r.mu.Lock()
	defer r.mu.Unlock()
	var sum int64
	for i := range r.buckets {
		if d := sec - r.secs[i]; d >= 1 && d <= rateWindow {
			sum += r.buckets[i]
		}
	}
	return sum / rateWindow
}

// noteReadFailure reports whether this is the first permanent read failure.
func (g *generation) noteReadFailure(err error) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	wasPermanent := permanentSourceFailure(g.readFailure)
	// Keep the strongest evidence for recovery and slot cooldown decisions.
	if g.readFailure == nil || errors.Is(err, core.ErrOriginalLost) ||
		(!wasPermanent &&
			(permanentSourceFailure(err) || errors.Is(err, debrid.ErrProviderMediaRefused) ||
				(truncatedSourceFailure(err) && !truncatedSourceFailure(g.readFailure)) ||
				(errors.Is(err, debrid.ErrRateLimited) && !truncatedSourceFailure(g.readFailure)))) {
		g.readFailure = err
	}
	return !wasPermanent && permanentSourceFailure(err)
}

func (s *session) setAlternateMeta(res *core.Resolution) {
	s.mu.Lock()
	s.altVersionSelector = res.VersionSelector
	s.altQualityFallback = res.QualityFallback
	s.altScreenEncodeLimit = res.AllowScreenEncodeLimit
	s.mu.Unlock()
}

func (s *session) alternateMeta() (string, string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.altVersionSelector, s.altQualityFallback, s.altScreenEncodeLimit
}
func (g *generation) sourceFailure() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.readFailure
}

// canRestartDirectPlay reports whether a direct-play byte-range client can
// follow a mid-stream 409 ("source changed; restart playback") into a new
// remux/HLS decision. Plex's MDE re-runs universal/decision on 409 and starts
// a zero-encode remux; Jellyfin/Emby and other broker range surfaces hand the
// player a fixed file URL with no restart protocol.
func (s *session) canRestartDirectPlay() bool {
	return (s.caps.Protocol == "" || s.caps.Protocol == "plex") &&
		(s.ident.surface == "" || s.ident.surface == "plex")
}

func (s *session) noteDownTried(tried []string) {
	if s == nil || len(tried) == 0 {
		return
	}
	s.mu.Lock()
	if !s.closed {
		for _, id := range tried {
			if id != "" && !slices.Contains(s.downTried, id) {
				s.downTried = append(s.downTried, id)
			}
		}
	}
	s.mu.Unlock()
}
