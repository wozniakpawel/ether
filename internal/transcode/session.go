package transcode

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// Session is one HLS or DASH remux or transcode. It implements
// core.HLSSession, and core.DASHSession for DASH sessions.
//
// Segment n always covers media time base+n*segDur (base is the request's
// StartOffset for HLS and 0 for DASH, whose MPD always spans the whole
// title). ffmpeg runs are started at a segment boundary with -ss and
// -copyts, so restarting at any segment (a seek far ahead or behind, a
// failover to another release) keeps numbering and timestamps continuous.
// Measured archives instead append muxed segments as they become available.
//
// An HLS session has one track of muxed segments. A DASH session has one
// track per representation (video, audio); ffmpeg's dash muxer writes short
// chunks that the session regroups into numbered segments by timestamp.
type Session struct {
	velaOpening          *core.VelaOpeningPolicy
	velaLastRead         velaRead
	velaAliases          map[[2]int]bool
	velaLanding          publishedLanding
	clientPullEpoch      uint64
	clientPull           [4]pullSegment // guarded by mu
	hw                   *hardwareState
	hardwareSession      string // shared with speculative children of this playback
	countedAsTranscode   bool   // registration snapshot, guarded by Manager.mu
	replayKey            [32]byte
	replayProbe          replayOpeningProbe
	replaySegments       [][]byte
	vaapiToneLogged      sync.Once
	archiveInput         bool
	openArchiveRange     core.ArchiveRangeOpener
	archiveTrim          time.Duration
	measuredArchive      bool
	archiveEnds          []time.Duration // cumulative muxed segment lengths
	archiveEOF           bool
	measuredMKV          bool
	measuredMKVStartAt   time.Duration
	measuredMKVOpening   time.Duration
	measuredMKVCuts      []matroskaCut
	measuredMKVEOF       bool
	measuredMKVFull      bool
	measuredMKVPublished bool  // an EVENT playlist has already been rendered
	measuredMKVTarget    int64 // target in the published video and subtitle playlists

	openingSource        string
	openingBufferedUntil time.Duration

	// Explicit quality sessions retire the old run before starting a rung.
	serialRungs             bool
	adaptiveHLS             bool
	adaptiveOpeningWarm     bool
	adaptiveOpeningWarmSeq  int
	velaRungSwitch          bool
	adjacentWarm            *adjacentRungWarm
	lastAdjacentWarm        time.Time
	lastWarmReplacement     time.Time
	warmReplacementDraining bool
	lastWarmRunID           int
	playbackPosition        time.Duration
	playbackReportedAt      time.Time
	playbackBuffering       bool
	failedRungRoutes        map[int]map[hardwareRoute]bool
	vaapiRungRetry          map[int]map[hardwareRoute]time.Time
	failedRungs             map[int]bool
	ladderSpeeds            map[int]ladderSpeedSample
	coldSourceOpening       bool
	adaptiveUnavailable     string
	sdrFallback             string // quality rung an HDR master lists as its SDR alternative
	adaptiveCopyAligned     bool
	adaptiveExcludeCopy     bool
	adaptiveCopyDecodeLead  time.Duration
	adaptiveMaxKbps         int
	adaptiveLastRequest     time.Time
	adaptiveMediaFetched    map[int]time.Time
	adaptiveInitRequests    int
	copyOrigin              bool // continuous copy uses a measured presentation origin
	copyOriginLead          time.Duration
	diagnosticsEnabled      bool
	preparation             []core.HLSPreparationEvent
	diagnosticRecords       []core.HLSDiagnosticRecord
	outputCodecs            map[int]string
	outputInit              map[int]string
	outputAudioChannels     map[int]int
	resumeWarm              *Session
	resumeWarmAt            int
	resumeWarmUsed          bool
	resumePlayhead          bool // the player's latest media GET went to resumeWarm
	speculative             bool
	resumeChild             bool // client media demand belongs to the parent session
	shortMedia              bool
	activitySourceID        string
	shortMediaActivity      *core.PlaySession
	mediaOwnerAlive         func() bool
	androidMatroskaHLS      bool // immutable client HLS contract, retained across source swaps
	healTimestamps          bool // positively sampled MPEG-TS clock discontinuity
	qsvRetries              map[hardwareRoute]qsvRetry
	normalizeNegativeDTS    bool
	keepSourceRecord        bool // the in-band parameter set filter failed to start; copy without it
	stripDVUnits            bool // dovi_rpu refused the video packets; strip with filter_units
	encoder                 *encoderLifetime
	mediaGeneration         string // immutable HLS resource namespace for this session instance
	id                      string
	m                       *Manager
	dir                     string
	watchers                sync.WaitGroup // running watch goroutines; Close waits for them
	removals                pendingRemovals
	segDur                  time.Duration
	startupSegments         int
	startupSegment          int // first media segment at the admitted play position
	primedOpeningRendition  string
	startupWaitLogged       bool
	startupBuffered         map[int]bool // guarded by mu; leading segments became ready together per rendition
	base                    time.Duration
	total                   int // segments in the playlist; 0 = unknown duration
	container               string
	proto                   string // core.ProtocolHLS or core.ProtocolDASH
	requireIndependentProof bool
	// False until the packager can prove all segments across all rungs,
	// including copies, switches, and failovers, are independently decodable.
	segmentsIndependent bool
	log                 *slog.Logger
	created             time.Time
	lastAccess          atomic.Int64 // unix nanos
	lastMediaAccess     atomic.Int64 // unix nanos of last non-HEAD media request (0 before first request)
	mediaReads          atomic.Int32 // in-flight segment and init requests
	lastMediaReadStart  atomic.Int64 // includes HEAD, which does not count as playing evidence
	pauseReleased       bool         // under mu, until client media demand starts a replacement
	pauseInputDrained   <-chan struct{}
	pausedKeepalive     atomic.Int64
	pausedAt            atomic.Int64 // unix nanos when authenticated player paused (0 when not paused)
	stoppedAt           atomic.Int64 // authenticated player stop; fetches after it do not revive
	mu                  sync.Mutex
	closed              bool
	// Coordinated state transitions use mu; blocking process reaping releases it.
	sessionInput
	sessionEncoding
	sessionDelivery
	sessionAdaptation

	// Startup timing for the one "first segment sent" line. Guarded by mu.
	playbackStartedAt   time.Time // playback session start, when the caller knows it
	firstFFmpegAt       time.Time // the session's first ffmpeg start
	firstSentLogged     bool
	firstManifestLogged bool
	firstInitRequested  bool
	firstMediaRequested bool
	openingNote         openingNote
}

