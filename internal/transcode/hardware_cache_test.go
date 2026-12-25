package transcode

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func testHardwareIdentity(driver string) Option {
	return func(o *options) {
		o.hardwareIdentity = func() ([]string, error) { return []string{driver}, nil }
	}
}

func waitForHardwareCache(t *testing.T, ready func() bool) {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for !ready() {
		select {
		case <-timer.C:
			t.Fatal("timed out waiting for the graphics cache worker")
		case <-tick.C:
		}
	}
}

func makeSavedHardware(t *testing.T, dir string) string {
	t.Helper()
	path := CapabilityCachePath(dir, "hardware.json")
	m := newDeferredManagerIn(t, newFakeRunner(), dir, WithHardwareCapabilityCache(path), testHardwareIdentity("GPU:driver1"))
	m.StartHardwareDetection()
	awaitHardwareDetection(t, m)
	waitForHardwareCache(t, func() bool { return hardwareBaselineComplete(m.currentHardware()) })
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	recordKey, snapshot, err := ReadCapabilityCache[hardwareCacheResult](path, hardwareCacheVersion)
	if err != nil || recordKey == "" || len(snapshot.Devices) == 0 || snapshot.Devices[0].Hardware.Name != AccelVideoToolbox {
		t.Fatalf("initial graphics cache did not save the detected GPU: %v", err)
	}
	return path
}

func TestHardwareCacheMatchingRestartRunsNoProbes(t *testing.T) {
	dir := t.TempDir()
	path := makeSavedHardware(t, dir)
	fr := newFakeRunner()
	m := newDeferredManagerIn(t, fr, dir, WithHardwareCapabilityCache(path), testHardwareIdentity("GPU:driver1"))
	if hw := m.HWAccel(); hw.Name != AccelVideoToolbox || len(hw.Encoders) == 0 || fr.commands() != 0 {
		t.Fatalf("restored hardware = %s with %v, commands = %d", hw.Name, hw.Encoders, fr.commands())
	}
	m.StartHardwareDetection()
	awaitHardwareDetection(t, m)
	if m.HardwareCapabilityKey() == "" || !m.hardware().feat.hasFilter("zscale") {
		t.Fatal("the matched cache did not restore the verified features")
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if n := fr.commands(); n != 0 {
		t.Fatalf("matching restart ran %d probe commands", n)
	}
}

// What one start could not find is asked again at the next one. What a card
// really cannot do is not.
func TestHardwareCacheAsksAgainAfterDoubtfulDetection(t *testing.T) {
	none := func(fr *fakeRunner) { fr.failEncode = map[string]bool{"h264_videotoolbox": true} }
	noHEVC := func(fr *fakeRunner) { fr.failEncode = map[string]bool{"hevc_videotoolbox": true} }
	for name, tc := range map[string]struct {
		first, second func(*fakeRunner)
		cfg           config.Transcode
		again         bool
		want          string
		encoders      int
	}{
		"no card, then found": {first: none, again: true, want: AccelVideoToolbox, encoders: 2},
		"no card, still none": {first: none, second: none, again: true, want: AccelNone, encoders: 2},
		"graphics turned off": {cfg: config.Transcode{HWAccel: AccelNone}, want: AccelNone, encoders: 2},
		"card without HEVC":   {first: noHEVC, want: AccelVideoToolbox, encoders: 1},
		"chosen card not here": {cfg: config.Transcode{HWAccel: AccelNVENC}, again: true, want: AccelNVENC, encoders: 2,
			first: func(fr *fakeRunner) { fr.failEncode = map[string]bool{"h264_nvenc": true} }},
		"test could not start": {first: func(fr *fakeRunner) {
			fr.runFunc = func(_ context.Context, cmd Command) error {
				if argValue(cmd.Args, "-c:v") == "hevc_videotoolbox" {
					return &os.PathError{Op: "fork/exec", Path: cmd.Path, Err: syscall.EAGAIN}
				}
				return errUnhandled
			}
		}, again: true, want: AccelVideoToolbox, encoders: 2},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := CapabilityCachePath(dir, "hardware.json")
			start := func(prepare func(*fakeRunner)) (*Manager, *fakeRunner) {
				fr := newFakeRunner()
				if prepare != nil {
					prepare(fr)
				}
				m := newDeferredManagerConfigured(t, fr, dir, tc.cfg, WithHardwareCapabilityCache(path), testHardwareIdentity("GPU:driver1"))
				if n := fr.commands(); n != 0 {
					t.Fatalf("the start waited for %d commands", n)
				}
				m.StartHardwareDetection()
				awaitHardwareDetection(t, m)
				waitForHardwareCache(t, func() bool { return hardwareBaselineComplete(m.currentHardware()) })
				return m, fr
			}
			m, _ := start(tc.first)
			before := m.channelIdentity()
			hw := m.HWAccel().Name
			if err := m.Close(); err != nil {
				t.Fatal(err)
			}
			m, fr := start(tc.second)
			if got := m.HWAccel(); got.Name != tc.want || len(got.Encoders) != tc.encoders || (fr.commands() != 0) != tc.again {
				t.Fatalf("second start: %s with %v after %d commands", got.Name, got.Encoders, fr.commands())
			}
			// The channel check measured the card in use, so it follows that card.
			after := m.channelIdentity()
			if after.check == "" || after.hardware != before.hardware || (after.check == before.check) != (hw == tc.want) {
				t.Fatalf("channel check identity went from %+v to %+v", before, after)
			}
		})
	}
}

