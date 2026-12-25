package playback

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// slowProbeHarness lands the warm probe after probeAt (the resolver is the
// slow step of the warm-up).
func slowProbeHarness(t *testing.T, probeAt time.Duration) *harness {
	t.Helper()
	h := newHarness(t, []*fakeRelease{mkv("r1", 2<<30, 90*time.Minute)}, []string{"r1"}, withPlaybackDB)
	h.resolver.mu.Lock()
	h.resolver.delay = probeAt
	h.resolver.mu.Unlock()
	return h
}

func TestPlexTapRetriesSelectedSourceAfterPayloadCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := mkv("selected", 20<<20, time.Minute)
		h := newBubbleHarness(t, []*fakeRelease{release}, []string{release.ID}, withNativeProbe(func(_ context.Context, src core.MediaSource) (*core.MediaInfo, error) {
			return &core.MediaInfo{Container: "mkv", Duration: time.Minute, Size: src.Size(), Streams: []core.StreamInfo{
				{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080},
				{Index: 1, Type: "audio", Codec: "aac", Language: "eng"},
				{Index: 2, Type: "subtitle", Codec: "subrip", Language: "eng"},
			}}, nil
		}, nil))
		var opens atomic.Int32
		h.m.deps.CheckResolution = func(_ context.Context, res *core.Resolution) error {
			if res.Release.ID != release.ID {
				t.Errorf("opened %q, want %q", res.Release.ID, release.ID)
			}
			if opens.Add(1) == 1 {
				return errPayloadFileBusy
			}
			return nil
		}
		var reported atomic.Int32
		h.m.deps.OnPlayTracks = func(_ *core.Title, _ *core.User, _ core.ClientCaps, rel core.Release, info core.MediaInfo) {
			if rel.ID != release.ID || len(info.Streams) != 3 {
				t.Errorf("reported the tracks of %q: %+v", rel.ID, info.Streams)
			}
			reported.Add(1)
		}
		caps := defaultCaps("plezy-payload")
		caps.Protocol, caps.Product = "plex", "Plezy"
		ctx, cancel := context.WithTimeout(core.WithExplicitPlay(t.Context()), 4*time.Second)
		defer cancel()
		if err := h.m.ProbePlexPlayHeaders(ctx, owner, movieKey, caps, "", true); err != nil {
			t.Fatalf("play metadata abandoned the selected source: %v", err)
		}
		info, id, ok := h.m.WarmProbeRelease(owner, caps, movieKey)
		if !ok || id != release.ID || len(info.Streams) != 3 || info.Streams[2].Codec != "subrip" || info.Streams[2].Language != "eng" {
			t.Fatalf("accepted headers for %q: %+v", id, info.Streams)
		}
		h.resolver.mu.Lock()
		resolves := h.resolver.calls
		h.resolver.mu.Unlock()
		synctest.Wait()
		if reported.Load() != 1 {
			t.Fatalf("the tracks were reported %d times", reported.Load())
		}
		if opens.Load() != 2 || resolves != 1 {
			t.Fatalf("open attempts=%d resolves=%d, want two opens of one resolution", opens.Load(), resolves)
		}
	})
}

