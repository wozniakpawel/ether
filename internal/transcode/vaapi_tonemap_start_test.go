package transcode

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestUnprovenVAAPI4KToneMapStartsAt720p(t *testing.T) {
	// FraMeSToR DV profile 7 decodes from its HDR10 base layer. The
	// requested H.264 output requires SDR.
	info := core.MediaInfo{
		Container: "mkv",
		Streams: []core.StreamInfo{
			{Type: "video", Codec: "hevc", Width: 3840, Height: 2160, DolbyVision: true, DolbyVisionProfile: 7},
			{Index: 1, Type: "audio", Codec: "truehd", Channels: 8},
		},
	}
	caps := core.ClientCaps{
		HDR10:     true,
		MaxHeight: 1080, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"},
		HLSContainers: []string{"mpegts"}, TranscodeVideoCodecs: []string{"h264"},
	}
	opts := core.DecideOptions{
		DirectStream: true, MaxHeight: 1080, AudioStream: 1, SubtitleStream: -1,
		Protocol: core.ProtocolHLS,
	}
	key := vaapiSpeedKey{
		vaapiToneKey: vaapiToneKey{source: rangeHDR10, encoder: "h264_vaapi"},
		input:        2160, output: 1080,
	}
	for _, tc := range []struct {
		name     string
		result   *vaapiSpeedResult
		protocol string
		want     int
	}{
		{name: "cold", want: 720},
		{name: "failed calibration", result: &vaapiSpeedResult{}, want: 720},
		{name: "rc6 repeat", result: &vaapiSpeedResult{method: vaapiToneVulkanVPP, cpu: 0.97764, gpu: 1.03058}, want: 720},
		{name: "fast CPU", result: &vaapiSpeedResult{cpu: 1.8}, want: 1080},
		{name: "fast GPU", result: &vaapiSpeedResult{method: vaapiToneVulkanVPP, cpu: 0.98, gpu: 1.6}, want: 1080},
		{name: "progressive", protocol: core.ProtocolHTTP, want: 720},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &Manager{}
			st := &hardwareState{
				hw: core.HWAccel{Name: AccelVAAPI, Device: "/dev/dri/renderD128", Encoders: []string{"h264_vaapi"}},
				feat: features{
					encoders: map[string]bool{"h264_vaapi": true},
					filters:  map[string]bool{"tonemapx": true, "scale_vaapi": true},
				},
			}
			st.vaapiSpeed = newVAAPISpeedCacheFor(m, st)
			m.state.Store(st)
			t.Cleanup(st.vaapiSpeed.close)
			if tc.result != nil {
				done := make(chan struct{})
				close(done)
				st.vaapiSpeed.runs[key] = &vaapiSpeedEntry{done: done, result: *tc.result}
			}
			request := opts
			if tc.protocol != "" {
				request.Protocol = tc.protocol
			}
			d := m.Decide(info, caps, request)
			if !d.ToneMap || d.MaxHeight != tc.want {
				t.Fatalf("got tone-map=%v at %dp, want tone-map at %dp (%s)", d.ToneMap, d.MaxHeight, tc.want, d.Reason)
			}
			wantCode, wantReason := "encoder_tonemap_calibration_pending", "tone-map speed at higher quality has not been confirmed yet"
			if tc.result != nil && (tc.result.cpu > 0 || tc.result.gpu > 0) {
				wantCode, wantReason = ReasonEncoderToneMapCapacity, "server encoder capacity"
			}
			if tc.want == 720 && (d.ReasonCode != wantCode || !strings.Contains(d.Reason, wantReason)) {
				t.Fatalf("server-limited tone map lacked its delivery reason: %+v", d)
			}
			if tc.want == 1080 && d.ReasonCode != "" {
				t.Fatalf("proven 1080p tone map got a capacity warning: %+v", d)
			}
			t.Logf("tone-map rung %dp", d.MaxHeight)
		})
	}
}