// A film started while the graphics are asked again plays at once on what the
// last start knew.
func TestHardwareCachePlayDoesNotWaitForSecondDetection(t *testing.T) {
	dir := t.TempDir()
	path := CapabilityCachePath(dir, "hardware.json")
	fr := newFakeRunner()
	fr.failEncode = map[string]bool{"h264_videotoolbox": true}
	m := newDeferredManagerIn(t, fr, dir, WithHardwareCapabilityCache(path), testHardwareIdentity("GPU:driver1"))
	m.StartHardwareDetection()
	awaitHardwareDetection(t, m)
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}

	asked, answer := make(chan struct{}), make(chan struct{})
	ask := sync.OnceFunc(func() { close(asked) }) // the film makes the detection start over
	fr = newFakeRunner()
	fr.runFunc = func(ctx context.Context, cmd Command) error {
		if hasArg(cmd.Args, "-version") {
			ask()
			select {
			case <-answer:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return errUnhandled
	}
	m = newDeferredManagerIn(t, fr, dir, WithHardwareCapabilityCache(path), testHardwareIdentity("GPU:driver1"))
	m.StartHardwareDetection()
	select {
	case <-asked:
	case <-m.hwReady:
		t.Fatal("the stored result was taken over without asking again")
	}
	if id := m.channelIdentity(); id.hardware == "" || id.check != "" {
		t.Fatalf("a channel check could measure before the answer: %+v", id)
	}
	session := startSession(t, m, transcodeRequest(t, "during-detection"))
	if res := get(t, session, 0); res.Code != 200 {
		t.Fatalf("first segment = %d: %s", res.Code, res.Body.String())
	}
	if encoder := argValue(fr.lastStart(), "-c:v"); encoder != "libx264" || m.HardwareDetected() {
		t.Fatalf("the film used %s, detection over: %v", encoder, m.HardwareDetected())
	}
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
	close(answer)
	awaitHardwareDetection(t, m)
	if hw := m.HWAccel().Name; hw != AccelVideoToolbox {
		t.Fatalf("after the answer hardware = %s", hw)
	}
}

// Someone is always watching. The detection waits a minute from the start, then
// runs beside the viewers to its end, however many films start meanwhile.
func TestHardwareDetectionEndsBesideViewers(t *testing.T) {
	for name, tc := range map[string]struct {
		during func(testing.TB, Command) error // a test beside the viewers
		want   []string
	}{
		"films keep starting": {during: func(testing.TB, Command) error {
			vaapiCalibration.beginEncode()()
			return errUnhandled
		}, want: []string{"h264_videotoolbox", "hevc_videotoolbox"}},
		"busy processor": {during: func(_ testing.TB, cmd Command) error {
			time.Sleep(35 * time.Second) // longer than a test may take on a quiet server
			return errUnhandled
		}, want: []string{"h264_videotoolbox", "hevc_videotoolbox"}},
		"card full of films": {during: func(_ testing.TB, cmd Command) error {
			if argValue(cmd.Args, "-c:v") == "hevc_videotoolbox" {
				return errors.New("exit status 1")
			}
			return errUnhandled
		}, want: []string{"h264_videotoolbox"}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := CapabilityCachePath(dir, "hardware.json")
			synctest.Test(t, func(t *testing.T) {
				var quiet atomic.Bool
				var versions atomic.Int64
				fr := newFakeRunner()
				begin := time.Now()
				fr.runFunc = func(ctx context.Context, cmd Command) error {
					if hasArg(cmd.Args, "-version") {
						versions.Add(1)
					}
					if len(cmd.Args) == 2 && slices.Contains([]string{"-muxers", "-demuxers", "-decoders", "-bsfs", "-protocols"}, cmd.Args[1]) || argValue(cmd.Args, "-h") == "encoder=libx265" {
						return nil // lists the fake does not know
					}
					if quiet.Load() || !strings.HasSuffix(argValue(cmd.Args, "-c:v"), "_videotoolbox") {
						return errUnhandled
					}
					if !cmd.Background || !besideViewers(ctx) || time.Since(begin) < quietPatience {
						t.Errorf("a test ran beside viewers at %v without care", time.Since(begin))
					}
					err := tc.during(t, cmd)
					if ctx.Err() != nil {
						return ctx.Err()
					}
					return err
				}
				filmEnds := sync.OnceFunc(vaapiCalibration.beginEncode()) // one film goes on all the time
				defer filmEnds()
				m := newDeferredManagerIn(t, fr, dir, WithHardwareCapabilityCache(path), testHardwareIdentity("GPU:driver1"),
					WithHardwareProbeIdle(func() bool { return quiet.Load() }))
				m.StartHardwareDetection()
				for step := 10 * time.Second; time.Since(begin) < 50*time.Second; {
					time.Sleep(step)
					vaapiCalibration.beginEncode()() // another film does not start the minute over
				}
				time.Sleep(4 * time.Minute)
				if hw := m.HWAccel(); hw.Name != AccelVideoToolbox || !slices.Equal(hw.Encoders, tc.want) || versions.Load() != 1 {
					t.Fatalf("after the minute: %s with %v, %d runs", hw.Name, hw.Encoders, versions.Load())
				}
				time.Sleep(20 * time.Minute) // the common picture formats, too
				_, record, err := ReadCapabilityCache[hardwareCacheResult](path, hardwareCacheVersion)
				if err != nil || len(record.Devices[0].Decode) == 0 {
					t.Fatalf("the result was not stored: %v", err)
				}
				if refused := len(tc.want) == 1; refused != record.Unsettled {
					t.Fatalf("a test refused beside films: %v, stored as doubtful: %v", refused, record.Unsettled)
				}
				filmEnds()
				quiet.Store(true)
				time.Sleep(5 * time.Minute)
				if hw := m.HWAccel(); len(hw.Encoders) != 2 {
					t.Fatalf("a quiet server still has only %v", hw.Encoders)
				}
			})
		})
	}
}

