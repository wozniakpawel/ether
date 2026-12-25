package stream

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os/exec"
	"strconv"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/encguard"
	"github.com/braedonsaunders/ether/internal/mediaproc"
)

// CompositeMode selects whether FFmpeg composites the BD-J overlay over active
// playlist video or encodes the rendered overlay plane alone.
type CompositeMode uint8

const (
	// CompositeAuto composites playlist video + overlay when a playlist video
	// feed is attached, and falls back to overlay-only when no video is playing.
	CompositeAuto CompositeMode = iota
	// CompositeOverlayOnly always encodes the RGBA overlay plane without video.
	CompositeOverlayOnly
)

type encoderConfig struct {
	FFmpegPath    string
	HWAccel       string // "", "none", "videotoolbox", "nvenc", "qsv", "vaapi"
	OutWidth      int
	OutHeight     int
	FPS           int
	PartDuration  time.Duration
	BitrateKbps   int
	CompositeMode CompositeMode
}

type videoSpec struct {
	URL      string
	Loop     bool
	Still    bool
	StillPTS float64 // absolute clip timestamp for the warm popup frame
	// Audio is true when the clip carries an audio stream (FFmpeg's 0:a:0).
	// Without it the encoder substitutes silence.
	Audio bool

	// Canceled with the disc read error if the playlist feeder fails.
	sourceFailure context.Context
}

// silentAudioSource is the lavfi source mapped whenever a run has no clip
// audio. Its format matches the AAC output, so every run's init segment holds
// the same audio track.
const silentAudioSource = "anullsrc=r=48000:cl=stereo"

type pendingInputMeta struct {
	inputSeq    uint64
	inputSentAt time.Time
	overlayAt   time.Time
}

// encoderPipeline manages a single active FFmpeg compositor/encoder subprocess
// feeding liveHLSBuffer and can restart seamlessly on playlist video switch or
// canvas resize.
type encoderPipeline struct {
	cfg     encoderConfig
	canvas  *Canvas
	buf     *liveHLSBuffer
	metrics *latencyTracker

	mu        sync.Mutex
	parentCtx context.Context
	runCancel context.CancelFunc
	runDone   chan struct{}
	video     videoSpec
	running   bool
	closed    bool
	lastErr   error

	// latest flushed input metadata to associate with the next raw frame written
	metaMu     sync.Mutex
	latestGen  uint64
	latestMeta pendingInputMeta
	fedGen     uint64
}

func newEncoderPipeline(parentCtx context.Context, cfg encoderConfig, canvas *Canvas, buf *liveHLSBuffer, metrics *latencyTracker) *encoderPipeline {
	if cfg.FPS <= 0 {
		cfg.FPS = 24
	}
	if cfg.PartDuration <= 0 {
		cfg.PartDuration = 250 * time.Millisecond
	}
	if cfg.OutWidth <= 0 || cfg.OutHeight <= 0 {
		cfg.OutWidth, cfg.OutHeight = 1280, 720
	}
	cfg.OutWidth = evenDim(cfg.OutWidth)
	cfg.OutHeight = evenDim(cfg.OutHeight)
	if cfg.BitrateKbps <= 0 {
		cfg.BitrateKbps = defaultBitrateKbps(cfg.OutWidth, cfg.OutHeight)
	}
	return &encoderPipeline{
		cfg:       cfg,
		canvas:    canvas,
		buf:       buf,
		metrics:   metrics,
		parentCtx: parentCtx,
	}
}

func evenDim(n int) int {
	if n < 2 {
		return 2
	}
	return n &^ 1
}

func defaultBitrateKbps(w, h int) int {
	px := w * h
	switch {
	case px >= 1920*1080:
		return 5000
	case px >= 1280*720:
		return 2800
	default:
		return 1400
	}
}

// NoteFlush informs the encoder pacer that canvas generation gen was flushed
// in response to matchedInputSeq for the next paced frame.
func (e *encoderPipeline) NoteFlush(gen uint64, matchedInputSeq uint64, inputSentAt, overlayAt time.Time) {
	e.metaMu.Lock()
	if gen >= e.latestGen {
		e.latestGen = gen
		e.latestMeta = pendingInputMeta{
			inputSeq:    matchedInputSeq,
			inputSentAt: inputSentAt,
			overlayAt:   overlayAt,
		}
	}
	e.metaMu.Unlock()

}

// Start launches the FFmpeg pipeline if not already running.
func (e *encoderPipeline) Start() error {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return errors.New("bdj/stream: encoder closed")
	}
	if e.running {
		e.mu.Unlock()
		return nil
	}
	v := e.video
	e.mu.Unlock()
	return e.startRun(v)
}

