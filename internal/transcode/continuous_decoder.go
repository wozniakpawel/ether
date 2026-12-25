package transcode

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type decoderBuffer struct {
	data  []byte
	video *rawVideoBuffer
}

type continuousDecoder struct {
	libraryRoute string // decoder used by the library conversion path
	took         func() // notes that playout took a picture
	*continuousProcess
	frames            chan RawFrame
	readErr           error
	workers           sync.WaitGroup
	reads             [2]atomic.Int64
	closeOnce         sync.Once
	releaseLookahead  func()
	videoPool         *rawVideoPool
	videoRoute        core.HWAccel
	liveSpeedKey      liveDecodeSpeedKey
	liveTrialExpiry   int64
	hardwareFault     chan struct{}
	faultOnce         sync.Once
	faultReason       string // published by closing hardwareFault
	decodeUnsupported atomic.Bool
	decodeDeviceFault atomic.Bool
	videoStarved      atomic.Bool
	// waitingSince is when the assembler began waiting for one stream (unix
	// ns, 0 while not waiting); other is the queue of the stream it is not
	// waiting for. Together they tell a starving stream from a quiet input.
	audioStart   atomic.Int64 // first audio frame's source PTS (ns), -1 until seen
	waitingSince atomic.Int64
	queuedSince  atomic.Int64 // one stream has a backlog while the other waits
	otherStream  atomic.Int64 // reads index of the stream not waited for
	otherAtWait  atomic.Int64 // its buffers read when the wait began
	errorLines   atomic.Int64 // decoder error lines on stderr
	errorsAtWait atomic.Int64
	// fillSkipped counts filler ticks liveFill dropped; lastPTS is the newest
	// picture's source time (ns), for live diagnostics.
	fillSkipped atomic.Int64
	lastPTS     atomic.Int64
	// Queue depths for live diagnostics: picture timestamps parsed from
	// stderr, raw pictures and raw sound read from ffmpeg's sockets.
	ptsQ      chan time.Duration
	vq, aq    chan decoderBuffer
	ptsLines  atomic.Int64
	assembled atomic.Int64
	stage     atomic.Int32 // where the assembler waits: 1 picture, 2 stamp, 3 sound, 4 handoff
}

// StarvingErrors is Starving plus whether the decoders reported errors
// during the wait: a codec change floods them, interleave jitter does not.
func (d *continuousDecoder) StarvingErrors() (time.Duration, bool) {
	starved := d.Starving()
	if starved > 0 && d.errorLines.Load() > d.errorsAtWait.Load() {
		return starved, true
	}
	// Without decoder errors, measure the sustained imbalance. Time spent
	// waiting for both streams before a brief burst is ordinary TS jitter.
	if since := d.queuedSince.Load(); starved > 0 && since != 0 {
		return min(starved, time.Since(time.Unix(0, since))), false
	}
	return 0, false
}

// Starving reports how long one elementary stream has delivered nothing
// while the other keeps flowing: the first sign of a codec or stream-set
// change, before ErrInputChanged.
// A plain input stall stops both streams; only a stream that keeps arriving
// (three buffers since the wait began) marks the waited one as starving.
func (d *continuousDecoder) Starving() time.Duration {
	since := d.waitingSince.Load()
	if since == 0 {
		return 0
	}
	other := d.otherStream.Load()
	if d.reads[other].Load()-d.otherAtWait.Load() < 3 {
		return 0
	}
	return time.Since(time.Unix(0, since))
}

