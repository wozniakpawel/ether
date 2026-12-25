package livetv

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func uhdMeasured(speed float64) *transcode.ChannelCapability {
	c := measuredAt(12, 9)
	c.UHD = 1
	c.Tiers = append(c.Tiers, transcode.ChannelTier{Codec: "hevc", Height: 2160, Backend: transcode.AccelNVENC, Speed: speed, Cores: .4})
	for i := range c.Tiers {
		c.Tiers[i].Backend = transcode.AccelNVENC
	}
	return c
}

var uhdHardware = core.HWAccel{Name: transcode.AccelNVENC, Encoders: []string{"h264_nvenc", "hevc_nvenc"}}

func TestUHDChannelNeedsTheServerAndTheViewer(t *testing.T) {
	for _, tc := range []struct {
		name     string
		measured *transcode.ChannelCapability
		viewer   bool
		failed   bool
		height   int
		limit    core.ChannelPictureLimit
	}{
		{"passes", uhdMeasured(2.4), true, false, 2160, core.ChannelPictureUnlimited},
		{"too slow", uhdMeasured(1.3), true, false, 1080, core.ChannelPictureGraphics},
		{"4K did not run in the check", measuredAt(12, 9), true, false, 1080, core.ChannelPictureGraphics},
		{"app cannot play it", uhdMeasured(2.4), false, false, 1080, core.ChannelPictureNextStart},
		{"failed twice here", uhdMeasured(2.4), true, true, 1080, core.ChannelPictureGraphics},
		{"not checked", nil, true, false, 1080, core.ChannelPictureUntested},
	} {
		if tc.measured != nil {
			for i := range tc.measured.Tiers {
				tc.measured.Tiers[i].Backend = transcode.AccelNVENC
			}
		}
		s := testService(t, Options{Transcoder: &pictureTranscoder{hw: uhdHardware, cores: 8, measured: tc.measured}})
		if tc.failed {
			first := time.Now()
			s.noteUHDFailure(first)
			s.noteUHDFailure(first.Add(time.Minute)) // a later start, whatever the clock's resolution
		}
		if p := s.newLibraryPicture(true, tc.viewer); p.height != tc.height || p.limit != tc.limit || p.reason == "" {
			t.Errorf("%s: %dp limit %q reason %q, want %dp %q", tc.name, p.height, p.limit, p.reason, tc.height, tc.limit)
		}
	}
}

type uhdTranscoder struct {
	pictureTranscoder
	plays bool
}

func (u *uhdTranscoder) Decide(info core.MediaInfo, caps core.ClientCaps, opts core.DecideOptions) core.Decision {
	if v := info.Video(); v != nil && v.Codec == "hevc" {
		if u.plays {
			return core.Decision{Kind: core.DecisionRemux, VideoCopy: opts.DirectStream}
		}
		return core.Decision{Kind: core.DecisionTranscode}
	}
	return u.fakeContinuousTranscoder.Decide(info, caps, opts)
}