// IndependentSegments implements core.HLSIndependentSegments. It reports
// a proven all-renditions guarantee, not the legacy playlist convention.
func (s *Session) IndependentSegments() bool { return s.segmentsIndependent }

// sessionInput owns one aspect of the session. Fields are guarded by Session.mu.
type sessionInput struct {
	releaseID              string
	silenceAudio           bool // one replacement run only; later live reconnects retry source audio
	textSubtitleStreams    []int
	textSubtitleSource     string
	seekableTextSubtitles  bool
	softSubtitleStream     *int
	softSubtitleInputIndex int
	rtxConfig              config.RTXVideo
	rtxTimeline            bool
	rtxDiscontinuities     map[int]bool
	loopInput              bool
	liveKeyframeOpening    bool
	liveKeyframeInput      bool
	liveInput              bool
	noVideoTranscode       bool
	liveFromBacklog        bool
	liveEndOnEOF           bool
	ownedRelay             bool
	relayCopyChunks        bool
	relayCutEncode         bool
	relayOpeningError      error
	relayArgumentFailure   bool
	inputLease             core.EncoderInputLease
	inputHeaders           map[string]string
	input                  string

	stalledInput          stalledEncoderInput
	inputRecoveryPending  bool // keep HLS headers attached until replacement output or recovery ends
	inputRecoveryHandlers int  // callbacks walking candidates, possibly across successive failed inputs

	info                 core.MediaInfo
	decision             core.Decision
	softwareDecode       bool // decoder failed; retain hardware encoder
	forceCPU             bool
	gpuFailover          hardwareFailover
	managedContinuation  bool
	continuation         *hardwareReservation
	capacityDecisions    map[int]core.Decision
	toneMapRunHeight     int
	sourceLimitKbps      int // capped encode on the existing input after a source downshift
	sourceLimitPicture   *videoContract
	copyFallback         bool // copied video failed its packet conversion; encode this session
	copyDiscontinuities  map[int]bool
	replacementRestart   atomic.Bool
	replacementInput     bool
	inputDiscontinuities map[int]bool
	noPause              bool // platform cannot suspend ffmpeg
	startupFailed        bool
	inputFailed          bool            // exhausted this input; HTTP retries cannot restart it
	failedInputs         map[string]bool // inputs that exhausted encoder failure; never swap back
	lastFailStderr       string
	totalFailures        int          // lifetime failed ffmpeg runs in this session (hard cap; survives swaps)
	segFailures          map[int]int  // failed ffmpeg runs per segment across this session
	skippedSegs          map[int]bool // damaged segments aliased and skipped
	damagedSkips         int          // total damaged segments skipped in this session
	damagedStreak        int          // consecutive damaged segments skipped without new output
	lastFailureAt        time.Time
	retryRecovering      bool   // sleeping in failure backoff; blocks concurrent restarts
	retryGen             uint64 // invalidates stale backoff goroutines on swap
	skipProbing          bool   // SkipDamagedSegment is probing the segment past a damaged range
	sessionExhausted     bool   // hard cap or client-gone ended failure recovery
	stallRestarts        []time.Time
	liveRestarts         restartBudget
	liveFailures         int
	liveRecovering       bool
	liveDiscontinuities  map[int]bool
	liveTarget           time.Duration                 // fixed before the first live or measured archive playlist
	liveRejected         map[string]bool               // sources that exceeded this session target
	liveDurations        map[int]map[int]time.Duration // live: each published segment's real length (session_playlist.go)

	qualityPinned              bool
	fixedVelaTrack             atomic.Int32 // track plus one, zero means unpinned
	fixedVelaMediaStartAt      time.Time    // last encoder start requested by an init or segment GET
	autoEncodeQuality          bool
	allowUnmeasuredH264Opening bool
	tryUnmeasuredSoftware      bool
	preferredOpeningRendition  string
	encoderQualityReason       string
	staticTSQuality            bool

	// Header recovery survives input swaps and HTTP retries.
	headerInputs          map[string]int // deterministic header attempts, retained across swaps
	headerRestarts        restartBudget
	headerLastFailure     time.Time
	headerRecovering      bool
	headerFallbackPending string
	headerCopyDecision    *core.Decision // restore copy preference if its encode never starts
	headerCopyFailure     error          // original copy error during the temporary encode
	copyHeaderRecovery    bool           // keep UHD HEVC recovery on the normal hardware routes
	headerRejected        map[string]bool

	// contract is the delivered video a static-header session keeps
	// across failovers; nil for every other session (contract.go).
	contract       *videoContract
	inputCrop      *pictureCrop
	pictureSamples map[string]*pictureCrop
	audioMatch     audioMatchState
	swapBoundary   int
	swapSeekAt     time.Time
}

