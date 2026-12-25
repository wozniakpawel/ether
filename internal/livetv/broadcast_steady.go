package livetv

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// Steady is the IPTV default: decode, normalise to one format, re-encode on
// a continuous timeline. Three things send a tune to the direct paths
// instead: a 4K or HDR source (Steady normalises to one SDR format, which
// would be a visible compromise), and a host without encode capacity left
// for another channel. A running channel is never degraded to admit another.

// steadyShape is the working format and output quality of one Steady channel.
type steadyShape struct {
	format      transcode.RawFormat
	bitrateKbps int
}

// Software cost of one Steady channel in cores, relative to 1080p30 (decode,
// deinterlace/scale, raw transfer and x264 encode), measured on motion
// content. A hardware encoder leaves decode and scaling on the CPU.
const (
	steadySoftwareCores1080p30 = 2.0
	steadyHardwareCores1080p30 = 0.45
)

func steadyCost(f transcode.RawFormat, hardware bool) float64 {
	if f.FPSNum <= 0 || f.FPSDen <= 0 {
		return 0
	}
	scale := float64(f.Width*f.Height) * float64(f.FPSNum) / float64(f.FPSDen) / (1920 * 1080 * 30)
	if hardware {
		return steadyHardwareCores1080p30 * scale
	}
	return steadySoftwareCores1080p30 * scale
}

// steadyRate snaps a probed frame rate onto a broadcast rate. Interlaced
// sources are deinterlaced field by field, so 1080i50 airs as 50p.
func steadyRate(v *core.StreamInfo) (int, int) {
	fps := 0.0
	if v != nil {
		fps = v.FrameRate
		if v.AverageFrameRate != nil && *v.AverageFrameRate > 0 && (fps <= 0 || fps > 120) {
			fps = *v.AverageFrameRate
		}
		if v.Interlaced && fps > 0 && fps <= 30.5 {
			fps *= 2
		}
	}
	if fps <= 0 || math.IsNaN(fps) {
		return 30, 1
	}
	rates := [][2]int{{24000, 1001}, {24, 1}, {25, 1}, {30000, 1001}, {30, 1}, {50, 1}, {60000, 1001}, {60, 1}}
	best, diff := rates[4], math.Inf(1)
	for _, r := range rates {
		if d := math.Abs(float64(r[0])/float64(r[1]) - fps); d < diff {
			best, diff = r, d
		}
	}
	return best[0], best[1]
}

// steadyBitrateFloor is the full-quality bitrate ceiling at up to 30 fps.
func steadyBitrateFloor(height int) int {
	return map[int]int{1080: 8000, 720: 5000, 576: 3000}[height]
}

