// Package transcode wraps Ether's bundled ffmpeg: discovery, hardware
// encoder detection, probing, the direct play / remux / transcode decision
// and HLS and MPEG-DASH sessions. Manager implements core.Transcoder.
package transcode

import (
	"bytes"
	"container/list"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/frontend/kit/subtext"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/ramcache"
	"github.com/braedonsaunders/ether/internal/textclip"
)

// ErrTooManyTranscodes is returned by StartHLS when config MaxTranscodes
// video transcodes are already running. Remuxes are not counted.
var ErrTooManyTranscodes = errors.New("transcode: too many concurrent transcodes")

// ErrVideoTranscodingDisabled is returned when a non-live movie or show
// requires video re-encoding while transcode.videoTranscoding is "off".
var ErrVideoTranscodingDisabled = core.ErrVideoTranscodingDisabled

// ErrImageSubtitle is returned when a bitmap subtitle is asked for as text.
var ErrImageSubtitle = errors.New("transcode: bitmap subtitles cannot be converted to text")

// Option tunes a Manager.
type Option func(*options)

type options struct {
	hardwareCachePath                 string
	hardwareIdentity                  func() ([]string, error)
	hardwareProbeIdle                 func() bool
	channelCheckReady                 func() bool
	firstSync                         func() bool
	hardwareSource                    *Manager
	memoryCache                       *ramcache.Cache
	cpuLoad                           func() float64
	decodeDB                          *sql.DB
	capabilityNode, capabilityVersion string
	runtimeDir                        string
	runner                            Runner
	finder                            *finder
	statDevice                        func(string) bool
	renderDevices                     func() []string
	gpuVendor                         func(string) string
	detectHW                          bool
	deferDetection                    bool
	hardwareOnly                      bool
	idleTimeout                       time.Duration
	segmentTimeout                    time.Duration
	segmentTimeoutSet                 bool
	// segmentPadLimit bounds padding a slow segment (segment_padding.go).
	segmentPadLimit time.Duration
	stallTimeout    time.Duration
	// httpWriteTimeout bounds one blocked progressive (protocol=http)
	// socket write. A progressive client that has buffered ahead, or is
	// paused with a full buffer, legitimately stops reading for far
	// longer than the segment stall budget; killing its stream then
	// reads as a clean EOF and the player enters post-play (#650). The
	// bound therefore matches the paused-session retention Ether
	// already promises, and only retires truly dead sockets.
	httpWriteTimeout time.Duration
	// pauseRetention bounds how long a paused session is kept and is the
	// fallback write deadline for progressive HTTP streams when
	// httpWriteTimeout is 0. Zero uses core.PausedSessionRetention.
	pauseRetention time.Duration
	now            func() time.Time
	restartAhead   time.Duration
	maxAhead       time.Duration
	keepBehind     time.Duration
	pollInterval   time.Duration
	segmentURI     func(n int, container string) string
	dashURLs       DASHURLs
	manifestWait   time.Duration
	onFailure      func(sessionID string, at time.Duration, err error)
	onInputFailure func(sessionID, inputURL string, at time.Duration, err error)
	onRunStart     func(inputURL string, from, to time.Duration)
	onEncoder      func(sessionID string, started bool, excerpt string)
	onChange       func()
	events         *events.Bus
	openSubtitle   func(id, format, source string) (io.ReadCloser, string, error)
	tracePlayback  bool
	// rungDwell is how long a run keeps producing its rung before a
	// request on another rung may replace it (see Session.rungDwellLocked).
	rungDwell time.Duration
	// audioMatchBudget bounds the best-effort loudness analysis before a
	// source swap (see Session.prepareAudioMatch).
	audioMatchBudget time.Duration
	// copySamplePackets is the packet budget of the pre-publication copy
	// sample (seek_ramp_index.go): a title it covers whole is indexed.
	copySamplePackets int
	retryBackoffBase  time.Duration
	retryBackoffMax   time.Duration
	// headerRecoveryBase is the first delay before a copy-header fallback
	// or a retry of its input; it doubles per restart, up to 8x.
	headerRecoveryBase time.Duration
	dashBacklogPause   int64
	dashBacklogStop    int64
}

func defaultOptions() options {
	return options{
		runner:            ExecRunner{},
		detectHW:          true,
		idleTimeout:       2 * time.Minute,
		segmentTimeout:    45 * time.Second,
		segmentPadLimit:   segmentPadMax,
		copySamplePackets: copySamplePackets,
		stallTimeout:      30 * time.Second,
		// 0 follows the paused-stream retention, including the owner's setting.
		httpWriteTimeout: 0,
		restartAhead:     24 * time.Second,
		maxAhead:         2 * time.Minute,
		keepBehind:       3 * time.Minute,
		pollInterval:     150 * time.Millisecond,
		segmentURI:       SegmentName,
		dashURLs:         PlexDASHURLs,
		manifestWait:     15 * time.Second,
		rungDwell:        8 * time.Second,

		audioMatchBudget: defaultAudioMatchBudget,
		retryBackoffBase: retryBackoffBase,
		retryBackoffMax:  retryBackoffMax,

		headerRecoveryBase: headerRecoveryBase,
	}
}

func withRetryBackoff(base, max time.Duration) Option {
	return func(o *options) {
		o.retryBackoffBase = base
		o.retryBackoffMax = max
	}
}

func withHeaderRecovery(base time.Duration) Option {
	return func(o *options) { o.headerRecoveryBase = base }
}

// WithRuntimeDir enables managed optional tool installation in this node-local
// directory. No downloads occur while RTX Video is off. Embedded/test managers
// that omit this option never install software.
func WithRuntimeDir(dir string) Option { return func(o *options) { o.runtimeDir = dir } }

// WithDecodeStore persists device decode capability results across restarts.
func WithDecodeStore(db *sql.DB) Option { return func(o *options) { o.decodeDB = db } }

// WithHardwareCapabilityCache persists the node's graphics capability snapshot.
// Validation and any required refresh run outside playback requests.
func WithHardwareCapabilityCache(path string) Option {
	return func(o *options) { o.hardwareCachePath = path }
}

// WithHardwareProbeIdle lets the host defer checks during direct play and
// Live TV relay as well as the encodes tracked by Manager.
func WithHardwareProbeIdle(idle func() bool) Option {
	return func(o *options) { o.hardwareProbeIdle = idle }
}

// WithChannelCheckReady lets the host hold the channel speed check back while
// other background work would falsify it. Playback keeps using the stored result.
func WithChannelCheckReady(ready func() bool) Option {
	return func(o *options) { o.channelCheckReady = ready }
}

// WithFirstSync tells when a new server fetches its first catalogue. The HDR speed
// is not measured beside that; the channel check, which channels need, is.
func WithFirstSync(running func() bool) Option { return func(o *options) { o.firstSync = running } }

// WithHardwareCapabilitySource lets a node-local executor use the server's
// detection facts with its own sessions, capability caches and process worker.
func WithHardwareCapabilitySource(source *Manager) Option {
	return func(o *options) { o.hardwareSource = source }
}

// WithCapabilityIdentity identifies this cluster node and enables hardware identity probes.
// The release is used by hardware detection, independent of persisted decode keys.
func WithCapabilityIdentity(node, version string) Option {
	return func(o *options) { o.capabilityNode, o.capabilityVersion = node, version }
}

// WithCPULoad supplies the latest host CPU percentage without triggering sampling.
func WithCPULoad(f func() float64) Option { return func(o *options) { o.cpuLoad = f } }

// WithRunner replaces the process runner (tests).
func WithRunner(r Runner) Option { return func(o *options) { o.runner = r } }

// WithoutHWDetection skips the startup hardware probe and encodes on CPU.
func WithoutHWDetection() Option { return func(o *options) { o.detectHW = false } }

// WithDeferredDetection defers the FFmpeg and hardware probes until the host
// calls StartHardwareDetection. Playback uses the currently published state.
func WithDeferredDetection() Option { return func(o *options) { o.deferDetection = true } }

// WithHardwareOnly requires video-encoding runs on this manager to use a
// hardware video encoder and never fall back to software (libx264/libx265).
// Used by full-server remote transcode workers so a runtime GPU failure fails
// the remote session instead of spending CPU on another node's transcode.
func WithHardwareOnly() Option { return func(o *options) { o.hardwareOnly = true } }

func withDeviceProber(stat func(string) bool, render func() []string, vendor func(string) string) Option {
	return func(o *options) {
		o.statDevice = stat
		o.renderDevices = render
		o.gpuVendor = vendor
	}
}

// WithIdleTimeout sets how long an unrequested session lives (default 2m).
func WithIdleTimeout(d time.Duration) Option { return func(o *options) { o.idleTimeout = d } }

// WithMemoryCache retains completed muxer output for repeated playback reads.
func WithMemoryCache(cache *ramcache.Cache) Option {
	return func(o *options) { o.memoryCache = cache }
}

// WithPauseRetention sets how long a paused session is kept before closing
// and the fallback write timeout for progressive HTTP streams. Zero uses
// core.PausedSessionRetention (30 minutes).
func WithPauseRetention(d time.Duration) Option {
	return func(o *options) {
		if d < 0 {
			d = 0
		}
		o.pauseRetention = d
	}
}

func withNow(fn func() time.Time) Option {
	return func(o *options) { o.now = fn }
}

// WithSegmentTimeout overrides the publication wait for segmented output.
func WithSegmentTimeout(d time.Duration) Option {
	return func(o *options) {
		o.segmentTimeout = d
		o.segmentTimeoutSet = true
	}
}

// WithSegmentPadLimit bounds how long a slow segment's response is padded
// before the request aborts (default segmentPadMax).
func WithSegmentPadLimit(d time.Duration) Option { return func(o *options) { o.segmentPadLimit = d } }

// WithStallTimeout sets the no-progress timeout for an actively requested
// on-demand segment. Zero disables the watchdog.
func WithStallTimeout(d time.Duration) Option { return func(o *options) { o.stallTimeout = d } }

// WithInputFailureHandler includes the failed input generation, so delayed
// encoder exits cannot fail over a healthy replacement. ErrStartupOutput
// identifies encoder or muxer failures before the first output.
func WithInputFailureHandler(f func(sessionID, inputURL string, at time.Duration, err error)) Option {
	return func(o *options) { o.onInputFailure = f }
}

// WithRunStartHandler is told, before ffmpeg is spawned, which part of the
// input a new run will read first, so the source can fetch it in parallel
// while the encoder starts and locates it. The handler queues the reads
// and returns before launch.
func WithRunStartHandler(f func(inputURL string, from, to time.Duration)) Option {
	return func(o *options) { o.onRunStart = f }
}

// WithEncoderObserver is told when ffmpeg starts or fails to start.
// excerpt is already redacted argument text and must not be required for playback.
func WithEncoderObserver(f func(sessionID string, started bool, excerpt string)) Option {
	return func(o *options) { o.onEncoder = f }
}

// WithTracePlayback logs Plex HLS playhead decisions and ffmpeg run
// start/stop reasons. It does not change encoding or delivery.
func WithTracePlayback(on bool) Option { return func(o *options) { o.tracePlayback = on } }

// WithOnChange is notified when owner-visible transcoder capability state changes.
func WithOnChange(f func()) Option { return func(o *options) { o.onChange = f } }

// WithSubtitleOpener resolves ether-subtitle:<id> sidecars into session-local
// files so burn-in and Matroska soft-subtitle muxing use aligned timing.
func WithSubtitleOpener(f func(id, format, source string) (io.ReadCloser, string, error)) Option {
	return func(o *options) { o.openSubtitle = f }
}

func (m *Manager) stageExternalSubtitle(dir string, info core.MediaInfo, source string, decision core.Decision) core.MediaInfo {
	// Client-rendered sidecars are served separately. Stage only the track
	// the encoder will read so opening playback doesn't fetch every sidecar.
	if m == nil || m.opts.openSubtitle == nil || dir == "" || decision.SubtitleStream < 0 ||
		(!decision.BurnSubtitles && decision.Container != ContainerMatroska) {
		return info
	}
	const maxStagedSubtitle = 32 << 20
	for i := range info.Streams {
		st := info.Streams[i]
		if st.Index != decision.SubtitleStream || st.Type != "subtitle" || !st.External || !strings.HasPrefix(st.ExternalURL, "ether-subtitle:") {
			continue
		}
		rc, _, err := m.opts.openSubtitle(st.ExternalURL, "srt", source)
		if err != nil || rc == nil {
			if rc != nil {
				_ = rc.Close()
			}
			return info
		}
		data, readErr := io.ReadAll(io.LimitReader(rc, maxStagedSubtitle+1))
		_ = rc.Close()
		if readErr != nil || len(data) == 0 || len(data) > maxStagedSubtitle {
			return info
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return info
		}
		cues, err := subtext.ParseCues(string(data))
		if err != nil || len(cues) == 0 {
			return info
		}
		target := stagedSubtitlePath(dir, st.Index)
		if err := os.WriteFile(target, []byte(subtext.RenderSRT(cues)), 0o600); err != nil {
			return info
		}
		info = core.CloneMediaInfo(info)
		info.Streams[i].ExternalURL = target
		info.Streams[i].Codec = "srt"
		break
	}
	return info
}

// Manager runs ffmpeg for Ether. It implements core.Transcoder.
type Manager struct {
	hardwareKeys            atomic.Pointer[hardwareInputKeys]
	hwRetestEpoch           atomic.Uint64
	hardwareVerdictRevision atomic.Uint64
	hardwareSpeedRevision   atomic.Uint64
	hardwareSourceDone      chan struct{}
	channels                *channelLedger // processor time of Live TV against on-demand work
	channelWatch            sync.Once
	channelCheck            channelCheck
	replayOpenings          replayOpenings
	openingSpeeds           openingSpeeds
	encodeSpeedsMu          sync.Mutex
	encodeSpeeds            *lru.Cache[encodeSpeedKey, encodeSpeedSample]
	state                   atomic.Pointer[hardwareState]
	detecting               atomic.Bool
	hwDetect                *hwDetectWorker
	// hwReady closes once the first hardware detection has published its
	// result (or failed for good, or the manager closed). With deferred
	// detection, hwStart starts it once and rtxGOOS is kept for the RTX
	// setup that starts with it.
	hwReady         chan struct{}
	hwReadyOnce     sync.Once
	hwStart         sync.Once
	rtxGOOS         string
	retired         []*hardwareState
	textCues        textCueStore
	slotChanged     chan struct{}
	slotViewers     list.List
	slotHolders     []*transcodeSlot
	onSlotChange    []func()
	onChangeHooks   []func()
	hwGate          *hardwareCapacity
	hwFailed        map[hardwareRoute]time.Time
	hwLastWorking   bool
	hwWorkingKnown  bool
	hwCooldownTimer *time.Timer
	subtitleMu      sync.Mutex
	continuousWG    sync.WaitGroup
	slateMu         sync.Mutex
	subtitles       subtitleCache

	// qsvModeFailed holds Quick Sync rate controls whose encode failed on a
	// device during playback (qsv.go). Guarded by qsvModeMu.
	qsvModeMu     sync.Mutex
	qsvModeFailed map[qsvModeFailure]bool

	liveDecodeSpeeds liveDecodeSpeeds

	// subtitleSlotsCh bounds concurrent StreamSubtitle readers.
	subtitleSlotsCh    chan struct{}
	pgsIndexes         pgsIndexCache
	pgsWindowSlotsOnce sync.Once
	pgsWindowSlots     chan struct{}
	subtitleSlotsOnce  sync.Once
	rtxSetup           *rtxSetupWorker
	audioMatchBusy     atomic.Bool
	rtx                rtxBackendState
	encoders           map[*encoderLifetime]struct{}
	reclaimLive        func(context.Context, string)
	encoderIDs         map[string]*encoderLifetime
	encoderLimit       int
	encoderTimeout     time.Duration
	encoderRemove      func(string) error
	reaperDone         chan struct{}
	shutdownWorkers    chan struct{}

	log    *slog.Logger
	opts   options
	runner Runner
	// Avoid immediately reusing a failed progressive hardware encoder on a
	// client retry, including a retry that creates a new session.
	// Sticky for the lifetime of this manager, keyed by release ID.
	softwareDecodeReleases sync.Map
	activeTranscodes       atomic.Int32
	seekPreviews           atomic.Pointer[Thumbnails]
	remoteDelivery         atomic.Pointer[func(RemoteDeliveryEvent)]
	tempDir                string
	// graphErr is the latest owner-visible reason a graph could not be built.
	graphErr string

	mu         sync.Mutex
	cfg        config.Transcode
	liveSDRCtx context.Context
	// throttleSeconds mirrors cfg.ThrottleSeconds for sessions, which read it
	// under their own lock and must not take the manager's.
	throttleSeconds atomic.Int64
	// pauseRetention mirrors server.pausedStreamMinutes (as a duration) for
	// sessions and progressive HTTP writers without taking m.mu. Zero uses
	// core.PausedSessionRetention.
	pauseRetention  atomic.Int64
	sessions        map[string]*Session
	httpSessions    map[string]*httpSession
	downloadEncodes int
	livePrepEncodes int
	closed          bool

	stop chan struct{}
	wg   sync.WaitGroup
}

