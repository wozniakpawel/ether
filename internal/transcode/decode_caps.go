package transcode

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/textclip"
)

// decodeCapabilities is independent of encoder support. Unknown means software
// decode, while keeping the selected hardware encoder.
type decodeCapabilities interface {
	supports(core.HWAccel, *core.StreamInfo) bool
	reject(core.HWAccel, *core.StreamInfo)
}

type decodeKey struct {
	accel, device, codec, profile, pixel string
	depth                                int
	operation, variant                   string
}

type decodeObservation struct {
	probe decodeProbeFunc
	force bool
}

type decodeProbeFunc func(context.Context) (bool, string)

const maxDecodeVerdicts = 256

// sourceDecodeKey is the capability a source needs. Stored facts from an
// index (Radarr/Sonarr report codec and bit depth, never the profile or pixel
// format) are completed from codec and depth, so they share the verdict of an
// ffprobed source of the same format. See completeDecodeKey.
func sourceDecodeKey(hw core.HWAccel, v *core.StreamInfo) decodeKey {
	k, _ := completeDecodeKey(rawSourceDecodeKey(hw, v))
	return k
}

// rawSourceDecodeKey keeps exactly the facts the source carries.
func rawSourceDecodeKey(hw core.HWAccel, v *core.StreamInfo) decodeKey {
	device := hw.Device
	if hw.Name == AccelVAAPI && device == "" {
		device = DefaultVAAPIDevice
	}
	return decodeKey{accel: hw.Name, device: device, codec: strings.ToLower(v.Codec), profile: strings.ToLower(v.Profile), pixel: strings.ToLower(v.PixelFormat), depth: v.BitDepth}
}

// sourceChromaAssumed reports a source whose chroma subsampling is unknown and
// whose decode capability is therefore admitted as 4:2:0.
func sourceChromaAssumed(hw core.HWAccel, v *core.StreamInfo) bool {
	if v == nil {
		return false
	}
	_, assumed := completeDecodeKey(rawSourceDecodeKey(hw, v))
	return assumed
}

// completeDecodeKey fills a missing profile or pixel format from codec and bit
// depth, choosing the 4:2:0 sample that decodeSample can reproduce:
//
//	h264  8-bit → High,      yuv420p      10-bit → High 10, yuv420p10le
//	hevc  8-bit → Main,      yuv420p      10-bit → Main 10, yuv420p10le
//	vp9   8-bit → Profile 0, yuv420p      10-bit → Profile 2, yuv420p10le
//	av1   8/10  → Main
//	mpeg2 8-bit → Main,      yuv420p
//
// Each of these profiles is a superset of the lower 4:2:0 profiles of its
// codec, so a decoder that passes the sample decodes them too. A known profile
// with an unknown pixel format is exact, because every sampled profile is
// 4:2:0. With both unknown, chroma is assumed to be 4:2:0 (assumed=true): a
// 4:2:2 or 4:4:4 source then fails hardware decoder setup, which the session
// detects before any output and retries in software (see
// Manager.rememberUnsupportedSource). Unknown depth, 12-bit, other codecs and
// MPEG-4 Part 2 (whose hardware support is too uneven to infer) are left as
// they are, which keeps software decode.
func completeDecodeKey(k decodeKey) (out decodeKey, assumed bool) {
	if k.profile != "" && k.pixel != "" {
		return k, false
	}
	codec := NormalizeCodec(k.codec)
	depth := k.depth
	if depth == 0 {
		switch k.pixel {
		case "yuv420p", "nv12", "yuvj420p":
			depth = 8
		case "yuv420p10le", "p010le":
			depth = 10
		}
	}
	var profile string
	switch {
	case depth != 8 && depth != 10:
		return k, false
	case codec == "h264" && depth == 8:
		profile = "high"
	case codec == "h264":
		profile = "high 10"
	case codec == "hevc" && depth == 8:
		profile = "main"
	case codec == "hevc":
		profile = "main 10"
	case codec == "vp9" && depth == 8:
		profile = "profile 0"
	case codec == "vp9":
		profile = "profile 2"
	case codec == "av1":
		profile = "main"
	case codec == "mpeg2video" && depth == 8:
		profile = "main"
	default:
		return k, false
	}
	pixel := "yuv420p"
	if depth == 10 {
		pixel = "yuv420p10le"
	}
	out = k
	out.codec, out.depth = codec, depth
	switch {
	case k.pixel == "" && k.profile == "":
		out.profile, out.pixel, assumed = profile, pixel, true
	case k.pixel == "":
		out.pixel = pixel
	default:
		out.profile = profile
	}
	// Admit only a combination decodeSample reproduces, for example never a
	// 4:2:2 pixel format or a High 4:2:2 profile.
	if enc, _, _ := decodeSample(out); enc == "" {
		return k, false
	}
	return out, assumed
}