// steadyShapeFor follows the source: its frame rate, its resolution up to
// 1080p, and a bitrate ceiling at or above its own. Rate control stays
// quality-targeted under that ceiling; there is no server-side cap.
func steadyShapeFor(info *core.MediaInfo) steadyShape {
	var v *core.StreamInfo
	if info != nil {
		v = info.Video()
	}
	num, den := steadyRate(v)
	height := 1080
	if v != nil && v.Height > 0 {
		switch {
		case v.Height >= 1000:
			height = 1080
		case v.Height >= 700:
			height = 720
		default:
			height = 576
		}
	}
	width := height * 16 / 9
	width -= width % 2
	fast := float64(num)/float64(den) > 31
	bitrate := steadyBitrateFloor(height)
	if fast {
		bitrate = bitrate * 3 / 2
	}
	source := 0
	if v != nil && v.BitrateKbps > 0 {
		source = v.BitrateKbps
	} else if info != nil && info.BitrateKbps > 0 {
		source = info.BitrateKbps
	}
	if source > 0 {
		bitrate = max(bitrate, min(25000, source*5/4))
	}
	return steadyShape{format: transcode.RawFormat{Width: width, Height: height, FPSNum: num, FPSDen: den, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"}, bitrateKbps: bitrate}
}

// Steady refusal codes, kept in session.steadyRefused. The direct paths read
// them: a session refused only for capacity or strain may later be handed
// off to Steady (steadyAllowed); the others never are.
const (
	steadyRefusedCopy         = "copy"
	steadyRefusedCapacity     = "capacity"
	steadyRefusedClean        = "clean-yields-last-slot"
	steadyRefusedStrain       = "strain"
	steadyRefusedHDR          = "hdr"
	steadyRefusedUHD          = "uhd"
	steadyRefusedAudioOnly    = "audio-only"
	steadyRefusedVideoOnly    = "video-only"
	steadyRefusedNoTranscoder = "no-transcoder"
)

// steadyRefusal says why a probed source must not use Steady (a code and a
// log detail), or "".
func steadyRefusal(info *core.MediaInfo) (string, string) {
	if info == nil {
		return "", ""
	}
	v := info.Video()
	if v == nil {
		return "", ""
	}
	audio := false
	for _, st := range info.Streams {
		audio = audio || st.Type == "audio"
	}
	if !audio {
		// The continuous decoder pairs every picture with its sound.
		return steadyRefusedVideoOnly, "source without audio plays direct"
	}
	if v.Height > 1080 || v.Width > 1920 {
		return steadyRefusedUHD, "source above 1080p stays direct"
	}
	if v.DolbyVision || v.ColorTransfer == "smpte2084" || v.ColorTransfer == "arib-std-b67" {
		return steadyRefusedHDR, "HDR source stays direct"
	}
	return "", ""
}

// steadyAllowed reports a session Steady could still take over: it was never
// refused, or refused only because capacity was short at the time.
func (s *Service) steadyAllowed(ss *session) bool {
	ss.mu.Lock()
	c, refused, copyFirst := ss.info.Channel, ss.steadyRefused, ss.copyFirst
	ss.mu.Unlock()
	if copyFirst || !s.useBroadcast(c) || c.Kind != "iptv" {
		return false
	}
	switch refused {
	case "", steadyRefusedCopy, steadyRefusedCapacity, steadyRefusedClean, steadyRefusedStrain:
		return true
	}
	return false
}

// canEscalateSteady reports whether an IPTV relay that requires video
// transcoding can hand off to the shared Steady pipeline right now.
func (s *Service) canEscalateSteady(info core.MediaInfo) bool {
	if _, ok := s.transcoder().(transcode.ContinuousRunner); !ok {
		return false
	}
	if _, ok := s.transcoder().(continuousBudget); !ok {
		return false
	}
	if code, _ := steadyRefusal(&info); code != "" {
		return false
	}
	if s.broadcasts.steadyStrained() {
		return false
	}
	ok, _, _ := s.steadyCapacity(steadyShapeFor(&info).format)
	return ok
}

// steadyLoad is the estimated CPU of every running continuous output.
func (r *broadcastRegistry) steadyLoad(hardware bool) float64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	load := 0.0
	for _, b := range r.outputs {
		// Stopped outputs can remain in the registry until its next sweep.
		// They must not reserve capacity for a subsequent tune.
		b.mu.Lock()
		if !b.closed {
			load += steadyCost(b.format, hardware)
		}
		b.mu.Unlock()
	}
	return load
}

func (r *broadcastRegistry) running(key broadcastKey) *broadcast {
	r.mu.Lock()
	defer r.mu.Unlock()
	b := r.outputs[key]
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || (b.ctx != nil && b.ctx.Err() != nil) {
		return nil
	}
	return b
}

// broadcastPixelFormat returns "nv12" when the active hardware encoder accepts
// NV12 directly without a software format conversion, and "yuv420p" for
// software encoders or backends whose raw NV12 input is unprobed.
func (s *Service) broadcastPixelFormat() string {
	if s.transcoder() == nil {
		return "yuv420p"
	}
	hw := s.transcoder().HWAccel()
	switch hw.Name {
	case transcode.AccelQSV, transcode.AccelVAAPI, transcode.AccelVideoToolbox, transcode.AccelNVENC:
		if slices.Contains(hw.Encoders, "h264_"+hw.Name) {
			return "nv12"
		}
	}
	return "yuv420p"
}

func (s *Service) steadyShapeFor(info *core.MediaInfo) steadyShape {
	shape := steadyShapeFor(info)
	shape.format.PixelFormat = s.broadcastPixelFormat()
	return shape
}

// continuousBudget is a transcoder that can size continuous outputs.
type continuousBudget interface {
	ContinuousBudget() (cores float64, hardware bool)
}

// errSteadyRefused reports a tune Steady declined; the caller takes a direct
// path. The session's steadyRefused holds the reason.
var errSteadyRefused = errors.New("live TV: continuous output declined")

// steadyCapacity reports whether one more output of format f fits the host.
// A transcoder that cannot size continuous outputs runs none for IPTV.
func (s *Service) steadyCapacity(f transcode.RawFormat) (bool, float64, float64) {
	source, ok := s.transcoder().(continuousBudget)
	if !ok {
		return false, 0, 0
	}
	budget, hardware := source.ContinuousBudget()
	load := s.broadcasts.steadyLoad(hardware)
	return load+steadyCost(f, hardware) <= budget, load, budget
}

// steadyStrainLag is the publication lag at which running outputs no longer
// leave real-time headroom for another: a third of an Apple player's 3 s
// stale-playlist budget at 2 s segments.
const steadyStrainLag = time.Second

// steadyStrained reports a running continuous output that is falling behind
// real time: its encoder queue is repeating pictures, or a segment was
// published late within the last minute. A new channel would only make every
// running one worse, so it plays direct instead.
func (r *broadcastRegistry) steadyStrained() bool {
	r.mu.Lock()
	outputs := make([]*broadcast, 0, len(r.outputs))
	for _, b := range r.outputs {
		outputs = append(outputs, b)
	}
	r.mu.Unlock()
	for _, b := range outputs {
		b.mu.Lock()
		for _, rendition := range b.renditions {
			rendition.queue.mu.Lock()
			repeating := rendition.queue.repeating
			rendition.queue.mu.Unlock()
			lagging := false
			if lag, ok := rendition.encoder.(interface{ RecentPublishLag() time.Duration }); ok {
				lagging = lag.RecentPublishLag() > steadyStrainLag
			}
			if repeating || lagging {
				b.mu.Unlock()
				return true
			}
		}
		b.mu.Unlock()
	}
	return false
}

// steadyAdmission is a probed first input for a new Steady output.
type steadyAdmission struct {
	shape       steadyShape
	link        *steadyLink
	info        *core.MediaInfo
	class       string        // allocation class of its source
	startBudget time.Duration // post-probe output startup window
	outage      bool          // every candidate returned a confirmed source failure

	sourceOpenElapsed, probeElapsed, pictureElapsed time.Duration
}

func confirmedSteadyOutage(candidates int, failures []TuneInputFailure) bool {
	if candidates == 0 || len(failures) != candidates {
		return false
	}
	for _, failure := range failures {
		if !(failure.UpstreamStatus >= 400 && failure.UpstreamStatus != http.StatusTooManyRequests ||
			failure.Code == "network" || failure.Code == "dns") {
			return false
		}
	}
	return true
}

// admitSteady probes the best input of channel c through a relay grant that
// the output's first decoder then reuses, so the decoder starts from the
// bytes the probe already read on the same provider connection. It returns
// a refusal reason when the tune must take a direct path.
func (s *Service) admitSteady(ctx context.Context, c Channel) (*steadyAdmission, string, string, error) {
	return s.admitSteadySeed(ctx, c, nil, nil, nil)
}

func (s *Service) admitSteadySeed(ctx context.Context, c Channel, direct *directStreamState, manifest *cachedManifest, relaySeed **steadyLink) (*steadyAdmission, string, string, error) {
	if _, ok := s.transcoder().(continuousBudget); !ok {
		return nil, steadyRefusedNoTranscoder, "transcoder runs no continuous outputs", nil
	}
	if s.broadcasts.steadyStrained() {
		return nil, steadyRefusedStrain, "running channels are falling behind real time", nil
	}
	rockSolid := s.stabilityPreset(c) == stabilityRockSolid
	// Refuse before touching the provider when not even the smallest
	// broadcast shape would fit.
	smallest := transcode.RawFormat{Width: 1024, Height: 576, FPSNum: 25, FPSDen: 1}
	if ok, load, budget := s.steadyCapacity(smallest); !ok && !rockSolid {
		return nil, steadyRefusedCapacity, "encode capacity in use (" + formatCores(load) + " of " + formatCores(budget) + " cores)", nil
	}
	candidates := s.orderedSourceCandidates(c)
	probed, failures, silent, radio, last := s.raceSteadyInputsSeed(ctx, c, candidates, direct, manifest)
	if radio && probed == nil {
		return nil, steadyRefusedAudioOnly, "audio-only source plays direct", nil
	}
	if probed == nil && silent {
		return nil, steadyRefusedVideoOnly, "all playable candidates lack audio; trying direct fallback", nil
	}
	if probed == nil && !errors.Is(last, ErrProviderBusy) && !errors.Is(last, ErrProviderAccountInactive) && s.coldFallbackAllowed(c) && ctx.Err() == nil {
		// Start the selected slate on the continuous output. Its planner
		// keeps retrying the provider without interrupting the viewer.
		probed = &steadyAdmission{shape: s.steadyShapeFor(nil), outage: confirmedSteadyOutage(len(candidates), failures)}
	}
	if probed == nil {
		if ctx.Err() != nil && len(failures) == 0 {
			last = ctx.Err()
		}
		detail := *Diagnose("source_start", last)
		detail.Inputs = failures
		return nil, "", "", &detail
	}
	if code, detail := steadyRefusal(probed.info); code != "" {
		if relaySeed != nil && probed.link != nil && probed.info.Container == "mpegts" &&
			(code == steadyRefusedUHD || code == steadyRefusedHDR) {
			// Keep the already-probed TS tap open for the initial relay tune.
			// Its own grant still performs the normal source and header checks.
			*relaySeed = probed.link
			return nil, code, detail, nil
		}
		probed.link.close(s)
		return nil, code, detail, nil
	}
	src := StreamSource{}
	if probed.link != nil {
		src = probed.link.src
	} else if len(candidates) > 0 {
		src = candidates[0]
	}
	class, code, detail := s.steadyAllocation(c, src, probed.shape.format)
	probed.class = class
	if code != "" {
		probed.link.close(s)
		return nil, code, detail, nil
	}
	if probed.link != nil && len(candidates) > 0 && probed.link.src.ID != candidates[0].ID {
		s.logger().Info("live admission switched source", append([]any{"channel", c.ID, "from", candidates[0].ID, "to", probed.link.src.ID}, s.duplicateFailoverLogAttrs(c, candidates[0], probed.link.src)...)...)
		s.emitSourceFailover(c, candidates[0].ID, probed.link.src.ID, "admission failover", "broadcast")
	}
	return probed, "", "", nil
}

func formatCores(v float64) string {
	b, _ := json.Marshal(math.Round(v*10) / 10)
	return string(b)
}

// probeSteadyLink probes a link's input through its own plain grant. The
// relay resumes a Steady grant's next reader where its previous one stopped:
// probing through the link would start the decoder at the probe's position,
// near the live edge, instead of at the stability reserve. A transport
// stream's probe still shares the link's one provider connection (the tap).
func (s *Service) probeSteadyLink(ctx context.Context, sniffBudget time.Duration, c Channel, link *steadyLink) (*core.MediaInfo, error) {
	link.ss.mu.Lock()
	ephemeral := link.ss.ephemeral
	direct := link.ss.direct
	inputSrc := link.ss.inputSource
	inputURL := link.ss.inputURL
	inputHeaders := link.ss.inputHeaders
	link.ss.mu.Unlock()
	probe := &session{
		ctx:             link.ss.ctx,
		cancel:          func() {},
		info:            SessionInfo{ID: "probe-" + c.ID, Channel: c},
		ephemeral:       ephemeral,
		direct:          direct,
		sniffedManifest: link.ss.cachedMasterFor(inputURL),
		inputSource:     inputSrc,
		inputURL:        inputURL,
		inputHeaders:    inputHeaders,
	}
	grant := link.src
	grant.URL = inputURL
	if err := s.grantInput(probe, grant, inputHeaders); err != nil {
		return nil, err
	}
	defer s.revokeInput(probe)
	s.setInputAdmission(probe, true)
	// The link's own grant already booked and waited any provider tune gap for
	// this tune; probing the same input must not pace against itself.
	s.markInputPaced(probe)
	// Read through the shared tap first: ffprobe sees only the loopback HTTP
	// status and would otherwise hide the provider’s actual refusal.
	sniffCtx := ctx
	if sniffBudget > 0 {
		var stopSniff context.CancelFunc
		sniffCtx, stopSniff = context.WithTimeout(ctx, sniffBudget)
		defer stopSniff()
	}
	if _, _, err := s.sniffInput(sniffCtx, probe, 1); err != nil {
		return nil, Diagnose("input_sniff", err)
	}
	if direct != nil {
		dURL, dRawHdrs, dHdrs, _, dGen, _, _ := direct.current()
		if dGen > link.directGen && dURL != "" {
			link.ss.mu.Lock()
			link.ss.inputURL = dURL
			link.ss.inputHeaders = dHdrs
			link.ss.inputSource.URL = dURL
			link.ss.inputSource.Headers = dRawHdrs
			link.ss.mu.Unlock()
			link.src.URL = dURL
			link.src.Headers = dRawHdrs
			link.directGen = dGen
			s.inputRelay.mu.Lock()
			ig := s.inputRelay.bySess[link.ss]
			s.inputRelay.mu.Unlock()
			if ig != nil {
				ig.syncDirect()
			}
		}
	}
	// Attach the link's grant to the open stream tap before probe's deferred
	// revokeInput runs, so revoking the probe does not close the provider
	// connection right before the decoder opens it.
	s.retainProbedTap(probe, link.ss)
	info, err := s.probeSessionInput(ctx, probe)
	if err != nil {
		return nil, Diagnose("probe", err)
	}
	return info, nil
}

func (s *Service) retainProbedTap(from, into *session) {
	if from == nil || into == nil {
		return
	}
	r := &s.inputRelay
	r.mu.Lock()
	fg := r.bySess[from]
	ig := r.bySess[into]
	r.mu.Unlock()
	if fg == nil || ig == nil || ig.ctx.Err() != nil {
		return
	}
	fg.mu.Lock()
	t := fg.tap
	cm := fg.manifest
	fg.mu.Unlock()
	if cm != nil && cm.isMaster && ig.rootURL() == cm.raw {
		ig.setManifest(cm)
		into.setSniffedManifest(cm)
	}
	if t == nil {
		return
	}
	t.mu.Lock()
	ok := !t.closed && !t.isManifest
	if ok {
		t.refs[ig] = struct{}{}
		t.growLocked()
	}
	t.mu.Unlock()
	if ok {
		ig.setTap(t)
	}
}

// steadyInputFormat names the demuxer of a probed live input.
func steadyInputFormat(info *core.MediaInfo) string {
	if info == nil {
		return ""
	}
	switch info.Container {
	case "hls", "mpegts":
		return info.Container
	}
	return ""
}

// cachedInputFormat reads the demuxer of a granted input from the probe
// cache without probing; a recovery never waits for ffprobe.
func (s *Service) cachedInputFormat(ss *session) string {
	key := probeCacheKey(ss)
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	if entry, ok := s.probeCache[key]; ok {
		return steadyInputFormat(&entry.info)
	}
	return ""
}

// reserveDirectViewer moves a tune Steady refused from the channel output's
// shared stream budget to its own viewer reservation, as any direct session.
func (s *Service) reserveDirectViewer(ctx context.Context, u *core.User, caps core.ClientCaps, ss *session) error {
	limiter, ok := s.o.Playback.(channelLimiter)
	if !ok {
		return nil
	}
	ss.mu.Lock()
	reserved := ss.reserved
	ss.mu.Unlock()
	if !reserved {
		return nil
	}
	limiter.EndChannel(ss.info.ID)
	reserve := func() error { return limiter.BeginChannel(u, caps, ss.info.ID) }
	tx, _ := ctx.Value(deviceSwitchKey{}).(*deviceSwitch)
	if err := tx.reserve(ctx, reserve); err != nil {
		ss.mu.Lock()
		ss.reserved = false
		ss.mu.Unlock()
		return err
	}
	return nil
}

// probeCacheKey is the live probe cache key of a granted input (upstream URL
// and headers, never the per-tune relay token).
func probeCacheKey(ss *session) string {
	ss.mu.Lock()
	raw, headers, caps := ss.inputURL, ss.inputHeaders, ss.caps
	ss.mu.Unlock()
	key := raw
	if len(headers) != 0 {
		encoded, _ := json.Marshal(headers)
		key = stableID(raw, string(encoded))
	}
	if caps.MaxHeight > 0 || caps.MaxBitrateKbps > 0 {
		key = stableID(key, variantClass(core.ClientCaps{MaxHeight: caps.MaxHeight, MaxBitrateKbps: caps.MaxBitrateKbps}))
	}
	return key
}

// Allocation classes of a source, from its recorded history.
const (
	steadyClassFlaky   = "flaky"
	steadyClassClean   = "clean"
	steadyClassUnknown = "unknown"
)

// steadyAllocation decides whether one more output of format f may start for
// source src of channel c: when slots are scarce, flaky (and unknown) sources
// get them, and a clean source, which plays well direct, does not take the
// last one. Running outputs are never touched. It returns the source's class
// and a refusal code and detail, or "".
func (s *Service) steadyAllocation(c Channel, src StreamSource, f transcode.RawFormat) (string, string, string) {
	class := s.steadyClass(c, src)
	if s.broadcasts.steadyStrained() {
		return class, steadyRefusedStrain, "running channels are falling behind real time"
	}
	if s.stabilityPreset(c) == stabilityRockSolid {
		return class, "", ""
	}
	if _, ok := s.transcoder().(continuousBudget); !ok {
		return class, steadyRefusedNoTranscoder, "transcoder runs no continuous outputs"
	}
	budget, hardware := s.continuousBudget()
	load := s.broadcasts.steadyLoad(hardware)
	switch allocateSteady(class, load, steadyCost(f, hardware), budget) {
	case steadyRefusedCapacity:
		return class, steadyRefusedCapacity, "encode capacity in use (" + formatCores(load) + " of " + formatCores(budget) + " cores)"
	case steadyRefusedClean:
		return class, steadyRefusedClean, "a clean source plays direct and leaves the last Steady slot to a flaky one"
	}
	return class, "", ""
}

func (s *Service) continuousBudget() (float64, bool) {
	if source, ok := s.transcoder().(continuousBudget); ok {
		return source.ContinuousBudget()
	}
	return 0, false
}