// Whatever fails in the 4K path, the same tune ends in a 1080p picture.
func TestUHDChannelThatCannotStartPlaysAt1080p(t *testing.T) {
	for _, broken := range []bool{false, true} {
		runner := &brokenUHDRunner{mvSeqRunner: &mvSeqRunner{segment: 2 * time.Second, readyIndex: true}, broken: broken}
		tc := &uhdTranscoder{plays: true}
		tc.hw, tc.cores, tc.measured, tc.runner = uhdHardware, 8, uhdMeasured(2.4), runner
		s := testService(t, Options{Transcoder: tc})
		c, err := s.SaveChannel(t.Context(), Channel{Name: "UHD", Number: "93", Kind: "virtual", OffAir: true, Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		viewer := &session{info: SessionInfo{ID: "v", Channel: c}, user: core.User{ID: 1, IsOwner: true},
			caps: core.ClientCaps{Protocol: "vela", VideoCodecs: []string{"hevc", "h264"}, MaxHeight: 2160, MaxBitrateKbps: 80000}}
		if err := s.startBroadcast(t.Context(), viewer); err != nil {
			t.Fatalf("broken=%v: the tune failed: %v", broken, err)
		}
		want := 2160
		if broken {
			want = 1080
		}
		if got := viewer.broadcast.broadcast.format.Height; got != want {
			t.Errorf("broken=%v: working picture %dp, want %dp", broken, got, want)
		}
		last := runner.requests[len(runner.requests)-1].Decision
		if last.MaxHeight != want || last.VideoCodec != pictureCodec(want) {
			t.Errorf("broken=%v: sends %s %dp", broken, last.VideoCodec, last.MaxHeight)
		}
		viewer.broadcast.close()
		if noted := !s.uhdFailures.last.IsZero(); noted != broken {
			t.Errorf("broken=%v: 4K failure noted: %v", broken, noted)
		}
	}
}

type brokenUHDRunner struct {
	*mvSeqRunner
	broken bool
}

func (r *brokenUHDRunner) StartEncoder(ctx context.Context, req transcode.EncoderRequest) (transcode.ContinuousEncoder, error) {
	if r.broken && req.Decision.MaxHeight > 1080 {
		return nil, errors.New("hevc_nvenc: no capable devices found")
	}
	return r.mvSeqRunner.StartEncoder(ctx, req)
}

// The first NVIDIA run failed on its first picture; the programme must still air.
func TestUHDSourceFallsBackToTheProcessor(t *testing.T) {
	f := transcode.RawFormat{Width: 3840, Height: 2160, FPSNum: 30, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "nv12"}
	for _, tc := range []struct {
		name     string
		transfer string
		works    func(transcode.DecoderRequest) bool
		tries    int
		ok       bool
	}{
		{"card works", "smpte2084", func(r transcode.DecoderRequest) bool { return true }, 1, true},
		{"card fails", "smpte2084", func(r transcode.DecoderRequest) bool { return r.SoftwareDecode }, 2, true},
		{"only the ordinary decoder works", "bt709", func(r transcode.DecoderRequest) bool { return !r.Convert }, 3, true},
		{"HDR that nothing can convert", "smpte2084", func(r transcode.DecoderRequest) bool { return !r.Convert }, 2, false},
	} {
		tries := 0
		runner := &broadcastFakeRunner{decoder: func(_ context.Context, r transcode.DecoderRequest) (transcode.Decoder, error) {
			tries++
			if !tc.works(r) {
				return nil, errors.New("hwdownload: Input frame is not the in the configured hwframe context")
			}
			return &broadcastFakeDecoder{format: f, closed: make(chan struct{}), value: 90}, nil
		}}
		p := &scheduleBroadcastPlanner{s: testService(t, Options{}), channel: testChannel(), format: f, runner: runner}
		d, _, err := p.startProgrammeDecoder(t.Context(), t.Context(), transcode.DecoderRequest{Format: f, InputVideo: &core.StreamInfo{Type: "video", Codec: "hevc", ColorTransfer: tc.transfer}})
		if (err == nil) != tc.ok || tries != tc.tries {
			t.Errorf("%s: err %v after %d tries, want ok=%v after %d", tc.name, err, tries, tc.ok, tc.tries)
		}
		if d != nil {
			d.Close()
		}
	}
}

// Only an encoder that does not run may cost other viewers their 4K channels.
func TestCancelledOrBusyUHDStartDoesNotTurnUHDOff(t *testing.T) {
	for name, failure := range map[string]error{"cancelled": context.Canceled, "no free encoder": transcode.ErrTooManyTranscodes} {
		runner := &refusingUHDRunner{mvSeqRunner: &mvSeqRunner{segment: 2 * time.Second, readyIndex: true}, failure: failure}
		tc := &uhdTranscoder{plays: true}
		tc.hw, tc.cores, tc.measured, tc.runner = uhdHardware, 8, uhdMeasured(2.4), runner
		s := testService(t, Options{Transcoder: tc})
		c, err := s.SaveChannel(t.Context(), Channel{Name: "UHD", Number: "94", Kind: "virtual", OffAir: true, Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		if errors.Is(failure, context.Canceled) {
			runner.cancel = cancel
		}
		first := &session{info: SessionInfo{ID: "a", Channel: c}, user: core.User{ID: 1, IsOwner: true}}
		if err := s.startBroadcast(ctx, first); err == nil {
			first.broadcast.close()
			s.broadcasts.invalidate(c.ID, false)
		}
		cancel()
		if !s.uhdFailures.last.IsZero() {
			t.Fatalf("%s: turned 4K off for everyone", name)
		}
		runner.failure = nil
		second := &session{info: SessionInfo{ID: "b", Channel: c}, user: core.User{ID: 2, IsOwner: true}}
		if err := s.startBroadcast(t.Context(), second); err != nil {
			t.Fatalf("%s: the next tune failed: %v", name, err)
		}
		if got := second.broadcast.broadcast.format.Height; got != 2160 {
			t.Errorf("%s: the next tune got %dp, want 4K", name, got)
		}
		second.broadcast.close()
	}
}

type refusingUHDRunner struct {
	*mvSeqRunner
	failure error
	cancel  context.CancelFunc
}

func (r *refusingUHDRunner) StartEncoder(ctx context.Context, req transcode.EncoderRequest) (transcode.ContinuousEncoder, error) {
	if r.failure != nil && req.Decision.MaxHeight > 1080 {
		if r.cancel != nil {
			r.cancel()
		}
		return nil, r.failure
	}
	return r.mvSeqRunner.StartEncoder(ctx, req)
}

type smallMemoryTranscoder struct{ pictureTranscoder }

func (*smallMemoryTranscoder) UHDChannelMemory() bool { return false }

func TestUHDChannelNeedsMemoryNow(t *testing.T) {
	tc := &smallMemoryTranscoder{pictureTranscoder{hw: uhdHardware, cores: 8, measured: uhdMeasured(2.4)}}
	if p := testService(t, Options{Transcoder: tc}).newLibraryPicture(true, true); p.height != 1080 || p.limit != core.ChannelPictureMemory || p.grant == nil {
		t.Fatalf("picture with too little memory = %dp limit %q", p.height, p.limit)
	}
	// The check leaves 4K out for too little memory. That isn't the processor's fault.
	tc.measured = measuredAt(12, 9)
	tc.measured.UHD = 1
	if p := testService(t, Options{Transcoder: tc}).newLibraryPicture(true, true); p.height != 1080 || p.limit != core.ChannelPictureMemory {
		t.Fatalf("picture where 4K was left out = %dp limit %q", p.height, p.limit)
	}
}

// decidingTranscoder takes the real playback decision, which needs no FFmpeg.
type decidingTranscoder struct{ fakeContinuousTranscoder }

func (*decidingTranscoder) Decide(info core.MediaInfo, caps core.ClientCaps, opts core.DecideOptions) core.Decision {
	return transcode.Decide(info, caps, opts, transcode.Policy{})
}

// Every route's real decision, as it reaches a channel: apps stream channels, so
// one that takes HEVC only as a file does not get 4K.
func TestUHDChannelAsksWhatAnAppStreams(t *testing.T) {
	s := testService(t, Options{Transcoder: &decidingTranscoder{}})
	both := []string{"hevc", "h264"}
	for name, tc := range map[string]struct {
		caps core.ClientCaps
		want bool
	}{
		"Vela on Android, TS": {core.ClientCaps{Protocol: "vela", Product: "Vela", Platform: "Android", VideoCodecs: both, AudioCodecs: []string{"aac"}, Containers: []string{"mp4", "mpegts", "ts", "mkv"},
			HLSContainers: []string{"ts", "fmp4"}, HDR10: true, MaxHeight: 2160, MaxBitrateKbps: 80000}, true},
		"Vela in a browser, fMP4":   {core.ClientCaps{Protocol: "vela", Product: "Vela", Platform: "Web", VideoCodecs: both, AudioCodecs: []string{"aac"}, Containers: []string{"mp4"}, HLSContainers: []string{"fmp4"}, MaxHeight: 2160}, true},
		"1080p screen":              {core.ClientCaps{VideoCodecs: both, AudioCodecs: []string{"aac"}, MaxHeight: 1080}, false},
		"slow connection":           {core.ClientCaps{VideoCodecs: both, AudioCodecs: []string{"aac"}, MaxHeight: 2160, MaxBitrateKbps: 12000}, false},
		"no HEVC":                   {core.ClientCaps{VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}, MaxHeight: 2160}, false},
		"HEVC files, H.264 streams": {core.ClientCaps{VideoCodecs: both, TranscodeVideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}, Containers: []string{"mkv", "mpegts"}, MaxHeight: 2160}, false},
		"guide preview":             {core.ClientCaps{VideoCodecs: both, AudioCodecs: []string{"aac"}, MaxHeight: 2160, GuidePreview: true}, true},
	} {
		if got := s.playsUHDChannel(tc.caps); got != tc.want {
			t.Errorf("%s: 4K %v, want %v", name, got, tc.want)
		}
	}
}

type openingPlayback struct {
	fakePlayback
	known              bool
	ordinary, uhd      time.Duration
	noOrdinary, badUHD bool
	mu                 sync.Mutex
	stopped            []string
}

func (p *openingPlayback) ChannelReadyRelease(_ context.Context, _ *core.User, _ core.RatingKey, c core.ClientCaps) (string, bool) {
	return "uhd", p.known && c.ChannelPreloadMaxHeight() == 2160
}

func (p *openingPlayback) PrepareChannel(ctx context.Context, _ *core.User, key core.RatingKey, c core.ClientCaps, _ string) (*core.PlaySession, error) {
	id, wait, refuse := "ordinary", p.ordinary, p.noOrdinary
	if c.OpensReadyUHDChannelSource() {
		id, wait, refuse = "uhd", p.uhd, p.badUHD
	}
	select {
	case <-time.After(wait):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if refuse {
		return nil, core.ErrNotAvailable
	}
	return &core.PlaySession{ID: id, Key: key, Info: core.MediaInfo{Duration: 2 * time.Hour, Streams: []core.StreamInfo{{Type: "video", Codec: "h264"}}},
		Resolution: &core.Resolution{Release: core.Release{ID: id}}}, nil
}
func (p *openingPlayback) InputURL(id string) string { return "http://source/" + id }
func (p *openingPlayback) Stop(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopped = append(p.stopped, id)
}

// A tune starts with a 4K copy only if one is known to be ready and has opened by
// the time the ordinary copy would air. It never waits for one.
func TestUHDChannelOpensAReadyUHDCopyFirst(t *testing.T) {
	const s = time.Second
	for _, tc := range []struct {
		name   string
		pb     *openingPlayback
		height int
		want   string
		took   time.Duration
	}{
		{"ready", &openingPlayback{known: true, ordinary: s, uhd: s / 2}, 2160, "uhd", s / 2},
		{"ready just after the ordinary copy", &openingPlayback{known: true, ordinary: s, uhd: s + time.Millisecond}, 2160, "ordinary", s},
		{"slow", &openingPlayback{known: true, ordinary: s, uhd: 5 * s}, 2160, "ordinary", s},
		{"does not open", &openingPlayback{known: true, ordinary: s, uhd: s / 2, badUHD: true}, 2160, "ordinary", s},
		{"the only copy", &openingPlayback{known: true, ordinary: s, uhd: 3 * s, noOrdinary: true}, 2160, "uhd", 3 * s},
		{"none known", &openingPlayback{ordinary: s, uhd: 0}, 2160, "ordinary", s},
		{"1080p channel", &openingPlayback{known: true, ordinary: s, uhd: 0}, 1080, "ordinary", s},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := transcode.RawFormat{Width: tc.height * 16 / 9, Height: tc.height, FPSNum: 30, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "nv12"}
				runner := &broadcastFakeRunner{decoder: func(context.Context, transcode.DecoderRequest) (transcode.Decoder, error) {
					return &broadcastFakeDecoder{format: f, closed: make(chan struct{}), value: 90}, nil
				}}
				c := testChannel()
				p := &scheduleBroadcastPlanner{s: testService(t, Options{Playback: tc.pb, Now: time.Now}), channel: c, user: core.User{ID: 1, IsOwner: true}, format: f, runner: runner, sourceKbps: 3000}
				if _, err := p.s.SaveChannel(t.Context(), c); err != nil {
					t.Fatal(err)
				}
				now := time.Now()
				plan := p.programme(Programme{ID: "opening", ChannelID: c.ID, Start: now.Add(-time.Minute), End: now.Add(time.Hour), Item: c.Items[0]})
				d, release, err := plan.open(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				if took := time.Since(now); took != tc.took {
					t.Errorf("opened after %s, want %s", took, tc.took)
				}
				if got := p.sourceStateLocked(plan.id).release; got != tc.want {
					t.Errorf("opened %q, want %q", got, tc.want)
				}
				synctest.Wait()
				if slices.Contains(tc.pb.stopped, tc.want) {
					t.Error("the copy on air was stopped")
				}
				d.Close()
				release()
			})
		})
	}
}