func (m *Manager) StartDecoder(ctx context.Context, r DecoderRequest) (Decoder, error) {
	if e := validateRaw(r.Format); e != nil {
		return nil, e
	}
	// Provider credentials and playlist rewriting belong to livetv's grantInput.
	// Refuse a raw remote input rather than accidentally expose it through argv.
	if len(r.InputHeaders) > 0 {
		return nil, errors.New("transcode: grant input headers through the loopback relay before decoding")
	}
	u, e := url.Parse(r.InputURL)
	if e != nil {
		return nil, errors.New("transcode: invalid decoder input")
	}
	if u.Scheme != "" && !filepath.IsAbs(r.InputURL) {
		ip := net.ParseIP(u.Hostname())
		if u.Scheme != "http" || ip == nil || !ip.IsLoopback() || u.User != nil {
			return nil, errors.New("transcode: decoder requires a local file or loopback HTTP grant")
		}
	}
	if r.Loop && (r.Live || (u.Scheme != "" && !filepath.IsAbs(r.InputURL))) {
		return nil, errors.New("transcode: Loop requires a local non-live file")
	}
	if r.InputURL == "" || r.Offset < 0 {
		return nil, errors.New("transcode: invalid decoder input or offset")
	}
	if r.Seeked && (r.Live || r.Loop) {
		return nil, errors.New("transcode: indexed input must be non-live and non-looping")
	}
	if r.Live {
		return m.startLiveDecoder(ctx, r, u)
	}
	return m.startRawDecoder(ctx, r, u, liveDecodeGraph{})
}

func (m *Manager) startRawDecoder(ctx context.Context, r DecoderRequest, u *url.URL, hardware liveDecodeGraph) (*continuousDecoder, error) {
	return m.startRawDecoderFor(m.hardware(), ctx, r, u, hardware)
}