func TestPlexSharedAutoProbeWaitsForStartupFailover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lead := mkv("lead", 20<<20, time.Minute)
		alternate := mkv("alternate", 20<<20, time.Minute)
		probingAlternate := make(chan struct{})
		allowAlternate := make(chan struct{})
		var entered sync.Once
		h := newBubbleHarness(t, []*fakeRelease{lead, alternate}, []string{lead.ID, alternate.ID}, withNativeProbe(func(ctx context.Context, src core.MediaSource) (*core.MediaInfo, error) {
			info := &core.MediaInfo{Container: "mkv", Duration: time.Minute, Size: src.Size(), Streams: []core.StreamInfo{
				{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080},
				{Index: 1, Type: "audio", Codec: "eac3", Channels: 6, Language: "eng"},
			}}
			if src.ReleaseID() == alternate.ID {
				entered.Do(func() { close(probingAlternate) })
				select {
				case <-allowAlternate:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				info.Streams[1].Language = "jpn"
				info.Streams = append(info.Streams, core.StreamInfo{Index: 2, Type: "subtitle", Codec: "subrip", Language: "eng"})
			}
			return info, nil
		}, nil))
		unblock := sync.OnceFunc(func() { close(allowAlternate) })
		defer unblock()
		h.m.deps.FetchNZB = func(_ context.Context, rel core.Release) ([]byte, error) {
			return []byte("nzb-" + rel.ID), nil
		}
		caps := defaultCaps("shield")
		caps.Protocol, caps.Product = "plex", "Plex for Android (TV)"
		id := identity{userID: owner.ID, clientID: caps.ClientID, key: movieKey}
		ctx, cancel := context.WithTimeout(core.WithQueuePlayProbe(core.WithExplicitPlay(t.Context())), 8*time.Second+playHandoffWait)
		defer cancel()
		if err := h.m.ProbePlexPlayHeaders(ctx, owner, movieKey, caps, "", true); err != nil {
			t.Fatalf("initial queue probe: %v", err)
		}
		h.m.mu.Lock()
		entry := h.m.warm[id]
		h.m.mu.Unlock()
		if entry == nil {
			t.Fatal("initial queue probe left no warm entry")
		}
		<-entry.finished
		// The probe was valid when issued, but Play can no longer open its file.
		h.engine.mu.Lock()
		lead.OpenErr = core.ErrArticleMissing
		h.engine.mu.Unlock()
		prepared := make(chan error, 1)
		go func() {
			_, err := h.m.Prepare(core.WithExplicitPlay(t.Context()), owner, movieKey, caps)
			prepared <- err
		}()
		select {
		case <-probingAlternate:
		case err := <-prepared:
			t.Fatalf("Prepare finished before probing the alternate: %v", err)
		}
		if _, release, ok := h.m.WarmProbeRelease(owner, caps, movieKey); !ok || release != lead.ID {
			t.Fatalf("retained warm release = %q, ready = %t, want %q", release, ok, lead.ID)
		}
		short, cancelShort := context.WithTimeout(ctx, time.Second)
		defer cancelShort()
		if err := h.m.ProbePlexPlayHeaders(short, owner, movieKey, caps, "", false); !errors.Is(err, core.ErrPrepareSlow) {
			t.Fatalf("bounded queue read with replacement still pending = %v, want ErrPrepareSlow", err)
		}
		joined := make(chan error, 1)
		go func() { joined <- h.m.ProbePlexPlayHeaders(ctx, owner, movieKey, caps, "", false) }()
		synctest.Wait()
		select {
		case err := <-joined:
			t.Fatalf("queue read finished before the replacement probe: %v", err)
		default:
		}
		unblock()
		if err := <-joined; err != nil {
			t.Fatalf("queue read after replacement probe: %v", err)
		}
		if err := <-prepared; err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		ps, ok := h.m.SessionFor(owner.ID, caps.ClientID, movieKey)
		if !ok || ps.Resolution == nil || ps.Resolution.Release.ID != alternate.ID {
			t.Fatalf("published session = %+v, want %q", ps, alternate.ID)
		}
		if tracks := ps.Info.Streams; ps.Info.Estimated || len(tracks) != 3 || tracks[1].Language != "jpn" || tracks[2].Type != "subtitle" || tracks[2].Language != "eng" {
			t.Fatalf("replacement tracks = %+v, want Japanese audio and English subtitles", tracks)
		}
	})
}

func TestPlexQueueTimeoutKeepsSelectedSourceForPlay(t *testing.T) {
	for _, timing := range []string{"join ongoing check", "reuse completed check"} {
		t.Run(timing, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newBubbleHarness(t, []*fakeRelease{mkv("selected", 20<<20, time.Minute)}, []string{"selected"})
				checked := make(chan struct{})
				finish := make(chan struct{})
				closeFinish := sync.OnceFunc(func() { close(finish) })
				defer closeFinish()
				h.m.deps.AugmentMedia = func(ctx context.Context, _ *core.Title, _ *core.User, _ *core.Resolution, _ core.MediaSource, _ *core.MediaInfo) {
					if !core.PlexTapPreparation(ctx) {
						return
					}
					close(checked)
					select {
					case <-finish:
					case <-ctx.Done():
					}
				}
				caps := defaultCaps("shield")
				caps.Protocol, caps.Product = "plex", "Plex for Android (TV)"
				play := core.WithExplicitPlay(t.Context())
				started := time.Now()
				queue, cancel := context.WithTimeout(core.WithQueuePlayProbe(play), core.SelectedSourcePreparationTimeout)
				defer cancel()
				queueDone := make(chan error, 1)
				go func() { queueDone <- h.m.ProbePlexPlayHeaders(queue, owner, movieKey, caps, "", true) }()
				select {
				case <-checked:
				case err := <-queueDone:
					t.Fatalf("queue returned before the selected source was checked: %v", err)
				}
				if err := <-queueDone; !errors.Is(err, context.DeadlineExceeded) || time.Since(started) != core.SelectedSourcePreparationTimeout {
					t.Fatalf("queue wait = %s, %v", time.Since(started), err)
				}
				synctest.Wait()
				if !h.m.HasActivePrepare(owner, movieKey, caps) {
					t.Fatal("the selected source was abandoned when the queue stopped waiting")
				}
				if timing == "reuse completed check" {
					time.Sleep(250 * time.Millisecond)
					closeFinish()
					synctest.Wait()
					if _, release, ok := h.m.WarmProbeRelease(owner, caps, movieKey); !ok || release != "selected" {
						t.Fatalf("published probe = %q, %t", release, ok)
					}
				} else {
					go func() {
						time.Sleep(250 * time.Millisecond)
						closeFinish()
					}()
				}
				ps, err := h.m.Prepare(play, owner, movieKey, caps)
				if err != nil {
					t.Fatalf("decision after queue timeout: %v", err)
				}
				if ps.Resolution.Release.ID != "selected" || ps.Info.Estimated {
					t.Fatalf("decision did not adopt the checked source: %+v", ps)
				}
				if resolves, probes := counts(h); resolves != 1 || probes != 1 {
					t.Fatalf("queue and decision used %d resolves and %d probes, want one each", resolves, probes)
				}
				h.m.Stop(ps.ID)
			})
		})
	}
}