// videoTranscodingOff reports whether video re-encoding is forbidden for this
// session by the operator policy, or by the user and server playback settings.
func (s *Session) hardwareSessionID() string {
	if s.hardwareSession != "" {
		return s.hardwareSession
	}
	return s.id
}

func (s *Session) hardware() *hardwareState {
	if s != nil && s.hw != nil {
		return s.hw
	}
	if s != nil && s.m != nil {
		return s.m.hardware()
	}
	return emptyHardwareState
}

func (s *Session) videoTranscodingOff() bool {
	if s == nil {
		return false
	}
	if s.liveInput {
		return s.m != nil && s.m.videoEncodeBlocked()
	}
	return s.noVideoTranscode || (s.m != nil && s.m.videoTranscodingOffFor(s.hardware()))
}

// sessionEncoding owns one aspect of the session. Fields are guarded by Session.mu.
type sessionEncoding struct {
	starting         <-chan struct{}
	cancelStarting   context.CancelFunc
	pendingStart     bool
	pendingSegment   int
	pendingTrack     int
	reaping          <-chan struct{} // previous encoder exit barrier; waited without mu
	failedInputDrain <-chan struct{} // failed run's scoped readers; waited before the next run
	resumeAt         int             // segment to restart at after a throttle stop; -1 none
	handoff          *run            // previous rendition, retained only until replacement publishes
	handoffAt        time.Time
	cur              *run
	runSeq           int
	endSeg           int // last segment of the input once a run hit EOF; -1 unknown
	// lastReal is the last segment a run actually produced (not a GOP
	// alias). emptyAt is the startSeg of the last run that published
	// nothing. emptyRuns counts those in a row so a seek that lands on
	// the previous keyframe cannot restart at the same n (lab: 143× at 695).
	lastReal   int
	emptyAt    int
	emptyRuns  int
	emptyTrack int // rendition whose encoder history these counters describe
	failures   int // consecutive runs that failed without output
	failErr    error
	// deniedFilters are names ffmpeg reported missing. The next graph is
	// built without them. Unknown filters are never assumed present.
	deniedFilters       map[string]bool
	filterFallbacks     int
	softwareToneMapOnly bool
	graphReported       bool
	// traceCause and traceStop are log labels for the next ffmpeg start or
	// stop. They are read only when ETHER_TRACE_PLAYBACK is on.
	traceCause string
	traceStop  string
	// subtitleWant is the furthest segment a text subtitle request waited
	// for on video rendition subtitleTrack, last asked at subtitleWantAt
	// (text_subtitle_delivery.go).
	subtitleWant   int
	subtitleTrack  int
	subtitleWantAt time.Time
}

