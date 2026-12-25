package playback

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/sessions"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type copySelectionTranscoder struct {
	realDecideTranscoder
	occupiedVideoSlots int
	toneMapsOnCard     bool
}

func (t copySelectionTranscoder) ToneMapsOnProcessor(core.MediaInfo, core.Decision) bool {
	return !t.toneMapsOnCard
}

func (t copySelectionTranscoder) VideoEncoderBusy(string) bool { return t.occupiedVideoSlots >= 2 }

func (t copySelectionTranscoder) StartHLS(_ context.Context, req core.HLSRequest) (core.HLSSession, error) {
	if !req.Decision.VideoCopy && t.occupiedVideoSlots >= 2 {
		return nil, transcode.ErrTooManyTranscodes
	}
	if req.InputLease != nil {
		// This fixture never reads media, so it has no producer to drain.
		req.InputLease.SealInput()
	}
	return &fakeHLS{id: req.SessionID}, nil
}

type copySelectionResolver struct {
	*fakeResolver
}

func (r copySelectionResolver) EstimateReleaseMedia(_ *core.Title, release core.Release, _ []string) core.MediaInfo {
	return core.MediaInfo{Estimated: true, Container: "mkv", BitrateKbps: 5000, Streams: []core.StreamInfo{
		{Type: "video", Codec: release.Info.VideoCodec, Height: release.Info.Height},
		{Type: "audio", Codec: "eac3", Channels: 6},
	}}
}

// The persisted resume has no alternate list. Simulate the resolver's
// cached candidates being available independently of that resume record.
func (r copySelectionResolver) PlaybackAlternates(_ context.Context, _ core.ResolveRequest, _ core.QualityProfile, _ *core.Resolution) []core.Release {
	return r.candidates
}

type copySelectionProgress struct{}

func (copySelectionProgress) Progress(context.Context, int64, core.RatingKey, time.Duration, time.Duration, string) error {
	return nil
}

