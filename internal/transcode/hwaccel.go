package transcode

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Hardware accelerator names, as used in config.Transcode.HWAccel and
// core.HWAccel.Name.
const (
	AccelNone         = "none"
	AccelVideoToolbox = "videotoolbox"
	AccelNVENC        = "nvenc"
	AccelQSV          = "qsv"
	AccelVAAPI        = "vaapi"
	AccelAMF          = "amf"
)

// DefaultVAAPIDevice is used by specs without an assigned VAAPI render node.
const DefaultVAAPIDevice = "/dev/dri/renderD128"

// features is what the ffmpeg build offers: encoders, hwaccels, filters.
type features struct {
	openCL              *openCLProbe
	softwareToneMapOnly bool
	goos                string
	decode              decodeCapabilities
	qsvToneMap          qsvToneMapper
	vaapiToneMap        func(vaapiToneKey) vaapiToneMethod
	vaapiMeasured       bool
	vaapiVulkan         *vaapiVulkanState
	drm                 *drmGraphicsFacts
	// A one-frame device probe confirms the installed CUDA filter accepts
	// P010 output. A filter name or version alone does not establish this.
	cudaP010ToneMap bool
	// scaleVTFormat is a build capability, not an FFmpeg version guess:
	// upstream builds can expose scale_vt without its format option.
	scaleVTFormat bool
	// vppQSVTonemap is true when -h filter=vpp_qsv advertises the tonemap option.
	vppQSVTonemap bool
	// x265DolbyVisionOption lets a base-layer encode disable automatic RPU coding.
	x265DolbyVisionOption bool
	// Jellyfin patches the segment muxer's origin and first-entry duration.
	jellyfinSegmentClock bool
	inputThreadQueue     bool
	// Optional startup-only inventory. Unknown lists deny distributed admission
	// without changing standalone encoder behavior.
	muxers, demuxers, decoders, bsfs, inputProtocols map[string]bool
	encoders                                         map[string]bool
	hwaccels                                         map[string]bool
	filters                                          map[string]bool
	// overlayEOF is set only when filter help confirms both sparse-subtitle
	// controls. A filter name alone may expose repeat-last behavior that holds
	// a bitmap after its cue has ended.
	overlayEOF map[string]bool
	// filtersProbed is true only after -filters parsed at least one filter.
	// A nil or empty map means those filters are unavailable, never that
	// every filter exists.
	filtersProbed bool
	probeDetail   string
}

func cudaP010ProbeArgs() []string {
	return []string{"-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "color=size=64x64:rate=1:duration=1,format=p010le,setparams=color_primaries=bt2020:color_trc=smpte2084:colorspace=bt2020nc", "-vf", "hwupload_cuda,tonemap_cuda=tonemap=hable:format=p010le:t=bt709:m=bt709:p=bt709,hwdownload,format=p010le", "-frames:v", "1", "-f", "null", "-"}
}

func probeCUDAP010(ctx context.Context, d hwDetector, hw core.HWAccel, f features) bool {
	if hw.Name != AccelNVENC || !f.hwaccels["cuda"] || !f.hasFilter("tonemap_cuda") || !f.hasFilter("hwupload_cuda") || !f.hasFilter("scale_cuda") {
		return false
	}
	args := cudaP010ProbeArgs()
	if hw.Device != "" {
		for i, arg := range args {
			if arg == "-vf" {
				args[i+1] = strings.Replace(args[i+1], "hwupload_cuda,", "hwupload_cuda=device="+hw.Device+",", 1)
				break
			}
		}
	}
	return d.testRun(ctx, args) == nil
}

func (f features) hasEncoder(n string) bool { return f.encoders[n] }
func (f features) hasFilter(n string) bool  { return f.filters[n] }

var (
	encoderLineRE = regexp.MustCompile(`^\s*([VASD][A-Z.]{5})\s+(\S+)`)
	filterLineRE  = regexp.MustCompile(`^\s*[A-Z.|]{2,3}\s+(\S+)\s+\S*->\S*`)
)

// parseEncoders parses `ffmpeg -hide_banner -encoders`.
func parseEncoders(out []byte) map[string]bool {
	m := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	started := false
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(strings.TrimSpace(line), "------") {
			started = true
			continue
		}
		if !started {
			continue
		}
		if mm := encoderLineRE.FindStringSubmatch(line); mm != nil {
			m[mm[2]] = true
		}
	}
	return m
}

