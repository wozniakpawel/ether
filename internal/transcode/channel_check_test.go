package transcode

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/hoststat"
)

// Playing or opening a channel only ever reads the stored check.
func TestNothingThatPlaysStartsAChannelCheck(t *testing.T) {
	e := newRealEnv(t, WithoutHWDetection())
	f := RawFormat{Width: 320, Height: 180, FPSNum: 30, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"}
	clip := filepath.Join(e.dir, "clip.mkv")
	e.gen(t, "clip.mkv", 2, "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac")
	if _, ok := e.m.ChannelCapability(); ok {
		t.Fatal("a result without a check")
	}
	dec, err := e.m.StartDecoder(t.Context(), DecoderRequest{InputURL: clip, Format: f})
	if err != nil {
		t.Fatal(err)
	}
	enc, err := e.m.StartEncoder(t.Context(), EncoderRequest{Source: f, SegmentDuration: time.Second, Decision: core.Decision{VideoCodec: "h264", AudioCodec: "aac", MaxHeight: 180, BitrateKbps: 500}})
	if err != nil {
		t.Fatal(err)
	}
	frame, err := dec.Next(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := enc.Write(t.Context(), frame); err != nil {
		t.Fatal(err)
	}
	if g, err := e.m.ReserveChannelWork(optional1080); err == nil {
		g.Release()
	}
	enc.Close()
	dec.Close()
	if _, ok := e.m.ChannelCapability(); ok || e.m.channelCheck.runs.Load() != 0 {
		t.Fatalf("playing started a check: %d runs", e.m.channelCheck.runs.Load())
	}
}

// fakeIdentity stands in for the verified hardware.
func fakeIdentity(m *Manager, first channelIdentity) func(channelIdentity) {
	var now atomic.Pointer[channelIdentity]
	now.Store(&first)
	m.channelCheck.identity = func() channelIdentity { return *now.Load() }
	return func(id channelIdentity) { now.Store(&id) }
}

func storedCheck(speed float64, checked string) ChannelCapability {
	return ChannelCapability{Cores: hoststat.CPUAllowance().Cores, Checked: checked, UHD: uhdCheckVersion, Tiers: []ChannelTier{{Codec: "h264", Height: 1080, Speed: speed, Cores: 0.5}}}
}

func TestStoredChannelCheckFollowsTheHardware(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache", "channel-capability.json")
	if err := WriteCapabilityCache(path, channelCheckFormat, fmt.Sprintf("card A/channel-%d", channelCheckVersion), storedCheck(2.5, "A release 1")); err != nil {
		t.Fatal(err)
	}
	e := newRealEnv(t, WithoutHWDetection())
	e.m.channelCheck.measure = func(context.Context) (ChannelCapability, error) { return ChannelCapability{}, errors.New("not now") }
	set := fakeIdentity(e.m, channelIdentity{})
	usable := func() bool { _, ok := e.m.ChannelCapability(); return ok }
	e.m.StartChannelCheck(t.Context(), path)
	time.Sleep(50 * time.Millisecond)
	if usable() || e.m.channelCost() != unmeasuredCost {
		t.Fatal("used a stored speed before the hardware was verified")
	}
	set(channelIdentity{hardware: "card A", check: "A release 1"})
	waitFor(t, "the stored check", usable)
	if cost := e.m.channelCost(); cost != 0.25 { // half a core against the model's 2
		t.Fatalf("cost = %v, want 0.25", cost)
	}
	// Each change applies to the very next channel start, before any new check.
	for name, id := range map[string]channelIdentity{"switched off or failed": {}, "another card or driver": {hardware: "card B", check: "B release 1"}} {
		set(id)
		if usable() || e.m.channelCost() != unmeasuredCost {
			t.Fatalf("%s: still used the old speed", name)
		}
		set(channelIdentity{hardware: "card A", check: "A release 1"})
		waitFor(t, "the stored check again", usable)
	}
	set(channelIdentity{hardware: "card A", check: "A release 2"}) // Ether was updated
	if !usable() {
		t.Fatal("an Ether update dropped a speed that still holds")
	}
}

// A check that was running while the hardware changed must not be published.
func TestChannelCheckIsDroppedWhenHardwareChanges(t *testing.T) {
	m, _, _ := ledgerManager(8)
	m.channelCheck.measure = func(context.Context) (ChannelCapability, error) { return storedCheck(9, ""), nil }
	changed := false
	if _, err := m.measureChannels(t.Context(), func() bool { defer func() { changed = true }(); return !changed }, func(ChannelCapability) {}); !errors.Is(err, errChannelHardwareChanged) {
		t.Fatalf("err = %v, want the hardware change", err)
	}
}

func TestChannelVerdictDoubtsImplausibleResults(t *testing.T) {
	at := func(backend string, cores, speed float64) ChannelCapability {
		return ChannelCapability{Cores: cores, Tiers: []ChannelTier{{Codec: "h264", Height: 1080, Backend: backend, Speed: speed, Cores: 1}}}
	}
	for _, tc := range []struct {
		name string
		c    ChannelCapability
		want ChannelVerdict
	}{
		{"nothing measured", ChannelCapability{Cores: 8}, ChannelInDoubt},
		{"fast processor", at(AccelNone, 6, 9.1), ChannelFast},
		{"fast processor, 40 times too low", at(AccelNone, 6, 9.1/40), ChannelInDoubt},
		{"old two-core processor", at(AccelNone, 2, 0.6), ChannelSlow},
		{"graphics card below real time", at(AccelNVENC, 6, 0.4), ChannelInDoubt},
		{"graphics card with little margin", at(AccelQSV, 4, 1.2), ChannelSlow},
	} {
		if got, _ := tc.c.Judge("h264", 1080); got != tc.want {
			t.Errorf("%s: verdict %d, want %d", tc.name, got, tc.want)
		}
	}
}

// Other load can only lower a speed: a pass counts, a poor result does not.
func TestBusyServerKeepsOnlyAPassedCheck(t *testing.T) {
	for name, tc := range map[string]struct {
		speed, load float64
		kept        bool
	}{
		"passes on a busy server":   {6, 100, true},
		"poor on a busy server":     {0.9, 100, false},
		"poor on an idle server":    {0.9, 5, true},
		"doubtful on a busy server": {0.1, 100, false},
	} {
		synctest.Test(t, func(t *testing.T) {
			m, _, _ := ledgerManager(8)
			m.log = slog.New(slog.DiscardHandler)
			m.opts.cpuLoad = func() float64 { return tc.load }
			m.channelCheck.measure = func(context.Context) (ChannelCapability, error) { return storedCheck(tc.speed, ""), nil }
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			_, err := m.measureChannels(ctx, func() bool { return true }, func(ChannelCapability) {})
			if kept := err == nil; kept != tc.kept {
				t.Fatalf("%s: kept %v (%v), want %v", name, kept, err, tc.kept)
			}
		})
	}
}

func TestImplausiblyCheapChannelKeepsTheModel(t *testing.T) {
	// What a Windows server reported while decoding on its processor.
	cheap := ChannelCapability{Cores: 4, Tiers: []ChannelTier{{Codec: "h264", Height: 1080, Backend: AccelQSV, Speed: 1.71, Cores: 0.03}}}
	if got := cheap.cost(); got != unmeasuredCost {
		t.Fatalf("cost = %v, want the unmeasured %v", got, unmeasuredCost)
	}
	believable := ChannelCapability{Cores: 18, Tiers: []ChannelTier{{Codec: "h264", Height: 1080, Backend: AccelVideoToolbox, Speed: 9.2, Cores: 0.13}}}
	if got := believable.cost(); got >= unmeasuredCost {
		t.Fatalf("a believable measurement was ignored: %v", got)
	}
}

// A 4K pipeline that cannot run here must leave the 1080p result alone: this is
// the first NVIDIA run, where the picture could not be brought back from the card.
func TestFailedUHDCheckKeepsSmallerPictures(t *testing.T) {
	m, _, _ := ledgerManager(16)
	m.log = slog.New(slog.DiscardHandler)
	measured := ChannelCapability{Cores: 16, Tiers: []ChannelTier{{Codec: "h264", Height: 1080, Backend: AccelNVENC, Speed: 5.6, Cores: 0.3}}}
	m.runner = failingRunner{errors.New("hwdownload: Input frame is not the in the configured hwframe context")}
	m.state.Store(emptyHardwareState)
	if _, err := m.measureUHD(t.Context(), t.TempDir(), measured); err == nil {
		t.Fatal("a failing 4K pipeline passed")
	}
	if verdict, _ := measured.Judge("h264", 1080); verdict != ChannelFast {
		t.Fatal("1080p was lost with 4K")
	}
	if verdict, _ := measured.Judge("hevc", 2160); verdict == ChannelFast {
		t.Fatal("4K without a result counts as fast")
	}
	slow := measured
	slow.Tiers = []ChannelTier{{Codec: "h264", Height: 1080, Backend: AccelQSV, Speed: 1.7}}
	if _, err := m.measureUHD(t.Context(), t.TempDir(), slow); err == nil || !strings.Contains(err.Error(), "1.7x") {
		t.Fatalf("tried 4K where 1080p runs at 1.7x: %v", err)
	}
}

type failingRunner struct{ err error }

func (r failingRunner) Run(context.Context, Command) error { return r.err }
func (r failingRunner) Start(Command) (Process, error)     { return nil, r.err }

// Adding the 4K part must not cost a server the 1080p result it already has.
func TestOlderCheckStaysInUseWhileUHDIsMeasured(t *testing.T) {
	path := filepath.Join(t.TempDir(), "channel-capability.json")
	old := storedCheck(9, "release 1")
	old.UHD = 0 // written before the 4K part existed
	if err := WriteCapabilityCache(path, channelCheckFormat, fmt.Sprintf("card/channel-%d", channelCheckVersion), old); err != nil {
		t.Fatal(err)
	}
	m, _, _ := ledgerManager(8)
	m.log = slog.New(slog.DiscardHandler)
	id := channelIdentity{hardware: "card", check: "release 1"}
	m.channelCheck.identity = func() channelIdentity { return id }
	during := false
	m.channelCheck.measure = func(context.Context) (ChannelCapability, error) {
		c, ok := m.ChannelCapability()
		verdict, _ := c.Judge("h264", 1080)
		during = ok && verdict == ChannelFast
		return storedCheck(9, ""), nil
	}
	if !m.settleChannelCheck(t.Context(), path, id, false) || !during {
		t.Fatalf("1080p was usable during the 4K check: %v", during)
	}
	if n := m.channelCheck.runs.Load(); n != 1 {
		t.Fatalf("%d checks, want one", n)
	}
	if !m.settleChannelCheck(t.Context(), path, id, false) || m.channelCheck.runs.Load() != 1 {
		t.Fatal("measured again with a complete result")
	}
}

// A server that was given more cores is measured again. The old answer serves
// until then, and what a busy server can say about 1080p counts at once.
func TestMoreCoresAreMeasuredAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cores := hoststat.CPUAllowance().Cores
		path := filepath.Join(t.TempDir(), "channel-capability.json")
		old := withUHD(storedCheck(3, "release 1"), 2.4)
		old.Cores = cores / 4
		if err := WriteCapabilityCache(path, channelCheckFormat, fmt.Sprintf("card/channel-%d", channelCheckVersion), old); err != nil {
			t.Fatal(err)
		}
		m, _, _ := ledgerManager(8)
		m.log = slog.New(slog.DiscardHandler)
		m.opts.cpuLoad = func() float64 { return 100 }
		id := channelIdentity{hardware: "card", check: "release 1"}
		m.channelCheck.identity = func() channelIdentity { return id }
		m.channelCheck.measure = func(context.Context) (ChannelCapability, error) {
			if c, ok := m.ChannelCapability(); m.channelCheck.runs.Load() == 1 && (!ok || c.Cores != cores/4) {
				t.Errorf("during the first check: %+v", c)
			}
			c := storedCheck(9, "")
			c.uhdDoubt = "1.1x at 4K"
			return c, nil
		}
		if !m.settleChannelCheck(t.Context(), path, id, false) {
			t.Fatal("the check did not settle")
		}
		c, _ := m.ChannelCapability()
		if _, speed := c.Judge("h264", 1080); speed != 9 || c.Cores != cores || c.UHDChecked() {
			t.Fatalf("after a busy check: %+v", c)
		}
		if verdict, _ := c.Judge("hevc", 2160); verdict != ChannelFast {
			t.Fatalf("4K is judged %v, and it was fast with fewer cores", verdict)
		}
	})
}