// sessionDelivery owns one aspect of the session. Fields are guarded by Session.mu.
type sessionDelivery struct {
	deliveredEncoder    *core.EncoderStatus
	deliveredEncoderRun int
	completedDeliveries map[int]map[int]bool // bounded by the rolling segment window
	tailRepairEnd       map[int]int          // last expected overflow fragment per track during tail repair
	writingSegments     map[*segmentDeliveryEvidence]struct{}
	done                []map[int]bool      // finished segments per track
	inflight            map[int]int         // segment -> in-flight GETs
	inflightTracks      map[int]map[int]int // segment -> track -> in-flight GETs
	lastReq             int                 // playback position used by pruning
	playheadSeq         uint64
	fetchHead           int
	hasFetchHead        bool
	recoverySeekAt      time.Time
	mkvDelivery         map[int]mkvDelivery // last response per track, including retries of a seek
	// Published Matroska data segment path -> the video stream that
	// produced it: a copy of an input, or an encode run (chunks.go).
	mkvSources map[string]string
	// reqSeq numbers segment requests as they arrive; movedBy is the number
	// of the request that last moved the encoder. A request that arrived
	// before that move is one the player abandoned by seeking: it must not
	// drag the encoder back to its old position.
	reqSeq         uint64
	movedBy        uint64
	initFile       string
	changed        chan struct{}
	playlist       []byte
	advertisedEnds []int      // per-track end of the VOD segment numbers sent to clients
	listed         []int      // unknown duration: per-track listed prefix; never shrinks
	dash           *dashState // DASH sessions only
	// fmp4VideoTrack is the video track id and media timescale from the
	// published init segment, so an empty in-GOP alias fragment carries a
	// well-formed traf/tfdt (emptyFMP4) and advances the player's clock.
	fmp4VideoTrack emptyFMP4Tracks
	fmp4TrackKnown bool
	// fmp4Edits is, per HLS fMP4 init scope, the edits of the first init
	// published there: the clock later runs are held to (fmp4_edit.go).
	fmp4Edits map[clockScope]map[string]trackEdit
	fmp4Inits map[clockScope]fmp4Init
	// Replacement clocks have distinct map URIs. Keep every advertised init
	// available for the lifetime of the session.
	fmp4InitVersions map[clockScope]string // track and run sequence
	fmp4ResetTracks  map[int]bool
}

func (s *Session) DeliveredEncoderStatus() *core.EncoderStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deliveredEncoder == nil {
		return nil
	}
	status := *s.deliveredEncoder
	return &status
}

func (spec runSpec) deliveredEncoderStatus(hardware bool) *core.EncoderStatus {
	status := deliveredEncoderStatus(spec.Decision, spec.Info, hardware)
	if status.Processor == "cpu" {
		status.SoftwareEncodeReason = spec.softwareEncodeReason
		if status.SoftwareEncodeReason == "" {
			status.SoftwareEncodeReason = core.SoftwareEncodeUnavailable
			if spec.startupAVCHybrid() {
				status.SoftwareEncodeReason = core.SoftwareEncodeFormat
			}
		}
	}
	return status
}

func deliveredEncoderStatus(decision core.Decision, info core.MediaInfo, hardware bool) *core.EncoderStatus {
	status := &core.EncoderStatus{Decision: decision, Processor: "none", Phase: "running"}
	if video := info.Video(); video != nil {
		status.OutputHeight = video.Height
		if decision.EncodesVideo(info) {
			_, status.OutputHeight = OutputGeometry(video, decision.MaxHeight)
			status.Processor = "cpu"
			if hardware {
				status.Processor = "gpu"
			}
		}
	}
	return status
}

