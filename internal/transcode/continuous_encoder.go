package transcode

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/hoststat"
	"github.com/braedonsaunders/ether/internal/logredact"
)

var _ ContinuousRunner = (*Manager)(nil)

type continuousEncoder struct {
	speed   atomic.Uint64
	retunes continuousRetunes
	skipped int64 // input ticks lost to restarts; scheduler only
	*continuousProcess
	closeOnce     sync.Once
	mu            sync.Mutex
	child         *continuousChild
	fatalErr      error
	forceCPU      bool
	gpuFailover   hardwareFailover
	hasRTXFailure bool
	rtxFailed     continuousRTXAttemptKey
	req           EncoderRequest
	dir           string // its own folder, or empty while it needs none (makeDir)
	frames        chan RawFrame
	writeMu       chan struct{}
	tick          int64
	workers       sync.WaitGroup
	index         *continuousSegmentIndex
	stream        *continuousFanout
	store         *continuousStore
	m             *Manager
	hw            *hardwareState
	slot          *transcodeSlot
}

func (e *continuousEncoder) hardware() *hardwareState {
	if e != nil && e.hw != nil {
		return e.hw
	}
	if e != nil && e.m != nil {
		return e.m.hardware()
	}
	return emptyHardwareState
}

func (e *continuousEncoder) SetSlotGroup(multiviewGroup string) {
	e.m.setSlotGroup(e.slot, multiviewGroup)
}

func (e *continuousEncoder) setChild(c *continuousChild) {
	if c != nil && e.index != nil {
		e.index.beginGeneration(c.startSeq)
	}
	e.mu.Lock()
	e.child = c
	if c != nil && c.proc != nil && e.continuousProcess != nil {
		e.continuousProcess.proc = c.proc.proc
		e.continuousProcess.sockets = c.proc.sockets
		e.continuousProcess.done = c.proc.done
		e.continuousProcess.stderr = c.proc.stderr
	}
	e.mu.Unlock()
}

func (e *continuousEncoder) currentChild() *continuousChild {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.child
}

func (e *continuousEncoder) fail(err error) {
	e.mu.Lock()
	if e.fatalErr == nil {
		e.fatalErr = err
	}
	e.mu.Unlock()
	e.cancel()
}

func (e *continuousEncoder) writeError() error {
	e.mu.Lock()
	err := e.fatalErr
	c := e.child
	e.mu.Unlock()
	if err != nil {
		return err
	}
	if c != nil && c.proc != nil {
		return c.proc.writeError()
	}
	return io.ErrClosedPipe
}

func (e *continuousEncoder) recoverFromEncoderFailure(child **continuousChild, tick int64) error {
	old := *child
	err := old.failure()
	if !old.rtx && (!old.hardware || e.forceCPU) || e.req.Route != "" {
		return err
	}
	if old.rtx {
		e.recordRTXFailure(old.attemptKey)
	} else {
		e.gpuFailover.rejectEncoderFailure(e.m, runSpec{Accel: old.accel}, nil, err.Error(), "live hardware encoder failed")
	}
	e.m.log.Warn("continuous encoder exited; retrying", "session", e.req.SessionID, "tick", tick, "err", err)
	old.retire()
	// Nothing the old run still has in flight may arrive after this. Include
	// every fully published pair before choosing the replacement sequence.
	e.store.fence()
	e.index.refresh()

	resumeSeq := e.index.nextSeq()
	baseStart, _ := continuousSegmentFrames(e.req.Source, e.req.SegmentDuration, e.req.LiveSource, e.req.StartSeq)
	resumeStart, _ := continuousSegmentFrames(e.req.Source, e.req.SegmentDuration, e.req.LiveSource, resumeSeq)
	tsOffsetTick := resumeStart - baseStart
	replacement, startErr := e.startOrdinaryChild(resumeSeq, tick, tsOffsetTick)
	if startErr != nil {
		return startErr
	}
	e.setChild(replacement)
	e.index.setBandwidth(e.ordinaryBandwidthBps())
	*child = replacement
	// The pictures the old run held are lost, so the segments resume that much
	// later on the input's clock. Cuts and policy follow the media.
	e.skipped = tick - tsOffsetTick
	return nil
}