type dyingUHDRunner struct {
	*mvSeqRunner
	dead atomic.Bool
}

func (r *dyingUHDRunner) StartEncoder(ctx context.Context, req transcode.EncoderRequest) (transcode.ContinuousEncoder, error) {
	enc, err := r.mvSeqRunner.StartEncoder(ctx, req)
	if err == nil && req.Decision.MaxHeight > 1080 {
		enc = &dyingEncoder{enc, &r.dead}
	}
	return enc, err
}

type dyingEncoder struct {
	transcode.ContinuousEncoder
	dead *atomic.Bool
}

func (e *dyingEncoder) Write(ctx context.Context, f transcode.RawFrame) error {
	if e.dead.Load() {
		return errors.New("hevc_nvenc: device lost")
	}
	return e.ContinuousEncoder.Write(ctx, f)
}

// slotRunner has a fixed number of encoders. One is free again only once the
// encoder that had it closed.
type slotRunner struct {
	transcode.ContinuousRunner
	mu   sync.Mutex
	free atomic.Int32
}

type slotEncoder struct {
	transcode.ContinuousEncoder
	once sync.Once
	free *atomic.Int32
}

func (e *slotEncoder) Close() error {
	err := e.ContinuousEncoder.Close()
	e.once.Do(func() { e.free.Add(1) })
	return err
}