var _ core.Transcoder = (*Manager)(nil)
var _ core.HLSSession = (*Session)(nil)
var _ core.DASHSession = (*Session)(nil)

// New finds ffmpeg/ffprobe, detects hardware encoders and starts the idle
// session reaper. It fails with ErrFFmpegNotFound when no ffmpeg exists.
func New(cfg config.Transcode, logger *slog.Logger, opts ...Option) (*Manager, error) {
	if logger == nil {
		logger = slog.Default()
	}
	o := defaultOptions()
	for _, fn := range opts {
		fn(&o)
	}
	if o.now == nil {
		o.now = time.Now
	}
	m := &Manager{
		log:          logger.With("component", "transcode"),
		opts:         o,
		cfg:          cfg,
		sessions:     map[string]*Session{},
		httpSessions: map[string]*httpSession{},
		stop:         make(chan struct{}),
		reaperDone:   make(chan struct{}),
	}
	gate := &hardwareCapacity{}
	if _, real := o.runner.(ExecRunner); real {
		gate = &hostHardwareCapacity
	}
	m.hwGate = gate
	m.channels = newChannelLedger()
	m.channels.cost = m.channelCost
	m.runner = hardwareRunner{Runner: o.runner, gate: gate, log: m.log, channels: m.channels}
	m.throttleSeconds.Store(int64(cfg.ThrottleSeconds))
	m.pauseRetention.Store(int64(o.pauseRetention))
	m.tempDir = cfg.TempDir
	if m.tempDir == "" {
		m.tempDir = filepath.Join(os.TempDir(), "ether-transcode")
	}
	m.hwReady = make(chan struct{})
	f := defaultFinder()
	if o.finder != nil {
		f = *o.finder
	}
	m.rtxGOOS = f.goos
	var st *hardwareState
	var sharedFrom *hardwareState
	var saved, checked hardwareInputKeys
	if o.hardwareSource != nil {
		if err := os.MkdirAll(m.tempDir, 0o755); err != nil {
			return nil, fmt.Errorf("transcode: temp dir: %w", err)
		}
		sharedFrom = o.hardwareSource.currentHardware()
		st = m.copyHardwareFacts(sharedFrom)
		m.markHardwareReady()
	} else if o.deferDetection || o.hardwareCachePath != "" {
		// The constructor has no viewers. Validate saved inputs without
		// a child process so a matching restart is ready at first play.
		var err error
		if st, err = m.pendingHardware(f, cfg); err != nil {
			return nil, err
		}
		if boot, bootKeys := m.restoreHardware(st, cfg, f); boot != nil {
			keys, err := m.hardwareInputIdentity(context.Background(), cfg, st)
			if err == nil && (keys.full == bootKeys.full || keys.compatible != "" && keys.compatible == bootKeys.compatible) {
				st, saved, checked = boot, bootKeys, keys
				verified := keys
				if keys.full != saved.full || boot.unsettled {
					verified.full = ""
				}
				m.hardwareKeys.Store(&verified)
			} else {
				boot.close()
			}
		}
		m.detecting.Store(true)
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		var err error
		if st, err = m.detectHardware(ctx, cfg, nil, true, false); err != nil {
			return nil, err
		}
		m.markHardwareReady()
	}
	m.state.Store(st)
	m.syncHardwareHealth()
	m.cleanStale()
	if o.hardwareSource == nil && !st.pending && o.hardwareCachePath == "" {
		m.primeHardwareDecode(st, nil, cfg, false)
	}
	m.wg.Add(1)
	go m.reaper()
	if o.hardwareSource != nil {
		m.watchHardwareSource(o.hardwareSource, sharedFrom)
	} else {
		m.startHWDetectWorker(saved, checked, cfg)
	}
	if o.hardwareSource != nil {
		return m, nil
	}
	if !o.deferDetection && o.hardwareCachePath != "" {
		m.StartHardwareDetection()
	} else if !o.deferDetection && !cfg.VideoEncodeBlocked() {
		m.startRTXSetup(f.goos, false)
	}
	return m, nil
}

// staleDownloadAge is how old a remux download file must be before the
// single stale-download policy may remove it. Who deletes what, with no
// overlap and no contradiction:
//
//   - cleanStaleDownloads (this file) is the ONLY boot-time deleter of
//     downloads/: it removes only files matching isRemuxDownloadFile
//     (download.go: dl-*.mp4 and their .part partials), and only once
//     older than staleDownloadAge. It is applied by both cleanStale
//     (boot, via New) and NewDownloadRemuxer (download.go).
//   - NewDownloadRemuxer ADOPTS the fresh dl-* orphans that policy keeps:
//     it registers them in DownloadRemuxer.files/used (real size) with
//     their real mtime, so the disk budget accounts for them and they
//     expire at runtime exactly like adopted files do (see
//     expireStaleAdopted in download.go). It never deletes a fresh dl-*.
//   - At runtime only DownloadRemuxer deletes download files:
//     ReleaseDownload for files a caller still owns, and
//     expireStaleAdopted for adopted orphans that crossed
//     staleDownloadAge. Files this process remuxed itself never expire
//     by age — only ReleaseDownload frees them.
//
// An active remux writes its .part continuously, so its mtime keeps
// advancing; a crash orphan stops advancing and crosses this age. A
// fresh dl-* may therefore still be live (notably one owned by another
// process, or left by a recent restart) and is kept — and adopted, not
// ignored — by both boot callers.
const staleDownloadAge = time.Hour

// cleanStale removes artifacts left by a previous process. It runs only
// from New, before this process has created any session. Only names
// Ether itself creates under tempDir are touched; anything else in a
// shared temp dir is kept:
//
//   - s-* session dirs, including everything nested in them: run-* DASH
//     run dirs, c-* chunk dirs, rung-* rendition dirs and dash chunk-*
//     files. These are removed unconditionally (pre-existing behaviour).
//     That is only sound assuming a single process owns tempDir:
//     cleanStale cannot tell another process's live s-* session sharing
//     the same tempDir from an orphan, so cluster/multi-instance
//     deployments must give each instance a distinct TempDir.
//   - downloads/ offline-download files, via the single stale-download
//     policy in cleanStaleDownloads (same policy NewDownloadRemuxer
//     applies; fresh dl-* files are kept there and adopted by it).
func (m *Manager) cleanStale() {
	entries, err := os.ReadDir(m.tempDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		switch {
		case e.IsDir() && (strings.HasPrefix(e.Name(), "s-") || strings.HasPrefix(e.Name(), "http-")):
			path := filepath.Join(m.tempDir, e.Name())
			if _, protected := encoderCleanup.dirs.Load(path); !protected {
				_ = os.RemoveAll(path)
			}
		case e.IsDir() && e.Name() == "slates":
			entries, _ := os.ReadDir(filepath.Join(m.tempDir, "slates"))
			for _, entry := range entries {
				if entry.IsDir() && strings.HasPrefix(entry.Name(), "render-") {
					_ = os.RemoveAll(filepath.Join(m.tempDir, "slates", entry.Name()))
				}
			}
		case e.IsDir() && e.Name() == "downloads":
			cleanStaleDownloads(filepath.Join(m.tempDir, e.Name()))
		}
	}
}

// cleanStaleDownloads is the single stale-download cleanup policy,
// shared by cleanStale (boot, via New) and NewDownloadRemuxer
// (download.go): it removes only the files DownloadRemuxer creates in
// its dir (isRemuxDownloadFile: dl-*.mp4 and their .part partials —
// never e.g. dl-notas.txt), and only once they are older than
// staleDownloadAge; unrelated files sharing the dir, and fresh dl-*
// files, are kept. The fresh dl-* files it keeps are adopted by
// NewDownloadRemuxer (see staleDownloadAge for who deletes what).
func cleanStaleDownloads(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-staleDownloadAge)
	for _, e := range entries {
		if e.IsDir() || !isRemuxDownloadFile(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil || !info.ModTime().Before(cutoff) || retainedDownload(filepath.Join(dir, e.Name()), time.Now()) {
			continue
		}
		_ = os.Remove(filepath.Join(dir, e.Name()))
		_ = os.Remove(filepath.Join(dir, e.Name()) + ".retain")
	}
}

// Version is the ffmpeg version string.
func (m *Manager) Version() string { return m.currentHardware().version }

// FFmpegPath is the ffmpeg executable in use.
func (m *Manager) FFmpegPath() string { return m.currentHardware().ffmpeg }

// FFprobePath is the ffprobe executable in use.
func (m *Manager) FFprobePath() string { return m.currentHardware().ffprobe }

// Capability is the owner-visible transcoder health card: which colour and
// tone-map paths were probed, plus the latest graph failure.
type Capability struct {
	Reason              string   `json:"reason,omitempty"`
	Testing             bool     `json:"testing,omitempty"`
	Notice              string   `json:"notice,omitempty"`
	NoticeInformational bool     `json:"noticeInformational,omitempty"`
	PlaybackError       string   `json:"playbackError,omitempty"`
	FiltersProbed       bool     `json:"filtersProbed"`
	HardwareToneMap     *bool    `json:"hardwareToneMap,omitempty"`
	ToneMap             []string `json:"toneMap,omitempty"`
	Colour              []string `json:"colour,omitempty"`
}

func (st *hardwareState) vaapiHardwareToneMap() bool {
	return st != nil && st.hw.Name == AccelVAAPI && !st.hw.NoGPUTonemap && st.feat.vaapiToneMap != nil &&
		st.feat.vaapiToneMap(vaapiToneKey{source: rangeHDR10, encoder: "h264_vaapi"}) != ""
}

// Capability reports probed filters and any owner-visible limitation.
func (m *Manager) Capability() Capability {
	if m == nil {
		return Capability{}
	}
	m.mu.Lock()
	playback := m.graphErr
	m.mu.Unlock()
	st := m.currentHardware()
	testing := m.detecting.Load()
	var hwToneMap *bool
	if st.hw.Name != "" && st.hw.Name != AccelNone {
		avail := false
		switch st.hw.Name {
		case AccelVAAPI:
			avail = st.vaapiHardwareToneMap()
		case AccelVideoToolbox:
			avail = st.feat.hasFilter("tonemap_videotoolbox") || st.feat.hasFilter("scale_vt")
		case AccelNVENC:
			avail = st.feat.hasFilter("tonemap_cuda")
		case AccelQSV:
			if !st.hw.NoGPUTonemap && st.feat.qsvToneMap != nil {
				avail = st.feat.qsvToneMap.method(st.hw, st.feat, true) != qsvToneMapNone
			}
		case AccelAMF:
			avail = st.hw.AMFToneMap != ""
		}
		hwToneMap = &avail
	}
	paths := toneMapPaths(st.feat, st.hw)
	vaapiHDR := st.hw.Name == AccelVAAPI && hwToneMap != nil && *hwToneMap
	if vaapiHDR {
		paths = append(paths, "vaapi")
	}
	reason := ""
	if st.hw.Name == "" || st.hw.Name == AccelNone {
		reason = st.reason
	}
	return Capability{
		Reason:              reason,
		Testing:             testing,
		Notice:              m.limitationFor(st, vaapiHDR),
		NoticeInformational: m.videoEncodeBlocked(),
		PlaybackError:       playback,
		FiltersProbed:       st.feat.filtersProbed,
		HardwareToneMap:     hwToneMap,
		ToneMap:             paths,
		Colour:              colourPaths(st.feat),
	}
}

func (m *Manager) noteGraphError(err error) {
	if m == nil || err == nil {
		return
	}
	m.mu.Lock()
	changed := m.graphErr != err.Error()
	m.graphErr = err.Error()
	m.mu.Unlock()
	m.log.Warn("transcode graph unavailable", "err", err)
	if changed {
		m.notifyChange()
	}
}

const hardwareProbingSkipped = "Video encoding is disabled by operator policy. Hardware acceleration probing was skipped."

func (m *Manager) limitationFor(st *hardwareState, toneMapAvailableOrPending bool) string {
	if m == nil || st == nil {
		return ""
	}
	if m.videoEncodeBlocked() {
		return hardwareProbingSkipped
	}
	var parts []string
	if st.detectErr != "" && st.hw.Name != "" && st.hw.Name != AccelNone {
		parts = append(parts, st.detectErr)
	}
	if !st.feat.filtersProbed {
		detail := "FFmpeg's filter list could not be read, so optional filters such as zscale are treated as unavailable."
		if st.feat.probeDetail != "" {
			detail += " " + st.feat.probeDetail
		}
		parts = append(parts, detail)
	}
	if !toneMapAvailableOrPending && len(toneMapPaths(st.feat, st.hw)) == 0 && !qsvToneMapPendingCandidate(st.feat, st.hw) {
		parts = append(parts, toneMapUnavailableMessage())
	}
	if !st.feat.hasFilter("zscale") && !st.feat.hasFilter("colorspace") {
		parts = append(parts, colourUnavailableMessage())
	}
	return strings.Join(parts, " ")
}

func featureLine(f features) string {
	names := []string{"zscale", "colorspace", "scale", "libplacebo", "tonemap", "tonemapx", "tonemap_opencl", "tonemap_vaapi", "tonemap_videotoolbox", "scale_vt", "tonemap_cuda", "tonemap_d3d11", "scale_d3d11", "vpp_amf", "deinterlace_qsv", "bwdif_d3d11", "yadif_d3d11", "overlay_vaapi", "overlay_qsv", "overlay_vulkan", "overlay_d3d11"}
	parts := make([]string, len(names))
	for i, name := range names {
		bit := "0"
		if f.hasFilter(name) {
			bit = "1"
		}
		parts[i] = name + "=" + bit
	}
	return strings.Join(parts, " ")
}

func encoderLine(f features) string {
	names := []string{"libx264", "libx265", "h264_videotoolbox", "hevc_videotoolbox", "h264_nvenc", "hevc_nvenc", "h264_vaapi", "hevc_vaapi", "h264_qsv", "hevc_qsv", "h264_amf", "hevc_amf", "av1_amf"}
	var parts []string
	for _, name := range names {
		if f.hasEncoder(name) {
			parts = append(parts, name)
		}
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, ",")
}

func probeState(f features) string {
	if f.filtersProbed && f.probeDetail == "" {
		return "ok"
	}
	if f.probeDetail != "" {
		return f.probeDetail
	}
	return "filters unread"
}

