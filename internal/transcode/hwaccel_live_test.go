package transcode

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
)

type recordingStartRunner struct {
	*fakeRunner
	mu         sync.Mutex
	startPaths []string
	startArgs  [][]string
}

func (r *recordingStartRunner) Start(cmd Command) (Process, error) {
	r.mu.Lock()
	r.startPaths = append(r.startPaths, cmd.Path)
	r.startArgs = append(r.startArgs, append([]string(nil), cmd.Args...))
	r.mu.Unlock()
	return r.fakeRunner.Start(cmd)
}

func (r *recordingStartRunner) startRecord(i int) (string, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.startPaths[i], r.startArgs[i]
}

func (r *recordingStartRunner) recordedStarts() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.startPaths)
}

func writeFakeToolPair(t *testing.T, dir string) (ffmpeg, ffprobe string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	ffmpeg = filepath.Join(dir, "ffmpeg")
	ffprobe = filepath.Join(dir, "ffprobe")
	for _, p := range []string{ffmpeg, ffprobe} {
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return ffmpeg, ffprobe
}

func TestQSVSessionUnsupportedReasonAndAutoVAAPIFallthrough(t *testing.T) {
	const mfxUnsupportedStderr = "[h264_qsv @ 0x55f8] Error initializing an internal MFX session: unsupported (-9)"

	t.Run("explicit qsv surfaces Gen9 VA-API suggestion and short-circuits probes", func(t *testing.T) {
		fr := newFakeRunner()
		// The encoder list includes alternate backends even on this CPU-only setup.
		fr.failEncode = map[string]bool{"h264_nvenc": true, "h264_vaapi": true}
		fr.encoders += " V..... hevc_qsv             HEVC (Intel Quick Sync Video acceleration) (codec hevc)\n"
		fr.hwaccels = "Hardware acceleration methods:\nqsv\nvaapi\n\n"

		var qsvProbes atomic.Int32
		fr.runFunc = func(_ context.Context, cmd Command) error {
			if argValue(cmd.Args, "-f") == "lavfi" && strings.HasSuffix(argValue(cmd.Args, "-c:v"), "_qsv") {
				qsvProbes.Add(1)
				if cmd.Stderr != nil {
					_, _ = io.WriteString(cmd.Stderr, mfxUnsupportedStderr+"\n")
				}
				return errors.New("exit status 1")
			}
			return errUnhandled
		}

		toolDir := filepath.Join(t.TempDir(), "tools")
		writeFakeToolPair(t, toolDir)
		var logBuf lockedBuffer
		logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

		m, err := New(
			config.Transcode{HWAccel: AccelQSV, TempDir: filepath.Join(t.TempDir(), "tmp")},
			logger,
			WithRunner(fr),
			withFinder(finder{goos: "linux", exeDir: toolDir, isExec: isExecutable}),
			withDeviceProber(
				func(dev string) bool { return dev == DefaultVAAPIDevice },
				func() []string { return []string{DefaultVAAPIDevice} },
				func(string) string { return "intel" },
			),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer m.Close()

		if got := qsvProbes.Load(); got != 1 {
			t.Fatalf("qsv probes = %d, want 1 after MFX session unsupported short-circuit", got)
		}
		if hw := m.HWAccel(); hw.Name != AccelNone {
			t.Fatalf("HWAccel = %+v, want %q", hw, AccelNone)
		}
		cap := m.Capability()
		if cap.Reason != qsvSessionUnsupportedReason {
			t.Fatalf("Capability().Reason = %q, want %q", cap.Reason, qsvSessionUnsupportedReason)
		}
		if count := strings.Count(logBuf.String(), qsvSessionUnsupportedReason); count != 1 {
			t.Fatalf("logged QSV unsupported hint %d times, want 1; logs:\n%s", count, logBuf.String())
		}
	})

	t.Run("auto mode falls through from QSV MFX unsupported to VA-API on the same GPU", func(t *testing.T) {
		fr := newFakeRunner()
		fr.hwaccels = "Hardware acceleration methods:\nqsv\nvaapi\n\n"

		const (
			otherNode = "/dev/dri/renderD128"
			intelNode = "/dev/dri/renderD129"
		)
		fr.runFunc = func(_ context.Context, cmd Command) error {
			if argValue(cmd.Args, "-f") == "lavfi" {
				enc := argValue(cmd.Args, "-c:v")
				switch {
				case enc == "h264_nvenc" || enc == "hevc_nvenc":
					if cmd.Stderr != nil {
						_, _ = io.WriteString(cmd.Stderr, "Cannot load libcuda.so.1\n")
					}
					return errors.New("exit status 1")
				case strings.HasSuffix(enc, "_qsv"):
					if cmd.Stderr != nil {
						_, _ = io.WriteString(cmd.Stderr, mfxUnsupportedStderr+"\n")
					}
					return errors.New("exit status 1")
				}
			}
			return errUnhandled
		}

		toolDir := filepath.Join(t.TempDir(), "tools")
		writeFakeToolPair(t, toolDir)
		var logBuf lockedBuffer
		logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

		m, err := New(
			config.Transcode{HWAccel: "auto", TempDir: filepath.Join(t.TempDir(), "tmp")},
			logger,
			WithRunner(fr),
			withFinder(finder{goos: "linux", exeDir: toolDir, isExec: isExecutable}),
			withDeviceProber(
				func(dev string) bool { return dev == otherNode || dev == intelNode },
				func() []string { return []string{otherNode, intelNode} },
				func(dev string) string {
					if dev == intelNode {
						return "intel"
					}
					return "amd"
				},
			),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer m.Close()

		hw := m.HWAccel()
		if hw.Name != AccelVAAPI || hw.Device != intelNode {
			t.Fatalf("HWAccel = %+v, want vaapi on %s (same GPU where QSV failed)", hw, intelNode)
		}
		if reason := m.Capability().Reason; reason != "" {
			t.Fatalf("Capability().Reason = %q, want empty when VA-API active", reason)
		}
		if count := strings.Count(logBuf.String(), qsvSessionUnsupportedReason); count != 1 {
			t.Fatalf("logged QSV unsupported hint %d times, want 1; logs:\n%s", count, logBuf.String())
		}
	})
}

func TestLiveHardwareRedetectWithoutRestart(t *testing.T) {
	base := newFakeRunner()
	base.failEncode = map[string]bool{"h264_nvenc": true}
	base.hwaccels = "Hardware acceleration methods:\nqsv\nvaapi\n\n"
	rr := &recordingStartRunner{fakeRunner: base}

	root := t.TempDir()
	ff1, fp1 := writeFakeToolPair(t, filepath.Join(root, "bin1"))
	ff2, fp2 := writeFakeToolPair(t, filepath.Join(root, "bin2"))
	tempDir := filepath.Join(root, "tmp")

	const (
		dev1 = "/dev/dri/renderD128"
		dev2 = "/dev/dri/renderD129"
	)

	var blockFF2 atomic.Bool
	probeEntered := make(chan struct{})
	var probeEnteredOnce sync.Once
	releaseProbe := make(chan struct{})

	base.runFunc = func(ctx context.Context, cmd Command) error {
		if cmd.Path == ff2 && blockFF2.Load() && hasArg(cmd.Args, "-encoders") {
			probeEnteredOnce.Do(func() { close(probeEntered) })
			select {
			case <-releaseProbe:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if cmd.Path == ff2 && hasArg(cmd.Args, "-version") {
			if cmd.Stdout != nil {
				_, _ = io.WriteString(cmd.Stdout, "ffmpeg version 7.1.2-custom Copyright (c) 2000-2025 the FFmpeg developers\n")
			}
			return nil
		}
		if cmd.Path == ff1 && argValue(cmd.Args, "-f") == "lavfi" && argValue(cmd.Args, "-c:v") == "h264_vaapi" {
			return errors.New("exit status 1")
		}
		if argValue(cmd.Args, "-f") == "lavfi" && strings.HasSuffix(argValue(cmd.Args, "-c:v"), "_qsv") {
			if cmd.Stderr != nil {
				_, _ = io.WriteString(cmd.Stderr, "[h264_qsv @ 0x1] Error initializing an internal MFX session: unsupported (-9)\n")
			}
			return errors.New("exit status 1")
		}
		return errUnhandled
	}

	changed := make(chan struct{}, 16)
	initialCfg := config.Transcode{
		HWAccel:     AccelQSV,
		VAAPIDevice: dev1,
		FFmpegPath:  ff1,
		FFprobePath: fp1,
		TempDir:     tempDir,
	}
	m, err := New(
		initialCfg,
		testLogger(t),
		WithRunner(rr),
		withFinder(finder{goos: "linux", exeDir: filepath.Dir(ff1), isExec: isExecutable}),
		withDeviceProber(
			func(dev string) bool { return dev == dev1 || dev == dev2 },
			func() []string { return []string{dev1, dev2} },
			func(string) string { return "intel" },
		),
		WithBuffering(24*time.Second, 0, 0),
		withPollInterval(5*time.Millisecond),
		WithSegmentTimeout(15*time.Second),
		WithOnChange(func() {
			select {
			case changed <- struct{}{}:
			default:
			}
		}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer m.Close()

	if hw := m.HWAccel(); hw.Name != AccelNone {
		t.Fatalf("initial HWAccel = %+v, want %q", hw, AccelNone)
	}
	if got := m.Capability().Reason; got != qsvSessionUnsupportedReason {
		t.Fatalf("initial Reason = %q, want %q", got, qsvSessionUnsupportedReason)
	}
	if m.FFmpegPath() != ff1 || m.FFprobePath() != fp1 {
		t.Fatalf("initial paths = (%q, %q), want (%q, %q)", m.FFmpegPath(), m.FFprobePath(), ff1, fp1)
	}

	// Start a live playback session while on CPU fallback (ff1 + libx264).
	s1 := startSession(t, m, transcodeRequest(t, "s1-cpu"))
	if r := get(t, s1, 0); r.Code != 200 {
		t.Fatalf("s1 segment 0: %d %s", r.Code, r.Body.String())
	}
	if rr.recordedStarts() != 1 {
		t.Fatalf("starts = %d, want 1", rr.recordedStarts())
	}
	if p0, a0 := rr.startRecord(0); p0 != ff1 || argValue(a0, "-c:v") != "libx264" {
		t.Fatalf("s1 initial run path=%q encoder=%q, want (%q, libx264)", p0, argValue(a0, "-c:v"), ff1)
	}

	// Trigger live re-detection across hwAccel, vaapiDevice, ffmpegPath, and ffprobePath.
	// Hold the background FFmpeg probe open to prove client/status paths never block on locks.
	blockFF2.Store(true)
	m.UpdateConfig(config.Transcode{
		HWAccel:     AccelVAAPI,
		VAAPIDevice: dev2,
		FFmpegPath:  ff2,
		FFprobePath: fp2,
		TempDir:     tempDir,
	})

	select {
	case <-probeEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for background hardware re-detection probe to start")
	}

	// Status & client playback calls must complete promptly while detection is mid-probe.
	nonBlockingDone := make(chan struct{})
	go func() {
		defer close(nonBlockingDone)
		cap := m.Capability()
		if !cap.Testing {
			t.Errorf("Capability().Testing = false while probe in flight")
		}
		if hw := m.HWAccel(); hw.Name != AccelNone {
			t.Errorf("HWAccel changed before probe finished: %+v", hw)
		}
		if r := get(t, s1, 50); r.Code != 200 {
			t.Errorf("s1 seek during probe failed: %d", r.Code)
		}
	}()
	select {
	case <-nonBlockingDone:
	case <-time.After(10 * time.Second):
		t.Fatal("status or active playback blocked while FFmpeg hardware probe was running")
	}
	if p1, a1 := rr.startRecord(1); p1 != ff1 || argValue(a1, "-c:v") != "libx264" {
		t.Fatalf("s1 mid-probe seek used path=%q encoder=%q, want (%q, libx264)", p1, argValue(a1, "-c:v"), ff1)
	}

	// Release the probe and verify atomic state swap + onChange notification.
	blockFF2.Store(false)
	close(releaseProbe)

	waitFor(t, "live VA-API detection completion", func() bool {
		return !m.Capability().Testing && m.HWAccel().Name == AccelVAAPI
	})
	select {
	case <-changed:
	default:
		t.Fatal("expected WithOnChange notification on hardware re-detection")
	}

	hw := m.HWAccel()
	if hw.Name != AccelVAAPI || hw.Device != dev2 {
		t.Fatalf("updated HWAccel = %+v, want vaapi on %s", hw, dev2)
	}
	if m.FFmpegPath() != ff2 || m.FFprobePath() != fp2 || m.Version() != "7.1.2-custom" {
		t.Fatalf("updated tools = (%q, %q, %q), want (%q, %q, 7.1.2-custom)", m.FFmpegPath(), m.FFprobePath(), m.Version(), ff2, fp2)
	}
	if reason := m.Capability().Reason; reason != "" {
		t.Fatalf("updated Capability().Reason = %q, want empty", reason)
	}

	// Running session s1 keeps its original encoder and FFmpeg binary on subsequent seeks.
	startsBeforeS1Seek := rr.recordedStarts()
	if r := get(t, s1, 100); r.Code != 200 {
		t.Fatalf("s1 post-swap seek: %d %s", r.Code, r.Body.String())
	}
	if pOld, aOld := rr.startRecord(startsBeforeS1Seek); pOld != ff1 || argValue(aOld, "-c:v") != "libx264" {
		t.Fatalf("s1 post-swap seek used path=%q encoder=%q, want original (%q, libx264)", pOld, argValue(aOld, "-c:v"), ff1)
	}

	// New session s2 immediately uses the newly detected VA-API encoder and ff2 binary.
	startsBeforeS2 := rr.recordedStarts()
	s2 := startSession(t, m, transcodeRequest(t, "s2-vaapi"))
	if r := get(t, s2, 0); r.Code != 200 {
		t.Fatalf("s2 segment 0: %d %s", r.Code, r.Body.String())
	}
	pNew, aNew := rr.startRecord(startsBeforeS2)
	if pNew != ff2 || argValue(aNew, "-c:v") != "h264_vaapi" || argValue(aNew, "-vaapi_device") != dev2 {
		t.Fatalf("s2 run path=%q encoder=%q device=%q, want (%q, h264_vaapi, %q); args=%v",
			pNew, argValue(aNew, "-c:v"), argValue(aNew, "-vaapi_device"), ff2, dev2, aNew)
	}
}

func TestRetestHardwareFromCPUFallbackIsNeverNoOp(t *testing.T) {
	fr := newFakeRunner()
	fr.hwaccels = "Hardware acceleration methods:\nvaapi\n\n"

	var deviceOnline atomic.Bool
	var encoderListProbes atomic.Int32
	fr.runFunc = func(_ context.Context, cmd Command) error {
		if hasArg(cmd.Args, "-encoders") {
			encoderListProbes.Add(1)
		}
		if argValue(cmd.Args, "-f") == "lavfi" {
			enc := argValue(cmd.Args, "-c:v")
			if enc == "h264_nvenc" || enc == "hevc_nvenc" || strings.HasSuffix(enc, "_qsv") {
				return errors.New("exit status 1")
			}
		}
		return errUnhandled
	}

	toolDir := filepath.Join(t.TempDir(), "tools")
	writeFakeToolPair(t, toolDir)

	done := make(chan struct{}, 16)
	m, err := New(
		config.Transcode{HWAccel: "auto", TempDir: filepath.Join(t.TempDir(), "tmp")},
		testLogger(t),
		WithRunner(fr),
		withFinder(finder{goos: "linux", exeDir: toolDir, isExec: isExecutable}),
		withDeviceProber(
			func(dev string) bool { return deviceOnline.Load() && dev == DefaultVAAPIDevice },
			func() []string {
				if deviceOnline.Load() {
					return []string{DefaultVAAPIDevice}
				}
				return nil
			},
			func(string) string { return "intel" },
		),
		WithOnChange(func() {
			select {
			case done <- struct{}{}:
			default:
			}
		}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer m.Close()

	if hw := m.HWAccel(); hw.Name != AccelNone {
		t.Fatalf("initial HWAccel = %+v, want none", hw)
	}
	initialReason := m.Capability().Reason
	if !strings.Contains(initialReason, "CPU") {
		t.Fatalf("initial CPU fallback reason = %q, expected plain-English CPU explanation", initialReason)
	}

	// Re-test while still on CPU fallback must actually re-probe and preserve a plain-English reason.
	beforeProbes := encoderListProbes.Load()
	m.RetestHardware()
	waitFor(t, "retest while still CPU", func() bool {
		return encoderListProbes.Load() > beforeProbes && !m.Capability().Testing
	})
	if hw := m.HWAccel(); hw.Name != AccelNone {
		t.Fatalf("HWAccel after offline retest = %+v, want none", hw)
	}
	if reason := m.Capability().Reason; reason == "" || !strings.Contains(reason, "CPU") {
		t.Fatalf("Reason after offline retest = %q, expected plain-English CPU explanation", reason)
	}

	// When the GPU render node comes online, pressing Re-test promotes none -> vaapi live.
	deviceOnline.Store(true)
	m.RetestHardware()
	waitFor(t, "retest promotes CPU fallback to VA-API", func() bool {
		return !m.Capability().Testing && m.HWAccel().Name == AccelVAAPI
	})
	if hw := m.HWAccel(); hw.Device != DefaultVAAPIDevice {
		t.Fatalf("promoted HWAccel = %+v, want device %s", hw, DefaultVAAPIDevice)
	}
	if reason := m.Capability().Reason; reason != "" {
		t.Fatalf("Reason after VA-API promotion = %q, want empty", reason)
	}
}
