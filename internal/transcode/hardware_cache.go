package transcode

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// Bump the format version for layout changes and the probe version when a
// previously successful probe no longer proves the execution path it admits.
const hardwareCacheVersion = 1
const hardwareProbeVersion = 1

type hardwareInputKeys struct {
	full, compatible string
}

// HardwareCapabilityKey is the verified identity of the currently usable
// host, driver and FFmpeg build. An empty key means it is still being checked
// or could not be verified. This is not a throughput verdict.
func (m *Manager) HardwareCapabilityKey() string {
	if m != nil {
		if keys := m.hardwareKeys.Load(); keys != nil {
			return keys.full
		}
	}
	return ""
}

// HardwareCompatibilityKey identifies the verified hardware, tools and settings
// without the Ether release. A saved measurement needs this identity as well as
// its own pipeline and resource checks.
func (m *Manager) HardwareCompatibilityKey() string {
	if m != nil {
		if keys := m.hardwareKeys.Load(); keys != nil {
			return keys.compatible
		}
	}
	return ""
}

// HardwareRetestEpoch advances when the owner asks for a fresh measurement.
func (m *Manager) HardwareRetestEpoch() uint64 {
	if m == nil {
		return 0
	}
	return m.hwRetestEpoch.Load()
}

type hardwareCacheResult struct {
	Compatibility             string
	FFmpeg, FFprobe, DoviTool string
	Version, Family, Reason   string
	Unavailable, Invalidated  bool
	Unsettled                 bool // use it, and detect again at the next start
	Devices                   []cachedHardwareDevice
}

type cachedHardwareDevice struct {
	Hardware core.HWAccel
	// These fields are omitted from the public HWAccel JSON wire format.
	VAAPIDeinterlace, VAAPIMain10Scale bool
	Features                           cachedHardwareFeatures
	DecodeBuild, DecodeIdentity        string
	Decode                             []cachedHardwareVerdict
}

type cachedHardwareFeatures struct {
	SoftwareToneMapOnly                                             bool
	DRM                                                             *drmGraphicsFacts
	GOOS                                                            string
	Encoders, HWAccels, Filters, OverlayEOF                         map[string]bool
	Muxers, Demuxers, Decoders, BSFs, InputProtocols                map[string]bool
	FiltersProbed, CUDAP010, ScaleVTFormat, VPPQSVToneMap           bool
	X265DolbyVision, JellyfinClock, InputThreadQueue, VAAPIMeasured bool
	ProbeDetail                                                     string
	OpenCL                                                          *bool
}

func saveHardwareFeatures(f features) cachedHardwareFeatures {
	s := cachedHardwareFeatures{
		GOOS: f.goos, Encoders: f.encoders, HWAccels: f.hwaccels, Filters: f.filters, OverlayEOF: f.overlayEOF,
		Muxers: f.muxers, Demuxers: f.demuxers, Decoders: f.decoders, BSFs: f.bsfs, InputProtocols: f.inputProtocols,
		FiltersProbed: f.filtersProbed, CUDAP010: f.cudaP010ToneMap, ScaleVTFormat: f.scaleVTFormat, VPPQSVToneMap: f.vppQSVTonemap,
		X265DolbyVision: f.x265DolbyVisionOption, JellyfinClock: f.jellyfinSegmentClock, InputThreadQueue: f.inputThreadQueue,
		VAAPIMeasured: f.vaapiMeasured, ProbeDetail: f.probeDetail, DRM: f.drm, SoftwareToneMapOnly: f.softwareToneMapOnly,
	}
	if f.openCL != nil && f.openCL.ready.Load() {
		ok := !f.openCL.unavailable.Load()
		s.OpenCL = &ok
	}
	return s
}

func (s cachedHardwareFeatures) restore() features {
	f := features{
		goos: s.GOOS, encoders: s.Encoders, hwaccels: s.HWAccels, filters: s.Filters, overlayEOF: s.OverlayEOF,
		muxers: s.Muxers, demuxers: s.Demuxers, decoders: s.Decoders, bsfs: s.BSFs, inputProtocols: s.InputProtocols,
		filtersProbed: s.FiltersProbed, cudaP010ToneMap: s.CUDAP010, scaleVTFormat: s.ScaleVTFormat, vppQSVTonemap: s.VPPQSVToneMap,
		x265DolbyVisionOption: s.X265DolbyVision, jellyfinSegmentClock: s.JellyfinClock, inputThreadQueue: s.InputThreadQueue,
		vaapiMeasured: s.VAAPIMeasured, probeDetail: s.ProbeDetail, drm: s.DRM, softwareToneMapOnly: s.SoftwareToneMapOnly,
	}
	if s.OpenCL != nil {
		f.openCL = &openCLProbe{}
		f.openCL.once.Do(func() { f.openCL.unavailable.Store(!*s.OpenCL) })
		f.openCL.ready.Store(true)
	}
	return f
}

type cachedHardwareVerdict struct {
	Accel, Device, Codec, Profile, Pixel, Operation, Variant string
	Depth                                                    int
	Supported                                                bool
	Reason                                                   string
	RetryAt                                                  time.Time
	Attempts                                                 int
}