func (r *slotRunner) StartEncoder(ctx context.Context, req transcode.EncoderRequest) (transcode.ContinuousEncoder, error) {
	need := int32(1)
	if req.KeepOneFree {
		need = 2
	}
	r.mu.Lock()
	if r.free.Load() < need {
		r.mu.Unlock()
		return nil, transcode.ErrTooManyTranscodes
	}
	r.free.Add(-1)
	r.mu.Unlock()
	enc, err := r.ContinuousRunner.StartEncoder(ctx, req)
	if err != nil {
		r.free.Add(1)
		return nil, err
	}
	return &slotEncoder{ContinuousEncoder: enc, free: &r.free}, nil
}

// A 4K channel goes to 1080p once, on the same running channel and in the same
// encoder's place, when its encoder stops or when someone without 4K finds no
// encoder left. Everyone stays, and nobody is refused.
func TestUHDChannelGoesOnAt1080p(t *testing.T) {
	uhd := core.ClientCaps{VideoCodecs: []string{"hevc", "h264"}}
	h264 := core.ClientCaps{VideoCodecs: []string{"h264"}, MaxHeight: 1080}
	for _, tc := range []struct {
		name   string
		slots  int32
		dies   bool
		joiner core.ClientCaps
		sizes  string // what runs afterwards
		kbps   int
		alone  bool
	}{
		{"its encoder stops with one viewer", 1, true, uhd, "1080", 8000, true},
		{"its encoder stops and someone joins", 1, true, uhd, "1080", 8000, false},
		{"an app without 4K finds no encoder", 1, false, h264, "1080", 8000, false},
		{"with a limit it is lowered to", 1, false, core.ClientCaps{MaxHeight: 1080, MaxBitrateKbps: 4000}, "1080", 4000, false},
		{"another encoder is free", 2, false, h264, "2160 1080", 0, false},
		{"an app with 4K joins", 1, false, uhd, "2160", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dying := &dyingUHDRunner{mvSeqRunner: &mvSeqRunner{segment: 2 * time.Second, readyIndex: true}}
			runner := &slotRunner{ContinuousRunner: dying}
			runner.free.Store(tc.slots)
			tr := &uhdTranscoder{plays: true}
			tr.hw, tr.cores, tr.measured, tr.runner = uhdHardware, 8, uhdMeasured(2.4), runner
			s := testService(t, Options{Transcoder: tr})
			c, err := s.SaveChannel(t.Context(), Channel{Name: "UHD", Number: "93", Kind: "virtual", OffAir: true, Enabled: true})
			if err != nil {
				t.Fatal(err)
			}
			tune := func(id string, caps core.ClientCaps) *session {
				t.Helper()
				ss := &session{info: SessionInfo{ID: id, Channel: c}, user: core.User{ID: 1, IsOwner: true}, caps: caps}
				if err := s.startBroadcast(t.Context(), ss); err != nil {
					t.Fatalf("%s was refused: %v", id, err)
				}
				return ss
			}
			first := tune("first", uhd)
			b := first.broadcast.broadcast
			if b.format.Height != 2160 || first.broadcast.attached.own.height != 2160 {
				t.Fatalf("started at %dp", first.broadcast.attached.own.height)
			}
			if tc.dies {
				dying.dead.Store(true)
				for deadline := time.Now().Add(20 * time.Second); b.reduced.Load() == nil; time.Sleep(10 * time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatal("the channel went on without its encoder")
					}
				}
			}
			second := first
			if !tc.alone {
				second = tune("second", tc.joiner)
				defer second.broadcast.close()
			}
			// The first viewer only goes on asking for its playlist.
			var body string
			for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				// Asked before the playlist: one that was made while the channel changed
				// over is rightly empty, also when that is done by the time it is here.
				first.mu.Lock()
				lease := first.broadcast
				first.mu.Unlock()
				_, err := lease.output()
				code, text := get(func(w http.ResponseWriter, r *http.Request) { s.serveBroadcastPlaylist(w, r, first) })
				if code == http.StatusOK && err == nil {
					body = text
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("the first viewer lost the channel: %d %s", code, text)
				}
			}
			defer first.broadcast.close()
			if !strings.Contains(body, "#EXTINF") {
				t.Errorf("the first viewer has nothing to play:\n%s", body)
			}
			if first.broadcast.broadcast != b || second.broadcast.broadcast != b || b.ctx.Err() != nil {
				t.Fatal("the channel started again")
			}
			b.mu.Lock()
			var sizes []int
			for _, r := range b.renditions {
				sizes = append(sizes, r.own.height)
				if tc.kbps > 0 && b.wantLocked(r, false).kbps != tc.kbps {
					t.Errorf("sent at %d kbps, want %d", b.wantLocked(r, false).kbps, tc.kbps)
				}
			}
			b.mu.Unlock()
			slices.Sort(sizes)
			slices.Reverse(sizes)
			if got := strings.Trim(fmt.Sprint(sizes), "[]"); got != tc.sizes {
				t.Errorf("runs %s, want %s", got, tc.sizes)
			}
			if noted := !s.uhdFailures.last.IsZero(); noted != tc.dies {
				t.Errorf("4K failure noted: %v", noted)
			}
			// Not newLibraryPicture: a slow test machine rightly gets the
			// busy-server picture while this channel falls behind.
			if s.uhdFailures.paused(time.Now()) {
				t.Error("one failure pauses 4K for the next channel")
			}
			if third, _ := s.libraryPictureFor(broadcastKey{channelID: c.ID}, true); tc.sizes == "1080" && third.height != 1080 {
				t.Errorf("offers %dp again", third.height)
			}
		})
	}
}