// With 4K, as a check that finished on a quiet server stores it.
func withUHD(c ChannelCapability, speed float64) ChannelCapability {
	c.Tiers = append(c.Tiers, ChannelTier{Codec: "hevc", Height: 2160, Backend: AccelNVENC, Speed: speed, Cores: 0.4})
	return c
}

// While a database upgrade runs, the stored answer stays in use and nothing is
// measured. The check then starts by itself.
func TestChannelCheckWaitsForAnUpgrade(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "channel-capability.json")
		if err := WriteCapabilityCache(path, channelCheckFormat, fmt.Sprintf("card/channel-%d", channelCheckVersion), withUHD(storedCheck(9, "release 1"), 2.4)); err != nil {
			t.Fatal(err)
		}
		m, _, _ := ledgerManager(8)
		m.log = slog.New(slog.DiscardHandler)
		var upgraded atomic.Bool
		m.opts.channelCheckReady = upgraded.Load
		m.channelCheck.identity = func() channelIdentity { return channelIdentity{hardware: "card", check: "release 2"} }
		m.channelCheck.measure = func(context.Context) (ChannelCapability, error) { return withUHD(storedCheck(8, ""), 2.2), nil }
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		m.StartChannelCheck(ctx, path)
		time.Sleep(3 * time.Hour)
		if c, ok := m.ChannelCapability(); !ok || c.Checked != "release 1" || m.channelCheck.runs.Load() != 0 {
			t.Fatalf("during the upgrade: %+v after %d checks", c, m.channelCheck.runs.Load())
		}
		upgraded.Store(true)
		time.Sleep(channelCheckWait + time.Second)
		if c, _ := m.ChannelCapability(); c.Checked != "release 2" || !c.UHDChecked() || m.channelCheck.runs.Load() != 1 {
			t.Fatalf("after the upgrade: %+v after %d checks", c, m.channelCheck.runs.Load())
		}
		cancel()
		synctest.Wait()
	})
}

