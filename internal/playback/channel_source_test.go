package playback

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Tail metadata reads map to duration, but a channel has its own programme
// clock and no HLS swap target. Only that clock may replace its decoder.
func TestChannelTailProbeDoesNotOwnRecovery(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 100_000, 100*time.Second), mkv("B", 100_000, 100*time.Second)}, []string{"A", "B"})
	ps := h.prepare(owner, movieKey, "channel")
	s := h.m.lookup(ps.ID)
	s.caps.BroadcastBitrateKbps = 6000
	g := s.current()
	h.m.backgroundFailover(s, g, 100*time.Second)
	if g.backgroundFailover.Load() || s.current() != g {
		t.Fatal("tail metadata read initiated channel recovery")
	}
}

type deadlineChannelResolver struct {
	core.Resolver
	canceled chan struct{}
}

func (r *deadlineChannelResolver) Resolve(ctx context.Context, _ core.ResolveRequest) (*core.Resolution, error) {
	<-ctx.Done()
	close(r.canceled)
	return nil, ctx.Err()
}
func TestChannelColdAdmission(t *testing.T) {
	t.Run("stored and remembered remux obey internal channel budget", func(t *testing.T) {
		h := newHarness(t, []*fakeRelease{mkv("REMUX", 200_000_000, 100*time.Second)}, []string{"REMUX"})
		ps := h.prepare(owner, movieKey, "ordinary")
		h.m.Stop(ps.ID)
		caps := defaultCaps("channel")
		caps.BroadcastBitrateKbps = 6000
		profile := h.m.selectProfile(caps, owner, movieKey)
		if got := h.m.resumeResolution(context.Background(), owner.ID, movieKey, profile, caps, ""); got != nil {
			t.Fatal("remembered remux bypassed channel budget")
		}
		h.m.resume.freshMu.Lock()
		clear(h.m.resume.live)
		h.m.resume.freshMu.Unlock()
		if got := h.m.resumeResolution(context.Background(), owner.ID, movieKey, profile, caps, ""); got != nil {
			t.Fatal("stored remux bypassed channel budget")
		}
	})
	t.Run("deadline cancels channel flight without player grace", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newBubbleHarness(t, []*fakeRelease{mkv("A", 100_000, 100*time.Second)}, []string{"A"})
			r := &deadlineChannelResolver{Resolver: h.resolver, canceled: make(chan struct{})}
			h.m.deps.Resolver = r
			caps := defaultCaps("cold-source")
			caps.BroadcastBitrateKbps = 6000
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			if _, err := h.m.PrepareChannel(ctx, owner, movieKey, caps, "broadcast-cold-source"); err == nil || !strings.Contains(err.Error(), "deadline") {
				t.Fatalf("prepare err=%v", err)
			}
			select {
			case <-r.canceled:
			case <-time.After(time.Second):
				t.Fatal("channel flight survived deadline under player grace")
			}
		})
	})
}

type channelPreloadTestTranscoder struct{ *fakeTranscoder }

func (tr channelPreloadTestTranscoder) Probe(ctx context.Context, input string) (*core.MediaInfo, error) {
	info, err := tr.fakeTranscoder.Probe(ctx, input)
	if err == nil {
		if v := info.Video(); v != nil {
			v.Width = v.Height * 16 / 9
		}
	}
	return info, err
}

func TestPreloadedChannelUsesNormalOpenAndKeepsColdSource(t *testing.T) {
	const group = "broadcast-channel-source-test"
	duration := 90 * time.Minute
	ordinary := mkv("small", 1_000_000_000, duration)
	ordinary.Height = 720
	hdr := mkv("mislabeled", 7_500_000_000, duration)
	hdr.HDR, hdr.Height, hdr.Codec = true, 2160, "hevc"
	heavy := mkv("full", 8_000_000_000, duration)
	h := newHarness(t, []*fakeRelease{ordinary, hdr, heavy}, []string{hdr.ID, heavy.ID, ordinary.ID})
	h.m.deps.Transcoder = channelPreloadTestTranscoder{h.tr}
	caps := defaultCaps("same-channel-input")
	caps.BroadcastBitrateKbps = 3000
	caps.MaxBitrateKbps = 3000
	cold, err := h.m.PrepareChannel(t.Context(), owner, movieKey, caps, group)
	if err != nil || cold.SourceReleaseID() != ordinary.ID {
		t.Fatalf("ordinary cold source: %v, %v", cold, err)
	}
	defer h.m.Stop(cold.ID)
	h.m.waitResumeSaves()
	caps.BroadcastPreloadSource = true
	preloaded, err := h.m.PrepareChannel(t.Context(), owner, movieKey, caps, group)
	if err != nil || preloaded.SourceReleaseID() != heavy.ID || preloaded.ID == cold.ID {
		t.Fatalf("expected the full SDR copy after rejecting the mislabeled HDR file: %v, %v", preloaded, err)
	}
	defer h.m.Stop(preloaded.ID)
	caps.BroadcastSourceMaxHeight = 2160
	uhd, err := h.m.PrepareChannel(t.Context(), owner, movieKey, caps, group)
	if err != nil || uhd.SourceReleaseID() != hdr.ID || uhd.ID == preloaded.ID ||
		uhd.Info.Video() == nil || uhd.Info.Video().ColorTransfer != "smpte2084" || uhd.Info.Video().Height != 2160 {
		t.Fatalf("the qualified UHD preload did not independently open the probed HDR source: %v, %v", uhd, err)
	}
	defer h.m.Stop(uhd.ID)
	if stillCold, ok := h.m.Session(cold.ID); !ok || stillCold.SourceReleaseID() != ordinary.ID {
		t.Fatal("next-programme preparation displaced the ordinary source")
	}
	h.m.Stop(preloaded.ID)
	h.m.Stop(uhd.ID)
	caps.BroadcastPreloadSource = false
	preparedAgain, err := h.m.PrepareChannel(t.Context(), owner, movieKey, caps, group)
	if err != nil || preparedAgain.ID != cold.ID || preparedAgain.SourceReleaseID() != ordinary.ID {
		t.Fatalf("ordinary recovery reused an early source: %v, %v", preparedAgain, err)
	}
}