// ToneMapsDolbyVisionProfile5 reports whether this ffmpeg can reshape a
// Dolby Vision profile 5 (IPTPQc2) picture through its RPU and tone-map it
// to SDR. Profile 5 has no HDR10 base, so without it a video conversion of
// such a source is refused.
func (m *Manager) ToneMapsDolbyVisionProfile5() bool {
	return m != nil && m.hardware().feat.hasFilter("tonemapx")
}

// HWAccel implements core.Transcoder using the current snapshot.
func (m *Manager) HWAccel() core.HWAccel {
	return cloneHWAccel(m.hardware().hw)
}

// CurrentHWAccel is the selected hardware as it stands, without waiting for
// a detection in progress: none until the first one has finished.
func (m *Manager) CurrentHWAccel() core.HWAccel {
	return cloneHWAccel(m.currentHardware().hw)
}

func cloneHWAccel(src core.HWAccel) core.HWAccel {
	hw := src
	hw.Encoders = append([]string(nil), src.Encoders...)
	if len(src.VAAPIQualityRC) > 0 {
		hw.VAAPIQualityRC = make(map[string]string, len(src.VAAPIQualityRC))
		for k, v := range src.VAAPIQualityRC {
			hw.VAAPIQualityRC[k] = v
		}
	}
	if len(src.VAAPIBitrateRC) > 0 {
		hw.VAAPIBitrateRC = make(map[string]string, len(src.VAAPIBitrateRC))
		for k, v := range src.VAAPIBitrateRC {
			hw.VAAPIBitrateRC[k] = v
		}
	}
	if len(src.QSVQualityModes) > 0 {
		hw.QSVQualityModes = make(map[string][]string, len(src.QSVQualityModes))
		for k, v := range src.QSVQualityModes {
			hw.QSVQualityModes[k] = append([]string(nil), v...)
		}
	}
	if len(src.QSVBitrateModes) > 0 {
		hw.QSVBitrateModes = make(map[string][]string, len(src.QSVBitrateModes))
		for k, v := range src.QSVBitrateModes {
			hw.QSVBitrateModes[k] = append([]string(nil), v...)
		}
	}
	return hw
}

// HardwareDevices returns the probed encoder inventory in preference order.
func (m *Manager) HardwareDevices() []core.HWAccel {
	var devices []core.HWAccel
	for _, st := range m.currentHardware().devices() {
		if st.hw.Name != "" && st.hw.Name != AccelNone {
			devices = append(devices, cloneHWAccel(st.hw))
		}
	}
	return devices
}

// UpdateConfig applies changed limits (MaxTranscodes, RemoteMaxBitrateKbps),
// schedules optional RTX runtime setup, and re-runs background FFmpeg/hardware
// detection when HWAccel, VAAPIDevice, FFmpegPath, or FFprobePath change.
// Running sessions keep the encoder state they started with.
func (m *Manager) UpdateConfig(cfg config.Transcode) {
	prevWorking := m.workingHardwareEncoder()
	m.throttleSeconds.Store(int64(cfg.ThrottleSeconds))
	m.mu.Lock()
	previous := m.cfg.RTXVideo
	reprobe := hwConfigChanged(m.cfg, cfg)
	m.cfg = cfg
	if m.rtxSetup != nil && previous != cfg.RTXVideo && !m.closed {
		m.rtxSetup.changedLocked()
	}
	scheduled := false
	if reprobe && !m.closed {
		if m.opts.hardwareCachePath != "" {
			m.invalidateHardwareFactsLocked()
		}
		scheduled = m.scheduleHWDetectLocked(false)
	}
	m.mu.Unlock()
	afterWorking, healthChanged := m.refreshHardwareHealth()
	if scheduled || healthChanged || prevWorking != afterWorking {
		m.notifyChange()
	}
}

// SetPauseRetention updates how long a paused session is kept before closing
// and the fallback write timeout for progressive HTTP streams. Zero or
// negative restores core.PausedSessionRetention.
func (m *Manager) SetPauseRetention(d time.Duration) {
	if m == nil {
		return
	}
	if d < 0 {
		d = 0
	}
	m.pauseRetention.Store(int64(d))
}

func (m *Manager) effectivePauseRetention() time.Duration {
	if m != nil {
		if d := time.Duration(m.pauseRetention.Load()); d > 0 {
			return d
		}
	}
	return core.PausedSessionRetention
}

func (m *Manager) now() time.Time {
	if m != nil && m.opts.now != nil {
		return m.opts.now()
	}
	return time.Now()
}

// Policy is the server-side decision input derived from config and
// hardware.
func (m *Manager) Policy() Policy {
	return m.policyFor(m.hardware())
}

func (m *Manager) policyFor(st *hardwareState) Policy {
	m.mu.Lock()
	remote := m.cfg.RemoteMaxBitrateKbps
	m.mu.Unlock()
	hevcHW := false
	if st != nil {
		for _, device := range st.devices() {
			for _, e := range device.hw.Encoders {
				if strings.HasPrefix(e, "hevc_") {
					hevcHW = true
				}
			}
		}
	}
	// libx265 is too slow for real-time 4K/1080p transcodes on most CPUs,
	// so only a hardware HEVC encoder makes HEVC (and kept HDR) a target.
	return Policy{
		RemoteMaxBitrateKbps:  remote,
		HEVCEncoder:           hevcHW,
		HEVCHardware:          hevcHW,
		DolbyVisionConversion: st != nil && st.doviTool != "",
	}
}

// VideoTranscodingOff reports whether video re-encoding is disabled for movies
// and shows, or there is no usable local video encoder.
func (m *Manager) VideoTranscodingOff() bool {
	return m.videoTranscodingOffFor(m.currentHardware())
}

func (m *Manager) videoTranscodingOffFor(st *hardwareState) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cfg.VideoTranscodingOff() || m.cfg.VideoEncodeBlocked() || (st != nil && st.videoEncoderUnavailable)
}

// Probe implements core.Transcoder.
func (m *Manager) Probe(ctx context.Context, inputURL string) (*core.MediaInfo, error) {
	start := time.Now()
	info, err := probe(ctx, m.runner, m.currentHardware().ffprobe, inputURL)
	if err != nil {
		return nil, err
	}
	m.log.Debug("probed", "input", inputURL, "took", time.Since(start).Round(time.Millisecond),
		"container", info.Container, "duration", info.Duration, "streams", len(info.Streams))
	return info, nil
}

func (m *Manager) videoEncodeBlocked() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cfg.VideoEncodeBlocked()
}

func videoOffForRequest(cfg config.Transcode, req core.HLSRequest) bool {
	return cfg.VideoEncodeBlocked() || (!req.LiveInput && (req.NoVideoTranscode || cfg.VideoTranscodingOff()))
}

// Decide implements core.Transcoder.
func (m *Manager) Decide(info core.MediaInfo, caps core.ClientCaps, opts core.DecideOptions) core.Decision {
	return m.decideFor(m.hardware(), info, caps, opts)
}

func (m *Manager) decideFor(st *hardwareState, info core.MediaInfo, caps core.ClientCaps, opts core.DecideOptions) core.Decision {
	if st == nil {
		st = m.hardware()
	}
	if m.videoEncodeBlocked() {
		caps.NoVideoTranscode = true
	}
	pol := m.policyFor(st)
	d := Decide(info, caps, opts, pol)
	sdrCodec := ""
	if fallback, ok := m.vaapiHDRFallback(st, info, caps, opts, pol, d); ok {
		d, sdrCodec = fallback, fallback.VideoCodec
	} else if opts.BudgetedDolbyVisionEncode && d.EncodesVideo(info) && d.VideoCodec == "hevc" &&
		!d.ToneMap && keepsHDR(info.Video()) && !hasBudgetedMain10Encoder(st, info, d) {
		// Generic HEVC capability includes eight-bit hardware. Check the
		// Main10 route with the bitrate control required by adaptive HLS.
		caps.HDR10 = false
		d = Decide(info, caps, opts, pol)
	}
	uncapped := d
	capacityLimited, calibrationPending := false, false
	for range 3 {
		route := d
		if caps.StartupAVC && d.VideoCodec == "h264" {
			// The broker sets the negotiated level after choosing a height.
			// Use the encoder that will actually run for the capacity check.
			route.StartupAVC, route.H264Level = true, 1
		}
		capH, pending := toneMapHeightCap(st, info, route)
		if capH <= 0 || (opts.ToneMapMaxHeight > 0 && opts.ToneMapMaxHeight <= capH) {
			break
		}
		opts.ToneMapMaxHeight = capH
		d = decide(info, caps, opts, pol, sdrCodec)
		capacityLimited = capacityLimited || !pending
		calibrationPending = calibrationPending || pending
	}
	switch {
	case d.ToneMap && capacityLimited:
		d.ReasonCode = ReasonEncoderToneMapCapacity
		d.Reason = strings.Replace(d.Reason, clientToneMapLimitReason, "tone-map output limited by server encoder capacity", 1)
	case d.ToneMap && calibrationPending:
		d.ReasonCode = ReasonEncoderToneMapCalibrationPending
		d.Reason = strings.Replace(d.Reason, clientToneMapLimitReason, "tone-map speed at higher quality has not been confirmed yet", 1)
	}
	if d.ToneMap && calibrationPending && uncapped.VideoCodec == d.VideoCodec && uncapped.MaxHeight > d.MaxHeight {
		d.ToneMapCalibrationMaxHeight = uncapped.MaxHeight
	}
	return m.enhanceDecision(info, caps, opts, d, pol)
}

func hasBudgetedMain10Encoder(st *hardwareState, info core.MediaInfo, d core.Decision) bool {
	for _, device := range st.devices() {
		spec := runSpec{Info: info, Decision: d, Accel: device.hw, Features: device.feat, AdaptiveHLS: true}
		if _, hardware := spec.videoEncoder(); hardware {
			return true
		}
	}
	return false
}

var unsafeID = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// encodingLocked counts the sessions other than except that are running an
// encoder: transcodes, and copy sessions while their fast-start ramp, a
// governor clamp or a lower rung is being encoded. All encoders sharing a
// non-empty multiviewGroup share one slot. Caller holds m.mu.
func (m *Manager) encodingLocked(except string) int {
	n := 0
	var groups map[string]struct{}
	addGroup := func(g string) {
		if groups == nil {
			groups = make(map[string]struct{})
		}
		if _, seen := groups[g]; !seen {
			groups[g] = struct{}{}
			n++
		}
	}
	countedHolders := 0
	for _, h := range m.slotHolders {
		if h.released || h.priority == SlotLivePrep {
			continue
		}
		countedHolders++
		if h.multiviewGroup != "" {
			addGroup(h.multiviewGroup)
			continue
		}
		n++
	}
	if m.downloadEncodes > countedHolders {
		n += m.downloadEncodes - countedHolders
	}
	for life := range m.encoders {
		if current := m.sessions[except]; except != "" && current != nil && current.encoder == life {
			continue // planning a replacement; admission still requires old Close
		}
		if life.encoding.Load() || life.runs.Load() > 0 {
			if life.multiviewGroup != "" {
				addGroup(life.multiviewGroup)
				continue
			}
			n++
		}
	}
	return n
}

func (m *Manager) groupEncodingCountLocked(group string) int {
	if group == "" {
		return 0
	}
	n := 0
	for _, h := range m.slotHolders {
		if !h.released && h.priority != SlotLivePrep && h.multiviewGroup == group {
			n++
		}
	}
	for life := range m.encoders {
		if life.multiviewGroup == group && (life.encoding.Load() || life.runs.Load() > 0) {
			n++
		}
	}
	return n
}

func (m *Manager) transcodeFullLocked(group, except string) bool {
	if group != "" {
		inGroup := m.groupEncodingCountLocked(group)
		if inGroup >= maxMultiviewGroupEncoders {
			return true
		}
		if inGroup > 0 {
			return false
		}
	}
	limit := m.encoderLimitLocked()
	return limit > 0 && m.encodingLocked(except) >= limit
}

func validArchiveInput(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "http" && u.Hostname() == "127.0.0.1" && u.Port() != "" && u.User == nil
}

// StartHLS implements core.Transcoder. A replacement cannot begin until the
// prior exact session has completed its process and directory cleanup.
func (m *Manager) StartHLS(ctx context.Context, req core.HLSRequest) (core.HLSSession, error) {
	req.Info = core.CloneMediaInfo(req.Info)
	req.RecoveryStart = core.CloneRecoveryStart(req.RecoveryStart)
	if req.Resume != nil {
		resume := *req.Resume
		req.Resume = &resume
	}
	life, err := m.reservePlaybackEncoder(ctx)
	if err != nil {
		return nil, err
	}
	return m.startHLS(ctx, req, life, req.SessionID)
}