// parseHWAccels parses `ffmpeg -hide_banner -hwaccels`.
func parseHWAccels(out []byte) map[string]bool {
	m := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	started := false
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "Hardware acceleration methods") {
			started = true
			continue
		}
		if started && line != "" && !strings.Contains(line, " ") {
			m[line] = true
		}
	}
	return m
}

// parseFilters parses `ffmpeg -hide_banner -filters`.
func parseFilters(out []byte) map[string]bool {
	m := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		if mm := filterLineRE.FindStringSubmatch(sc.Text()); mm != nil {
			m[mm[1]] = true
		}
	}
	return m
}

func probeFeatures(ctx context.Context, r Runner, ffmpeg string, probeVideo, probeHardware bool) (features, error) {
	run := func(args ...string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(ctx, hardwareTestLimit(ctx, 15*time.Second))
		defer cancel()
		var out bytes.Buffer
		err := r.Run(ctx, Command{Path: ffmpeg, Args: append([]string{"-hide_banner"}, args...), Stdout: &out, Stderr: &out})
		if err != nil {
			return nil, fmt.Errorf("transcode: ffmpeg %v: %w", args, err)
		}
		return out.Bytes(), nil
	}
	f := features{
		encoders:   map[string]bool{},
		hwaccels:   map[string]bool{},
		filters:    map[string]bool{},
		overlayEOF: map[string]bool{},
	}
	enc, err := probeList(run, "-encoders", parseEncoders)
	if err != nil {
		return f, fmt.Errorf("transcode: ffmpeg encoders: %w", err)
	}
	f.encoders = enc
	if probeVideo && f.hasEncoder("libx265") {
		if help, helpErr := run("-h", "encoder=libx265"); helpErr == nil {
			f.x265DolbyVisionOption = filterHasOption(help, "-dolbyvision")
		}
	}
	if probeHardware {
		if hw, hwErr := probeList(run, "-hwaccels", parseHWAccels); hwErr != nil {
			f.probeDetail = hwErr.Error()
		} else {
			f.hwaccels = hw
		}
	}
	filters, filtersErr := probeList(run, "-filters", parseFilters)
	if filtersErr != nil {
		// Degrade: an unreadable filter list is empty, not "everything".
		if f.probeDetail != "" {
			f.probeDetail += "; "
		}
		f.probeDetail += filtersErr.Error()
	} else {
		f.filters = filters
		f.filtersProbed = true
	}
	if probeHardware && f.hasFilter("scale_vt") {
		// Optional probing cannot make a formerly usable build fail startup.
		if help, helpErr := run("-h", "filter=scale_vt"); helpErr == nil {
			f.scaleVTFormat = filterHasOption(help, "format")
		}
	}
	if probeHardware && f.hasFilter("vpp_qsv") {
		if help, helpErr := run("-h", "filter=vpp_qsv"); helpErr == nil {
			f.vppQSVTonemap = filterHasOption(help, "tonemap")
		}
	}
	if probeHardware {
		for _, name := range []string{"overlay_vaapi", "overlay_qsv", "overlay_vulkan", "overlay_d3d11"} {
			if !f.hasFilter(name) {
				continue
			}
			if help, helpErr := run("-h", "filter="+name); helpErr == nil {
				f.overlayEOF[name] = filterHasOption(help, "eof_action") && filterHasOption(help, "repeatlast")
			}
		}
	}
	// Newer FFmpeg builds keep thread_queue_size for muxers only. Probe
	// the input position, since finding the option in help is ambiguous.
	if probeVideo {
		_, queueErr := run("-loglevel", "error", "-thread_queue_size", "8", "-f", "lavfi", "-i", "nullsrc=s=16x16", "-frames:v", "1", "-f", "null", "-")
		f.inputThreadQueue = queueErr == nil
	}
	probeDistributedFeatures(ctx, r, ffmpeg, &f)
	return f, nil
}