// Turning graphics on is a first detection too: "off" was no answer about the
// card.
func TestGraphicsTurnedOnWhileSomeoneAlwaysWatches(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		var watched atomic.Bool
		m := newDeferredManagerConfigured(t, newFakeRunner(), dir, config.Transcode{HWAccel: AccelNone},
			WithHardwareCapabilityCache(CapabilityCachePath(dir, "hardware.json")), testHardwareIdentity("GPU:driver1"),
			WithHardwareProbeIdle(func() bool { return !watched.Load() }))
		m.StartHardwareDetection()
		awaitHardwareDetection(t, m)
		watched.Store(true)
		cfg := m.cfg
		cfg.HWAccel = "auto"
		m.UpdateConfig(cfg)
		time.Sleep(quietPatience + 30*time.Second)
		if hw := m.HWAccel().Name; hw != AccelVideoToolbox {
			t.Fatalf("half a minute after the wait: %s", hw)
		}
	})
}

// The second run after using a card changed it follows the first at once.
func TestHardwareDetectionRepeatsBesideViewersWithoutAnotherWait(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		fr := newFakeRunner()
		m := newDeferredManagerIn(t, fr, dir, WithHardwareCapabilityCache(CapabilityCachePath(dir, "hardware.json")),
			WithHardwareProbeIdle(func() bool { return false }), func(o *options) {
				o.hardwareIdentity = func() ([]string, error) { return []string{fmt.Sprint("in use: ", fr.commands() > 0)}, nil }
			})
		m.StartHardwareDetection()
		time.Sleep(quietPatience + 30*time.Second)
		if hw := m.HWAccel().Name; hw != AccelVideoToolbox || m.HardwareCapabilityKey() == "" {
			t.Fatalf("half a minute after the wait: %s", hw)
		}
	})
}

// A card that failed during a film comes back after five minutes although
// someone is always watching. One that keeps failing waits longer each time.
func TestFailedCardIsAskedAgainBesideViewers(t *testing.T) {
	for name, fails := range map[string]func(*Manager, *fakeRunner){
		"in films": func(m *Manager, _ *fakeRunner) { m.RecordHardwareFailure(m.HWAccel()) },
		"in the detection too": func(m *Manager, fr *fakeRunner) {
			fr.mu.Lock()
			fr.failEncode = map[string]bool{"h264_videotoolbox": true, "hevc_videotoolbox": true}
			fr.mu.Unlock()
			m.RecordHardwareFailure(m.HWAccel())
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				var watched atomic.Bool
				fr := newFakeRunner()
				m := newDeferredManagerIn(t, fr, dir, WithHardwareCapabilityCache(CapabilityCachePath(dir, "hardware.json")),
					testHardwareIdentity("GPU:driver1"), WithHardwareProbeIdle(func() bool { return !watched.Load() }))
				m.StartHardwareDetection()
				time.Sleep(time.Minute)
				watched.Store(true)
				defer vaapiCalibration.beginEncode()()
				for _, wait := range []time.Duration{5 * time.Minute, 10 * time.Minute, 20 * time.Minute} {
					if hw := m.HWAccel().Name; hw != AccelVideoToolbox && fr.failEncode == nil {
						t.Fatalf("the card is not back: %s", hw)
					}
					if hw := m.HWAccel(); hw.Name != AccelNone {
						fails(m, fr)
					}
					time.Sleep(wait - 30*time.Second)
					before := fr.commands()
					if hw := m.HWAccel().Name; hw != AccelNone {
						t.Fatalf("the failed card was back before %v: %s", wait, hw)
					}
					time.Sleep(40 * time.Second) // the tests end within it
					if fr.commands() == before {
						t.Fatalf("the failed card was not asked after %v", wait)
					}
				}
				fr.mu.Lock()
				fr.failEncode = nil
				fr.mu.Unlock()
				time.Sleep(41 * time.Minute)
				if hw := m.HWAccel().Name; hw != AccelVideoToolbox {
					t.Fatalf("a working card stayed away: %s", hw)
				}
			})
		})
	}
}

// A clean result after an update, or a card that is in use, loses nothing
// while someone is always watching.
func TestHardwareInUseIsKeptBesideViewers(t *testing.T) {
	for name, tc := range map[string]struct {
		first     string // what the start before could not test
		encoders  int
		asksAgain bool
	}{
		"clean result, new version":         {encoders: 2},
		"doubtful result, card refuses all": {first: "hevc_videotoolbox", encoders: 1, asksAgain: true},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := CapabilityCachePath(dir, "hardware.json")
			fr := newFakeRunner()
			fr.runFunc = func(_ context.Context, cmd Command) error {
				if tc.first != "" && argValue(cmd.Args, "-c:v") == tc.first {
					return syscall.EAGAIN
				}
				return errUnhandled
			}
			m := newDeferredManagerIn(t, fr, dir, WithHardwareCapabilityCache(path), testHardwareIdentity("GPU:driver1"))
			m.StartHardwareDetection()
			awaitHardwareDetection(t, m)
			waitForHardwareCache(t, func() bool { return hardwareBaselineComplete(m.currentHardware()) })
			if err := m.Close(); err != nil {
				t.Fatal(err)
			}
			synctest.Test(t, func(t *testing.T) {
				fr := newFakeRunner()
				fr.failEncode = map[string]bool{"h264_videotoolbox": true, "hevc_videotoolbox": true}
				m := newDeferredManagerIn(t, fr, dir, WithHardwareCapabilityCache(path), testHardwareIdentity("GPU:driver1"),
					WithCapabilityIdentity("", "updated-release"), WithHardwareProbeIdle(func() bool { return false }))
				m.StartHardwareDetection()
				time.Sleep(time.Hour)
				if hw := m.HWAccel(); hw.Name != AccelVideoToolbox || len(hw.Encoders) != tc.encoders || (fr.commands() != 0) != tc.asksAgain {
					t.Fatalf("after an hour: %s with %v, %d commands", hw.Name, hw.Encoders, fr.commands())
				}
			})
		})
	}
}