// A slow or failed 4K part on a busy server is no answer. 1080p counts at once,
// and 4K is measured again.
func TestBusyServerMeasuresUHDAgain(t *testing.T) {
	for _, tc := range []struct {
		name     string
		load     float64
		doubt    string
		earlier  bool // an older release already found 4K fast
		meantime bool // 4K is known while the check repeats
		runs     int64
	}{
		{"slow while busy", 100, "1.1x at 4K", false, false, 2},
		{"failed while busy", 100, "hevc_nvenc: out of memory", false, false, 2},
		{"slow while busy, after an older pass", 100, "1.1x at 4K", true, true, 2},
		{"slow while quiet", 5, "1.1x at 4K", false, true, 1},
		{"a hard limit while busy", 100, "", false, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "channel-capability.json")
				if tc.earlier {
					if err := WriteCapabilityCache(path, channelCheckFormat, fmt.Sprintf("card/channel-%d", channelCheckVersion), withUHD(storedCheck(9, "release 1"), 2.4)); err != nil {
						t.Fatal(err)
					}
				}
				m, _, _ := ledgerManager(8)
				m.log = slog.New(slog.DiscardHandler)
				var quiet atomic.Bool
				m.opts.cpuLoad = func() float64 {
					if quiet.Load() {
						return 5
					}
					return tc.load
				}
				id := channelIdentity{hardware: "card", check: "release 2"}
				m.channelCheck.identity = func() channelIdentity { return id }
				m.channelCheck.measure = func(context.Context) (ChannelCapability, error) {
					c := storedCheck(9, "")
					if m.channelCheck.runs.Load() == 1 {
						c.uhdDoubt = tc.doubt
						return c, nil
					}
					return withUHD(c, 2.3), nil
				}
				done := make(chan bool)
				go func() { done <- m.settleChannelCheck(t.Context(), path, id, false) }()
				synctest.Wait()
				c, ok := m.ChannelCapability()
				if verdict, _ := c.Judge("h264", 1080); !ok || verdict != ChannelFast || c.UHDChecked() != tc.meantime {
					t.Errorf("in the meantime: %+v", c)
				}
				if verdict, _ := c.Judge("hevc", 2160); (verdict == ChannelFast) != tc.earlier {
					t.Errorf("in the meantime 4K is judged %v", verdict)
				}
				quiet.Store(true)
				if !<-done || m.channelCheck.runs.Load() != tc.runs {
					t.Fatalf("%d checks, want %d", m.channelCheck.runs.Load(), tc.runs)
				}
				_, stored, err := ReadCapabilityCache[ChannelCapability](path, channelCheckFormat)
				if err != nil || !stored.UHDChecked() || stored.Checked != "release 2" {
					t.Fatalf("stored %+v, %v", stored, err)
				}
				if verdict, _ := stored.Judge("hevc", 2160); (verdict == ChannelFast) != (tc.runs == 2) {
					t.Errorf("4K ends as %v", verdict)
				}
			})
		})
	}
}