func TestProbeMetadataWaitsUntilCallerDeadline(t *testing.T) {
	for _, tc := range []struct {
		name    string
		probeAt time.Duration
	}{
		{"probe-at-1s", time.Second},
		// Past the 1.5 s default a caller deadline still owns the wait.
		{"probe-at-2s", 2 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				h, _, release := gatedProbeHarness(t)
				h.serveInBubble()
				caps := defaultCaps("android")
				budgets := captureWarmProbeBudget(h, nil)
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancel()
				done := make(chan error, 1)
				go func() { done <- h.m.ProbeMetadata(ctx, owner, movieKey, caps) }()
				if budget := waitWarmProbeBudget(t, budgets, done); budget <= tc.probeAt {
					t.Fatalf("caller wait budget = %s, must allow probe at %s", budget, tc.probeAt)
				}
				release()
				select {
				case err := <-done:
					if err != nil {
						t.Fatalf("probe landing inside the deadline returned %v", err)
					}
				case <-ctx.Done():
					t.Fatal("probe did not complete inside the caller deadline")
				}
				if info, ok := h.m.WarmProbeInfo(owner, caps, movieKey); !ok || info.Estimated || len(info.Streams) == 0 {
					t.Fatalf("probed tracks not adopted: ok=%v info=%+v", ok, info)
				}
			})
		})
	}
}

// controlledProbeDeadline reports a caller deadline and lets the test expire
// it independently of wall time.
type controlledProbeDeadline struct {
	context.Context
	deadline time.Time
}

func (c controlledProbeDeadline) Deadline() (time.Time, bool) { return c.deadline, true }

func (c controlledProbeDeadline) Err() error {
	if c.Context.Err() != nil {
		return context.DeadlineExceeded
	}
	return nil
}

// gatedProbeHarness lets the caller return while the service-owned resolver
// is still blocked. Cleanup also releases the gate on a failed assertion.
func gatedProbeHarness(t *testing.T) (*harness, <-chan struct{}, func()) {
	t.Helper()
	h := newHarness(t, []*fakeRelease{mkv("r1", 2<<30, 90*time.Minute)}, []string{"r1"}, withPlaybackDB)
	gate := make(chan struct{})
	entered := make(chan struct{}, 1)
	h.m.deps.Resolver = &playProbeGatingResolver{Resolver: h.resolver, gate: gate, entered: entered}
	release := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(release)
	return h, entered, release
}

func captureWarmProbeBudget(h *harness, expiry <-chan time.Time) <-chan time.Duration {
	budgets := make(chan time.Duration, 1)
	h.m.warmProbeTimer = func(budget time.Duration) (<-chan time.Time, func()) {
		budgets <- budget
		return expiry, func() {}
	}
	return budgets
}

