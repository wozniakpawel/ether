package transcode

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestWorkingHardwareEncoderAndAutoDrop(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	var clockMu atomic.Int64
	clockMu.Store(now.UnixNano())
	clock := func() time.Time { return time.Unix(0, clockMu.Load()).UTC() }

	var onChangeCalls atomic.Int32
	fr := newFakeRunner()
	m := newTestManager(t, fr, config.Transcode{
		HWAccel:       "auto",
		MaxTranscodes: 2,
	}, withNow(clock), WithOnChange(func() {
		onChangeCalls.Add(1)
	}))

	hw := m.HWAccel()
	if hw.Name == "" || hw.Name == AccelNone || len(hw.Encoders) == 0 {
		t.Fatalf("expected detected hardware encoder under hwAccel=auto, got %+v", hw)
	}
	if !m.WorkingHardwareEncoder() {
		t.Fatal("WorkingHardwareEncoder() = false with detected GPU under hwAccel=auto, want true")
	}

	// Runtime hardware failure flips WorkingHardwareEncoder to false and fires onChange once.
	beforeChanges := onChangeCalls.Load()
	m.RecordHardwareFailure(hw)
	if m.WorkingHardwareEncoder() {
		t.Fatal("WorkingHardwareEncoder() = true after RecordHardwareFailure, want false")
	}
	if got := onChangeCalls.Load() - beforeChanges; got != 1 {
		t.Fatalf("onChange calls after first failure = %d, want 1", got)
	}

	// Duplicate failure while already unhealthy must not spuriously re-fire onChange.
	m.RecordHardwareFailure(hw)
	if got := onChangeCalls.Load() - beforeChanges; got != 1 {
		t.Fatalf("onChange calls after duplicate failure = %d, want 1", got)
	}

	// Runtime recovery via RecordHardwareSuccess flips WorkingHardwareEncoder back to true and fires onChange.
	m.RecordHardwareSuccess(hw)
	if !m.WorkingHardwareEncoder() {
		t.Fatal("WorkingHardwareEncoder() = false after RecordHardwareSuccess, want true")
	}
	if got := onChangeCalls.Load() - beforeChanges; got != 2 {
		t.Fatalf("onChange calls after recovery = %d, want 2", got)
	}

	// Cooldown expiry restores WorkingHardwareEncoder automatically and fires onChange.
	m.RecordHardwareFailure(hw)
	if m.WorkingHardwareEncoder() {
		t.Fatal("WorkingHardwareEncoder() = true immediately after failure, want false")
	}
	beforeCooldownExpiry := onChangeCalls.Load()
	clockMu.Store(now.Add(hardwareHealthCooldown + time.Second).UnixNano())
	if !m.WorkingHardwareEncoder() {
		t.Fatal("WorkingHardwareEncoder() = false after cooldown elapsed, want true")
	}
	if onChangeCalls.Load() == beforeCooldownExpiry {
		t.Fatal("expected onChange when hardware failure cooldown lapsed")
	}

	// videoTranscoding == "off" disables WorkingHardwareEncoder.
	beforeToggle := onChangeCalls.Load()
	m.UpdateConfig(config.Transcode{
		HWAccel:          "auto",
		VideoTranscoding: "off",
		MaxTranscodes:    2,
	})
	if m.WorkingHardwareEncoder() {
		t.Fatal("WorkingHardwareEncoder() = true with videoTranscoding=off, want false")
	}
	if onChangeCalls.Load() == beforeToggle {
		t.Fatal("expected onChange when videoTranscoding=off flipped WorkingHardwareEncoder to false")
	}
	m.UpdateConfig(config.Transcode{
		HWAccel:          "auto",
		VideoTranscoding: "on",
		MaxTranscodes:    2,
	})
	if !m.WorkingHardwareEncoder() {
		t.Fatal("WorkingHardwareEncoder() = false after restoring videoTranscoding=on, want true")
	}

	// Hardware gate cooldown marks the device unavailable.
	deviceKey, _, _ := hardwareCommand(Command{hardwareBackend: hw.Name, hardwareDevice: hw.Device})
	m.hwGate.mu.Lock()
	if m.hwGate.devices == nil {
		m.hwGate.devices = make(map[string]*hardwareDeviceState)
	}
	m.hwGate.devices[deviceKey] = &hardwareDeviceState{until: time.Now().Add(30 * time.Second)}
	m.hwGate.mu.Unlock()
	if m.WorkingHardwareEncoder() {
		t.Fatal("WorkingHardwareEncoder() = true while hwGate device is cooling down, want false")
	}
	m.hwGate.mu.Lock()
	delete(m.hwGate.devices, deviceKey)
	m.hwGate.mu.Unlock()
	if !m.WorkingHardwareEncoder() {
		t.Fatal("WorkingHardwareEncoder() = false after hwGate cooldown cleared, want true")
	}

	// Multi-device: failing primary leaves alternative healthy until both fail.
	altHW := core.HWAccel{Name: AccelNVENC, Device: "0", Encoders: []string{"h264_nvenc"}}
	m.editTestState(func(st *hardwareState) {
		st.alternatives = []*hardwareState{{hw: altHW}}
	})
	m.RecordHardwareFailure(hw)
	if !m.WorkingHardwareEncoder() {
		t.Fatal("WorkingHardwareEncoder() = false while alternative GPU is healthy, want true")
	}
	m.RecordHardwareFailure(altHW)
	if m.WorkingHardwareEncoder() {
		t.Fatal("WorkingHardwareEncoder() = true after all detected GPUs failed, want false")
	}
	m.RecordHardwareSuccess(hw)
	m.RecordHardwareSuccess(altHW)

	// hwAccel == "none" reports WorkingHardwareEncoder() == false.
	cpuMgr := newTestManager(t, newFakeRunner(), config.Transcode{
		HWAccel:       AccelNone,
		MaxTranscodes: 2,
	})
	if cpuMgr.WorkingHardwareEncoder() {
		t.Fatal("WorkingHardwareEncoder() = true under hwAccel=none, want false")
	}

	// Closed manager reports WorkingHardwareEncoder() == false.
	if err := m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if m.WorkingHardwareEncoder() {
		t.Fatal("WorkingHardwareEncoder() = true on closed manager, want false")
	}
}

