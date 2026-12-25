package transcode

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Thumbnails builds sparse BIF preview indexes for releases while they
// stream. Extraction only ever reads a source handed to EnsureTrickplay
// (the loopback input of an active playback or warmup session): one
// fast-seek ffmpeg run per frame decodes a single (key)frame, so bytes
// are read around the requested frame only — never the whole file ahead
// of playback. Jobs run at most one per release under a small global
// cap, fill in bounded batches with pauses, and stop when the source
// stops answering (the session ended) or Close is called.
//
// It implements core.TrickplayProvider.
type Thumbnails struct {
	runner Runner
	ffmpeg string
	log    *slog.Logger

	interval     time.Duration
	width        int
	quality      int
	frameTimeout time.Duration
	batchFrames  int
	batchPause   time.Duration
	maxBytes     int64
	maxReleases  int
	retryBackoff time.Duration

	seekSheetTimeout time.Duration

	ctx    context.Context
	cancel context.CancelFunc
	sem    chan struct{}
	wg     sync.WaitGroup
	diskMu sync.Mutex // serializes cache replacement and trimming

	mu                  sync.Mutex
	entries             map[string]*thumbEntry
	running             map[string]*thumbJob
	seq                 uint64
	rev                 uint64
	closed              bool
	disabled            bool
	demand              bool
	cacheDir            string
	waitForPlayback     func(context.Context) (context.Context, func(), error)
	previewInput        func(context.Context, string) (string, func(), error)
	indexedPreviewInput func(context.Context, string, time.Duration) (string, func(), error)
	hardware            func(*core.StreamInfo) previewDecoder
	storedPreview       func(string) string
	storedPaths         map[string]*storedPath // by input, guarded by mu
}

var (
	_ core.TrickplayProvider  = (*Thumbnails)(nil)
	_ core.TrickplayInspector = (*Thumbnails)(nil)
)

const thumbReadBehind = 30 * time.Second

// ThumbOptions tunes a Thumbnails store. Runner and FFmpeg are required;
// zero limits take the defaults documented on each field.
type ThumbOptions struct {
	CacheDir            string
	OnDemand            bool
	Disabled            bool
	WaitForPlayback     func(context.Context) (context.Context, func(), error)
	PreviewInput        func(context.Context, string) (string, func(), error)
	IndexedPreviewInput func(context.Context, string, time.Duration) (string, func(), error)
	Hardware            func(*core.StreamInfo) previewDecoder
	// StoredPreview returns the path of a BIF another program already made for
	// a local input, or "". The file is only read and need not exist.
	StoredPreview func(input string) string

	Runner Runner
	FFmpeg string
	Logger *slog.Logger

	Interval      time.Duration // frame spacing (default 10s)
	Width         int           // thumbnail width px (default 320, Plex "sd")
	Quality       int           // ffmpeg -q:v (default 8 on demand, 7 otherwise)
	FrameTimeout  time.Duration // per-frame extraction cap (default 25s)
	BatchFrames   int           // frames per batch before a pause (default 12)
	BatchPause    time.Duration // pause between batches (default 4s)
	MaxConcurrent int           // global extraction jobs (default 2)
	MaxBytes      int64         // total stored JPEG bytes, LRU-evicted (default 256MiB)
	MaxReleases   int           // releases kept, LRU-evicted (default 32)
	RetryBackoff  time.Duration // pause before retrying a failed release (default 2m)

	SeekSheetTimeout time.Duration // seek sheet extraction cap (default 1350ms), also bounded by FrameTimeout
}

type thumbJob struct {
	cancel       context.CancelFunc
	canceled     bool
	pending      []core.TrickplaySource
	source       core.TrickplaySource
	tap          *previewTap
	previewDirty bool
	previewDone  bool
}

type thumbEntry struct {
	local           bool
	previewRestored bool
	storedLoaded    bool
	frames          map[time.Duration][]byte
	slotTimes       []time.Duration
	fallback        []byte
	duration        time.Duration
	availableUntil  time.Duration // latest playback position reported (it moves back on a seek)
	interval        time.Duration
	complete        bool
	dead            bool // generation failed with nothing to show
	warned          bool // log give-up once while this release is cached
	failedSlots     map[time.Duration]bool
	sheetFailures   map[time.Duration]uint8
	retryAt         time.Time
	bytes           int64
	seq             uint64
	revision        uint64
}

