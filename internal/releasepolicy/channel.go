package releasepolicy

import (
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

var channelDisc = regexp.MustCompile(`(?i)(?:^|[ ._/\[\]()-])(?:ISO|BDISO|DVDISO|BDMV|BD25|BD50|BD66|BD100|DVD5|DVD9|(?:COMPLETE|FULL)[ ._-]*(?:BLURAY|BLU-RAY|UHD)|DISC[ ._-]*IMAGE)(?:$|[ ._/\[\]()-])`)
var channelHDR = regexp.MustCompile(`(?i)(?:^|[ ._/\[\]()-])(?:HLG|HDR|HDR10(?:\+|PLUS)?)(?:$|[ ._/\[\]()-])`)
var channel8K = regexp.MustCompile(`(?i)(?:^|[ ._/\[\]()-])(?:8K|4320[PI])(?:$|[ ._/\[\]()-])`)

// ChannelSourceMaxHeight is the ordinary channel source ceiling.
const ChannelSourceMaxHeight = 1080

// ChannelSourceAllowed applies the source envelope for virtual TV. Tune and
// recovery reserve 25% for variable bitrate. Early preparation can open any
// supported SDR source the normal provider path can deliver.
func ChannelSourceAllowed(r core.Release, duration time.Duration, caps core.ClientCaps) bool {
	if caps.BroadcastBitrateKbps <= 0 {
		return true
	}
	if releaseparse.IsStereo(releaseparse.StereoLayout(r, "", core.MediaInfo{})) {
		return false
	}
	parsed := releaseparse.Parse(r.Name)
	preloadHeight := caps.ChannelPreloadMaxHeight()
	if max(r.Info.Height, parsed.Height) > max(ChannelSourceMaxHeight, preloadHeight) || !channelContainerAllowed(r.Name, r.Info.Container) || channel8K.MatchString(r.Name) {
		return false
	}
	if preloadHeight > ChannelSourceMaxHeight {
		return true // the opened file must still pass the real colour and container checks
	}
	if preloadHeight > 0 {
		return !(r.Info.HDR10 || r.Info.DolbyVision || parsed.HDR10 || parsed.DolbyVision || channelHDR.MatchString(r.Name))
	}
	if !caps.BroadcastLastResort && (r.Info.Source == core.SourceRemux || parsed.Source == core.SourceRemux) {
		return false
	}
	if r.Size <= 0 {
		return true
	}
	if duration <= 0 {
		return caps.BroadcastLastResort
	}
	return channelSourceKbps(r, duration) <= caps.BroadcastBitrateKbps
}

// unknownSourceKbps stands for a copy whose rate is not known.
const unknownSourceKbps = 100_000

// channelSourceKbps is the least limit a copy is within.
func channelSourceKbps(r core.Release, duration time.Duration) int {
	if duration <= 0 {
		return unknownSourceKbps
	}
	return int(math.Ceil(float64(r.Size) * 8 / duration.Seconds() / 1000 / .75))
}

// ChannelSourceNeeds is the limit with which a copy that a channel refuses is
// its last resort, 0 when no limit lets it in.
func ChannelSourceNeeds(r core.Release, duration time.Duration, caps core.ClientCaps) int {
	caps.BroadcastBitrateKbps, caps.BroadcastLastResort = channelSourceKbps(r, duration), true
	if r.Size <= 0 || !ChannelSourceAllowed(r, duration, caps) {
		return 0
	}
	return caps.BroadcastBitrateKbps
}

func channelContainerAllowed(name, container string) bool {
	return !channelDisc.MatchString(name) && !strings.EqualFold(container, "iso") && !strings.EqualFold(container, "bdmv")
}

// ChannelPreloadMediaAllowed checks the opened file, including a pack member
// whose dimensions, container or color were not apparent from its listing.
func ChannelPreloadMediaAllowed(r core.Release, name string, info core.MediaInfo, caps core.ClientCaps) bool {
	if !channelContainerAllowed(name, info.Container) || channel8K.MatchString(name) || releaseparse.IsStereo(releaseparse.StereoLayout(r, name, info)) {
		return false
	}
	parsed := releaseparse.Parse(name)
	height := caps.ChannelPreloadMaxHeight()
	v := info.Video()
	if info.Estimated || v == nil || v.Width <= 0 || v.Height <= 0 || max(v.Height, parsed.Height) > height {
		return false
	}
	if height == 2160 {
		if v.Width > 4096 {
			return false
		}
		if !v.DolbyVision && !parsed.DolbyVision && !r.Info.DolbyVision && !releaseparse.Parse(r.Name).DolbyVision {
			return true
		}
		profile := core.EffectiveDolbyVisionProfile(v)
		return (profile == 7 || profile == 8) && core.DolbyVisionBaseRange(v) != ""
	}
	if v.Width > 1920 || parsed.HDR10 || parsed.DolbyVision || channelHDR.MatchString(name) || v.DolbyVision || (v.HDR10Plus != nil && *v.HDR10Plus) {
		return false
	}
	return v.ColorTransfer != "smpte2084" && v.ColorTransfer != "arib-std-b67"
}