func TestRuntimeHardwareFailureDropsNodeFromPool(t *testing.T) {
	fr := newFakeRunner()
	fr.failStart = func(args []string) (string, bool) {
		if argValue(args, "-c:v") == "h264_videotoolbox" {
			return "[h264_videotoolbox @ 0x1] Error: cannot create compression session", true
		}
		return "", false
	}
	m := newTestManager(t, fr, config.Transcode{HWAccel: "auto"})
	if !m.WorkingHardwareEncoder() {
		t.Fatal("WorkingHardwareEncoder() = false before runtime failure, want true")
	}
	changed := make(chan struct{}, 8)
	m.OnChange(func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	})

	s := startSession(t, m, transcodeRequest(t, "hw-fail-local"))
	if rec := get(t, s, 0); rec.Code != http.StatusOK {
		t.Fatalf("segment 0 after local CPU fallback: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := argValue(fr.lastStart(), "-c:v"); got != "libx264" {
		t.Fatalf("local session last encoder = %q, want libx264 fallback", got)
	}
	if m.WorkingHardwareEncoder() {
		t.Fatal("WorkingHardwareEncoder() = true after runtime GPU failure, want false")
	}
	select {
	case <-changed:
	case <-time.After(10 * time.Second):
		t.Fatal("OnChange did not fire after runtime GPU failure")
	}
}

func TestHardwareOnlyRemoteSessionFailsInsteadOfSoftwareFallback(t *testing.T) {
	fr := newFakeRunner()
	fr.failStart = func(args []string) (string, bool) {
		if argValue(args, "-c:v") == "h264_videotoolbox" {
			return "[h264_videotoolbox @ 0x1] Error: cannot create compression session", true
		}
		return "", false
	}
	m := newTestManager(t, fr, config.Transcode{HWAccel: "auto"}, WithHardwareOnly())
	if !m.WorkingHardwareEncoder() {
		t.Fatal("WorkingHardwareEncoder() = false before runtime failure, want true")
	}
	changed := make(chan struct{}, 8)
	m.OnChange(func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	})

	_, retirement, err := m.StartHLSOwned(context.Background(), transcodeRequest(t, "hw-only-remote"))
	if err != nil {
		t.Fatalf("StartHLSOwned: %v", err)
	}

	select {
	case <-retirement.EncoderDone():
	case <-time.After(10 * time.Second):
		t.Fatal("hardware-only remote session did not retire after runtime GPU failure")
	}

	if m.WorkingHardwareEncoder() {
		t.Fatal("WorkingHardwareEncoder() = true after hardware-only runtime GPU failure, want false")
	}
	select {
	case <-changed:
	case <-time.After(10 * time.Second):
		t.Fatal("OnChange did not fire after hardware-only runtime GPU failure")
	}

	fr.mu.Lock()
	starts := append([][]string(nil), fr.starts...)
	fr.mu.Unlock()
	if len(starts) == 0 {
		t.Fatal("expected at least one hardware ffmpeg start attempt")
	}
	sawHW := false
	for i, args := range starts {
		enc := argValue(args, "-c:v")
		if enc == "h264_videotoolbox" {
			sawHW = true
		}
		if enc == "libx264" || enc == "libx265" {
			t.Fatalf("hardware-only remote manager launched software encoder %q on attempt %d", enc, i+1)
		}
	}
	if !sawHW {
		t.Fatalf("expected hardware encoder attempt, got starts=%v", starts)
	}
}