func (m *Manager) startRawDecoderFor(st *hardwareState, ctx context.Context, r DecoderRequest, u *url.URL, hardware liveDecodeGraph) (*continuousDecoder, error) {
	if st == nil {
		st = m.hardware()
	}
	var library *libraryDecode
	if r.Convert && !r.Live {
		plan, err := planLibraryDecode(st, r)
		if err != nil {
			return nil, err
		}
		library = &plan
	}
	sockets := make([]*rawSocket, 0, 2)
	for range 2 {
		s, e := newRawSocket()
		if e != nil {
			for _, s := range sockets {
				s.close()
			}
			return nil, e
		}
		sockets = append(sockets, s)
	}
	ok := false
	defer func() {
		if !ok {
			for _, s := range sockets {
				s.close()
			}
		}
	}()
	f := r.Format
	args := m.continuousDecoderArgsFor(st, r, u, hardware, library, sockets[0].url(), sockets[1].url())
	// One stamp per picture, parsed from showinfo. ffmpeg's filter thread runs
	// ahead of the sockets by its own queues, so stamps may lead pictures by
	// dozens; the queue holds far more than that.
	pts := make(chan time.Duration, 4096)
	d := &continuousDecoder{videoRoute: core.HWAccel{Name: AccelNone}}
	if library != nil {
		d.libraryRoute = library.route
	}
	if len(hardware.input) > 0 {
		d.hardwareFault = make(chan struct{})
		d.videoRoute = st.hw
	}
	d.audioStart.Store(-1)
	cmd := Command{Path: st.ffmpeg, Args: args, hardwareDevice: st.hw.Device}
	if len(hardware.input) != 0 {
		cmd.hardwareBackend = st.hw.Name
		cmd.hardwareDecodeOnly, cmd.hardwareTry = true, true
		cmd.hardwareLoad.amdUHDDecode = st.feat.amdVAAPIUHDHEVC(st.hw, r.InputVideo)
		cmd.hardwareRejectedParameters = d.unsupportedHardwareDecode
	}
	if library != nil && len(library.graph.input) > 0 && r.DecodeOwner != "" && st.feat.amdVAAPIUHDHEVC(st.hw, r.InputVideo) {
		cmd.hardwareBackend = st.hw.Name
		cmd.hardwareDecodeOnly, cmd.hardwareTry = true, true
		cmd.hardwareLoad.amdUHDDecode = true
		cmd.hardwareOwner = hardwareOwner{manager: m, session: r.DecodeOwner}
		// A film that breaks off says nothing about the card.
		cmd.hardwareRejectedParameters = func() bool { return true }
	}
	p, e := m.startContinuousCommand(ctx, cmd, true, sockets, nil, func(line string) {
		if !r.Live {
			return
		}
		if d.hardwareFault != nil {
			reason := liveHardwareFault(line)
			if (hardwareInitCheck{device: true}).failed(line) {
				d.decodeDeviceFault.Store(true)
			}
			if unsupportedHardwareDecode(line) {
				d.decodeUnsupported.Store(true)
				reason = unsupportedDecodeReason
			}
			if reason != "" {
				d.faultOnce.Do(func() {
					d.faultReason = reason
					close(d.hardwareFault)
				})
			}
		}
		if !strings.Contains(line, "showinfo") && (strings.Contains(line, "rror") || strings.Contains(line, "Invalid data")) {
			d.errorLines.Add(1)
		}
		if strings.Contains(line, "Parsed_ashowinfo") {
			if at, ok := liveFramePTS(line, 1, 48000); ok && at >= 0 {
				d.audioStart.CompareAndSwap(-1, int64(at))
			}
			return
		}
		stamp, ok := liveFramePTS(line, f.FPSDen, f.FPSNum)
		if !ok {
			return
		}
		d.ptsLines.Add(1)
		// Never block ffmpeg's log. A log reader that waits for the assembler
		// stalls ffmpeg itself (it cannot write its next line), and with it
		// the pictures the assembler is waiting for: a deadlock that froze
		// live channels every 25-45 s whenever stamps ran 16 ahead of pictures.
		select {
		case pts <- stamp:
		default:
		}
	})
	if e != nil {
		return nil, e
	}
	reading, assembled := decoderLookahead(f, r.Live)
	videoCapacity, releaseVideo := ReserveRawLookahead(f, 2, reading)
	capacity, releaseFrames := ReserveRawLookahead(f, 0, assembled)
	d.releaseLookahead = func() {
		releaseVideo()
		releaseFrames()
	}
	d.continuousProcess, d.frames = p, make(chan RawFrame, capacity)
	if l := m.channels; l != nil {
		charge := l.addDecoder(f)
		d.took = func() { l.decoderTook(charge) }
		go func() { <-p.done; l.removeDecoder(charge) }()
	}
	// Read both sockets independently: muxer scheduling may deliver many audio
	// blocks before the next picture. Bounded queues propagate prewarm pressure.
	vq := make(chan decoderBuffer, videoCapacity)
	aq := make(chan decoderBuffer, 32)
	d.ptsQ, d.vq, d.aq = pts, vq, aq
	videoPool := &rawVideoPool{size: f.Width * f.Height * 3 / 2}
	d.videoPool = videoPool
	for i, ch := range []chan decoderBuffer{vq, aq} {
		d.workers.Add(1)
		go func(s *rawSocket, ch chan decoderBuffer, video bool) {
			defer d.workers.Done()
			defer close(ch)
			c, e := s.accept()
			if e != nil {
				return
			}
			for n := int64(0); ; n++ {
				size := tickPCM(f, n)
				if video {
					size = f.Width * f.Height * 3 / 2
				}
				var b decoderBuffer
				if video && r.PoolVideo {
					b.video = videoPool.get()
					b.data = b.video.data
				} else {
					b.data = make([]byte, size)
				}
				if _, e := io.ReadFull(c, b.data); e != nil {
					frame := RawFrame{videoBuffer: b.video}
					frame.ReleaseVideo()
					return
				}
				d.reads[i].Add(1)
				select {
				case ch <- b:
				case <-p.ctx.Done():
					frame := RawFrame{videoBuffer: b.video}
					frame.ReleaseVideo()
					return
				}
			}
		}(sockets[i], ch, i == 0)
	}
	d.workers.Add(1)
	go func() {
		defer d.workers.Done()
		defer close(d.frames)
		watch := r.Live
		paired := false
		fill := liveFill{fps: f.FPSNum / max(1, f.FPSDen)}
		defer fill.close()
		var frame RawFrame
		defer frame.ReleaseVideo()
		var pcm []byte
		ticks := int64(0)
		for {
			d.stage.Store(1)
			v, err := d.receive(p, vq, aq, watch && paired, liveVideoStarved)
			if err != nil {
				d.readErr = err
				return
			}
			frame = RawFrame{Video: v.data, videoBuffer: v.video}
			stamp := time.Duration(0)
			if r.Live {
				d.stage.Store(2)
				select {
				case stamp = <-pts:
				case <-p.ctx.Done():
					d.readErr = p.result()
					return
				}
			}
			if r.Live && !paired {
				// Lock sound to picture at the source: sample 0 must be the
				// first picture's source time, whatever each stream's start.
				skip, err := d.alignAudio(p, aq, vq, &pcm, stamp, frameDuration(f))
				if err != nil {
					d.readErr = err
					return
				}
				if skip {
					// Sound starts later: open on the picture that plays with
					// it rather than on silence.
					frame.ReleaseVideo()
					continue
				}
			}
			for len(pcm) < tickPCM(f, ticks) {
				d.stage.Store(3)
				b, err := d.receive(p, aq, vq, watch && paired, liveAudioStarved)
				if err != nil {
					d.readErr = err
					return
				}
				pcm = append(pcm, b.data...)
			}
			a := append([]byte(nil), pcm[:tickPCM(f, ticks)]...)
			pcm = pcm[tickPCM(f, ticks):]
			ticks++
			paired = true
			frame.PCM, frame.SourcePTS, frame.SourcePTSValid = a, stamp, r.Live && stamp >= 0
			out := []RawFrame{frame}
			if r.Live {
				out = fill.next(frame, time.Now())
				d.fillSkipped.Store(int64(fill.skipped))
				d.lastPTS.Store(int64(stamp))
			}
			d.stage.Store(4)
			d.assembled.Add(1)
			frame = RawFrame{} // ownership moved to fill or out
			for i, frame := range out {
				select {
				case d.frames <- frame:
				case <-p.ctx.Done():
					for j := i; j < len(out); j++ {
						out[j].ReleaseVideo()
					}
					d.readErr = p.result()
					return
				}
			}
		}
	}()
	// Context cancellation also covers abandoned decoders. Natural EOF can
	// still be drained through Next while the caller owns the decoder.
	context.AfterFunc(p.ctx, func() { _ = d.Close() })
	ok = true
	return d, nil
}