func waitWarmProbeBudget(t *testing.T, budgets <-chan time.Duration, done <-chan error) time.Duration {
	t.Helper()
	select {
	case budget := <-budgets:
		return budget
	case err := <-done:
		t.Fatalf("metadata wait ended before arming the timer: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("metadata wait did not arm the timer")
	}
	return 0
}

func waitProbeSignal(t *testing.T, signal <-chan struct{}, done <-chan error) {
	t.Helper()
	select {
	case <-signal:
	case err := <-done:
		t.Fatalf("metadata wait ended before reaching its gate: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("metadata wait did not reach its gate")
	}
}

func TestProbeMetadataDeadlineEndsWaitAsSlowAndKeepsWarmup(t *testing.T) {
	t.Parallel()
	h, _, release := gatedProbeHarness(t)
	caps := defaultCaps("android")
	waiting := make(chan struct{})
	h.m.warmProbeTimer = func(time.Duration) (<-chan time.Time, func()) {
		close(waiting)
		return nil, func() {}
	}
	base, expire := context.WithCancel(t.Context())
	defer expire()
	ctx := controlledProbeDeadline{Context: base, deadline: time.Now().Add(time.Hour)}
	done := make(chan error, 1)
	go func() { done <- h.m.ProbeMetadata(ctx, owner, movieKey, caps) }()
	waitProbeSignal(t, waiting, done)
	expire()
	err := <-done
	if !errors.Is(err, core.ErrPrepareSlow) {
		t.Fatalf("deadline before probe completion returned %v, want ErrPrepareSlow", err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline end leaked as %v", err)
	}
	// The warm-up is not cancelled: it completes and later reads adopt it.
	release()
	waitWarm(t, h, owner.ID, caps.ClientID, movieKey)
	if info, ok := h.m.WarmProbeInfo(owner, caps, movieKey); !ok || info.Estimated || len(info.Streams) == 0 {
		t.Fatalf("warm-up not adopted after the caller gave up: ok=%v info=%+v", ok, info)
	}
	if r, p := counts(h); r != 1 || p != 1 {
		t.Fatalf("warm-up repeated: %d resolves, %d probes", r, p)
	}
}

func TestProbeMetadataPastDeadlineStillSchedulesWarmup(t *testing.T) {
	t.Parallel()
	h, _, release := gatedProbeHarness(t)
	caps := defaultCaps("android")
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Millisecond))
	defer cancel()
	err := h.m.ProbeMetadata(ctx, owner, movieKey, caps)
	if !errors.Is(err, core.ErrPrepareSlow) {
		t.Fatalf("past deadline returned %v, want ErrPrepareSlow", err)
	}
	// The warm-up is scheduled even though no wait remained.
	release()
	waitWarm(t, h, owner.ID, caps.ClientID, movieKey)
	if info, ok := h.m.WarmProbeInfo(owner, caps, movieKey); !ok || info.Estimated || len(info.Streams) == 0 {
		t.Fatalf("warm-up not scheduled for a past deadline: ok=%v info=%+v", ok, info)
	}
	if r, p := counts(h); r != 1 || p != 1 {
		t.Fatalf("past deadline: %d resolves, %d probes, want 1/1", r, p)
	}
}

func TestProbeMetadataWithoutDeadlineKeepsDefaultWait(t *testing.T) {
	t.Parallel()
	h, _, release := gatedProbeHarness(t)
	caps := defaultCaps("desktop")
	expire := make(chan time.Time)
	budgets := captureWarmProbeBudget(h, expire)
	done := make(chan error, 1)
	go func() { done <- h.m.ProbeMetadata(context.Background(), owner, movieKey, caps) }()
	if budget := waitWarmProbeBudget(t, budgets, done); budget != defaultProbeMetadataWait {
		t.Fatalf("wait without caller deadline = %s, want default %s", budget, defaultProbeMetadataWait)
	}
	close(expire)
	if err := <-done; !errors.Is(err, core.ErrPrepareSlow) {
		t.Fatalf("probe still pending at default wait returned %v, want ErrPrepareSlow", err)
	}
	release()
	waitWarm(t, h, owner.ID, caps.ClientID, movieKey)
	if _, ok := h.m.WarmProbeInfo(owner, caps, movieKey); !ok {
		t.Fatal("warm-up not adopted after the default wait ended")
	}
}

func TestProbeMetadataCancellationReturnsContextError(t *testing.T) {
	t.Parallel()
	h, entered, release := gatedProbeHarness(t)
	caps := defaultCaps("android")
	deadline, stop := context.WithTimeout(t.Context(), 3*time.Second)
	defer stop()
	ctx, cancel := context.WithCancel(deadline)
	defer cancel()
	h.m.warmProbeTimer = func(time.Duration) (<-chan time.Time, func()) { return nil, func() {} }
	done := make(chan error, 1)
	go func() { done <- h.m.ProbeMetadata(ctx, owner, movieKey, caps) }()
	waitProbeSignal(t, entered, done)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled wait returned %v, want context.Canceled", err)
		}
	case <-deadline.Done():
		t.Fatal("metadata wait did not return after cancellation")
	}
	// Cancelling the caller does not cancel the warm-up.
	release()
	waitWarm(t, h, owner.ID, caps.ClientID, movieKey)
	if _, ok := h.m.WarmProbeInfo(owner, caps, movieKey); !ok {
		t.Fatal("warm-up lost after the caller cancelled")
	}
}

func TestProbeMetadataDisabledWarmupDoesNoSourceIOUnderDeadline(t *testing.T) {
	for _, mode := range []string{"detail-off", "speculation-off", "cache-off"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			h := slowProbeHarness(t, time.Second)
			cfg := h.m.config()
			switch mode {
			case "detail-off":
				cfg.Cache.DetailWarmup = "off"
			case "speculation-off":
				cfg.Cache.DisableSpeculation = true
			case "cache-off":
				cfg.Cache.Mode = "off"
			}
			h.m.SetConfig(cfg)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if err := h.m.ProbeMetadata(ctx, owner, movieKey, defaultCaps("android")); !errors.Is(err, core.ErrPrepareSlow) {
				t.Fatalf("disabled warm-up returned %v, want ErrPrepareSlow", err)
			}
			if r, p := counts(h); r != 0 || p != 0 {
				t.Fatalf("disabled warm-up resolved/probed: %d/%d", r, p)
			}
		})
	}
}