func TestEndedWithoutAnswer(t *testing.T) {
	expired, cancel := context.WithDeadline(t.Context(), time.Unix(0, 0))
	defer cancel()
	abandoned, abandon := context.WithCancel(t.Context())
	abandon()
	reported := errors.New("exit status 1")
	for name, tc := range map[string]struct {
		ctx  context.Context
		err  error
		want bool
	}{
		"passed":          {t.Context(), nil, false},
		"passed in time":  {expired, nil, false},
		"FFmpeg said no":  {t.Context(), reported, false},
		"time limit":      {expired, reported, true},
		"detection ended": {abandoned, abandoned.Err(), false},
		"could not start": {t.Context(), fmt.Errorf("start: %w", syscall.ENOMEM), true},
	} {
		if got := endedWithoutAnswer(tc.ctx, tc.err); got != tc.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestHardwareCacheDriverChangeWaitsUntilQuiet(t *testing.T) {
	dir := t.TempDir()
	path := makeSavedHardware(t, dir)
	var idle atomic.Bool
	fr := newFakeRunner()
	m := newDeferredManagerIn(t, fr, dir, WithHardwareCapabilityCache(path),
		testHardwareIdentity("GPU:driver2"), WithHardwareProbeIdle(idle.Load))
	m.StartHardwareDetection()
	info := mustParse(t, "mkv_hevc_hdr10.json")
	m.Decide(info, plexWeb, allow())
	if hw := m.HWAccel(); hw.Name != AccelNone || fr.commands() != 0 || m.HardwareCompatibilityKey() != "" || m.HardwareCapabilityKey() != "" {
		t.Fatalf("busy restart used the incompatible GPU: %s, %d commands", hw.Name, fr.commands())
	}
	idle.Store(true)
	awaitHardwareDetection(t, m)
	if fr.commands() == 0 || m.HardwareCapabilityKey() == "" {
		t.Fatal("driver change did not trigger a background refresh")
	}
}

func TestHardwareCacheUpgradeKeepsVerifiedGraphicsUntilQuiet(t *testing.T) {
	dir := t.TempDir()
	path := makeSavedHardware(t, dir)
	old, saved, err := ReadCapabilityCache[hardwareCacheResult](path, hardwareCacheVersion)
	if err != nil || old == "" || saved.Compatibility == "" {
		t.Fatalf("saved identity is incomplete: %v", err)
	}
	var idle atomic.Bool
	fr := newFakeRunner()
	m := newDeferredManagerIn(t, fr, dir, WithHardwareCapabilityCache(path),
		WithCapabilityIdentity("", "updated-release"), testHardwareIdentity("GPU:driver1"), WithHardwareProbeIdle(idle.Load))
	m.StartHardwareDetection()
	if hw := m.HWAccel().Name; hw != AccelVideoToolbox || m.HardwareCompatibilityKey() != saved.Compatibility ||
		m.HardwareCapabilityKey() != "" || fr.commands() != 0 {
		t.Fatalf("busy upgrade did not retain the verified graphics: %s, %d commands", hw, fr.commands())
	}
	idle.Store(true)
	awaitHardwareDetection(t, m)
	if got := m.HardwareCapabilityKey(); got == "" || got == old || m.HardwareCompatibilityKey() != saved.Compatibility || fr.commands() == 0 {
		t.Fatal("idle update did not replace only the versioned identity")
	}
}

func TestHardwareCacheOffDiscardsSavedGPU(t *testing.T) {
	dir := t.TempDir()
	path := makeSavedHardware(t, dir)
	fr := newFakeRunner()
	m := newDeferredManagerConfigured(t, fr, dir, config.Transcode{HWAccel: AccelNone},
		WithHardwareCapabilityCache(path), testHardwareIdentity("GPU:driver1"))
	if hw := m.HWAccel().Name; hw != AccelNone || m.HardwareCompatibilityKey() != "" || fr.commands() != 0 {
		t.Fatalf("switching graphics off reused hardware %s or started a probe", hw)
	}
	m.StartHardwareDetection()
	awaitHardwareDetection(t, m)
	if hw := m.HWAccel().Name; hw != AccelNone {
		t.Fatalf("hardware detection with graphics switched off selected %s", hw)
	}
	dir = t.TempDir()
	busy := newDeferredManagerIn(t, newFakeRunner(), dir, WithHardwareCapabilityCache(makeSavedHardware(t, dir)),
		testHardwareIdentity("GPU:driver1"), WithHardwareProbeIdle(func() bool { return false }))
	busy.UpdateConfig(config.Transcode{HWAccel: AccelNone, TempDir: filepath.Join(dir, "tmp")})
	if hw := busy.HWAccel().Name; hw != AccelNone || busy.HardwareCompatibilityKey() != "" {
		t.Fatalf("switching off the current device still selects %s", hw)
	}
}

func TestHardwareCacheOffFreshAndRestoredExcludeOpenCL(t *testing.T) {
	dir := t.TempDir()
	path := CapabilityCachePath(dir, "hardware.json")
	newOff := func(fr *fakeRunner) *Manager {
		return newDeferredManagerConfigured(t, fr, dir, config.Transcode{HWAccel: AccelNone}, WithHardwareCapabilityCache(path),
			func(o *options) {
				o.hardwareIdentity = func() ([]string, error) {
					t.Error("graphics Off queried the device identity")
					return nil, nil
				}
			})
	}
	fr := newFakeRunner()
	fr.hwaccels = "Hardware acceleration methods:\nopencl\n"
	fr.filters = "Filters:\n .. tonemap_opencl VV->V     GPU tone mapping\n"
	m := newOff(fr)
	m.StartHardwareDetection()
	awaitHardwareDetection(t, m)
	if _, enabled := cpuToneMap(m.hardware().feat); enabled {
		t.Fatal("graphics Off selected the OpenCL mapper")
	}
	for _, args := range fr.runCalls {
		if hasArg(args, "-hwaccels") || hasArg(args, "-init_hw_device") {
			t.Fatalf("graphics Off ran a hardware command: %v", args)
		}
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	key, saved, err := ReadCapabilityCache[hardwareCacheResult](path, hardwareCacheVersion)
	if err != nil || len(saved.Devices) != 1 {
		t.Fatalf("cannot reopen CPU snapshot: %v", err)
	}
	saved.Devices[0].Features.HWAccels = map[string]bool{"opencl": true}
	yes := true
	saved.Devices[0].Features.OpenCL = &yes
	if err := WriteCapabilityCache(path, hardwareCacheVersion, key, saved); err != nil {
		t.Fatal(err)
	}
	fr = newFakeRunner()
	reopened := newOff(fr)
	reopened.StartHardwareDetection()
	awaitHardwareDetection(t, reopened)
	if _, enabled := cpuToneMap(reopened.hardware().feat); enabled || fr.commands() != 0 {
		t.Fatal("graphics Off reused an older OpenCL verdict or started a probe")
	}
}

func TestHardwareCacheOwnerRetestWaitsUntilQuiet(t *testing.T) {
	dir := t.TempDir()
	path := makeSavedHardware(t, dir)
	var idle atomic.Bool
	fr := newFakeRunner()
	m := newDeferredManagerIn(t, fr, dir, WithHardwareCapabilityCache(path),
		testHardwareIdentity("GPU:driver1"), WithHardwareProbeIdle(idle.Load))
	m.StartHardwareDetection()
	awaitHardwareDetection(t, m)
	old := m.HardwareCapabilityKey()
	m.RetestHardware()
	waitForHardwareCache(t, func() bool {
		_, record, err := ReadCapabilityCache[hardwareCacheResult](path, hardwareCacheVersion)
		return err == nil && record.Invalidated
	})
	if old == "" || m.HardwareRetestEpoch() != 1 || m.HardwareCapabilityKey() != "" || fr.commands() != 0 {
		t.Fatal("Re-test did not invalidate the cache while keeping the current GPU available")
	}
	idle.Store(true)
	waitForHardwareCache(t, func() bool { return m.HardwareCapabilityKey() == old })
	if fr.commands() == 0 {
		t.Fatal("Re-test reused the invalidated result")
	}
}

func TestHardwareCacheRuntimeDeviceFailureFallsBackDuringSamePlay(t *testing.T) {
	dir := t.TempDir()
	path := makeSavedHardware(t, dir)
	var idle atomic.Bool
	var fingerprints atomic.Int64
	fr := newFakeRunner()
	fr.failEncode = map[string]bool{"h264_videotoolbox": true, "hevc_videotoolbox": true}
	fr.hwaccels = ""
	fr.failStart = func(args []string) (string, bool) {
		if argValue(args, "-c:v") == "h264_videotoolbox" {
			return "Device creation failed: no graphics device", true
		}
		return "", false
	}
	identity := func(o *options) {
		o.hardwareIdentity = func() ([]string, error) {
			fingerprints.Add(1)
			return []string{"GPU:driver1"}, nil
		}
	}
	m := newDeferredManagerIn(t, fr, dir, WithHardwareCapabilityCache(path), identity, WithHardwareProbeIdle(idle.Load))
	m.StartHardwareDetection()
	awaitHardwareDetection(t, m)
	savedKey := m.HardwareCapabilityKey()
	if savedKey == "" {
		t.Fatal("the verified GPU result was not restored")
	}
	m.mu.Lock()
	startupEpoch := m.hwDetect.epoch
	m.mu.Unlock()
	req := transcodeRequest(t, "stale-gpu")
	session := startSession(t, m, req)
	if res := get(t, session, 0); res.Code != 200 {
		t.Fatalf("first segment after GPU removal = %d: %s", res.Code, res.Body.String())
	}
	fr.mu.Lock()
	sawGPU, sawCPU := false, false
	for _, args := range fr.starts {
		sawGPU = sawGPU || argValue(args, "-c:v") == "h264_videotoolbox"
		sawCPU = sawCPU || argValue(args, "-c:v") == "libx264"
	}
	probesDuringPlay := 0
	for _, args := range fr.runCalls {
		if hasArg(args, "-version") || hasArg(args, "-filters") || hasArg(args, "-encoders") {
			probesDuringPlay++
		}
	}
	fr.mu.Unlock()
	if !sawGPU || !sawCPU || probesDuringPlay != 0 {
		t.Fatalf("same play: GPU tried = %t, CPU tried = %t, probe commands = %d", sawGPU, sawCPU, probesDuringPlay)
	}
	waitForHardwareCache(t, func() bool {
		_, record, err := ReadCapabilityCache[hardwareCacheResult](path, hardwareCacheVersion)
		return err == nil && record.Invalidated
	})
	m.mu.Lock()
	epoch := m.hwDetect.epoch
	m.mu.Unlock()
	if m.HardwareCapabilityKey() != "" || m.HardwareCompatibilityKey() != "" || m.HWAccel().Name != AccelNone ||
		epoch != startupEpoch || fingerprints.Load() != 1 {
		t.Fatal("playback queued detection or kept using disproven graphics facts")
	}
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}

	// A real device fault starts a cooldown longer than this test's deadline.
	// Let the quiet worker reach the capacity wait, then expire the cooldown
	// on this manager's private fake-runner gate and wake the waiting probe.
	gate := m.hwGate
	device, _, _ := hardwareCommand(Command{Args: []string{"-c:v", "h264_videotoolbox"}})
	gate.mu.Lock()
	state := gate.devices[device]
	cooling := state != nil && time.Now().Before(state.until)
	gate.mu.Unlock()
	if !cooling {
		t.Fatal("the failed GPU did not enter cooldown")
	}
	idle.Store(true)
	waitForHardwareCache(t, func() bool {
		gate.mu.Lock()
		defer gate.mu.Unlock()
		return gate.changed != nil
	})
	if m.HardwareCapabilityKey() != "" {
		t.Fatal("the worker published a result before probing the cooling device")
	}
	gate.mu.Lock()
	state.until = time.Time{}
	close(gate.changed)
	gate.changed = nil
	gate.mu.Unlock()

	waitForHardwareCache(t, func() bool { return m.HardwareCapabilityKey() == savedKey })
	if hw := m.HWAccel(); hw.Name != AccelNone {
		t.Fatalf("after refresh hardware = %s, want CPU", hw.Name)
	}
	waitForHardwareCache(t, func() bool {
		key, record, err := ReadCapabilityCache[hardwareCacheResult](path, hardwareCacheVersion)
		return err == nil && key == savedKey && !record.Invalidated &&
			len(record.Devices) == 1 && record.Devices[0].Hardware.Name == AccelNone
	})
}

func TestHardwareCacheCorruptOrOldFileStartsOnCPU(t *testing.T) {
	for label, contents := range map[string]string{
		"truncated": `{"version":1,"key":"test"`,
		"old":       `{"version":0,"key":"test","result":{}}`,
	} {
		t.Run(label, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "hardware.json")
			if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
				t.Fatal(err)
			}
			fr := newFakeRunner()
			m := newDeferredManagerIn(t, fr, dir, WithHardwareCapabilityCache(path), testHardwareIdentity("GPU:driver1"))
			if got := m.HWAccel().Name; got != AccelNone || fr.commands() != 0 {
				t.Fatalf("startup with invalid cache selected %s, ran %d commands", got, fr.commands())
			}
			m.StartHardwareDetection()
			awaitHardwareDetection(t, m)
			if got := m.HWAccel().Name; got != AccelVideoToolbox {
				t.Fatalf("background refresh selected %s", got)
			}
		})
	}
}