// StartEncoder starts a fixed rendition. Scaling stays in ffmpeg (one scale per
// rendition); callers send the same largest working frame to every rendition.
func (m *Manager) StartEncoder(ctx context.Context, r EncoderRequest) (ContinuousEncoder, error) {
	if m.videoEncodeBlocked() {
		return nil, ErrVideoTranscodingDisabled
	}
	if e := validateRaw(r.Source); e != nil {
		return nil, e
	}
	if r.SegmentDuration == 0 {
		r.SegmentDuration = 4 * time.Second
	}
	if (r.SegmentDuration != 4*time.Second && r.SegmentDuration != 2*time.Second && r.SegmentDuration != time.Second) || r.DVRWindow < 0 {
		return nil, errors.New("transcode: invalid segment or DVR duration")
	}
	if r.Decision.VideoCodec != "" && r.Decision.VideoCodec != "h264" && r.Decision.VideoCodec != "hevc" {
		return nil, errors.New("transcode: unsupported continuous codec")
	}
	if r.Decision.AudioCodec != "" && r.Decision.AudioCodec != "aac" {
		return nil, errors.New("transcode: continuous output requires AAC")
	}
	startSchedulerWatch(m.log)
	ctx, slot, release, e := m.acquireChannelSlot(ctx, r)
	if e != nil {
		return nil, e
	}
	if r.Grant == nil && m.channels != nil {
		// Ordinary renditions hold no reservation of their own; count them.
		r.Grant = m.chargeChannelEncoder(r)
		releaseSlot := release
		release = func() { releaseSlot(); r.Grant.Release() }
	}
	ok := false
	defer func() {
		if !ok {
			release()
		}
	}()
	if r.StartSeq < 0 {
		r.StartSeq = 0
	}
	if r.SessionID == "" {
		r.SessionID = randomHex(12)
	}
	encCtx, encCancel := context.WithCancel(ctx)
	depth, releaseLookahead := ReserveRawLookahead(r.Source, 1, encoderLookahead(r.Source))
	defer func() {
		if !ok {
			releaseLookahead()
		}
	}()
	enc := &continuousEncoder{
		continuousProcess: &continuousProcess{ctx: encCtx, cancel: encCancel, done: make(chan struct{}), stderr: newTailBuffer(24)},
		req:               r,
		frames:            make(chan RawFrame, depth),
		writeMu:           make(chan struct{}, 1),
		stream:            newContinuousFanout(),
		m:                 m,
		hw:                m.hardware(),
		slot:              slot,
	}
	enc.index = newContinuousSegmentIndex(enc)
	if r.DVRCache == nil {
		if e := enc.makeDir(); e != nil { // the store writes its files there
			encCancel()
			return nil, e
		}
	}
	// Clients read the live window from memory, never from the disk.
	enc.store, e = newBudgetedContinuousStore(enc.dir, enc.index.memoryCount(), enc.index.kick, r.DVRCache, r.DVRWindow > 0)
	if e != nil {
		encCancel()
		_ = os.RemoveAll(enc.dir)
		return nil, e
	}
	enc.store.onDestroy = func() {
		if enc.dir != "" {
			_ = removeAllRetry(enc.dir)
		}
	}
	defer func() {
		if !ok {
			encCancel()
			enc.store.close()
		}
	}()

	child, e := enc.startGeneration(r.StartSeq, 0, 0)
	if e != nil {
		return nil, e
	}

	cleanup := sync.OnceFunc(func() {
		release()
		enc.stream.close()
		enc.index.refresh()
		enc.store.close()
	})

	go enc.index.watch()

	g, startup, steady := continuousLadder(r.Source, r.SegmentDuration, r.LiveSource)
	baseStart, _ := continuousSegmentFrames(r.Source, r.SegmentDuration, r.LiveSource, r.StartSeq)
	enc.workers.Add(1)
	go func() {
		defer enc.workers.Done()
		defer enc.retunes.end()
		defer releaseLookahead()
		defer cleanup()
		defer func() {
			encCancel()
			enc.writeMu <- struct{}{}
			defer func() { <-enc.writeMu }()
			for len(enc.frames) > 0 {
				frame := <-enc.frames
				frame.ReleaseVideo()
			}
		}()
		var f RawFrame
		var picture continuousPicture
		defer f.ReleaseVideo()
		defer picture.frame.ReleaseVideo()
		defer func() {
			if child != nil {
				child.retire()
			}
		}()

		watchdog := time.NewTicker(time.Second)
		defer watchdog.Stop()
		var watched *continuousChild
		var published int64
		progressAt := time.Now()
		stalled := func(feeding bool) bool {
			next := enc.index.nextSeq()
			if watched != child || published != next || !feeding {
				watched, published, progressAt = child, next, time.Now()
				return false
			}
			return child.hardware && time.Since(progressAt) >= max(10*time.Second, 3*r.SegmentDuration)
		}
		var tick int64
		for {
			gotFrame := false
			for !gotFrame {
				var rtxDied <-chan struct{}
				if child.rtx {
					rtxDied = child.rtxDone
				}
				select {
				case <-enc.ctx.Done():
					return
				case <-m.stop:
					return
				case <-watchdog.C:
					if stalled(len(enc.frames) > 0) {
						child.forceClose()
						if err := enc.recoverFromEncoderFailure(&child, tick); err != nil {
							enc.fail(err)
							return
						}
					}
				case <-child.proc.done:
					if enc.ctx.Err() != nil {
						return
					}
					if err := enc.recoverFromEncoderFailure(&child, tick); err != nil {
						enc.fail(err)
						return
					}
				case <-rtxDied:
					if enc.ctx.Err() != nil {
						return
					}
					if err := enc.recoverFromEncoderFailure(&child, tick); err != nil {
						enc.fail(err)
						return
					}
				case f = <-enc.frames:
					gotFrame = true
				}
			}

			mediaTick := tick - enc.skipped
			absTick := baseStart + mediaTick
			if mediaTick > 0 && absTick >= steady && (absTick-steady)%g == 0 {
				seq := int64(len(startup)) + (absTick-steady)/g
				var next *continuousChild
				var swapErr error
				finish := func() {
					child.drainInputsAndWait(enc, seq)
					if next := enc.index.nextSeq(); next < seq {
						// A busy machine did not finish in time. Go on from the first
						// segment that is missing, so none ever is.
						enc.store.fence()
						enc.index.refresh()
						seq = enc.index.nextSeq()
						start, _ := continuousSegmentFrames(r.Source, r.SegmentDuration, r.LiveSource, seq)
						mediaTick = start - baseStart
						enc.skipped = tick - mediaTick
					}
				}
				if change := enc.retunes.take(); change != nil {
					finish()
					next, swapErr = enc.exchange(change, seq, tick, mediaTick)
				} else if enc.wantBoundarySwap(child) {
					finish()
					next, swapErr = enc.startGeneration(seq, tick, mediaTick)
				} else {
					next = child
				}
				if swapErr != nil {
					child = nil
					enc.fail(swapErr)
					return
				}
				child = next
			}

			for {
				// Again after a restart: the replacement takes this picture.
				enc.index.recordPolicy(tick-enc.skipped, f.PolicyTags)
				localTick := tick - child.startTick
				vch, ach := child.video, child.audio
				// Ten input pictures/s under pressure; fps repeats after scale/format.
				// Still send a timestamp at least every three ticks so mux progress continues.
				if !child.rtx && f.RepeatVideo && localTick%3 != 0 {
					vch = nil
				}
				recovered := false
				if vch != nil {
					picture = continuousPicture{frame: f.RetainVideo(), tick: localTick}
				}
				for vch != nil || ach != nil {
					var rtxDied <-chan struct{}
					if child.rtx {
						rtxDied = child.rtxDone
					}
					select {
					case vch <- picture:
						picture.frame = RawFrame{}
						vch = nil
					case ach <- f.PCM:
						ach = nil
					case <-enc.ctx.Done():
						return
					case <-m.stop:
						return
					case <-watchdog.C:
						if stalled(true) {
							child.forceClose()
							if err := enc.recoverFromEncoderFailure(&child, tick); err != nil {
								enc.fail(err)
								return
							}
							recovered = true
							vch, ach = nil, nil
						}
					case <-child.proc.done:
						if enc.ctx.Err() != nil {
							return
						}
						if err := enc.recoverFromEncoderFailure(&child, tick); err != nil {
							enc.fail(err)
							return
						}
						recovered = true
						vch, ach = nil, nil
					case <-rtxDied:
						if enc.ctx.Err() != nil {
							return
						}
						if err := enc.recoverFromEncoderFailure(&child, tick); err != nil {
							enc.fail(err)
							return
						}
						recovered = true
						vch, ach = nil, nil
					}
				}
				picture.frame.ReleaseVideo()
				if !recovered {
					break
				}
			}
			f.ReleaseVideo()
			tick++
		}
	}()
	ok = true
	return enc, nil
}

