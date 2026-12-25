package sessions

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func startupRecoverySurface(protocol frontend.Protocol) bool {
	return protocol == "plex" || protocol == "jellyfin" || protocol == "emby" || protocol == "vela"
}

// startupVideo describes the video the decoder received, including any resize
// on an encoded path. Direct and remux paths retain the source geometry.
func startupVideo(info core.MediaInfo, d core.Decision) (string, int) {
	v := info.Video()
	if v == nil || info.Estimated {
		return "", 0
	}
	if d.Kind == core.DecisionDirectPlay || d.VideoCopy {
		return profileName(v.Codec), v.Height
	}
	_, height := transcode.OutputGeometry(v, d.MaxHeight)
	return profileName(d.VideoCodec), height
}

const (
	startupAVCMaxHeight   = 1080
	startupAVCLowerHeight = 720
	startupAVCEncode      = "h264-encode" // separate copied input from the compatibility encode
)

func plexAppleTVClient(protocol string, caps core.ClientCaps) bool {
	return protocol == "plex" && strings.EqualFold(caps.Product, "Plex for Apple TV")
}

// Scope recovery to the source that failed. Legacy device-wide observations
// have no source identity and are never applied.
func startupFailurePrefix(ps *core.PlaySession) string {
	if revision := sourceRevision(ps); revision != "" {
		return "source/" + revision + "/"
	}
	return "play/" + ps.ID + "/"
}

func (b *Broker) startupFailureSession(s *brokerSession) *core.PlaySession {
	if b.deps.Playback == nil || s.live || s.discAuthored || s.queued || s.outgoing || s.caps.NoPlaybackTelemetry ||
		(s.public.Protocol == "vela" && s.confirmedPlayback) ||
		!startupRecoverySurface(s.public.Protocol) {
		return nil
	}
	ps, ok := b.deps.Playback.Session(s.playID)
	if !ok || ps == nil || (ps.Experience != nil && ps.Experience.Pictured) ||
		ps.StartupMediaDelivered() {
		return nil
	}
	return ps
}

// startupDeliveryTrouble gates durable observations only. The existing
// decoder-failure triggers can still supply a fallback within this attempt.
func (b *Broker) startupDeliveryTrouble(s *brokerSession, ps *core.PlaySession) bool {
	return ps.StartupDeliveryInterrupted ||
		(b.owners != nil && b.owners.StaleFor(s.ownerSurface(), s.public.ViewerID, s.clientID, s.public.Item, s.playbackID))
}

func (b *Broker) noteStartupVideoFailure(ctx context.Context, s *brokerSession) *startupRetryFailure {
	ps := b.startupFailureSession(s)
	if ps == nil {
		return nil
	}
	// A stop or timeout on its own can be a prompt or a cancellation.
	hs, ok := b.transcodeSession(s.public.ID)
	failed, reportsFailure := hs.(interface{ StartupOutputFailed() bool })
	if ok && reportsFailure && failed.StartupOutputFailed() {
		return b.recordOwnStartupFailure(s, ps)
	}
	return nil
}

// Explicit player failures carry stronger evidence than a stop or timeout.
func (b *Broker) notePlayerStartupVideoFailure(ctx context.Context, s *brokerSession, requireDelivery bool) *startupRetryFailure {
	if own := b.noteStartupVideoFailure(ctx, s); own != nil {
		return own // the player had nothing to decode
	}
	if ps := b.startupFailureSession(s); ps != nil && (!requireDelivery || ps.MediaDelivered()) {
		return b.recordStartupVideoFailure(ctx, s, ps, "player reported startup failure")
	}
	return nil
}

// NoteEncoderStartupFailure runs before failover can retire the failed source.
func (b *Broker) NoteEncoderStartupFailure(ctx context.Context, id, input string) {
	b.mu.Lock()
	var s brokerSession
	if current := b.sessions[id]; current != nil {
		s = *current
	}
	b.mu.Unlock()
	if s.playID == "" || b.deps.Playback == nil || input != b.deps.Playback.InputURL(s.playID) {
		return
	}
	if ps := b.startupFailureSession(&s); ps != nil {
		if hs, ok := b.transcodeSession(id); ok {
			if output, ok := hs.(interface{ Decision() core.Decision }); ok {
				snapshot := *ps
				decision := output.Decision()
				snapshot.DeliveryDecision = &decision
				ps = &snapshot
			}
		}
		b.recordOwnStartupFailure(&s, ps)
	}
}