func TestHardwareCacheCodecObservationDoesNotQueuePlaybackProbes(t *testing.T) {
	fr := newFakeRunner()
	fr.probeJSON = []string{`{"streams":[{"codec_name":"av1","profile":"Main","pix_fmt":"yuv420p10le","width":3840,"height":2160}]}`}
	fr.runFunc = func(ctx context.Context, cmd Command) error {
		if argValue(cmd.Args, "-hwaccel") == "qsv" {
			return nil
		}
		return errUnhandled
	}
	c := newDecodeProbeCache(fr, "ffmpeg", "ffprobe", t.TempDir(), map[string]bool{"libaom-av1": true})
	t.Cleanup(c.close)
	c.nonblocking = true
	hw := core.HWAccel{Name: AccelQSV}
	st := &hardwareState{hw: hw, feat: features{decode: c}}
	v := &core.StreamInfo{Codec: "av1", Profile: "main", PixelFormat: "yuv420p10le", BitDepth: 10, Width: 3840, Height: 2160}
	key := c.key(hw, v)
	if ok := st.feat.decodeAllowed(hw, v, time.Second, false); ok {
		t.Fatal("an unmeasured format was admitted to hardware for VOD")
	}
	if route, software := liveDecodeAdmission(st, v); route != "" || !software {
		t.Fatalf("unmeasured live format selected %q, software = %t", route, software)
	}
	if len(c.observed) != 1 || c.pending[key] != nil || c.running || fr.commands() != 0 {
		t.Fatal("playback started or queued a graphics check")
	}
	c.checkObserved()
	waitForHardwareCache(t, func() bool { return hardwareBaselineComplete(st) })
	count := fr.commands()
	if route, software := liveDecodeAdmission(st, v); route != "qsv" || software || count == 0 || fr.commands() != count {
		t.Fatalf("after the idle check the route is %q, software = %t, commands = %d", route, software, count)
	}
}