// probeList runs one ffmpeg query up to three times. An empty parse is a
// failed read, not an empty feature set that callers may treat as unknown.
func probeList(run func(...string) ([]byte, error), flag string, parse func([]byte) map[string]bool) (map[string]bool, error) {
	var last error
	for attempt := 0; attempt < 3; attempt++ {
		b, err := run(flag)
		if err != nil {
			last = err
			continue
		}
		if m := parse(b); len(m) > 0 {
			return m, nil
		}
		last = fmt.Errorf("ffmpeg %s produced no entries", flag)
	}
	if last == nil {
		last = fmt.Errorf("ffmpeg %s produced no entries", flag)
	}
	return nil, last
}

func filterHasOption(help []byte, option string) bool {
	for _, line := range strings.Split(string(help), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 1 && fields[0] == option && strings.HasPrefix(fields[1], "<") {
			return true
		}
	}
	return false
}

// accelCandidate is one hardware encoder family.
type accelCandidate struct {
	name     string
	h264     string
	hevc     string
	av1      string
	platform []string
}

var accelCandidates = []accelCandidate{
	{name: AccelVideoToolbox, h264: "h264_videotoolbox", hevc: "hevc_videotoolbox", platform: []string{"darwin"}},
	{name: AccelNVENC, h264: "h264_nvenc", hevc: "hevc_nvenc", platform: []string{"linux", "windows"}},
	{name: AccelQSV, h264: "h264_qsv", hevc: "hevc_qsv", platform: []string{"linux", "windows"}},
	{name: AccelVAAPI, h264: "h264_vaapi", hevc: "hevc_vaapi", platform: []string{"linux"}},
	{name: AccelAMF, h264: "h264_amf", hevc: "hevc_amf", av1: "av1_amf", platform: []string{"windows"}},
}

var softwareAccelModes = []string{AccelNone, "cpu", "software"}

// AccelModes returns the configuration choices across all platforms.
// Device detection determines which hardware choices are available locally.
func AccelModes() []string {
	modes := append([]string{"auto"}, softwareAccelModes...)
	for _, candidate := range accelCandidates {
		modes = append(modes, candidate.name)
	}
	return modes
}

// IsHardwareAccel reports whether mode explicitly selects a hardware encoder family.
func IsHardwareAccel(mode string) bool {
	for _, candidate := range accelCandidates {
		if candidate.name == mode {
			return true
		}
	}
	return false
}

func nvencDevice(hw core.HWAccel) string {
	if hw.Name != AccelNVENC {
		return ""
	}
	if hw.Device == "" || strings.IndexFunc(hw.Device, func(r rune) bool { return r < '0' || r > '9' }) != -1 {
		return ""
	}
	return hw.Device
}

func accelDisplayName(mode string) string {
	switch mode {
	case AccelVideoToolbox:
		return "Apple VideoToolbox"
	case AccelNVENC:
		return "NVIDIA NVENC"
	case AccelQSV:
		return "Intel Quick Sync"
	case AccelVAAPI:
		return "VA-API"
	case AccelAMF:
		return "AMD AMF"
	default:
		return mode
	}
}

// testEncodeArgs is a 1-frame lavfi encode that proves an encoder works on
// this machine (drivers present, device usable).
func testEncodeArgs(accel, encoder string) []string {
	args := []string{"-hide_banner", "-nostdin", "-loglevel", "error"}
	vf := ""
	switch accel {
	case AccelQSV:
		vf = "format=nv12"
	case AccelNVENC, AccelVideoToolbox, AccelAMF:
		vf = "format=yuv420p"
	}
	args = append(args, "-f", "lavfi", "-i", "testsrc=size=320x240:rate=1", "-frames:v", "1")
	if vf != "" {
		args = append(args, "-vf", vf)
	}
	return append(args, "-c:v", encoder, "-f", "null", "-")
}