func TestPlayProbeMetadataWaitCap(t *testing.T) {
	t.Parallel()
	// Browsing ProbeMetadata remains capped at 4 s.
	longCtx, cancelLong := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelLong()
	if got := probeMetadataWait(longCtx); got != maxProbeMetadataWait {
		t.Fatalf("browsing probeMetadataWait(30s) = %s, want %s", got, maxProbeMetadataWait)
	}
	// A play-intent read never holds a client longer than a browsing probe;
	// while the source is still being searched it waits less still.
	if maxPlayProbeMetadataWait > maxProbeMetadataWait || playProbeSearchWait >= maxPlayProbeMetadataWait {
		t.Fatalf("play-intent waits %s / search %s exceed the browsing cap %s", maxPlayProbeMetadataWait, playProbeSearchWait, maxProbeMetadataWait)
	}
	if got := playProbeMetadataWait(longCtx); got != maxPlayProbeMetadataWait {
		t.Fatalf("playProbeMetadataWait(30s) = %s, want %s", got, maxPlayProbeMetadataWait)
	}
	if got := playProbeMetadataWait(context.Background()); got != maxPlayProbeMetadataWait {
		t.Fatalf("playProbeMetadataWait(background) = %s, want %s", got, maxPlayProbeMetadataWait)
	}
	shortCtx, cancelShort := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelShort()
	if got := playProbeMetadataWait(shortCtx); got <= 0 || got > 2*time.Second {
		t.Fatalf("playProbeMetadataWait(2s) = %s, want in (0, 2s]", got)
	}
}

type playProbeGatingResolver struct {
	core.Resolver
	rejectSpec bool
	gate       <-chan struct{}
	entered    chan struct{}
	lastSpec   bool
	lastPurp   string
}

func (r *playProbeGatingResolver) Resolve(ctx context.Context, req core.ResolveRequest) (*core.Resolution, error) {
	spec := core.IsSpeculative(ctx) || core.SpeculativeIndexerWork(ctx)
	if r.rejectSpec && spec {
		return nil, core.ErrForegroundOnly
	}
	if r.entered != nil {
		select {
		case r.entered <- struct{}{}:
		default:
		}
	}
	if r.gate != nil {
		select {
		case <-r.gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	r.lastSpec = core.IsSpeculative(ctx)
	r.lastPurp = core.IndexerPurpose(ctx)
	return r.Resolver.Resolve(ctx, req)
}

func TestProbePlayMetadataIgnoresLocalResponseWarmMissAndSpeculationOff(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newBubbleHarness(t, []*fakeRelease{mkv("r1", 2<<30, 90*time.Minute)}, []string{"r1"}, withPlaybackDB)
		caps := defaultCaps("plezy-tv")
		id := identity{userID: owner.ID, clientID: caps.ClientID, key: movieKey, surface: h.m.playbackSurface(string(caps.Protocol))}

		// Populate a warmMiss from a failed speculative detail warm-up.
		gating := &playProbeGatingResolver{Resolver: h.resolver, rejectSpec: true}
		h.m.deps.Resolver = gating
		if !h.m.Prewarm(context.Background(), owner, movieKey, caps, core.PrewarmOptions{Reason: core.PrewarmDetail, PlayIntent: true}) {
			t.Fatal("initial speculative prewarm skipped")
		}
		waitWarmGone(t, h, id)

		// Turn off speculation/detail warm-up and pass LocalResponse, matching a
		// detail handler with warm-ups disabled and a cached negative.
		cfg := h.m.config()
		cfg.Cache.DisableSpeculation = true
		cfg.Cache.DetailWarmup = "off"
		h.m.SetConfig(cfg)

		ctx, cancel := context.WithTimeout(core.WithLocalResponse(context.Background()), 12*time.Second)
		defer cancel()
		if err := h.m.ProbePlayMetadata(ctx, owner, movieKey, caps); err != nil {
			t.Fatalf("ProbePlayMetadata failed: %v", err)
		}
		if gating.lastSpec || gating.lastPurp != core.IndexerPurposePlayback {
			t.Fatalf("play probe ran with speculative=%v purpose=%q, want false/%q", gating.lastSpec, gating.lastPurp, core.IndexerPurposePlayback)
		}
		if info, ok := h.m.WarmProbeInfo(owner, caps, movieKey); !ok || info.Estimated || len(info.Streams) == 0 {
			t.Fatalf("WarmProbeInfo missing probed streams: ok=%v info=%+v", ok, info)
		}
		// The following Prepare must adopt the same warm entry without re-resolving or re-probing.
		if _, err := h.m.Prepare(context.Background(), owner, movieKey, caps); err != nil {
			t.Fatalf("Prepare after ProbePlayMetadata: %v", err)
		}
		if r, p := counts(h); r != 1 || p != 1 {
			t.Fatalf("Prepare repeated work after ProbePlayMetadata: resolves=%d probes=%d", r, p)
		}
	})
}