func (m *Manager) appendContinuousInputQueue(args []string, size string) []string {
	return appendContinuousInputQueueFor(m.hardware(), args, size)
}

// channelEncodeThreads lets a software picture above 720p use idle cores, so a
// channel fills its opening buffer about as fast as a smaller one.
func channelEncodeThreads(args []string, enc string, height int) []string {
	if enc != "libx264" || height <= 720 {
		return args
	}
	threads := min(8, int(hoststat.CPUAllowance().Cores)/2)
	if i := slices.Index(args, "-threads"); i >= 0 && i+1 < len(args) && threads > 4 {
		args[i+1] = strconv.Itoa(threads)
	}
	return args
}

// pinnedEncoder reports whether enc is the backend and codec a measurement
// asked for, and not a substitute.
func pinnedEncoder(route, enc string, hardware bool, codec string) bool {
	if codec == "" {
		codec = "h264"
	}
	if route == "cpu" {
		return !hardware && enc == map[string]string{"h264": "libx264", "hevc": "libx265"}[codec]
	}
	return hardware && enc == codec+"_"+route
}

func appendContinuousInputQueueFor(st *hardwareState, args []string, size string) []string {
	if st != nil && st.feat.inputThreadQueue {
		return append(args, "-thread_queue_size", size)
	}
	return args
}