// NewThumbnails builds an empty thumbnail store. Call Close on shutdown.
func NewThumbnails(o ThumbOptions) *Thumbnails {
	if o.Runner == nil {
		o.Runner = ExecRunner{}
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Interval <= 0 {
		o.Interval = core.TrickplayDefaultInterval
	}
	if o.Width <= 0 {
		o.Width = core.TrickplayDefaultWidth
	}
	if o.Quality <= 0 {
		o.Quality = 7
		if o.OnDemand {
			o.Quality = 8
		}
	}
	if o.FrameTimeout <= 0 {
		o.FrameTimeout = 25 * time.Second
	}
	if o.SeekSheetTimeout <= 0 {
		o.SeekSheetTimeout = 1350 * time.Millisecond
	}
	if o.BatchFrames <= 0 {
		o.BatchFrames = 12
	}
	if o.BatchPause < 0 {
		o.BatchPause = 0
	} else if o.BatchPause == 0 {
		o.BatchPause = 4 * time.Second
	}
	if o.OnDemand {
		o.MaxConcurrent = 1
	} else if o.MaxConcurrent <= 0 {
		o.MaxConcurrent = 2
	}
	if o.MaxBytes <= 0 {
		o.MaxBytes = 256 << 20
	}
	if o.MaxReleases <= 0 {
		o.MaxReleases = 32
	}
	if o.RetryBackoff <= 0 {
		o.RetryBackoff = 2 * time.Minute
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Thumbnails{
		disabled: o.Disabled, demand: o.OnDemand, cacheDir: o.CacheDir, waitForPlayback: o.WaitForPlayback, previewInput: o.PreviewInput, indexedPreviewInput: o.IndexedPreviewInput, hardware: o.Hardware, storedPreview: o.StoredPreview,
		runner: o.Runner, ffmpeg: o.FFmpeg, log: o.Logger.With("component", "trickplay"),
		interval: o.Interval, width: o.Width, quality: o.Quality,
		frameTimeout: o.FrameTimeout, batchFrames: o.BatchFrames, batchPause: o.BatchPause,
		maxBytes: o.MaxBytes, maxReleases: o.MaxReleases, retryBackoff: o.RetryBackoff,
		ctx: ctx, cancel: cancel, sem: make(chan struct{}, o.MaxConcurrent),
		entries: map[string]*thumbEntry{}, running: map[string]*thumbJob{},
		seekSheetTimeout: o.SeekSheetTimeout,
	}
}

// Close stops all generation and waits for jobs to finish.
func (t *Thumbnails) Close() error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil
	}
	t.closed = true
	t.mu.Unlock()
	t.cancel()
	t.wg.Wait()
	return nil
}

// PreviewInterval and PreviewWidth describe the grid the shared provider
// generates. Callers compose sheets from these values instead of assuming a
// second thumbnail cache.
func (t *Thumbnails) PreviewInterval() time.Duration {
	if t == nil || t.interval <= 0 {
		return 0
	}
	return t.interval
}

func (t *Thumbnails) PreviewWidth() int {
	if t == nil || t.width <= 0 {
		return 0
	}
	return t.width
}

// SetFFmpeg updates the FFmpeg executable used for future thumbnail and seek
// preview extraction runs.
func (t *Thumbnails) SetFFmpeg(path string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.ffmpeg = path
	t.mu.Unlock()
}

func (t *Thumbnails) ffmpegPath() string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.ffmpeg
}