func TestProbePlayMetadataJoinsInFlightAndRetriesSpeculativeFailure(t *testing.T) {
	t.Run("joins-and-promotes-inflight", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			h := newBubbleHarness(t, []*fakeRelease{mkv("r1", 2<<30, 90*time.Minute)}, []string{"r1"}, withPlaybackDB)
			gate := make(chan struct{})
			entered := make(chan struct{}, 1)
			gating := &playProbeGatingResolver{Resolver: h.resolver, gate: gate, entered: entered}
			h.m.deps.Resolver = gating
			caps := defaultCaps("plezy-join")

			if !h.m.Prewarm(context.Background(), owner, movieKey, caps, core.PrewarmOptions{Reason: core.PrewarmDetail, PlayIntent: true}) {
				t.Fatal("speculative prewarm skipped")
			}
			<-entered

			done := make(chan error, 1)
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
				defer cancel()
				done <- h.m.ProbePlayMetadata(ctx, owner, movieKey, caps)
			}()

			// Wait until ProbePlayMetadata promotes the in-flight entry before releasing Resolve.
			id := identity{userID: owner.ID, clientID: caps.ClientID, key: movieKey, surface: h.m.playbackSurface(string(caps.Protocol))}
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				h.m.mu.Lock()
				e := h.m.warm[id]
				h.m.mu.Unlock()
				if e != nil && e.isPromoted() {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			close(gate)

			if err := <-done; err != nil {
				t.Fatalf("ProbePlayMetadata join failed: %v", err)
			}
			if r, p := counts(h); r != 1 || p != 1 {
				t.Fatalf("joined flight repeated work: resolves=%d probes=%d", r, p)
			}
		})
	})

	t.Run("retries-after-speculative-failure", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			h := newBubbleHarness(t, []*fakeRelease{mkv("r1", 2<<30, 90*time.Minute)}, []string{"r1"}, withPlaybackDB)
			specGate := make(chan struct{})
			specEntered := make(chan struct{}, 1)
			// First resolve (speculative) blocks until Play joins, then fails;
			// the foreground retry must run and succeed.
			h.m.deps.Resolver = &playProbeFuncResolver{
				Resolver: h.resolver,
				fn: func(ctx context.Context, req core.ResolveRequest) (*core.Resolution, error) {
					if core.IndexerPurpose(ctx) == core.IndexerPurposeWarmup {
						select {
						case specEntered <- struct{}{}:
						default:
						}
						<-specGate
						return nil, core.ErrForegroundOnly
					}
					return h.resolver.Resolve(ctx, req)
				},
			}
			caps := defaultCaps("plezy-retry")

			if !h.m.Prewarm(context.Background(), owner, movieKey, caps, core.PrewarmOptions{Reason: core.PrewarmDetail, PlayIntent: true}) {
				t.Fatal("speculative prewarm skipped")
			}
			<-specEntered

			done := make(chan error, 1)
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
				defer cancel()
				done <- h.m.ProbePlayMetadata(ctx, owner, movieKey, caps)
			}()

			id := identity{userID: owner.ID, clientID: caps.ClientID, key: movieKey, surface: h.m.playbackSurface(string(caps.Protocol))}
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				h.m.mu.Lock()
				e := h.m.warm[id]
				h.m.mu.Unlock()
				if e != nil && e.isPromoted() {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			close(specGate)

			if err := <-done; err != nil {
				t.Fatalf("ProbePlayMetadata retry failed: %v", err)
			}
			if info, ok := h.m.WarmProbeInfo(owner, caps, movieKey); !ok || info.Estimated || len(info.Streams) == 0 {
				t.Fatalf("retry did not publish probed tracks: ok=%v info=%+v", ok, info)
			}
		})
	})
}

type playProbeFuncResolver struct {
	core.Resolver
	fn func(context.Context, core.ResolveRequest) (*core.Resolution, error)
}

func (r *playProbeFuncResolver) Resolve(ctx context.Context, req core.ResolveRequest) (*core.Resolution, error) {
	return r.fn(ctx, req)
}

func TestProbePlayMetadataCancellationKeepsFlight(t *testing.T) {
	t.Parallel()
	h, entered, release := gatedProbeHarness(t)
	caps := defaultCaps("plezy-cancel")

	cctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- h.m.ProbePlayMetadata(cctx, owner, movieKey, caps)
	}()
	<-entered
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ProbePlayMetadata returned %v, want context.Canceled", err)
	}
	release()
	waitWarm(t, h, owner.ID, caps.ClientID, movieKey)
	if _, ok := h.m.WarmProbeInfo(owner, caps, movieKey); !ok {
		t.Fatal("shared flight lost after caller cancelled")
	}
}

type warmJoinContext struct {
	context.Context
	onWait func()
}

func (c warmJoinContext) Done() <-chan struct{} {
	c.onWait()
	return c.Context.Done()
}