// sessionAdaptation owns one aspect of the session. Fields are guarded by Session.mu.
type sessionAdaptation struct {
	// Adaptive HLS engine: the shared segment plan (HLS only), the config
	// snapshot, the ABR ladder and measured delivery goodput.
	plan              *Timeline
	vodTarget         time.Duration // cached advertised target for the immutable VOD timing plan
	adapt             adaptiveSettings
	rungs             []rung
	initFiles         []string // per HLS track: init path relative to dir
	wantTrack         int      // track the encoder should be producing (rung/rep)
	lastStartedTrack  int
	lastRungSwitch    time.Time
	videoRequested    bool // a client has requested video media, not just initialization
	deliveredTrack    int
	deliveredSeg      int
	playbackDelivered bool // at least one complete media segment reached the client
	deliveredCount    int  // sequential complete media deliveries on the active run
	goodput           goodputEstimator
	copyDelivery      copyDeliveryWindow
	copyRecovery      *core.HLSCopyDelivery
	recoveryLadder    bool
	segSizes          map[int]int64 // primary-track segment sizes (spike governor)
	governorOn        bool          // plan may change ahead of the player
	seekRampSeg       int           // segment a seek restarted at (preset ramp); -1 none
	budgetCapKbps     int           // active shared upload budget cap (0 = uncapped)
	budgetRung        int           // target rung index for MPEG-TS budget step-down (0 = base)
	budgetGeneration  uint64        // segment cache namespace for the current cap
}

// mkvDelivery keeps a retried segment on the same representation: a seek
// may serve the GOP covering an empty cluster, while sequential playback
// needs the empty cluster to avoid repeating that GOP.
type mkvDelivery struct {
	segment int
	seek    bool
	seq     uint64
	reset   bool
}

// run is one ffmpeg process producing segments from startSeg on.
type run struct {
	openingSpeedKey      openingSpeedKey
	speedSampler         encodeSpeedSampler
	speedCommand         Command
	speedReservation     *hardwareReservation
	speedInputWaiting    bool      // guarded by Session.mu
	speedInputReadyAt    time.Time // guarded by Session.mu
	requested            time.Time
	firstFragmentAt      time.Time
	firstFragmentTrack   int
	firstFragmentSegment int

	decodeCorruption    *decodeCorruption
	decodeInput         decodeInput
	hardwareInit        hardwareInitCheck
	hardwareFailure     string
	inputWait           interface{ EncoderInputWaitingForData() bool }
	copyInput           copyInput
	rejectedPackets     atomic.Int32 // video packets a bitstream filter refused
	textBurn            bool
	burnInput           consumedInput
	decodeFallback      string // guarded by Session.mu
	releaseID           string
	previewTap          *previewTap
	archivePrepared     bool            // written by the output watcher before publishing segment zero
	pollNext            int             // next playlist segment the watcher has yet to consume
	pollDisk            chan struct{}   // fences unlocked file work before a replacement can reuse paths
	playlist            playlistCache   // the watcher's last parse of ffmpeg's playlist
	copyCut             relayCopyClock  // read only under Session.mu
	hevcInBand          hevcInBandTrack // owned by the output collector
	relayCopyInitReady  bool
	textSubtitles       map[int]*textSubtitleRead
	textSubtitleThrough map[int]time.Duration // Protected by Session.mu.
	textSubtitleEOF     map[int]bool          // Protected by Session.mu.
	releaseArchiveInput func()

	rtx          bool
	rtxConfirmed atomic.Bool

	seq                int
	reason             string
	startSeg           int
	warmCatchupSegment int // requested segment a promoted warm is producing toward
	spec               runSpec
	args               []string // the started ffmpeg command, for fallback diagnostics
	proc               Process
	watchWork          *encoderWork
	stopWork           *encoderWork
	hw                 bool
	maxDone            int // last segment finished (DASH: on every track)
	produced           int // segments finished (DASH: on the slowest track)
	leadDone           int // furthest segment finished on any track (DASH)
	hasLead            bool
	dashDiskSeg        int // furthest uncollected chunk slot on disk (DASH)
	hasDashDiskSeg     bool
	dashBacklogBytes   int64 // total bytes of uncollected chunks in run-N/ (DASH)
	pausedBacklogBytes int64
	minDrainedSeg      int // lowest last segment among tracks with no chunk waiting on disk (DASH)
	hasMinDrained      bool
	finished           bool
	stopped            bool // stopped deliberately, not a failure
	stopReason         string
	stalled            bool // watchdog interrupted a run with no progress
	paused             bool
	pausedDone         int // maxDone when Pause was applied; later growth means it did not hold
	pausedLead         int // encoderSeg when Pause was applied
	hasPausedLead      bool
	err                error
	stderr             *tailBuffer
	started            time.Time
	traceBufferAt      time.Time // rate limit optional playback buffer telemetry
	mode               SegMode   // plan mode this run produces
	planEnd            int       // first segment NOT produced by this run (mode change); -1 none
	track              int       // session track (HLS rung / DASH video rep) encoded
	dvInit             dv81Init  // profile conversion state owned by the output watcher
	initConfigured     bool      // fMP4 init checked (and completed) for decoder configuration
	initHeld           bool      // fMP4 init waits for its first audio frame (logged once)

	progressMu      sync.Mutex
	progress        Progress
	outTimeSeen     bool
	outTimeRelative bool

	measuredMKVPending bool // a cut is being assembled or has pending chunks, guarded by mu

	dash   *dashRun  // DASH runs only; owned by the run's watch goroutine
	chunks *chunkRun // chunked HLS runs only (chunks.go); likewise
	edits  *runEdits // HLS fMP4 runs: correction onto the retained clock (fmp4_edit.go)
}