func TestVAAPICalibrationLogsFailureOncePerKey(t *testing.T) {
	var logs bytes.Buffer
	calls := 0
	m := (&Manager{
		tempDir: t.TempDir(),
		log:     slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})),
		runner: sourceProbeTestRunner{run: func(context.Context, Command) error {
			calls++
			return errors.New("sample encoder failed")
		}},
	}).setTestState(hardwareState{
		feat: features{vaapiToneMap: func(vaapiToneKey) vaapiToneMethod { return "" }},
	})
	cache := newVAAPISpeedCache(m)
	t.Cleanup(cache.close)
	key := vaapiSpeedKey{
		vaapiToneKey: vaapiToneKey{source: rangeHDR10, encoder: "h264_vaapi"},
		input:        2160, output: 1080,
	}
	_, done := cache.demand(key)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("calibration did not finish")
	}
	result, again := cache.demand(key)
	if again != done || result.cpu != 0 || result.gpu != 0 || calls != 1 {
		t.Fatalf("failure was not cached for this key: result=%+v calls=%d", result, calls)
	}
	got := logs.String()
	if strings.Count(got, "level=WARN") != 1 || !strings.Contains(got, "generate HDR sample") || !strings.Contains(got, "sample encoder failed") {
		t.Fatalf("wanted one warning with the failing step and error, got %q", got)
	}
}

func TestLiveSDRCalibrationReusesStoredHardwareResult(t *testing.T) {
	m := &Manager{tempDir: t.TempDir(), log: slog.New(slog.DiscardHandler)}
	m.opts.decodeDB = store.OpenTest(t)
	var runs int
	m.runner = sourceProbeTestRunner{run: func(_ context.Context, cmd Command) error {
		runs++
		if cmd.Path == "ffprobe" {
			_, err := io.WriteString(cmd.Stdout, "yuv420p,tv,bt709,bt709,bt709\n")
			return err
		}
		if cmd.Stdout != nil {
			mustContain(t, cmd.Args, "scale_vaapi=w=1920:h=1080:format=p010le", "-bf 0")
			fps := "64.00"
			if strings.Contains(strings.Join(cmd.Args, " "), "libplacebo=") {
				fps = "75.00"
			}
			_, err := io.WriteString(cmd.Stdout, "frame=150\nfps="+fps+"\nprogress=end\n")
			return err
		}
		return nil
	}}
	st := &hardwareState{
		ffprobe: "ffprobe",
		hw:      core.HWAccel{Name: AccelVAAPI, Encoders: []string{"h264_vaapi"}},
		feat: features{
			filters:  map[string]bool{"tonemapx": true, "scale_vaapi": true, "libplacebo": true, "hwdownload": true, "hwupload": true},
			hwaccels: map[string]bool{"vulkan": true},
		},
	}
	for _, tc := range []struct {
		identity liveSDRStoreIdentity
		runs     int
	}{
		{liveSDRStoreIdentity{build: "ffmpeg-build", key: "gpu-driver"}, 6},
		{liveSDRStoreIdentity{build: "ffmpeg-build", key: "gpu-driver"}, 6},
		{liveSDRStoreIdentity{build: "ffmpeg-build", key: "gpu-new-driver"}, 12},
		{liveSDRStoreIdentity{build: "new-ffmpeg-build", key: "gpu-driver"}, 18},
		{liveSDRStoreIdentity{build: "ffmpeg-build", key: "gpu-driver"}, 18},
	} {
		cache := newVAAPISpeedCacheFor(m, st)
		result, ok := cache.prepareLiveSDRForIdentity(t.Context(), tc.identity)
		cache.close()
		choice := result.choose(1080, false, 0, 0)
		if runs != tc.runs || !ok || !result.cpuScale || result.cpu != 1.28 || result.gpu != 1.5 ||
			choice.Route != "gpu" || choice.method != vaapiToneVulkanVPP {
			t.Fatalf("identity %q: want %d total runs and fastest qualified Vulkan route, got %d and %+v (known %t)", tc.identity, tc.runs, runs, result, ok)
		}
	}
}