func (d *continuousDecoder) unsupportedHardwareDecode() bool {
	return d.decodeUnsupported.Load() && !d.decodeDeviceFault.Load()
}

func (m *Manager) continuousDecoderArgs(r DecoderRequest, u *url.URL, hardware liveDecodeGraph, videoURL, audioURL string) []string {
	return m.continuousDecoderArgsFor(m.hardware(), r, u, hardware, nil, videoURL, audioURL)
}

func (m *Manager) continuousDecoderArgsFor(st *hardwareState, r DecoderRequest, u *url.URL, hardware liveDecodeGraph, library *libraryDecode, videoURL, audioURL string) []string {
	if st == nil {
		st = m.hardware()
	}
	f := r.Format
	args := []string{"-hide_banner", "-loglevel", "warning", "-nostdin", "-threads", "2", "-filter_threads", "1"}
	args = append(args, inputSafetyArgs(r.InputURL, r.Live)...)
	// Keep decode off the shared CPU on Apple hosts. Frames return to system
	// memory for the compositor; unsupported source codecs retain software decode.
	if r.Live {
		args = append(args, hardware.input...)
	} else if st.hw.Name == AccelVideoToolbox && library == nil {
		args = append(args, "-hwaccel", "videotoolbox")
	}
	if r.Live {
		args = append(args, liveDecoderInputArgs(r, u)...)
	}
	if !r.Live && !r.Seeked && r.Offset > 0 {
		args = append(args, "-ss", strconv.FormatFloat(r.Offset.Seconds(), 'f', 6, 64))
	}
	if r.Loop {
		args = append(args, "-stream_loop", "-1")
	}
	if r.Seeked {
		args = append(args, "-probesize", "262144", "-analyzeduration", "500000")
	}
	// Keep the film's shape: a wide or 4:3 source gets bars, never a stretch.
	fitWidth, fitHeight := liveFit(f)
	videoFilter := fmt.Sprintf("scale=w=%s:h=%s,setsar=1,%s:color=black,fps=%d/%d,", fitWidth, fitHeight, livePad("pad", f), f.FPSNum, f.FPSDen)
	if library != nil {
		var input []string
		input, videoFilter = library.args(r)
		args = append(args, input...)
	}
	if r.Live {
		videoFilter = liveVideoJumps(f, liveForwardJump(r, u)) + liveDecoderVideoFilter(f, hardware) + ","
	}
	audioFilter := "aresample=48000:async=1:first_pts=0"
	if r.Seeked && r.Offset > 0 {
		trim := strconv.FormatFloat(r.Offset.Seconds(), 'f', 6, 64)
		videoFilter = "trim=start=" + trim + "," + videoFilter
		audioFilter = "atrim=start=" + trim + ",asetpts=PTS-STARTPTS," + audioFilter
	}
	if r.Live {
		args = append(args, "-loglevel", "info")
		videoFilter += "showinfo=checksum=0,"
		// Audio keeps its source clock (no first_pts) so the assembler can lock
		// it to the pictures. Report the first resampled PCM block in
		// a known time base, matching the samples sent to the assembler.
		audioFilter = liveAudioJumps(liveForwardJump(r, u)) + "aresample=48000:async=1,asettb=1/48000,ashowinfo"
	}
	videoFilter += fmt.Sprintf("setpts=N*%d/(%d*TB)", f.FPSDen, f.FPSNum)
	videoOut := []string{"-c:v", "rawvideo", "-threads:v", "1"}
	if r.Live {
		// Every filtered picture (each with its showinfo stamp) is written
		// exactly once: ffmpeg's default constant-rate output dropped about
		// one picture in a hundred, leaving stamps without pictures.
		videoOut = append(videoOut, "-fps_mode", "passthrough")
	}
	pixFmt := f.PixelFormat
	if pixFmt == "" {
		pixFmt = "yuv420p"
	}
	args = append(args, "-i", r.InputURL, "-map", "0:v:0", "-vf", videoFilter, "-pix_fmt", pixFmt)
	args = append(args, videoOut...)
	args = append(args, "-f", "rawvideo", videoURL, "-map", fmt.Sprintf("0:a:%d", max(r.AudioIndex, 0)), "-af", audioFilter, "-c:a", "pcm_s16le", "-ar", "48000", "-ac", "2", "-f", "s16le", audioURL)
	return args
}