func TestTakeWarmResolutionAdoptsPlayProbeForClientlessStream(t *testing.T) {
	t.Parallel()
	h, entered, release := gatedProbeHarness(t)
	plezyCaps := defaultCaps("plezy-tv")

	// Metadata re-ask starts the shared playProbe flight and then gives up its wait.
	cctx, cancel := context.WithCancel(context.Background())
	metaDone := make(chan error, 1)
	go func() {
		metaDone <- h.m.ProbePlayMetadata(cctx, owner, movieKey, plezyCaps)
	}()
	<-entered
	cancel()
	if err := <-metaDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ProbePlayMetadata returned %v, want context.Canceled", err)
	}

	// Clientless libmpv file.mkv arrives under a synthetic native-* device ID
	// while the flight is still resolving and must join and adopt it directly.
	nativeCaps := defaultCaps("native-deadbeef")
	nativeID := identity{
		userID:   owner.ID,
		clientID: nativeCaps.ClientID,
		key:      movieKey,
		surface:  h.m.playbackSurface(string(nativeCaps.Protocol)),
	}
	profile := h.m.selectProfile(nativeCaps, owner, movieKey)
	takeDone := make(chan *warmEntry, 1)
	joining := make(chan struct{})
	ctx := warmJoinContext{Context: t.Context(), onWait: sync.OnceFunc(func() { close(joining) })}
	go func() {
		takeDone <- h.m.takeWarmResolution(ctx, nativeID, profile, nativeCaps, "", "", nil)
	}()
	select {
	case <-joining:
	case entry := <-takeDone:
		t.Fatalf("clientless stream returned before joining the active flight: %+v", entry)
	case <-time.After(5 * time.Second):
		t.Fatal("clientless stream did not join the active flight")
	}
	release()

	warm := <-takeDone
	if warm == nil || warm.res == nil || warm.probe == nil {
		t.Fatalf("clientless stream did not adopt in-flight playProbe warm entry: %+v", warm)
	}
	if r, p := counts(h); r != 1 || p != 1 {
		t.Fatalf("clientless stream repeated work: resolves=%d probes=%d, want 1/1", r, p)
	}

	// A non-playProbe, non-promoted warm entry stays scoped to its own clientID.
	h2 := newHarness(t, []*fakeRelease{mkv("r1", 2<<30, 90*time.Minute)}, []string{"r1"}, withPlaybackDB)
	otherCaps := defaultCaps("other-client")
	if !h2.m.Prewarm(context.Background(), owner, movieKey, otherCaps, core.PrewarmOptions{Reason: core.PrewarmDetail}) {
		t.Fatal("speculative prewarm did not start")
	}
	waitWarm(t, h2, owner.ID, otherCaps.ClientID, movieKey)
	otherNative := defaultCaps("native-other")
	otherNativeID := identity{
		userID:   owner.ID,
		clientID: otherNative.ClientID,
		key:      movieKey,
		surface:  h2.m.playbackSurface(string(otherNative.Protocol)),
	}
	if got := h2.m.takeWarmResolution(context.Background(), otherNativeID, h2.m.selectProfile(otherNative, owner, movieKey), otherNative, "", "", nil); got != nil {
		t.Fatalf("non-playProbe speculative entry cross-adopted by another clientID: %+v", got)
	}
}

func TestProbePlayMetadataJoinsActivePrepareFlight(t *testing.T) {
	t.Parallel()
	h, entered, release := gatedProbeHarness(t)
	caps := defaultCaps("plex-linux-758")

	prepDone := make(chan error, 1)
	go func() {
		_, err := h.m.Prepare(context.Background(), owner, movieKey, caps)
		prepDone <- err
	}()
	<-entered
	if !h.m.HasActivePrepare(owner, movieKey, caps) {
		t.Fatal("HasActivePrepare = false while Prepare flight is active")
	}

	// Cancelling a metadata waiter must not cancel the live Prepare flight.
	cctx, cancel := context.WithCancel(context.Background())
	cancelDone := make(chan error, 1)
	go func() {
		cancelDone <- h.m.ProbePlayMetadata(cctx, owner, movieKey, caps)
	}()
	cancel()
	if err := <-cancelDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ProbePlayMetadata returned %v, want context.Canceled", err)
	}

	// Another metadata waiter joins the in-flight Prepare and succeeds once it lands.
	probeDone := make(chan error, 1)
	go func() {
		probeDone <- h.m.ProbePlayMetadata(context.Background(), owner, movieKey, caps)
	}()
	release()

	if err := <-prepDone; err != nil {
		t.Fatalf("Prepare failed: %v", err)
	}
	if err := <-probeDone; err != nil {
		t.Fatalf("ProbePlayMetadata did not join active Prepare flight: %v", err)
	}
	if h.m.HasActivePrepare(owner, movieKey, caps) {
		t.Fatal("HasActivePrepare = true after Prepare completed")
	}
	if r, p := counts(h); r != 1 || p != 1 {
		t.Fatalf("ProbePlayMetadata repeated work alongside Prepare: resolves=%d probes=%d, want 1/1", r, p)
	}
}