func (m *Manager) startHLS(ctx context.Context, req core.HLSRequest, life *encoderLifetime, hardwareSession string, warmAt ...int) (result core.HLSSession, resultErr error) {
	setupStarted := time.Now()
	defer life.finishWork()
	defer func() {
		if result == nil {
			life.seal()
		}
	}()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !ValidDistributedRamp(req) {
		return nil, errors.New("transcode: invalid authored ramp")
	}
	// No trusted immutable AAC index/provider is wired yet. Reject before any
	// source preflight or encoder invocation; never infer an AU cursor.
	if req.RecoveryStart != nil {
		return nil, ErrRecoveryUnsupported
	}
	hw := m.hardware()
	var slateData []byte
	if len(req.SlateText) > 0 {
		var err error
		slateData, err = m.slateFor(ctx, hw.ffmpeg, req.Info, req.SlateText)
		if err != nil {
			return nil, err
		}
		req.InputURL = "generated-slate.mp4"
	}
	if req.InputURL == "" {
		return nil, errors.New("transcode: StartHLS: empty input URL")
	}
	if req.ArchiveInput && !validArchiveInput(req.InputURL) {
		return nil, core.ErrEncoderInputUnverified
	}
	if req.OpenArchiveRange != nil && (!req.ArchiveInput || req.LiveInput || req.Info.Duration <= 0) {
		return nil, core.ErrEncoderInputUnverified
	}
	if req.InputLease != nil && req.LiveInput {
		// Scoped VOD inputs cannot expand a playlist into provider requests
		// carrying the private header. Ordinary live input remains unchanged.
		return nil, core.ErrEncoderInputUnverified
	}
	inputHeaders, headerErr := validatedInputHeaders(req.InputHeaders)
	if headerErr != nil {
		return nil, headerErr
	}
	proto := req.Protocol
	switch proto {
	case "":
		proto = core.ProtocolHLS
	case core.ProtocolHLS, core.ProtocolDASH, core.ProtocolHTTP:
	default:
		return nil, fmt.Errorf("transcode: StartHLS: unknown protocol %q", req.Protocol)
	}
	d := req.Decision
	switch d.Kind {
	case core.DecisionRemux, core.DecisionTranscode:
	case core.DecisionDirectPlay:
		// Asked to stream something directly playable: remux it.
		d.Kind = core.DecisionRemux
		d.VideoCopy, d.AudioCopy = !req.Info.AudioOnly(), true
		d.Container = ""
	case "":
		return nil, errors.New("transcode: StartHLS: decision required")
	default:
		return nil, fmt.Errorf("transcode: StartHLS: unknown decision kind %q", d.Kind)
	}
	if d.ConvertDolbyVision && (!d.VideoCopy || proto != core.ProtocolHLS || d.Container != ContainerFMP4 || hw.doviTool == "") {
		d.StripDolbyVision = d.VideoCopy
		d.ConvertDolbyVision = false
	}
	if proto == core.ProtocolDASH {
		d = dashDecision(req.Info, d)
	}
	m.mu.Lock()
	videoOff := videoOffForRequest(m.cfg, req)
	m.mu.Unlock()
	if videoOff && d.EncodesVideo(req.Info) {
		return nil, ErrVideoTranscodingDisabled
	}
	v := req.Info.Video()
	// Profile 5 has no HDR10 fallback. Refuse when this ffmpeg cannot reshape
	// IPTPQc2 through the RPU, rather than delivering a green/purple encode.
	if v != nil && v.DolbyVision && v.DolbyVisionProfile == 5 && !d.VideoCopy && !hw.feat.hasFilter("tonemapx") {
		return nil, errors.New("transcode: DoVi (Profile 5) color space is not supported")
	}
	// A transient HDR to SDR capacity check is advisory until segmented
	// VOD has tried other devices, sizes and the software encoder.
	deferToneCapacity := !req.LiveInput && proto != core.ProtocolHTTP && !enhancementSelected(d)
	if err := m.admitReplacementDecisionFor(hw, req.Info, d, hardwareSession); err != nil &&
		!(deferToneCapacity && errors.Is(err, ErrVAAPIToneCapacity)) {
		var graphErr *GraphError
		if errors.As(err, &graphErr) {
			m.noteGraphError(err)
		}
		return nil, err
	}
	if v == nil {
		d.VideoCopy = false
	}
	if d.VideoCopy && v != nil && d.VideoCodec == "" {
		d.VideoCodec = v.Codec
	}
	if d.AudioStream < 0 {
		if a := pickAudio(req.Info, -1); a != nil {
			d.AudioStream = a.Index
		}
	}
	if a := findStream(req.Info, d.AudioStream, "audio"); a != nil && d.AudioCopy && d.AudioCodec == "" {
		d.AudioCodec = a.Codec
	}
	if proto == core.ProtocolHTTP {
		if v != nil {
			d.Container = httpVideoContainer(d.Container)
		} else if c := normalizeHTTPAudioContainer(d.Container); c != "" {
			d.Container = c
		} else {
			d.Container = defaultHTTPAudioContainer(d.AudioCodec)
		}
		if d.Container == ContainerMatroska {
			if a := findStream(req.Info, d.AudioStream, "audio"); a != nil && d.AudioCopy && strings.EqualFold(a.Codec, "aac") {
				// ADTS AAC cannot be copied into a piped Matroska header.
				d.AudioCopy = false
				d.AudioCodec = "aac"
			}
		}
		req.Decision = d
		req.Protocol = proto
		return m.startHTTPWithHW(ctx, req, life, hw)
	}
	if proto == core.ProtocolDASH {
		d.Container = ContainerFMP4
	} else if d.Container != ContainerFMP4 && d.Container != ContainerMPEGTS && d.Container != ContainerMatroska {
		d.Container = segmentContainer(d.VideoCodec, d.AudioCodec)
	}
	d = segmentableAudio(req.Info, d)
	m.mu.Lock()
	videoOff = videoOffForRequest(m.cfg, req) || stereoVideo(req.Info)
	rtxConfig, _ := normalizedRTX(m.cfg.RTXVideo)
	adapt := adaptiveFromConfig(m.cfg)
	if req.Ramp.Version != 0 {
		adapt.FastStart = req.Ramp.Segments > 0
		adapt.RampSegs, adapt.RampDur = req.Ramp.Segments, req.Ramp.Duration
	}
	if req.ArchiveInput {
		// A sequential range should run to completion without a mode change
		// or additional preflight readers on its provider connection.
		adapt.FastStart, adapt.Governor, adapt.Ladder, adapt.LadderUnderCopy = false, false, false, false
	}
	if videoOff {
		// Video transcoding is off for movies and shows: never start encoded
		// fast-start ramps, governor clamps or lower-bitrate encode rungs.
		adapt.FastStart, adapt.Governor, adapt.Ladder, adapt.LadderUnderCopy = false, false, false, false
	}
	if d.ConvertDolbyVision {
		// Keep the base rendition on one Dolby Vision configuration. An
		// encoded opening or bitrate clamp would deliver HDR10 under it.
		adapt.FastStart, adapt.Governor = false, false
	}
	if enhancementSelected(d) {
		// Native VSR keeps a steady clock. Lower rungs use ordinary FFmpeg
		// on that same clock; never change the timeline on a VSR fallback.
		adapt.FastStart = false
	}
	if stereoVideo(req.Info) {
		req.AdaptiveEncodeTop = false
	}
	atCap := m.transcodeFullLocked(req.MultiviewGroup, req.SessionID) || m.slotViewers.Len() > 0
	m.mu.Unlock()
	id := req.SessionID
	if id == "" {
		id = randomHex(12)
	}

	if hardwareSession == "" {
		hardwareSession = id
	}

	if req.InputLease != nil {
		if err := life.installInput(req.InputLease); err != nil {
			return nil, err
		}
	}
	previous, replacing := req.PreviousHLS.(*Session)
	if replacing {
		if previous.m != m || previous.id != id || !req.LazyStart || proto != core.ProtocolHLS || len(warmAt) > 0 {
			return nil, errors.New("transcode: invalid staged HLS seek")
		}
	} else if err := m.claimEncoderID(ctx, id, life); err != nil {
		return nil, err
	}
	// Playback already reads SeekHead/Cues through its metadata range reader.
	// Join that exact input's bounded index task before committing an MKV
	// copy timeline when the admission snapshot has no Cues. The input returns
	// already-landed Cues immediately, and indexed starts need no packet scan.
	var keyframeIndexWait time.Duration
	waitedForMKVIndex := false
	if input, ok := req.InputLease.(core.IndexedEncoderInput); ok && d.Container == ContainerMatroska &&
		d.VideoCopy && !req.LiveInput && !req.ArchiveInput && req.Resume == nil && len(req.Info.Keyframes) == 0 {
		waitedForMKVIndex = true
		wait := inputKeyframeWait
		if d.AndroidMatroskaHLS && proto == core.ProtocolHLS && req.Info.Duration > 0 && req.StartOffset <= 0 && req.FirstSegmentAt == 0 {
			// A longer join here can replace a measured EVENT opening with
			// the full indexed playlist before the first media request.
			wait = androidMatroskaIndexWait
		}
		indexCtx, cancel := context.WithTimeout(ctx, wait)
		waitStarted := time.Now()
		req.Info.Keyframes = input.AwaitInputKeyframes(indexCtx, req.InputURL)
		keyframeIndexWait = time.Since(waitStarted)
		cancel()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	var replayProbe replayOpeningProbe
	var completedReplay bool
	if req.ReplaySource != "" && v != nil && d.VideoCopy && proto == core.ProtocolHLS &&
		d.Container == ContainerMPEGTS && req.StartOffset <= 0 && req.FirstSegmentAt == 0 &&
		req.Resume == nil && req.RecoveryStart == nil && !req.AdaptiveHLS && !req.LiveInput &&
		!req.ArchiveInput && len(warmAt) == 0 && len(slateData) == 0 {
		replayProbe, completedReplay = m.replayOpenings.lookupProbe(replayProbeKey{req.ReplaySource, v.Index, req.Info.Duration})
	}
	healTimestamps := false
	var damageProbeTime, copyOriginProbeTime, packetSampleTime time.Duration
	// A retained opening proved that this source revision and video stream
	// produced usable copied output. The damage probe is about that input,
	// independent of the audio and other delivery settings.
	if !completedReplay && !req.ArchiveInput && !videoOff && !(req.LazyStart && req.QualityRungs) && !atCap && proto == core.ProtocolHLS && (d.Container == ContainerMPEGTS || d.Container == ContainerFMP4) {
		probeStarted := time.Now()
		damaged, heal := m.copyDamageFor(ctx, hw.ffmpeg, req, d, life)
		damageProbeTime = time.Since(probeStarted)
		if damaged {
			replayProbe = replayOpeningProbe{}
			healTimestamps = heal
			d.Kind, d.VideoCopy, d.VideoCodec = core.DecisionTranscode, false, "h264"
			d.ConvertDolbyVision = false
			if heal {
				d.Reason += "; sampled timestamp discontinuity; healing video clock"
			} else {
				d.Reason += "; sampled video corruption; encoding video"
			}
			m.log.Warn("sampled video damage; encoding video", "session", req.SessionID, "healTimestamps", heal)
		}
	}
	if atCap && d.VideoCopy {
		// The encoder cap is reached. A copy session still plays, but
		// plainly: no encoded fast-start ramp, no governor clamps and no
		// lower rungs, each of which would run an encoder past the cap.
		adapt.FastStart, adapt.Governor, adapt.Ladder = false, false, false
		m.log.Debug("transcode cap reached: copy session without encoded ramp, governor or ladder", "session", req.SessionID)
	}
	if ValidCopyTimeline(req) {
		adapt.FastStart, adapt.Governor, adapt.Ladder = false, false, false
	}
	req.AdaptiveHLS = req.AdaptiveHLS && proto == core.ProtocolHLS && !req.LiveInput && v != nil
	if req.AdaptiveHLS {
		req.LazyStart, req.Continuous = true, true
		adapt.FastStart, adapt.Governor = false, false
	}
	if req.QualityRungs && !videoOff {
		adapt.Ladder, adapt.LadderUnderCopy = true, true
	}
	capacity := ladderCapacity{manager: m, hardware: hw, request: req, protocol: proto, session: hardwareSession}
	automaticLadder := req.VelaRungSwitch && req.AdaptiveHLS
	checkLadderSpeed := proto == core.ProtocolHLS && !req.LiveInput && !req.ArchiveInput
	var ladderCapReason string
	fixedSlowBase := false
	if automaticLadder && checkLadderSpeed {
		if req.Resume != nil || req.RecoveryStart != nil || req.QualityPinned {
			ladderCapReason = capacity.rejection(d)
			fixedSlowBase = ladderCapReason != ""
		} else {
			d, ladderCapReason = capacity.capBase(d)
			if d.ToneMapCalibrationMaxHeight > d.MaxHeight {
				upper := d
				upper.MaxHeight = d.ToneMapCalibrationMaxHeight
				if reason := capacity.rejection(upper); reason != "" {
					// A later calibration may qualify this size for a new
					// session. Keep the current base at its admitted size.
					d.ToneMapCalibrationMaxHeight = 0
					if ladderCapReason == "" {
						ladderCapReason = reason
					}
				}
			}
		}
	}
	var basePeak int
	if req.AdaptiveHLS && req.AdaptiveMaxKbps > 0 && d.EncodesVideo(req.Info) {
		audio := decisionAudioKbps(req.Info, d)
		video := qualityPeakVideoKbps(req.AdaptiveMaxKbps, audio)
		if video >= minRungVideoKbps {
			d.BitrateKbps = min(decisionTotalKbps(req.Info, d), video+audio)
			basePeak = req.AdaptiveMaxKbps
		}
	}
	adapt.LadderSDRHEVC = m.useSDRHEVCLadderFor(hw, req, proto, d)
	rungs := buildRungs(req.Info, d, adapt)
	if basePeak > 0 {
		rungs[0].peakKbps = min(rungs[0].peakKbps, basePeak)
	}
	if req.QualityRungs && !videoOff {
		rungs = rungs[:1]
		for _, variant := range req.QualityVariants {
			if req.AdaptiveHLS {
				variant = adaptiveQualityVariant(req.Info, d.Container, variant)
			}
			rungs = append(rungs, qualityRung(req.Info, variant))
		}
	}
	if req.QualityRungs && !videoOff {
		allowed := rungs[:1]
		for _, rung := range rungs[1:] {
			for _, id := range req.QualityRungIDs {
				if rung.id == id {
					allowed = append(allowed, rung)
					break
				}
			}
		}
		rungs = allowed
	}
	if req.LadderVideoCodecs != nil {
		allowed := rungs[:1]
		for _, rung := range rungs[1:] {
			for _, codec := range req.LadderVideoCodecs {
				if rung.decision.VideoCodec == codec {
					allowed = append(allowed, rung)
					break
				}
			}
		}
		rungs = allowed
	}
	if checkLadderSpeed && (automaticLadder || req.SDRFallbackRungID != "") {
		kept := rungs[:1]
		for _, rung := range rungs[1:] {
			if automaticLadder || rung.id == req.SDRFallbackRungID {
				reason := capacity.rejection(rung.decision)
				if reason != "" {
					if ladderCapReason == "" {
						ladderCapReason = reason
					}
					if !req.QualityRungs {
						continue
					}
					// Keep the explicit quality available without offering it
					// as a switching target on this session's master.
					rung.outsideRealtimeLadder = true
				}
			}
			if fixedSlowBase && req.QualityRungs {
				rung.outsideRealtimeLadder = true
			}
			if !fixedSlowBase || req.QualityRungs {
				kept = append(kept, rung)
			}
		}
		rungs = kept
	}
	if req.AdaptiveHLS {
		for i := range rungs {
			encoder, _ := (runSpec{Info: req.Info, Decision: rungs[i].decision, Accel: hw.hw, Features: hw.feat, AdaptiveHLS: true}).videoEncoder()
			rung := &rungs[i]
			if i == 0 && !req.QualityPinned && !d.StartupAVC && d.ToneMapCalibrationMaxHeight > d.MaxHeight &&
				proto == core.ProtocolHLS && (d.Container == ContainerFMP4 || d.Container == ContainerMPEGTS && !req.StableTSOpening) {
				width, height := rung.width, rung.height
				target := d
				target.MaxHeight = d.ToneMapCalibrationMaxHeight
				rung.width, rung.height = decisionOutputSize(v, target)
				setAdaptiveRungCodecs(req.Info, rung, v, encoder, true)
				rung.width, rung.height = width, height
			} else {
				setAdaptiveRungCodecs(req.Info, rung, v, encoder, true)
			}
		}
		d = rungs[0].decision
	} else if req.SDRFallbackRungID != "" && v != nil {
		// The SDR alternative pins its level so its CODECS are the encoder's.
		for i := 1; i < len(rungs); i++ {
			if rungs[i].id == req.SDRFallbackRungID && !rungs[i].decision.VideoCopy {
				encoder, _ := (runSpec{Info: req.Info, Decision: rungs[i].decision, Accel: hw.hw, Features: hw.feat}).videoEncoder()
				setAdaptiveRungCodecs(req.Info, &rungs[i], v, encoder, false)
			}
		}
	}
	if proto == core.ProtocolHLS && d.Container == ContainerMatroska && len(rungs) > 1 {
		// Plex's native player probes every rendition's initialization and
		// early segments concurrently. These rungs share one encoder, so
		// those probes would repeatedly stop the active run. Advertise the
		// selected quality alone until rungs can produce independently.
		// Explicit Plex quality changes still start a separate decision.
		rungs = rungs[:1]
	}

	if proto == core.ProtocolDASH && len(rungs) > 1 && findStream(req.Info, d.AudioStream, "audio") == nil {
		// Ladder track IDs reserve track 1 for audio.
		rungs = rungs[:1]
	}

	if proto == core.ProtocolDASH {
		// TV apps expect PMS's single video track. All other DASH clients may
		// switch only within one codec family; copy HEVC + AVC is invalid.
		if req.PMSDASH || (req.DASHOriginalQuality && d.VideoCopy) {
			// On an original-quality request a browser's initial ABR probe
			// can select an encode before trying the negotiated copy.
			rungs = rungs[:1]
		} else {
			for _, rung := range rungs[1:] {
				if dashCodecFamily(rung.codecs) != dashCodecFamily(rungs[0].codecs) {
					rungs = rungs[:1]
					break
				}
			}
		}
	}

	segDur := req.SegmentDuration
	if segDur <= 0 {
		segDur = DefaultSegmentDuration
		if proto == core.ProtocolDASH {
			segDur = DefaultDASHSegmentDuration
			// A copy primary may advertise encoded lower rungs. They share
			// the primary's clock, so give the whole ladder the short grid.
			// Copy GOPs spanning slots keep using the existing aliases.
			if d.EncodesVideo(req.Info) || len(rungs) > 1 {
				segDur = encodedDASHSegmentDuration
			}
		}
	}
	if proto == core.ProtocolDASH && req.PMSDASH {
		segDur = DefaultDASHSegmentDuration
	}
	if req.Resume != nil {
		n := req.Resume.FirstSegment
		if n < 0 || n > 10000000 || req.Resume.Generation == 0 || req.LiveInput || req.StartOffset != 0 || proto != core.ProtocolHLS || (!d.EncodesVideo(req.Info) && !ValidCopyTimeline(req)) || (d.Container != ContainerMPEGTS && d.Container != ContainerFMP4) || time.Duration(n) > time.Duration(1<<63-1)/segDur {
			return nil, errors.New("transcode: unsupported authored-timeline resume request")
		}
	}
	offset := req.StartOffset
	if offset < 0 {
		offset = 0
	}
	if req.Info.Duration > 0 && offset >= req.Info.Duration {
		offset = req.Info.Duration - segDur
		if offset < 0 {
			offset = 0
		}
	}

	requestedOffset := offset
	coldOpening := req.Decision.ColdSourceOpening && req.AdaptiveHLS && req.Continuous && offset == 0 &&
		req.FirstSegmentAt == 0 && req.Resume == nil && req.RecoveryStart == nil &&
		req.SegmentDuration <= 0 && req.Ramp.Version == 0 && d.EncodesVideo(req.Info) &&
		d.Container == ContainerFMP4 && !enhancementSelected(d)
	// Continuous clients rebase their first video presentation packet to zero.
	// Resolve the true copy origin before authoring the playlist and audio cut.
	copyOverCap := req.AdaptiveHLS && req.AdaptiveEncodeTop && d.VideoCopy && req.AdaptiveMaxKbps > 0 &&
		max(rungs[0].peakKbps, HLSCopyPeakKbps(req.Info, segDur)) > req.AdaptiveMaxKbps
	copyOrigin := !copyOverCap && req.Continuous && req.Info.Duration > 0 && proto == core.ProtocolHLS && d.VideoCopy && v != nil && !req.LiveInput && len(slateData) == 0 && req.Resume == nil && req.FirstSegmentAt == 0 && !enhancementSelected(d)
	var copyStart copyOpening
	if copyOrigin {
		scope, err := encoderScopeHeaders(req.InputLease, req.InputURL)
		if err != nil {
			return nil, err
		}
		if replayProbe.origin != nil {
			copyStart = *replayProbe.origin
		} else if indexed, ok := indexedCopyOrigin(req.Info, offset); ok && !(req.AdaptiveHLS && req.AdaptiveUnavailable == "") {
			copyStart = indexed
		} else {
			probeStarted := time.Now()
			copyStart, err = m.continuousCopyOriginFor(ctx, hw.ffprobe, runSpec{Input: req.InputURL, InputHeaders: inputHeaders, InputScopeHeaders: scope, Info: req.Info, Start: offset, AdaptiveHLS: req.AdaptiveHLS}, life)
			copyOriginProbeTime = time.Since(probeStarted)
			if err != nil {
				// Keep the requested clock and ordinary keyframe seek
				// when the bounded probe cannot prove a copy origin.
				m.log.Debug("copy presentation origin unavailable; using requested start", "session", req.SessionID, "err", err)
				copyOrigin = false
			} else if replayProbe.key.source != "" {
				replayProbe.origin = &copyStart
			}
		}
		if copyOrigin {
			offset = copyStart.origin
		}
	}

	var copySample copyPacketSample
	sampledCopy := req.AdaptiveEncodeTop && req.AdaptiveHLS && req.AdaptiveUnavailable == "" && d.VideoCopy &&
		copyStart.closed && len(req.Info.Keyframes) == 0 && !req.ArchiveInput && offset <= 100*time.Millisecond
	if sampledCopy && copySampleCannotFinish(req.Info, offset, m.copySampleBudget()) {
		// Only a complete sample authorizes a copied variant, and a sample
		// whose bytes cannot arrive within its bound returns nothing: skip
		// the wait. Adaptive HLS has neither a TS ramp nor a shortened
		// opening that could use a partial sample.
		m.log.Debug("copy packet sample skipped: budget exceeds what its bound can read", "session", req.SessionID)
	} else if sampledCopy {
		// A bounded sample can prove a short source without container index
		// metadata. A partial read must never authorize a copied variant.
		probeStarted := time.Now()
		copySample = m.sampleCopyIndexFor(ctx, hw.ffprobe, req, offset, life)
		packetSampleTime = time.Since(probeStarted)
		if copySample.complete {
			req.Info.Keyframes = copySample.points
			req.Info.KeyframesSource = ""
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	var copyFallback rung
	copyFallbackOffset, fallbackOrigin, fallbackStart := offset, copyOrigin, copyStart
	if req.VelaOpening == nil && req.AdaptiveEncodeTop && req.AdaptiveHLS && req.AdaptiveUnavailable == "" && d.VideoCopy &&
		(!copyStart.closed || !adaptiveCopyIndex(req.Info, offset, copyStart.next, segDur)) {
		if top := adaptiveEncodedTop(req.Info, rungs, req.AdaptiveMaxKbps); top > 0 {
			// Standalone copy can use its own clock if the switching set
			// cannot start. Keep negotiated caps and authored seeks intact.
			if !copyOverCap && req.Resume == nil {
				copyFallback = rungs[0]
			}
			// The explicit quality rungs keep their own IDs.
			rungs[0] = rungs[top]
			rungs[0].id = "base"
			d = rungs[0].decision
			offset, copyOrigin, copyStart = requestedOffset, false, copyOpening{}
		}
	}

	if policy := req.VelaOpening; policy != nil && req.AdaptiveHLS && !req.QualityPinned {
		if rungs[0].decision.VideoCopy {
			rungs[0].peakKbps = VerifiedCopyPeakKbps(req.Info, segDur)
			if a := findStream(req.Info, d.AudioStream, "audio"); a != nil && !d.AudioCopy {
				rungs[0].peakKbps += max(0, decisionAudioKbps(req.Info, d)-copiedAudioKbps(a))
			}
			if req.AdaptiveMaxKbps > 0 && rungs[0].peakKbps > req.AdaptiveMaxKbps {
				rungs[0].outsideRealtimeLadder = true
			}
		}
		top := velaOpeningBase(rungs, policy)
		if top < 0 {
			return nil, core.ErrNotAvailable
		}
		if top > 0 {
			selected := rungs[top]
			selected.id = "base"
			previous := rungs[0]
			rungs = append(rungs[:top], rungs[top+1:]...)
			rungs[0], d = selected, selected.decision
			if !previous.decision.VideoCopy && !previous.outsideRealtimeLadder {
				previous.id = "source-size"
				rungs = append(rungs, previous)
			}
			offset, copyOrigin, copyStart = requestedOffset, false, copyOpening{}
		}
		// The contract's peak and decoder checks apply to the opening even
		// if continuation admission falls back to another encoder.
		basePeak = rungs[0].peakKbps
		copyFallback = rung{}
	}

	continuationSpec := runSpec{hardwareOwner: hardwareOwner{m, hardwareSession}, Info: req.Info, Decision: d, Start: offset, AdaptiveHLS: req.AdaptiveHLS, Protocol: proto}
	continuationSpec.tryUnmeasuredSoftware = req.TryUnmeasuredSoftware
	encodeVOD := !req.LiveInput && d.EncodesVideo(req.Info) && !enhancementSelected(d)
	managedContinuation := encodeVOD && m.managesContinuation(hw, continuationSpec)
	autoQuality := !req.QualityPinned && !req.ArchiveInput && req.Resume == nil && req.RecoveryStart == nil
	canUseCopy := copyFallback.decision.VideoCopy
	// Try the desired encoded rendition first. A compatible copy takes
	// precedence over reducing the picture size when that encode fails.
	smaller := autoQuality && !canUseCopy
	// The opening must honor the negotiated H.264 format. Without a speed
	// sample, let the ordinary software route encode it immediately.
	allowUnmeasuredH264Opening := encodeVOD && !managedContinuation && proto == core.ProtocolHLS &&
		!req.AdaptiveHLS && !req.ArchiveInput && req.Resume == nil && req.RecoveryStart == nil &&
		d.VideoCodec == "h264" && d.H264Level > 0
	var continuation *hardwareReservation
	var qualityReason string
	var guardedHDRDownscale bool
	if encodeVOD {
		picked := continuationSpec
		var err error
		if canUseCopy && atCap {
			err = ErrTooManyTranscodes
		} else if managedContinuation {
			_, picked, err = m.reserveContinuation(ctx, hw, continuationSpec, nil, id, smaller, req.QualityPinned, func(spec *runSpec, _ *hardwareState) {
				m.guardDecode(spec, req.ReleaseID)
			})
		} else {
			picked.Accel, picked.Features = core.HWAccel{Name: AccelNone}, hw.feat
		}
		if err == nil {
			_, hardware := picked.videoEncoder()
			if canUseCopy && hardware {
				speed := m.measuredEncodeSpeed(picked, continuationCommand(picked))
				if speed > 0 && speed < 1 {
					picked.hardwareReservation.release()
					err = errEncodeTooSlow
				}
			} else if canUseCopy && (!exactSoftwareCodec(picked) || graphFailure(picked) != nil) {
				err = errNoContinuation
			}
		}
		if _, hardware := picked.videoEncoder(); err == nil && !hardware {
			speed := m.measuredEncodeSpeed(picked, continuationCommand(picked))
			if !allowUnmeasuredH264Opening || speed != 0 {
				fits := softwareEncodeFits(picked, speed)
				if smaller && (!managedContinuation || !fits) {
					picked, err = m.autoSoftwareQuality(picked, false)
				} else if !fits {
					err = softwarePlaybackRefusal(picked, speed)
				}
			}
		}
		if canUseCopy && (errors.Is(err, errNoContinuation) || errors.Is(err, errEncodeTooSlow) || errors.Is(err, ErrTooManyTranscodes)) {
			m.log.Info("Using video copy on the same release after encode admission", "session", id, "err", err)
			d, rungs[0] = copyFallback.decision, copyFallback
			offset, copyOrigin, copyStart = copyFallbackOffset, fallbackOrigin, fallbackStart
			managedContinuation, allowUnmeasuredH264Opening = false, false
			err = nil
			picked = runSpec{Info: req.Info, Decision: d}
		}
		if err != nil {
			if errors.Is(err, errNoContinuation) || errors.Is(err, errEncodeTooSlow) {
				m.log.Info("Encoder could not start playback", "session", id, "qualityPinned", req.QualityPinned, "reason", err)
				if m.opts.onEncoder != nil {
					m.opts.onEncoder(id, false, err.Error())
				}
			}
			return nil, err
		}
		continuation = picked.hardwareReservation
		defer func() { continuation.release() }()
		if picked.Decision.MaxHeight != d.MaxHeight {
			d = picked.Decision
			rungs[0] = buildRungs(req.Info, d, adaptiveSettings{})[0]
			if basePeak > 0 {
				rungs[0].peakKbps = min(rungs[0].peakKbps, basePeak)
			}
			if req.AdaptiveHLS {
				encoder, _ := picked.videoEncoder()
				setAdaptiveRungCodecs(req.Info, &rungs[0], v, encoder, true)
			}
			qualityReason = d.Reason
		} else if picked.hardwareSkipReason == keepSelectedQuality {
			qualityReason = keepSelectedQuality
		} else if picked.hardwareSkipReason == fasterEncoderSelected || picked.qualityRejectedSpeed > 0 {
			qualityReason = fasterEncoderSelected
		}
		if qualityReason != "" {
			m.log.Info(qualityReason, "session", id, "height", picked.hardwareLoad().height, "device", picked.Accel.Name, "measuredSpeed", picked.qualityRejectedSpeed)
		}
		if picked.SoftwareDecode && amdVCN3UHDMain10VOD(picked, v) {
			pic := planPicture(picked, v, d.VideoCodec)
			guardedHDRDownscale = pic.tonemap && pic.scaling && !pic.tenBit &&
				pic.w <= 1920 && pic.h <= 1080
		}
	}

	if ladderCapReason != "" {
		tier := 0
		for _, rung := range rungs {
			if !rung.decision.VideoCopy && !rung.outsideRealtimeLadder {
				tier = max(tier, core.ResolutionTier(rung.width, rung.height))
			}
		}
		m.log.Info("adaptive ladder capacity", "session", id, "maxEncodeResolution", tier, "reason", ladderCapReason)
	}

	// HLS playlists start at the offset; a DASH MPD always spans the whole
	// title and the first run starts at the offset's segment.
	base, startSeg, total := offset, 0, 0
	var opening []time.Duration
	var shortenOpening bool
	var openingCount int
	opened := openingNote{plan: openingSteady}
	if req.Continuous && proto == core.ProtocolHLS && req.Resume == nil && req.Info.Duration > 0 && !req.LiveInput && v != nil && !enhancementSelected(d) {
		if !d.VideoCopy {
			opening = []time.Duration{500 * time.Millisecond, 500 * time.Millisecond, time.Second}
			if coldOpening && req.VelaOpening == nil {
				// The first request carries a full second of media. Keep
				// cuts short through the jump to the normal four-second grid.
				opening = []time.Duration{time.Second, time.Second, time.Second, time.Second}
			}
			if req.VelaOpening == nil && req.AdaptiveHLS && req.VelaRungSwitch && segDur > time.Second &&
				(len(rungs) > 1 || velaFloorDecision(req.Info, d)) {
				// Keep the first two steady segments' worth of playback on
				// short cuts. Every rendition uses the same authored clock.
				openingEnd := time.Duration(0)
				for _, cut := range opening {
					openingEnd += cut
				}
				for openingEnd < 2*DefaultSegmentDuration {
					opening = append(opening, time.Second)
					openingEnd += time.Second
				}
			}
		} else if copyStart.next > base {
			opening = []time.Duration{copyStart.next - base}
		}
		if len(opening) > 0 {
			opened.plan = openingContinuous
		}
	}
	if req.Resume != nil {
		base = 0
		startSeg = req.Resume.FirstSegment
	}
	var tracks int
	var reps []dashRep
	var plan *Timeline
	adaptiveCopyAligned := req.AdaptiveHLS && copyStart.closed && adaptiveCopyIndex(req.Info, base, copyStart.next, segDur)
	if proto == core.ProtocolDASH {
		base = 0
		// Copy DASH cuts video only at source keyframes; build the shared
		// keyframe-snapped Timeline when the container keyframe index is
		// already available so both the MPD SegmentTimeline and segment
		// slotting reflect the real per-segment durations.
		if !req.LiveInput && req.Info.Duration > 0 && v != nil && d.VideoCopy && len(req.Info.Keyframes) > 0 {
			if p := buildTimeline(req.Info.Duration, segDur, timelineOptions{
				steadyMode: ModeCopy,
				keyframes:  req.Info.Keyframes,
				base:       0,
				snap:       true,
			}); p.Keyframed() {
				plan = p
			}
		}
		if plan != nil {
			total = plan.Total()
			startSeg = plan.IndexAt(offset)
		} else {
			startSeg = int(offset / segDur)
			total = dashSegmentCount(req.Info.Duration, segDur)
		}
		if total > 0 && startSeg >= total {
			startSeg = total - 1
		}
		if !req.LiveInput && req.FirstSegmentAt > 0 && req.StartOffset == 0 && segDur > 0 && req.FirstSegmentAt < req.Info.Duration {
			at := int(req.FirstSegmentAt / segDur)
			if plan != nil {
				at = plan.IndexAt(req.FirstSegmentAt)
			}
			// Start one segment earlier so DASH players that request at-1 on
			// resume (e.g. Plex Web / Shaka) hit run=1 directly while a player
			// requesting at is still within run=1's forward window.
			if at > 0 {
				at--
			}
			if total > 1 && at >= total-1 {
				at = total - 2
			}
			if at > startSeg && at < total {
				startSeg = at
			}
		}
		reps = dashRepsLadder(req.Info, d, rungs)
		if len(reps) == 0 {
			return nil, errors.New("transcode: StartHLS: no video or audio stream for DASH")
		}
		tracks = len(reps)
	} else {
		// One segment plan for the whole session (all rungs share it).
		span := time.Duration(0)
		if req.Info.Duration > 0 {
			span = req.Info.Duration - base
		}
		steadyMode := ModeTranscode
		if !d.EncodesVideo(req.Info) {
			steadyMode = ModeCopy
		}
		// Pure copy output cannot force the short opening GOPs. Chaining a
		// run at the nominal ramp boundary can seek back to an earlier source
		// keyframe and replay it. TS ramps encode their opening GOPs; other
		// copy containers keep one continuous run.
		//
		// Remux + audio transcode is the exception: one continuous copy run
		// at FastStartSegment (default 2s) so the first muxed A+V segment
		// does not wait for 4s of EAC3. Playlist is uniformly shorter —
		// an explained Plex-visible difference vs a 4s remux. Pure copy
		// remux (audio copies too) stays on 4s so long-GOP MKV does not
		// restart ffmpeg and replay frames.
		if req.SegmentDuration <= 0 && !req.Continuous {
			if short := remuxOpenSegment(adapt, d, v); short > 0 {
				segDur = short
				opened.plan = openingRemux
			}
		}
		// Recovery reconstructs the original plan; segment numbers are not
		// steady-grid offsets while FastStart is enabled.
		//
		// A TS copy's ramp is encoded, and the copy can only take over at a
		// source keyframe: the ramp runs to the first indexed one at or
		// after its nominal end. Without a keyframe index that handover
		// is a guess. Copy cannot start mid-GOP, the keyframe before it is
		// already inside the encoded ramp, so the copy resumed at the next
		// keyframe: the media between was skipped (and A/V shifted against
		// the playlist clock), or with no later keyframe the copy published
		// nothing and the playlist's tail failed. An unindexed copy keeps one
		// copy plan from its first segment instead, like fMP4 and Matroska.
		if req.Continuous {
			adapt.FastStart, adapt.Governor = false, false
		}
		stableTSOpening := req.StableTSOpening && d.Container == ContainerMPEGTS
		if stableTSOpening && d.VideoCopy {
			// An encoded TS ramp changes dimensions or parameter sets before
			// returning to the source. Keep the copy decoder initialized from
			// the source from the first segment.
			adapt.FastStart = false
		}
		// VOD playlists can be returned before these files exist. Keep the
		// requested media-response lead, but shorten the published prefix
		// when a copy timeline can cut on the source's indexed keyframes.
		openingCount = req.StartupSegments
		opened.skipped = shortCopyOpeningSkipped(req, d, adapt.FastStart, offset, span)
		indexedOpening := false
		if indexedCopyOpeningAllowed(req, d, offset, span, segDur) &&
			verifiedIndexedCopyKeyframes(req.Info, d, req.Info.Keyframes, false, span, segDur) {
			openingCount = req.IndexedCopyOpening
			opened.skipped = ""
			indexedOpening = true
		}
		shortenOpening = opened.skipped == ""
		if shortenOpening {
			opening = shortCopyOpening(req.Info.Keyframes, opening, segDur, openingCount)
		}
		fastStart := !req.LiveInput && adapt.FastStart && v != nil && (!d.VideoCopy || (d.Container == ContainerMPEGTS && len(req.Info.Keyframes) > 0))
		stableAVC := stableTSOpening && d.VideoCodec == "h264" && d.H264Level > 0
		if !d.VideoCopy && (d.Container == ContainerMatroska || stableAVC) {
			// Use the steady encoder for the opening cuts. A preset change
			// can change the decoder configuration and reopen the source
			// mid-playlist, even when codec, level and resolution stay the same.
			if fastStart && len(opening) == 0 {
				if cuts := steadyEncodeOpeningCuts(span, segDur, adapt); cuts != nil {
					opening = cuts
					opened.plan = openingOneClockRamp
				}
			}
			fastStart, adapt.FastStart = false, false
		}
		// An encoded ramp whose encoders take the steady arguments anyway
		// (VA-API, QSV) keeps its cuts but runs on one encoder clock: the
		// opening no longer ends in an ffmpeg restart. An authored ramp is
		// the coordinator's plan and stays as authored.
		if fastStart && !d.VideoCopy && len(opening) == 0 && req.Ramp.Version == 0 &&
			(d.Container == ContainerFMP4 || d.Container == ContainerMPEGTS) {
			encoders := rungEncoders(hw, req.Info, d, rungs)
			if cuts := encodedRampOpening(span, segDur, adapt, encoders); cuts != nil {
				opening, fastStart = cuts, false
				opened.plan = openingOneClockRamp
				m.log.Info("fast-start ramp planned on one encoder run", "session", req.SessionID,
					"encoders", encoders, "openingCuts", cuts, "reason", "encoder takes the steady arguments for the ramp")
			}
		}
		if fastStart {
			opened.plan = openingRamp
		}
		const guardedHDRFirstCut = 500 * time.Millisecond
		if guardedHDRDownscale && !fastStart && !req.AdaptiveHLS && req.Ramp.Version == 0 &&
			req.Resume == nil && req.SegmentDuration <= 0 && offset == 0 && req.FirstSegmentAt == 0 &&
			!req.ArchiveInput && d.Container == ContainerFMP4 && span > segDur && segDur >= 2*guardedHDRFirstCut {
			// Split only the first cut. The existing chunk muxer forces the
			// extra keyframe on the same encoder run and keeps every later
			// boundary at its original media time.
			if len(opening) == 0 {
				opening = []time.Duration{segDur}
			}
			if opening[0] >= 2*guardedHDRFirstCut {
				opening = append([]time.Duration{guardedHDRFirstCut, opening[0] - guardedHDRFirstCut}, opening[1:]...)
				opened.plan = openingContinuous
			}
		}
		plan = buildTimeline(span, segDur, timelineOptions{
			steadyMode:      steadyMode,
			opening:         opening,
			fastStart:       fastStart,
			rampSegs:        adapt.RampSegs,
			rampDur:         adapt.RampDur,
			keyframes:       req.Info.Keyframes,
			base:            base,
			snap:            d.VideoCopy && len(req.Info.Keyframes) > 0,
			strictKeyframes: adaptiveCopyAligned || (d.AndroidMatroskaHLS && d.Container == ContainerMatroska) || (indexedOpening && len(opening) > 0),
		})
		total = plan.Total()
		tracks = len(rungs) // one segment track per rung
	}
	if req.Resume != nil && plan != nil && total > 0 && startSeg >= total {
		return nil, errors.New("transcode: resume segment outside authored timeline")
	}

	// One bounded packet sample provides representative copy bandwidth
	// and, for a seek, a proven encoded-ramp handover. It cannot establish
	// the bitrate of future unseen scenes or change a published timeline.
	// On a seek without a TS fast-start ramp where a complete-title sample is
	// impossible (past the opening), skip the 1024-packet probe so far seeks
	// do not burn a 1 s timeout downloading high-bitrate payloads to discard.
	needCopySample := offset == 0 ||
		(d.Container == ContainerMPEGTS && adapt.FastStart) ||
		(!copyOrigin && offset <= 20*time.Second)
	if proto == core.ProtocolHLS && req.Resume == nil && req.Ramp.Version == 0 && !ValidCopyTimeline(req) && !req.LiveInput && !req.ArchiveInput &&
		d.VideoCopy && len(req.Info.Keyframes) == 0 && plan != nil && needCopySample {
		sample := copySample
		// A Matroska source's container index can land after the playback
		// snapshot this request carries. Join that existing index task: a
		// full-title index snaps the copy timeline like an indexed start.
		indexInput, _ := req.InputLease.(core.IndexedEncoderInput)
		if !copySourceIndexable(req.Info) || offset != 0 || sampledCopy {
			indexInput = nil
		}
		var indexPoints []core.KeyframePoint
		if !sampledCopy {
			waitForRampIndex := indexInput != nil && d.Container == ContainerMPEGTS && adapt.FastStart
			if replayProbe.packetOffset == offset && len(replayProbe.packets.peakPoints) > 0 {
				sample = replayProbe.packets
			} else if copySampleCannotFinish(req.Info, offset, m.copySampleBudget()) &&
				(waitForRampIndex || !(d.Container == ContainerMPEGTS && adapt.FastStart)) {
				// A high-bitrate source cannot deliver the packet budget
				// within the sample's bound; the probe would time out with
				// the same empty sample, so it cannot shorten the opening
				// either. Skip the doomed ffprobe scan and check whether
				// the background container index already landed.
				m.log.Debug("copy packet sample skipped: budget exceeds what its bound can read", "session", req.SessionID)
				replayProbe.packetOffset, replayProbe.packets = offset, copyPacketSample{}
				if indexInput != nil {
					if waitForRampIndex && !waitedForMKVIndex {
						// The background index reads the small Cues table
						// without competing for the opening media bytes. It
						// can make the encoded opening available even when
						// a packet scan cannot finish within its own budget.
						probeStarted := time.Now()
						indexCtx, cancel := context.WithTimeout(ctx, 2*inputKeyframeWait)
						indexPoints = indexInput.AwaitInputKeyframes(indexCtx, req.InputURL)
						cancel()
						keyframeIndexWait += time.Since(probeStarted)
					} else {
						indexPoints = landedInputKeyframes(ctx, indexInput, req.InputURL)
					}
					m.log.Info("copy keyframe index check", "session", req.SessionID, "arrived", len(indexPoints) > 0, "waitMs", keyframeIndexWait.Milliseconds(), "sample", "skipped")
				}
			} else {
				probeStarted := time.Now()
				if indexInput != nil {
					var race copyIndexRace
					sample, race = m.sampleCopyIndexOrAwait(ctx, hw.ffprobe, req, offset, life, indexInput)
					indexPoints = race.points
					m.log.Info("copy keyframe index wait", "session", req.SessionID, "arrived", len(race.points) > 0,
						"beforeSample", race.beforeSample, "waitMs", race.wait.Milliseconds(), "sampleMs", time.Since(probeStarted).Milliseconds())
				} else {
					sample = m.sampleCopyIndexFor(ctx, hw.ffprobe, req, offset, life)
				}
				packetSampleTime = time.Since(probeStarted)
				replayProbe.packetOffset, replayProbe.packets = offset, sample
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		fromIndex := len(indexPoints) > 0
		if fromIndex {
			sample.points, sample.complete = indexPoints, true
		}
		points := sample.points
		nominal := time.Duration(adapt.RampSegs) * adapt.RampDur
		// A TS copy's encoded ramp needs a sampled keyframe to hand over at
		// (c6add9e4f): a complete sample of a title whose only keyframe
		// opens it keeps one copy plan, exactly as when it went unsampled.
		rampBoundary := d.Container == ContainerMPEGTS && adapt.FastStart && hasSampledRampBoundary(points, offset, nominal)
		sampledRamp := offset > 0 && rampBoundary
		oldOpeningCount := len(opening)
		indexedOpeningFromIndex := false
		if !shortenOpening && fromIndex && indexedCopyOpeningAllowed(req, d, offset, plan.span, segDur) &&
			verifiedIndexedCopyKeyframes(req.Info, d, points, true, plan.span, segDur) {
			openingCount = req.IndexedCopyOpening
			opened.skipped = ""
			shortenOpening = true
			indexedOpeningFromIndex = true
		}
		if shortenOpening {
			opening = shortCopyOpening(points, opening, segDur, openingCount)
		}
		indexed := sample.complete || sampledRamp
		if indexed && rampBoundary {
			opened.plan = openingRamp
		}
		if indexed {
			req.Info.Keyframes = points
			if !fromIndex {
				req.Info.KeyframesSource = ""
			}
			adaptiveCopyAligned = req.AdaptiveHLS && copyStart.closed && sample.complete && adaptiveCopyIndex(req.Info, base, copyStart.next, segDur)
		}
		if indexed || len(opening) > oldOpeningCount {
			// A partial sample can prove the opening cuts without
			// imposing its incomplete index on the remaining timeline.
			plan = buildTimeline(plan.span, segDur, timelineOptions{steadyMode: ModeCopy, opening: opening,
				fastStart: indexed && rampBoundary, rampSegs: adapt.RampSegs, rampDur: adapt.RampDur,
				keyframes: points, base: base, snap: indexed, strictKeyframes: adaptiveCopyAligned || (sample.complete && d.Container == ContainerMatroska) || (indexedOpeningFromIndex && len(opening) > 0)})
			total = plan.Total()
		}
		if len(rungs) > 0 {
			slot := segDur
			for _, duration := range plan.durs {
				if duration > 0 && duration < slot {
					slot = duration
				}
			}
			slot = max(slot, plan.TargetDuration()/2)
			peak := sampledCopyPeakKbps(sample.peakPoints, slot)
			if a := findStream(req.Info, d.AudioStream, "audio"); a != nil && !d.AudioCopy {
				peak += max(0, decisionAudioKbps(req.Info, d)-copiedAudioKbps(a))
			}
			rungs[0].peakKbps = max(rungs[0].peakKbps, peak)
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if shortenOpening && len(opening) >= openingCount {
		opened.plan, opened.shortened = openingShortenedCopy, true
	} else if shortenOpening {
		opened.skipped = "opening GOPs cannot be shortened"
	}
	if shortenOpening && len(opening) < openingCount {
		m.log.Warn("keeping normal HLS cuts because the opening GOPs cannot be shortened", "session", req.SessionID, "required", openingCount)
	}
	// A copy muxer can only cut at video keyframes. Without a proven
	// timeline, publish completed Matroska cuts instead of guessing the
	// remaining GOP cadence from a bounded opening sample.
	measuredMKV := proto == core.ProtocolHLS && d.Container == ContainerMatroska && d.VideoCopy &&
		v != nil && !req.LiveInput && len(req.Info.Keyframes) == 0
	var measuredMKVOpening time.Duration
	if measuredMKV {
		plan, total, startSeg = nil, 0, 0
		if len(opening) > 0 {
			measuredMKVOpening = opening[0]
		}
	}

	// A full-timeline playlist starts at zero while its client seeks straight
	// to the resume point: encode from that segment first, not from zero.
	if req.FirstSegmentAt > 0 && req.Resume == nil && proto == core.ProtocolHLS && plan != nil && base == 0 {
		if at := plan.IndexAt(req.FirstSegmentAt); at > 0 && at < total {
			startSeg = at
		}
	}
	if proto == core.ProtocolHLS && plan != nil && total > 0 && !req.LiveInput {
		if req.RestartPosition > 0 {
			startSeg = min(total-1, plan.IndexAt(req.RestartPosition-base))
		} else if req.RestartSegment != nil && *req.RestartSegment >= 0 && *req.RestartSegment < total {
			startSeg = *req.RestartSegment
		}
	}
	if err := m.admitStartEncoding(ctx, req, life, !req.AdaptiveHLS && d.EncodesVideo(req.Info)); err != nil {
		return nil, err
	}

	safe := unsafeID.ReplaceAllString(id, "_")
	if len(safe) > 48 {
		safe = safe[:48]
	}
	dir := filepath.Join(m.tempDir, "s-"+safe+"-"+randomHex(4))
	if len(slateData) > 0 {
		req.InputURL = filepath.Join(dir, "slate.mp4")
	}
	var softSubtitleStream *int
	if req.SoftSubtitleStream != nil {
		index := *req.SoftSubtitleStream
		softSubtitleStream = &index
	}
	mediaGeneration := req.MediaGeneration
	if mediaGeneration == "" {
		mediaGeneration = randomHex(16)
	}
	if _, _, ok := splitMediaGeneration("g-" + mediaGeneration + "-segment"); !ok {
		return nil, errors.New("transcode: invalid media generation")
	}
	measuredArchive := req.MeasuredArchive && req.OpenArchiveRange != nil && proto == core.ProtocolHLS &&
		d.Container == ContainerMPEGTS && d.VideoCopy && v != nil && v.Codec == "h264"
	if measuredArchive {
		// Keep natural muxer cuts. Only completed segments are advertised,
		// and a seek outside that prefix opens a new media generation.
		plan, total, startSeg = nil, 0, 0
	}
	s := &Session{
		hw:                      hw,
		replayProbe:             replayProbe,
		openingSource:           req.ReplaySource,
		openingBufferedUntil:    req.OpeningSourceBufferedUntil,
		mediaGeneration:         mediaGeneration,
		archiveInput:            req.ArchiveInput,
		archiveTrim:             req.ArchiveTrim,
		openArchiveRange:        req.OpenArchiveRange,
		measuredArchive:         measuredArchive,
		measuredMKV:             measuredMKV,
		measuredMKVStartAt:      req.FirstSegmentAt,
		measuredMKVOpening:      measuredMKVOpening,
		playbackStartedAt:       req.PlaybackStartedAt,
		openingNote:             opened,
		serialRungs:             req.QualityRungs || req.AdaptiveHLS,
		adaptiveHLS:             req.AdaptiveHLS,
		velaOpening:             req.VelaOpening,
		velaRungSwitch:          req.VelaRungSwitch && (req.AdaptiveHLS || proto == core.ProtocolDASH),
		coldSourceOpening:       coldOpening,
		adaptiveUnavailable:     req.AdaptiveUnavailable,
		sdrFallback:             req.SDRFallbackRungID,
		adaptiveCopyAligned:     adaptiveCopyAligned,
		adaptiveCopyDecodeLead:  copyStart.decodeLead,
		adaptiveMaxKbps:         req.AdaptiveMaxKbps,
		copyOrigin:              copyOrigin,
		copyOriginLead:          copyStart.originLead,
		androidMatroskaHLS:      d.AndroidMatroskaHLS,
		healTimestamps:          healTimestamps,
		encoder:                 life,
		id:                      id,
		hardwareSession:         hardwareSession,
		shortMedia:              req.ShortMedia,
		activitySourceID:        req.ActivitySourceID,
		shortMediaActivity:      req.ShortMediaActivity,
		mediaOwnerAlive:         req.MediaOwnerAlive,
		m:                       m,
		dir:                     dir,
		segDur:                  segDur,
		startupSegments:         max(1, req.StartupSegments),
		base:                    base,
		total:                   total,
		container:               d.Container,
		proto:                   proto,
		diagnosticsEnabled:      req.Diagnostics,
		outputCodecs:            map[int]string{},
		outputInit:              map[int]string{},
		outputAudioChannels:     map[int]int{},
		requireIndependentProof: req.RequireIndependentProof,
		log:                     m.log.With("session", id, "initialRelease", req.ReleaseID),
		created:                 time.Now(),
		sessionInput: sessionInput{
			releaseID:           req.ReleaseID,
			softSubtitleStream:  softSubtitleStream,
			rtxTimeline:         enhancementSelected(d),
			rtxConfig:           rtxConfig,
			liveKeyframeOpening: req.LiveInput && req.LiveKeyframeOpening,
			liveKeyframeInput:   req.LiveInput && req.LiveKeyframeInput,
			liveInput:           req.LiveInput,
			noVideoTranscode:    req.NoVideoTranscode,
			liveFromBacklog:     req.LiveInput && req.LiveFromBacklog,
			liveEndOnEOF:        req.LiveEndOnEOF,
			ownedRelay:          req.LiveInput && req.OwnedRelay,
			relayCopyChunks:     req.LiveInput && req.OwnedRelay && req.RelayCopyChunks,
			relayCutEncode:      req.LiveInput && req.OwnedRelay && req.RelayCutEncode,
			loopInput:           len(slateData) > 0,
			input:               req.InputURL,
			inputHeaders:        inputHeaders,
			inputLease:          req.InputLease,
			info:                req.Info,
			decision:            d,
		},
		sessionEncoding: sessionEncoding{
			endSeg:   -1,
			resumeAt: -1,
			emptyAt:  -1,
			lastReal: -1,
		},
		sessionDelivery: sessionDelivery{
			done:    make([]map[int]bool, tracks),
			lastReq: startSeg,
			changed: make(chan struct{}),
		},
		sessionAdaptation: sessionAdaptation{
			plan:        plan,
			adapt:       adapt,
			rungs:       rungs,
			initFiles:   make([]string, tracks),
			seekRampSeg: -1,
			segSizes:    map[int]int64{},
			governorOn:  adapt.Governor && proto == core.ProtocolHLS && d.VideoCopy && d.Container == ContainerMPEGTS && v != nil,
		},
	}
	s.textSubtitleStreams = append([]int(nil), req.TextSubtitleStreams...)
	s.textSubtitleSource = req.TextSubtitleSource
	s.seekableTextSubtitles = req.SeekableTextSubtitles
	if s.textSubtitleSource == "" {
		s.textSubtitleSource = req.ReleaseID
	}
	if softSubtitleStream != nil {
		s.softSubtitleInputIndex = *softSubtitleStream
	}
	if req.FixedVelaRung != "" && !s.SetFixedVelaRung(req.FixedVelaRung) {
		return nil, core.ErrNotAvailable
	}
	s.mu.Lock()
	s.qualityPinned = req.QualityPinned
	s.copyRecovery, s.recoveryLadder = req.CopyRecovery, req.CopyRecovery != nil
	s.autoEncodeQuality = autoQuality
	s.allowUnmeasuredH264Opening = allowUnmeasuredH264Opening
	s.tryUnmeasuredSoftware = req.TryUnmeasuredSoftware
	s.encoderQualityReason = qualityReason
	s.staticTSQuality = req.StableTSOpening && s.container == ContainerMPEGTS
	s.managedContinuation = managedContinuation
	s.continuation = continuation
	if !life.attach(s) {
		s.mu.Unlock()
		return nil, errors.New("transcode: session closed")
	}
	continuation = nil
	s.mu.Unlock()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("transcode: session dir: %w", err)
	}
	req.Info = m.stageExternalSubtitle(dir, req.Info, req.ReleaseID, d)
	s.info = req.Info
	if len(slateData) > 0 {
		if err := os.WriteFile(req.InputURL, slateData, 0o600); err != nil {
			os.RemoveAll(dir)
			return nil, err
		}
	}
	for t := range s.done {
		s.done[t] = map[int]bool{}
	}
	if proto == core.ProtocolHLS && d.Container == ContainerMatroska {
		// Plex keeps the first EXT-X-MAP header for the whole session.
		if c, ok := contractOf(req.Info, d); ok {
			s.contract = c
			s.log.Info("static header output contract", "video", c.String())
		}
	}
	if proto == core.ProtocolDASH {
		manifestID := id
		if req.ManifestSessionID != "" {
			manifestID = req.ManifestSessionID
		}
		s.dash = newDASHState(reps, m.opts.dashURLs, manifestID)
		s.dash.pms = req.PMSDASH
		s.dash.joinAudio = req.JoinAudioFragments
	}
	s.Touch()
	s.log.Info("transcode session starting", "protocol", proto, "kind", d.Kind, "container", d.Container, "convertDolbyVision", d.ConvertDolbyVision,
		"offset", offset, "segment", startSeg, "segments", s.total, "reason", d.Reason,
		"damageProbe", damageProbeTime, "copyOriginProbe", copyOriginProbeTime, "packetSample", packetSampleTime,
		"keyframeIndexWait", keyframeIndexWait, "preflightMs", (keyframeIndexWait + damageProbeTime + copyOriginProbeTime + packetSampleTime).Milliseconds(),
		"openingCuts", opening, "opening", opened.plan, "setupMs", time.Since(setupStarted).Milliseconds())

	if len(warmAt) > 0 {
		startSeg = warmAt[0]
		s.lastReq = startSeg
		s.speculative, s.resumeChild = true, true
	}
	s.startupSegment = startSeg
	s.mu.Lock()
	s.loadReplayOpening(req)
	var err error
	// A ladder has no selected rendition until the first media/init GET.
	// Avoid encoding an expensive base only to discard it at that GET.
	if !req.LazyStart && (len(rungs) <= 1 || len(warmAt) > 0 || req.RestartPosition > 0 || req.RestartSegment != nil) {
		err = s.startRunForContextLocked(ctx, startSeg, false, "session start")
	}
	encodesVideo := s.decision.EncodesVideo(s.info)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}

	life.mu.Lock()
	m.mu.Lock()
	expected := life
	if replacing {
		expected = previous.encoder
	}
	if m.closed || ctx.Err() != nil || life.sealed || m.encoderIDs[id] != expected ||
		replacing && m.sessions[id] != previous {
		m.mu.Unlock()
		life.mu.Unlock()
		return nil, errors.New("transcode: manager closed or start canceled")
	}
	if replacing {
		life.id = id
		m.encoderIDs[id] = life
	}
	if prev := m.sessions[id]; prev != nil && prev.countedAsTranscode {
		m.activeTranscodes.Add(-1)
	}
	s.countedAsTranscode = encodesVideo
	m.sessions[id] = s
	if s.countedAsTranscode {
		m.activeTranscodes.Add(1)
	}
	m.mu.Unlock()
	life.mu.Unlock()
	s.startResumeWarm(ctx, req)
	m.log.Info("hls start timing",
		"session", id,
		"container", d.Container,
		"video_copy", d.VideoCopy,
		"measured_mkv", measuredMKV,
		"shortened_opening", opened.shortened,
		"keyframes", len(req.Info.Keyframes),
		"keyframe_wait_ms", keyframeIndexWait.Milliseconds(),
		"damage_probe_ms", damageProbeTime.Milliseconds(),
		"copy_origin_ms", copyOriginProbeTime.Milliseconds(),
		"packet_sample_ms", packetSampleTime.Milliseconds(),
		"total_ms", time.Since(setupStarted).Milliseconds(),
	)
	return s, nil
}

// Session implements core.Transcoder.
func (m *Manager) Session(id string) (core.HLSSession, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if h, ok := m.httpSessions[id]; ok {
		return h, true
	}
	s, ok := m.sessions[id]
	if !ok {
		return nil, false
	}
	return s, true
}

// Sessions lists the live sessions (admin dashboard).
func (m *Manager) Sessions() []*Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		out = append(out, s)
	}
	return out
}

// Stop implements core.Transcoder.
func (m *Manager) Stop(id string) {
	m.mu.Lock()
	h := m.httpSessions[id]
	s := m.sessions[id]
	l := m.encoderIDs[id]
	m.mu.Unlock()
	if h != nil {
		_ = h.Close()
		return
	}
	if s != nil {
		_ = s.Close()
		return
	}
	if l != nil {
		// RetireEncoder may have detached the HTTP/HLS registry entry before
		// Stop runs; still wait for the encoder lifetime to finish draining
		// and release its input lease before Stop returns.
		l.seal()
		timer := time.NewTimer(m.encoderWait())
		defer timer.Stop()
		select {
		case <-l.done:
		case <-timer.C:
		}
	}
}

// forget unregisters a closed session (if it is still the registered one).
func (m *Manager) forget(s *Session) {
	m.mu.Lock()
	if m.sessions[s.id] == s {
		delete(m.sessions, s.id)
		if s.countedAsTranscode {
			m.activeTranscodes.Add(-1)
		}
	}
	m.mu.Unlock()
	m.closeRetiredHardwareIfIdle()
}

func (m *Manager) reaper() {
	defer m.wg.Done()
	defer close(m.reaperDone)
	every := m.opts.idleTimeout / 4
	if every > 30*time.Second {
		every = 30 * time.Second
	}
	if every < 50*time.Millisecond {
		every = 50 * time.Millisecond
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-m.stop:
			return
		case <-t.C:
			m.reapIdle(m.now())
			if cache, ok := m.currentHardware().feat.decode.(*decodeProbeCache); ok && !cache.nonblocking {
				cache.retryExpired()
			}
			m.closeRetiredHardwareIfIdle()
		}
	}
}

func (m *Manager) reapIdle(now time.Time) {
	if m.opts.idleTimeout <= 0 {
		return
	}
	m.mu.Lock()
	minutes := m.cfg.PauseReleaseMinutes
	m.mu.Unlock()
	if minutes <= 0 {
		minutes = 15
	}
	for _, s := range m.Sessions() {
		if !s.MediaOwnerAlive() {
			_ = s.Close()
			continue
		}
		if activity, claimed := s.claimIdle(now, m.opts.idleTimeout); claimed {
			if activity.stopped {
				s.log.Info("closing stopped session")
			} else {
				s.log.Info("closing idle session", "idle", activity.idle.Round(time.Second))
			}
			_ = s.Close()
			continue
		}
		s.releasePausedResources(now, time.Duration(minutes)*time.Minute)
	}
	m.mu.Lock()
	httpIdle := make([]*httpSession, 0, len(m.httpSessions))
	for _, h := range m.httpSessions {
		httpIdle = append(httpIdle, h)
	}
	m.mu.Unlock()
	for _, h := range httpIdle {
		if !h.MediaOwnerAlive() {
			_ = h.Close()
			continue
		}
		if h.busy() {
			continue
		}
		if idle := now.Sub(h.LastAccess()); idle > m.opts.idleTimeout {
			h.log.Info("closing idle http session", "idle", idle.Round(time.Second))
			_ = h.Close()
		}
	}
}

func (s *Session) claimIdle(now time.Time, timeout time.Duration) (sessionActivitySnapshot, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	activity := s.activitySnapshot(now)
	// Explicit stop takes precedence over active reads and pause retention.
	if s.closed || (!activity.stopped && (activity.idle <= timeout || !activity.canExpire(now))) {
		return activity, false
	}
	if !s.encoder.seal() {
		return activity, false
	}
	s.closed = true
	return activity, true
}

const managerShutdownBudget = time.Minute

// Close stops every session and the reaper. A pending result leaves the
// retirement workers responsible for any processes and output still draining.
func (m *Manager) Close() error {
	budget := managerShutdownBudget
	if m.encoderTimeout > 0 {
		budget = m.encoderTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()

	m.mu.Lock()
	if !m.closed {
		m.closed = true
		m.stopCooldownTimerLocked()
		if m.rtxSetup != nil {
			m.rtxSetup.cancel()
		}
		if m.hwDetect != nil {
			m.hwDetect.cancel()
			if m.hwDetect.attempt != nil {
				m.hwDetect.attempt()
			}
		}
		close(m.stop)
		for _, holder := range append([]*transcodeSlot(nil), m.slotHolders...) {
			if holder.priority == SlotBackground || holder.priority == SlotRemote {
				m.releaseSlotLocked(holder)
			}
		}
	}
	if m.shutdownWorkers == nil {
		m.shutdownWorkers = make(chan struct{})
		var legacyHTTP []*httpSession
		for _, h := range m.httpSessions {
			if h.life == nil {
				legacyHTTP = append(legacyHTTP, h)
			}
		}
		retired := m.retired
		m.retired = nil
		go m.drainShutdownWorkers(m.shutdownWorkers, legacyHTTP, retired)
	}
	workersDone := m.shutdownWorkers
	lives := make([]*encoderLifetime, 0, len(m.encoders))
	for life := range m.encoders {
		lives = append(lives, life)
	}
	reaperDone := m.reaperDone
	var setupDone <-chan struct{}
	if m.rtxSetup != nil {
		setupDone = m.rtxSetup.done
	}
	var hwDetectDone <-chan struct{}
	if m.hwDetect != nil {
		hwDetectDone = m.hwDetect.done
	}
	m.mu.Unlock()
	for _, life := range lives {
		life.seal()
	}
	textCueDone := m.textCues.close()
	var err error
	wait := func(done <-chan struct{}) bool {
		if done == nil {
			return true
		}
		select {
		case <-done:
			return true
		case <-ctx.Done():
			select {
			case <-done:
				return true
			default:
				return false
			}
		}
	}
	pending := 0
	for _, life := range lives {
		if !wait(life.done) {
			pending++
			continue
		}
		err = errors.Join(err, life.legacyResult())
	}
	if pending != 0 {
		err = errors.Join(err, fmt.Errorf("%d encoder lifetimes: %w", pending, core.ErrEncoderPending))
	}
	for _, task := range []struct {
		name string
		done <-chan struct{}
	}{
		{"hardware detection", hwDetectDone},
		{"process and probe workers", workersDone},
		{"session reaper", reaperDone},
		{"RTX setup", setupDone},
		{"subtitle cue worker", textCueDone},
	} {
		if !wait(task.done) {
			err = errors.Join(err, fmt.Errorf("%s: %w", task.name, core.ErrEncoderPending))
		}
	}
	return err
}

func (m *Manager) drainShutdownWorkers(done chan struct{}, legacyHTTP []*httpSession, retired []*hardwareState) {
	defer close(done)
	if m.hardwareSourceDone != nil {
		<-m.hardwareSourceDone
	}
	if m.hwDetect != nil {
		<-m.hwDetect.done
		if (m.hwDetect.forceDecodeEpoch > m.hwDetect.doneEpoch || m.hwDetect.faultEpoch != m.hwDetect.recoveryEpoch) &&
			m.hwDetect.savedKey != "" {
			m.invalidateHardwareCache(m.hwDetect.savedKey)
		}
	}
	var workers sync.WaitGroup
	st := m.currentHardware()
	keys := m.hardwareKeys.Load()
	saveHardware := keys != nil && keys.full != "" && hardwareBaselineComplete(st)
	if st != nil && st != emptyHardwareState {
		workers.Go(st.close)
	}
	for _, old := range retired {
		if old != nil && old != emptyHardwareState {
			workers.Go(old.close)
		}
	}
	for _, h := range legacyHTTP {
		workers.Go(func() { _ = h.Close() })
	}
	m.continuousWG.Wait()
	workers.Wait()
	if saveHardware {
		m.writeHardwareCache(st, *keys)
	}
}

// ExtractSubtitle writes an embedded text subtitle stream as WebVTT. It
// reads the whole input (subtitle packets are interleaved through it).
func (m *Manager) ExtractSubtitle(ctx context.Context, inputURL string, streamIndex int, codec string, w io.Writer) error {
	if codec != "" && IsImageSubtitle(codec) {
		return ErrImageSubtitle
	}
	run := func(ctx context.Context, buf *bytes.Buffer) error {
		data, indexErr := m.indexedSubtitle(ctx, streamIndex, codec)
		if indexErr == nil {
			buf.Write(data)
			return nil
		}
		if core.IsSubtitleRead(ctx) && !errors.Is(indexErr, errNoSubtitleIndex) && !errors.Is(indexErr, ErrProbeIncomplete) {
			return indexErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return m.extractSubtitle(ctx, inputURL, streamIndex, buf)
	}
	if source, _ := ctx.Value(subtitleSourceKey{}).(string); source != "" {
		data, err := m.subtitles.extract(ctx, subtitleCacheKey(source, codec, streamIndex), run)
		if err != nil {
			return err
		}
		_, err = w.Write(data)
		return err
	}
	var buf bytes.Buffer
	if err := run(ctx, &buf); err != nil {
		return err
	}
	_, err := w.Write(buf.Bytes())
	return err
}

// ExtractAuthoredSubtitle shares the full-track cache and admission budget
// with WebVTT extraction, keeping the authored ASS bytes under a separate key.
func (m *Manager) ExtractAuthoredSubtitle(ctx context.Context, index int, codec string, read func(context.Context) ([]byte, error)) ([]byte, error) {
	return m.extractSubtitleArtifact(ctx, index, codec, "ass", read)
}

func (m *Manager) extractSubtitleArtifact(ctx context.Context, index int, codec, format string, read func(context.Context) ([]byte, error)) ([]byte, error) {
	source, _ := ctx.Value(subtitleSourceKey{}).(string)
	if source == "" {
		return read(ctx)
	}
	return m.subtitles.extract(ctx, subtitleCacheKey(source, codec, index)+"\x00"+format, func(ctx context.Context, buf *bytes.Buffer) error {
		data, err := read(ctx)
		if err == nil {
			buf.Write(data)
		}
		return err
	})
}

// indexedSubtitle reads a text track through the source's Matroska index when
// the caller attached the source (WithSubtitleReader): a few small reads per
// subtitle line instead of FFmpeg reading the whole input.
func (m *Manager) indexedSubtitle(ctx context.Context, streamIndex int, codec string) ([]byte, error) {
	open, _ := ctx.Value(subtitleReaderKey{}).(SubtitleReaderOpener)
	if open == nil || !IsTextSubtitle(codec) {
		return nil, errNoSubtitleIndex
	}
	var key string
	if source, _ := ctx.Value(subtitleSourceKey{}).(string); source != "" {
		key = subtitleCacheKey(source, codec, streamIndex)
		if m.subtitles.indexUnavailable(key) {
			return nil, errNoSubtitleIndex
		}
	}
	src, size, release, ok := open()
	if !ok {
		return nil, errNoSubtitleIndex
	}
	defer release()
	if prefetch, ok := src.(core.PrefetchReaderAt); ok && core.IsSubtitleRead(ctx) {
		src = subtitlePrefetchReader{ReaderAt: src, prefetch: prefetch}
	}
	started := time.Now()
	data, err := indexedSubtitleVTT(ctx, src, size, streamIndex, codec)
	if err != nil {
		if key != "" && ctx.Err() == nil && (errors.Is(err, errNoSubtitleIndex) || errors.Is(err, ErrProbeIncomplete)) {
			m.subtitles.rememberIndexMiss(key)
		}
		if m.log != nil && ctx.Err() == nil {
			m.log.Debug("indexed subtitle read unavailable", "stream", streamIndex, "err", err)
		}
		return nil, err
	}
	if m.log != nil {
		m.log.Debug("indexed subtitle read", "stream", streamIndex, "bytes", len(data), "took", time.Since(started).Round(time.Millisecond))
	}
	return data, nil
}

// CachedSubtitle is the WebVTT of a track ExtractSubtitle already read
// whole for the source named by WithSubtitleSource, without reading
// anything.
func (m *Manager) CachedSubtitle(ctx context.Context, streamIndex int, codec string) ([]byte, bool) {
	source, _ := ctx.Value(subtitleSourceKey{}).(string)
	if source == "" {
		return nil, false
	}
	return m.subtitles.cached(subtitleCacheKey(source, codec, streamIndex))
}

// ExtractIndexedSubtitle reads an embedded text subtitle track through the
// source's Matroska index without falling back to a full-file FFmpeg read.
// It shares the same per-source cache as ExtractSubtitle and returns ok=false
// when the source has no subtitle index.
func (m *Manager) ExtractIndexedSubtitle(ctx context.Context, streamIndex int, codec string) ([]byte, bool) {
	if codec != "" && IsImageSubtitle(codec) {
		return nil, false
	}
	if data, ok := m.CachedSubtitle(ctx, streamIndex, codec); ok {
		return data, true
	}
	run := func(ctx context.Context, buf *bytes.Buffer) error {
		data, err := m.indexedSubtitle(ctx, streamIndex, codec)
		if err != nil {
			return err
		}
		buf.Write(data)
		return nil
	}
	if source, _ := ctx.Value(subtitleSourceKey{}).(string); source != "" {
		data, err := m.subtitles.extract(ctx, subtitleCacheKey(source, codec, streamIndex), run)
		if err != nil {
			return nil, false
		}
		return data, true
	}
	data, err := m.indexedSubtitle(ctx, streamIndex, codec)
	return data, err == nil
}

// maxSubtitleStreams bounds the soft-subtitle readers running at once.
const maxSubtitleStreams = 4

// StreamSubtitle writes one embedded text subtitle stream as an ASS script
// while it reads the input from from onward: the header first, then each
// event as its packet is read, on the title clock (-copyts). This is what
// Plex's HTML player reads (libjass parses the script as it arrives), so
// the cues around the playhead arrive in seconds instead of after the whole
// release. After a one-minute burst the input is read at 1.5x real time,
// as a background read, so it stays ahead of playback without competing
// with it. At most maxSubtitleStreams run at once; a caller waits for a
// slot until ctx ends.
func (m *Manager) StreamSubtitle(ctx context.Context, inputURL string, streamIndex int, codec string, from time.Duration, w io.Writer) error {
	return m.StreamSubtitleFormat(ctx, inputURL, streamIndex, codec, "ass", from, w)
}

// StreamSubtitleFormat streams one embedded text subtitle stream from from
// onward in format ("ass", "srt", or "vtt") on the title clock (-copyts).
func (m *Manager) StreamSubtitleFormat(ctx context.Context, inputURL string, streamIndex int, codec, format string, from time.Duration, w io.Writer) error {
	if codec != "" && IsImageSubtitle(codec) {
		return ErrImageSubtitle
	}
	select {
	case m.subtitleSlots() <- struct{}{}:
		defer func() { <-m.subtitleSlots() }()
	case <-ctx.Done():
		return ctx.Err()
	}
	counted := &byteCounter{w: w}
	err := m.streamSubtitle(ctx, subtitleStreamArgs(inputURL, streamIndex, format, from, true), counted)
	if err != nil && ctx.Err() == nil && counted.n == 0 {
		// An FFmpeg without -readrate_initial_burst (before 6.1) refuses
		// the arguments outright; read unthrottled instead.
		err = m.streamSubtitle(ctx, subtitleStreamArgs(inputURL, streamIndex, format, from, false), w)
	}
	return err
}

func (m *Manager) subtitleSlots() chan struct{} {
	m.subtitleSlotsOnce.Do(func() { m.subtitleSlotsCh = make(chan struct{}, maxSubtitleStreams) })
	return m.subtitleSlotsCh
}

func (m *Manager) streamSubtitle(ctx context.Context, args []string, w io.Writer) error {
	var stderr tailWriter
	return m.runSubtitleStream(ctx, args, w, &stderr)
}

func (m *Manager) runSubtitleStream(ctx context.Context, args []string, w io.Writer, stderr *tailWriter) error {
	ctx, cancel := context.WithTimeout(ctx, maxProcessLifetime)
	defer cancel()
	if err := m.runner.Run(ctx, Command{Path: m.currentHardware().ffmpeg, Args: args, Stdout: w, Stderr: stderr}); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("transcode: stream subtitle: %w: %s", err, tail(stderr.String(), 300))
	}
	return nil
}

// byteCounter counts what reached w.
type byteCounter struct {
	w io.Writer
	n int64
}

func (c *byteCounter) Write(b []byte) (int, error) {
	n, err := c.w.Write(b)
	c.n += int64(n)
	return n, err
}

func (m *Manager) extractSubtitle(ctx context.Context, inputURL string, streamIndex int, w io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	var stderr tailWriter
	args := subtitleArgs(inputURL, streamIndex)
	if core.IsSubtitleRead(ctx) {
		args = append([]string{"-xerror"}, args...)
	}
	err := m.runner.Run(ctx, Command{Path: m.currentHardware().ffmpeg, Args: args, Stdout: w, Stderr: &stderr})
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("transcode: extract subtitle %d: %w: %s", streamIndex, err, tail(stderr.String(), 300))
	}
	return nil
}

// tailWriter keeps the last 4 KiB written.
type tailWriter struct {
	textclip.ByteTail
}

func (t *tailWriter) Write(b []byte) (int, error) {
	return t.ByteTail.Write(b, 4<<10)
}

// AudioFallbackAvailable requires the actual AAC encoder and fragmented MP4
// segment muxers discovered at startup. Unknown inventory fails closed.
func (m *Manager) AudioFallbackAvailable() bool {
	st := m.hardware()
	return st.ffmpeg != "" && st.feat.encoders["aac"] && st.feat.muxers["hls"] && st.feat.muxers["mp4"]
}

// segmentableAudio converts audio a decision would copy into segments that
// cannot carry it. A decision made before the source was probed has no audio
// stream (copy is vacuously true); the default track picked here can then be
// TrueHD or DTS, which ffmpeg refuses to put in fMP4 ("truehd in MP4 support
// is experimental") and the session never starts (seen on Silo).
func segmentableAudio(info core.MediaInfo, d core.Decision) core.Decision {
	a := findStream(info, d.AudioStream, "audio")
	if a == nil || !d.AudioCopy || hlsAudioOK(a.Codec) || (d.Container == ContainerMatroska && matroskaAudioOK(a.Codec, true)) {
		return d
	}
	d.AudioCopy = false
	d.AudioCodec = "aac"
	if a.Channels > 2 {
		d.AudioCodec = "eac3"
	}
	d.AudioChannels = outputChannels(d.AudioCodec, a)
	d.Reason += "; audio " + a.Codec + " cannot be segmented, re-encoded to " + d.AudioCodec
	return d
}

// indexedCopyOpeningAllowed reports whether a copy HLS start may shorten its
// leading segments onto verified source keyframes in one continuous copy run.
// It enforces three player invariants:
//   - VOD only (!LiveInput && !ArchiveInput) so live playlist deadlines are untouched.
//   - Full steady segments (segDur >= DefaultSegmentDuration) on a title longer
//     than count*segDur so every opening cut is an interior keyframe and the
//     first VOD playlist response always carries >= 4 segments (>= 3 required
//     by Chrome native HLS) with a single matching init segment.
//   - Non-adaptive, non-ladder, non-resumed start at offset 0 so one continuous
//     copy run produces the entire opening with no restart or discontinuity.
func indexedCopyOpeningAllowed(req core.HLSRequest, d core.Decision, offset, span, segDur time.Duration) bool {
	return req.IndexedCopyOpening > 1 && req.IndexedCopyOpening <= replayOpeningCount &&
		(d.Container == ContainerFMP4 || d.Container == ContainerMatroska) && d.VideoCopy &&
		req.Resume == nil && req.SegmentDuration <= 0 && req.FirstSegmentAt == 0 &&
		offset == 0 && segDur >= DefaultSegmentDuration &&
		span > time.Duration(req.IndexedCopyOpening)*segDur &&
		!req.LiveInput && !req.ArchiveInput && !req.AdaptiveHLS && !req.QualityRungs
}

// verifiedIndexedCopyKeyframes reports whether points come from a verified
// container keyframe index covering the title so strict keyframe snapping
// places every segment (opening and steady) on a real keyframe. Android
// Matroska HLS keeps its established contract when callers supply pre-resolved
// keyframes without KeyframesSource metadata.
func verifiedIndexedCopyKeyframes(info core.MediaInfo, d core.Decision, points []core.KeyframePoint, fromIndex bool, span, segDur time.Duration) bool {
	if len(points) == 0 {
		return false
	}
	if d.AndroidMatroskaHLS && d.Container == ContainerMatroska {
		return true
	}
	if !fromIndex && !isVerifiedContainerKeyframeSource(info.KeyframesSource) {
		return false
	}
	if info.FormatStartTime != nil && (*info.FormatStartTime < -time.Millisecond || *info.FormatStartTime > 100*time.Millisecond) {
		return false
	}
	tailLimit := max(snapDriftSegments*max(segDur, DefaultSegmentDuration), 30*time.Second)
	return span-points[len(points)-1].Time <= tailLimit
}

func isVerifiedContainerKeyframeSource(src core.KeyframeIndexSource) bool {
	switch src {
	case core.KeyframeIndexMKVCues, core.KeyframeIndexMP4STSS, core.KeyframeIndexMP4SIDX:
		return true
	default:
		return false
	}
}