// A codec change on a live PID (AAC to AC3, or a new video codec) leaves the
// decoder chosen at open feeding undecodable packets: the other elementary
// stream keeps arriving while this one stops. ffmpeg neither exits nor
// recovers, so the output would go silent (or frozen) for many seconds.
// Waiting this long with the other queue this full means the input changed.
const (
	liveStarvedAfter = 600 * time.Millisecond
	liveVideoStarved = 16 // audio ticks queued while no picture arrives (~0.5 s)
	liveAudioStarved = 6  // pictures queued while no audio arrives
)

// receive takes the next buffer from ch. With watch set it reports
// ErrInputChanged when ch stays empty while other holds at least starved
// buffers for liveStarvedAfter.
func (d *continuousDecoder) receive(p *continuousProcess, ch, other chan decoderBuffer, watch bool, starved int) (decoderBuffer, error) {
	var poll <-chan time.Time
	if watch {
		t := time.NewTicker(liveStarvedAfter / 6)
		defer t.Stop()
		poll = t.C
	}
	select {
	case b, open := <-ch:
		if !open {
			return decoderBuffer{}, p.result()
		}
		return b, nil
	default:
	}
	if watch {
		stream := int64(0)
		if starved == liveVideoStarved {
			stream = 1 // waiting for pictures; sound is the other stream
		}
		d.otherStream.Store(stream)
		d.otherAtWait.Store(d.reads[stream].Load())
		d.errorsAtWait.Store(d.errorLines.Load())
		d.waitingSince.Store(time.Now().UnixNano())
		defer d.waitingSince.Store(0)
		defer d.queuedSince.Store(0)
	}
	var since time.Time
	for {
		select {
		case b, open := <-ch:
			if !open {
				return decoderBuffer{}, p.result()
			}
			return b, nil
		case <-p.ctx.Done():
			return decoderBuffer{}, p.result()
		case now := <-poll:
			queued := len(other)
			if queued >= min(starved, cap(other)) {
				d.queuedSince.CompareAndSwap(0, now.UnixNano())
			} else {
				d.queuedSince.Store(0)
			}
			if queued < starved {
				since = time.Time{}
				continue
			}
			if since.IsZero() {
				since = now
			} else if now.Sub(since) >= liveStarvedAfter {
				if starved == liveVideoStarved {
					d.videoStarved.Store(true)
				}
				return decoderBuffer{}, ErrInputChanged
			}
		}
	}
}