// ownFailureTTL is how long a start that Ether's own encoder failed steers the
// same device's next one for that file. It lets the viewer press Play again and
// get a picture. It says nothing about the device, so it is never stored.
const ownFailureTTL = 10 * time.Minute

type ownStartupFailure struct {
	device deviceKey
	name   string
}

func (f startupVideoFailure) ownCurrent(now time.Time) bool {
	return now.Sub(time.UnixMilli(f.At)) < ownFailureTTL
}

func (b *Broker) recordOwnStartupFailure(s *brokerSession, ps *core.PlaySession) *startupRetryFailure {
	codec, height := deliveredStartupVideo(ps, s.decision)
	if codec == "" || height <= 0 {
		return nil
	}
	key := deviceKey{viewer: s.public.ViewerID, protocol: s.public.Protocol, device: s.public.Device.ID}
	prefix := startupFailurePrefix(ps)
	now, id := b.deps.Now(), ownStartupFailure{key, prefix + codec}
	b.mu.Lock()
	maps.DeleteFunc(b.ownStartupFailures, func(_ ownStartupFailure, f startupVideoFailure) bool { return !f.ownCurrent(now) })
	if b.ownStartupFailures == nil {
		b.ownStartupFailures = make(map[ownStartupFailure]startupVideoFailure)
	}
	b.ownStartupFailures[id] = startupVideoFailure{Height: stricterLimit(b.ownStartupFailures[id].Height, height), At: now.UnixMilli()}
	b.mu.Unlock()
	b.logStartupVideoObservation("Ether could not make the video for this start; the next one uses a simpler picture", key, prefix+codec, height, "encoder startup failed")
	return &startupRetryFailure{prefix: prefix, codec: codec, height: height}
}

// withOwnStartupFailures adds this server's recent failures for the file to
// what the device is known to have failed.
func (b *Broker) withOwnStartupFailures(failed map[string]int, key deviceKey, prefix string) map[string]int {
	now := b.deps.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	for id, f := range b.ownStartupFailures {
		if codec, ok := strings.CutPrefix(id.name, prefix); ok && id.device == key && f.ownCurrent(now) {
			if failed == nil {
				failed = make(map[string]int)
			}
			failed[codec] = stricterLimit(failed[codec], f.Height)
		}
	}
	return failed
}

func (b *Broker) recordStartupVideoFailure(ctx context.Context, s *brokerSession, ps *core.PlaySession, reason string) *startupRetryFailure {
	codec, height := deliveredStartupVideo(ps, s.decision)
	if codec == "" || height <= 0 {
		return nil
	}
	prefix := startupFailurePrefix(ps)
	if b.startupDeliveryTrouble(s, ps) {
		return &startupRetryFailure{prefix: prefix, codec: codec, height: height}
	}
	b.rememberStartupVideoFailure(ctx, s, prefix, codec, height, reason)
	return nil
}

func deliveredStartupVideo(ps *core.PlaySession, d core.Decision) (string, int) {
	if ps.DeliveryDecision != nil {
		d = *ps.DeliveryDecision
	}
	codec, height := startupVideo(ps.Info, d)
	if codec == "h264" && d.Kind == core.DecisionTranscode && !d.VideoCopy {
		codec = startupAVCEncode
	}
	return codec, height
}

func (b *Broker) noteStartupVideoSuccess(ctx context.Context, s *brokerSession) {
	if s.live || s.discAuthored || s.queued || s.outgoing || s.caps.NoPlaybackTelemetry ||
		!startupRecoverySurface(s.public.Protocol) {
		return
	}
	ps, ok := b.deps.Playback.Session(s.playID)
	if !ok || ps == nil || ps.OutputConfirmedAt.IsZero() {
		return
	}
	codec, height := deliveredStartupVideo(ps, s.decision)
	if codec == "" || height <= 0 {
		return
	}
	confirmedAt := ps.OutputConfirmedAt
	b.mu.Lock()
	current := b.sessions[s.public.ID]
	if current == nil || current.playID != s.playID || current.playbackID != s.playbackID || !confirmedAt.After(current.startupSuccessAt) {
		b.mu.Unlock()
		return
	}
	current.startupSuccessAt = confirmedAt
	b.mu.Unlock()
	b.clearStartupVideoFailure(ctx, s, startupFailurePrefix(ps)+codec, height, confirmedAt)
}