var nvencGPUIndex = regexp.MustCompile(`GPU #([0-9]+) -`)

// FFmpeg enumerates CUDA ordinals as seen by the encoder, including any
// visibility restrictions in this process. Test each listed GPU separately.
func (d hwDetector) nvencDevices(ctx context.Context, encoder string) []string {
	ctx, cancel := context.WithTimeout(ctx, hardwareTestLimit(ctx, 5*time.Second))
	defer cancel()
	args := testEncodeArgs(AccelNVENC, encoder)
	args = slices.Insert(args, len(args)-3, "-gpu", "list")
	args[3] = "verbose"
	var stderr bytes.Buffer
	// The encoder lists devices and then exits without producing a frame.
	_ = d.runner.Run(ctx, Command{Path: d.ffmpeg, Args: args, Stderr: &stderr, hardwareProbe: true})
	var devices []string
	for _, match := range nvencGPUIndex.FindAllStringSubmatch(stderr.String(), -1) {
		if !contains(devices, match[1]) {
			devices = append(devices, match[1])
		}
	}
	if len(devices) == 0 {
		return []string{""}
	}
	return devices
}

// vaapiRCProbeArgs is a short lavfi encode that probes a specific VAAPI
// rate-control mode (QVBR, VBR, CBR, CQP). Some drivers (for example Debian's
// free iHD driver or LP-only EncSliceLP entrypoints) support CQP only and
// reject QVBR/VBR with "Driver does not support QVBR RC mode".
func vaapiRCProbeArgs(encoder, device, rcMode string, main10, scale bool) []string {
	pixel, profile := "nv12", "high"
	if main10 {
		pixel, profile = "p010le", "main10"
	} else if encoder == "hevc_vaapi" {
		profile = "main"
	}
	vf := "format=" + pixel + ",hwupload"
	if scale {
		vf += "," + vaapiScale(160, 120, pixel)
	}
	args := []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-xerror", "-abort_on", "empty_output", "-vaapi_device", device,
		"-f", "lavfi", "-i", "testsrc2=size=320x240:rate=24", "-frames:v", "4",
		"-vf", vf, "-c:v", encoder, "-profile:v", profile}
	switch rcMode {
	case "QVBR":
		args = append(args, "-rc_mode", "QVBR", "-global_quality", "23", "-b:v", "1000k", "-maxrate", "1500k", "-bufsize", "2000k")
	case "VBR":
		args = append(args, "-rc_mode", "VBR", "-b:v", "1000k", "-maxrate", "1500k", "-bufsize", "2000k")
	case "CBR":
		args = append(args, "-rc_mode", "CBR", "-b:v", "1000k", "-maxrate", "1000k", "-bufsize", "2000k")
	case "CQP":
		args = append(args, "-rc_mode", "CQP", "-global_quality", "23")
	}
	return append(args, "-f", "null", "-")
}

// hwDetector confirms hardware encoders.
type hwDetector struct {
	runner      Runner
	ffmpeg      string
	goos        string
	log         *slog.Logger
	background  bool
	calibration *calibrationCommands
	vaapiVulkan *vaapiVulkanState
	// statDevice reports whether a VAAPI device node exists.
	statDevice    func(string) bool
	renderDevices func() []string
	vendor        func(string) string
}

func (d hwDetector) testRun(ctx context.Context, args []string) error {
	_, err := d.testRunTimed(ctx, args, nil, 20*time.Second)
	return err
}