func (c *decodeProbeCache) snapshotForHardwareCache() (string, string, []cachedHardwareVerdict) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.build, c.deviceIdentity, c.hardwareVerdictsLocked()
}

func (c *decodeProbeCache) hardwareVerdictsLocked() []cachedHardwareVerdict {
	var results []cachedHardwareVerdict
	for k, supported := range c.results {
		retry := c.retries[k]
		results = append(results, cachedHardwareVerdict{
			Accel: k.accel, Device: k.device, Codec: k.codec, Profile: k.profile, Pixel: k.pixel,
			Operation: k.operation, Variant: k.variant, Depth: k.depth,
			Supported: supported, Reason: c.reasons[k], RetryAt: retry.at, Attempts: retry.attempts,
		})
	}
	return results
}

func (c *decodeProbeCache) restoreHardwareCache(s cachedHardwareDevice) {
	if s.DecodeBuild != "" {
		c.buildOnce.Do(func() { c.build, c.deviceIdentity = s.DecodeBuild, s.DecodeIdentity })
	}
	for _, result := range s.Decode {
		if !result.Supported && !c.now().Before(result.RetryAt) {
			continue
		}
		key := decodeKey{accel: result.Accel, device: result.Device, codec: result.Codec,
			profile: result.Profile, pixel: result.Pixel, operation: result.Operation, variant: result.Variant, depth: result.Depth}
		c.results[key], c.reasons[key] = result.Supported, result.Reason
		c.retries[key] = capabilityRetry{at: result.RetryAt, attempts: result.Attempts}
	}
}

func (m *Manager) restoreHardware(path *hardwareState, cfg config.Transcode, f finder) (*hardwareState, hardwareInputKeys) {
	if m.opts.hardwareCachePath == "" {
		return nil, hardwareInputKeys{}
	}
	key, record, err := ReadCapabilityCache[hardwareCacheResult](m.opts.hardwareCachePath, hardwareCacheVersion)
	if err != nil || record.Invalidated || record.FFmpeg != path.ffmpeg || record.FFprobe != path.ffprobe || record.DoviTool != path.doviTool ||
		record.Version == "" || len(record.Devices) == 0 || len(record.Devices) > 64 {
		return nil, hardwareInputKeys{}
	}
	var states []*hardwareState
	graphics := m.graphicsEnabled(cfg)
	for _, device := range record.Devices {
		hw := device.Hardware
		if hw.Name == "" || device.Features.GOOS != f.goos || len(device.Features.Encoders) == 0 || len(device.Decode) > maxDecodeVerdicts ||
			hw.Name != AccelNone && !graphics ||
			hw.Name == AccelVAAPI && device.Features.DRM == nil {
			for _, st := range states {
				st.close()
			}
			return nil, hardwareInputKeys{}
		}
		hw.VAAPIDeinterlace, hw.VAAPIMain10Scale = device.VAAPIDeinterlace, device.VAAPIMain10Scale
		detector := hwDetector{runner: m.runner, ffmpeg: path.ffmpeg, goos: f.goos, log: m.log}
		feat := device.Features.restore()
		if !graphics {
			feat = feat.withoutHardwareFilters()
		}
		state := m.makeHardwareState(context.Background(), detector, path.ffprobe, record.Version, feat, hw, nil, false, false, &device)
		state.doviTool = path.doviTool
		if decode, ok := state.feat.decode.(*decodeProbeCache); ok {
			decode.doviTool = path.doviTool
		}
		states = append(states, state)
	}
	st := states[0]
	st.reason, st.configuredEncoderFamily = record.Reason, record.Family
	st.videoEncoderUnavailable = record.Unavailable && !cfg.VideoEncodeBlocked()
	st.alternatives, st.unsettled = states[1:], record.Unsettled
	return st, hardwareInputKeys{full: key, compatible: record.Compatibility}
}

func (m *Manager) writeHardwareCache(st *hardwareState, keys hardwareInputKeys) bool {
	if m.opts.hardwareCachePath == "" || keys.full == "" || st == nil || st.pending || st.detectErr != "" {
		return false
	}
	record := hardwareCacheResult{FFmpeg: st.ffmpeg, FFprobe: st.ffprobe, DoviTool: st.doviTool, Version: st.version,
		Reason: st.reason, Family: st.configuredEncoderFamily, Unavailable: st.videoEncoderUnavailable, Unsettled: st.unsettled, Compatibility: keys.compatible}
	for _, device := range st.devices() {
		hw := device.hw
		entry := cachedHardwareDevice{Hardware: hw, VAAPIDeinterlace: hw.VAAPIDeinterlace, VAAPIMain10Scale: hw.VAAPIMain10Scale,
			Features: saveHardwareFeatures(device.feat)}
		if c, ok := device.feat.decode.(*decodeProbeCache); ok {
			entry.DecodeBuild, entry.DecodeIdentity, entry.Decode = c.snapshotForHardwareCache()
		}
		record.Devices = append(record.Devices, entry)
	}
	if err := WriteCapabilityCache(m.opts.hardwareCachePath, hardwareCacheVersion, keys.full, record); err != nil {
		m.log.Warn("could not save graphics capability result", "err", err)
		return false
	}
	return true
}