func (b *Broker) applyStartupRecovery(ctx context.Context, req *frontend.PlanRequest, ps *core.PlaySession, info core.MediaInfo, decision core.Decision, retry *startupRetryFailure) bool {
	return b.applyStartupRecoveryWith(req, ps, info, decision, retry, b.startupRecoveryFailures(ctx, req, ps))
}

// Admission can consider both direct and planned output. Share the same
// observations across those decisions, and load only when eligible.
func (b *Broker) startupRecoveryFailures(ctx context.Context, req *frontend.PlanRequest, ps *core.PlaySession) func() map[string]int {
	return sync.OnceValue(func() map[string]int {
		key := deviceKey{viewer: req.Viewer.ID, protocol: req.Protocol, device: req.Device.ID}
		prefix := startupFailurePrefix(ps)
		return b.withOwnStartupFailures(b.startupVideoFailuresForVersion(ctx, key, prefix, req.Caps.Version), key, prefix)
	})
}

func (b *Broker) applyStartupRecoveryWith(req *frontend.PlanRequest, ps *core.PlaySession, info core.MediaInfo, decision core.Decision, retry *startupRetryFailure, load func() map[string]int) bool {
	if req.Viewer == nil || req.Device.ID == "" || req.Item == 0 || req.Channel != "" ||
		req.Intent.Estimate || req.Intent.Options.UserSelectedQuality || (req.Protocol == "plex" && req.Intent.Options.QualityPinned) ||
		req.Caps.StaticRead || !startupRecoverySurface(req.Protocol) {
		return false
	}
	codec, height := startupVideo(info, decision)
	if codec == "" || height <= 0 {
		return false
	}
	failures := load()
	if retry != nil && retry.prefix == startupFailurePrefix(ps) {
		if failures == nil {
			failures = make(map[string]int)
		} else {
			failures = maps.Clone(failures)
		}
		failures[retry.codec] = stricterLimit(failures[retry.codec], retry.height)
	}
	if len(failures) == 0 {
		return false
	}
	ceiling := startupAVCMaxHeight
	encodedFailure := failures[startupAVCEncode]
	if encodedFailure > 0 && encodedFailure <= startupAVCMaxHeight {
		ceiling = startupAVCLowerHeight
	}
	matchedCodec := codec
	failed := failures[codec]
	if codec == "h264" && (failed == 0 || encodedFailure > 0 && encodedFailure < failed) {
		matchedCodec, failed = startupAVCEncode, encodedFailure
	}
	if req.Caps.StartupAVC {
		if height <= ceiling {
			return false
		}
	} else if failed == 0 || height < failed {
		return false
	}
	if !b.forceStartupAVC(req) {
		return false
	}
	req.Caps.MaxHeight = stricterLimit(req.Caps.MaxHeight, ceiling)
	if ceiling == startupAVCLowerHeight {
		req.Intent.Options.MaxWidth = stricterLimit(req.Intent.Options.MaxWidth, 1280)
		req.Caps.MaxBitrateKbps = stricterLimit(req.Caps.MaxBitrateKbps, 4000)
	}
	if failed == 0 || height < failed {
		matchedCodec, failed = "", 0
	}
	b.playCapsLog().Info("Startup recovery overrode playback capabilities", "protocol", req.Protocol,
		"viewer", req.Viewer.ID, "device", req.Device.ID, "codec", codec, "height", height,
		"matchedCodec", matchedCodec, "failedHeight", failed, "storedFailures", failures, "recoveryMaxHeight", ceiling)
	return true
}

