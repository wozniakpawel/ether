package playback

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type fixedDecisionTranscoder struct {
	*fakeTranscoder
	decision core.Decision
}

func (f *fixedDecisionTranscoder) Decide(core.MediaInfo, core.ClientCaps, core.DecideOptions) core.Decision {
	return f.decision
}

func TestCanStagedHealthMidPlayMatrix(t *testing.T) {
	baseCtx := context.Background()
	httpCtx := core.WithSourceDecision(baseCtx, core.SourceDecision{
		Options: core.DecideOptions{Protocol: core.ProtocolHTTP, DirectStream: true},
	})
	hlsCtx := core.WithSourceDecision(baseCtx, core.SourceDecision{
		Options: core.DecideOptions{Protocol: core.ProtocolHLS, DirectStream: true},
	})
	dashCtx := core.WithSourceDecision(baseCtx, core.SourceDecision{
		Options: core.DecideOptions{Protocol: core.ProtocolDASH, DirectStream: true},
	})

	httpOnlyProfiles := &core.ClientCapabilityProfiles{
		Transcoding: []core.ClientTranscodeProfile{
			{MediaType: "video", Delivery: "http", Containers: []string{"mkv"}, VideoCodecs: []string{"h264"}},
		},
	}
	hlsProfiles := &core.ClientCapabilityProfiles{
		Transcoding: []core.ClientTranscodeProfile{
			{MediaType: "audio", Delivery: "http", Containers: []string{"aac"}, AudioCodecs: []string{"aac"}},
			{MediaType: "video", Delivery: "hls", Containers: []string{"mp4"}, VideoCodecs: []string{"hevc", "h264"}},
		},
	}

	cases := []struct {
		name string
		ctx  context.Context
		caps core.ClientCaps
		dec  core.Decision
		want bool
	}{
		{
			name: "direct play waits",
			ctx:  baseCtx,
			caps: defaultCaps("c1"),
			dec:  core.Decision{Kind: core.DecisionDirectPlay, VideoCopy: true, Container: "mkv"},
			want: false,
		},
		{
			name: "hls fmp4 remux video copy allows mid-play failover",
			ctx:  baseCtx,
			caps: defaultCaps("c1"),
			dec:  core.Decision{Kind: core.DecisionRemux, VideoCopy: true, Container: transcode.ContainerFMP4},
			want: true,
		},
		{
			name: "hls mpegts remux video copy allows mid-play failover",
			ctx:  baseCtx,
			caps: defaultCaps("c1"),
			dec:  core.Decision{Kind: core.DecisionRemux, VideoCopy: true, Container: transcode.ContainerMPEGTS},
			want: true,
		},
		{
			name: "hls matroska remux via HLSContainers allows mid-play failover",
			ctx:  baseCtx,
			caps: core.ClientCaps{Product: "Plex for Android", HLSContainers: []string{transcode.ContainerMatroska}},
			dec:  core.Decision{Kind: core.DecisionRemux, VideoCopy: true, Container: transcode.ContainerMatroska},
			want: true,
		},
		{
			name: "hls matroska remux via AndroidMatroskaHLS allows mid-play failover",
			ctx:  baseCtx,
			caps: defaultCaps("c1"),
			dec:  core.Decision{Kind: core.DecisionRemux, VideoCopy: true, Container: transcode.ContainerMatroska, AndroidMatroskaHLS: true},
			want: true,
		},
		{
			name: "hls matroska remux via source decision protocol allows mid-play failover",
			ctx:  hlsCtx,
			caps: defaultCaps("c1"),
			dec:  core.Decision{Kind: core.DecisionRemux, VideoCopy: true, Container: transcode.ContainerMatroska},
			want: true,
		},
		{
			name: "dash fmp4 remux allows mid-play failover",
			ctx:  dashCtx,
			caps: defaultCaps("c1"),
			dec:  core.Decision{Kind: core.DecisionRemux, VideoCopy: true, Container: transcode.ContainerFMP4},
			want: true,
		},
		{
			name: "plain matroska remux without hls waits",
			ctx:  baseCtx,
			caps: defaultCaps("c1"),
			dec:  core.Decision{Kind: core.DecisionRemux, VideoCopy: true, Container: transcode.ContainerMatroska},
			want: false,
		},
		{
			name: "progressive http source decision waits even with fmp4",
			ctx:  httpCtx,
			caps: defaultCaps("c1"),
			dec:  core.Decision{Kind: core.DecisionRemux, VideoCopy: true, Container: transcode.ContainerFMP4},
			want: false,
		},
		{
			name: "progressive http caps protocol waits",
			ctx:  baseCtx,
			caps: core.ClientCaps{Protocol: core.ProtocolHTTP},
			dec:  core.Decision{Kind: core.DecisionRemux, VideoCopy: true, Container: transcode.ContainerMPEGTS},
			want: false,
		},
		{
			name: "webdav protocol waits",
			ctx:  baseCtx,
			caps: core.ClientCaps{Protocol: "webdav"},
			dec:  core.Decision{Kind: core.DecisionRemux, VideoCopy: true, Container: transcode.ContainerFMP4},
			want: false,
		},
		{
			name: "dlna protocol waits",
			ctx:  baseCtx,
			caps: core.ClientCaps{Protocol: "dlna"},
			dec:  core.Decision{Kind: core.DecisionRemux, VideoCopy: true, Container: transcode.ContainerMPEGTS},
			want: false,
		},
		{
			name: "static read waits",
			ctx:  baseCtx,
			caps: core.ClientCaps{StaticRead: true},
			dec:  core.Decision{Kind: core.DecisionRemux, VideoCopy: true, Container: transcode.ContainerFMP4},
			want: false,
		},
		{
			name: "download waits",
			ctx:  baseCtx,
			caps: core.ClientCaps{Download: true},
			dec:  core.Decision{Kind: core.DecisionRemux, VideoCopy: true, Container: transcode.ContainerFMP4},
			want: false,
		},
		{
			name: "original download waits",
			ctx:  baseCtx,
			caps: core.ClientCaps{OriginalDownload: true},
			dec:  core.Decision{Kind: core.DecisionRemux, VideoCopy: true, Container: transcode.ContainerFMP4},
			want: false,
		},
		{
			name: "jellyfin http-only video transcode profile waits",
			ctx:  baseCtx,
			caps: core.ClientCaps{Protocol: "jellyfin", Profiles: httpOnlyProfiles},
			dec:  core.Decision{Kind: core.DecisionRemux, VideoCopy: true, Container: transcode.ContainerFMP4},
			want: false,
		},
		{
			name: "jellyfin hls video transcode profile allows mid-play failover",
			ctx:  baseCtx,
			caps: core.ClientCaps{Protocol: "jellyfin", Profiles: hlsProfiles},
			dec:  core.Decision{Kind: core.DecisionRemux, VideoCopy: true, Container: transcode.ContainerFMP4},
			want: true,
		},
		{
			name: "non-segmented mp4 remux waits",
			ctx:  baseCtx,
			caps: defaultCaps("c1"),
			dec:  core.Decision{Kind: core.DecisionRemux, VideoCopy: true, Container: "mp4"},
			want: false,
		},
		{
			name: "hls video transcode allows mid-play failover",
			ctx:  baseCtx,
			caps: defaultCaps("c1"),
			dec:  core.Decision{Kind: core.DecisionTranscode, VideoCopy: false, Container: transcode.ContainerFMP4},
			want: true,
		},
		{
			name: "video transcode with empty container allows mid-play failover",
			ctx:  baseCtx,
			caps: defaultCaps("c1"),
			dec:  core.Decision{Kind: core.DecisionTranscode, VideoCopy: false},
			want: true,
		},
		{
			name: "progressive http video transcode waits",
			ctx:  httpCtx,
			caps: defaultCaps("c1"),
			dec:  core.Decision{Kind: core.DecisionTranscode, VideoCopy: false, Container: transcode.ContainerMatroska},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := canStagedHealthMidPlay(tc.ctx, tc.caps, tc.dec); got != tc.want {
				t.Fatalf("canStagedHealthMidPlay = %v, want %v (dec=%+v)", got, tc.want, tc.dec)
			}
		})
	}
}