// Ether's own ffmpeg writes the AV1 sample with libsvtav1, as it has no libaom-av1.
func TestAV1DecodeCheckWithEthersFFmpeg(t *testing.T) {
	for _, accel := range []string{AccelVAAPI, AccelQSV, AccelNVENC, AccelVideoToolbox} {
		fr := newFakeRunner()
		c := newDecodeProbeCache(fr, "ffmpeg", "ffprobe", t.TempDir(), map[string]bool{"libsvtav1": true})
		t.Cleanup(c.close)
		k := c.key(core.HWAccel{Name: accel}, &core.StreamInfo{Codec: "av1", Profile: "main", PixelFormat: "yuv420p", BitDepth: 8})
		_, reason := c.probe(t.Context(), k)
		if len(fr.runCalls) == 0 || argValue(fr.runCalls[0], "-c:v") != "libsvtav1" {
			t.Errorf("%s: no sample was made: %s", accel, reason)
		}
		// An answer from before, when there was no sample, counts no more.
		if without := capabilityStoreKey(c.node, c.deviceIdentity, k); c.storeKey(k) == without {
			t.Errorf("%s: the stored answer has the old name", accel)
		}
	}
}

func TestHardwareCacheDolbyVisionUsesDistinctVerifiedSamples(t *testing.T) {
	c := &decodeProbeCache{nonblocking: true}
	hw := core.HWAccel{Name: AccelVAAPI}
	v := core.StreamInfo{Codec: "hevc", Profile: "main 10", PixelFormat: "yuv420p10le", BitDepth: 10, Width: 3840, Height: 2160, ColorTransfer: "smpte2084"}
	hdr := c.key(hw, &v)
	v.DolbyVision = true
	v.DolbyVisionProfile, v.DolbyVisionCompatibilityID = 8, 1
	dv := c.key(hw, &v)
	if hdr == dv || dolbyDecodeSampleProfile(dv.variant) != "8.1" {
		t.Fatalf("HDR10 and Dolby Vision shared a probe: HDR=%+v Dolby=%+v", hdr, dv)
	}
	if decodeSampleMatchesSizeAndTransfer("3840x2160", 1920, 1080, "smpte2084", dv.variant) ||
		decodeSampleMatchesSizeAndTransfer("3840x2160", 3840, 2160, "arib-std-b67", dv.variant) {
		t.Fatal("a Dolby Vision 8.1 sample accepted unexpected geometry or transfer")
	}
}