func (r *run) next() int {
	if r.produced == 0 {
		return r.startSeg
	}
	return r.maxDone + 1
}

// ID implements core.HLSSession.
func (s *Session) ID() string { return s.id }

// LastAccess implements core.HLSSession.
func (s *Session) LastAccess() time.Time { return time.Unix(0, s.lastAccess.Load()) }

// LastMediaAccess implements core.MediaAccessTracker. It stays zero until a
// request for a client-facing media/init segment advances it.
func (s *Session) LastMediaAccess() time.Time {
	ns := s.lastMediaAccess.Load()
	if ns == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns)
}

var _ core.MediaAccessTracker = (*Session)(nil)

func (s *Session) beginMediaReadLocked(method string) bool {
	if s.closed || s.inputFailed || s.sessionExhausted || s.stoppedAt.Load() != 0 {
		return false
	}
	now := s.m.now().UnixNano()
	s.lastMediaReadStart.Store(now)
	s.lastAccess.Store(now)
	if method != http.MethodHead {
		s.lastMediaAccess.Store(now)
	}
	s.mediaReads.Add(1)
	return true
}

// Touch marks the session as in use (e.g. on a Plex timeline ping while the
// client is paused) so the idle reaper keeps it.
func (s *Session) Touch() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.touchLocked()
}

// TouchPlaylist renews an encoder already held for this playback. A manifest
// poll alone does not keep unused copy/remux work alive.
func (s *Session) TouchPlaylist() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.touchPlaylistLocked()
}

func (s *Session) touchPlaylistLocked() {
	if s.encoder.holdsVideoSlot() {
		s.touchLocked()
	}
}

func (s *Session) touchLocked() {
	if !s.closed && s.stoppedAt.Load() == 0 {
		s.lastAccess.Store(s.m.now().UnixNano())
	}
}

type sessionActivitySnapshot struct {
	idle          time.Duration
	lastMedia     time.Time
	pauseDeadline int64
	busy          bool
	stopped       bool
}

// activitySnapshot can be read without blocking Activity on the encoder.
// Retirement callers take s.mu to serialize eligibility with new reads.
func (s *Session) activitySnapshot(now time.Time) sessionActivitySnapshot {
	var pauseDeadline int64
	if at := s.pausedAt.Load(); at > 0 {
		pauseDeadline = max(at, s.pausedKeepalive.Load()) + int64(s.m.effectivePauseRetention())
	}
	// Allow one producer wait plus the response write. A read that outlives
	// both bounds cannot pin the session indefinitely.
	busy := s.mediaReads.Load() > 0 &&
		now.Sub(time.Unix(0, s.lastMediaReadStart.Load())) <= s.m.SegmentDeliveryTimeout()
	return sessionActivitySnapshot{
		idle:          now.Sub(s.LastAccess()),
		lastMedia:     s.LastMediaAccess(),
		pauseDeadline: pauseDeadline,
		busy:          busy,
		stopped:       s.stoppedAt.Load() != 0,
	}
}

func (a sessionActivitySnapshot) canExpire(now time.Time) bool {
	return !a.busy && now.UnixNano() >= a.pauseDeadline
}

func (s *Session) PlaybackStopped() bool {
	return s.stoppedAt.Load() != 0 || s.replacementRestart.Load()
}

var _ core.SessionActivity = (*Session)(nil)