func TestPlainFFmpegCrashKeepsHealthyHardwareInPool(t *testing.T) {
	var attempts atomic.Int32
	fr := newFakeRunner()
	fr.failStart = func(args []string) (string, bool) {
		if attempts.Add(1) == 1 {
			return "http://127.0.0.1:1/source/t: Connection reset by peer", true
		}
		return "", false
	}
	m := newTestManager(t, fr, config.Transcode{HWAccel: "auto"}, WithHardwareOnly())
	if !m.WorkingHardwareEncoder() {
		t.Fatal("WorkingHardwareEncoder() = false before plain crash, want true")
	}
	var onChangeCalls atomic.Int32
	m.OnChange(func() { onChangeCalls.Add(1) })

	s := startSession(t, m, transcodeRequest(t, "hw-plain-crash"))
	if rec := get(t, s, 0); rec.Code != http.StatusOK {
		t.Fatalf("segment 0 after plain ffmpeg crash retry: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if fr.startCount() < 2 {
		t.Fatalf("startCount() = %d, want >= 2 after retry", fr.startCount())
	}
	if got := argValue(fr.lastStart(), "-c:v"); got != "h264_videotoolbox" {
		t.Fatalf("last encoder after plain crash = %q, want h264_videotoolbox", got)
	}
	if !m.WorkingHardwareEncoder() {
		t.Fatal("WorkingHardwareEncoder() = false after non-encoder ffmpeg crash, want true")
	}
	if got := onChangeCalls.Load(); got != 0 {
		t.Fatalf("onChangeCalls = %d after non-encoder ffmpeg crash, want 0", got)
	}
}

func TestSingleBudgetLocalAndRemoteSlots(t *testing.T) {
	m := newTestManager(t, newFakeRunner(), config.Transcode{MaxTranscodes: 2})
	ctx := t.Context()

	slotEvents := make(chan struct{}, 16)
	m.OnSlotChange(func() {
		select {
		case slotEvents <- struct{}{}:
		default:
		}
	})

	_, localRelease, err := m.AcquireTranscodeSlot(ctx, SlotViewer)
	if err != nil {
		t.Fatalf("AcquireTranscodeSlot(SlotViewer): %v", err)
	}
	defer localRelease()

	var preempted atomic.Bool
	remoteRelease, err := m.AcquireRemoteSlot(ctx, func() {
		preempted.Store(true)
	})
	if err != nil {
		t.Fatalf("AcquireRemoteSlot(1): %v", err)
	}
	defer remoteRelease()

	if got := m.LocalEncodingCount(); got != 1 {
		t.Fatalf("LocalEncodingCount() = %d, want 1", got)
	}
	if got := m.RemoteEncodingCount(); got != 1 {
		t.Fatalf("RemoteEncodingCount() = %d, want 1", got)
	}
	if got := m.EncodingCount(); got != 2 {
		t.Fatalf("EncodingCount() = %d, want 2", got)
	}

	// A second remote slot exceeds MaxTranscodes=2 and fails immediately with ErrTooManyTranscodes.
	if r2, err := m.AcquireRemoteSlot(ctx, nil); !errors.Is(err, ErrTooManyTranscodes) {
		if r2 != nil {
			r2()
		}
		t.Fatalf("second AcquireRemoteSlot err = %v, want ErrTooManyTranscodes", err)
	}

	// Voluntary release must not invoke onPreempt and must free the remote slot.
	remoteRelease()
	if preempted.Load() {
		t.Fatal("voluntary remoteRelease unexpectedly invoked onPreempt")
	}
	if got := m.RemoteEncodingCount(); got != 0 {
		t.Fatalf("RemoteEncodingCount() after release = %d, want 0", got)
	}
	if got := m.LocalEncodingCount(); got != 1 {
		t.Fatalf("LocalEncodingCount() after release = %d, want 1", got)
	}
	if got := m.EncodingCount(); got != 1 {
		t.Fatalf("EncodingCount() after release = %d, want 1", got)
	}

	select {
	case <-slotEvents:
	case <-time.After(10 * time.Second):
		t.Fatal("OnSlotChange callback did not fire on slot transitions")
	}

	// Remote slot preempts a background slot when full.
	bgCtx, bgRelease, err := m.AcquireTranscodeSlot(ctx, SlotBackground)
	if err != nil {
		t.Fatalf("AcquireTranscodeSlot(SlotBackground): %v", err)
	}
	defer bgRelease()
	remoteRelease2, err := m.AcquireRemoteSlot(ctx, nil)
	if err != nil {
		t.Fatalf("AcquireRemoteSlot should preempt SlotBackground: %v", err)
	}
	defer remoteRelease2()
	if !errors.Is(bgCtx.Err(), context.Canceled) {
		t.Fatalf("background slot was not canceled by remote slot preemption: %v", bgCtx.Err())
	}
	if got := m.RemoteEncodingCount(); got != 1 {
		t.Fatalf("RemoteEncodingCount() after preempting background = %d, want 1", got)
	}
}

func TestLocalViewerPreemptsRemoteSlotWithoutStarvation(t *testing.T) {
	m := newTestManager(t, newFakeRunner(), config.Transcode{MaxTranscodes: 1})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	preempted := make(chan struct{}, 1)
	remoteRelease, err := m.AcquireRemoteSlot(ctx, func() {
		select {
		case preempted <- struct{}{}:
		default:
		}
	})
	if err != nil {
		t.Fatalf("AcquireRemoteSlot: %v", err)
	}
	if got := m.RemoteEncodingCount(); got != 1 {
		t.Fatalf("RemoteEncodingCount() = %d, want 1", got)
	}

	// Local viewer arrives while MaxTranscodes=1 is occupied by a remote slot:
	// must preempt the remote slot immediately without blocking or failing.
	_, viewerRelease, err := m.AcquireTranscodeSlot(ctx, SlotViewer)
	if err != nil {
		t.Fatalf("AcquireTranscodeSlot(SlotViewer) failed instead of preempting remote: %v", err)
	}
	defer viewerRelease()

	select {
	case <-preempted:
	case <-ctx.Done():
		t.Fatal("timed out waiting for remote slot onPreempt callback")
	}

	if got := m.LocalEncodingCount(); got != 1 {
		t.Fatalf("LocalEncodingCount() = %d, want 1", got)
	}
	if got := m.RemoteEncodingCount(); got != 0 {
		t.Fatalf("RemoteEncodingCount() = %d, want 0", got)
	}
	if got := m.EncodingCount(); got != 1 {
		t.Fatalf("EncodingCount() = %d, want 1", got)
	}

	// Late release of the preempted remote slot must not alter the local viewer's budget.
	remoteRelease()
	remoteRelease()
	if got := m.EncodingCount(); got != 1 {
		t.Fatalf("EncodingCount() after late remoteRelease = %d, want 1", got)
	}
}

func TestLocalViewerPreemptsBackgroundBeforeRemote(t *testing.T) {
	m := newTestManager(t, newFakeRunner(), config.Transcode{MaxTranscodes: 2})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	var remotePreempted atomic.Bool
	remoteRelease, err := m.AcquireRemoteSlot(ctx, func() {
		remotePreempted.Store(true)
	})
	if err != nil {
		t.Fatalf("AcquireRemoteSlot: %v", err)
	}
	defer remoteRelease()

	bgCtx, bgRelease, err := m.AcquireTranscodeSlot(ctx, SlotBackground)
	if err != nil {
		t.Fatalf("AcquireTranscodeSlot(SlotBackground): %v", err)
	}
	defer bgRelease()

	// First local viewer must preempt SlotBackground, preserving SlotRemote.
	_, v1Release, err := m.AcquireTranscodeSlot(ctx, SlotViewer)
	if err != nil {
		t.Fatalf("AcquireTranscodeSlot(SlotViewer 1): %v", err)
	}
	defer v1Release()
	if !errors.Is(bgCtx.Err(), context.Canceled) {
		t.Fatalf("background slot was not preempted first: %v", bgCtx.Err())
	}
	if remotePreempted.Load() || m.RemoteEncodingCount() != 1 {
		t.Fatalf("remote slot was preempted while background was available (preempted=%v remote=%d)", remotePreempted.Load(), m.RemoteEncodingCount())
	}

	// Second local viewer must now preempt SlotRemote.
	_, v2Release, err := m.AcquireTranscodeSlot(ctx, SlotViewer)
	if err != nil {
		t.Fatalf("AcquireTranscodeSlot(SlotViewer 2): %v", err)
	}
	defer v2Release()
	if m.RemoteEncodingCount() != 0 || m.LocalEncodingCount() != 2 {
		t.Fatalf("after second viewer: local=%d remote=%d, want local=2 remote=0", m.LocalEncodingCount(), m.RemoteEncodingCount())
	}
}