func TestUHDChannelNeedsRoomForOtherEncoders(t *testing.T) {
	for limit, height := range map[int]int{0: 2160, 1: 1080, 2: 1080, 3: 1080, 4: 2160} {
		s := testService(t, Options{Transcoder: limitedTranscoder{&pictureTranscoder{hw: uhdHardware, cores: 8, measured: uhdMeasured(2.4)}, limit}})
		if p := s.newLibraryPicture(true, true); p.height != height || !p.upgraded {
			t.Errorf("limit %d: %+v, want %dp", limit, p, height)
		}
	}
}

// Joins that were decided before the channel went to 1080p, and several refused at
// the same moment, all end in the one 1080p picture. Nothing starts 4K again, also
// when encoders are free.
func TestNothingRaisesAReducedUHDChannel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newStepOutput(newStagedChannel(t), 1)
		defer h.stop()
		b := h.b
		b.picture = libraryPicture{hardware: true, height: 2160, kbps: uhdKbps, upgraded: true}
		b.ladder = b.picture.ladder()
		b.format.Width, b.format.Height = 3840, 2160
		b.renditionID = func(height, kbps int, _ core.AudioEffects) string { return fmt.Sprintf("%d-%d", height, kbps) }
		uhd := core.Decision{VideoCodec: "hevc", MaxHeight: 2160, BitrateKbps: uhdKbps}
		hd := core.Decision{VideoCodec: "h264", MaxHeight: 1080, BitrateKbps: 8000}
		join := func(decision core.Decision, caps core.ClientCaps) (*broadcastLease, error) {
			return h.reg.acquire(t.Context(), broadcastKey{channelID: h.c.ID}, b.renditionID(decision.MaxHeight, decision.BitrateKbps, 0), decision,
				func() (*broadcast, error) { return nil, errors.New("already running") }, caps)
		}
		if _, err := join(uhd, core.ClientCaps{}); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				if _, err := join(hd, core.ClientCaps{MaxHeight: 1080}); err != nil {
					t.Errorf("an app without 4K was refused: %v", err)
				}
			})
		}
		wg.Wait()
		h.runner.mu.Lock()
		h.runner.limit = 4 // encoders become free
		h.runner.mu.Unlock()
		for _, caps := range []core.ClientCaps{{}, {MaxBitrateKbps: 6000}} { // stale 4K decisions
			lease, err := join(uhd, caps)
			if err != nil || lease.height != 1080 {
				t.Fatalf("stale 4K join: %+v, %v", lease, err)
			}
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		if len(b.renditions) != 1 || b.renditions["1080-8000"] == nil {
			t.Errorf("runs %v", b.renditions)
		}
		h.runner.mu.Lock()
		defer h.runner.mu.Unlock()
		if n := len(h.runner.encoders); n != 2 || h.runner.encoders[1].req.Decision.VideoCodec != "h264" {
			t.Errorf("%d encoders were started", n)
		}
	})
}