func (s runSpec) canGPUDecode() bool {
	switch s.Accel.Name {
	case AccelVAAPI, AccelQSV, AccelNVENC, AccelVideoToolbox, AccelAMF:
	default:
		return false
	}
	return !s.SoftwareDecode && s.Features.decodeAllowed(s.Accel, s.Info.Video(), 0, false)
}

// decodeAllowed applies the same device and source-format verdict to live
// ingest and VOD. Live ingest can still negotiate formats that the synthetic
// probe cannot reproduce, including inputs without stream metadata.
func (f features) decodeAllowed(hw core.HWAccel, v *core.StreamInfo, budget time.Duration, live bool) bool {
	allowed, _ := f.decodeAdmission(hw, v, budget, live)
	return allowed
}

// decodeAdmission also reports when software is selected by source format
// before attempting hardware, so live playback can report a normal CPU tune.
func (f features) decodeAdmission(hw core.HWAccel, v *core.StreamInfo, budget time.Duration, live bool) (allowed, softwareFormat bool) {
	if v == nil {
		return live, false
	}
	if f.decode == nil {
		softwareFormat := live && sourceDecodeKey(hw, v).codec == "mpeg4"
		return live && !softwareFormat, softwareFormat
	}
	if c, ok := f.decode.(*decodeProbeCache); ok {
		k := c.key(hw, v)
		supported, reason := c.requestDecode(k, budget)
		if supported || !live {
			return supported, false
		}
		if c.nonblocking {
			return false, true
		}
		detail := strings.TrimPrefix(reason, "stored: ")
		if reason == unsupportedDecodeReason || k.codec == "mpeg4" || unsupportedHardwareDecode(detail) {
			return false, true
		}
		// An unknown verdict may still negotiate hardware on the real input.
		return !strings.HasPrefix(detail, decodeFailurePrefix), false
	}
	return f.decode.supports(hw, v), false
}

// gpuDecodeRoute returns the API proven by the per-source decode probe. Older
// test doubles implement only decodeCapabilities, so established accelerators
// retain their canonical route.
func (s runSpec) gpuDecodeRoute(v *core.StreamInfo) string {
	if r, ok := s.Features.decode.(interface {
		route(core.HWAccel, *core.StreamInfo) string
	}); ok {
		if route := r.route(s.Accel, v); route != "" {
			return route
		}
	}
	switch s.Accel.Name {
	case AccelAMF:
		return "d3d11va"
	case AccelNVENC:
		return "cuda"
	default:
		return s.Accel.Name
	}
}

// A cache owns at most one short-lived worker. No work or processes are created
// at startup; supports enqueues unknown keys and returns immediately. Only
// argv construction for tone mapping may wait up to its admission budget.
// Queue and cache are bounded independently of the size of the library.
type decodeProbeCache struct {
	mu                   sync.Mutex
	results              map[decodeKey]bool
	unsupported          map[decodeKey]time.Time
	pending              map[decodeKey]chan struct{}
	reasons              map[decodeKey]string
	logged               map[decodeKey]bool
	pendingLogged        map[decodeKey]bool
	db                   *sql.DB
	log                  *slog.Logger
	onChange             func()
	build                string
	buildOnce            sync.Once
	node                 string
	goos                 string
	identity             func(context.Context) string
	deviceIdentity       string
	now                  func() time.Time
	probes               map[decodeKey]decodeProbeFunc
	retries              map[decodeKey]capabilityRetry
	lastConfirmation     map[decodeKey]time.Time
	toneRevision         uint64
	freshToneRevision    uint64
	force                map[decodeKey]bool
	retestAll            bool
	nonblocking          bool
	analysis             func(context.Context) (context.Context, func() bool)
	observed             map[decodeKey]decodeObservation
	skipStored           map[decodeKey]bool
	queue                []decodeKey
	running              bool
	ctx                  context.Context
	cancel               context.CancelFunc
	wg                   sync.WaitGroup
	runner               Runner
	ffmpeg, ffprobe, dir string
	doviTool             string
	encoders             map[string]bool
}