func (s *Session) PlaybackState(state string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// A delayed pause must preserve the stop. Playing can resume the session.
	if s.closed || (s.stoppedAt.Load() != 0 && state != "playing") {
		return
	}
	now := s.m.now()
	switch state {
	case "paused":
		s.cancelAdjacentWarmLocked()
		s.playbackReportedAt = time.Time{}
		retention := s.m.effectivePauseRetention()
		s.pausedKeepalive.Store(now.UnixNano())
		if s.pausedAt.CompareAndSwap(0, now.UnixNano()) {
			s.resetClientPullLocked()
			s.log.Info("player paused; retaining output", "retention", retention)
		}
		s.lastAccess.Store(now.UnixNano())
		if !s.releasePausedDASHOpeningLocked() {
			s.throttleLocked()
		}
	case "playing":
		if s.dash != nil {
			s.dash.played = true
		}
		s.stoppedAt.Store(0)
		s.lastAccess.Store(now.UnixNano())
		if s.pausedAt.Swap(0) != 0 {
			s.log.Info("player resumed")
		}
		s.throttleLocked()
	case "stopped":
		s.cancelAdjacentWarmLocked()
		s.playbackReportedAt = time.Time{}
		s.pausedAt.Store(0)
		s.stoppedAt.Store(now.UnixNano())
		s.resetClientPullLocked()
		s.log.Info("player stopped")
	}
}

// Decision is the session's current decision (it can change on SwapInput).
func (s *Session) Decision() core.Decision {
	s.mu.Lock()
	defer s.mu.Unlock()
	if track := s.fixedVelaTrack.Load(); track > 0 && int(track) <= len(s.rungs) {
		return s.rungs[track-1].decision
	}
	return s.decision
}

// Info is the media info of the current input.
func (s *Session) Info() core.MediaInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.info
}

// Progress is the current ffmpeg run's latest progress report.
func (s *Session) Progress() Progress {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.cur
	if r == nil {
		return Progress{}
	}
	r.progressMu.Lock()
	defer r.progressMu.Unlock()
	return r.progress
}

// EncoderStatus snapshots the active run, including adaptive copy-to-encode
// transitions that do not change the initially negotiated decision.
func (s *Session) EncoderStatus() *core.EncoderStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pauseReleased && s.pausedResourcesDrainedLocked() {
		return &core.EncoderStatus{Decision: s.decision, Phase: "released"}
	}
	r := s.cur
	if r == nil {
		return nil
	}
	r.progressMu.Lock()
	p := r.progress
	r.progressMu.Unlock()
	phase := "starting"
	switch {
	case r.finished || r.stopped:
		phase = "finished"
	case r.paused:
		phase = "paused"
	case r.produced > 0 || !p.Updated.IsZero():
		phase = "running"
	}
	processor, filters := "none", "none"
	var hwDecoder, hwEncoder string
	if r.spec.Decision.EncodesVideo(r.spec.Info) {
		processor, filters = "cpu", "cpu"
		if r.hw {
			processor = "gpu"
			hwEncoder = plexHWEncoderName(r.spec.Accel.Name)
		}
		v := r.spec.Info.Video()
		vp := planVideo(r.spec, v)
		for _, f := range []string{"tonemap_cuda", "scale_cuda", "scale_vt", "tonemap_vaapi", "scale_vaapi", "vpp_qsv"} {
			if strings.Contains(vp.graph, f+"=") {
				filters = "gpu"
				break
			}
		}
		if r.hw && !r.spec.SoftwareDecode {
			hwDecoder = plexHWDecoderName(vp.inputArgs)
		}
	}
	b := s.recoveryBufferLocked()
	var minOffset time.Duration
	if b.ReadyUntil > 0 {
		minOffset = b.Position
	}
	track := s.trackRatePlanLocked(r.track, s.decision, s.budgetCapKbps, s.budgetRung, steadyTrackPlan).track
	rung := ""
	if track > 0 {
		rung = s.budgetTrackIDLocked(track)
	}
	outputKbps := 0
	if r.spec.Decision.EncodesVideo(r.spec.Info) {
		video := r.spec.Rate.TargetKbps
		if video <= 0 {
			video = videoBitrate(r.spec.Info, r.spec.Decision)
		}
		outputKbps = video + decisionAudioKbps(r.spec.Info, r.spec.Decision)
	}
	decision := r.spec.Decision
	if autoQualityChanged(r.reason) {
		decision.Reason = r.reason
	}
	return &core.EncoderStatus{
		Decision:           decision,
		OutputBitrateKbps:  outputKbps,
		Rung:               rung,
		Processor:          processor,
		Filters:            filters,
		Phase:              phase,
		Reason:             r.reason,
		StartedAt:          r.started,
		UpdatedAt:          p.Updated,
		Speed:              p.Speed,
		OutputTime:         p.OutTime,
		ReadyUntil:         b.ReadyUntil,
		MinOffsetAvailable: minOffset,
		HWDecoder:          hwDecoder,
		HWEncoder:          hwEncoder,
	}
}