// Someone who is already watching gets the next piece as soon as it exists. Only a
// new viewer waits for an opening cushion.
func TestWatchingViewerRejoinsWithoutAnOpeningCushion(t *testing.T) {
	for _, watching := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			h := newStepChannel(t, 1)
			defer h.stop()
			h.b.segment = 4 * time.Second // longer than what the encoder has published
			ss, err := h.tune(t.Context(), "viewer", 0)
			if err != nil {
				t.Fatal(err)
			}
			if watching {
				h.playlist(t, ss)
			}
			began := time.Now()
			if err := h.s.awaitBroadcastStart(t.Context(), ss, ss.broadcast, h.c, ss.caps); err != nil {
				t.Fatal(err)
			}
			if waited := time.Since(began); (waited == 0) != watching {
				t.Errorf("watching=%v: waited %s", watching, waited)
			}
			ss.broadcast.close()
			ss.delivery.close()
		})
	}
}

// One failure costs one channel. A channel started after it that fails too, within
// ten minutes, pauses 4K for an hour and tells the owner once.
func TestRepeatedUHDFailuresPauseUHD(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var told, closed atomic.Int32
		s := &Service{o: Options{Now: time.Now, Logger: slog.New(slog.DiscardHandler), UHDPaused: func(time.Time) { told.Add(1) }, UHDWorks: func() { closed.Add(1) }}}
		expect := func(what string, paused bool, notices int32) {
			t.Helper()
			synctest.Wait()
			if got := s.uhdFailures.paused(time.Now()); got != paused || told.Load() != notices {
				t.Fatalf("%s: paused=%v after %d notices, want %v and %d", what, got, told.Load(), paused, notices)
			}
		}
		early := time.Now()
		time.Sleep(time.Minute)
		s.noteUHDFailure(early)
		expect("one failure", false, 0)
		s.noteUHDFailure(early)
		expect("a channel that ran beside it stops with it", false, 0)
		time.Sleep(uhdFailuresWithin)
		s.noteUHDFailure(time.Now())
		expect("two failures far apart", false, 0)
		time.Sleep(time.Minute)
		late := time.Now()
		time.Sleep(time.Minute)
		s.noteUHDFailure(late)
		expect("a later channel fails soon after", true, 1)
		s.noteUHDFailure(late)
		s.noteUHDPicture() // from a channel that began before the pause
		expect("another failure and a picture during the pause", true, 1)
		if closed.Load() != 0 {
			t.Fatal("the notice was withdrawn during the pause")
		}
		time.Sleep(uhdPause)
		expect("an hour later", false, 1)
		s.noteUHDPicture()
		s.noteUHDPicture()
		synctest.Wait()
		if closed.Load() != 1 {
			t.Fatalf("the notice was withdrawn %d times", closed.Load())
		}
		s.noteUHDFailure(time.Now())
		expect("one failure after the pause", false, 1)
		s.noteUHDFailure(time.Now())
		expect("a start in the same clock tick as the failure", false, 1)
	})
}