func newDecodeProbeCache(r Runner, ffmpeg, ffprobe, dir string, encoders map[string]bool) *decodeProbeCache {
	ctx, cancel := context.WithCancel(context.Background())
	return &decodeProbeCache{
		results: make(map[decodeKey]bool), pending: make(map[decodeKey]chan struct{}),
		reasons: make(map[decodeKey]string), logged: make(map[decodeKey]bool), pendingLogged: make(map[decodeKey]bool),
		now: time.Now, probes: make(map[decodeKey]decodeProbeFunc), retries: make(map[decodeKey]capabilityRetry),
		lastConfirmation: make(map[decodeKey]time.Time), force: make(map[decodeKey]bool),
		ctx: ctx, cancel: cancel, runner: r, ffmpeg: ffmpeg, ffprobe: ffprobe, dir: dir, encoders: encoders,
	}
}

func (c *decodeProbeCache) supports(hw core.HWAccel, v *core.StreamInfo) bool {
	ok, _ := c.requestDecode(c.key(hw, v), 0)
	return ok
}

func (c *decodeProbeCache) key(hw core.HWAccel, v *core.StreamInfo) decodeKey {
	k := sourceDecodeKey(hw, v)
	if !c.nonblocking {
		return k
	}
	k.variant = "1080p"
	if v.Width > 1920 || v.Height > 1080 {
		k.variant = "2160p"
	}
	profile := core.EffectiveDolbyVisionProfile(v)
	if profile == 5 {
		k.variant += ":dv5"
	} else if profile == 8 && v.DolbyVisionCompatibilityID == 1 {
		k.variant += ":dv81"
	} else if profile == 8 && v.DolbyVisionCompatibilityID == 4 {
		k.variant += ":dv84"
	} else if v.ColorTransfer == "arib-std-b67" || core.DolbyVisionBaseRange(v) == rangeHLG {
		k.variant += ":hlg"
	} else if v.ColorTransfer == "smpte2084" || core.DolbyVisionBaseRange(v) == rangeHDR10 {
		k.variant += ":hdr"
	}
	return k
}

// A validated verdict remains available while a controlled confirmation runs.
func (c *decodeProbeCache) request(k decodeKey, probe decodeProbeFunc, budget time.Duration) (bool, string) {
	return c.requestWithLegacy(k, k, probe, budget)
}

func (c *decodeProbeCache) requestWithLegacy(k, legacy decodeKey, probe decodeProbeFunc, budget time.Duration) (bool, string) {
	c.mu.Lock()
	if until, rejected := c.unsupported[k]; rejected && c.now().Before(until) {
		c.mu.Unlock()
		return false, unsupportedDecodeReason
	}
	ok, known := c.results[k]
	reason := c.reasons[k]
	if c.nonblocking {
		if (!known || !ok && !c.now().Before(c.retries[k].at)) && c.pending[k] == nil {
			// Playback only records an observation. The manager's idle worker
			// decides whether to queue a check and owns its cancellation.
			c.observeLocked(k, probe, false)
		}
		if !known || !ok && k.operation == "" && !strings.HasPrefix(strings.TrimPrefix(reason, "stored: "), decodeFailurePrefix) {
			// A missing sample encoder or an unverified fixture does not
			// overturn previously measured decode support.
			if _, exists := c.results[legacy]; exists {
				ok, reason = c.results[legacy], c.reasons[legacy]
			}
		}
		c.mu.Unlock()
		return ok, reason
	}
	if !known || (!ok && !c.now().Before(c.retries[k].at)) {
		if c.enqueueLocked(k, false) && probe != nil {
			c.probes[k] = probe
		}
	}
	done := c.pending[k]
	c.mu.Unlock()
	if ok || budget <= 0 || done == nil {
		return ok, reason
	}
	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case <-done:
		c.mu.Lock()
		defer c.mu.Unlock()
		if until, rejected := c.unsupported[k]; rejected && c.now().Before(until) {
			return false, unsupportedDecodeReason
		}
		return c.results[k], c.reasons[k]
	case <-timer.C:
		c.mu.Lock()
		if !c.pendingLogged[k] && c.log != nil {
			c.pendingLogged[k] = true
			c.log.Info("hardware capability probe pending", "operation", k.operation, "accel", k.accel, "codec", k.codec)
		}
		c.mu.Unlock()
	case <-c.ctx.Done():
	}
	return false, reason
}

func (c *decodeProbeCache) requestDecode(k decodeKey, budget time.Duration) (bool, string) {
	if c.nonblocking {
		legacy := k
		legacy.variant = ""
		return c.requestWithLegacy(k, legacy, nil, 0)
	}
	return c.request(k, nil, budget)
}

const unsupportedDecodeReason = "The graphics hardware does not support this video format"