func TestHardwareCacheKeepsExistingDecodeVerdictsDuringUpgrade(t *testing.T) {
	c := newDecodeProbeCache(newFakeRunner(), "ffmpeg", "ffprobe", t.TempDir(), nil)
	t.Cleanup(c.close)
	c.nonblocking = true
	hw := core.HWAccel{Name: AccelAMF}
	v := &core.StreamInfo{Codec: "hevc", Profile: "main 10", PixelFormat: "yuv420p10le", BitDepth: 10, Width: 3840, Height: 2160}
	key := sourceDecodeKey(hw, v)
	c.results[key] = true
	c.reasons[key] = "stored: hardware decode/download probe passed: dxva2"
	if !c.supports(hw, v) || c.route(hw, v) != "dxva2" {
		t.Fatal("existing codec verdict and decode route were lost during upgrade")
	}
	sized := c.key(hw, v)
	c.results[sized] = false
	c.reasons[sized] = "sample encoding failed"
	if !c.supports(hw, v) || c.route(hw, v) != "dxva2" {
		t.Fatal("an inconclusive new probe displaced an existing decoder verdict")
	}
	c.reasons[sized] = decodeFailurePrefix + "device rejected the size"
	if c.supports(hw, v) || c.route(hw, v) != "" {
		t.Fatal("an actual failed size-specific device probe was masked")
	}
}

func TestHardwareCacheRestoresVAAPIDeviceFactsForPlayback(t *testing.T) {
	restored := saveHardwareFeatures(features{drm: &drmGraphicsFacts{Vendor: "amd", VCNMajor: 3}}).restore()
	hw := core.HWAccel{Name: AccelVAAPI, Device: "/nonexistent-test-device"}
	v := &core.StreamInfo{Codec: "hevc", BitDepth: 10, Width: 3840, Height: 2160}
	if !restored.amdVAAPIUHDHEVC(hw, v) || !restored.drmGraphics(hw).main10Unsafe() {
		t.Fatal("playback ignored the saved decoder guard for this device")
	}
}

func TestHardwareCachePlaybackDoesNotWaitForProbeDrain(t *testing.T) {
	var gate calibrationGate
	ctx, finish := gate.waitIdleFor(t.Context(), false)
	if finish == nil {
		t.Fatal("background probe failed to acquire the idle host")
	}
	defer func() {
		if finish != nil {
			finish()
		}
	}()
	viewer := make(chan struct{})
	go func() {
		release := gate.beginEncode()
		release()
		close(viewer)
	}()
	select {
	case <-viewer:
	case <-time.After(10 * time.Second):
		t.Fatal("playback waited for a canceled probe process")
	}
	if ctx.Err() != context.Canceled {
		t.Fatal("playback did not preempt the background probe")
	}
	completed := finish()
	finish = nil
	if completed {
		t.Fatal("a preempted probe could publish its measurement")
	}
}