// Channels that start side by side and all fail are one failure, however long each
// took to fail. One that starts afterwards and fails is the second.
func TestOverlappingUHDStartsCountOnce(t *testing.T) {
	release := make(chan struct{})
	runner := &waitingUHDRunner{mvSeqRunner: &mvSeqRunner{segment: 2 * time.Second, readyIndex: true}, waiting: make(chan struct{}, 2), release: release}
	tc := &uhdTranscoder{plays: true}
	tc.hw, tc.cores, tc.measured, tc.runner = uhdHardware, 32, uhdMeasured(2.4), runner
	s := testService(t, Options{Transcoder: tc})
	start := func(number string) *session {
		c, err := s.SaveChannel(t.Context(), Channel{Name: "UHD " + number, Number: number, Kind: "virtual", OffAir: true, Enabled: true})
		if err != nil {
			t.Error(err)
		}
		ss := &session{info: SessionInfo{ID: number, Channel: c}, user: core.User{ID: 1, IsOwner: true}, caps: core.ClientCaps{VideoCodecs: []string{"hevc", "h264"}}}
		if err := s.startBroadcast(t.Context(), ss); err != nil {
			t.Errorf("channel %s: %v", number, err)
		}
		return ss
	}
	var wg sync.WaitGroup
	for _, number := range []string{"91", "92"} {
		wg.Go(func() { start(number).broadcast.close() })
	}
	<-runner.waiting
	<-runner.waiting // both are starting in 4K
	close(release)
	wg.Wait()
	if s.uhdFailures.paused(time.Now()) {
		t.Fatal("two channels that failed side by side paused 4K")
	}
	for !time.Now().After(s.uhdFailures.last) { // some clocks tick slowly
		time.Sleep(time.Millisecond)
	}
	start("93").broadcast.close()
	if !s.uhdFailures.paused(time.Now()) {
		t.Fatal("a later failed start did not pause 4K")
	}
}

type waitingUHDRunner struct {
	*mvSeqRunner
	waiting chan struct{}
	release chan struct{}
}

func (r *waitingUHDRunner) StartEncoder(ctx context.Context, req transcode.EncoderRequest) (transcode.ContinuousEncoder, error) {
	if req.Decision.MaxHeight > 1080 {
		select {
		case r.waiting <- struct{}{}:
		default:
		}
		<-r.release
		return nil, errors.New("hevc_nvenc: device lost")
	}
	return r.mvSeqRunner.StartEncoder(ctx, req)
}

// previewTranscoder counts the running encoders against a limit, as a server does.
type previewTranscoder struct {
	*uhdTranscoder
	limit int
	slots *slotRunner
}

func (p *previewTranscoder) VideoEncoderLimit() int { return p.limit }
func (p *previewTranscoder) EncodingCount() int     { return p.limit - int(p.slots.free.Load()) }