func (d hwDetector) testRunTimed(ctx context.Context, args []string, stdout io.Writer, limit time.Duration) (time.Duration, error) {
	var stderr bytes.Buffer
	cmd := Command{Path: d.ffmpeg, Args: args, Stdout: stdout, Stderr: d.vaapiVulkan.watch(args, &stderr), Background: d.background, hardwareProbe: true}
	run := func(ctx context.Context) error { return d.runner.Run(ctx, cmd) }
	if calibration := d.calibration; calibration != nil {
		if calibration.deferred {
			return 0, errCalibrationDeferred
		}
		cmd.hardwareLoad = calibration.load
		cmd.hardwareDevice = calibration.device
		cmd.hardwareTry = true
		if runner, ok := d.runner.(hardwareRunner); ok {
			res, err := runner.gate.acquire(ctx, cmd, runner.log)
			if errors.Is(err, errHardwareCapacity) {
				calibration.deferred = true
				return 0, errCalibrationDeferred
			}
			if err != nil {
				return 0, err
			}
			defer res.release()
			run = func(ctx context.Context) error { return runner.runReserved(ctx, cmd, res) }
		}
	}
	ctx, cancel := context.WithTimeout(ctx, hardwareTestLimit(ctx, limit))
	defer cancel()
	start := time.Now()
	err := run(ctx)
	elapsed := time.Since(start)
	if d.calibration != nil && ctx.Err() == context.DeadlineExceeded {
		err = errors.Join(err, ctx.Err())
	}
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 300 {
			msg = msg[len(msg)-300:]
		}
		return elapsed, fmt.Errorf("%w: %s", err, msg)
	}
	return elapsed, nil
}

// probeVAAPIRCModes checks which rate-control modes (QVBR, VBR, CBR, CQP)
// a VAAPI encoder supports on device, returning the best mode for quality
// (VBV reservoir) runs and the best mode for explicit bitrate runs.
func (d hwDetector) probeVAAPIRCModes(ctx context.Context, encoder, device string, main10 bool) (qualityRC, bitrateRC string) {
	supported := map[string]bool{}
	for _, rc := range []string{"QVBR", "VBR", "CBR", "CQP"} {
		if err := d.testRun(ctx, vaapiRCProbeArgs(encoder, device, rc, main10, false)); err == nil {
			supported[rc] = true
		}
	}
	for _, rc := range []string{"QVBR", "VBR", "CBR", "CQP"} {
		if supported[rc] {
			qualityRC = rc
			break
		}
	}
	for _, rc := range []string{"VBR", "CBR", "QVBR", "CQP"} {
		if supported[rc] {
			bitrateRC = rc
			break
		}
	}
	return qualityRC, bitrateRC
}

// detect picks the hardware accelerator per the configured mode ("auto",
// "none", or an explicit name). It always succeeds; the CPU fallback is
// AccelNone.
func (d hwDetector) detect(ctx context.Context, mode, vaapiDevice string, f features) core.HWAccel {
	hw, _ := d.detectWithReason(ctx, mode, vaapiDevice, f)
	return hw
}

func (d hwDetector) detectWithReason(ctx context.Context, mode, vaapiDevice string, f features) (core.HWAccel, string) {
	return d.detectDevices(ctx, mode, vaapiDevice, f, nil)
}