func TestAutoPlaybackPrefersVideoCopy(t *testing.T) {
	for _, tc := range []struct {
		name         string
		height       int
		busy         int
		remembered   bool
		disableRemux bool
		actualHD     int
		hdLanguage   string
		hdr          bool // the 4K copy is, and the screen isn't
		card         bool // the server's graphics card tone-maps
		want         string
	}{
		{name: "free encoder keeps higher score", height: 1080, want: "UHD"},
		{name: "full video slots allow audio conversion", height: 1080, busy: 2, remembered: true, want: "HD"},
		{name: "Apple TV 4K keeps UHD", height: 2160, want: "UHD"},
		{name: "copy mode must be enabled", height: 1080, busy: 2, disableRemux: true, want: "UHD"},
		{name: "probe must meet quality floor", height: 1080, busy: 2, actualHD: 480, want: "UHD"},
		{name: "preferred English survives an untagged copy alternate", height: 1080, busy: 2, hdLanguage: "und", want: "UHD"},
		{name: "4K HDR for the processor waits for a copy", height: 2160, hdr: true, want: "HD"},
		{name: "4K HDR for a graphics card starts at once", height: 2160, hdr: true, card: true, want: "UHD"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			uhd, hd := mkv("UHD", 100_000, time.Minute), mkv("HD", 100_000, time.Minute)
			uhd.Codec, uhd.Height, uhd.BitrateKbps = "hevc", 2160, 18000
			hd.Codec, hd.Height, hd.BitrateKbps = "h264", 1080, 5000
			if tc.actualHD > 0 {
				hd.Height = tc.actualHD
			}
			uhd.HDR = tc.hdr
			uhd.AudioLanguages, hd.AudioLanguages = []string{"en"}, []string{"en"}
			var transcoder copySelectionTranscoder
			h := newHarness(t, []*fakeRelease{uhd, hd}, []string{"UHD", "HD"}, func(h *harness, _ *Options) {
				transcoder = copySelectionTranscoder{realDecideTranscoder: realDecideTranscoder{fakeTranscoder: h.tr}, occupiedVideoSlots: tc.busy}
				transcoder.toneMapsOnCard = tc.card
				h.testTranscode = transcoder
				h.resolver.candidates[0].Score, h.resolver.candidates[1].Score = 100, 10
				h.resolver.candidates[0].Info = core.ReleaseInfo{Height: 2160, VideoCodec: "hevc"}
				h.resolver.candidates[1].Info = core.ReleaseInfo{Height: 1080, VideoCodec: "h264"}
			})
			if tc.hdLanguage != "" {
				hd.AudioLanguages = []string{tc.hdLanguage}
				selectProfile := h.m.deps.SelectProfile
				h.m.deps.SelectProfile = func(caps core.ClientCaps, user *core.User, media string) core.QualityProfile {
					profile := selectProfile(caps, user, media)
					profile.Language = "en"
					profile.AudioLanguageMode = core.AudioLanguageModePreferred
					return profile
				}
			}
			h.m.deps.Resolver = copySelectionResolver{h.resolver}
			h.m.deps.FetchNZB = func(ctx context.Context, rel core.Release) ([]byte, error) {
				// A copy that has not been opened yet needs its time.
				if end, ok := ctx.Deadline(); tc.hdr && ok && time.Until(end) <= optionalVideoCopyBudget {
					return nil, context.DeadlineExceeded
				}
				return fmt.Appendf(nil, "nzb-%s", rel.ID), nil
			}
			caps := core.ClientCaps{
				Protocol: "jellyfin", ClientID: "tv", Product: "Apple TV", Platform: "tvOS",
				Model: "AppleTV5,3", MaxHeight: tc.height, VideoCodecs: []string{"h264", "hevc"},
				AudioCodecs: []string{"aac"}, Containers: []string{"mp4"},
			}
			if tc.height == 2160 {
				caps.Model = "AppleTV14,1"
			}
			if tc.remembered {
				first, err := h.m.PrepareSurface(ctx, owner, movieKey, caps, "UHD", true)
				if err != nil {
					t.Fatal(err)
				}
				h.m.waitResumeSaves()
				h.m.Stop(first.ID)
			}
			active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
			events := sessions.NewEventBus(nil, active)
			t.Cleanup(events.Close)
			broker, err := sessions.NewBroker(sessions.BrokerDeps{
				Playback: h.m, Transcoder: transcoder, Progress: copySelectionProgress{}, Events: events,
				ActiveViewer: active, CanPlay: func(*core.Viewer, bool, time.Time) bool { return true },
				BitrateLimit: func(*core.Viewer) int { return 0 },
				OnTimeline:   func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
				Lookup: func(ctx context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey) (*core.Title, error) {
					return h.catalog.Get(ctx, key)
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { broker.Close(ctx) })
			device := core.Device{ID: "tv"}
			plan, err := broker.Plan(ctx, frontend.PlanRequest{
				Viewer: owner, Device: device, Protocol: "jellyfin", Item: movieKey, Caps: caps,
				Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectPlay: true, DirectStream: !tc.disableRemux, AudioStream: -1, SubtitleStream: -1}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if plan.ReleaseID != tc.want {
				t.Fatalf("selected %q, want %q (decision %+v)", plan.ReleaseID, tc.want, plan.Decision)
			}
			if tc.want != "HD" {
				return
			}
			if !plan.Decision.VideoCopy || plan.Decision.AudioCopy {
				t.Fatalf("wanted video copy with audio conversion, got %+v", plan.Decision)
			}
			play, err := broker.Open(ctx, frontend.OpenRequest{Viewer: owner, Device: device, Protocol: "jellyfin", PlanID: plan.ID})
			if err != nil {
				t.Fatal(err)
			}
			_, err = broker.StartStream(ctx, frontend.SessionAccess{Viewer: owner, Device: device, Protocol: "jellyfin"}, play.ID, frontend.StreamRequest{Format: frontend.StreamHLS})
			if err != nil {
				t.Fatalf("start with both video slots occupied: %v", err)
			}
		})
	}
}

// A disc session opened at a phone or tablet viewport caps the height below
// the disc's 1080p (an iPad sends 1366x1024). The disc would then need a video
// encode, and the copy preference used to swap in a 720p file: a video with no
// menus, so the Shrek 2 iPad session ended as feature_unavailable. Disc
// navigation must keep the authored disc; ordinary playback can use a copy under encoder pressure.
func TestDiscNavigationKeepsDiscAtDeviceViewport(t *testing.T) {
	for _, tc := range []struct {
		name           string
		discNavigation bool
		width, height  int
		want           string
	}{
		{name: "ordinary playback uses a copy when the encoder is busy", width: 1366, height: 1024, want: "720p"},
		{name: "iPad landscape disc open", discNavigation: true, width: 1366, height: 1024, want: "DISC"},
		{name: "iPad portrait disc open", discNavigation: true, width: 1024, height: 1366, want: "DISC"},
		{name: "phone landscape disc open", discNavigation: true, width: 844, height: 390, want: "DISC"},
		{name: "phone portrait disc open", discNavigation: true, width: 390, height: 844, want: "DISC"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			if tc.discNavigation {
				ctx = core.WithDiscNavigation(ctx)
			}
			discRel, file := mkv("DISC", 100_000, time.Minute), mkv("720p", 100_000, time.Minute)
			discRel.Codec, discRel.Height, discRel.BitrateKbps = "h264", 1080, 18000
			file.Codec, file.Height, file.BitrateKbps = "h264", 720, 3000
			discRel.AudioLanguages, file.AudioLanguages = []string{"en"}, []string{"en"}
			var transcoder copySelectionTranscoder
			h := newHarness(t, []*fakeRelease{discRel, file}, []string{"DISC", "720p"}, func(h *harness, _ *Options) {
				transcoder = copySelectionTranscoder{realDecideTranscoder: realDecideTranscoder{fakeTranscoder: h.tr}, occupiedVideoSlots: 2}
				h.testTranscode = transcoder
				h.resolver.candidates[0].Info = core.ReleaseInfo{Height: 1080, VideoCodec: "h264"}
				h.resolver.candidates[1].Info = core.ReleaseInfo{Height: 720, VideoCodec: "h264"}
			})
			h.m.deps.Resolver = copySelectionResolver{h.resolver}
			h.m.deps.FetchNZB = func(_ context.Context, rel core.Release) ([]byte, error) {
				return fmt.Appendf(nil, "nzb-%s", rel.ID), nil
			}
			caps := core.ClientCaps{
				Protocol: "vela", ClientID: "ipad", Product: "Vela", Platform: "iPadOS",
				MaxHeight: tc.height, VideoCodecs: []string{"h264"},
				AudioCodecs: []string{"aac"}, Containers: []string{"mp4"},
			}
			active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
			events := sessions.NewEventBus(nil, active)
			t.Cleanup(events.Close)
			broker, err := sessions.NewBroker(sessions.BrokerDeps{
				Playback: h.m, Transcoder: transcoder, Progress: copySelectionProgress{}, Events: events,
				ActiveViewer: active, CanPlay: func(*core.Viewer, bool, time.Time) bool { return true },
				BitrateLimit: func(*core.Viewer) int { return 0 },
				OnTimeline:   func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
				Lookup: func(ctx context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey) (*core.Title, error) {
					return h.catalog.Get(ctx, key)
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { broker.Close(ctx) })
			plan, err := broker.Plan(ctx, frontend.PlanRequest{
				Viewer: owner, Device: core.Device{ID: "ipad"}, Protocol: "vela", Item: movieKey, Caps: caps,
				Intent: frontend.PlayIntent{Options: core.DecideOptions{
					MaxWidth: tc.width, MaxHeight: tc.height,
					DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: -1,
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if plan.ReleaseID != tc.want {
				t.Fatalf("selected %q, want %q (decision %+v)", plan.ReleaseID, tc.want, plan.Decision)
			}
		})
	}
}