// A file larger than its listing is refused with the limit it needs, and opens
// with that one.
func TestChannelLearnsTheRealSizeOfACopy(t *testing.T) {
	file := mkv("larger", 4_000_000_000, 90*time.Minute)
	h := newHarness(t, []*fakeRelease{file}, []string{file.ID})
	caps := defaultCaps("channel-input")
	caps.BroadcastBitrateKbps, caps.BroadcastLastResort = 3000, true
	_, err := h.m.PrepareChannel(t.Context(), owner, movieKey, caps, "broadcast-size-test")
	var limit *core.ChannelSourceLimitError
	if !errors.Is(err, core.ErrNotAvailable) || !errors.As(err, &limit) {
		t.Fatalf("a file over the limit: %v", err)
	}
	caps.BroadcastBitrateKbps = limit.NeedsKbps
	ps, err := h.m.PrepareChannel(t.Context(), owner, movieKey, caps, "broadcast-size-test")
	if err != nil {
		t.Fatalf("with the limit it needs, %d: %v", limit.NeedsKbps, err)
	}
	h.m.Stop(ps.ID)
}

type readyUHDTestResolver struct {
	*fakeResolver
}

func (r readyUHDTestResolver) ResolveReadyChannel(ctx context.Context, req core.ResolveRequest) (*core.Resolution, error) {
	if req.Client.BroadcastReadyRelease == "" || req.Client.MaxHeight != 2160 || req.Client.MaxBitrateKbps != 0 {
		return nil, core.ErrNotAvailable
	}
	req.Prefer = req.Client.BroadcastReadyRelease
	return r.Resolve(ctx, req)
}

func TestReadyUHDChannelOpeningRequiresProbedNativePicture(t *testing.T) {
	for _, height := range []int{1080, 2160} {
		t.Run(core.ResolutionLabel(0, height), func(t *testing.T) {
			ordinary := mkv("ordinary", 500_000_000, 90*time.Minute)
			ordinary.Height = 720
			candidate := mkv("selected", 8_000_000_000, 90*time.Minute)
			candidate.Height, candidate.Codec = height, "hevc"
			other := mkv("other-uhd", 8_000_000_000, 90*time.Minute)
			other.Height, other.Codec = 2160, "hevc"
			h := newHarness(t, []*fakeRelease{ordinary, candidate, other}, []string{ordinary.ID, candidate.ID, other.ID})
			h.m.deps.Resolver = readyUHDTestResolver{h.resolver}
			h.m.deps.Transcoder = channelPreloadTestTranscoder{h.tr}
			const group = "broadcast-ready-uhd-test"
			caps := defaultCaps("ordinary-channel-input")
			caps.BroadcastBitrateKbps = 3000
			fallback, err := h.m.PrepareChannel(t.Context(), owner, movieKey, caps, group)
			if err != nil || fallback.SourceReleaseID() != ordinary.ID {
				t.Fatalf("ordinary opening: %v (%v)", fallback, err)
			}
			defer h.m.Stop(fallback.ID)

			caps.ClientID = "ready-uhd-channel-input"
			caps.BroadcastPreloadSource, caps.BroadcastSourceMaxHeight = true, 2160
			caps.BroadcastReadyRelease = candidate.ID
			selected, err := h.m.PrepareChannel(t.Context(), owner, movieKey, caps, group)
			if height == 1080 {
				if err == nil {
					t.Fatalf("upscaled input could open as native 4K: %v", selected)
				}
			} else {
				if err != nil || selected.Info.Video().Height != 2160 || selected.SourceReleaseID() != candidate.ID {
					t.Fatalf("native 4K opening: %v (%v)", selected, err)
				}
				defer h.m.Stop(selected.ID)
				caps.BroadcastReadyRelease = other.ID
				next, err := h.m.PrepareChannel(t.Context(), owner, movieKey, caps, group)
				if err != nil || next.ID == selected.ID || next.SourceReleaseID() != other.ID {
					t.Fatalf("changed ready ID reused the old source: %v (%v)", next, err)
				}
				defer h.m.Stop(next.ID)
			}
			if active, ok := h.m.Session(fallback.ID); !ok || active.SourceReleaseID() != ordinary.ID {
				t.Fatal("ready 4K preparation interrupted the ordinary opening")
			}
		})
	}
}