// SetVideo switches the background playlist video source (empty URL for
// overlay-only). If the encoder is currently running and the source changed,
// it restarts FFmpeg seamlessly (publishing a new init + discontinuity).
func (e *encoderPipeline) SetVideo(v videoSpec) error {
	if e.cfg.CompositeMode == CompositeOverlayOnly {
		v = videoSpec{}
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil
	}
	if e.video == v {
		e.mu.Unlock()
		return nil
	}
	e.video = v
	wasRunning := e.running
	e.mu.Unlock()

	if !wasRunning {
		return nil
	}
	return e.startRun(v)
}

// Stop halts the currently running FFmpeg subprocess without closing the
// pipeline (so it can resume later when returning from play mode to popup).
func (e *encoderPipeline) Stop() {
	e.stopRun()
}

// Close permanently shuts down the encoder pipeline.
func (e *encoderPipeline) Close() error {
	e.mu.Lock()
	e.closed = true
	e.mu.Unlock()
	e.stopRun()
	return nil
}

// LastError returns the most recent encoder startup/runtime error, if any.
func (e *encoderPipeline) LastError() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.lastErr
}

func (e *encoderPipeline) stopRun() {
	e.mu.Lock()
	cancel := e.runCancel
	done := e.runDone
	e.runCancel = nil
	e.runDone = nil
	e.running = false
	e.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

func (e *encoderPipeline) startRun(v videoSpec) error {
	e.stopRun()

	ffmpegBin := e.cfg.FFmpegPath
	if ffmpegBin == "" {
		var err error
		ffmpegBin, err = exec.LookPath("ffmpeg")
		if err != nil {
			return fmt.Errorf("bdj/stream: ffmpeg not found: %w", err)
		}
	}

	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return errors.New("bdj/stream: encoder closed")
	}
	runCtx, cancel := context.WithCancel(e.parentCtx)
	done := make(chan struct{})
	e.runCancel = cancel
	e.runDone = done
	e.running = true
	e.mu.Unlock()

	go func() {
		defer close(done)
		e.superviseRun(runCtx, ffmpegBin, v)
	}()
	return nil
}

func (e *encoderPipeline) superviseRun(ctx context.Context, ffmpegBin string, v videoSpec) {
	accel := e.cfg.HWAccel
	for {
		if ctx.Err() != nil {
			return
		}
		cw, ch := e.canvas.Dimensions()
		resized, err := e.runOnce(ctx, ffmpegBin, accel, cw, ch, v)
		if ctx.Err() != nil {
			return
		}
		if v.sourceFailure != nil {
			if sourceErr := context.Cause(v.sourceFailure); sourceErr != nil {
				e.mu.Lock()
				e.lastErr = sourceErr
				e.mu.Unlock()
				v = videoSpec{}
				continue
			}
		}
		if resized {
			// Canvas dimensions changed; restart immediately with new geometry.
			continue
		}
		if err != nil {
			// If a hardware encoder failed, fall back cleanly to software libx264.
			if accel != "" && accel != "none" {
				accel = "none"
				continue
			}
			// If compositing over a remote video URL failed, fall back to overlay-only
			// so the BD-J menu remains interactive.
			if v.URL != "" {
				v = videoSpec{}
				continue
			}
			e.mu.Lock()
			e.lastErr = err
			e.running = false
			e.mu.Unlock()
			return
		}
		// Clean exit (e.g. non-looping background video reached EOF): switch to
		// overlay-only so menu stays live.
		if v.URL != "" {
			v = videoSpec{}
			continue
		}
		return
	}
}