func TestHardwareCachePreemptedToneProbeRetriesWithoutFailure(t *testing.T) {
	var gate calibrationGate
	c := newDecodeProbeCache(nil, "", "", t.TempDir(), nil)
	defer c.close()
	c.nonblocking = true
	c.analysis = func(ctx context.Context) (context.Context, func() bool) { return gate.waitIdleFor(ctx, false) }
	key := decodeKey{operation: "hdr-to-sdr", accel: AccelQSV}
	started, preempted := make(chan struct{}), make(chan struct{})
	attempts := 0
	c.mu.Lock()
	c.observeLocked(key, func(ctx context.Context) (bool, string) {
		attempts++
		if attempts == 1 {
			close(started)
			<-ctx.Done()
			close(preempted)
			return false, "canceled"
		}
		return true, "vpp: sample passed"
	}, false)
	c.mu.Unlock()
	c.checkObserved()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("tone check did not start")
	}
	resume := sync.OnceFunc(gate.beginEncode())
	defer resume()
	select {
	case <-preempted:
	case <-time.After(5 * time.Second):
		t.Fatal("playback failed to cancel the sample")
	}
	c.mu.Lock()
	_, published := c.results[key]
	c.mu.Unlock()
	if published {
		t.Fatal("an interrupted sample changed the device verdict")
	}
	resume()
	waitForHardwareCache(t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.results[key] && c.pending[key] == nil
	})
}

func TestHardwareCacheSharedWorkerRelaysMeasurements(t *testing.T) {
	parent := &Manager{}
	parent.opts.hardwareCachePath = "managed"
	private := &Manager{}
	private.opts.hardwareSource = parent
	hw := core.HWAccel{Name: AccelVAAPI, Device: "same-device"}
	makeState := func(m *Manager) *hardwareState {
		st := &hardwareState{hw: hw}
		st.vaapiSpeed = newVAAPISpeedCacheFor(m, st)
		t.Cleanup(st.vaapiSpeed.close)
		m.state.Store(st)
		return st
	}
	from, to := makeState(private), makeState(parent)
	key := vaapiSpeedKey{vaapiToneKey: vaapiToneKey{source: rangeHDR10, encoder: "h264_vaapi"}, input: 2160, output: 1080}
	if _, done := from.vaapiSpeed.demand(key); done != nil || len(to.vaapiSpeed.observed) != 0 {
		t.Fatal("a private playback measurement started work on demand")
	}
	relaySharedObservations(from, to)
	if !to.vaapiSpeed.observed[key] || from.vaapiSpeed.observed[key] || to.vaapiSpeed.runs[key] != nil {
		t.Fatal("the private worker did not pass the format to the parent's quiet scheduler")
	}
}

// Using a card for the first time can create its device files. The detection
// that did so runs once more and counts; graphics that keep changing end it.
func TestHardwareDetectionRunsAgainAfterItsOwnChange(t *testing.T) {
	for name, tc := range map[string]struct {
		identity func(commands int) string
		want     string
		counts   bool
	}{
		"changes once":       {func(n int) string { return fmt.Sprint("in use: ", n > 0) }, AccelVideoToolbox, true},
		"changes every time": {func(n int) string { return fmt.Sprint("commands: ", n) }, AccelNone, false},
	} {
		t.Run(name, func(t *testing.T) {
			fr := newFakeRunner()
			dir := t.TempDir()
			m := newDeferredManagerIn(t, fr, dir, WithHardwareCapabilityCache(CapabilityCachePath(dir, "hardware.json")),
				func(o *options) {
					o.hardwareIdentity = func() ([]string, error) { return []string{tc.identity(fr.commands())}, nil }
				})
			m.StartHardwareDetection()
			awaitHardwareDetection(t, m)
			if hw := m.HWAccel().Name; hw != tc.want || (m.HardwareCapabilityKey() != "") != tc.counts {
				t.Fatalf("detection ended with %s, counted %v", hw, m.HardwareCapabilityKey() != "")
			}
		})
	}
}

// A graphics library that cannot be read is named, and the others still count.
func TestUnreadableLibraryKeepsTheFingerprint(t *testing.T) {
	dir := t.TempDir()
	loop := filepath.Join(dir, "libavcodec.so.61")
	if err := os.Symlink(loop, loop); err != nil {
		t.Skip("no symbolic links here")
	}
	if err := os.WriteFile(filepath.Join(dir, "libavutil.so.59"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := hardwareLibraryIdentity(filepath.Join(dir, "ffmpeg"))
	// The graphics drivers of this machine count too.
	got = slices.DeleteFunc(got, func(library string) bool { return !strings.Contains(library, dir) })
	if err != nil || len(got) != 2 {
		t.Fatalf("libraries %q, %v", got, err)
	}
}

// Without a fingerprint nothing is stored and 4K stays unchecked, so the log
// says why at the ordinary level.
func TestMissingFingerprintIsLogged(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"ffmpeg", "ffprobe"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	var logged lockedBuffer
	m, err := New(config.Transcode{TempDir: filepath.Join(dir, "tmp")}, slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelWarn})),
		WithRunner(newFakeRunner()), withFinder(finder{goos: "darwin", exeDir: dir, isExec: isExecutable}), WithDeferredDetection(),
		WithHardwareCapabilityCache(CapabilityCachePath(dir, "hardware.json")), func(o *options) {
			o.hardwareIdentity = func() ([]string, error) { return nil, errors.New("no display adapter list") }
		})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	m.StartHardwareDetection()
	awaitHardwareDetection(t, m)
	if m.HWAccel().Name != AccelVideoToolbox || !strings.Contains(logged.String(), "no display adapter list") {
		t.Fatalf("%s, logged %q", m.HWAccel().Name, logged.String())
	}
}