func (m *Manager) continuousEncodeArgsAt(r EncoderRequest, s []*rawSocket, base string, startSeq, tsOffsetTick int64, accel core.HWAccel) []string {
	return m.continuousEncodeArgsAtFor(m.hardware(), r, s, base, startSeq, tsOffsetTick, accel)
}

func (m *Manager) continuousEncodeArgsAtFor(st *hardwareState, r EncoderRequest, s []*rawSocket, base string, startSeq, tsOffsetTick int64, accel core.HWAccel) []string {
	var feat features
	if st != nil {
		feat = st.feat
	}
	f := r.Source
	rate := fmt.Sprintf("%d/%d", f.FPSNum, f.FPSDen)
	args := []string{"-hide_banner", "-loglevel", "warning", "-stats_period", "1", "-progress", "pipe:2", "-nostdin", "-y", "-filter_threads", "1"}
	enc, _ := videoEncoder(r.Decision.VideoCodec, accel, feat)
	isVAAPI := strings.HasSuffix(enc, "_vaapi")
	if strings.HasSuffix(enc, "_qsv") && accel.Device != "" {
		args = append(args, "-qsv_device", accel.Device)
	}
	if isVAAPI {
		dev := accel.Device
		if dev == "" {
			dev = DefaultVAAPIDevice
		}
		args = append(args, "-vaapi_device", dev)
	}
	for i := range 2 {
		args = appendContinuousInputQueueFor(st, args, "8")
		args = append(args, "-probesize", "32", "-analyzeduration", "0")
		if i == 0 {
			args = append(args, "-f", "matroska")
		} else {
			args = append(args, "-f", "s16le", "-ar", "48000", "-ac", "2")
		}
		args = append(args, "-i", s[i].url())
	}
	codec := r.Decision.VideoCodec
	if codec == "" {
		codec = "h264"
	}
	w, h := outputSize(f.Width, f.Height, r.Decision.MaxHeight)
	needsScale := f.Width != w || f.Height != h
	var vfParts []string
	if needsScale {
		vfParts = append(vfParts, fmt.Sprintf("scale=%d:%d", w, h))
	}
	vfParts = append(vfParts, "setsar=1")
	if h > 1080 && !isVAAPI {
		// Players assume BT.2020 for untagged 4K.
		vfParts = append(vfParts, "setparams=color_primaries=bt709:color_trc=bt709:colorspace=bt709:range=tv")
	}
	nv12Encoder := strings.HasSuffix(enc, "_videotoolbox") || strings.HasSuffix(enc, "_qsv") || strings.HasSuffix(enc, "_nvenc")
	switch {
	case isVAAPI:
		vfParts = append(vfParts, "fps="+rate, "setparams=color_primaries=bt709:color_trc=bt709:colorspace=bt709")
		if f.PixelFormat != "nv12" || needsScale {
			vfParts = append(vfParts, "format=nv12")
		}
		vfParts = append(vfParts, "hwupload")
	case nv12Encoder:
		if f.PixelFormat != "nv12" || needsScale {
			vfParts = append(vfParts, "format=nv12")
		}
		vfParts = append(vfParts, "fps="+rate)
	default:
		vfParts = append(vfParts, "format=yuv420p", "fps="+rate)
	}
	vf := strings.Join(vfParts, ",")
	args = append(args, "-map", "0:v:0", "-map", "1:a:0", "-vf", vf)
	spec := runSpec{Decision: r.Decision, Accel: accel, Features: feat}
	spec.Decision.VideoCodec = codec
	ceiling := r.Decision.BitrateKbps
	if ceiling <= 0 {
		ceiling = bitrateCeiling(r.Decision.MaxHeight, codec)
	}
	// Reserve AAC and container overhead, and bound a one-second VBV burst:
	// maxrate + buffer <= remaining budget, with the buffer no smaller than
	// the minimum VBV window. Keep CRF/mbtree/lookahead intact.
	budget := max(200, ceiling-max(r.Decision.AudioBitrateKbps, 128)-64)
	maxrate := vbvRateLimit(float64(budget), 1, float64(f.FPSNum)/float64(max(1, f.FPSDen)))
	spec.Rate = rateControl{TargetKbps: maxrate, MaxrateKbps: maxrate, BufsizeKbps: budget - maxrate}
	if r.LiveSource {
		// A segment's average stays under the ceiling; within it, an I-frame
		// may borrow from the pictures after it.
		segment := int(r.SegmentDuration / time.Second)
		spec.Rate = rateControl{TargetKbps: budget, MaxrateKbps: budget, BufsizeKbps: budget * max(1, segment)}
	}

	args = append(args, channelEncodeThreads(planEncodeArgs(spec, picturePlan{w: w, h: h, outRange: rangeSDR}, enc, codec, isVAAPI), enc, h)...)
	if strings.HasSuffix(enc, "_videotoolbox") {
		args = append(args, "-realtime", "1")
	}
	if enc == "libx264" {
		if r.faster {
			args = append(args, "-preset", "superfast") // the last one counts
		}
		// A viewer waits for the first piece, and every piece is published this
		// many pictures late. Ten keep mbtree: at these ceilings the picture
		// measures the same as with twenty, for a few percent more bitrate.
		args = append(args, "-x264-params", "vbv-init=0.1:rc-lookahead=10:sync-lookahead=0:aq-mode=2:aq-strength=0.8:psy-rd=1.0,0.15")
	}
	g := int((int64(r.SegmentDuration)*int64(f.FPSNum) + int64(time.Second*time.Duration(f.FPSDen))/2) / int64(time.Second*time.Duration(f.FPSDen)))
	keyExpr := continuousKeyframeExpr(f, r.SegmentDuration, r.LiveSource)
	if startSeq > 0 {
		keyExpr = continuousKeyframeExprAt(f, r.SegmentDuration, r.LiveSource, startSeq)
	}
	if !isVAAPI {
		pix := "yuv420p"
		if nv12Encoder {
			pix = "nv12"
		}
		args = append(args, "-pix_fmt", pix)
	}
	args = append(args, "-bf", "0", "-g", strconv.Itoa(g), "-keyint_min", strconv.Itoa(g/4), "-sc_threshold", "0", "-force_key_frames", keyExpr, "-flags", "+global_header+cgop", "-c:a", "aac", "-b:a", fmt.Sprintf("%dk", max(r.Decision.AudioBitrateKbps, 128)), "-ar", "48000", "-ac", "2")
	if len(r.Decision.AudioFilters) != 0 {
		args = append(args, "-af", strings.Join(r.Decision.AudioFilters, ","))
	}
	if codec == "hevc" {
		args = append(args, "-tag:v", "hvc1") // Apple players need it in fMP4
	}
	return append(args, continuousTeeArgs(r, base, startSeq, tsOffsetTick)...)
}