func (d hwDetector) detectDevices(ctx context.Context, mode, vaapiDevice string, f features, inventory *[]core.HWAccel) (core.HWAccel, string) {
	cpu := core.HWAccel{Name: AccelNone}
	for _, e := range []string{"libx264", "libx265"} {
		if f.hasEncoder(e) {
			cpu.Encoders = append(cpu.Encoders, e)
		}
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		mode = "auto"
	}
	if slices.Contains(softwareAccelModes, mode) {
		d.log.Info("hardware acceleration disabled by config")
		return cpu, "Hardware acceleration is turned off in settings."
	}
	var devices []string
	if vaapiDevice != "" {
		devices = append(devices, vaapiDevice)
	}
	if (vaapiDevice == "" || inventory != nil) && d.goos == "linux" {
		var nodes []string
		if d.renderDevices != nil {
			nodes = d.renderDevices()
		} else {
			nodes, _ = filepath.Glob("/dev/dri/renderD*")
		}
		for _, node := range nodes {
			if !contains(devices, node) {
				devices = append(devices, node)
			}
		}
	}
	vendor := d.vendor
	if vendor == nil {
		vendor = GPUVendor
	}
	var (
		qsvUnsupportedErr    error
		qsvUnsupportedDevice string
		vaapiProbed          bool
		failedQSVDevices     []string
		missingEncoder       string
		missingDevice        string
		missingIntelDevice   bool
		probedPreferred      bool
		matchedCandidate     bool
	)
	candidates := accelCandidates
	if inventory != nil && mode != "auto" {
		candidates = slices.Clone(candidates)
		for i, c := range candidates {
			if c.name == mode {
				copy(candidates[1:i+1], candidates[:i])
				candidates[0] = c
				break
			}
		}
	}
	record := func(hw core.HWAccel) bool {
		if inventory == nil {
			return true
		}
		*inventory = append(*inventory, hw)
		return false
	}
	for _, c := range candidates {
		if ctx.Err() != nil {
			break
		}
		if c.name != mode && ((mode != "auto" && inventory == nil) || !contains(c.platform, d.goos)) {
			continue
		}
		matchedCandidate = matchedCandidate || mode == c.name
		if !f.hasEncoder(c.h264) {
			if mode == c.name {
				d.log.Warn("configured hardware encoder not in this ffmpeg build", "hwaccel", c.name, "encoder", c.h264)
				missingEncoder = c.name
			}
			continue
		}
		if c.name == AccelQSV {
			if d.goos != "linux" {
				probedPreferred = probedPreferred || mode == c.name
				hw, unsupportedErr := d.detectQSVDevice(ctx, "", f)
				if len(hw.Encoders) > 0 {
					if record(hw) {
						return hw, ""
					}
					continue
				}
				if unsupportedErr != nil && qsvUnsupportedErr == nil {
					qsvUnsupportedErr = unsupportedErr
				}
				continue
			}
			if len(devices) == 0 {
				if mode == AccelQSV {
					missingDevice = "/dev/dri"
				}
				continue
			}
			sawExisting := false
			sawIntel := false
			for _, node := range devices {
				exists := d.statDevice == nil || d.statDevice(node)
				v := vendor(node)
				if v != "intel" && !(mode == AccelQSV && v == "" && exists) {
					if exists {
						sawExisting = true
					} else if mode == AccelQSV && vaapiDevice != "" {
						missingDevice = node
					}
					continue
				}
				sawIntel = true
				probedPreferred = probedPreferred || mode == c.name
				hw, unsupportedErr := d.detectQSVDevice(ctx, node, f)
				if len(hw.Encoders) > 0 {
					if record(hw) {
						return hw, ""
					}
					continue
				}
				if exists {
					sawExisting = true
				} else if mode == AccelQSV && vaapiDevice != "" {
					missingDevice = node
				}
				if !contains(failedQSVDevices, node) {
					failedQSVDevices = append(failedQSVDevices, node)
				}
				if unsupportedErr != nil && qsvUnsupportedErr == nil {
					qsvUnsupportedErr, qsvUnsupportedDevice = unsupportedErr, node
				}
			}
			if mode == AccelQSV {
				if !sawExisting && missingDevice == "" {
					missingDevice = "/dev/dri"
				} else if sawExisting && !sawIntel {
					missingIntelDevice = true
				}
			}
			continue
		}
		if c.name == AccelVAAPI {
			if d.goos == "linux" && len(devices) == 0 {
				if mode == AccelVAAPI {
					missingDevice = "/dev/dri"
				}
				continue
			}
			vaapiNodes := devices
			if len(failedQSVDevices) > 0 {
				vaapiNodes = make([]string, 0, len(devices))
				vaapiNodes = append(vaapiNodes, failedQSVDevices...)
				for _, node := range devices {
					if !contains(vaapiNodes, node) {
						vaapiNodes = append(vaapiNodes, node)
					}
				}
			}
			sawExisting := false
			for _, node := range vaapiNodes {
				if d.statDevice != nil && !d.statDevice(node) {
					if mode == AccelVAAPI && vaapiDevice != "" {
						missingDevice = node
					}
					continue
				}
				sawExisting = true
				probedPreferred = probedPreferred || mode == c.name
				vaapiProbed = true
				if hw := d.detectVAAPI(ctx, node, c, f); len(hw.Encoders) > 0 {
					d.log.Info("hardware encoder detected", "hwaccel", hw.Name, "encoders", hw.Encoders, "device", hw.Device, "gpuScale", !hw.NoGPUScale)
					if record(hw) {
						if qsvUnsupportedErr != nil {
							d.log.Warn(qsvSessionUnsupportedReason, "device", qsvUnsupportedDevice, "err", qsvUnsupportedErr)
						}
						return hw, ""
					}
					continue
				}
			}
			if mode == AccelVAAPI && !sawExisting && missingDevice == "" {
				missingDevice = "/dev/dri"
			}
			continue
		}
		if c.name == AccelAMF {
			probedPreferred = probedPreferred || mode == c.name
			if hw := d.detectAMF(ctx, c, f); len(hw.Encoders) > 0 {
				d.log.Info("hardware encoder detected", "hwaccel", hw.Name, "encoders", hw.Encoders,
					"gpuScale", hw.AMFScale != "", "gpuDeinterlace", hw.AMFDeinterlace != "",
					"gpuToneMap", hw.AMFToneMap != "", "gpuOverlay", hw.AMFOverlay != "")
				if record(hw) {
					return hw, ""
				}
			}
			continue
		}
		probedPreferred = probedPreferred || mode == c.name
		adapters := []string{""}
		if inventory != nil && c.name == AccelNVENC {
			adapters = d.nvencDevices(ctx, c.h264)
		}
		for _, adapter := range adapters {
			hw := core.HWAccel{Name: c.name, Device: adapter}
			for _, encoder := range []string{c.h264, c.hevc, c.av1} {
				if encoder == "" || !f.hasEncoder(encoder) {
					continue
				}
				args := testEncodeArgs(c.name, encoder)
				if adapter != "" {
					args = slices.Insert(args, len(args)-3, "-gpu", adapter)
				}
				if err := d.testRun(ctx, args); err != nil {
					d.log.Info("hardware encoder test failed", "hwaccel", c.name, "device", adapter, "encoder", encoder, "err", err)
					if encoder == c.h264 {
						break
					}
					continue
				}
				hw.Encoders = append(hw.Encoders, encoder)
			}
			if len(hw.Encoders) == 0 {
				continue
			}
			d.log.Info("hardware encoder detected", "hwaccel", hw.Name, "encoders", hw.Encoders, "device", hw.Device, "gpuScale", !hw.NoGPUScale)
			if record(hw) {
				return hw, ""
			}
		}
	}
	if qsvUnsupportedErr != nil {
		d.log.Warn(qsvSessionUnsupportedReason, "device", qsvUnsupportedDevice, "err", qsvUnsupportedErr)
	}
	if inventory != nil && len(*inventory) > 0 {
		return (*inventory)[0], ""
	}
	if mode != "auto" {
		d.log.Warn("configured hardware acceleration unavailable; using CPU", "hwaccel", mode)
	} else {
		d.log.Info("no hardware encoder found; using CPU", "encoders", cpu.Encoders)
	}
	var reason string
	switch {
	case qsvUnsupportedErr != nil && mode == "auto" && vaapiProbed:
		reason = qsvSessionUnsupportedAutoReason
	case qsvUnsupportedErr != nil && (mode == "auto" || mode == AccelQSV):
		reason = qsvSessionUnsupportedReason
	case mode != "auto" && !matchedCandidate:
		reason = fmt.Sprintf("Unknown hardware acceleration setting %q; video conversion uses the CPU.", mode)
	case missingEncoder != "":
		reason = fmt.Sprintf("%s is not included in this FFmpeg build, so video conversion uses the CPU.", accelDisplayName(missingEncoder))
	case missingDevice == "/dev/dri":
		reason = noGraphicsDeviceReason
	case missingDevice != "":
		reason = fmt.Sprintf("Graphics device %s was not found, so video conversion uses the CPU.", missingDevice)
	case missingIntelDevice:
		reason = "No Intel graphics device was found for Quick Sync, so video conversion uses the CPU."
	case probedPreferred:
		reason = fmt.Sprintf("%s could not start on this machine, so video conversion uses the CPU.", accelDisplayName(mode))
	case mode != "auto":
		reason = fmt.Sprintf("%s is unavailable on this machine, so video conversion uses the CPU.", accelDisplayName(mode))
	default:
		reason = "No compatible graphics hardware was detected, so video conversion uses the CPU."
	}
	return cpu, reason
}