// The first container read can identify video before the track table arrives.
// A queue is a metadata-only warmup, so it must not rely on the seek-index
// or opening-prefetch workers to finish the track list.
func TestPlexQueueCompletesPartialTrackList(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		started, release := make(chan struct{}), make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		rel := mkv("slow-tracks", 20<<20, time.Minute)
		h := newBubbleHarness(t, []*fakeRelease{rel}, []string{rel.ID})
		h.m.deps.Transcoder = trackReadProbeFixture{Transcoder: h.tr, src: &fakeSource{rel: rel}, headerStarted: started}
		h.m.deps.ReadMatroskaTracks = func(ctx context.Context, _ io.ReaderAt, _ int64) []core.StreamInfo {
			if calls.Add(1) == 1 {
				close(started)
			}
			select {
			case <-release:
			case <-ctx.Done():
				return nil
			}
			return []core.StreamInfo{{Index: 0, Type: "video"}, {Index: 1, Type: "audio", Language: "jpn"}, {Index: 2, Type: "subtitle", Codec: "subrip", Language: "eng"}}
		}
		caps := defaultCaps("partial-tv")
		caps.Protocol, caps.Product = "plex", "Plex for Android (TV)"
		ctx, cancel := context.WithTimeout(core.WithQueuePlayProbe(core.WithExplicitPlay(t.Context())), 8*time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- h.m.ProbePlexPlayHeaders(ctx, owner, movieKey, caps, "", true) }()
		select {
		case <-started:
		case err := <-done:
			t.Fatalf("first queue returned before enumerating the tracks: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		short, stop := context.WithTimeout(ctx, 150*time.Millisecond)
		defer stop()
		if err := h.m.ProbePlexPlayHeaders(short, owner, movieKey, caps, "", false); err == nil || short.Err() == nil {
			t.Fatalf("concurrent metadata must wait only to its own deadline: %v", err)
		}
		if _, ok := h.m.WarmProbeInfo(owner, caps, movieKey); ok {
			t.Fatal("partial track list exposed")
		}
		unblock()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		info, id, ok := h.m.WarmProbeRelease(owner, caps, movieKey)
		if !ok || id != "slow-tracks" || info.Estimated || info.StreamListIncomplete || len(info.Streams) != 3 || info.Streams[1].Language != "jpn" || info.Streams[2].Type != "subtitle" || calls.Load() != 1 {
			t.Fatalf("queue result %q after %d probes: %+v", id, calls.Load(), info.Streams)
		}
	})
}

// The player can request metadata after Prepare registered the session but
// before its one existing background track scan has finished.
func TestPlexQueueJoinsAcceptedSessionTrackProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		started, release := make(chan struct{}), make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		h := newBubbleHarness(t, []*fakeRelease{mkv("partial", 20<<20, time.Minute)}, []string{"partial"}, withNativeProbe(func(ctx context.Context, src core.MediaSource) (*core.MediaInfo, error) {
			info := nativeInfo(src)
			switch calls.Add(1) {
			case 1:
				info.StreamListIncomplete = true
			case 2:
				close(started)
				select {
				case <-release:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				info.Streams[1].Language = "jpn"
				info.Streams = append(info.Streams, core.StreamInfo{Index: 2, Type: "subtitle", Codec: "subrip", Language: "eng"})
			default:
				return nil, errors.New("duplicate probe")
			}
			return info, nil
		}, nil))
		caps := defaultCaps("accepted-tv")
		caps.Product, caps.Protocol = "Plex for Android (TV)", "plex"
		ctx, cancel := context.WithTimeout(core.WithQueuePlayProbe(core.WithExplicitPlay(t.Context())), 8*time.Second)
		defer cancel()
		session, err := h.m.Prepare(ctx, owner, movieKey, caps)
		if err != nil || !session.Info.StreamListIncomplete {
			t.Fatalf("expected an accepted partial probe: %v", err)
		}
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		short, stop := context.WithTimeout(ctx, 100*time.Millisecond)
		defer stop()
		if err := h.m.ProbePlexPlayHeaders(short, owner, movieKey, caps, "", false); err == nil || short.Err() == nil {
			t.Fatalf("partial session treated as ready: %v", err)
		}
		go func() { time.Sleep(time.Second); unblock() }()
		if err := h.m.ProbePlexPlayHeaders(ctx, owner, movieKey, caps, "", true); err != nil {
			t.Fatal(err)
		}
		got, ok := h.m.SessionFor(owner.ID, caps.ClientID, movieKey)
		if !ok || got.ID != session.ID || got.Info.StreamListIncomplete || len(got.Info.Streams) != 3 || got.Info.Streams[1].Language != "jpn" || calls.Load() != 2 {
			t.Fatalf("session after completion: %+v probes=%d", got, calls.Load())
		}
	})
}