func (e *continuousEncoder) Write(ctx context.Context, f RawFrame) error {
	return e.write(ctx, f, true)
}

// WriteShared queues immutable buffers and retains its own picture reference.
// The caller still owns its reference and can release it after this returns.
// A scheduling dip blocks this consumer, never the independent output clock.
func (e *continuousEncoder) WriteShared(ctx context.Context, f RawFrame) error {
	return e.write(ctx, f, false)
}

func (e *continuousEncoder) write(ctx context.Context, f RawFrame, copyFrame bool) error {
	select {
	case e.writeMu <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	case <-e.ctx.Done():
		return e.writeError()
	}
	defer func() { <-e.writeMu }()
	if len(f.Video) != e.req.Source.Width*e.req.Source.Height*3/2 || len(f.PCM) != tickPCM(e.req.Source, e.tick) {
		return errors.New("transcode: raw tick size mismatch")
	}
	if e.ctx.Err() != nil {
		return e.writeError()
	}
	if copyFrame {
		f.videoBuffer = nil
		f.Video = bytes.Clone(f.Video)
		f.PCM = bytes.Clone(f.PCM)
	} else {
		f = f.RetainVideo()
	}
	select {
	case <-ctx.Done():
		f.ReleaseVideo()
		return ctx.Err()
	case <-e.ctx.Done():
		f.ReleaseVideo()
		return e.writeError()
	case e.frames <- f:
		if e.tick == 0 {
			at := f.OutputTime
			if at.IsZero() {
				at = time.Now()
			}
			e.index.setStart(at)
		}
		e.tick++
		return nil
	}
}
func (e *continuousEncoder) Segments() SegmentIndex { return e.index }