func (b *Broker) forceStartupAVC(req *frontend.PlanRequest) bool {
	if b.videoOff(req.Caps) || (req.Intent.AllowTranscoding != nil && !*req.Intent.AllowTranscoding) {
		return false
	}
	c := &req.Caps
	if len(c.VideoCodecs) > 0 && !c.SupportsVideo("h264") && !slices.Contains(c.TranscodeVideoCodecs, "h264") {
		return false
	}
	c.StartupAVC = true
	c.MaxHeight = stricterLimit(c.MaxHeight, startupAVCMaxHeight)
	c.MaxBitrateKbps = stricterLimit(c.MaxBitrateKbps, 10000)
	c.VideoLevels = maps.Clone(c.VideoLevels)
	if c.VideoLevels == nil {
		c.VideoLevels = make(map[string]int)
	}
	c.VideoLevels["h264"] = stricterLimit(c.VideoLevels["h264"], 41)
	c.VideoCodecs = []string{"h264"}
	c.TranscodeVideoCodecs = []string{"h264"}
	c.HDR10, c.DolbyVision, c.DolbyVisionBaseOnly = false, false, false
	c.HDRFormats, c.DVProfiles, c.DVProfileVariants = nil, nil, nil
	c.AlwaysEncodeVideo = true
	req.Intent.Options.MaxWidth = stricterLimit(req.Intent.Options.MaxWidth, 1920)
	req.Intent.Options.DirectPlay, req.Intent.Options.DirectStream = false, false
	req.Intent.Options.DisableVideoTranscode = true // Suppress optional enhancement.
	return true
}

func markStartupAVC(d *core.Decision) {
	d.StartupAVC = true
	if d.Reason == "" {
		d.Reason = core.StartupRecoveryReason
	} else if !strings.HasPrefix(d.Reason, core.StartupRecoveryReason) {
		d.Reason = core.StartupRecoveryReason + ". " + d.Reason
	}
}

// decideStartupAVC retains profile constraints and lowers the output height
// when required by the declared H.264 level or delivery profile.
func (b *Broker) decideStartupAVC(ps *core.PlaySession, req frontend.PlanRequest) (core.Decision, error) {
	var rejected core.Decision
	var decisionErr error
	for _, height := range []int{0, 720, 576, 480, 360, 240, 144} {
		attempt := req
		attempt.Intent.Options.MaxHeight = stricterLimit(req.Intent.Options.MaxHeight, height)
		d, err := b.decideProfileOutput(ps, attempt)
		if err != nil {
			decisionErr = err
			continue
		}
		rejected = d
		if d.Kind != core.DecisionTranscode || d.VideoCopy || d.VideoCodec != "h264" {
			continue
		}
		if d, ok := constrainedH264(d, ps.Info, attempt.Caps, true); ok {
			markStartupAVC(&d)
			return d, nil
		}
	}
	if decisionErr != nil && rejected.Kind == "" {
		return core.Decision{}, decisionErr
	}
	return core.Decision{}, &frontend.NoCompatiblePathError{RejectedPaths: []frontend.RejectedPlaybackPath{
		{Path: "video", Reasons: []string{outputRejection(rejected, ps.Info, req.Intent.AllowTranscoding)}},
	}}
}

func (b *Broker) startupAdmission(ctx context.Context, retry *startupRetryFailure) func(*core.PlaySession, *frontend.PlanRequest) (core.Decision, error) {
	return func(ps *core.PlaySession, req *frontend.PlanRequest) (core.Decision, error) {
		candidate := *req
		load := b.startupRecoveryFailures(ctx, req, ps)
		if !req.Caps.StartupAVC {
			b.applyStartupRecoveryWith(&candidate, ps, ps.Info, core.Decision{Kind: core.DecisionDirectPlay}, retry, load)
		}
		d, err := b.admitPlanDecision(ps, &candidate)
		if err == nil && !candidate.Caps.StartupAVC && b.applyStartupRecoveryWith(&candidate, ps, ps.Info, d, retry, load) {
			d, err = b.admitPlanDecision(ps, &candidate)
		}
		*req = candidate
		return d, err
	}
}

// narrowsStartedDelivery reports whether the next request rules out the
// delivery the previous attempt was given. A request that is narrower on paper
// but still admits that delivery is not a retry: Plex clients follow a
// direct-stream decision with a start request that drops direct play, and a
// shared bitrate cap moves between two calls of one start.
func narrowsStartedDelivery(prev, next core.DecideOptions, d core.Decision, info core.MediaInfo) bool {
	copied := d.Kind == core.DecisionDirectPlay || d.VideoCopy
	if d.Kind == core.DecisionDirectPlay {
		if prev.DirectPlay && !next.DirectPlay {
			return true
		}
		if !prev.DirectPlay && prev.DirectStream && !next.DirectStream {
			return true
		}
	} else if d.VideoCopy && prev.DirectStream && !next.DirectStream {
		return true
	}
	if next.MaxHeight > 0 && (prev.MaxHeight == 0 || next.MaxHeight < prev.MaxHeight) {
		if _, height := startupVideo(info, d); height > next.MaxHeight {
			return true
		}
	}
	if next.MaxBitrateKbps > 0 && (prev.MaxBitrateKbps == 0 || next.MaxBitrateKbps < prev.MaxBitrateKbps) {
		delivered := d.BitrateKbps
		if delivered <= 0 && copied {
			delivered = transcode.SourceBitrateKbps(info)
		}
		// Tolerate minor cap jitter or rounding (within 5% of the delivered
		// rate); real fallback steps drop by a full quality rung.
		if delivered > 0 && delivered-next.MaxBitrateKbps > delivered/20 {
			return true
		}
	}
	return false
}