func TestLiveSDRCalibrationAdoptsMatchingLegacyResult(t *testing.T) {
	m := &Manager{log: slog.New(slog.DiscardHandler)}
	db := store.OpenTest(t)
	m.opts.decodeDB = db
	m.runner = sourceProbeTestRunner{run: func(context.Context, Command) error {
		t.Fatal("stored calibration started a benchmark")
		return nil
	}}
	ctx := t.Context()
	identity := liveSDRStoreIdentity{build: "ffmpeg-build", key: "gpu-driver", legacy: "legacy-digest"}
	if _, err := db.ExecContext(ctx, `INSERT INTO transcode_live_sdr
		(identity, factor, hardware_scale, gpu_factor, gpu_method) VALUES (?, 1.25, 1, 1.5, ?)`,
		identity.legacy, vaapiToneVulkanVPP); err != nil {
		t.Fatal(err)
	}
	load := func(identity liveSDRStoreIdentity) {
		t.Helper()
		cache := newVAAPISpeedCacheFor(m, &hardwareState{})
		defer cache.close()
		result, ok := cache.prepareLiveSDRForIdentity(ctx, identity)
		if !ok || !result.liveSDR || !result.cpuScale || result.cpu != 1.25 ||
			result.gpu != 1.5 || result.method != vaapiToneVulkanVPP {
			t.Fatalf("expected adopted CPU and GPU results, got %+v (known %t)", result, ok)
		}
	}
	load(identity)
	if _, err := db.ExecContext(ctx, `UPDATE transcode_live_sdr SET factor=2 WHERE identity=?`, identity.legacy); err != nil {
		t.Fatal(err)
	}
	load(identity)
	identity.legacy = "changed-legacy-digest"
	load(identity)
	var count int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM transcode_live_sdr_hardware`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("expected one adopted row, got %d (error %v)", count, err)
	}
}

func TestLiveSDRCalibrationManagedActivationRestoresOrWaitsForQuiet(t *testing.T) {
	for _, stored := range []bool{true, false} {
		name := "missing"
		if stored {
			name = "stored"
		}
		t.Run(name, func(t *testing.T) {
			var idle atomic.Bool
			started := make(chan struct{}, 1)
			m := &Manager{tempDir: t.TempDir(), log: slog.New(slog.DiscardHandler)}
			m.opts.hardwareCachePath, m.opts.hardwareProbeIdle, m.opts.decodeDB = "managed", idle.Load, store.OpenTest(t)
			m.runner = sourceProbeTestRunner{run: func(context.Context, Command) error {
				started <- struct{}{}
				return errors.New("synthetic identity probe stopped before benchmarking")
			}}
			st := &hardwareState{hw: core.HWAccel{Name: AccelVAAPI, Encoders: []string{"h264_vaapi"}},
				feat: features{filters: map[string]bool{"tonemapx": true, "scale_vaapi": true}}}
			decode := newDecodeProbeCache(m.runner, "", "", m.tempDir, nil)
			decode.restoreHardwareCache(cachedHardwareDevice{DecodeBuild: "ffmpeg-build", DecodeIdentity: "gpu-driver"})
			defer decode.close()
			st.feat.decode = decode
			st.vaapiSpeed = newVAAPISpeedCacheFor(m, st)
			defer st.vaapiSpeed.close()
			m.state.Store(st)
			if stored {
				key := capabilityStoreKey("", "gpu-driver", decodeKey{
					operation: "live-sdr", variant: liveSDRVariant, accel: AccelVAAPI, device: vaapiDevice(st.hw), codec: "h264",
				})
				if _, err := m.opts.decodeDB.ExecContext(t.Context(), `INSERT INTO transcode_live_sdr_hardware
					(build, device_scope, factor, hardware_scale, gpu_factor, gpu_method)
					VALUES ('ffmpeg-build', ?, 1.5, 1, 0, '')`, key); err != nil {
					t.Fatal(err)
				}
			}
			m.PrepareLiveSDR(t.Context())
			if stored {
				waitForHardwareCache(t, func() bool {
					result, ok := st.vaapiSpeed.measured(liveSDRKey)
					return ok && result.cpu == 1.5 && result.cpuScale
				})
			}
			select {
			case <-started:
				t.Fatal("activation started a graphics check while a viewer was active")
			case <-time.After(25 * time.Millisecond):
			}
			if !stored {
				idle.Store(true)
				select {
				case <-started:
				case <-time.After(5 * time.Second):
					t.Fatal("activation lost the missing calibration instead of checking when quiet")
				}
			}
		})
	}
}

func TestVAAPICalibrationManagedRestoresInterruptedHigherRung(t *testing.T) {
	m := &Manager{log: slog.New(slog.DiscardHandler)}
	m.opts.hardwareCachePath, m.opts.decodeDB = "managed", store.OpenTest(t)
	st := &hardwareState{hw: core.HWAccel{Name: AccelQSV}}
	decode := newDecodeProbeCache(nil, "", "", t.TempDir(), nil)
	defer decode.close()
	decode.db = m.opts.decodeDB
	decode.restoreHardwareCache(cachedHardwareDevice{DecodeBuild: "ffmpeg-build", DecodeIdentity: "gpu-driver"})
	st.feat.decode = decode
	st.vaapiSpeed = newVAAPISpeedCacheFor(m, st)
	defer st.vaapiSpeed.close()
	m.state.Store(st)
	key := vaapiSpeedKey{vaapiToneKey: vaapiToneKey{source: rangeHDR10, encoder: "h264_qsv"}, input: 2160, output: 1080}
	if _, err := m.opts.decodeDB.ExecContext(t.Context(), `INSERT INTO transcode_tone_speed (
		build, device_scope, source_range, encoder, ten_bit, full_range, input_height, output_height, fps,
		gpu_method, cpu_factor, gpu_factor, software_decode, hardware_scale)
		VALUES (?, ?, ?, ?, false, false, 2160, 1080, 0, '', 1.6, 0, false, true)`,
		decode.build, toneSpeedScope(decode, st.hw, st.feat), key.source, key.encoder); err != nil {
		t.Fatal(err)
	}
	st.vaapiSpeed.loadStored(t.Context(), decode)
	result, done := st.vaapiSpeed.demand(key)
	higher, ok := higherToneSpeedKey(key, result)
	if !ok || result.cpu != 1.6 || done != nil || !st.vaapiSpeed.observed[higher] || st.vaapiSpeed.runs[higher] != nil {
		t.Fatal("loading the lower rung did not stage the interrupted higher rung for the idle worker")
	}
}

// What a card was measured with is known after a restart, on PostgreSQL too.
func TestToneSpeedSurvivesARestart(t *testing.T) {
	db := store.OpenTest(t)
	server := func() (*hardwareState, *decodeProbeCache) {
		m := &Manager{log: slog.New(slog.DiscardHandler)}
		m.opts.decodeDB = db
		st := &hardwareState{hw: core.HWAccel{Name: AccelVAAPI}}
		decode := newDecodeProbeCache(nil, "", "", t.TempDir(), nil)
		t.Cleanup(decode.close)
		decode.db = db
		decode.restoreHardwareCache(cachedHardwareDevice{DecodeBuild: "ffmpeg-build", DecodeIdentity: "gpu-driver"})
		st.feat.decode = decode
		st.vaapiSpeed = newVAAPISpeedCacheFor(m, st)
		t.Cleanup(st.vaapiSpeed.close)
		m.state.Store(st)
		return st, decode
	}
	measured := map[vaapiSpeedKey]vaapiSpeedResult{
		{vaapiToneKey: vaapiToneKey{source: rangeHDR10, encoder: "h264_vaapi"}, input: 2160, output: 1080}:                           {cpu: 1.6, cpuScale: true},
		{vaapiToneKey: vaapiToneKey{source: rangeHDR10, encoder: "hevc_vaapi", tenBit: true, full: true}, input: 2160, output: 2160}: {cpu: 1.7, softwareDecode: true, cpuScale: true},
	}
	st, _ := server()
	for key, result := range measured {
		st.vaapiSpeed.saveMeasurement(key, result)
	}
	again, decode := server()
	again.vaapiSpeed.loadStored(t.Context(), decode)
	for key, want := range measured {
		want.restored = true
		if got, ok := again.vaapiSpeed.measured(key); !ok || got != want {
			t.Errorf("%+v: %+v (known: %v), want %+v", key, got, ok, want)
		}
	}
}

func TestLiveSDRCalibrationManagedRetriesTimeout(t *testing.T) {
	db := store.OpenTest(t)
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		m := &Manager{tempDir: dir, log: slog.New(slog.DiscardHandler)}
		m.opts.hardwareCachePath, m.opts.decodeDB = "managed", db
		samples := 0
		m.runner = sourceProbeTestRunner{run: func(_ context.Context, cmd Command) error {
			if argValue(cmd.Args, "-c:v") == "libx265" {
				samples++
				if samples == 1 {
					return context.DeadlineExceeded
				}
			}
			if cmd.Stdout != nil {
				_, err := io.WriteString(cmd.Stdout, "frame=150\nfps=75\nprogress=end\n")
				return err
			}
			return nil
		}}
		st := &hardwareState{hw: core.HWAccel{Name: AccelVAAPI, Encoders: []string{"h264_vaapi"}},
			feat: features{filters: map[string]bool{"tonemapx": true, "scale_vaapi": true}}}
		st.vaapiSpeed = newVAAPISpeedCacheFor(m, st)
		defer st.vaapiSpeed.close()
		m.state.Store(st)
		identity := liveSDRStoreIdentity{build: "ffmpeg", key: "gpu"}
		got, ok := st.vaapiSpeed.prepareLiveSDRForIdentity(t.Context(), identity)
		if !ok || samples != 2 || got.incomplete || got.cpu <= 0 {
			t.Fatalf("incomplete 1080p measurement was not retried: samples=%d result=%+v", samples, got)
		}
	})
}

func TestVAAPICalibrationYieldsToPlaybackEncode(t *testing.T) {
	started := make(chan struct{}, 2)
	canceled := make(chan struct{}, 2)
	canDrain := make(chan struct{})
	allowDrain := sync.OnceFunc(func() { close(canDrain) })
	m := (&Manager{
		tempDir: t.TempDir(),
		log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		runner: sourceProbeTestRunner{run: func(ctx context.Context, _ Command) error {
			started <- struct{}{}
			<-ctx.Done()
			canceled <- struct{}{}
			<-canDrain
			return ctx.Err()
		}},
	}).setTestState(hardwareState{
		feat: features{vaapiToneMap: func(vaapiToneKey) vaapiToneMethod { return "" }},
	})
	cache := newVAAPISpeedCache(m)
	t.Cleanup(cache.close)
	defer allowDrain()
	key := vaapiSpeedKey{
		vaapiToneKey: vaapiToneKey{source: rangeHDR10, encoder: "h264_vaapi"},
		input:        2160, output: 1080,
	}
	life := &encoderLifetime{m: m}
	finish := func(work []*encoderWork) {
		for _, item := range work {
			item.finish()
		}
	}
	first, err := life.runWork(true)
	if err != nil {
		t.Fatal(err)
	}
	defer finish(first)
	_, done := cache.demand(key)
	select {
	case <-started:
		t.Fatal("calibration started during playback")
	case <-time.After(25 * time.Millisecond):
	}
	finish(first)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("calibration failed to start once playback was idle")
	}

	next := make(chan []*encoderWork, 1)
	go func(result chan<- []*encoderWork) {
		work, _ := life.runWork(true)
		result <- work
	}(next)
	defer func() {
		allowDrain()
		if next != nil {
			finish(<-next)
		}
	}()
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("new playback encode did not cancel calibration")
	}
	select {
	case work := <-next:
		next = nil
		finish(work)
		t.Fatal("playback encoder could start before calibration exited")
	default:
	}
	allowDrain()
	second := <-next
	next = nil
	defer finish(second)
	select {
	case <-done:
		t.Fatal("preempted calibration completed as a measurement")
	default:
	}
	if result, measured := cache.measured(key); measured {
		t.Fatalf("preempted calibration cached %+v", result)
	}
	finish(second)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("preempted calibration did not retry when playback ended")
	}
}

func TestFixedVAAPIToneMapHonorsAutoCapacity(t *testing.T) {
	// Scope 4K Dolby Vision profile 8 (HDR10 base layer), matching Dune on Google TV.
	info := core.MediaInfo{Container: "mkv", Streams: []core.StreamInfo{
		{
			Type: "video", Codec: "hevc", Width: 3840, Height: 1600,
			DolbyVision: true, DolbyVisionProfile: 8,
			ColorTransfer: "smpte2084", ColorPrimaries: "bt2020", ColorSpace: "bt2020nc",
		},
	}}
	caps := core.ClientCaps{
		VideoCodecs:   []string{"hevc", "h264"},
		HLSContainers: []string{"fmp4"},
		ExplicitNoHDR: true,
	}
	for _, accel := range []string{AccelVAAPI, AccelQSV} {
		t.Run(accel, func(t *testing.T) {
			hevcEnc := "hevc_" + accel
			h264Enc := "h264_" + accel
			m := &Manager{}
			st := &hardwareState{
				hw: core.HWAccel{Name: accel, Device: "/dev/dri/renderD128", Encoders: []string{hevcEnc, h264Enc}},
				feat: features{
					encoders: map[string]bool{hevcEnc: true, h264Enc: true},
					filters:  map[string]bool{"tonemapx": true, "scale_vaapi": true},
				},
			}
			st.vaapiSpeed = newVAAPISpeedCacheFor(m, st)
			m.state.Store(st)
			t.Cleanup(st.vaapiSpeed.close)

			auto := m.Decide(info, caps, core.DecideOptions{AudioStream: -1, SubtitleStream: -1})
			outW, outH := displayOutputSize(info.Video(), auto.MaxHeight)
			if !auto.ToneMap || auto.ReasonCode != "encoder_tonemap_calibration_pending" || vaapiResolutionClass(outW, outH) != 720 {
				t.Fatalf("unexpected Auto decision on %s: %+v", accel, auto)
			}
			variants, _ := VelaQualityVariants(info, auto, caps, 0, 0, 0, QualitySupport{HEVC: true, ToneMap: true})
			has4K, has1080p, has720p := false, false, false
			for _, fixed := range variants {
				err := m.AdmitDecision(info, fixed.Decision)
				switch fixed.StepHeight {
				case 2160:
					has4K = true
					if fixed.Rung.ID != "2160p24000k-hevc-sdr" {
						t.Fatalf("unexpected 4K SDR tone-map rung ID %q", fixed.Rung.ID)
					}
					var graph *GraphError
					if !errors.As(err, &graph) || graph.Code != ReasonEncoderToneMapCapacity {
						t.Fatalf("%s fixed 4K admission = %v, want tone-map capacity refusal", accel, err)
					}
				case 1080:
					has1080p = true
					var graph *GraphError
					if !errors.As(err, &graph) || graph.Code != ReasonEncoderToneMapCapacity {
						t.Fatalf("%s fixed 1080p admission = %v, want tone-map capacity refusal", accel, err)
					}
				case 720:
					has720p = true
					if err != nil {
						t.Fatalf("%s fixed 720p admission = %v", accel, err)
					}
				}
			}
			if !has4K || !has1080p || !has720p {
				t.Fatalf("%s missing fixed test variants: 4K=%v 1080p=%v 720p=%v (%+v)", accel, has4K, has1080p, has720p, variants)
			}

			// Once 1080p calibrates fast enough while 2160p remains unproven/slow,
			// 1080p fixed options become admissible while 2160p stays withheld.
			done := make(chan struct{})
			close(done)
			st.vaapiSpeed.runs[vaapiSpeedKey{
				vaapiToneKey: vaapiToneKey{source: rangeHDR10, encoder: hevcEnc},
				input:        2160, output: 1080,
			}] = &vaapiSpeedEntry{done: done, result: vaapiSpeedResult{cpu: 1.8}}
			st.vaapiSpeed.runs[vaapiSpeedKey{
				vaapiToneKey: vaapiToneKey{source: rangeHDR10, encoder: hevcEnc},
				input:        2160, output: 2160,
			}] = &vaapiSpeedEntry{done: done, result: vaapiSpeedResult{cpu: 0.72, gpu: 0.85}}

			for _, fixed := range variants {
				err := m.AdmitDecision(info, fixed.Decision)
				switch fixed.StepHeight {
				case 2160:
					var graph *GraphError
					if !errors.As(err, &graph) || graph.Code != ReasonEncoderToneMapCapacity {
						t.Fatalf("%s calibrated slow 4K admission = %v, want tone-map capacity refusal", accel, err)
					}
				case 1080, 720:
					if err != nil {
						t.Fatalf("%s calibrated %dp admission = %v, want nil", accel, fixed.StepHeight, err)
					}
				}
			}
		})
	}
}

func TestSessionCanSwapToVideoCopy(t *testing.T) {
	sdr := core.MediaInfo{
		Container: "mkv",
		Streams: []core.StreamInfo{
			{Type: "video", Codec: "hevc", Width: 3840, Height: 1600, BitDepth: 10},
		},
	}

	// Fixed encoded fMP4 HLS session (no Matroska copy contract, VideoCopy == false)
	// cannot transition to a video copy via SwapInput.
	fixedEncoded := &Session{
		container: ContainerFMP4,
		info:      sdr,
		decision:  core.Decision{Kind: core.DecisionTranscode, VideoCopy: false, VideoCodec: "hevc", MaxHeight: 1600},
	}
	if fixedEncoded.CanSwapToVideoCopy() || fixedEncoded.SwapWouldCopyVideo(sdr) {
		t.Fatal("encoded fMP4 session reported it could swap to video copy")
	}

	// An adaptive session currently producing a non-primary encoded rung (wantTrack != 0)
	// stays on that encoded rung across SwapInput and cannot swap to a video copy.
	copyContract, ok := contractOf(sdr, core.Decision{Kind: core.DecisionRemux, VideoCopy: true})
	if !ok {
		t.Fatal("expected copy contract")
	}
	fixedRung := &Session{
		container: ContainerMatroska,
		info:      sdr,
		decision:  core.Decision{Kind: core.DecisionRemux, VideoCopy: true},
		contract:  copyContract,
		wantTrack: 1,
	}
	if fixedRung.CanSwapToVideoCopy() || fixedRung.SwapWouldCopyVideo(sdr) {
		t.Fatal("non-zero wantTrack reported it could swap to video copy")
	}

	// Once copyFallback is latched, the session always encodes.
	fallbackSess := &Session{
		container:    ContainerMatroska,
		info:         sdr,
		decision:     core.Decision{Kind: core.DecisionRemux, VideoCopy: true},
		contract:     copyContract,
		copyFallback: true,
	}
	if fallbackSess.CanSwapToVideoCopy() || fallbackSess.SwapWouldCopyVideo(sdr) {
		t.Fatal("copyFallback session reported it could swap to video copy")
	}

	// A Matroska session with a copied contract on track 0 currently encoding
	// an incompatible fallback source can still swap back to a matching video copy.
	recoverable := &Session{
		container: ContainerMatroska,
		info:      sdr,
		decision:  core.Decision{Kind: core.DecisionTranscode, VideoCopy: false, VideoCodec: "hevc"},
		contract:  copyContract,
	}
	if !recoverable.CanSwapToVideoCopy() || !recoverable.SwapWouldCopyVideo(sdr) {
		t.Fatal("Matroska session with copied contract could not recover to matching SDR copy")
	}
}

func TestRestartRefreshesToneMapHeightAfterCalibration(t *testing.T) {
	info := core.MediaInfo{Container: "mkv", Streams: []core.StreamInfo{
		{Type: "video", Codec: "hevc", Width: 3840, Height: 2160, DolbyVision: true, DolbyVisionProfile: 7},
	}}
	caps := core.ClientCaps{
		ExplicitNoHDR: true, VideoCodecs: []string{"hevc"}, HLSContainers: []string{"fmp4"},
		TranscodeVideoCodecs: []string{"hevc"},
	}
	m := &Manager{}
	st := &hardwareState{
		hw: core.HWAccel{Name: AccelVAAPI, Device: DefaultVAAPIDevice, Encoders: []string{"hevc_vaapi"}},
		feat: features{
			encoders: map[string]bool{"hevc_vaapi": true},
			filters:  map[string]bool{"tonemapx": true, "scale_vaapi": true},
		},
	}
	st.vaapiSpeed = newVAAPISpeedCacheFor(m, st)
	m.state.Store(st)
	t.Cleanup(st.vaapiSpeed.close)
	d := m.Decide(info, caps, core.DecideOptions{AudioStream: -1, SubtitleStream: -1, Protocol: core.ProtocolHLS})
	if !d.ToneMap || d.MaxHeight != 720 || d.ToneMapCalibrationMaxHeight != 2160 {
		t.Fatalf("unexpected provisional decision: %+v", d)
	}
	s := &Session{m: m, hw: st, info: info, decision: d, proto: core.ProtocolHLS, container: ContainerFMP4}
	rp := runPlan{decision: d, planEnd: -1}
	done := make(chan struct{})
	key := vaapiSpeedKey{vaapiToneKey: vaapiToneKey{source: rangeHDR10, encoder: "hevc_vaapi"}, input: 2160, output: 1080}
	st.vaapiSpeed.runs[key] = &vaapiSpeedEntry{done: done, result: vaapiSpeedResult{cpu: 1.35, gpu: 2.39, method: vaapiToneVPP}}
	if s.refreshToneMapHeightLocked(st, &rp, 10) || rp.decision.MaxHeight != 720 {
		t.Fatal("pending calibration lifted the ceiling")
	}
	close(done)
	if !s.refreshToneMapHeightLocked(st, &rp, 10) || rp.decision.MaxHeight != 1080 || rp.decision.BitrateKbps != d.BitrateKbps {
		t.Fatalf("restart did not use the proven 1080p route within the published bitrate: %+v", rp.decision)
	}
	rp.decision = d
	s.qualityPinned = true
	if s.refreshToneMapHeightLocked(st, &rp, 10) {
		t.Fatal("restart changed an explicitly selected quality")
	}
	s.qualityPinned = false
	s.done = []map[int]bool{{11: true}}
	if s.refreshToneMapHeightLocked(st, &rp, 10) {
		t.Fatal("seek would change the configuration of an already published segment")
	}
	s.fmp4Inits = map[clockScope]fmp4Init{{track: 0, from: 10}: {path: "init.mp4", height: 1080, reset: true, toneMapLift: true}}
	if !s.refreshToneMapHeightLocked(st, &rp, 10) || rp.decision.MaxHeight != 1080 {
		t.Fatal("seek did not retain the established 1080p init geometry")
	}
	if len(st.vaapiSpeed.runs) != 1 {
		t.Fatal("ceiling refresh started calibration")
	}
}