func (e *encoderPipeline) runOnce(ctx context.Context, ffmpegBin, accel string, canvasW, canvasH int, v videoSpec) (resized bool, err error) {
	e.metrics.ResetEncoderRun()

	args := buildFFmpegArgs(e.cfg, accel, canvasW, canvasH, v)
	cmd := encguard.Guard(exec.Command(ffmpegBin, args...))
	mediaproc.Prepare(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return false, fmt.Errorf("bdj/stream: stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return false, fmt.Errorf("bdj/stream: stdout pipe: %w", err)
	}
	stderrBuf := &tailBuffer{limit: 16 << 10}
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return false, fmt.Errorf("bdj/stream: start ffmpeg: %w", err)
	}
	cleanup, ownErr := mediaproc.Own(cmd)
	if ownErr != nil {
		mediaproc.Stop(cmd)
		_ = cmd.Wait()
		return false, fmt.Errorf("bdj/stream: own ffmpeg process: %w", ownErr)
	}
	waited := false
	defer func() {
		mediaproc.Stop(cmd)
		if cleanup != nil {
			cleanup()
		}
		if !waited {
			_ = stdin.Close()
			_ = stdout.Close()
			_ = cmd.Wait()
		}
	}()

	procCtx, procCancel := context.WithCancel(ctx)
	defer procCancel()
	if v.sourceFailure != nil {
		defer context.AfterFunc(v.sourceFailure, procCancel)()
	}

	// Ensure context cancellation immediately stops the FFmpeg process tree.
	stopWatch := context.AfterFunc(procCtx, func() {
		mediaproc.Stop(cmd)
		_ = stdin.Close()
	})
	defer stopWatch()

	var wg sync.WaitGroup
	var resizedFlag bool
	var readErr error

	// Goroutine 1: feed raw RGBA frames at real-time FPS into FFmpeg stdin.
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer stdin.Close()
		resizedFlag = e.feedFrames(procCtx, stdin, canvasW, canvasH, v.URL == "")
		if resizedFlag {
			procCancel()
		}
	}()

	// Goroutine 2: parse fMP4 boxes off FFmpeg stdout and publish fragments.
	wg.Add(1)
	go func() {
		defer wg.Done()
		readErr = e.consumeFMP4(procCtx, stdout)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			procCancel()
		}
	}()

	wg.Wait()
	waited = true
	waitErr := cmd.Wait()

	if resizedFlag {
		return true, nil
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if waitErr != nil {
		msg := stderrBuf.String()
		if msg != "" {
			return false, fmt.Errorf("bdj/stream: ffmpeg exited: %w (%s)", waitErr, msg)
		}
		return false, fmt.Errorf("bdj/stream: ffmpeg exited: %w", waitErr)
	}
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return false, readErr
	}
	return false, nil
}

func (e *encoderPipeline) feedFrames(ctx context.Context, w io.Writer, expectedW, expectedH int, premultBlack bool) (resized bool) {
	frameInterval := time.Second / time.Duration(e.cfg.FPS)
	if frameInterval <= 0 {
		frameInterval = 41 * time.Millisecond
	}
	ticker := time.NewTicker(frameInterval)
	defer ticker.Stop()

	var buf []byte
	var frameIdx uint64
	// Emit frame 1 immediately so FFmpeg writes init.mp4 + first fragment
	// without waiting for the first tick.
	first := true

	for {
		if !first {
			select {
			case <-ctx.Done():
				return false
			case <-ticker.C:
			}
		}
		first = false

		snap := e.canvas.Snapshot(buf, premultBlack)
		buf = snap.Pixels
		if snap.Width != expectedW || snap.Height != expectedH {
			return true
		}

		frameIdx++
		if _, err := w.Write(snap.Pixels); err != nil {
			return false
		}

		// Associate newly flushed input metadata with this exact frame index.
		var inSeq uint64
		var inSentAt, ovAt time.Time
		e.metaMu.Lock()
		if snap.Generation > e.fedGen && snap.Generation == e.latestGen {
			e.fedGen = snap.Generation
			inSeq = e.latestMeta.inputSeq
			inSentAt = e.latestMeta.inputSentAt
			ovAt = e.latestMeta.overlayAt
		}
		e.metaMu.Unlock()

		e.metrics.RecordFrameFed(frameIdx, inSeq, inSentAt, ovAt)
	}
}

func (e *encoderPipeline) consumeFMP4(ctx context.Context, r io.Reader) error {
	var ftypBox []byte
	var meta initMeta
	var initSet bool
	var pendingMoof []byte
	var pendingFrames int
	var pendingDur time.Duration
	var encodedFrames uint64

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		bx, err := readMP4Box(r)
		if err != nil {
			return err
		}

		switch bx.typ {
		case "ftyp":
			ftypBox = bx.data
		case "moov":
			meta = parseMoovMeta(bx.payload())
			initData := make([]byte, 0, len(ftypBox)+len(bx.data))
			initData = append(initData, ftypBox...)
			initData = append(initData, bx.data...)
			e.buf.SetInit(initData)
			initSet = true
		case "moof":
			pendingMoof = bx.data
			pendingFrames, pendingDur = parseMoofVideo(bx.payload(), meta)
		case "mdat":
			if !initSet || len(pendingMoof) == 0 {
				pendingMoof = nil
				continue
			}
			frag := make([]byte, 0, len(pendingMoof)+len(bx.data))
			frag = append(frag, pendingMoof...)
			frag = append(frag, bx.data...)
			pendingMoof = nil

			if pendingFrames <= 0 {
				pendingFrames = gopFrames(e.cfg.FPS, e.cfg.PartDuration)
			}
			if pendingDur <= 0 {
				pendingDur = time.Duration(float64(pendingFrames) / float64(e.cfg.FPS) * float64(time.Second))
			}
			encodedFrames += uint64(pendingFrames)
			now := time.Now()
			msn, part, _ := e.buf.PublishFragment(frag, pendingDur, now)
			e.metrics.RecordFragmentPublished(encodedFrames, now, msn, part)
		default:
			// Ignore mfra, free, styp, sidx, etc.
		}
	}
}