func (m *Manager) invalidateHardwareCache(key string) {
	path := m.opts.hardwareCachePath
	savedKey, record, err := ReadCapabilityCache[hardwareCacheResult](path, hardwareCacheVersion)
	if err != nil || savedKey != key || record.Invalidated {
		return
	}
	record.Invalidated = true
	if err := WriteCapabilityCache(path, hardwareCacheVersion, key, record); err != nil {
		m.log.Warn("could not invalidate saved graphics capability result", "err", err)
	}
}

// hardwareInputIdentity invokes no process. Tool contents distinguish builds
// with the same version string, and driver/device information comes from the OS.
func (m *Manager) hardwareInputIdentity(ctx context.Context, cfg config.Transcode, st *hardwareState) (hardwareInputKeys, error) {
	var keys hardwareInputKeys
	if m.opts.hardwareCachePath == "" {
		return keys, nil
	}
	var host []string
	if m.graphicsEnabled(cfg) {
		identity := hardwareHostIdentity
		if m.opts.hardwareIdentity != nil {
			identity = m.opts.hardwareIdentity
		}
		var err error
		host, err = identity()
		if err != nil {
			return keys, err
		}
	}
	facts := append([]any{m.opts.capabilityNode, runtime.GOOS, runtime.GOARCH,
		normalizeHWAccelMode(cfg.HWAccel), strings.TrimSpace(cfg.VAAPIDevice), cfg.VideoEncodeBlocked(), m.opts.detectHW,
		strings.TrimSpace(cfg.FFmpegPath), strings.TrimSpace(cfg.FFprobePath), cfg.TempDir}, host)
	for _, tool := range []string{st.ffmpeg, st.ffprobe, st.doviTool} {
		if err := ctx.Err(); err != nil {
			return keys, err
		}
		if tool == "" {
			continue
		}
		build := capabilityBinaryHash(tool)
		if build == "" {
			return keys, fmt.Errorf("could not fingerprint %s", filepath.Base(tool))
		}
		facts = append(facts, tool, build)
	}
	for _, env := range []string{"LIBVA_DRIVER_NAME", "LIBVA_DRIVERS_PATH", "ONEVPL_SEARCH_PATH", "LD_LIBRARY_PATH",
		"DYLD_LIBRARY_PATH", "CUDA_VISIBLE_DEVICES", "NVIDIA_VISIBLE_DEVICES", "NVIDIA_DRIVER_CAPABILITIES", "VK_ICD_FILENAMES"} {
		facts = append(facts, os.Getenv(env))
	}
	libraries, err := hardwareLibraryIdentity(st.ffmpeg)
	if err != nil {
		return keys, err
	}
	facts = append(facts, libraries)
	compatible, _ := json.Marshal(facts)
	versioned, _ := json.Marshal(append([]any{hardwareProbeVersion, decodeProbeVersion, m.opts.capabilityVersion}, facts...))
	a, b := sha256.Sum256(compatible), sha256.Sum256(versioned)
	return hardwareInputKeys{full: hex.EncodeToString(b[:]), compatible: hex.EncodeToString(a[:])}, nil
}

// Changes to dynamic FFmpeg libraries and userspace graphics drivers can
// change a capability while the ffmpeg executable and kernel stay identical.
func hardwareLibraryIdentity(ffmpeg string) ([]string, error) {
	dirs := []string{filepath.Dir(ffmpeg)}
	if runtime.GOOS == "linux" {
		dirs = append(dirs, "/usr/lib/dri", "/usr/lib64/dri", "/usr/local/lib/dri", "/usr/lib/x86_64-linux-gnu/dri", "/usr/lib/aarch64-linux-gnu/dri",
			"/usr/lib64", "/usr/lib/x86_64-linux-gnu", "/usr/lib/aarch64-linux-gnu", "/usr/lib/wsl/lib")
		for _, env := range []string{"LIBVA_DRIVERS_PATH", "ONEVPL_SEARCH_PATH", "LD_LIBRARY_PATH"} {
			dirs = append(dirs, filepath.SplitList(os.Getenv(env))...)
		}
	}
	var entries []string
	for _, dir := range dirs {
		for _, pattern := range []string{"*_drv_video.so", "libva.so*", "libvpl.so*", "libmfx*.so*", "libcuda.so*", "libnvidia-encode.so*",
			"libav*.so*", "libsw*.so*", "libav*.dylib", "libsw*.dylib", "av*-*.dll", "sw*-*.dll"} {
			paths, err := filepath.Glob(filepath.Join(dir, pattern))
			if err != nil {
				return nil, err
			}
			for _, path := range paths {
				st, err := os.Stat(path)
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				if err != nil {
					// One file that cannot be read is a fact like any other.
					entries = append(entries, err.Error())
					continue
				}
				target, _ := filepath.EvalSymlinks(path)
				entries = append(entries, fmt.Sprintf("%s:%s:%d:%d", path, target, st.Size(), st.ModTime().UnixNano()))
			}
		}
	}
	return entries, nil
}