func plexHWEncoderName(accel string) string {
	switch accel {
	case AccelVideoToolbox:
		return "videotoolbox"
	case AccelNVENC:
		return "nvenc"
	case AccelVAAPI:
		return "vaapi"
	case AccelQSV:
		return "qsv"
	case AccelAMF:
		return "amf"
	default:
		return ""
	}
}

func plexHWDecoderName(inputArgs []string) string {
	for i := 0; i+1 < len(inputArgs); i++ {
		if inputArgs[i] != "-hwaccel" {
			continue
		}
		switch strings.ToLower(inputArgs[i+1]) {
		case "cuda", "nvdec":
			return "nvdec"
		case "videotoolbox":
			return "videotoolbox"
		case "vaapi":
			return "vaapi"
		case "qsv":
			if runtime.GOOS == "windows" {
				return "d3d11va"
			}
			return "vaapi"
		case "d3d11va":
			return "d3d11va"
		case "dxva2":
			return "dxva2"
		}
	}
	return ""
}

// HWAccelerated reports whether the current run encodes on hardware.
func (s *Session) HWAccelerated() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cur != nil && s.cur.hw
}

// SegmentDuration is the session's segment length.
func (s *Session) SegmentDuration() time.Duration { return s.segDur }

// RequestedPosition is the title position of the player's latest segment
// request. Source reads can be far ahead or at the container's tail index.
// While the warm resume session serves the player, its playhead is this
// session's (#780).
func (s *Session) RequestedPosition() time.Duration {
	s.mu.Lock()
	child := s.resumeWarm
	if !s.resumePlayhead {
		child = nil
	}
	at := s.segStart(s.lastReq)
	s.mu.Unlock()
	if child != nil {
		return child.RequestedPosition()
	}
	return at
}

// Container is "mpegts", "fmp4", or explicitly negotiated "mkv".
func (s *Session) Container() string { return s.container }

// Protocol is core.ProtocolHLS or core.ProtocolDASH.
func (s *Session) Protocol() string { return s.proto }

func (s *Session) isDASH() bool { return s.proto == core.ProtocolDASH }

func (s *Session) segName(n int) string {
	container := s.container
	// PMS Android Matroska HLS still uses .ts URLs. The enhanced player
	// chooses its HLS extractor from the transport declaration.
	if s.androidMatroskaHLS && container == ContainerMatroska {
		container = ContainerMPEGTS
	}
	return s.scopeMediaName(s.m.opts.segmentURI(n, container))
}

// runDirLocked is where the wanted track's ffmpeg run writes segments.
func (s *Session) runDirLocked() string {
	if s.isDASH() {
		return s.dir
	}
	return s.hlsTrackDirLocked(s.wantTrack)
}

func (s *Session) hlsTrackDirLocked(t int) string {
	dir := s.dir
	if s.budgetGeneration > 0 {
		dir = filepath.Join(dir, fmt.Sprintf("budget-%d", s.budgetGeneration))
	}
	if t > 0 && t < len(s.rungs) {
		dir = filepath.Join(dir, "rung-"+s.rungs[t].id)
	}
	return dir
}

func (s *Session) trackSegPath(t, n int) string {
	if s.isDASH() {
		return filepath.Join(s.dir, fmt.Sprintf("seg-%d-%05d.m4s", t, n))
	}
	return filepath.Join(s.hlsTrackDirLocked(t), segmentFile(n, segmentExt(s.container)))
}

func (s *Session) segStart(n int) time.Duration {
	if s.measuredMKV && n > 0 && n <= len(s.measuredMKVCuts) {
		return s.measuredMKVCuts[n-1].end
	}
	if s.plan != nil {
		return s.base + s.plan.Start(n)
	}
	return s.base + time.Duration(n)*s.segDur
}

func (s *Session) broadcastLocked() {
	close(s.changed)
	s.changed = make(chan struct{})
}

// Close implements core.HLSSession: kill ffmpeg and delete the segments.
func (s *Session) Close() error {
	if err := s.RetireEncoder(); err != nil {
		return err
	}
	timer := time.NewTimer(s.m.encoderWait())
	defer timer.Stop()
	select {
	case <-s.encoder.done:
		return s.encoder.legacyResult()
	case <-timer.C:
		return core.ErrEncoderPending
	}
}

// PlaybackDelivered distinguishes actual output from ffmpeg input/read-ahead.
// Output delivered through the warm resume session counts (#780).
func (s *Session) PlaybackDelivered() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.playbackDelivered
}

// TimelineOrigin is the title time represented by playlist time zero.
func (s *Session) TimelineOrigin() time.Duration { return s.base }