// Allow time for a client to detect a stalled start and request a fallback.
const startupRetryWindow = time.Minute

type startupRetryFailure struct {
	prefix string
	codec  string
	height int
}

// Some clients ask for a narrower delivery mode before stopping the first
// binding. Use that evidence for this admission and save it only when the
// old binding stops, after checking whether it delivered video in the interim.
func (b *Broker) noteClientStartupRetry(req frontend.PlanRequest, ps *core.PlaySession, previousID string) *startupRetryFailure {
	if !startupRecoverySurface(req.Protocol) || req.Intent.Estimate || req.Caps.StaticRead ||
		req.Intent.Queued || req.Intent.Options.UserSelectedQuality || req.Viewer == nil || req.Item == 0 || ps.Info.Video() == nil {
		return nil
	}
	nextOpts := req.Intent.Options
	if req.Caps.UploadBudgetCapKbps > 0 && nextOpts.MaxBitrateKbps == req.Caps.UploadBudgetCapKbps {
		// The server's shared upload budget imposed this bitrate cap; a drop
		// between calls reflects external traffic or another stream, not a
		// client retrying a failed video decode.
		nextOpts.MaxBitrateKbps = 0
	}
	var candidates []brokerSession
	revision := sourceRevision(ps)
	b.mu.Lock()
	for id, s := range b.sessions {
		if (previousID != "" && id != previousID) || s.public.ViewerID != req.Viewer.ID ||
			s.public.Protocol != req.Protocol || s.public.Device.ID != req.Device.ID ||
			s.public.Item != req.Item || s.outgoing || s.queued || s.caps.Version != req.Caps.Version ||
			(s.playID != ps.ID && (s.sourceETag == "" || s.sourceETag != revision)) {
			continue
		}
		candidates = append(candidates, *s)
	}
	b.mu.Unlock()
	var previous *brokerSession
	var delivered *core.PlaySession
	now := b.deps.Now()
	for i := range candidates {
		s := &candidates[i]
		prevPS := b.startupFailureSession(s)
		if prevPS == nil || !prevPS.MediaDelivered() || prevPS.Experience == nil || !prevPS.Experience.Requested {
			continue
		}
		at := s.public.StartedAt // Stamped by the same broker clock as now.
		if age := now.Sub(at); at.IsZero() || age < 0 || age > startupRetryWindow {
			continue
		}
		decision, info := s.decision, prevPS.Info
		if prevPS.DeliveryDecision != nil {
			decision = *prevPS.DeliveryDecision
		}
		if info.Video() == nil {
			info = ps.Info
		}
		if !narrowsStartedDelivery(s.opts, nextOpts, decision, info) {
			continue
		}
		if previous != nil {
			return nil // Multiple delivered attempts match this retry.
		}
		previous, delivered = s, prevPS
	}
	if previous == nil {
		return nil
	}
	codec, height := deliveredStartupVideo(delivered, previous.decision)
	if codec == "" || height <= 0 {
		return nil
	}
	failure := &startupRetryFailure{prefix: startupFailurePrefix(delivered), codec: codec, height: height}
	b.mu.Lock()
	defer b.mu.Unlock()
	if current := b.sessions[previous.public.ID]; current != nil && current.playID == previous.playID {
		current.startupRetryFailure = failure
		return failure
	}
	return nil
}

func (b *Broker) saveStartupRetryFailure(ctx context.Context, s *brokerSession) {
	if retry := s.startupRetryFailure; retry != nil {
		if ps := b.startupFailureSession(s); ps != nil && startupFailurePrefix(ps) == retry.prefix && !b.startupDeliveryTrouble(s, ps) {
			b.rememberStartupVideoFailure(ctx, s, retry.prefix, retry.codec, retry.height, "client narrowed startup delivery")
		}
	}
}