// Keep runtime rejections separate from synthetic results. A smaller sample
// can pass even though playback exposed a constraint, and an in-flight probe
// must not erase that information. Reconsider it after a bounded interval.
func (f features) rememberUnsupportedDecode(hw core.HWAccel, v *core.StreamInfo) {
	c, ok := f.decode.(*decodeProbeCache)
	// A source admitted on assumed 4:2:0 chroma says nothing about the
	// format verdict other sources share; its release is remembered instead.
	if !ok || v == nil || v.Codec == "" || sourceChromaAssumed(hw, v) {
		return
	}
	k := c.key(hw, v)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.unsupported == nil {
		c.unsupported = make(map[decodeKey]time.Time)
	}
	now := c.now()
	if len(c.unsupported) >= 128 {
		var oldest decodeKey
		var expires time.Time
		for key, until := range c.unsupported {
			if expires.IsZero() || until.Before(expires) {
				oldest, expires = key, until
			}
		}
		delete(c.unsupported, oldest)
	}
	c.unsupported[k] = now.Add(slowLiveDecodeTTL)
}

// enqueueLocked starts at most one worker and deduplicates requests per key.
func (c *decodeProbeCache) enqueueLocked(k decodeKey, force bool) bool {
	if c.ctx.Err() != nil || c.pending[k] != nil {
		return false
	}
	limit := 16
	verdictLimit := 128
	if c.nonblocking {
		limit = 64
		verdictLimit = maxDecodeVerdicts
	}
	if _, known := c.results[k]; !known && (len(c.results)+len(c.pending) >= verdictLimit || len(c.queue) >= limit) {
		return false
	}
	c.force[k] = force
	c.pending[k] = make(chan struct{})
	c.queue = append(c.queue, k)
	if !c.running {
		c.running = true
		c.wg.Add(1)
		go c.work()
	}
	return true
}

func (c *decodeProbeCache) checkObserved() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, observation := range c.observed {
		if _, known := c.results[key]; !known && len(c.results) >= maxDecodeVerdicts {
			delete(c.observed, key)
			continue
		}
		if c.enqueueLocked(key, observation.force) {
			if observation.probe != nil {
				c.probes[key] = observation.probe
			}
			delete(c.observed, key)
		}
	}
}

func (c *decodeProbeCache) observeLocked(key decodeKey, probe decodeProbeFunc, force bool) {
	if _, known := c.results[key]; !known && len(c.results) >= maxDecodeVerdicts {
		return
	}
	if existing, ok := c.observed[key]; ok {
		if probe != nil {
			existing.probe = probe
		}
		existing.force = existing.force || force
		c.observed[key] = existing
		return
	}
	if len(c.observed) >= 128 {
		return
	}
	if c.observed == nil {
		c.observed = make(map[decodeKey]decodeObservation)
	}
	c.observed[key] = decodeObservation{probe: probe, force: force}
}

func (c *decodeProbeCache) supportsWithin(hw core.HWAccel, v *core.StreamInfo, budget time.Duration) bool {
	ok, _ := c.requestDecode(c.key(hw, v), budget)
	return ok
}

func (c *decodeProbeCache) reject(hw core.HWAccel, v *core.StreamInfo) {
	if v == nil {
		return
	}
	k := c.key(hw, v)
	c.mu.Lock()
	defer c.mu.Unlock()
	// The failing playback retries locally. Only a controlled probe can
	// change the verdict shared by other sessions.
	if c.now().Before(c.lastConfirmation[k]) {
		return
	}
	if c.nonblocking {
		c.observeLocked(k, nil, true)
		c.lastConfirmation[k] = c.now().Add(time.Minute)
	} else if c.results[k] && c.enqueueLocked(k, true) {
		c.lastConfirmation[k] = c.now().Add(time.Minute)
	}
}

func (c *decodeProbeCache) retryExpired() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, retry := range c.retries {
		if !c.now().Before(retry.at) {
			c.enqueueLocked(k, true)
		}
	}
}

