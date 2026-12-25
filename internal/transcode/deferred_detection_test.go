package transcode

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// newDeferredManager builds a manager that defers detection on the fake
// runner, as a server does.
func newDeferredManager(t *testing.T, fr *fakeRunner) *Manager {
	t.Helper()
	return newDeferredManagerIn(t, fr, t.TempDir())
}

func newDeferredManagerIn(t *testing.T, fr *fakeRunner, dir string, opts ...Option) *Manager {
	t.Helper()
	return newDeferredManagerConfigured(t, fr, dir, config.Transcode{}, opts...)
}

func newDeferredManagerConfigured(t *testing.T, fr *fakeRunner, dir string, cfg config.Transcode, opts ...Option) *Manager {
	t.Helper()
	for _, name := range []string{"ffmpeg", "ffprobe"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfg.TempDir = filepath.Join(dir, "tmp")
	m, err := New(cfg, testLogger(t),
		append([]Option{WithRunner(fr), withFinder(finder{goos: "darwin", exeDir: dir, isExec: isExecutable}), WithDeferredDetection()}, opts...)...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m
}

func (f *fakeRunner) commands() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.runCalls) + len(f.probeCalls) + len(f.starts)
}

func TestDeferredPlaybackDoesNotStartDetection(t *testing.T) {
	fr := newFakeRunner()
	m := newDeferredManager(t, fr)
	if n := fr.commands(); n != 0 {
		t.Fatalf("New ran %d FFmpeg commands; a deferred manager runs none", n)
	}
	if m.FFmpegPath() == "" || m.FFprobePath() == "" {
		t.Fatal("the executables are known before detection")
	}
	if !m.Capability().Testing {
		t.Fatal("the capability card shows the check in progress before detection")
	}

	// Direct Play needs nothing the probe finds: it neither waits nor starts it.
	mp4 := mustParse(t, "mp4_h264_aac.json")
	if d := m.Decide(mp4, plexWeb, allow()); d.Kind != core.DecisionDirectPlay {
		t.Fatalf("decision = %s, want direct play", d.Kind)
	}
	if m.HardwareDetected() || fr.commands() != 0 {
		t.Fatalf("a Direct Play decision started detection (%d commands)", fr.commands())
	}

	hdr := mustParse(t, "mkv_hevc_hdr10.json")
	d := m.Decide(hdr, plexWeb, allow())
	if d.Kind == core.DecisionDirectPlay {
		t.Fatalf("decision = %s, want an encode", d.Kind)
	}
	if m.HardwareDetected() || fr.commands() != 0 {
		t.Fatal("an encoding decision started hardware detection")
	}
	if got := m.HWAccel().Name; got != AccelNone {
		t.Fatalf("hardware = %q before detection, want %q", got, AccelNone)
	}
	route, _ := liveDecodeAdmission(m.currentHardware(), hdr.Video())
	if route != "" || m.hwDetect.epoch != 0 || fr.commands() != 0 {
		t.Fatalf("playback selected route %q or queued detection", route)
	}
}

func awaitHardwareDetection(t *testing.T, m *Manager) {
	t.Helper()
	select {
	case <-m.hwReady:
	case <-time.After(5 * time.Second):
		t.Fatal("background detection did not finish")
	}
}

func TestDeferredDetectionStartsAtStartup(t *testing.T) {
	fr := newFakeRunner()
	m := newDeferredManager(t, fr)
	m.StartHardwareDetection()
	m.StartHardwareDetection()
	awaitHardwareDetection(t, m)
	if got := m.HWAccel().Name; got != AccelVideoToolbox {
		t.Fatalf("hardware = %q, want %q", got, AccelVideoToolbox)
	}
	if m.currentHardware().pending {
		t.Fatal("the detected state is still marked pending")
	}
}

func TestDeferredPlaybackDoesNotWaitForActiveDetection(t *testing.T) {
	fr := newFakeRunner()
	stopBeforeInput := errors.New("fake decoder refused to open input")
	fr.startError = stopBeforeInput
	entered, resume := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(resume) })
	fr.runFunc = func(ctx context.Context, cmd Command) error {
		if argValue(cmd.Args, "-hwaccel") == "" && hasArg(cmd.Args, "-version") {
			close(entered)
			select {
			case <-resume:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return errUnhandled
	}
	m := newDeferredManager(t, fr)
	info := mustParse(t, "mkv_hevc_hdr10.json")
	m.StartHardwareDetection()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("startup worker did not enter the first probe")
	}
	finished := make(chan error, 1)
	go func() {
		m.Decide(info, plexWeb, allow())
		_, err := m.StartDecoder(t.Context(), DecoderRequest{
			SessionID: "first-channel", Live: true, InputURL: "local.ts", InputVideo: info.Video(),
			Format: RawFormat{Width: 1920, Height: 1080, FPSNum: 25, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"},
		})
		finished <- err
	}()
	select {
	case err := <-finished:
		if !errors.Is(err, stopBeforeInput) {
			t.Fatalf("opening the channel returned %v, want the fake decoder error", err)
		}
		fr.mu.Lock()
		ranSoftware := len(fr.starts) == 1 && !hasHardwareDecode(fr.starts[0])
		checks := len(fr.runCalls)
		fr.mu.Unlock()
		if got := m.HWAccel().Name; got != AccelNone || checks != 1 || !ranSoftware {
			t.Fatalf("while detection was blocked, software decoder = %t, hardware = %q, probe commands = %d", ranSoftware, got, checks)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("playback waited for the startup probe")
	}
}

func TestDeferredDetectionWaitEndsWhenClosed(t *testing.T) {
	fr := newFakeRunner()
	m := newDeferredManager(t, fr)
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	// Work asked of a closed manager gets the CPU state instead of waiting
	// for a detection that can no longer run.
	if got := m.HWAccel().Name; got != AccelNone {
		t.Fatalf("hardware = %q on a closed manager, want %q", got, AccelNone)
	}
}

func TestDeferredDetectionFailureKeepsExecutables(t *testing.T) {
	fr := newFakeRunner()
	fr.encoders = "" // -encoders fails to list anything usable
	m := newDeferredManager(t, fr)
	path := m.FFmpegPath()
	m.StartHardwareDetection()
	awaitHardwareDetection(t, m)
	if m.FFmpegPath() != path {
		t.Fatalf("FFmpeg path = %q after detection, want %q", m.FFmpegPath(), path)
	}
}