// Live inputs keep their source clock (-copyts) so a reopened input can
// recognise media it already aired. A provider clock jump or reset must not
// reach fps or aresample on that clock: they would fill a +5000 s jump with
// hours of repeated pictures and silence, and drop everything after a reset.
// Each stream continues its own timeline across a backwards step or a forward
// step over 10 s (ffmpeg's dts_delta_threshold); shorter forward gaps are
// packet loss and stay, so fps and aresample keep pictures and sound in sync.
//
// A forward step that only one stream takes (pictures lost, sound intact)
// must stay filled: closing it on that stream alone would shift sound
// against picture for the rest of the session. A lost playlist segment
// gaps both streams and is skipped whole by the assembler (liveFill).
func liveAudioJumps(forward float64) string {
	return fmt.Sprintf("asetpts='if(eq(N,0),PTS,if(gt((PTS-PREV_INPTS)*TB,%g)+lt((PTS-PREV_INPTS)*TB,-0.5),PREV_OUTPTS+NB_SAMPLES/(SR*TB),PREV_OUTPTS+PTS-PREV_INPTS))',", forward)
}

func liveVideoJumps(f RawFormat, forward float64) string {
	return fmt.Sprintf("setpts='if(eq(N,0),PTS,if(gt((PTS-PREV_INPTS)*TB,%g)+lt((PTS-PREV_INPTS)*TB,-0.5),PREV_OUTPTS+%d/(%d*TB),PREV_OUTPTS+PTS-PREV_INPTS))',", forward, f.FPSDen, f.FPSNum)
}

// liveForwardJump is the forward timestamp step a live input closes rather
// than fills: ffmpeg's dts_delta_threshold.
func liveForwardJump(DecoderRequest, *url.URL) float64 { return 10 }

func liveHLS(r DecoderRequest, u *url.URL) bool {
	return r.InputFormat == "hls" || (r.InputFormat == "" && strings.HasSuffix(strings.ToLower(u.Path), ".m3u8"))
}