func (c *decodeProbeCache) knownDecodeKeys(hw core.HWAccel) []decodeKey {
	if c == nil {
		return nil
	}
	device := hw.Device
	if hw.Name == AccelVAAPI && device == "" {
		device = DefaultVAAPIDevice
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var keys []decodeKey
	seen := make(map[decodeKey]bool)
	add := func(k decodeKey) {
		if k.operation == "" && k.accel == hw.Name && k.device == device && !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	for k := range c.results {
		add(k)
	}
	for k := range c.pending {
		add(k)
	}
	return keys
}

func (c *decodeProbeCache) enqueueForce(keys ...decodeKey) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, k := range keys {
		c.enqueueLocked(k, true)
	}
}

func (c *decodeProbeCache) useStoredResult(k decodeKey, force bool) bool {
	if force {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.retestAll {
		return true
	}
	if c.skipStored == nil {
		c.skipStored = make(map[decodeKey]bool)
	}
	if c.skipStored[k] {
		return true
	}
	c.skipStored[k] = true
	return false
}

func (c *decodeProbeCache) route(hw core.HWAccel, v *core.StreamInfo) string {
	k := c.key(hw, v)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.nonblocking {
		if until, rejected := c.unsupported[k]; rejected && c.now().Before(until) {
			return ""
		}
		if yes, known := c.results[k]; !known ||
			!yes && !strings.HasPrefix(strings.TrimPrefix(c.reasons[k], "stored: "), decodeFailurePrefix) {
			legacy := k
			legacy.variant = ""
			if _, exists := c.results[legacy]; exists {
				k = legacy
			}
		}
	}
	if !c.results[k] {
		return ""
	}
	reason := c.reasons[k]
	const marker = "hardware decode/download probe passed: "
	if i := strings.Index(reason, marker); i >= 0 {
		return strings.TrimSpace(reason[i+len(marker):])
	}
	switch hw.Name {
	case AccelAMF:
		return "d3d11va"
	case AccelNVENC:
		return "cuda"
	default:
		return hw.Name
	}
}

func (c *decodeProbeCache) close() {
	c.mu.Lock()
	c.cancel()
	c.mu.Unlock()
	c.wg.Wait()
}

func (c *decodeProbeCache) work() {
	defer c.wg.Done()
	for {
		c.mu.Lock()
		if len(c.queue) == 0 || c.ctx.Err() != nil {
			c.running = false
			c.mu.Unlock()
			return
		}
		k := c.queue[0]
		c.queue = c.queue[1:]
		force, probe := c.force[k], c.probes[k]
		c.mu.Unlock()
		ok, reason, retry, known, complete := c.checkOne(k, force, probe)
		if !complete {
			c.mu.Lock()
			c.running = false
			for key, done := range c.pending {
				close(done)
				delete(c.pending, key)
			}
			c.queue = nil
			clear(c.probes)
			clear(c.force)
			c.mu.Unlock()
			return
		}
		if !known {
			if c.ctx.Err() == nil {
				c.mu.Lock()
				if previous := c.retries[k]; previous.attempts > retry.attempts {
					retry = previous
				}
				c.mu.Unlock()
				if ok {
					retry = capabilityRetry{}
				} else {
					retry.attempts = min(retry.attempts+1, 8)
					retry.at = c.now().Add(time.Minute << (retry.attempts - 1))
				}
				// A sample that could not be constructed or verified does not
				// establish hardware failure. Retry it in memory.
				if k.operation != "" || ok || strings.HasPrefix(reason, decodeFailurePrefix) {
					c.saveResult(k, ok, reason, retry)
				}
			}
		}
		c.mu.Lock()
		published := c.ctx.Err() == nil
		if published {
			if k.operation != "" && (c.results[k] != ok || (ok && capabilityMethod(c.reasons[k]) != capabilityMethod(reason))) {
				c.toneRevision++
				if _, previouslyKnown := c.results[k]; !known || previouslyKnown {
					c.freshToneRevision++
				}
			}
			c.results[k], c.reasons[k] = ok, reason
			if ok {
				delete(c.retries, k)
			} else {
				c.retries[k] = retry
			}
			c.logResult(k, ok, reason)
		}
		close(c.pending[k])
		delete(c.pending, k)
		delete(c.force, k)
		delete(c.probes, k)
		onChange := c.onChange
		c.mu.Unlock()
		if published && onChange != nil {
			onChange()
		}
	}
}

func (c *decodeProbeCache) checkOne(k decodeKey, force bool, probe decodeProbeFunc) (ok bool, reason string, retry capabilityRetry, known, complete bool) {
	tryStored := c.useStoredResult(k, force)
	for c.ctx.Err() == nil {
		quiet := c.ctx
		finish := func() bool { return c.ctx.Err() == nil }
		if c.analysis != nil {
			quiet, finish = c.analysis(c.ctx)
			if finish == nil {
				break
			}
		}
		c.buildOnce.Do(func() { c.identifyBuildFor(quiet) })
		if tryStored && quiet.Err() == nil {
			ok, reason, retry, known = c.loadResult(k)
		}
		if !known && quiet.Err() == nil {
			if probe == nil {
				ok, reason = c.probe(quiet, k)
			} else {
				ok, reason = probe(quiet)
			}
		}
		if finish() {
			return ok, reason, retry, known, true
		}
		// Playback preempted this sample. It established no device verdict.
	}
	return false, "", capabilityRetry{}, false, false
}

// Only profiles whose synthetic encoding we can reproduce are admitted. Missing
// profile/pixel facts and unavailable software encoders conservatively stay on
// software decode. In particular, never test 4:2:0 and reuse it for 4:2:2/4:4:4.
func decodeSample(k decodeKey) (encoder, pixel, profile string) {
	depth := k.depth
	if depth == 0 {
		switch k.pixel {
		case "yuv420p", "nv12", "yuvj420p":
			depth = 8
		case "yuv420p10le", "p010le":
			depth = 10
		default:
			return
		}
	}
	if depth == 8 && (k.pixel == "yuv420p" || k.pixel == "nv12" || k.pixel == "yuvj420p") {
		pixel = "yuv420p"
	}
	if depth == 10 && (k.pixel == "yuv420p10le" || k.pixel == "p010le") {
		pixel = "yuv420p10le"
	}
	if pixel == "" {
		return
	}
	switch k.codec {
	case "h264":
		encoder = "libx264"
		switch k.profile {
		case "baseline", "constrained baseline":
			profile = "baseline"
		case "main":
			profile = "main"
		case "high":
			profile = "high"
		case "high 10":
			profile = "high10"
		default:
			return "", "", ""
		}
		if (depth > 8) != (profile == "high10") {
			return "", "", ""
		}
	case "hevc":
		encoder = "libx265"
		if k.profile == "main" && depth == 8 {
			profile = "main"
		} else if k.profile == "main 10" && depth == 10 {
			profile = "main10"
		} else {
			return "", "", ""
		}
	case "vp9":
		encoder = "libvpx-vp9"
		if k.profile == "profile 0" && depth == 8 {
			profile = "0"
		} else if k.profile == "profile 2" && depth == 10 {
			profile = "2"
		} else {
			return "", "", ""
		}
	case "av1":
		if k.profile != "main" {
			return "", "", ""
		}
		encoder = "libaom-av1"
		profile = "0"
	case "mpeg4":
		if depth != 8 {
			return "", "", ""
		}
		encoder = "mpeg4"
		switch k.profile {
		case "simple profile":
			profile = "0"
		case "advanced simple profile":
			profile = "15"
		default:
			return "", "", ""
		}
	case "mpeg2video":
		if depth != 8 {
			return "", "", ""
		}
		encoder = "mpeg2video"
		switch k.profile {
		case "main":
			profile = "4"
		case "simple":
			profile = "5"
		default:
			return "", "", ""
		}
	default:
		return "", "", ""
	}
	return
}

const decodeFailurePrefix = "hardware decode/download probe failed: "

func (c *decodeProbeCache) probe(ctx context.Context, k decodeKey) (bool, string) {
	enc, pixel, profile := decodeSample(k)
	if enc == "libaom-av1" && !c.encoders[enc] { // Ether's own ffmpeg has only the other
		enc = "libsvtav1"
	}
	if enc == "" || !c.encoders[enc] {
		return false, "unsupported source profile or missing sample encoder"
	}
	dir, err := os.MkdirTemp(c.dir, "decode-probe-")
	if err != nil {
		return false, "cannot create decode sample directory"
	}
	defer os.RemoveAll(dir)
	dolbyProfile := dolbyDecodeSampleProfile(k.variant)
	sample := filepath.Join(dir, "sample.mkv")
	if dolbyProfile != "" {
		if c.doviTool == "" || enc != "libx265" {
			return false, "Dolby Vision sample generator unavailable"
		}
		sample = filepath.Join(dir, "sample.hevc")
	}
	ctx, cancel := context.WithTimeout(ctx, hardwareTestLimit(ctx, 8*time.Second))
	defer cancel()
	detail := ""
	run := func(args []string) bool {
		var stderr bytes.Buffer
		err := c.runner.Run(ctx, Command{Path: c.ffmpeg, Args: append([]string{"-hide_banner", "-nostdin", "-loglevel", "error", "-xerror", "-abort_on", "empty_output", "-threads", "1", "-filter_threads", "1"}, args...), Stderr: &stderr, Background: true, hardwareProbe: true})
		detail = strings.TrimSpace(stderr.String())
		if len(detail) > 500 {
			detail = textclip.Bytes(detail, 500)
		}
		if err != nil && detail == "" {
			detail = err.Error()
		}
		return err == nil && (contains(args, "libsvtav1") || probeStderrClean(stderr.String()))
	}
	size := "256x256"
	switch {
	case strings.HasPrefix(k.variant, "2160p"):
		size = "3840x2160"
	case strings.HasPrefix(k.variant, "1080p"):
		size = "1920x1080"
	}
	args := []string{"-f", "lavfi", "-i", "color=size=" + size + ":rate=25,format=" + pixel, "-frames:v", "2", "-an", "-c:v", enc, "-threads", "1", "-pix_fmt", pixel, "-profile:v", profile}
	switch {
	case strings.HasSuffix(k.variant, ":hdr"), dolbyProfile == "8.1":
		args = append(args, "-color_primaries", "bt2020", "-colorspace", "bt2020nc", "-color_trc", "smpte2084")
	case strings.HasSuffix(k.variant, ":hlg"), dolbyProfile == "8.4":
		args = append(args, "-color_primaries", "bt2020", "-colorspace", "bt2020nc", "-color_trc", "arib-std-b67")
	}
	switch enc {
	case "libx264":
		args = append(args, "-preset", "ultrafast")
		if profile == "main" {
			args = append(args, "-x264-params", "cabac=1")
		}
		if profile == "high" || profile == "high10" {
			args = append(args, "-x264-params", "cabac=1:8x8dct=1")
		}
	case "libx265":
		args = append(args, "-preset", "ultrafast", "-x265-params", "pools=none:frame-threads=1:log-level=error")
	case "libsvtav1":
		args = append(args, "-preset", "12", "-svtav1-params", "lp=1")
	case "libaom-av1":
		args = append(args, "-cpu-used", "8")
	case "libvpx-vp9":
		args = append(args, "-deadline", "realtime", "-cpu-used", "8")
	}
	if !run(append(args, "-y", sample)) {
		return false, "sample encoding failed: " + detail
	}
	if dolbyProfile != "" {
		sample = c.injectDolbyDecodeMetadata(ctx, dir, sample, dolbyProfile)
		if sample == "" {
			return false, "Dolby Vision sample generation or RPU validation failed"
		}
	}
	// Verify what the software encoder actually emitted; -profile is often a
	// ceiling (x264 can emit Baseline when asked for High).
	var facts bytes.Buffer
	entries := "stream=codec_name,profile,pix_fmt"
	if c.nonblocking {
		entries += ",width,height,color_transfer"
	}
	if err := c.runner.Run(ctx, Command{Path: c.ffprobe, Args: []string{"-v", "error", "-select_streams", "v:0", "-show_entries", entries, "-of", "json", sample}, Stdout: &facts, Background: true}); err != nil {
		return false, "sample encode or profile verification failed"
	}
	var generated struct {
		Streams []struct {
			Codec    string `json:"codec_name"`
			Profile  string `json:"profile"`
			Pixel    string `json:"pix_fmt"`
			Width    int    `json:"width"`
			Height   int    `json:"height"`
			Transfer string `json:"color_transfer"`
		} `json:"streams"`
	}
	if json.Unmarshal(facts.Bytes(), &generated) != nil || len(generated.Streams) != 1 {
		return false, "sample encode or profile verification failed"
	}
	actual := generated.Streams[0]
	expectedProfile := k.profile
	if expectedProfile == "baseline" {
		expectedProfile = "constrained baseline"
	}
	if actual.Codec != k.codec || strings.ToLower(actual.Profile) != expectedProfile || actual.Pixel != pixel {
		return false, "sample encode or profile verification failed"
	}
	if c.nonblocking && !decodeSampleMatchesSizeAndTransfer(size, actual.Width, actual.Height, actual.Transfer, k.variant) {
		return false, "sample size or color transfer verification failed"
	}
	accel, frame := k.accel, k.accel
	switch k.accel {
	case AccelNVENC:
		accel, frame = "cuda", "cuda"
	case AccelVideoToolbox:
		frame = "videotoolbox_vld"
	case AccelVAAPI, AccelQSV:
	case AccelAMF:
		// Prefer D3D11 surfaces because the AMF encoder and Jellyfin's D3D11
		// VPP filters can consume them without a download. DXVA2 remains a
		// useful decode-only route when that codec/profile is rejected by
		// D3D11VA; filtering then deliberately stays in software.
		for _, route := range []struct{ accel, frame string }{{"d3d11va", "d3d11"}, {"dxva2", "dxva2_vld"}} {
			probeArgs := []string{"-hwaccel", route.accel, "-hwaccel_output_format", route.frame}
			if k.device != "" {
				probeArgs = append(probeArgs, "-hwaccel_device", k.device)
			}
			download := "nv12"
			if pixel == "yuv420p10le" {
				download = "p010le"
			}
			probeArgs = append(probeArgs, "-i", sample, "-frames:v", "2", "-an", "-vf", "hwdownload,format="+download, "-f", "null", "-")
			if run(probeArgs) {
				return true, "hardware decode/download probe passed: " + route.accel
			}
		}
		return false, decodeFailurePrefix + detail
	default:
		return false, "sample encode or profile verification failed"
	}
	args = []string{"-hwaccel", accel, "-hwaccel_output_format", frame}
	if k.device != "" {
		if k.accel == AccelQSV {
			args = append([]string{"-qsv_device", k.device}, args...)
		} else {
			args = append(args, "-hwaccel_device", k.device)
		}
	}
	download := hwDownloadFormat(k)
	// hwdownload requires actual hardware frames: a successful software fallback
	// into the null muxer alone would otherwise falsely report support.
	args = append(args, "-i", sample, "-frames:v", "2", "-an", "-vf", "hwdownload,format="+download, "-f", "null", "-")
	if run(args) {
		return true, "hardware decode/download probe passed"
	}
	if k.accel == AccelQSV && c.goos == "windows" && k.device == "" {
		// Some Windows Intel drivers decode into QSV surfaces but cannot
		// download them. Try the same adapter's D3D11 decoder and download
		// before declining hardware decode for software-filter graphs.
		args = []string{"-init_hw_device", intelD3D11Device, "-hwaccel", "d3d11va", "-hwaccel_device", "dx",
			"-hwaccel_output_format", "d3d11", "-i", sample, "-frames:v", "2", "-an", "-vf", "hwdownload,format=" + download, "-f", "null", "-"}
		if run(args) {
			return true, "hardware decode/download probe passed: d3d11va"
		}
	}
	return false, decodeFailurePrefix + detail
}

// hwDownloadFormat is the system-memory format the decode probe downloads
// a source's hardware frames to.
func hwDownloadFormat(k decodeKey) string {
	if _, pixel, _ := decodeSample(k); pixel == "yuv420p10le" {
		return "p010le"
	}
	if k.depth > 8 || k.pixel == "yuv420p10le" || k.pixel == "p010le" {
		return "p010le"
	}
	return "nv12"
}

func decodeInitFailure(stderr string, spec runSpec) bool {
	if spec.SoftwareDecode || !spec.usesHardwarePipeline() {
		return false
	}
	if unsupportedHardwareDecode(stderr) {
		return true
	}
	l := strings.ToLower(stderr)
	for _, marker := range []string{"no support for codec", "failed setup for format", "impossible to convert between the formats", "failed to initialise vaapi", "failed to initialize vaapi", "hardware accelerator failed to decode", "failed to get number of decode surfaces"} {
		if strings.Contains(l, marker) {
			return true
		}
	}
	return false
}

// sourceDecodeRefused reports a decoder that rejected the source format, as
// opposed to a device that could not be opened.
func sourceDecodeRefused(stderr string) bool {
	return unsupportedHardwareDecode(stderr) ||
		!(hardwareInitCheck{device: true}).failed(stderr) && strings.Contains(strings.ToLower(stderr), "failed setup for format")
}

// Match decoder capability diagnostics, rather than generic setup, filter,
// encoder, or device failures (which can also contain "unsupported").
func unsupportedHardwareDecode(stderr string) bool {
	if (hardwareInitCheck{device: true}).failed(stderr) {
		return false
	}
	for _, line := range strings.Split(strings.ToLower(stderr), "\n") {
		for _, marker := range []string{
			"no support for codec",
			"no support for this codec",
			"failed to find a usable hardware profile",
			"unsupported codec or profile",
		} {
			if strings.Contains(line, marker) {
				return true
			}
		}
		decodeContext := strings.Contains(line, "decoder") || strings.Contains(line, "decode") ||
			strings.Contains(line, "nvdec") || strings.Contains(line, "vaprofile")
		if decodeContext && (strings.Contains(line, "unsupported profile") ||
			strings.Contains(line, "profile is not supported") ||
			strings.Contains(line, "codec is not supported") ||
			strings.Contains(line, "unsupported chroma format")) {
			return true
		}
	}
	return false
}

// probeStderrClean reports whether a probe's stderr holds no FFmpeg error.
// libva prints "libva info: …" banner lines to stderr whatever FFmpeg's log
// level, so on Intel and AMD Linux hosts every VAAPI and QSV probe would
// otherwise read as failed and decoding would fall back to the CPU.
func probeStderrClean(stderr string) bool {
	for _, line := range strings.Split(stderr, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "libva info:") {
			continue
		}
		return false
	}
	return true
}