func TestStagedHealthGateBehavior(t *testing.T) {
	mediaInfo := core.MediaInfo{
		Container: "mkv",
		Duration:  time.Hour,
		Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "hevc", Height: 2160},
			{Index: 1, Type: "audio", Codec: "eac3", Channels: 6},
		},
	}

	newCase := func(t *testing.T, dec core.Decision, caps core.ClientCaps, started bool) (*Manager, *session, *generation, *core.StagedHealth) {
		t.Helper()
		m := &Manager{
			cfg:  config.Defaults(""),
			deps: Deps{Transcoder: &fixedDecisionTranscoder{decision: dec}},
		}
		check := &core.StagedHealth{}
		if started {
			check.MarkStarted()
		}
		s := &session{caps: caps}
		g := &generation{
			res:  &core.Resolution{StagedHealth: check},
			info: mediaInfo,
		}
		return m, s, g, check
	}

	t.Run("hls remux returns immediately while stage 2 is pending", func(t *testing.T) {
		m, s, g, check := newCase(t,
			core.Decision{Kind: core.DecisionRemux, VideoCopy: true, Container: transcode.ContainerFMP4},
			defaultCaps("appletv"), true)
		defer check.Finish(core.StagedHealthResult{})

		ctx := core.AllowStagedHealth(context.Background())
		done := make(chan error, 1)
		go func() { done <- m.stagedHealthGate(ctx, s, g) }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("stagedHealthGate = %v, want nil", err)
			}
		case <-time.After(time.Second):
			t.Fatal("stagedHealthGate blocked on Stage 2 for HLS remux")
		}
	})

	t.Run("hls video transcode returns immediately while stage 2 is pending", func(t *testing.T) {
		m, s, g, check := newCase(t,
			core.Decision{Kind: core.DecisionTranscode, VideoCopy: false, Container: transcode.ContainerFMP4},
			defaultCaps("web"), true)
		defer check.Finish(core.StagedHealthResult{})

		ctx := core.AllowStagedHealth(context.Background())
		done := make(chan error, 1)
		go func() { done <- m.stagedHealthGate(ctx, s, g) }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("stagedHealthGate = %v, want nil", err)
			}
		case <-time.After(time.Second):
			t.Fatal("stagedHealthGate blocked on Stage 2 for HLS transcode")
		}
	})

	t.Run("hls remux rejects immediately when stage 2 already failed", func(t *testing.T) {
		m, s, g, check := newCase(t,
			core.Decision{Kind: core.DecisionRemux, VideoCopy: true, Container: transcode.ContainerFMP4},
			defaultCaps("appletv"), true)
		check.Finish(core.StagedHealthResult{Err: core.ErrArticleMissing})

		ctx := core.AllowStagedHealth(context.Background())
		err := m.stagedHealthGate(ctx, s, g)
		if !errors.Is(err, core.ErrArticleMissing) {
			t.Fatalf("stagedHealthGate = %v, want ErrArticleMissing", err)
		}
	})

	t.Run("direct play waits for stage 2 verdict", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			m, s, g, check := newCase(t,
				core.Decision{Kind: core.DecisionDirectPlay, VideoCopy: true, Container: "mkv"},
				defaultCaps("infuse"), true)

			ctx := core.AllowStagedHealth(context.Background())
			done := make(chan error, 1)
			go func() { done <- m.stagedHealthGate(ctx, s, g) }()

			synctest.Wait()
			select {
			case err := <-done:
				t.Fatalf("DirectPlay did not wait for Stage 2 (returned %v early)", err)
			default:
			}

			check.Finish(core.StagedHealthResult{Err: core.ErrArticleMissing})
			select {
			case err := <-done:
				if !errors.Is(err, core.ErrArticleMissing) {
					t.Fatalf("stagedHealthGate = %v, want ErrArticleMissing", err)
				}
			case <-time.After(time.Second):
				t.Fatal("stagedHealthGate did not unblock after Stage 2 finished")
			}
		})
	})

	// The delivery is chosen right after the gate. A copy that counted as
	// unchecked went out as a remux although its verdict was there.
	for name, tc := range map[string]struct {
		dec     core.Decision
		verdict error
		pending bool
		want    bool
	}{
		"sound": {dec: core.Decision{Kind: core.DecisionDirectPlay, VideoCopy: true, Container: "mkv"}, want: true},
		"sound before a remux is served": {
			dec: core.Decision{Kind: core.DecisionRemux, VideoCopy: true, Container: transcode.ContainerFMP4}, want: true},
		"no verdict": {dec: core.Decision{Kind: core.DecisionDirectPlay, VideoCopy: true, Container: "mkv"}, verdict: context.DeadlineExceeded},
		"still checking": {
			dec: core.Decision{Kind: core.DecisionRemux, VideoCopy: true, Container: transcode.ContainerFMP4}, pending: true},
	} {
		t.Run("health after the gate: "+name, func(t *testing.T) {
			m, s, g, check := newCase(t, tc.dec, defaultCaps("appletv"), true)
			shared := g.res
			if tc.pending {
				defer check.Finish(core.StagedHealthResult{})
			} else {
				check.Finish(core.StagedHealthResult{Err: tc.verdict})
			}
			if err := m.stagedHealthGate(core.AllowStagedHealth(t.Context()), s, g); err != nil {
				t.Fatal(err)
			}
			if g.res.HealthVerified != tc.want || shared.HealthVerified {
				t.Fatalf("verified %v (the shared resolution: %v), want %v", g.res.HealthVerified, shared.HealthVerified, tc.want)
			}
		})
	}

	t.Run("progressive http remux waits for stage 2 verdict", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			m, s, g, check := newCase(t,
				core.Decision{Kind: core.DecisionRemux, VideoCopy: true, Container: transcode.ContainerMatroska},
				defaultCaps("plex-mac"), true)

			ctx := core.AllowStagedHealth(core.WithSourceDecision(context.Background(), core.SourceDecision{
				Options: core.DecideOptions{Protocol: core.ProtocolHTTP, DirectStream: true},
			}))
			done := make(chan error, 1)
			go func() { done <- m.stagedHealthGate(ctx, s, g) }()

			synctest.Wait()
			select {
			case err := <-done:
				t.Fatalf("progressive HTTP remux did not wait for Stage 2 (returned %v early)", err)
			default:
			}

			check.Finish(core.StagedHealthResult{})
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("stagedHealthGate = %v, want nil", err)
				}
			case <-time.After(time.Second):
				t.Fatal("stagedHealthGate did not unblock after Stage 2 finished")
			}
		})
	})

	t.Run("hls remux without AllowStagedHealth still waits", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			m, s, g, check := newCase(t,
				core.Decision{Kind: core.DecisionRemux, VideoCopy: true, Container: transcode.ContainerFMP4},
				defaultCaps("appletv"), true)

			done := make(chan error, 1)
			go func() { done <- m.stagedHealthGate(context.Background(), s, g) }()

			synctest.Wait()
			select {
			case err := <-done:
				t.Fatalf("stagedHealthGate did not wait when AllowStagedHealth absent (returned %v)", err)
			default:
			}

			check.Finish(core.StagedHealthResult{})
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("stagedHealthGate = %v, want nil", err)
				}
			case <-time.After(time.Second):
				t.Fatal("stagedHealthGate did not unblock after Stage 2 finished")
			}
		})
	})

	t.Run("unstarted staged health returns nil immediately", func(t *testing.T) {
		m, s, g, _ := newCase(t,
			core.Decision{Kind: core.DecisionDirectPlay, VideoCopy: true, Container: "mkv"},
			defaultCaps("infuse"), false)

		if err := m.stagedHealthGate(core.AllowStagedHealth(context.Background()), s, g); err != nil {
			t.Fatalf("stagedHealthGate(unstarted) = %v, want nil", err)
		}
	})
}