// A server that other programs keep busy keeps its 1080p answer and stops trying
// for now.
func TestNeverQuietServerStopsMeasuringUHD(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "channel-capability.json")
		m, _, _ := ledgerManager(8)
		m.log = slog.New(slog.DiscardHandler)
		m.opts.cpuLoad = func() float64 { return 100 }
		id := channelIdentity{hardware: "card", check: "release 1"}
		m.channelCheck.identity = func() channelIdentity { return id }
		m.channelCheck.measure = func(context.Context) (ChannelCapability, error) {
			c := storedCheck(9, "")
			c.uhdDoubt = "1.1x at 4K"
			return c, nil
		}
		if !m.settleChannelCheck(t.Context(), path, id, false) || m.channelCheck.runs.Load() != uhdTries {
			t.Fatalf("%d checks, want %d", m.channelCheck.runs.Load(), uhdTries)
		}
		if _, stored, err := ReadCapabilityCache[ChannelCapability](path, channelCheckFormat); err != nil || stored.UHDChecked() || len(stored.Tiers) != 1 {
			t.Fatalf("stored %+v, %v", stored, err)
		}
	})
}

// Someone is always watching. After a minute the check runs beside them, at low
// priority. A pass counts, a poor result is tried again later.
func TestChannelCheckEndsBesideViewers(t *testing.T) {
	for name, tc := range map[string]struct {
		uhd      float64
		starting string // how a film starts during the first try
		runs     int64
	}{
		"fast enough":                  {2.2, "", 1},
		"a film starts":                {2.2, "converted", 2},
		"a film starts as the file is": {2.2, "original", 2},
		"slow beside viewers":          {1.1, "", 2},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "channel-capability.json")
				m, _, _ := ledgerManager(8)
				m.log = slog.New(slog.DiscardHandler)
				m.opts.hardwareProbeIdle = func() bool { return false }
				fakeIdentity(m, channelIdentity{hardware: "card", check: "release 1"})
				begin := time.Now()
				var opening atomic.Bool
				m.channelCheck.measure = func(ctx context.Context) (ChannelCapability, error) {
					if opening.Load() {
						t.Error("the check ran while a film was being opened")
					}
					if !besideViewers(ctx) || time.Since(begin) < quietPatience {
						t.Errorf("the check ran beside viewers after %v without care", time.Since(begin))
					}
					c := storedCheck(8, "")
					if m.channelCheck.runs.Load() == 1 {
						if tc.starting != "" {
							if tc.starting == "original" {
								opened := m.PlayStarts()
								time.AfterFunc(time.Minute, func() { opening.Store(false); opened() })
								opening.Store(true)
							} else {
								vaapiCalibration.beginEncode()()
							}
							if ctx.Err() == nil {
								t.Error("a film that starts does not end the check")
							}
							return c, ctx.Err()
						}
						if tc.uhd < ChannelSpeedNeeded {
							c.uhdDoubt = "1.1x at 4K"
							return c, nil
						}
					}
					return withUHD(c, 2.2), nil
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				m.StartChannelCheck(ctx, path)
				time.Sleep(20 * time.Minute)
				c, ok := m.ChannelCapability()
				if verdict, _ := c.Judge("hevc", 2160); !ok || verdict != ChannelFast || m.channelCheck.runs.Load() != tc.runs {
					t.Fatalf("after 20 minutes: %+v, %d checks, want %d", c, m.channelCheck.runs.Load(), tc.runs)
				}
				cancel()
				synctest.Wait()
			})
		})
	}
}