// EnsureTrickplay implements core.TrickplayProvider.
func (t *Thumbnails) EnsureTrickplay(_ context.Context, src core.TrickplaySource) {
	if src.ReleaseID == "" || src.InputURL == "" || t.ffmpegPath() == "" || (len(src.Info.Streams) > 0 && src.Info.Video() == nil) {
		return
	}
	if src.Info.Duration > core.TrickplayMaxDuration {
		return
	}
	if t.demand && src.Request == nil {
		return
	}
	if src.Request != nil {
		request, ok := core.BoundTrickplayRequest(src.Info.Duration, t.interval, *src.Request)
		if !ok {
			return
		}
		src.Request = &request
	}
	t.mu.Lock()
	if t.closed || t.disabled || (t.demand && len(t.running) >= t.maxReleases && t.running[src.ReleaseID] == nil) {
		t.mu.Unlock()
		return
	}
	e := t.entryLocked(src.ReleaseID)
	if src.LocalLifetime != nil && t.demand {
		e.local = true
		req := *src.Request
		req.Start -= req.Start % t.interval
		src.Request = &req
	}
	if t.demand && e.duration != src.Info.Duration {
		t.updatePreviewDurationLocked(src.ReleaseID, e, src.Info.Duration)
	} else if src.Info.Duration > 0 {
		e.duration = src.Info.Duration
	}
	// Follow the latest position, backwards too: after a seek back the
	// frames there are read again, and those it skipped are still missing.
	if src.AvailableUntil > 0 {
		e.availableUntil = src.AvailableUntil
	}
	if t.demand && t.trickplayFailedLocked(e, src.Request) {
		t.mu.Unlock()
		return
	}
	if job := t.running[src.ReleaseID]; job != nil {
		if t.demand {
			job.enqueuePreview(src, t.interval)
		} else if job.canceled {
			job.pending = []core.TrickplaySource{src}
		}
		t.mu.Unlock()
		return
	}
	if !t.demand && (e.complete || time.Now().Before(e.retryAt)) {
		t.mu.Unlock()
		return
	}
	e.dead = false
	jobCtx, cancel := context.WithCancel(t.ctx)
	t.running[src.ReleaseID] = &thumbJob{cancel: cancel, source: src}
	t.evictLocked(src.ReleaseID)
	t.wg.Add(1)
	t.mu.Unlock()
	go t.generate(jobCtx, src)
}

func (t *Thumbnails) updatePreviewDurationLocked(key string, entry *thumbEntry, duration time.Duration) {
	entry.duration = duration
	for at, frame := range entry.frames {
		if at >= duration {
			delete(entry.frames, at)
			entry.bytes -= int64(len(frame))
		}
	}
	for at := range entry.failedSlots {
		if at >= duration {
			delete(entry.failedSlots, at)
		}
	}
	for at := range entry.sheetFailures {
		if at >= duration {
			delete(entry.sheetFailures, at)
		}
	}
	if len(entry.failedSlots) == 0 {
		entry.dead = false
	}
	t.bumpRevisionLocked(entry)
	if job := t.running[key]; job != nil {
		// Reconcile the queued ranges and cancel the extraction using the old bounds.
		job.canceled = true
		job.cancel()
		pending := job.pending[:0]
		for _, next := range job.pending {
			request, ok := core.ClipTrickplayRange(duration, t.interval, *next.Request)
			if !ok {
				continue
			}
			next.Info.Duration = duration
			next.Request = &request
			pending = append(pending, next)
		}
		job.pending = pending
	}
}

// CancelTrickplay stops the active extraction for a release. Playback calls
// this after the last viewer session for that release ends.
func (t *Thumbnails) CancelTrickplay(releaseID string) {
	t.mu.Lock()
	if e := t.entries[releaseID]; t.demand && e != nil {
		e.failedSlots = nil
		e.sheetFailures = nil
		// A new playback may have a readable source. An HTTP retry during
		// the same playback cannot restart a failed job.
		e.dead = false
		e.retryAt = time.Time{}
	}
	if job := t.running[releaseID]; job != nil {
		job.canceled = true
		job.pending = nil
		job.cancel()
	}
	t.mu.Unlock()
}

func (t *Thumbnails) TrickplayFailed(releaseID string, request *core.TrickplayRequest) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.trickplayFailedLocked(t.entries[releaseID], request)
}

func (t *Thumbnails) trickplayFailedLocked(e *thumbEntry, request *core.TrickplayRequest) bool {
	if e == nil || request == nil || e.dead {
		return e != nil && e.dead
	}
	if request.EarlyFrame {
		bounded, ok := core.BoundTrickplayRequest(e.duration, t.interval, *request)
		if !ok {
			return false
		}
		start := bounded.Start - bounded.Start%t.interval
		for i := range bounded.Slots {
			at := start + time.Duration(i)*t.interval
			if len(e.frames[at]) != 0 || e.sheetFailures[at] < maxSheetFailures {
				return false
			}
		}
		return true
	}
	if e.dead || len(e.failedSlots) == 0 {
		return e.dead
	}
	if request.Coarse {
		// A full index needs every coarse frame.
		for at := range e.failedSlots {
			if at >= 0 && at < e.duration && at%core.TrickplayCoarseInterval == 0 {
				return true
			}
		}
		return false
	}
	// The caller has already checked for usable images. Retry only if
	// this window has failed slots and still has some work left.
	failed := false
	for _, at := range t.requestedPreviewSlots(e.duration, *request, e.local) {
		if e.failedSlots[at] {
			failed = true
		} else if len(e.frames[at]) == 0 {
			return false
		}
	}
	return failed
}