// liveDecoderInputArgs are the input options of a live provider decoder.
// The loopback relay owns provider connections; ffmpeg resumes a dropped
// relay read in-process and bounds a read that never returns. Tapped streams
// hold open across bursty provider gaps (up to 8 s) and quiet-socket holds
// (up to 20 s), so non-HLS loopback reads match the relay's 30 s I/O bound
// instead of timing out mid-gap and sending a Range reconnect. Damaged
// pictures keep libavcodec's error concealment: dropping corrupt packets
// measured no better and lost whole GOPs on packet loss.
func liveDecoderInputArgs(r DecoderRequest, u *url.URL) []string {
	// The tune's probe already analysed these bytes, and they are still in the
	// relay's buffer: a live decoder must not wait out ffmpeg's default five
	// seconds (or any long bound) of real-time media again before decoding.
	args := []string{"-copyts", "-fflags", "+genpts", "-probesize", "5000000", "-analyzeduration", "1000000"}
	if u.Scheme == "http" {
		rwTimeout := "30000000"
		if liveHLS(r, u) {
			rwTimeout = "5000000"
		}
		args = append(args, "-rw_timeout", rwTimeout, "-reconnect", "1", "-reconnect_streamed", "1", "-reconnect_on_network_error", "1", "-reconnect_delay_max", "2")
	}
	switch {
	case liveHLS(r, u):
		start := "-1"
		if r.ReserveStart {
			start = "0"
		} else if r.PrimeLive {
			start = "-4"
		}
		args = append(args, "-f", "hls", "-live_start_index", start)
	case r.InputFormat == "mpegts":
		// Keep stream identity across PMT version bumps that add or drop
		// unrelated PIDs; a real codec change is caught by starvation.
		args = append(args, "-merge_pmt_versions", "1")
	}
	return args
}

func (d *continuousDecoder) Next(ctx context.Context) (RawFrame, error) {
	select {
	case <-ctx.Done():
		return RawFrame{}, ctx.Err()
	case <-d.hardwareFault:
		return RawFrame{}, errLiveHardware
	case <-d.ctx.Done():
		return RawFrame{}, d.ctx.Err()
	default:
	}
	select {
	case <-ctx.Done():
		return RawFrame{}, ctx.Err()
	case <-d.hardwareFault:
		return RawFrame{}, errLiveHardware
	case <-d.ctx.Done():
		return RawFrame{}, d.ctx.Err()
	case f, ok := <-d.frames:
		if !ok {
			return RawFrame{}, d.readErr
		}
		if d.took != nil {
			d.took()
		}
		return f, nil
	}
}
func (d *continuousDecoder) Close() error {
	d.closeOnce.Do(func() {
		d.continuousProcess.close()
		d.workers.Wait()
		d.videoPool.close()
		for b := range d.vq {
			frame := RawFrame{videoBuffer: b.video}
			frame.ReleaseVideo()
		}
		for range d.aq {
		}
		for frame := range d.frames {
			frame.ReleaseVideo()
		}
		d.releaseLookahead()
	})
	return nil
}

// Diagnostics reports bounded decoder progress without exposing the input URL.
func (d *continuousDecoder) Diagnostics() string {
	return fmt.Sprintf("videoBackend=%s videoFrames=%d audioTicks=%d assembled=%d ptsLines=%d stage=%d ptsQ=%d vq=%d aq=%d queued=%d fillSkipped=%d lastPTS=%s exited=%t stderr=%s",
		d.videoRoute.Name, d.reads[0].Load(), d.reads[1].Load(), d.assembled.Load(), d.ptsLines.Load(), d.stage.Load(), len(d.ptsQ), len(d.vq), len(d.aq), len(d.frames),
		d.fillSkipped.Load(), time.Duration(d.lastPTS.Load()), d.processExited(), d.stderr.String())
}

func liveFramePTS(line string, num, den int) (time.Duration, bool) {
	if !strings.Contains(line, "showinfo") || !strings.Contains(line, " n:") {
		return 0, false
	}
	_, tail, ok := strings.Cut(line, " pts:")
	if !ok {
		return 0, false
	}
	fields := strings.Fields(tail)
	if len(fields) == 0 {
		return 0, false
	}
	ticks, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil || ticks < 0 {
		return -1, true
	}
	// FFmpeg prints pts_time with limited significant digits, which can
	// round away whole ticks on channels with a long-running source clock.
	ns := float64(ticks) * float64(time.Second) * float64(num) / float64(den)
	if ns >= float64(math.MaxInt64) {
		return -1, true
	}
	return time.Duration(math.Round(ns)), true
}