// Where somebody presses Play again and again the check keeps asking for its turn
// every half minute. It does not put itself off for hours without having run.
func TestChannelCheckKeepsAskingWhileFilmsStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, _, _ := ledgerManager(8)
		m.log = slog.New(slog.DiscardHandler)
		m.opts.hardwareProbeIdle = func() bool { return false }
		fakeIdentity(m, channelIdentity{hardware: "card", check: "release 1"})
		m.channelCheck.measure = func(context.Context) (ChannelCapability, error) { return withUHD(storedCheck(8, ""), 2.2), nil }
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		opened := m.PlayStarts()
		m.StartChannelCheck(ctx, filepath.Join(t.TempDir(), "channel-capability.json"))
		time.Sleep(time.Hour)
		if n := m.channelCheck.runs.Load(); n != 0 {
			t.Errorf("%d checks while a film was being opened", n)
		}
		opened()
		time.Sleep(pictureAfter + channelCheckWait + time.Second)
		if n := m.channelCheck.runs.Load(); n != 1 {
			t.Errorf("%d checks once the picture ran, want 1", n)
		}
		cancel()
		synctest.Wait()
	})
}

// A check without a full answer is repeated with growing gaps, not given up.
func TestUnfinishedChannelCheckIsRepeated(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, _, _ := ledgerManager(8)
		m.log = slog.New(slog.DiscardHandler)
		fakeIdentity(m, channelIdentity{hardware: "card", check: "release 1"})
		var works atomic.Bool
		m.channelCheck.measure = func(context.Context) (ChannelCapability, error) {
			if works.Load() {
				return withUHD(storedCheck(8, ""), 2.2), nil
			}
			return ChannelCapability{}, errors.New("no space left on device")
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		m.StartChannelCheck(ctx, filepath.Join(t.TempDir(), "channel-capability.json"))
		time.Sleep(3 * 24 * time.Hour)
		if n := m.channelCheck.runs.Load(); n < 5*4 || n > 20*4 {
			t.Fatalf("%d tries in three days", n)
		}
		works.Store(true)
		time.Sleep(channelRecheckMost + time.Hour)
		if c, ok := m.ChannelCapability(); !ok || !c.UHDChecked() {
			t.Fatal("the check was given up")
		}
		cancel()
		synctest.Wait()
	})
}
