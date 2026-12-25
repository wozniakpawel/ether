package transcode

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	vaapiMinimumFactor = 1.2
	vaapiCPUStreams    = 2
	vaapiHighCPU       = 75
	vaapiMinimumHeight = 480
	vaapiRetryMin      = 15 * time.Second
	vaapiRetryMax      = 2 * time.Minute
)

var errCalibrationDeferred = errors.New("hardware capacity unavailable for calibration")

type calibrationCommands struct {
	load     hardwareLoad
	device   string
	deferred bool
}

// Release the idle analysis slot before retrying so other analysis can run.
func waitCalibrationRetry(ctx context.Context) {
	timer := time.NewTimer(vaapiRetryMin)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
}

type vaapiSpeedKey struct {
	vaapiToneKey
	input, output int
	fps           float64
}

type vaapiSpeedResult struct {
	method         vaapiToneMethod
	cpu, gpu       float64
	revision       uint64
	restored       bool
	softwareDecode bool
	cpuScale       bool
	liveSDR        bool
	incomplete     bool // at least one calibration route timed out
}

func (r vaapiSpeedResult) current(st *hardwareState) bool {
	// A proven CPU mapper with hardware scaling does not depend on the
	// hardware tone-mapper capability cache.
	if r.restored {
		// Loading a stored capability verdict for the first time does not
		// invalidate speeds measured against the same hardware identity.
		if cache, ok := st.feat.decode.(*decodeProbeCache); ok {
			cache.mu.Lock()
			defer cache.mu.Unlock()
			return cache.freshToneRevision == 0
		}
	}
	return r.revision == st.toneCapabilityRevision() || r.method == "" && r.cpuScale && r.cpu >= vaapiMinimumFactor
}

type VAAPIToneDecision struct {
	Route          string  `json:"route"`
	Output         int     `json:"output"`
	CPU            float64 `json:"cpu,omitempty"`
	GPU            float64 `json:"gpu,omitempty"`
	method         vaapiToneMethod
	key            vaapiSpeedKey
	contended      bool
	activeCPU      int
	activeGPU      int
	cpuBusy        bool
	projectedCPU   float64
	projectedGPU   float64
	speed          float64
	softwareDecode bool
	cpuScale       bool
}

type vaapiSpeedEntry struct {
	done       chan struct{}
	result     vaapiSpeedResult
	resumed    bool
	retryAt    time.Time
	retryDelay time.Duration
}

type vaapiSpeedCache struct {
	m            *Manager
	hw           *hardwareState
	ctx          context.Context
	cancel       context.CancelFunc
	mu           sync.Mutex
	wg           sync.WaitGroup
	runs         map[vaapiSpeedKey]*vaapiSpeedEntry
	observed     map[vaapiSpeedKey]bool
	usual        usualSpeeds
	liveSDR      *vaapiSpeedEntry
	liveSDRScope context.Context
	last         *VAAPIToneDecision
}

func newVAAPISpeedCache(m *Manager) *vaapiSpeedCache {
	var st *hardwareState
	if m != nil {
		st = m.state.Load()
	}
	return newVAAPISpeedCacheFor(m, st)
}

func newVAAPISpeedCacheFor(m *Manager, st *hardwareState) *vaapiSpeedCache {
	ctx, cancel := context.WithCancel(context.Background())
	return &vaapiSpeedCache{m: m, hw: st, ctx: ctx, cancel: cancel,
		runs: make(map[vaapiSpeedKey]*vaapiSpeedEntry)}
}

func (c *vaapiSpeedCache) state() *hardwareState {
	if c != nil && c.hw != nil {
		return c.hw
	}
	if c != nil {
		return c.m.currentHardware()
	}
	return emptyHardwareState
}

func (c *vaapiSpeedCache) close() {
	c.mu.Lock()
	c.cancel()
	c.mu.Unlock()
	c.wg.Wait()
}

func vaapiResolutionClass(w, h int) int {
	switch {
	case w <= 854 && h <= vaapiMinimumHeight:
		return vaapiMinimumHeight
	case w <= 1280 && h <= 720:
		return 720
	case w <= 1920 && h <= 1080:
		return 1080
	default:
		return 2160
	}
}

func (st *hardwareState) toneCapabilityRevision() uint64 {
	if st != nil {
		if c, ok := st.feat.decode.(*decodeProbeCache); ok {
			c.mu.Lock()
			defer c.mu.Unlock()
			return c.toneRevision
		}
	}
	return 0
}

// measured returns a completed result without starting a benchmark.
func (c *vaapiSpeedCache) measured(key vaapiSpeedKey) (vaapiSpeedResult, bool) {
	c.mu.Lock()
	entry := c.runs[key]
	live := key == liveSDRKey && c.liveSDR != nil
	if live {
		entry = c.liveSDR
	}
	if entry == nil {
		c.mu.Unlock()
		return vaapiSpeedResult{}, false
	}
	select {
	case <-entry.done:
		res := entry.result
		c.mu.Unlock()
		return res, !res.incomplete && (live || res.current(c.state()))
	default:
		c.mu.Unlock()
		return vaapiSpeedResult{}, false
	}
}

// measuredLowerUnavailable reports whether this tone-map resolution class or
// any smaller output class for the same input and encoder has already been
// measured below real-time admission while idle.
func (c *vaapiSpeedCache) measuredLowerUnavailable(key vaapiSpeedKey, vulkanUnavailable bool) (vaapiSpeedResult, bool) {
	for _, out := range []int{vaapiMinimumHeight, 720, 1080, 2160} {
		if out > key.output {
			continue
		}
		candidate := key
		candidate.output = out
		result, ok := c.measured(candidate)
		if !ok {
			continue
		}
		if vulkanUnavailable && (result.method == "" || result.method.usesVulkan()) {
			continue
		}
		if choice := result.choose(out, false, 0, 0); choice.Route == "unavailable" && !choice.contended {
			return result, true
		}
	}
	return vaapiSpeedResult{}, false
}