// RecentPublishLag is the worst publication lag within about the last minute.
func (e *continuousEncoder) RecentPublishLag() time.Duration { return e.index.RecentLag() }
func (e *continuousEncoder) RealtimeSpeed() float64          { return math.Float64frombits(e.speed.Load()) }
func (e *continuousEncoder) VideoBackend() string {
	if c := e.currentChild(); c != nil {
		return c.accel.Name
	}
	return ""
}

func (e *continuousEncoder) Diagnostics() string {
	progress := map[string]string{}
	if c := e.currentChild(); c != nil && c.proc != nil && c.proc.stderr != nil {
		for line := range strings.SplitSeq(c.proc.stderr.String(), "\n") {
			key, value, ok := strings.Cut(line, "=")
			if ok {
				progress[strings.TrimSpace(key)] = strings.TrimSpace(value)
			}
		}
	}
	lag, worst := e.index.PublishLag()
	return fmt.Sprintf("queued=%d frame=%s fps=%s speed=%s outTimeUS=%s publishLag=%s worstLag=%s droppedHistory=%d", len(e.frames), progress["frame"], progress["fps"], progress["speed"], progress["out_time_us"], lag.Round(time.Millisecond), worst.Round(time.Millisecond), e.store.droppedWrites())
}

// OpeningDiagnostic reports local encoder evidence for the server log when
// the opening window fails to arrive. It never waits for FFmpeg to exit.
func (e *continuousEncoder) OpeningDiagnostic() string {
	e.mu.Lock()
	fatal, child := e.fatalErr, e.child
	e.mu.Unlock()
	if fatal != nil {
		return tail(logredact.String(fatal.Error()), 1500)
	}
	if child == nil || child.proc == nil {
		return ""
	}
	var diagnostic string
	for line := range strings.SplitSeq(child.proc.stderr.String(), "\n") {
		// FFmpeg writes machine-readable progress to the same pipe as errors.
		line = strings.TrimSpace(line)
		key, _, kv := strings.Cut(line, "=")
		if line != "" && (!kv || strings.ContainsAny(key, " \t")) {
			diagnostic = line
		}
	}
	return tail(logredact.String(diagnostic), 1500)
}

// makeDir makes the encoder's own folder if it has none. Most need none: a disk that
// is busy with a database can take half a minute for one, and a viewer waits meanwhile.
func (e *continuousEncoder) makeDir() (err error) {
	if e.dir == "" {
		e.dir, err = os.MkdirTemp(e.m.tempDir, "continuous-")
	}
	return err
}

// workDir is the folder its programs run in.
func (e *continuousEncoder) workDir() string {
	if e.dir == "" {
		return e.m.tempDir
	}
	return e.dir
}

func (e *continuousEncoder) Close() error {
	e.closeOnce.Do(func() {
		e.cancel()
		if c := e.currentChild(); c != nil {
			c.forceClose()
		}
	})
	e.workers.Wait()
	return nil
}

// StartRenditions starts encoders sharing one switcher working format. Each
// encoder performs its own native scale; no Go image scaling or extra decoder
// is needed. Failure closes every encoder already started by this call.
func (m *Manager) StartRenditions(ctx context.Context, requests []EncoderRequest) ([]ContinuousEncoder, error) {
	var out []ContinuousEncoder
	for i, r := range requests {
		if i > 0 && r.Source != requests[0].Source {
			for _, e := range out {
				e.Close()
			}
			return nil, errors.New("transcode: renditions must share a working format")
		}
		e, err := m.StartEncoder(ctx, r)
		if err != nil {
			for _, e := range out {
				e.Close()
			}
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}