// TrickplayAvailable implements core.TrickplayProvider.
func (t *Thumbnails) TrickplayAvailable(releaseID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.entries[releaseID]
	job := t.running[releaseID]
	return !t.closed && !t.disabled && ok && !e.dead &&
		(len(e.frames) > 0 || len(e.fallback) > 0 || job != nil && (!job.canceled || len(job.pending) > 0))
}

// TrickplayBIF implements core.TrickplayProvider.
func (t *Thumbnails) TrickplayBIF(releaseID string) ([]byte, bool) {
	t.mu.Lock()
	e, ok := t.entries[releaseID]
	if t.disabled || !ok || e.dead {
		t.mu.Unlock()
		return nil, false
	}
	t.touchLocked(e)
	frames := e.snapshotLocked()
	if t.demand {
		frames = make([]BIFFrame, 0)
		for _, tm := range intervalSlots(e.duration, core.TrickplayCoarseInterval) {
			raw := e.frames[tm]
			if len(raw) == 0 {
				t.mu.Unlock()
				return nil, false
			}
			frames = append(frames, BIFFrame{Time: tm, JPEG: raw})
		}
	}
	t.mu.Unlock()
	if len(frames) == 0 {
		return nil, false
	}
	data, err := MarshalBIF(frames)
	if err != nil {
		return nil, false
	}
	return data, true
}

// TrickplayFrame implements core.TrickplayProvider.
func (t *Thumbnails) TrickplayFrame(releaseID string, at time.Duration) ([]byte, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.entries[releaseID]
	if t.disabled || !ok || e.dead {
		return nil, false
	}
	t.touchLocked(e)
	if e.local {
		frame := e.frames[at-at%t.interval]
		return append([]byte(nil), frame...), len(frame) != 0
	}
	var best, first time.Duration
	found, haveFirst := false, false
	for tm := range e.frames {
		if !haveFirst || tm < first {
			first, haveFirst = tm, true
		}
		if tm <= at && (!found || tm > best) {
			best, found = tm, true
		}
	}
	switch {
	case found:
		if t.demand && best < at-at%core.TrickplayCoarseInterval {
			return nil, false
		}
		return append([]byte(nil), e.frames[best]...), true
	case len(e.fallback) > 0:
		return append([]byte(nil), e.fallback...), true
	case haveFirst && !t.demand:
		return append([]byte(nil), e.frames[first]...), true
	}
	return nil, false
}