// Start calibration on demand. Serial measurements avoid benchmarking routes
// against other calibration jobs.
func (c *vaapiSpeedCache) demand(key vaapiSpeedKey) (vaapiSpeedResult, <-chan struct{}) {
	if c.m.opts.hardwareCachePath != "" || c.m.opts.hardwareSource != nil {
		if result, ok := c.measured(key); ok {
			return result, nil
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		c.observeLocked(key)
		return vaapiSpeedResult{}, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.demandLocked(key, true)
}

func (c *vaapiSpeedCache) observeLocked(key vaapiSpeedKey) {
	if c.observed == nil {
		c.observed = make(map[vaapiSpeedKey]bool)
	}
	if len(c.observed) < 128 {
		c.observed[key] = true
	}
}

func (c *vaapiSpeedCache) checkObserved() {
	c.mu.Lock()
	defer c.mu.Unlock()
	// Serial calibration already owns an idle gate. Start at most one new
	// demand per scheduler pass so this queue remains bounded under churn.
	for key := range c.observed {
		if entry := c.runs[key]; entry != nil && entry.result.incomplete &&
			entry.result.revision == c.state().toneCapabilityRevision() && c.m.now().Before(entry.retryAt) {
			continue
		}
		c.demandLocked(key, true)
		delete(c.observed, key)
		break
	}
}

func (c *vaapiSpeedCache) demandLocked(key vaapiSpeedKey, sessionDemand bool) (vaapiSpeedResult, <-chan struct{}) {
	st := c.state()
	if key == liveSDRKey && c.liveSDR != nil {
		return c.liveSDR.result, c.liveSDR.done
	}
	var retryDelay time.Duration
	if entry := c.runs[key]; entry != nil {
		select {
		case <-entry.done:
			switch {
			case entry.result.incomplete:
				if !sessionDemand {
					return entry.result, entry.done
				}
				if entry.result.revision == st.toneCapabilityRevision() {
					if c.m.now().Before(entry.retryAt) {
						return entry.result, entry.done
					}
					retryDelay = entry.retryDelay
				}
			case entry.result.current(st):
				if higher, ok := higherToneSpeedKey(key, entry.result); ok {
					if entry.result.restored && !entry.resumed {
						// A shutdown may have interrupted the climb to a higher rung.
						entry.resumed = true
						c.demandLocked(higher, false)
					} else if sessionDemand && c.runs[higher] != nil {
						// An unmeasured higher rung opens at the lower rung.
						// Demand for playback there still lets calibration recover.
						c.demandLocked(higher, true)
					}
				}
				return entry.result, entry.done
			}
		default:
			return entry.result, entry.done
		}
	}
	if c.ctx.Err() != nil {
		return vaapiSpeedResult{}, nil
	}
	entry := &vaapiSpeedEntry{done: make(chan struct{})}
	c.runs[key] = entry
	c.wg.Go(func() {
		defer func() {
			close(entry.done)
			c.m.hardwareSpeedRevision.Add(1)
		}()
		for {
			method := c.toneMethod(key)
			revision := st.toneCapabilityRevision()
			ctx, finish := c.m.waitForHardwareAnalysis(c.ctx)
			if finish == nil {
				return
			}
			if c.m.opts.hardwareCachePath != "" && !c.m.currentHardwareContains(st) {
				finish()
				return
			}
			result, failure := c.benchmark(ctx, key, method, revision)
			if !finish() {
				// Preemption is neither a failed benchmark nor a measurement.
				// Retry this same pending entry on the next idle interval.
				continue
			}
			if errors.Is(failure, errCalibrationDeferred) {
				waitCalibrationRetry(c.ctx)
				continue
			}
			c.mu.Lock()
			entry.result = result
			if result.incomplete {
				entry.retryDelay = min(vaapiRetryMax, max(vaapiRetryMin, 2*retryDelay))
				entry.retryAt = c.m.now().Add(entry.retryDelay)
				if c.m.opts.hardwareCachePath != "" {
					c.observeLocked(key)
				}
			}
			c.mu.Unlock()
			if failure != nil {
				c.m.log.Warn("hardware tone-map calibration failed", "accel", st.hw.Name, "sourceRange", key.source,
					"encoder", key.encoder, "tenBit", key.tenBit, "fullRange", key.full,
					"input", key.input, "output", key.output, "err", failure)
			}
			if result.incomplete {
				return
			}
			if (failure == nil || result.cpu > 0 && result.gpu > 0) &&
				(result.method != "" || result.cpuScale) {
				c.saveMeasurement(key, result)
			}
			if higher, ok := higherToneSpeedKey(key, result); ok {
				c.mu.Lock()
				c.demandLocked(higher, false)
				c.mu.Unlock()
			}
			return
		}
	})
	return vaapiSpeedResult{}, entry.done
}

func higherToneSpeedKey(key vaapiSpeedKey, result vaapiSpeedResult) (vaapiSpeedKey, bool) {
	if key.input == 2160 {
		switch {
		case key.output == 720:
			key.output = 1080
			return key, true
		case key.output == 1080 && max(result.cpu, result.gpu) >= vaapiMinimumFactor:
			key.output = 2160
			return key, true
		}
	}
	return key, false
}

func vaapiCPUToneFilter(f features, tenBit bool) string {
	if !tenBit && f.hasFilter("tonemapx") {
		return "format=yuv420p10le,tonemapx=tonemap=hable:desat=0:t=bt709:m=bt709:p=bt709:format=yuv420p"
	}
	if f.hasFilter("zscale") && f.hasFilter("tonemap") {
		filter, _ := cpuToneMap(f)
		return filter
	}
	return ""
}

func vaapiToneScaleDownload(w, h int) []string {
	return []string{vaapiScale(w, h, "p010le"), "hwdownload", "format=p010le"}
}

func (c *vaapiSpeedCache) toneMethod(key vaapiSpeedKey) vaapiToneMethod {
	st := c.state()
	switch st.hw.Name {
	case AccelQSV:
		hw := st.hw
		hw.Encoders = []string{key.encoder}
		if st.feat.qsvToneMap != nil {
			return vaapiToneMethod(qsvToneMethodAt(st.feat, hw, true, key.input))
		}
	case AccelVAAPI:
		if st.feat.vaapiToneMap != nil {
			candidate := key.vaapiToneKey
			candidate.probeHeight = key.input
			return st.feat.vaapiToneMap(candidate)
		}
	}
	return ""
}

func (c *vaapiSpeedCache) benchmark(ctx context.Context, key vaapiSpeedKey, method vaapiToneMethod, revision uint64) (vaapiSpeedResult, error) {
	return c.benchmarkRoutes(ctx, key, method, revision, false)
}

func (c *vaapiSpeedCache) benchmarkRoutes(ctx context.Context, key vaapiSpeedKey, method vaapiToneMethod, revision uint64, liveCalibration bool) (result vaapiSpeedResult, err error) {
	m := c.m
	st := c.state()
	w, h := (key.output*16+8)/9, key.output
	// Both routes encode on the device. Charge the output being measured.
	commands := &calibrationCommands{
		load: hardwareLoad{width: w, height: h, tenBit: key.tenBit}, device: st.hw.Device,
	}
	var timeout error
	defer func() {
		if commands.deferred {
			// A timed-out subprocess may have put the device in cooldown.
			// Preserve that measurement failure if a later route was refused.
			if timeout != nil {
				result, err = vaapiSpeedResult{revision: revision, incomplete: true}, timeout
			} else {
				result, err = vaapiSpeedResult{}, errCalibrationDeferred
			}
			return
		}
		result.incomplete = timeout != nil || errors.Is(err, context.DeadlineExceeded)
		if timeout != nil && !errors.Is(err, context.DeadlineExceeded) {
			err = errors.Join(err, timeout)
		}
	}()
	d := hwDetector{runner: m.runner, ffmpeg: st.ffmpeg, log: m.log, background: !liveCalibration, vaapiVulkan: st.feat.vaapiVulkan, calibration: commands}
	if err := ctx.Err(); err != nil {
		return vaapiSpeedResult{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var failure error
	dir, err := os.MkdirTemp(m.tempDir, "vaapi-speed-")
	if err != nil {
		return vaapiSpeedResult{revision: revision}, fmt.Errorf("create sample directory: %w", err)
	}
	defer os.RemoveAll(dir)
	const seconds = 3
	sample := filepath.Join(dir, "hdr.mkv")
	prefix := []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-xerror", "-abort_on", "empty_output"}
	fps := max(30, key.fps)
	src := vaapiHDRSample(key.vaapiToneKey, key.input*16/9, key.input, seconds, fps)
	args := append(prefix, "-f", "lavfi", "-i", src, "-c:v", "libx265", "-preset", "ultrafast",
		"-x265-params", "pools=4:frame-threads=2:log-level=error"+vaapiHDRMetadata(key.source), sample)
	if err := d.testRun(ctx, args); err != nil {
		return vaapiSpeedResult{revision: revision}, fmt.Errorf("generate HDR sample: %w", errors.Join(err, ctx.Err()))
	}

	pic := picturePlan{w: w, h: h, tenBit: key.tenBit}
	spec := runSpec{Accel: st.hw, Rate: rateControl{TargetKbps: 5000}}
	codec := strings.TrimSuffix(key.encoder, "_"+st.hw.Name)
	encode := planEncodeArgs(spec, pic, key.encoder, codec, true)
	if st.hw.Name == AccelVAAPI && key.fps > 30 {
		encode = append(encode, "-bf", "0")
	}
	measure := func(input []string, chain string, software bool) (float64, error) {
		args := append(append([]string{}, prefix...), input...)
		if software || liveCalibration {
			threads := min(4, softwareThreadBudget(w, h, runtime.GOMAXPROCS(0)))
			if st.hw.Name == AccelVAAPI && key.fps > 30 {
				threads = 2 // Live relay's filter_complex_threads budget.
			}
			args = append(args, "-filter_threads", strconv.Itoa(threads))
		}
		args = append(args, "-i", sample, "-vf", chain, "-an")
		args = append(args, encode...)
		parser := progressParser{}
		var final Progress
		progress := &lineWriter{fn: func(line string) {
			if report, ok := parser.line(line); ok {
				final = report
			}
		}}
		elapsed, err := d.testRunTimed(ctx, append(args, "-progress", "pipe:1", "-f", "null", "-"), progress, 5*time.Second)
		if errors.Is(err, context.DeadlineExceeded) {
			timeout = fmt.Errorf("measure tone-map route: %w", context.DeadlineExceeded)
			return 0, errors.Join(err, timeout)
		}
		if err == nil && key.fps > 30 && final.Ended && final.Frame >= int64(seconds*fps)-1 && final.FPS > 0 {
			return final.FPS / fps, nil
		}
		if err == nil {
			return float64(seconds) / elapsed.Seconds(), err
		}
		return 0, err
	}
	guardedDecode := st.hw.Name == AccelVAAPI && !liveCalibration && key.input == 2160 &&
		amdVAAPIMain10Unsafe(vaapiDevice(st.hw))
	measureGPU := func(method vaapiToneMethod) (float64, error) {
		if method == "" || method.usesVulkan() && d.vaapiVulkan.unavailable() {
			return 0, nil
		}
		input, chain, _ := vaapiToneGraph(method, vaapiDevice(st.hw), w, h, !guardedDecode, key.tenBit, false)
		if st.hw.Name == AccelQSV {
			input, chain, _ = qsvToneMapGraph(qsvToneMapMethod(method), st.hw.Device, w, h)
			if st.hw.Device != "" && !contains(input, "-init_hw_device") {
				input = append([]string{"-qsv_device", st.hw.Device}, input...)
			}
		}
		rate, err := measure(input, strings.Join(chain, ","), qsvToneMapMethod(method) == qsvToneMapOpenCLUpload)
		if err != nil {
			return rate, fmt.Errorf("measure GPU route (%s): %w", method, err)
		}
		return rate, nil
	}
	pixel := "nv12"
	if key.tenBit {
		pixel = "p010le"
	}
	cpuInput := []string{"-init_hw_device", "vaapi=va:" + vaapiDevice(st.hw), "-filter_hw_device", "va"}
	if !guardedDecode {
		cpuInput = append(cpuInput, "-hwaccel", "vaapi", "-hwaccel_device", "va")
	}
	cpuFilter := vaapiCPUToneFilter(st.feat, key.tenBit)
	if key.input != key.output {
		scale := fmt.Sprintf("scale=%d:%d", w, h)
		if !key.tenBit && st.feat.hasFilter("tonemapx") && key.input > key.output {
			cpuFilter = scale + "," + cpuFilter
		} else {
			cpuFilter += "," + scale
		}
	}
	cpuChain := cpuFilter + ",format=" + pixel + ",hwupload"
	swDecode := guardedDecode
	var alternateCPU []string
	cpuDownload := ""
	if st.hw.Name == AccelQSV {
		cpuInput = nil
		swDecode = true
		if cache, ok := st.feat.decode.(*decodeProbeCache); ok && cache.supports(st.hw, &main10DecodeSample) {
			route := cache.route(st.hw, &main10DecodeSample)
			var download []string
			cpuInput, download = qsvSoftwareFilterInput(route, hwDownloadFormat(sourceDecodeKey(st.hw, &main10DecodeSample)))
			if len(download) > 0 {
				cpuDownload = strings.Join(download, ",") + ","
			}
			swDecode = false
			if route == "d3d11va" {
				// On older Intel drivers the download can cost more than
				// software decode, even when the device decodes correctly.
				alternateCPU = []string{"-hwaccel", "none"}
			}
		}
		if st.hw.Device != "" {
			cpuInput = append([]string{"-qsv_device", st.hw.Device}, cpuInput...)
		}
		cpuChain = cpuFilter + ",format=" + pixel
	}
	var cpu float64
	cpuScale := false
	var gpu float64
	var gpuErr error
	if liveCalibration {
		gpu, gpuErr = measureGPU(method)
	}
	if st.hw.Name == AccelVAAPI && !guardedDecode && key.input > key.output && !st.hw.NoGPUScale &&
		!key.tenBit && st.feat.hasFilter("tonemapx") && st.feat.hasFilter("scale_vaapi") {
		input := append(cpuInput, "-hwaccel_output_format", "vaapi")
		filter := strings.Join(vaapiToneScaleDownload(w, h), ",") + "," + vaapiCPUToneFilter(st.feat, false) + ",format=nv12,hwupload"
		cpu, err = measure(input, filter, true)
		cpuScale = err == nil
	}
	if liveCalibration {
		if err != nil {
			cpu = 0
		}
		if gpuErr != nil {
			gpu = 0
		}
		return vaapiSpeedResult{method: method, cpu: cpu, gpu: gpu, revision: revision, cpuScale: cpuScale, liveSDR: true}, errors.Join(err, gpuErr)
	}
	if cpu < vaapiMinimumFactor {
		if rate, baselineErr := measure(cpuInput, cpuDownload+cpuChain, true); baselineErr == nil && rate >= cpu || !cpuScale {
			cpu, err, cpuScale = rate, baselineErr, false
		}
	}
	if alternateCPU != nil {
		if alternate, alternateErr := measure(alternateCPU, cpuChain, true); alternate > cpu && alternateErr == nil {
			cpu, err, swDecode = alternate, nil, true
		}
	}
	if err != nil {
		failure = fmt.Errorf("measure CPU route: %w", err)
	}
	gpu, gpuErr = measureGPU(method)
	if method == vaapiToneVulkanDirect && gpu < vaapiMinimumFactor {
		// A small interop sample can pass even when importing UHD surfaces
		// fails or processing them at full resolution costs too much.
		copied, copiedErr := measureGPU(vaapiToneVulkanVPP)
		if copiedErr == nil && copied > gpu {
			gpu, gpuErr, method = copied, nil, vaapiToneVulkanVPP
		}
	}
	return vaapiSpeedResult{method: method, cpu: cpu, gpu: gpu, revision: revision, softwareDecode: swDecode, cpuScale: cpuScale}, errors.Join(failure, gpuErr)
}

func (r vaapiSpeedResult) choose(output int, hostBusy bool, activeCPU, activeGPU int) VAAPIToneDecision {
	return r.chooseRoute(output, hostBusy, activeCPU, activeGPU, false)
}

func (r vaapiSpeedResult) chooseRoute(output int, hostBusy bool, activeCPU, activeGPU int, preferGPU bool) VAAPIToneDecision {
	cpuBusy := hostBusy || activeCPU >= vaapiCPUStreams
	d := VAAPIToneDecision{Route: "cpu", Output: output, CPU: r.cpu, GPU: r.gpu, softwareDecode: r.softwareDecode, cpuScale: r.cpuScale}
	// The finite frame-copy and memory bandwidth is shared by both
	// paths. Reserve headroom against existing work before admitting more.
	cpu := r.cpu / (1 + 0.18*float64(activeCPU) + 0.55*float64(activeGPU))
	gpu := r.gpu / (1 + 0.40*float64(activeGPU) + 0.20*float64(activeCPU))
	d.activeCPU, d.activeGPU, d.cpuBusy = activeCPU, activeGPU, cpuBusy
	d.projectedCPU, d.projectedGPU = cpu, gpu
	minimum := vaapiMinimumFactor
	if output == vaapiMinimumHeight && !cpuBusy && activeCPU == 0 && activeGPU == 0 {
		// At the lowest rung, admit a single real-time route even if it
		// cannot sustain the headroom required to admit more work.
		minimum = 1
	}
	// Prefer the measured ordering when both paths can keep up. A GPU
	// that still meets the floor can carry playback when the CPU cannot.
	fasterGPU := (r.liveSDR || r.gpu >= r.cpu || cpu < minimum) && gpu > cpu && gpu >= minimum
	offload := !r.liveSDR && cpuBusy && gpu >= 1
	switch {
	case fasterGPU || offload || preferGPU && r.method != "" && gpu >= minimum:
		d.speed = gpu
		d.Route, d.method = "gpu", r.method
	case !r.incomplete && cpu < minimum && (r.cpu > 0 || r.gpu > 0):
		d.Route = "unavailable"
		d.contended = r.cpu >= vaapiMinimumFactor || r.gpu >= vaapiMinimumFactor
	default:
		d.speed = cpu
	}
	return d
}

func vaapiToneKeyForState(st *hardwareState, s runSpec) (vaapiSpeedKey, bool) {
	if st == nil || st.vaapiSpeed == nil || (s.Accel.Name != AccelVAAPI && s.Accel.Name != AccelQSV) || s.Accel.NoGPUTonemap || !s.Decision.EncodesVideo(s.Info) {
		return vaapiSpeedKey{}, false
	}
	v := s.Info.Video()
	if v == nil {
		return vaapiSpeedKey{}, false
	}
	encoder, hw := s.videoEncoder()
	if !hw {
		return vaapiSpeedKey{}, false
	}
	codec := strings.TrimSuffix(encoder, "_"+s.Accel.Name)
	pic := planPicture(s, v, codec)
	source := encodedRange(v)
	if !pic.tonemap || pic.convert != "" || (source != rangeHDR10 && source != rangeHLG) ||
		vaapiCPUToneFilter(st.feat, pic.tenBit) == "" || pic.w <= 0 || pic.h <= 0 {
		return vaapiSpeedKey{}, false
	}
	if s.Accel.Name == AccelQSV && (source != rangeHDR10 || pic.tenBit || pictureOf(v).full || v.Interlaced ||
		s.Decision.BurnSubtitles || pic.pad) {
		return vaapiSpeedKey{}, false
	}
	fps := v.FrameRate
	if s.Decision.H264FrameRate > 0 {
		fps = min(fps, s.Decision.H264FrameRate)
	}
	if fps <= 30 {
		fps = 0
	}
	return vaapiSpeedKey{
		fps:          fps,
		vaapiToneKey: vaapiToneKey{source: source, encoder: encoder, tenBit: pic.tenBit, full: pictureOf(v).full},
		input:        vaapiResolutionClass(v.Width, v.Height),
		output:       vaapiResolutionClass(pic.w, pic.h),
	}, true
}

// vaapiToneMapCapForState returns a lower tone-map output height ceiling when the host
// has already measured this VAAPI tone-map resolution class (or a smaller one)
// below real-time admission even when idle, so Manager.Decide steps down
// instead of returning a decision that admitVAAPITone will reject at encoder
// start. Use the same step down for unproven 4K and 1080p outputs from 4K.
func vaapiToneMapCapForState(st *hardwareState, info core.MediaInfo, d core.Decision) (height int, pending bool) {
	s := runSpec{Info: info, Decision: d, Accel: st.hw, Features: st.feat}
	key, ok := vaapiToneKeyForState(st, s)
	if !ok {
		return 0, false
	}
	vulkanOff := st.feat.vaapiVulkan.unavailable()
	if !vulkanOff && st.hw.Name == AccelVAAPI && st.feat.vaapiVulkan != nil && isUHDMain10HEVC(info.Video()) {
		// Queue source decode qualification before startup's bounded wait.
		// A stored tone-map speed can be ready before the decoder verdict.
		s.canGPUDecode()
	}
	result, measured := st.vaapiSpeed.measured(key)
	if measured && result.realTime(vulkanOff) {
		return 0, false
	}
	_, unavailable := st.vaapiSpeed.measuredLowerUnavailable(key, vulkanOff)
	if !unavailable && key.input == 2160 && key.output >= 1080 {
		// An uncalibrated VAAPI tone-map starts on the CPU. Use the
		// cheaper rung until this output has a proven real-time route.
		pending = true
	}
	if !unavailable && !pending {
		return 0, false
	}
	var targetW, targetH int
	switch key.output {
	case 2160:
		targetW, targetH = 1920, 1080
	case 1080:
		targetW, targetH = 1280, 720
	case 720:
		targetW, targetH = 854, vaapiMinimumHeight
	default:
		return 0, false
	}
	dw, dh := displaySize(info.Video())
	if dw > targetW && dh > 0 {
		return min(targetH, even(dh*targetW/dw)), pending
	}
	return targetH, pending
}

func toneMapHeightCap(st *hardwareState, info core.MediaInfo, d core.Decision) (height int, pending bool) {
	capH, pending := vaapiToneMapCapForState(st, info, d)
	if capH == 0 {
		return 0, false
	}
	for _, other := range st.alternatives {
		spec := runSpec{Info: info, Decision: d, Accel: other.hw, Features: other.feat}
		if !spec.usesHW() {
			continue
		}
		plan := planVideo(spec, info.Video())
		if plan.err == nil && hardwareToneGraph(plan) {
			limit, otherPending := vaapiToneMapCapForState(other, info, d)
			if limit == 0 {
				return 0, false
			}
			if limit > capH || limit == capH && otherPending {
				capH, pending = limit, otherPending
			}
		}
	}
	return capH, pending
}

// Reconsider the base rendition on encoder restart, using only completed
// measurements. The original rendition's bitrate and the segment clock still
// apply, as do explicit quality selections and fixed decoder configurations.
// Capacity fallback pins the rendition at the height chosen here.
func (s *Session) refreshToneMapHeightLocked(st *hardwareState, rp *runPlan, seg int) bool {
	d := rp.decision
	maxHeight := d.ToneMapCalibrationMaxHeight
	if !d.ToneMap || !d.EncodesVideo(s.info) || d.StartupAVC || s.forceCPU || s.liveInput ||
		s.wantTrack != 0 || s.qualityPinned || rp.budgeted ||
		rp.mode == ModeClamp || rp.mode == ModeFastStart || d.MaxHeight != s.decision.MaxHeight ||
		maxHeight <= d.MaxHeight || enhancementSelected(d) {
		return false
	}
	spec := runSpec{Info: s.info, Decision: d, Accel: st.hw, Features: s.featuresForLocked(st)}
	if !s.canChangeEncodeQualityLocked(s.wantTrack, seg, rp.planEnd) {
		if s.container != ContainerFMP4 || s.isDASH() || s.contract != nil || s.sourceLimitPicture != nil {
			return false
		}
		scope, _ := s.clockLocked(seg, s.wantTrack)
		init := s.fmp4Inits[scope]
		if !init.toneMapLift || init.height <= d.MaxHeight || init.height > maxHeight {
			return false
		}
		// A seek into a published clock must retain its existing geometry.
		spec.Decision.MaxHeight = init.height
		if measuredRealTimeToneMap(st, spec) && s.m.checkVAAPIToneFor(st, spec, s.hardwareSessionID()) == nil {
			rp.decision.MaxHeight = init.height
			return true
		}
		return false
	}
	for height := maxHeight; height > d.MaxHeight; {
		spec.Decision.MaxHeight = height
		if measuredRealTimeToneMap(st, spec) && s.m.checkVAAPIToneFor(st, spec, s.hardwareSessionID()) == nil {
			rp.decision.MaxHeight = height
			return true
		}
		next, _ := vaapiToneMapCapForState(st, s.info, spec.Decision)
		if next <= 0 || next >= height {
			break
		}
		height = next
	}
	return false
}

func measuredRealTimeToneMap(st *hardwareState, spec runSpec) bool {
	key, ok := vaapiToneKeyForState(st, spec)
	if !ok {
		return false
	}
	result, measured := st.vaapiSpeed.measured(key)
	return measured && result.realTime(st.feat.vaapiVulkan.unavailable())
}

func (r vaapiSpeedResult) realTime(vulkanOff bool) bool {
	return r.cpu >= vaapiMinimumFactor || r.gpu >= vaapiMinimumFactor && (!vulkanOff || !r.method.usesVulkan())
}

const (
	ReasonEncoderToneMapCapacity           = "encoder_tonemap_capacity"
	ReasonEncoderToneMapCalibrationPending = "encoder_tonemap_calibration_pending"
)

// ErrVAAPIToneCapacity indicates that a measured tone-map path can keep up
// on an idle host but cannot sustain real-time output under the current load.
var ErrVAAPIToneCapacity = fmt.Errorf("VAAPI tone-mapping capacity in use: %w", core.ErrStreamLimit)

func (m *Manager) checkVAAPIToneFor(st *hardwareState, s runSpec, replacing string) error {
	key, ok := vaapiToneKeyForState(st, s)
	if !ok {
		return nil
	}
	vulkanOff := st.feat.vaapiVulkan.unavailable()
	result, measured := st.vaapiSpeed.measured(key)
	if vulkanOff && result.method.usesVulkan() {
		result.gpu, result.method = 0, ""
	}
	if !measured {
		if _, lowerUnavailable := st.vaapiSpeed.measuredLowerUnavailable(key, vulkanOff); lowerUnavailable {
			return &GraphError{Message: slowVAAPIToneMapMessage(), Code: ReasonEncoderToneMapCapacity}
		}
		return nil
	}
	choice := m.chooseLoadedToneRoute(s, key, result, replacing)
	if choice.Route != "unavailable" {
		return nil
	}
	if choice.contended {
		return toneCapacityRefusal(s, choice)
	}
	return &GraphError{Message: slowVAAPIToneMapMessage(), Code: ReasonEncoderToneMapCapacity}
}

func toneCapacityRefusal(spec runSpec, choice VAAPIToneDecision) error {
	reason := fmt.Sprintf("%s, estimated playback speed %.2fx on the CPU and %.2fx on the graphics processor. %d CPU and %d graphics tone-mapping jobs in use",
		vaapiDevice(spec.Accel), choice.projectedCPU, choice.projectedGPU, choice.activeCPU, choice.activeGPU)
	if choice.cpuBusy {
		reason += ". CPU capacity is in use."
	}
	return &continuationRefusal{cause: ErrVAAPIToneCapacity, detail: continuationPlan(spec, reason)}
}

func (m *Manager) ladderToneSpeed(st *hardwareState, spec runSpec, key vaapiSpeedKey, replacing string) float64 {
	result, measured := st.vaapiSpeed.measured(key)
	vulkanOff := st.feat.vaapiVulkan.unavailable()
	if !measured {
		if _, unavailable := st.vaapiSpeed.measuredLowerUnavailable(key, vulkanOff); unavailable {
			return 0
		}
		// A demonstrated larger output can qualify a smaller picture on
		// the same pipeline without assuming a gain from scaling it down.
		for _, output := range []int{720, 1080, 2160} {
			if output <= key.output {
				continue
			}
			larger := key
			larger.output = output
			if result, measured = st.vaapiSpeed.measured(larger); measured {
				break
			}
		}
		if !measured {
			return unknownLadderSpeed
		}
	}
	if vulkanOff && result.method.usesVulkan() {
		result.gpu, result.method = 0, ""
	}
	return m.chooseLoadedToneRoute(spec, key, result, replacing).speed
}

func (m *Manager) chooseLoadedToneRoute(spec runSpec, key vaapiSpeedKey, result vaapiSpeedResult, replacing string) VAAPIToneDecision {
	hostBusy := m.opts.cpuLoad != nil && m.opts.cpuLoad() >= vaapiHighCPU
	admission := &vaapiToneAdmission
	device := vaapiDevice(spec.Accel)
	admission.Lock()
	if spec.hardwareOwner.session != "" {
		replacing = spec.hardwareOwner.session
	}
	cpu, gpu := admission.otherLoadLocked(hardwareOwner{m, replacing}, device)
	admission.Unlock()
	return result.chooseRoute(key.output, hostBusy, cpu, gpu, spec.Decision.VAAPISDRFallback)
}

func slowVAAPIToneMapMessage() string {
	return "The measured tone-mapping paths cannot sustain real-time playback at this resolution."
}

func stereoVideo(info core.MediaInfo) bool {
	v := info.Video()
	return v != nil && v.Stereo3D != "" && v.Stereo3D != "2D"
}

// AdmitDecision checks whether a planned delivery decision can be built and
// admitted in real time by this transcoder without starting a process or
// reserving a slot.
func (m *Manager) AdmitDecision(info core.MediaInfo, d core.Decision) error {
	return m.AdmitReplacementDecision(info, d, "")
}

// AdmitReplacementDecision checks the delivery that will run after the broker
// retires its own prior encoder. StartHLS still checks actual capacity.
func (m *Manager) AdmitReplacementDecision(info core.MediaInfo, d core.Decision, sessionID string) error {
	return m.admitReplacementDecisionFor(m.hardware(), info, d, sessionID)
}

func (m *Manager) admitReplacementDecisionFor(st *hardwareState, info core.MediaInfo, d core.Decision, sessionID string) error {
	if !d.AudioCopy && d.AudioSampleRate == noCompatibleAudioRate {
		return &GraphError{Message: "This player requires an audio sample rate the server cannot provide."}
	}
	if stereoVideo(info) && d.Kind != core.DecisionDirectPlay && d.EncodesVideo(info) {
		return core.ErrStereoVideoEncode
	}
	if m == nil || !d.EncodesVideo(info) {
		return nil
	}
	v := info.Video()
	if v != nil && v.DolbyVision && v.DolbyVisionProfile == 5 && !d.VideoCopy && !st.feat.hasFilter("tonemapx") {
		return &GraphError{Message: toneMapUnavailableMessage()}
	}
	spec := runSpec{Info: info, Decision: d, Accel: st.hw, Features: st.feat}
	err := graphFailure(spec)
	if err == nil {
		if height, _ := vaapiToneMapCapForState(st, info, d); height > 0 {
			err = &GraphError{Message: slowVAAPIToneMapMessage(), Code: ReasonEncoderToneMapCapacity}
		} else {
			err = m.checkVAAPIToneFor(st, spec, sessionID)
		}
	}
	if err == nil {
		return nil
	}
	for _, other := range st.alternatives {
		alternate := runSpec{Info: info, Decision: d, Accel: other.hw, Features: other.feat, waitDecode: d.ToneMap}
		if height, _ := vaapiToneMapCapForState(other, info, d); height == 0 && alternate.usesHardwarePipeline() && graphFailure(alternate) == nil &&
			m.checkVAAPIToneFor(other, alternate, sessionID) == nil {
			return nil
		}
	}
	return err
}

type vaapiToneUse struct {
	route  string
	device string
}

// The main and private transcoders share the same host resources.
var vaapiToneAdmission toneAdmission

type toneAdmission struct {
	sync.Mutex
	cpu      int
	gpu      map[string]int
	sessions map[hardwareOwner]map[vaapiToneUse]int
}

func (a *toneAdmission) otherLoadLocked(owner hardwareOwner, device string) (cpu, gpu int) {
	cpu, gpu = a.cpu, a.gpu[device]
	if owner.session == "" {
		return cpu, gpu
	}
	for use := range a.sessions[owner] {
		switch {
		case use.route == "cpu":
			cpu--
		case use.device == device:
			gpu--
		}
	}
	return cpu, gpu
}

func (m *Manager) admitVAAPITone(s *runSpec, sessionID string) func(Process) {
	return m.admitVAAPIToneFor(m.hardware(), s, sessionID)
}

func (m *Manager) admitVAAPIToneFor(st *hardwareState, s *runSpec, sessionID string) func(Process) {
	key, ok := vaapiToneKeyForState(st, *s)
	if !ok {
		return nil
	}
	vulkanOff := st.feat.vaapiVulkan.unavailable()
	result, _ := st.vaapiSpeed.demand(key)
	var qualifiedMethod vaapiToneMethod
	if s.Decision.VAAPISDRFallback && s.Accel.Name == AccelVAAPI && result.cpu == 0 && result.gpu == 0 {
		qualifiedMethod = s.vaapiToneMethod(s.Info.Video(), planPicture(*s, s.Info.Video(), s.Decision.VideoCodec))
	}
	if lowerRes, lowerUnavailable := st.vaapiSpeed.measuredLowerUnavailable(key, vulkanOff); lowerUnavailable && !result.realTime(vulkanOff) {
		choice := VAAPIToneDecision{Route: "unavailable", Output: key.output, CPU: lowerRes.cpu, GPU: lowerRes.gpu, key: key}
		s.vaapiToneDecision = &choice
		return nil
	}
	if vulkanOff && result.method.usesVulkan() {
		// Keep the measured CPU route when Vulkan becomes unavailable.
		result.gpu, result.method = 0, ""
	}
	hostBusy := m.opts.cpuLoad != nil && m.opts.cpuLoad() >= vaapiHighCPU
	admission := &vaapiToneAdmission
	device := vaapiDevice(s.Accel)
	admission.Lock()
	if s.hardwareOwner.session != "" {
		sessionID = s.hardwareOwner.session
	}
	owner := hardwareOwner{m, sessionID}
	otherCPU, otherGPU := admission.otherLoadLocked(owner, device)
	choice := result.chooseRoute(key.output, hostBusy, otherCPU, otherGPU, s.Decision.VAAPISDRFallback)
	if qualifiedMethod != "" && otherGPU == 0 {
		// Before speed calibration finishes, allow one stream on the
		// validated conversion and let hardware encode admission cap load.
		choice.Route, choice.method = "gpu", qualifiedMethod
	}
	choice.key = key
	s.vaapiToneDecision = &choice
	selfGPU := admission.gpu[device] - otherGPU
	if choice.Route == "unavailable" {
		admission.Unlock()
		if m.log != nil {
			m.log.Info("VAAPI tone-map capacity decision", "session", sessionID, "device", device, "sessionSlots", selfGPU, "otherSlots", otherGPU, "route", choice.Route)
		}
		return nil
	}
	use := vaapiToneUse{choice.Route, device}
	if choice.Route == "cpu" {
		s.SoftwareDecode = s.SoftwareDecode || choice.softwareDecode
		use.device = ""
	}
	if admission.sessions == nil {
		admission.sessions = make(map[hardwareOwner]map[vaapiToneUse]int)
	}
	uses := admission.sessions[owner]
	if uses == nil {
		uses = make(map[vaapiToneUse]int)
		admission.sessions[owner] = uses
	}
	if uses[use] == 0 {
		if choice.Route == "cpu" {
			admission.cpu++
		} else {
			if admission.gpu == nil {
				admission.gpu = make(map[string]int)
			}
			admission.gpu[device]++
		}
	}
	uses[use]++
	admission.Unlock()
	if m.log != nil {
		m.log.Info("VAAPI tone-map capacity decision", "session", sessionID, "device", device, "sessionSlots", selfGPU, "otherSlots", otherGPU, "route", choice.Route)
	}
	release := func() {
		admission.Lock()
		defer admission.Unlock()
		uses[use]--
		if uses[use] != 0 {
			return
		}
		delete(uses, use)
		if len(uses) == 0 {
			delete(admission.sessions, owner)
		}
		if choice.Route == "cpu" {
			admission.cpu--
		} else {
			admission.gpu[device]--
			if admission.gpu[device] == 0 {
				delete(admission.gpu, device)
			}
		}
	}
	return func(p Process) {
		if p == nil {
			release()
			return
		}
		go func() { <-p.Done(); release() }()
	}
}

func (m *Manager) recordVAAPIToneFor(st *hardwareState, d *VAAPIToneDecision, log *slog.Logger, once *sync.Once) {
	if d == nil || st == nil || st.vaapiSpeed == nil {
		return
	}
	st.vaapiSpeed.mu.Lock()
	st.vaapiSpeed.last = d
	st.vaapiSpeed.mu.Unlock()
	once.Do(func() {
		// Output is the resolution class of this run, not the route's limit.
		log.Info("hardware tone-map route", "accel", st.hw.Name, "route", d.Route, "gpuMethod", d.method,
			"output", d.Output, "cpuFactor", d.CPU, "gpuFactor", d.GPU, "cpuHardwareScale", d.Route == "cpu" && d.cpuScale,
			"calibrationPending", d.CPU == 0 && d.GPU == 0)
	})
}

func (c *vaapiSpeedCache) withFactors(d VAAPIToneDecision) VAAPIToneDecision {
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry := c.runs[d.key]; entry != nil {
		d.CPU, d.GPU = entry.result.cpu, entry.result.gpu
	}
	return d
}

func (m *Manager) VAAPIToneDecision() *VAAPIToneDecision {
	st := m.currentHardware()
	if st.vaapiSpeed == nil {
		return nil
	}
	st.vaapiSpeed.mu.Lock()
	last := st.vaapiSpeed.last
	st.vaapiSpeed.mu.Unlock()
	if last == nil {
		return nil
	}
	decision := st.vaapiSpeed.withFactors(*last)
	return &decision
}
