package livetv

import (
	"fmt"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// A library channel's picture has two parts. The baseline is what every host
// always gets: it depends only on the host having a hardware backend and on the
// viewer's limits. The upgrade is a better full-quality rendition for viewers
// without a lower limit, offered only where the host has proven room for it.
// Limited viewers keep their baseline renditions, so they share encoders
// exactly as they do without an upgrade.

const (
	baselineSoftwareKbps = 3000 // 720p, and the source limit of a host without hardware
	baselineHardwareKbps = 6000 // 1080p, and the source limit of a host with hardware

	// The first try at a programme that is on already may open a larger copy: the
	// baseline's limit leaves copies that look worse than the channel's picture.
	// A copy that doesn't open or keep up gives way to one within the baseline.
	firstCopySoftwareKbps = 10000
	firstCopyHardwareKbps = 20000
)

func firstCopyKbps(hardware bool) int {
	if hardware {
		return firstCopyHardwareKbps
	}
	return firstCopySoftwareKbps
}

// libraryUpgradesReady offers pictures better than the baseline. The picture is
// chosen when a channel starts, and keeps its size while it runs.
const libraryUpgradesReady = true

// baselineFull is the baseline's working height and full bitrate.
func baselineFull(hardware bool) (height, kbps int) {
	if hardware {
		return 1080, baselineHardwareKbps
	}
	return 720, baselineSoftwareKbps
}

// libraryPicture is a library channel's working height, its full-quality
// bitrate, and what keeps it there.
type libraryPicture struct {
	hardware     bool // the baseline's host class, sampled once when the channel starts
	height, kbps int
	upgraded     bool // better than the baseline
	quickStart   bool // made well above real time, so a tune needs less buffered
	// grant is the processor time the better picture holds while its channel runs.
	grant  *transcode.ChannelGrant
	limit  core.ChannelPictureLimit
	reason string
}

// Why a channel's picture is what it is, as the owner reads it beside the
// height and bitrate. Nothing here claims a speed that was not measured.
const (
	pictureOnProcessor    = "Playing on the processor."
	pictureNoGraphics     = "Playing on the processor. No graphics card was found."
	pictureNoVideoEncoder = "The graphics card can't make this kind of video, so the processor does it."
	pictureStartedBusy    = "The server was busy when this channel started."
	pictureLowered        = "The server is busy, so the picture is softer for now."
	pictureFewEncoders    = "720p, so a movie can be converted at the same time."
	pictureFewFor4K       = "Too few videos can be converted at the same time here for a 4K channel."
	pictureUHDStopped     = "The graphics card stopped making 4K, so this channel continues at 1080p."
	pictureUHDPaused      = "4K failed twice in a short time, so new channels start at 1080p for an hour."
	pictureUHDShared      = "Someone's app can't play 4K, and the server had no room for a second picture."
	pictureOtherChannels  = "Other channels are using the processor right now."
)

// pictureReason is the sentence for a limit. height is the best ready copy's
// for ChannelPictureSource, and the picture to return to for ChannelPictureBusy.
func pictureReason(limit core.ChannelPictureLimit, height int) string {
	switch limit {
	case core.ChannelPictureUnlimited:
		return "This server can handle 4K channels."
	case core.ChannelPictureProcessor:
		return "This server's processor isn't fast enough for 4K channels."
	case core.ChannelPictureGraphics:
		return "This server's graphics card isn't fast enough for 4K channels."
	case core.ChannelPictureUntested:
		return "Ether hasn't checked yet whether this server can handle 4K."
	case core.ChannelPictureMemory:
		return "The server doesn't have enough free memory for 4K."
	case core.ChannelPictureSource:
		return fmt.Sprintf("The best copy available is %dp.", height)
	case core.ChannelPictureViewer:
		return "Everyone watching is on a smaller picture."
	case core.ChannelPictureBusy:
		return fmt.Sprintf("The server is busy. The picture goes back to %dp when it can keep up.", height)
	case core.ChannelPictureNextStart:
		return "4K starts the next time this channel does."
	}
	return ""
}

// newLibraryPicture chooses the picture of a channel that is about to start. It
// reads this server's stored channel check and never starts or waits for one.
func (s *Service) newLibraryPicture(upgrades, uhd bool) libraryPicture {
	hw := core.HWAccel{}
	if tc := s.transcoder(); tc != nil {
		hw = tc.HWAccel()
	}
	p := libraryPicture{limit: core.ChannelPictureUntested, reason: pictureReason(core.ChannelPictureUntested, 0)}
	p.hardware = hw.Name != "" && hw.Name != "none"
	p.height, p.kbps = baselineFull(p.hardware)
	switch {
	case p.hardware && !slices.Contains(hw.Encoders, "h264_"+hw.Name):
		p.limit, p.reason = core.ChannelPictureProcessor, pictureNoVideoEncoder
	case !p.hardware:
		p.limit, p.reason = core.ChannelPictureProcessor, pictureOnProcessor
		if source, ok := s.transcoder().(interface{ NoGraphicsFound() bool }); ok && source.NoGraphicsFound() {
			p.reason = pictureNoGraphics
		}
	}
	source, ok := s.transcoder().(interface {
		ChannelCapability() (transcode.ChannelCapability, bool)
	})
	// A processor's ordinary picture is 720p. A larger one cannot be shared by an
	// app limited to 720p, or by a low bitrate limit without looking worse, so it
	// can need an encoder more. Offer it only where that leaves room for movies;
	// 720p at a higher bitrate is close to it and shared by all of them.
	roomy, limit := true, 0
	if limited, ok := s.transcoder().(interface{ VideoEncoderLimit() int }); ok {
		limit = limited.VideoEncoderLimit()
		roomy = p.hardware || limit <= 0 || limit >= 4
	}
	if !upgrades || !ok || p.reason == pictureNoVideoEncoder {
		return p
	}
	// Everything below can only improve on the baseline, and only on evidence. A
	// missing or implausible result leaves the baseline and is measured again.
	measured, _ := source.ChannelCapability()
	verdict, speed := measured.Judge("h264", 1080)
	if verdict == transcode.ChannelFast && roomy {
		if s.broadcasts.steadyStrained() || !s.reserveLibraryPicture(&p, 1080) {
			if !p.hardware {
				p.reason = pictureOtherChannels
			}
			return p
		}
		if s.uhdLibraryPicture(&p, measured, uhd, limit) {
			return p
		}
		p.height, p.kbps, p.upgraded = 1080, steadyBitrateFloor(1080), true
		p.quickStart = !p.hardware && speed >= 2
		return p
	}
	if !p.hardware && (verdict == transcode.ChannelSlow || verdict == transcode.ChannelFast) {
		if verdict == transcode.ChannelSlow && speed > 0 {
			p.reason = pictureSpeed(1080, speed)
		}
		if small, _ := measured.Judge("h264", 720); small == transcode.ChannelFast {
			if s.reserveLibraryPicture(&p, 720) {
				p.kbps, p.upgraded = steadyBitrateFloor(720), true
				if verdict == transcode.ChannelFast {
					p.reason = pictureFewEncoders
				}
			} else if verdict == transcode.ChannelFast {
				p.reason = pictureOtherChannels
			}
		}
	}
	return p
}

// uhdKbps is a 4K channel's bitrate ceiling, sound included.
const uhdKbps = 20000

// pictureCodec is the codec a picture height is sent in. 4K is HEVC only; every
// smaller picture stays H.264, which every app plays.
func pictureCodec(height int) string {
	if height > 1080 {
		return "hevc"
	}
	return "h264"
}

func pictureProfile(height int) string {
	if height > 1080 {
		return "Main"
	}
	return "High"
}

// uhdLibraryPicture makes p a 4K picture when this server's check passed, there
// is room for it now, and the viewer who starts the channel can play it. It
// also explains a picture that stays at 1080p. p holds a 1080p reservation.
func (s *Service) uhdLibraryPicture(p *libraryPicture, measured transcode.ChannelCapability, viewer bool, limit int) bool {
	verdict, _ := measured.Judge("hevc", 2160)
	room, ok := s.transcoder().(interface{ UHDChannelMemory() bool })
	roomy := !ok || room.UHDChannelMemory()
	p.limit = core.ChannelPictureGraphics
	if !p.hardware {
		p.limit = core.ChannelPictureProcessor
	}
	if !measured.UHDChecked() {
		p.limit = core.ChannelPictureUntested
	} else if _, tried := measured.Tier("hevc", 2160); !tried && !roomy {
		p.limit = core.ChannelPictureMemory // the check leaves 4K out for that
	}
	p.reason = pictureReason(p.limit, 0)
	if verdict != transcode.ChannelFast {
		return false
	}
	stays := func(why string) { s.o.Logger.Info("library channel starts below 4K", "reason", why) }
	if limit > 0 && limit < 4 {
		// Apps without 4K need an encoder more, and movies must still get one.
		p.reason = pictureFewFor4K
		stays("the encoder limit is " + strconv.Itoa(limit) + ", and 4K needs 4")
		return false
	}
	p.limit, p.reason = core.ChannelPictureNextStart, pictureReason(core.ChannelPictureNextStart, 0)
	if s.uhdFailures.paused(time.Now()) {
		p.limit, p.reason = core.ChannelPictureGraphics, pictureUHDPaused
		stays("4K encoders failed twice within a short time")
		return false
	}
	if !viewer {
		stays("the first viewer does not take it")
		return false
	}
	if !roomy {
		p.limit, p.reason = core.ChannelPictureMemory, pictureReason(core.ChannelPictureMemory, 0)
		stays("not enough free memory")
		return false
	}
	full := *p
	if !s.reserveLibraryPicture(&full, 2160) {
		stays("other work is using the server")
		return false
	}
	p.grant.Release()
	full.height, full.kbps, full.upgraded = 2160, uhdKbps, true
	full.limit, full.reason = core.ChannelPictureUnlimited, pictureReason(core.ChannelPictureUnlimited, 0)
	*p = full
	return true
}

// convertsUHD reports a server whose check decoded and converted a 4K film fast
// enough for a 4K channel.
func (s *Service) convertsUHD() bool {
	source, ok := s.transcoder().(interface {
		ChannelCapability() (transcode.ChannelCapability, bool)
	})
	if !ok {
		return false
	}
	measured, _ := source.ChannelCapability()
	verdict, _ := measured.Judge("hevc", 2160)
	return verdict == transcode.ChannelFast
}

// playsUHDChannel asks the movie decision whether this app plays the 4K
// picture a channel sends, untouched.
func (s *Service) playsUHDChannel(caps core.ClientCaps) bool {
	tc := s.transcoder()
	if tc == nil || caps.MaxHeight > 0 && caps.MaxHeight < 2160 || caps.MaxBitrateKbps > 0 && caps.MaxBitrateKbps < uhdKbps {
		return false
	}
	container := "mpegts"
	if broadcastUsesFMP4(caps) {
		container = "mp4"
	}
	picture := core.MediaInfo{Container: container, BitrateKbps: uhdKbps, Duration: time.Hour, Streams: []core.StreamInfo{
		{Index: 0, Type: "video", Codec: "hevc", Profile: "Main", Level: 150, BitDepth: 8, PixelFormat: "yuv420p", Width: 3840, Height: 2160, FrameRate: 30, BitrateKbps: uhdKbps - 192,
			ColorTransfer: "bt709", ColorPrimaries: "bt709", ColorSpace: "bt709"},
		{Index: 1, Type: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, BitrateKbps: 128}}}
	// Channels are always sent as a stream, so ask what the app takes in one, not
	// which files it opens.
	d := tc.Decide(picture, caps, core.DecideOptions{DirectStream: true, AudioStream: 1, SubtitleStream: -1})
	return d.VideoCopy
}

// pictureSpeed says what the channel check measured.
func pictureSpeed(height int, speed float64) string {
	return fmt.Sprintf("This server can make %dp at %.1fx speed.", height, speed)
}

// reserveLibraryPicture reserves a better picture in one step, against
// every running channel and on-demand encode.
func (s *Service) reserveLibraryPicture(p *libraryPicture, height int) bool {
	source, ok := s.transcoder().(interface {
		ReserveChannelWork(transcode.ChannelWork) (*transcode.ChannelGrant, error)
	})
	if !ok {
		return false
	}
	grant, err := source.ReserveChannelWork(transcode.ChannelWork{Kind: transcode.ChannelWorkOptional, Codec: pictureCodec(height), Height: height, WorkingHeight: height, FPSNum: 30, FPSDen: 1})
	if err != nil {
		return false
	}
	p.grant = grant
	return true
}

// baseline is the picture the same host shows without an upgrade.
func (p libraryPicture) baseline() libraryPicture {
	p.height, p.kbps = baselineFull(p.hardware)
	p.upgraded, p.grant = false, nil
	p.limit, p.reason = core.ChannelPictureProcessor, pictureStartedBusy
	return p
}

func (s *Service) libraryFormat(p libraryPicture) transcode.RawFormat {
	return transcode.RawFormat{Width: p.height * 16 / 9, Height: p.height, FPSNum: 30, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: s.broadcastPixelFormat()}
}

// lockLibraryStart serialises starting one output, so viewers who tune a cold
// channel together all get the picture that was reserved for it.
func (s *Service) lockLibraryStart(key broadcastKey) func() {
	s.libraryStartMu.Lock()
	if s.libraryStarts == nil {
		s.libraryStarts = map[broadcastKey]*libraryStart{}
	}
	start := s.libraryStarts[key]
	if start == nil {
		start = &libraryStart{}
		s.libraryStarts[key] = start
	}
	start.waiting++
	s.libraryStartMu.Unlock()
	start.mu.Lock()
	return func() {
		start.mu.Unlock()
		s.libraryStartMu.Lock()
		if start.waiting--; start.waiting == 0 {
			delete(s.libraryStarts, key)
		}
		s.libraryStartMu.Unlock()
	}
}

type libraryStart struct {
	mu      sync.Mutex
	waiting int
}

// libraryPictureFor is the picture of the running output for key, or of a new
// one. A new picture's reservation belongs to the caller; a running one's stays
// with its output.
func (s *Service) libraryPictureFor(key broadcastKey, uhd bool) (libraryPicture, transcode.RawFormat) {
	if running := s.broadcasts.running(key); running != nil && running.picture.height > 0 {
		p := running.pictureNow()
		p.grant = nil
		return p, running.format
	}
	p := s.newLibraryPicture(libraryUpgradesReady, uhd)
	return p, s.libraryFormat(p)
}

// ChannelPicture reports the best picture a running library channel sends and
// what limits it, across its shared, personal and recovery outputs. ok is false
// when no rendition is being watched.
func (s *Service) ChannelPicture(channelID string) (core.ChannelPicture, bool) {
	var best core.ChannelPicture
	for _, b := range s.broadcasts.channelOutputs(channelID) {
		if b.providerBacked || b.picture.height <= 0 {
			continue
		}
		p := b.sentPicture()
		if p.Height > 0 && (p.Height > best.Height || p.Height == best.Height && p.BitrateKbps > best.BitrateKbps) {
			best = p
		}
	}
	return best, best.Height > 0
}

// channelOutputs lists a channel's running outputs under every key.
func (r *broadcastRegistry) channelOutputs(channelID string) []*broadcast {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*broadcast
	for key, b := range r.outputs {
		if key.channelID != channelID || b == nil {
			continue
		}
		b.mu.Lock()
		if !b.closed && (b.ctx == nil || b.ctx.Err() == nil) {
			out = append(out, b)
		}
		b.mu.Unlock()
	}
	return out
}

// sentPicture is the best rendition someone is watching. Its height comes from
// the published media, which an enhanced rendition can change.
func (b *broadcast) sentPicture() core.ChannelPicture {
	b.mu.Lock()
	var watched []*broadcastRendition
	for _, r := range b.renditions {
		if r.viewers > 0 {
			watched = append(watched, r)
		}
	}
	b.mu.Unlock()
	picture := b.pictureNow()
	sent := core.ChannelPicture{Limit: picture.limit, Reason: picture.reason}
	for _, r := range watched {
		index := r.encoder.Segments()
		if index == nil {
			continue
		}
		_, _, height, _ := index.Format()
		if height <= 0 {
			height = min(r.height, b.format.Height)
		}
		kbps := 0
		if published, ok := index.(interface{ PublishedKbps() int }); ok {
			kbps = published.PublishedKbps()
		}
		if height > sent.Height || height == sent.Height && kbps > sent.BitrateKbps {
			sent.Height, sent.BitrateKbps = height, kbps
		}
	}
	b.mu.Lock()
	busy := false
	for _, r := range watched {
		busy = busy || r.busy
	}
	b.mu.Unlock()
	if sent.Height > 0 && busy {
		sent.Limit, sent.Reason = core.ChannelPictureBusy, pictureLowered
	} else if sent.Height > 0 && sent.Height < picture.height {
		sent.Limit, sent.Reason = core.ChannelPictureViewer, pictureReason(core.ChannelPictureViewer, 0)
	}
	return sent
}