// liveFill skips media a live input never had. When both streams lose the
// same span (a provider segment that failed), ffmpeg fills it on each stream
// independently: repeated pictures from fps, digital silence from aresample.
// Played, that is a held picture and silence; skipping it whole (picture and
// sound of every filled tick together) keeps them in sync and the viewer's
// picture moving, spending reserve instead. Filler arrives as a burst, faster
// than real time; a genuinely still and silent programme arrives at real
// time and is kept.
type liveFill struct {
	fps      int
	prev     RawFrame
	pending  []RawFrame
	since    time.Time
	skipping bool
	skipped  int
}

func (l *liveFill) next(frame RawFrame, now time.Time) []RawFrame {
	filler := l.prev.Video != nil && silentPCM(frame.PCM) && bytes.Equal(frame.Video, l.prev.Video)
	if filler {
		// Identical silent ticks still carry their own audio and timestamps.
		frame.SetVideoFrom(l.prev)
	} else {
		l.prev.SetVideoFrom(frame)
	}
	if !filler {
		l.skipping = false
		out := append(l.pending, frame)
		l.pending = nil
		return out
	}
	if l.skipping {
		frame.ReleaseVideo()
		l.skipped++
		return nil
	}
	if len(l.pending) == 0 {
		l.since = now
	}
	l.pending = append(l.pending, frame)
	run := max(1, l.fps/2)
	if len(l.pending) < run {
		return nil
	}
	// Half a second of filler: skip it if it came clearly faster than it
	// would play (a quarter faster; real-time media arrives at 1x).
	if now.Sub(l.since)*5 < time.Duration(len(l.pending))*time.Second*4/time.Duration(max(1, l.fps)) {
		l.skipping = true
		l.skipped += len(l.pending)
		for i := range l.pending {
			l.pending[i].ReleaseVideo()
		}
		l.pending = nil
		return nil
	}
	out := l.pending
	l.pending = nil
	return out
}

func (l *liveFill) close() {
	l.prev.ReleaseVideo()
	for i := range l.pending {
		l.pending[i].ReleaseVideo()
	}
}

func silentPCM(pcm []byte) bool {
	for _, b := range pcm {
		if b != 0 {
			return false
		}
	}
	return len(pcm) > 0
}

// liveAlignLimit bounds the opening correction; a larger start offset is a
// broken stream, not an A/V start difference.
const liveAlignLimit = 2 * time.Second

// alignAudio trims or pads the opening sound so its first sample plays with
// the first picture: the source's own A/V offset, kept to the sample.
func (d *continuousDecoder) alignAudio(p *continuousProcess, aq, vq chan decoderBuffer, pcm *[]byte, video, frame time.Duration) (bool, error) {
	for len(*pcm) == 0 {
		b, err := d.receive(p, aq, vq, false, 0)
		if err != nil {
			return false, err
		}
		*pcm = append(*pcm, b.data...)
	}
	for wait := time.Now().Add(250 * time.Millisecond); d.audioStart.Load() < 0 && time.Now().Before(wait); {
		time.Sleep(5 * time.Millisecond)
	}
	audio := d.audioStart.Load()
	if audio < 0 || video < 0 {
		return false, nil
	}
	offset := time.Duration(audio) - video
	if offset > liveAlignLimit || offset < -liveAlignLimit {
		return false, nil
	}
	if offset >= frame {
		return true, nil
	}
	const bytesPerSample = 4 // s16le stereo
	samples := int(math.Round(offset.Seconds()*48000)) * bytesPerSample
	if samples > 0 {
		// Sound starts within this picture: lead with that much silence.
		*pcm = append(make([]byte, samples), *pcm...)
		return false, nil
	}
	for drop := -samples; drop > 0; {
		if len(*pcm) == 0 {
			b, err := d.receive(p, aq, vq, false, 0)
			if err != nil {
				return false, err
			}
			*pcm = append(*pcm, b.data...)
		}
		n := min(drop, len(*pcm))
		*pcm, drop = (*pcm)[n:], drop-n
	}
	return false, nil
}

func (d *continuousDecoder) processExited() bool {
	select {
	case <-d.done:
		return true
	default:
		return false
	}
}