// Going through ten channels in the guide shows each in 4K while an encoder is to
// spare, never leaves one running behind, and never takes the last one for 4K.
func TestBrowsingTheGuideLeavesNoUHDEncoders(t *testing.T) {
	preview := core.ClientCaps{Protocol: "vela", VideoCodecs: []string{"hevc", "h264"}, MaxHeight: 2160, GuidePreview: true}
	for _, tc := range []struct{ limit, busy, height, channels int }{{4, 0, 2160, 1}, {4, 2, 2160, 10}, {4, 3, 1080, 2}} {
		slots := &slotRunner{ContinuousRunner: &mvSeqRunner{segment: 2 * time.Second, readyIndex: true}}
		slots.free.Store(int32(tc.limit - tc.busy))
		tr := &uhdTranscoder{plays: true}
		tr.hw, tr.cores, tr.measured, tr.runner = uhdHardware, 32, uhdMeasured(2.4), slots
		s := testService(t, Options{Transcoder: &previewTranscoder{tr, tc.limit, slots}})
		tune := func(number int, caps core.ClientCaps) *session {
			t.Helper()
			c, err := s.SaveChannel(t.Context(), Channel{Name: fmt.Sprint("UHD ", number), Number: fmt.Sprint(number), Kind: "virtual", OffAir: true, Enabled: true})
			if err != nil {
				t.Fatal(err)
			}
			ss := &session{info: SessionInfo{ID: fmt.Sprint(number), Channel: c}, user: core.User{ID: 1, IsOwner: true}, caps: caps}
			if err := s.startBroadcast(t.Context(), ss); err != nil {
				t.Fatalf("%d busy, channel %d: %v", tc.busy, number, err)
			}
			return ss
		}
		for number := range tc.channels {
			ss := tune(100+number, preview)
			if got := ss.broadcast.broadcast.format.Height; got != tc.height {
				t.Errorf("%d busy: channel %d previews at %dp, want %dp", tc.busy, number, got, tc.height)
			}
			b := ss.broadcast.broadcast
			ss.broadcast.close()
			if tc.height == 2160 {
				if b.ctx.Err() == nil || s.broadcasts.running(broadcastKey{channelID: ss.info.Channel.ID}) != nil {
					t.Errorf("%d busy: channel %d was kept", tc.busy, number)
				}
				if used := tc.limit - tc.busy - int(slots.free.Load()); used != 0 {
					t.Fatalf("%d busy: %d encoders left after channel %d", tc.busy, used, number)
				}
			} else {
				s.broadcasts.discardCold(b)
				b.close()
			}
		}
		if tc.busy != 2 {
			continue
		}
		// A 4K picture that already runs is shared without another encoder.
		first := tune(200, core.ClientCaps{VideoCodecs: []string{"hevc", "h264"}})
		slots.free.Store(0)
		second := &session{info: SessionInfo{ID: "guide", Channel: first.info.Channel}, user: first.user, caps: preview}
		if err := s.startBroadcast(t.Context(), second); err != nil || second.broadcast.attached != first.broadcast.attached {
			t.Fatalf("a preview does not share the running 4K picture: %v", err)
		}
		second.broadcast.close()
		if b := first.broadcast.broadcast; b.ctx.Err() != nil {
			t.Error("leaving the preview ended the channel for its viewer")
		}
		first.broadcast.close()
	}
}

// A preview that saw a spare encoder which another one then took starts at the
// ordinary 1080p picture, and that does not count as a failed 4K encoder. No other
// channel runs here: one that fell behind would lower the picture by itself.
func TestPreviewThatLosesTheSpareEncoderStartsAt1080p(t *testing.T) {
	slots := &slotRunner{ContinuousRunner: &mvSeqRunner{segment: 2 * time.Second, readyIndex: true}}
	slots.free.Store(1)
	tr := &uhdTranscoder{plays: true}
	tr.hw, tr.cores, tr.measured, tr.runner = uhdHardware, 32, uhdMeasured(2.4), slots
	s := testService(t, Options{Transcoder: limitedPreview{tr}}) // its count is out of date
	c, err := s.SaveChannel(t.Context(), Channel{Name: "UHD", Number: "300", Kind: "virtual", OffAir: true, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	ss := &session{info: SessionInfo{ID: "guide", Channel: c}, user: core.User{ID: 1, IsOwner: true},
		caps: core.ClientCaps{Protocol: "vela", VideoCodecs: []string{"hevc", "h264"}, MaxHeight: 2160, GuidePreview: true}}
	if err := s.startBroadcast(t.Context(), ss); err != nil {
		t.Fatal(err)
	}
	defer ss.broadcast.close()
	if p := ss.broadcast.broadcast.picture; p.height != 1080 || p.kbps != 8000 {
		t.Errorf("started at %dp and %d kbps", p.height, p.kbps)
	}
	if !s.uhdFailures.last.IsZero() {
		t.Error("counted as a failed 4K encoder")
	}
}

type limitedPreview struct{ *uhdTranscoder }

func (limitedPreview) VideoEncoderLimit() int { return 4 }
func (limitedPreview) EncodingCount() int     { return 0 }