func gopFrames(fps int, partDur time.Duration) int {
	g := int(math.Round(float64(fps) * partDur.Seconds()))
	if g < 1 {
		return 1
	}
	return g
}

func buildFFmpegArgs(cfg encoderConfig, accel string, canvasW, canvasH int, v videoSpec) []string {
	gop := gopFrames(cfg.FPS, cfg.PartDuration)
	gopStr := strconv.Itoa(gop)
	fpsStr := strconv.Itoa(cfg.FPS)
	canvasSize := fmt.Sprintf("%dx%d", canvasW, canvasH)
	bitrate := fmt.Sprintf("%dk", cfg.BitrateKbps)
	maxrate := fmt.Sprintf("%dk", cfg.BitrateKbps*3/2)
	bufsize := fmt.Sprintf("%dk", cfg.BitrateKbps)

	args := []string{
		"-hide_banner",
		"-loglevel", "error",
		"-nostats",
	}

	hasVideo := v.URL != ""
	if hasVideo {
		// No +nobuffer: FFmpeg probes the feeder's unseekable stream before it
		// starts, and nobuffer discards every packet read while probing. A
		// looping clip then lost its opening and its audio reached the muxer
		// over a second after its video; a short non-looping clip was consumed
		// whole and the run never produced a fragment.
		args = append(args,
			"-fflags", "+genpts",
			"-flags", "low_delay",
			"-re",
		)
		if v.Still {
			args = append(args, "-seek_timestamp", "1", "-ss", strconv.FormatFloat(v.StillPTS, 'f', 6, 64))
		}
		if v.Loop {
			args = append(args, "-stream_loop", "-1")
		}
		args = append(args, "-i", v.URL)
	}

	// Raw RGBA overlay stream on stdin (pipe:0).
	args = append(args,
		"-f", "rawvideo",
		"-pix_fmt", "rgba",
		"-s", canvasSize,
		"-r", fpsStr,
		"-i", "pipe:0",
	)

	// Every run emits exactly one video and one AAC stereo track. Each run
	// starts behind an EXT-X-DISCONTINUITY with a new init segment, and
	// AVPlayer rejects fMP4 whose track set changes across discontinuities, so
	// a run without clip audio carries silence rather than no audio track.
	// The silence is paced in real time like the stdin overlay; unpaced, the
	// muxer would pack seconds of audio into the first fragment.
	clipAudio := hasVideo && v.Audio
	audioMap := "0:a:0"
	if !clipAudio {
		audioMap = "1:a"
		if hasVideo {
			audioMap = "2:a"
		}
		args = append(args, "-re", "-f", "lavfi", "-i", silentAudioSource)
	}

	if hasVideo {
		// fps start_time=0 starts the video at the same instant as the audio
		// (repeating the first frame across any lead the clip's audio has), so
		// the fragmented MP4 muxer has no start gap to fold into the first
		// sample and the first part after a switch stays within PART-TARGET.
		//
		// Both overlay inputs need square pixels. Scaling the 1920x1080 canvas
		// to a size that is not exactly 16:9 (1366x768 for an iPad) gives it a
		// 2048:2049 sample aspect, and the overlay filter then emits a 1367
		// pixel wide frame that libx264 refuses; the run failed and fell back
		// to overlay-only output, which is solid black.
		background := "[0:v]"
		if v.Still {
			background += "trim=end_frame=1,setpts=PTS-STARTPTS,tpad=stop_mode=clone:stop=-1,"
		}
		bgChain := fmt.Sprintf("%sfps=%d:start_time=0,scale=%d:%d:force_original_aspect_ratio=decrease:force_divisible_by=2,pad=%d:%d:(ow-iw)/2:(oh-ih)/2,setsar=1,format=yuv420p[bg]",
			background, cfg.FPS, cfg.OutWidth, cfg.OutHeight, cfg.OutWidth, cfg.OutHeight)
		var filterGraph string
		if canvasW == cfg.OutWidth && canvasH == cfg.OutHeight {
			filterGraph = bgChain + ";[1:v]setsar=1[ov];[bg][ov]overlay=0:0:eof_action=repeat:shortest=0,format=yuv420p[v]"
		} else {
			filterGraph = fmt.Sprintf("%s;[1:v]scale=%d:%d:flags=fast_bilinear,setsar=1,format=rgba[ov];[bg][ov]overlay=0:0:eof_action=repeat:shortest=0,format=yuv420p[v]",
				bgChain, cfg.OutWidth, cfg.OutHeight)
		}
		args = append(args,
			"-filter_complex", filterGraph,
			"-map", "[v]",
		)
	} else {
		var vf string
		if canvasW == cfg.OutWidth && canvasH == cfg.OutHeight {
			vf = "format=yuv420p"
		} else {
			vf = fmt.Sprintf("scale=%d:%d:flags=fast_bilinear,setsar=1,format=yuv420p", cfg.OutWidth, cfg.OutHeight)
		}
		args = append(args,
			"-map", "0:v",
			"-vf", vf,
		)
	}
	// One audio track only: a clip can carry several (languages, commentary).
	// The clip's first track is mapped without "?": if FFmpeg cannot find it
	// after all, the run fails and falls back to overlay-only with silence
	// rather than publish an init without audio.
	//
	// The audio never ends before the video. The overlay repeats a finished
	// clip's last frame for as long as the menu runs, so video only stops with
	// the run; clip audio is padded with silence past its end, because once
	// it ended the muxer held video back for 10 s waiting for audio. That is
	// also why the endless silent source needs no -shortest, which held the
	// first fragment back for up to 10 s.
	args = append(args, "-map", audioMap)
	if clipAudio {
		args = append(args, "-af", "apad")
	}
	args = append(args,
		"-c:a", "aac",
		"-ac", "2",
		"-ar", "48000",
		"-b:a", "128k",
	)

	// Low-latency H.264 encoder settings: zero B-frames, fixed short GOP, zero lookahead.
	switch accel {
	case "videotoolbox":
		args = append(args,
			"-c:v", "h264_videotoolbox",
			"-realtime", "1",
			"-allow_sw", "1",
			"-bf", "0",
			"-g", gopStr,
			"-b:v", bitrate,
			"-maxrate", maxrate,
			"-bufsize", bufsize,
		)
	case "nvenc":
		args = append(args,
			"-c:v", "h264_nvenc",
			"-preset", "p1",
			"-tune", "ull",
			"-zerolatency", "1",
			"-bf", "0",
			"-g", gopStr,
			"-b:v", bitrate,
			"-maxrate", maxrate,
			"-bufsize", bufsize,
		)
	case "qsv":
		args = append(args,
			"-c:v", "h264_qsv",
			"-preset", "veryfast",
			"-async_depth", "1",
			"-bf", "0",
			"-g", gopStr,
			"-b:v", bitrate,
			"-maxrate", maxrate,
			"-bufsize", bufsize,
		)
	default:
		args = append(args,
			"-c:v", "libx264",
			"-preset", "ultrafast",
			"-tune", "zerolatency",
			"-profile:v", "baseline",
			"-bf", "0",
			"-refs", "1",
			"-sc_threshold", "0",
			"-g", gopStr,
			"-keyint_min", gopStr,
			"-b:v", bitrate,
			"-maxrate", maxrate,
			"-bufsize", bufsize,
		)
	}

	// Fragmented MP4 muxed directly to stdout: every keyframe emits an
	// independent moof+mdat fragment immediately.
	args = append(args,
		"-f", "mp4",
		"-movflags", "+frag_keyframe+empty_moov+default_base_moof",
		"-flush_packets", "1",
		"pipe:1",
	)
	return args
}

// tailBuffer keeps the last limit bytes written to it (bounded stderr capture).
type tailBuffer struct {
	mu    sync.Mutex
	limit int
	buf   bytes.Buffer
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(p) >= b.limit {
		b.buf.Reset()
		b.buf.Write(p[len(p)-b.limit:])
		return len(p), nil
	}
	if b.buf.Len()+len(p) > b.limit {
		excess := b.buf.Len() + len(p) - b.limit
		b.buf.Next(excess)
	}
	b.buf.Write(p)
	return len(p), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
