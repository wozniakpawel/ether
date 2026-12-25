package transcode

import (
	"context"
	"log/slog"
	"math"
	"runtime/debug"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The speed that nearly every HDR film asks for is known without a Play. It is
// measured in a quiet moment, never in a viewer's way, and what is kept is right.
func TestUsualToneSpeedNeedsNoPlay(t *testing.T) {
	type server struct {
		*Manager
		cache     *vaapiSpeedCache
		decode    *decodeProbeCache
		upgrading bool
		syncing   bool
		load      float64
		took      time.Duration // one conversion of the three seconds
		samples   int
	}
	run := func(name string, test func(t *testing.T, s *server)) {
		t.Run(name, func(t *testing.T) {
			db, dir := store.OpenTest(t), t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				s := &server{took: time.Second}
				s.Manager = &Manager{tempDir: dir, log: slog.New(slog.DiscardHandler)}
				s.opts.hardwareCachePath, s.opts.decodeDB = "managed", db
				s.opts.channelCheckReady = func() bool { return !s.upgrading }
				s.opts.firstSync = func() bool { return s.syncing }
				s.opts.cpuLoad = func() float64 { return s.load }
				s.runner = sourceProbeTestRunner{run: func(ctx context.Context, cmd Command) error {
					if argValue(cmd.Args, "-c:v") == "libx265" {
						s.samples++
						return nil
					}
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(s.took):
						return nil
					}
				}}
				st := &hardwareState{hw: core.HWAccel{Name: AccelVAAPI, Encoders: []string{"h264_vaapi", "hevc_vaapi"}},
					feat: features{filters: map[string]bool{"tonemapx": true, "scale_vaapi": true}, encoders: map[string]bool{"h264_vaapi": true, "hevc_vaapi": true}}}
				s.decode = newDecodeProbeCache(nil, "", "", dir, nil)
				defer s.decode.close()
				s.decode.db = db
				s.decode.restoreHardwareCache(cachedHardwareDevice{DecodeBuild: "ffmpeg-build", DecodeIdentity: "gpu-driver"})
				st.feat.decode = s.decode
				st.feat.vaapiToneMap = func(vaapiToneKey) vaapiToneMethod { return "" }
				s.cache = newVAAPISpeedCacheFor(s.Manager, st)
				st.vaapiSpeed = s.cache
				defer s.cache.close()
				s.state.Store(st)
				s.loadHardwareMeasurements(t.Context(), st, s.decode)
				test(t, s)
			})
		})
	}
	// pass is what the server does once a second.
	pass := func(s *server, d time.Duration) {
		for range d / time.Second {
			if st := s.currentHardware(); hasObservedHardwareFormats(st) && s.hardwareChecksIdle() {
				s.probeObservedFormats(st)
			}
			time.Sleep(time.Second)
			synctest.Wait()
		}
	}
	known := func(s *server) (n int) {
		for _, encoder := range []string{"h264_vaapi", "hevc_vaapi"} {
			for _, output := range []int{720, 1080, 2160} {
				if _, ok := s.cache.measured(vaapiSpeedKey{vaapiToneKey: vaapiToneKey{source: rangeHDR10, encoder: encoder}, input: 2160, output: output}); ok {
					n++
				}
			}
		}
		return n
	}
	want := func(t *testing.T, s *server, speeds, samples int) {
		t.Helper()
		if known(s) != speeds || s.samples != samples {
			t.Fatalf("%d speeds known after %d measurements, want %d after %d", known(s), s.samples, speeds, samples)
		}
	}

	run("a new server", func(t *testing.T, s *server) {
		s.decode.running = true // finds out how the card converts HDR
		pass(s, time.Hour)
		want(t, s, 0, 0)
		s.decode.running, s.syncing = false, true
		pass(s, time.Hour)
		s.syncing, s.upgrading = false, true
		pass(s, time.Hour)
		s.upgrading = false
		limit := debug.SetMemoryLimit(usualMemory - 1)
		pass(s, time.Hour)
		debug.SetMemoryLimit(math.MaxInt64)
		defer debug.SetMemoryLimit(limit)
		want(t, s, 0, 0)
		pass(s, time.Minute)
		want(t, s, 6, 6)
		pass(s, time.Hour)
		want(t, s, 6, 6)
	})
	run("after an update", func(t *testing.T, s *server) {
		// The rows of the version before get their new keys after the first read.
		for _, encoder := range []string{"h264_vaapi", "hevc_vaapi"} {
			for _, output := range []int{720, 1080, 2160} {
				s.cache.saveMeasurement(vaapiSpeedKey{vaapiToneKey: vaapiToneKey{source: rangeHDR10, encoder: encoder}, input: 2160, output: output},
					vaapiSpeedResult{cpu: 1.6, cpuScale: true})
			}
		}
		pass(s, time.Minute)
		want(t, s, 6, 0)
	})
	run("beside other programs", func(t *testing.T, s *server) {
		s.load, s.took = 90, 4*time.Second
		pass(s, (usualWaitsMost-1)*time.Second)
		want(t, s, 0, 0)
		pass(s, 5*time.Minute) // too slow, which says nothing beside other work
		want(t, s, 0, 2)
		pass(s, 7*time.Minute)
		want(t, s, 0, 4)
		pass(s, 10*time.Minute) // each rest is longer than the last
		want(t, s, 0, 4)
		s.took = time.Second // fast enough even so
		pass(s, 20*time.Minute)
		want(t, s, 6, 10)
	})
	run("a film that is not converted starts", func(t *testing.T, s *server) {
		s.took = 4 * time.Second
		pass(s, 2*time.Second)
		want(t, s, 0, 1)
		opened := s.PlayStarts()
		pass(s, time.Minute)
		opened()
		pass(s, pictureAfter-time.Second)
		want(t, s, 0, 1)
		s.took = time.Second
		pass(s, time.Minute)
		want(t, s, 6, 7)
	})
}