const noGraphicsDeviceReason = "No graphics device was found under /dev/dri, so video conversion uses the CPU."

const vaapiMain10 = "hevc_vaapi/main10"

func (d hwDetector) detectVAAPI(ctx context.Context, device string, c accelCandidate, f features) core.HWAccel {
	quality, bitrate := d.probeVAAPIRCModes(ctx, c.h264, device, false)
	if quality == "" {
		d.log.Debug("VAAPI H.264 rate control unavailable", "device", device)
		return core.HWAccel{}
	}
	hw := core.HWAccel{Name: AccelVAAPI, Device: device, Encoders: []string{c.h264}}
	recordRC := func(key, quality, bitrate string) {
		if hw.VAAPIQualityRC == nil {
			hw.VAAPIQualityRC = map[string]string{}
			hw.VAAPIBitrateRC = map[string]string{}
		}
		hw.VAAPIQualityRC[key], hw.VAAPIBitrateRC[key] = quality, bitrate
		d.log.Debug("VAAPI rate control selected", "device", device, "profile", key, "qualityMode", quality, "bitrateMode", bitrate)
	}
	if quality != "QVBR" || bitrate != "VBR" {
		recordRC(c.h264, quality, bitrate)
	}
	hw.NoGPUScale = !f.hasFilter("scale_vaapi") || d.testRun(ctx, vaapiRCProbeArgs(c.h264, device, bitrate, false, true)) != nil
	if !hw.NoGPUScale && f.hasFilter("deinterlace_vaapi") && f.hasFilter("idet") {
		hw.VAAPIDeinterlace = d.probeVAAPIDeinterlace(ctx, device)
		d.log.Debug("VAAPI deinterlace probe", "device", device, "available", hw.VAAPIDeinterlace)
	}
	if f.hasEncoder(c.hevc) {
		if quality, bitrate := d.probeVAAPIRCModes(ctx, c.hevc, device, false); quality != "" {
			hw.Encoders = append(hw.Encoders, c.hevc)
			if quality != "QVBR" || bitrate != "VBR" {
				recordRC(c.hevc, quality, bitrate)
			}
			if amdVAAPIMain10Unsafe(device) {
				d.log.Info("Using software for 10-bit HEVC encoding on this AMD graphics processor", "device", device)
			} else if quality, bitrate := d.probeVAAPIRCModes(ctx, c.hevc, device, true); quality != "" {
				recordRC(vaapiMain10, quality, bitrate)
				if !hw.NoGPUScale {
					hw.VAAPIMain10Scale = d.testRun(ctx, vaapiRCProbeArgs(c.hevc, device, bitrate, true, true)) == nil
				}
			}
		}
	}
	if f.overlayEOF["overlay_vaapi"] && d.testRun(ctx, vaapiOverlayProbeArgs(device, "overlay_vaapi")) == nil {
		hw.BitmapOverlay = "overlay_vaapi"
	} else if f.overlayEOF["overlay_vulkan"] && f.hwaccels["vulkan"] && f.hasFilter("hwmap") &&
		d.testRun(ctx, vaapiOverlayProbeArgs(device, "overlay_vulkan")) == nil {
		hw.BitmapOverlay = "overlay_vulkan"
	}
	return hw
}

func deviceExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}