// SetTrickplayFallback implements core.TrickplayProvider.
func (t *Thumbnails) SetTrickplayFallback(releaseID string, jpeg []byte) {
	if releaseID == "" || !IsJPEG(jpeg) {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed || t.disabled {
		return
	}
	e := t.entryLocked(releaseID)
	if bytes.Equal(e.fallback, jpeg) {
		return
	}
	if t.demand && !t.reservePreviewBytesLocked(releaseID, int64(len(jpeg)-len(e.fallback))) {
		return
	}
	e.bytes -= int64(len(e.fallback))
	e.fallback = append([]byte(nil), jpeg...)
	e.bytes += int64(len(jpeg))
	if !t.demand {
		e.dead = false
	}
	t.bumpRevisionLocked(e)
	t.evictLocked(releaseID)
}

// TrickplayState implements core.TrickplayInspector without starting work.
func (t *Thumbnails) TrickplayState(releaseID string, duration time.Duration) (core.TrickplayState, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.entries[releaseID]
	if t.disabled || !ok || e.dead {
		return core.TrickplayState{}, false
	}
	sample := e.sampleJPEGLocked()
	if len(sample) == 0 {
		return core.TrickplayState{}, false
	}
	t.touchLocked(e)
	return core.TrickplayState{
		SampleJPEG:    sample,
		CoverageUntil: e.coverageUntilLocked(duration),
		Revision:      e.revision,
		Generating:    t.running[releaseID] != nil,
	}, true
}

// TrickplaySheetSnapshot implements core.TrickplayInspector without starting work.
func (t *Thumbnails) TrickplaySheetSnapshot(releaseID string, duration time.Duration, startSlot, slotCount int) (core.TrickplaySheetSnapshot, bool) {
	if startSlot < 0 || slotCount <= 0 {
		return core.TrickplaySheetSnapshot{}, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.entries[releaseID]
	if t.disabled || !ok || e.dead {
		return core.TrickplaySheetSnapshot{}, false
	}
	sample := e.sampleJPEGLocked()
	if len(sample) == 0 {
		return core.TrickplaySheetSnapshot{State: core.TrickplayState{Generating: t.running[releaseID] != nil}}, false
	}
	t.touchLocked(e)
	cells := make([][]byte, slotCount)
	fallback, drawn := false, false
	for i := 0; i < slotCount; i++ {
		if raw := e.realFrameLocked(startSlot + i); len(raw) > 0 {
			cells[i] = raw
			drawn = true
			continue
		}
		fallback = true
		if t.demand {
			at := time.Duration(startSlot+i) * t.interval
			if raw := e.frames[at-at%core.TrickplayCoarseInterval]; len(raw) > 0 {
				cells[i] = raw
				drawn = true
				continue
			}
		}
		if len(e.fallback) > 0 {
			cells[i] = e.fallback
			drawn = true
		}
	}
	var nearest []byte
	if t.demand && !drawn {
		middle := time.Duration(startSlot+slotCount/2) * t.interval
		var closest time.Duration
		for at, frame := range e.frames {
			if len(frame) > 0 && (len(nearest) == 0 || (at-middle).Abs() < (closest-middle).Abs() ||
				(at-middle).Abs() == (closest-middle).Abs() && at < closest) {
				nearest, closest = frame, at
			}
		}
	}
	return core.TrickplaySheetSnapshot{
		State: core.TrickplayState{
			SampleJPEG:    sample,
			CoverageUntil: e.coverageUntilLocked(duration),
			Revision:      e.revision,
			Generating:    t.running[releaseID] != nil,
		},
		NearestJPEG: nearest,
		Cells:       cells,
		Fallback:    fallback,
		Drawn:       drawn,
	}, true
}

// entryLocked returns (creating if needed) the entry for a release.
func (t *Thumbnails) entryLocked(releaseID string) *thumbEntry {
	e, ok := t.entries[releaseID]
	if !ok {
		e = &thumbEntry{frames: map[time.Duration][]byte{}, interval: t.interval, local: strings.HasPrefix(releaseID, core.LocalTrickplayCachePrefix)}
		t.entries[releaseID] = e
	}
	t.touchLocked(e)
	return e
}

func (t *Thumbnails) touchLocked(e *thumbEntry) {
	t.seq++
	e.seq = t.seq
}

func (t *Thumbnails) bumpRevisionLocked(e *thumbEntry) {
	t.rev++
	e.revision = t.rev
}

func (e *thumbEntry) sampleJPEGLocked() []byte {
	if raw := e.frames[0]; len(raw) > 0 {
		return raw
	}
	var first time.Duration
	var sample []byte
	for tm, raw := range e.frames {
		if len(raw) == 0 {
			continue
		}
		if sample == nil || tm < first {
			first, sample = tm, raw
		}
	}
	if len(sample) > 0 {
		return sample
	}
	return e.fallback
}

func (e *thumbEntry) realFrameLocked(slotIdx int) []byte {
	if slotIdx < 0 || e.interval <= 0 || len(e.frames) == 0 {
		return nil
	}
	if slotIdx < len(e.slotTimes) {
		if tm := e.slotTimes[slotIdx]; tm >= 0 {
			if raw := e.frames[tm]; len(raw) > 0 {
				return raw
			}
		}
		if slotIdx > 0 {
			return nil
		}
		// Slot 0 may have its first keyframe slightly after 0.
		var first time.Duration
		var found []byte
		for tm, raw := range e.frames {
			if tm >= 0 && tm < e.interval && len(raw) > 0 && (found == nil || tm < first) {
				first, found = tm, raw
			}
		}
		return found
	}
	at := time.Duration(slotIdx) * e.interval
	if raw := e.frames[at]; len(raw) > 0 {
		return raw
	}
	if slotIdx == 0 {
		var first time.Duration
		var found []byte
		for tm, raw := range e.frames {
			if tm >= 0 && tm < e.interval && len(raw) > 0 && (found == nil || tm < first) {
				first, found = tm, raw
			}
		}
		return found
	}
	low := at - e.interval
	var best time.Duration
	var found []byte
	for tm, raw := range e.frames {
		if tm > low && tm <= at && len(raw) > 0 && (found == nil || tm > best) {
			best, found = tm, raw
		}
	}
	return found
}

func (e *thumbEntry) coverageUntilLocked(duration time.Duration) time.Duration {
	if duration <= 0 {
		duration = e.duration
	}
	if len(e.frames) == 0 {
		return 0
	}
	count := core.TrickplayCellCount(duration, e.interval)
	contiguous := 0
	for slot := 0; slot < count; slot++ {
		if len(e.realFrameLocked(slot)) == 0 {
			break
		}
		contiguous++
	}
	if contiguous == 0 {
		return 0
	}
	cov := time.Duration(contiguous) * e.interval
	if cov > duration {
		cov = duration
	}
	return cov
}

// snapshotLocked lists the frames for a BIF build: real frames plus, when
// a fallback still and a duration are known, fallback frames filling the
// not-yet-generated interval slots so the index spans the title.
func (e *thumbEntry) snapshotLocked() []BIFFrame {
	frames := make([]BIFFrame, 0, len(e.frames))
	for tm, jpeg := range e.frames {
		frames = append(frames, BIFFrame{Time: tm, JPEG: jpeg})
	}
	if len(e.fallback) > 0 && e.duration > 0 && e.interval > 0 {
		for _, slot := range intervalSlots(e.duration, e.interval) {
			if _, ok := e.frames[slot]; ok {
				continue
			}
			covered := false
			for _, f := range frames {
				if f.Time > slot-e.interval/2 && f.Time <= slot+e.interval/2 {
					covered = true
					break
				}
			}
			if !covered {
				frames = append(frames, BIFFrame{Time: slot, JPEG: e.fallback})
			}
		}
	}
	sort.Slice(frames, func(i, j int) bool { return frames[i].Time < frames[j].Time })
	return frames
}

// reservePreviewBytesLocked makes room without dropping the active release's
// saved coverage. A slot that does not fit stays missing and retryable.
func (t *Thumbnails) reservePreviewBytesLocked(key string, extra int64) bool {
	if t.entries[key].bytes+extra > t.maxBytes {
		return false
	}
	return t.evictForBytesLocked(key, extra)
}

// evictLocked drops least recently used entries that are neither generating
// nor the entry the caller is using.
func (t *Thumbnails) evictLocked(keep string) {
	t.evictForBytesLocked(keep, 0)
}

func (t *Thumbnails) evictForBytesLocked(keep string, extra int64) bool {
	total := extra
	for _, entry := range t.entries {
		total += entry.bytes
	}
	for total > t.maxBytes || len(t.entries) > t.maxReleases {
		victim, victimSeq := "", uint64(0)
		for id, e := range t.entries {
			if id == keep || t.running[id] != nil {
				continue
			}
			if victim == "" || e.seq < victimSeq {
				victim, victimSeq = id, e.seq
			}
		}
		if victim == "" {
			break
		}
		total -= t.entries[victim].bytes
		delete(t.entries, victim)
	}
	return total <= t.maxBytes
}

// intervalSlots is the frame grid for a duration: 0, interval, 2*interval…
func intervalSlots(duration, interval time.Duration) []time.Duration {
	count := core.TrickplayCellCount(duration, interval)
	if count == 0 {
		return nil
	}
	out := make([]time.Duration, count)
	for i := range out {
		out[i] = time.Duration(i) * interval
	}
	return out
}

// planFrames picks the extraction time for each interval slot. With a
// container keyframe index it uses the last keyframe at or before each
// slot boundary, keeping extraction behind the already-read playback
// position. Without keyframes it uses the interval grid.
func planFrames(duration, interval time.Duration, keyframes []core.KeyframePoint) []time.Duration {
	extract, _ := slotPlan(duration, interval, keyframes)
	return extract
}

func slotPlan(duration, interval time.Duration, keyframes []core.KeyframePoint) (extract, slotTimes []time.Duration) {
	kfs := make([]core.KeyframePoint, 0, len(keyframes))
	for _, kf := range keyframes {
		if kf.Time >= 0 {
			kfs = append(kfs, kf)
		}
	}
	sort.Slice(kfs, func(i, j int) bool { return kfs[i].Time < kfs[j].Time })
	if duration <= 0 && len(kfs) > 0 {
		duration = kfs[len(kfs)-1].Time + interval
	}
	slots := intervalSlots(duration, interval)
	if len(kfs) == 0 {
		return slots, slots
	}
	out := make([]time.Duration, 0, len(slots))
	mapped := make([]time.Duration, len(slots))
	ki := 0
	for idx, slot := range slots {
		mapped[idx] = -1
		for ki+1 < len(kfs) && kfs[ki+1].Time <= slot {
			ki++
		}
		if kfs[ki].Time <= slot {
			if slot-kfs[ki].Time <= interval {
				mapped[idx] = kfs[ki].Time
			}
			if len(out) == 0 || kfs[ki].Time > out[len(out)-1] {
				out = append(out, kfs[ki].Time)
			}
		}
	}
	return out, mapped
}

// thumbArgs builds the ffmpeg invocation for one frame: an input-side
// seek (keyframe seek over the range-capable loopback source), a single
// decoded frame, scaled to the BIF width on one thread, MJPEG to stdout.
func thumbArgs(input string, at time.Duration, width, quality int) []string {
	ss := strconv.FormatFloat(at.Seconds(), 'f', 3, 64)
	vf := fmt.Sprintf("scale=%d:-2,format=yuvj420p", width)
	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error", "-threads", "1"}
	args = append(args, inputSafetyArgs(input, false)...)
	return append(args,
		"-ss", ss, "-i", input,
		"-frames:v", "1", "-vf", vf,
		"-q:v", strconv.Itoa(quality),
		"-f", "image2pipe", "-vcodec", "mjpeg", "pipe:1",
	)
}

// extractFrame decodes one thumbnail at at. An empty result with a nil
// error means the input ended before at (no frame decoded).
func (t *Thumbnails) extractFrame(ctx context.Context, input string, at time.Duration) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, t.frameTimeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	err := t.runner.Run(ctx, Command{
		Path:   t.ffmpegPath(),
		Args:   thumbArgs(input, at, t.width, t.quality),
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 200 {
			msg = msg[len(msg)-200:]
		}
		return nil, fmt.Errorf("ffmpeg thumbnail at %s: %w: %s", at, err, msg)
	}
	if stdout.Len() == 0 {
		return nil, nil
	}
	if !IsJPEG(stdout.Bytes()) {
		return nil, fmt.Errorf("ffmpeg thumbnail at %s: not a JPEG (%d bytes)", at, stdout.Len())
	}
	return stdout.Bytes(), nil
}

// generate fills one release's frames in batches until the plan is
// complete, the source stops answering, or the store closes.
func (t *Thumbnails) generate(ctx context.Context, src core.TrickplaySource) {
	defer t.wg.Done()
	if src.LocalLifetime != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		stop := context.AfterFunc(src.LocalLifetime, cancel)
		defer stop()
		if src.LocalLifetime.Err() != nil {
			cancel()
		}
	}
	defer func() {
		t.mu.Lock()
		job := t.running[src.ReleaseID]
		job.cancel()
		delete(t.running, src.ReleaseID)
		// Restart only after the canceled extraction has exited. Keep the waitgroup
		// reservation across the handoff so Close cannot return before the restart.
		entry := t.entries[src.ReleaseID]
		if len(job.pending) > 0 && !t.closed && !t.disabled && (entry == nil || (!entry.dead && !time.Now().Before(entry.retryAt))) {
			next := job.pending[0]
			if t.demand {
				next, job.pending = takePreviewWindow(job.pending, t.interval)
			} else {
				job.pending = job.pending[1:]
			}
			jobCtx, cancel := context.WithCancel(t.ctx)
			t.running[src.ReleaseID] = &thumbJob{cancel: cancel, source: next, pending: job.pending}
			t.wg.Add(1)
			go t.generate(jobCtx, next)
		}
		t.mu.Unlock()
	}()
	if t.demand {
		defer t.finishPreviewJob(src)
	}
	select {
	case t.sem <- struct{}{}:
		defer func() { <-t.sem }()
	case <-ctx.Done():
		return
	}
	if t.demand {
		t.generateRequested(ctx, src)
		return
	}
	plan, slotTimes := slotPlan(src.Info.Duration, t.interval, src.Info.Keyframes)
	if len(slotTimes) > 0 {
		t.mu.Lock()
		if e, ok := t.entries[src.ReleaseID]; ok {
			e.slotTimes = slotTimes
		}
		t.mu.Unlock()
	}
	failures := 0
	for {
		// Next missing batch.
		t.mu.Lock()
		e, ok := t.entries[src.ReleaseID]
		if !ok {
			t.mu.Unlock()
			return
		}
		availableUntil := e.availableUntil
		oldestAllowed := availableUntil - thumbReadBehind
		if oldestAllowed < 0 {
			oldestAllowed = 0
		}
		var batch []time.Duration
		for _, slot := range plan {
			if slot > availableUntil || slot < oldestAllowed {
				continue
			}
			if _, have := e.frames[slot]; !have {
				batch = append(batch, slot)
				if len(batch) >= t.batchFrames {
					break
				}
			}
		}
		t.mu.Unlock()
		if len(batch) == 0 {
			// Complete only when every planned frame exists: frames skipped
			// outside the read-behind window (a resume, a seek, a wait for a
			// job slot) are made when playback reads there again.
			t.mu.Lock()
			e, ok := t.entries[src.ReleaseID]
			complete := ok && e.duration > 0 && missingFrames(e, plan, e.duration) == 0
			t.mu.Unlock()
			t.finish(src.ReleaseID, complete, "")
			return
		}
		for _, slot := range batch {
			if ctx.Err() != nil || src.Current != nil && !src.Current() {
				return
			}
			jpeg, err := t.extractFrame(ctx, backgroundReadURL(src.InputURL), slot)
			switch {
			case err != nil:
				if ctx.Err() != nil {
					return
				}
				failures++
				t.log.Debug("thumbnail extraction failed", "release", src.ReleaseID, "at", slot, "err", err)
				if failures >= 3 {
					t.finish(src.ReleaseID, false, "extraction failing")
					return
				}
				continue
			case len(jpeg) == 0:
				// End of input: nothing at or after this slot exists. The
				// release is complete if every earlier frame was made.
				t.mu.Lock()
				e, ok := t.entries[src.ReleaseID]
				complete := ok && missingFrames(e, plan, slot) == 0
				t.mu.Unlock()
				t.finish(src.ReleaseID, complete, "")
				return
			}
			if src.Current != nil && !src.Current() {
				return
			}
			failures = 0
			t.mu.Lock()
			if e, ok := t.entries[src.ReleaseID]; ok {
				if old, have := e.frames[slot]; !have || !bytes.Equal(old, jpeg) {
					if have {
						e.bytes -= int64(len(old))
					}
					e.frames[slot] = jpeg
					e.bytes += int64(len(jpeg))
					t.bumpRevisionLocked(e)
				}
				t.touchLocked(e)
				t.evictLocked(src.ReleaseID)
			}
			t.mu.Unlock()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(t.batchPause):
		}
	}
}

// missingFrames counts planned slots before end that have no frame.
func missingFrames(e *thumbEntry, plan []time.Duration, end time.Duration) int {
	n := 0
	for _, slot := range plan {
		if slot >= end {
			break
		}
		if _, ok := e.frames[slot]; !ok {
			n++
		}
	}
	return n
}

// backgroundReadURL selects the loopback handler's prefetch-priority path;
// thumbnail misses must never compete with live playback article reads.
// The query is loopback protocol only: a local file path must reach ffmpeg
// untouched, or it stops naming a file on disk.
func backgroundReadURL(input string) string {
	if !isNetworkURL(input) {
		return input
	}
	sep := "?"
	if strings.Contains(input, "?") {
		sep = "&"
	}
	return input + sep + "background=1"
}

// finish marks a release complete, or failed (with a retry backoff; a
// release with no frames and no fallback stops being advertised).
func (t *Thumbnails) finish(releaseID string, complete bool, why string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.entries[releaseID]
	if !ok {
		return
	}
	if complete {
		e.complete = true
		e.retryAt = time.Time{}
		t.log.Debug("thumbnails complete", "release", releaseID, "frames", len(e.frames))
		return
	}
	if why == "" {
		// This is a progressive stop at the current playback read frontier,
		// not an extraction failure. A later timeline update can extend it.
		e.retryAt = time.Time{}
		return
	}
	e.retryAt = time.Now().Add(t.retryBackoff)
	if len(e.frames) == 0 && len(e.fallback) == 0 {
		t.markPreviewFailedLocked(releaseID, e, why)
		return
	}
	t.log.Debug("thumbnail generation paused", "release", releaseID, "why", why, "frames", len(e.frames))
}

func (t *Thumbnails) markPreviewFailedLocked(releaseID string, e *thumbEntry, why string) {
	e.dead = true
	if !e.warned {
		e.warned = true
		t.log.Warn("Could not make seek previews for this release", "release", releaseID, "reason", why)
	}
}
