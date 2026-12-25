package splicecheck

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/encguard"
)

type packet struct {
	CodecType string `json:"codec_type"`
	PTS       string `json:"pts_time"`
	DTS       string `json:"dts_time"`
	Duration  string `json:"duration_time"`
	Hash      string `json:"data_hash"`
}
type frame struct {
	PTS string `json:"best_effort_timestamp_time"`
	Key int    `json:"key_frame"`
}
type audioPacket struct {
	pts, end float64
}

type observation struct {
	packets     []packet
	frames      []frame
	audio       []string
	audioClock  []audioPacket
	first, last float64
}

func invoke(ctx context.Context, bin string, args ...string) ([]byte, error) {
	c := encguard.Guard(exec.CommandContext(ctx, bin, args...))
	var errout bytes.Buffer
	c.Stderr = &errout
	b, e := c.Output()
	if e != nil {
		return nil, fmt.Errorf("%s: %w: %.2000s", bin, e, errout.String())
	}
	// Error-level decoder diagnostics are failures even when a tool exits zero.
	if errout.Len() != 0 {
		return nil, fmt.Errorf("%s diagnostics: %.2000s", bin, errout.String())
	}
	return b, nil
}
func number(s string) (float64, error) {
	v, e := strconv.ParseFloat(s, 64)
	if e != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, fmt.Errorf("invalid timestamp %q", s)
	}
	return v, nil
}
func materialize(s Segment, dir string) (string, error) {
	f, e := os.CreateTemp(dir, "segment-*")
	if e != nil {
		return "", e
	}
	defer f.Close()
	for _, p := range []string{s.InitPath, s.Path} {
		if p == "" {
			continue
		}
		in, e := os.Open(p)
		if e != nil {
			return "", e
		}
		_, e = io.Copy(f, in)
		in.Close()
		if e != nil {
			return "", e
		}
	}
	return f.Name(), f.Close()
}
func observe(ctx context.Context, path string, o Options) (observation, error) {
	var x observation
	b, e := invoke(ctx, o.FFprobe, "-v", "error", "-show_packets", "-show_data_hash", "sha256", "-show_entries", "packet=codec_type,pts_time,dts_time,duration_time,data_hash", "-of", "json", path)
	if e != nil {
		return x, e
	}
	var p struct{ Packets []packet }
	if e = json.Unmarshal(b, &p); e != nil {
		return x, e
	}
	x.packets = p.Packets
	b, e = invoke(ctx, o.FFprobe, "-v", "error", "-select_streams", "v:0", "-show_frames", "-show_entries", "frame=key_frame,best_effort_timestamp_time", "-of", "json", path)
	if e != nil {
		return x, e
	}
	var f struct{ Frames []frame }
	if e = json.Unmarshal(b, &f); e != nil {
		return x, e
	}
	x.frames = f.Frames
	if len(x.frames) == 0 {
		return x, fmt.Errorf("no video frames")
	}
	x.first, e = number(x.frames[0].PTS)
	if e != nil {
		return x, e
	}
	x.last, e = number(x.frames[len(x.frames)-1].PTS)
	if e != nil {
		return x, e
	}
	// ADTS is a transport envelope, not part of the AAC raw access unit.
	b, e = invoke(ctx, o.FFmpeg, "-v", "error", "-i", path, "-map", "0:a:0", "-c:a", "copy", "-f", "adts", "pipe:1")
	if e != nil {
		return x, e
	}
	x.audio, e = adtsHashes(b)
	if e != nil {
		return x, e
	}
	for _, p := range x.packets {
		if p.CodecType != "audio" {
			continue
		}
		pts, ptsErr := number(p.PTS)
		duration, durationErr := number(p.Duration)
		if ptsErr != nil || durationErr != nil || duration <= 0 || math.IsInf(pts+duration, 0) {
			return x, fmt.Errorf("missing audio packet clock or duration")
		}
		x.audioClock = append(x.audioClock, audioPacket{pts, pts + duration})
	}
	if len(x.audioClock) == 0 {
		return x, fmt.Errorf("no audio packet clock")
	}
	return x, nil
}
func firstIDR(ctx context.Context, path string, o Options) error {
	b, e := invoke(ctx, o.FFmpeg, "-v", "error", "-i", path, "-map", "0:v:0", "-c:v", "copy", "-bsf:v", "h264_mp4toannexb", "-f", "h264", "pipe:1")
	if e != nil {
		return e
	}
	for i := 0; i+4 < len(b); i++ {
		if b[i] != 0 || b[i+1] != 0 || b[i+2] != 1 {
			continue
		}
		typ := b[i+3] & 31
		if typ >= 1 && typ <= 5 {
			if typ != 5 {
				return fmt.Errorf("first VCL NAL type %d, want IDR (5)", typ)
			}
			return nil
		}
	}
	return fmt.Errorf("no H.264 VCL NAL")
}
func validate(ctx context.Context, segs []Segment, o Options, dir string, r *Report) ([]observation, []string, error) {
	var obs []observation
	var paths []string
	for i, s := range segs {
		if i > 0 && s.Index != segs[i-1].Index+1 {
			return nil, nil, fmt.Errorf("segment index gap at %d", s.Index)
		}
		if i > 0 && s.Generation != segs[i-1].Generation {
			r.Boundaries = append(r.Boundaries, Boundary{s.Index, segs[i-1].Generation, s.Generation})
		}
		path, e := materialize(s, dir)
		if e != nil {
			return nil, nil, e
		}
		paths = append(paths, path)
		x, e := observe(ctx, path, o)
		if e != nil {
			return nil, nil, fmt.Errorf("segment %d: %w", s.Index, e)
		}
		if e = firstIDR(ctx, path, o); e != nil {
			r.IDRStart = Result{false, fmt.Sprintf("segment %d: %v", s.Index, e)}
			r.ClosedGOP = r.IDRStart
		}
		if _, e = invoke(ctx, o.FFmpeg, "-v", "error", "-xerror", "-i", path, "-map", "0:v:0", "-map", "0:a:0", "-f", "null", "-"); e != nil {
			r.CleanDecode = Result{false, fmt.Sprintf("segment %d: %v", s.Index, e)}
			r.ClosedGOP = r.CleanDecode
		}
		r.VideoFrames += len(x.frames)
		r.AudioAUs += len(x.audio)
		obs = append(obs, x)
	}
	return obs, paths, nil
}
func timing(obs []observation, segs []Segment, r *Report, o Options) {
	var lastVideo, lastAudio float64
	var haveVideo, haveAudio bool
	var lastFrame float64
	var haveFrame bool
	for i, x := range obs {
		// Compare display order as well as packet decode order: a closed GOP may reorder internally.
		for _, f := range x.frames {
			t, e := number(f.PTS)
			if e != nil {
				r.PTSContinuity = Result{false, e.Error()}
				continue
			}
			if haveFrame && t <= lastFrame {
				r.PTSContinuity = Result{false, "duplicated or regressing video frame PTS"}
			}
			lastFrame = t
			haveFrame = true
		}
		for _, p := range x.packets {
			t, e := number(p.DTS)
			if e != nil {
				r.PTSContinuity = Result{false, e.Error()}
				continue
			}
			if p.CodecType == "video" {
				if haveVideo && t <= lastVideo {
					r.PTSContinuity = Result{false, "duplicated or regressing video DTS"}
				}
				lastVideo = t
				haveVideo = true
			}
		}
		for _, au := range x.audioClock {
			if haveAudio && math.Abs(au.pts-lastAudio) > clockTolerance {
				r.AudioContinuity = Result{false, fmt.Sprintf("audio gap/overlap %.9fs before segment %d", au.pts-lastAudio, segs[i].Index)}
			}
			lastAudio = au.end
			haveAudio = true
		}
		if len(o.Timeline) > 0 {
			// Check the terminal boundary too: spacing alone cannot detect a
			// truncated final segment (or a one-segment candidate).
			expected := (o.Timeline[segs[i].Index+1] - o.Timeline[segs[i].Index]).Seconds()
			frame := frameTolerance(x) - clockTolerance
			span := x.last - x.first + frame
			if math.Abs(span-expected) > frameTolerance(x) {
				r.GridDurations = Result{false, fmt.Sprintf("segment %d span %.9fs, want %.9fs", segs[i].Index, span, expected)}
			}
		}
		if i > 0 {
			expected := o.SegmentDuration.Seconds()
			if len(o.Timeline) > 0 {
				expected = (o.Timeline[segs[i].Index] - o.Timeline[segs[i-1].Index]).Seconds()
			}
			delta := x.first - obs[i-1].first
			tol := frameTolerance(obs[i-1])
			if math.Abs(delta-expected) > tol {
				r.GridDurations = Result{false, fmt.Sprintf("segment %d spacing %.9fs, want %.9fs (+/- %.9f)", i, delta, expected, tol)}
			}
		}
	}
}
func frameTolerance(x observation) float64 {
	var d []float64
	for i := 1; i < len(x.frames); i++ {
		a, _ := number(x.frames[i-1].PTS)
		b, _ := number(x.frames[i].PTS)
		if b > a {
			d = append(d, b-a)
		}
	}
	if len(d) == 0 {
		return 0.04
	}
	sort.Float64s(d)
	return d[len(d)/2] + clockTolerance
}

const clockTolerance = 0.000025

func compare(a, b []observation, copiedAudio bool, r *Report) {
	var af, bf []frame
	var aa, ba []string
	var av, bv []packet
	for _, x := range a {
		af = append(af, x.frames...)
		if copiedAudio {
			aa = append(aa, x.audio...)
		}
		for _, p := range x.packets {
			if p.CodecType == "video" {
				av = append(av, p)
			}
		}
	}
	for _, x := range b {
		bf = append(bf, x.frames...)
		if copiedAudio {
			ba = append(ba, x.audio...)
		}
		for _, p := range x.packets {
			if p.CodecType == "video" {
				bv = append(bv, p)
			}
		}
	}
	if len(af) != len(bf) {
		r.FrameCountVsReference = Result{false, fmt.Sprintf("candidate %d frames, reference %d", len(af), len(bf))}
	}
	for i := 0; i < min(len(af), len(bf)); i++ {
		x, _ := number(af[i].PTS)
		y, _ := number(bf[i].PTS)
		if math.Abs(x-y) > clockTolerance {
			r.PTSContinuity = Result{false, fmt.Sprintf("frame %d timestamp %.9f vs reference %.9f", i, x, y)}
			break
		}
	}
	tolerance := frameTolerance(a[0])
	for i := 0; i < min(len(av), len(bv)); i++ {
		x, e := number(av[i].DTS)
		y, f := number(bv[i].DTS)
		if e != nil || f != nil || math.Abs(x-y) > tolerance {
			r.PTSContinuity = Result{false, fmt.Sprintf("video packet %d DTS differs from reference", i)}
			break
		}
	}
	if !copiedAudio {
		return
	}
	if len(aa) != len(ba) {
		r.AudioAUExact = Result{false, fmt.Sprintf("candidate %d AUs, reference %d", len(aa), len(ba))}
	} else {
		for i := range aa {
			if aa[i] != ba[i] {
				r.AudioAUExact = Result{false, fmt.Sprintf("raw AAC AU %d differs", i)}
				break
			}
		}
	}
}
func compareAudioClock(segs []Segment, obs, ref []observation, tolerance float64) Result {
	for i, x := range obs {
		a, b := x.audioClock, ref[i].audioClock
		if len(a) != len(b) {
			return Result{false, fmt.Sprintf("segment %d audio packet count %d vs reference %d", segs[i].Index, len(a), len(b))}
		}
		for j := range a {
			if math.Abs(a[j].pts-b[j].pts) > tolerance || math.Abs(a[j].end-b[j].end) > tolerance {
				return Result{false, fmt.Sprintf("segment %d audio packet %d clock %.9f–%.9fs vs reference %.9f–%.9fs", segs[i].Index, j, a[j].pts, a[j].end, b[j].pts, b[j].end)}
			}
		}
	}
	return Result{true, "audio packet clocks match the reference"}
}

func matchingIndices(segs, ref []Segment) error {
	for i := range min(len(segs), len(ref)) {
		if segs[i].Index < ref[i].Index {
			return fmt.Errorf("reference missing segment index %d (next index %d)", segs[i].Index, ref[i].Index)
		}
		if segs[i].Index > ref[i].Index {
			return fmt.Errorf("reference has extra segment index %d (expected %d)", ref[i].Index, segs[i].Index)
		}
	}
	if len(ref) < len(segs) {
		return fmt.Errorf("reference missing segment index %d", segs[len(ref)].Index)
	}
	if len(ref) > len(segs) {
		return fmt.Errorf("reference has extra segment index %d", ref[len(segs)].Index)
	}
	return nil
}

func check(ctx context.Context, segs []Segment, o Options) (out Report, err error) {
	r := Report{Segments: len(segs)}
	if len(o.Reference) == 0 {
		r.ReferenceComparison.Details = "reference required to compare media"
	}
	defer func() {
		if err != nil && out.Operational.Details == "" {
			out.Operational = Result{false, err.Error()}
		}
	}()
	if len(segs) == 0 {
		return r, fmt.Errorf("splicecheck: no segments")
	}
	if len(o.Timeline) > 0 {
		for i, t := range o.Timeline {
			if t < 0 || (i > 0 && t <= o.Timeline[i-1]) {
				return r, fmt.Errorf("splicecheck: timeline must increase strictly")
			}
		}
		for _, s := range segs {
			if s.Index < 0 || s.Index >= len(o.Timeline)-1 {
				return r, fmt.Errorf("splicecheck: segment %d outside expected timeline", s.Index)
			}
		}
	} else if o.SegmentDuration <= 0 {
		return r, fmt.Errorf("splicecheck: positive segment duration required")
	}
	if len(o.Reference) > 0 {
		if e := matchingIndices(segs, o.Reference); e != nil {
			r.ReferenceComparison = Result{false, e.Error()}
			r.Operational = Result{true, "segment index check completed"}
			return r, e
		}
	}
	if o.FFmpeg == "" {
		o.FFmpeg = "ffmpeg"
	}
	if o.FFprobe == "" {
		o.FFprobe = "ffprobe"
	}
	dir, e := os.MkdirTemp("", "splicecheck-")
	if e != nil {
		return r, e
	}
	defer os.RemoveAll(dir)
	obs, e := validateMedia(ctx, segs, o, dir, &r)
	if e != nil {
		return r, e
	}
	r.Operational = Result{true, "media checks completed"}
	if !r.IndependentValidation.Pass {
		return r, fmt.Errorf("splicecheck: %s", r.IndependentValidation.Details)
	}
	if len(o.Reference) == 0 {
		return r, fmt.Errorf("splicecheck: %s", r.ReferenceComparison.Details)
	}

	var reference Report
	ref, e := validateMedia(ctx, o.Reference, o, dir, &reference)
	if e != nil {
		r.Operational = Result{}
		return r, fmt.Errorf("reference: %w", e)
	}
	if !reference.IndependentValidation.Pass {
		r.ReferenceComparison = Result{false, "reference: " + reference.IndependentValidation.Details}
		return r, fmt.Errorf("%s", r.ReferenceComparison.Details)
	}
	good := Result{true, "verified"}
	r.FrameCountVsReference = good
	if !o.ReencodedAudio {
		r.AudioAUExact = good
	}
	compare(obs, ref, !o.ReencodedAudio, &r)
	if o.ReencodedAudio {
		r.AudioAUExact = Result{false, "independently encoded audio"}
		if e := checkPCM(ctx, segs, o.Reference, obs, ref, o, dir, &r); e != nil {
			r.Operational = Result{}
			return r, e
		}
	} else {
		r.AudioClockVsReference = compareAudioClock(segs, obs, ref, clockTolerance)
	}
	audio := r.AudioAUExact
	if o.ReencodedAudio {
		audio = r.PCMContinuous
	}
	r.ReferenceComparison = summarize(
		r.PTSContinuity, r.FrameCountVsReference, r.AudioClockVsReference, audio,
	)
	if !r.ReferenceComparison.Pass {
		return r, fmt.Errorf("splicecheck: %s", r.ReferenceComparison.Details)
	}
	return r, nil
}

func summarize(results ...Result) Result {
	var failed []string
	for _, result := range results {
		if !result.Pass && result.Details != "" {
			failed = append(failed, result.Details)
		}
	}
	if len(failed) > 0 {
		return Result{false, strings.Join(failed, "; ")}
	}
	for _, result := range results {
		if !result.Pass {
			return Result{false, "checks incomplete"}
		}
	}
	return Result{true, "verified"}
}

func validateMedia(ctx context.Context, segs []Segment, o Options, dir string, r *Report) ([]observation, error) {
	good := Result{true, "verified"}
	checks := Report{IDRStart: good, ClosedGOP: good, PTSContinuity: good, CleanDecode: good, AudioContinuity: good, GridDurations: good}
	obs, paths, e := validate(ctx, segs, o, dir, &checks)
	if e != nil {
		return nil, e
	}
	timing(obs, segs, &checks, o)
	// Byte concatenation retains packet clocks. The concat demuxer would rebase
	// each segment and conceal exactly the discontinuity under test.
	joined, e := os.CreateTemp(dir, "joined-*")
	if e != nil {
		return nil, e
	}
	for i, p := range paths {
		var in *os.File
		if i == 0 || segs[i].InitPath == "" {
			in, e = os.Open(p)
		} else {
			in, e = os.Open(segs[i].Path)
		}
		if e != nil {
			joined.Close()
			return nil, e
		}
		_, e = io.Copy(joined, in)
		in.Close()
		if e != nil {
			joined.Close()
			return nil, e
		}
	}
	if e = joined.Close(); e != nil {
		return nil, e
	}
	if _, e = invoke(ctx, o.FFmpeg, "-v", "error", "-xerror", "-i", joined.Name(), "-map", "0:v:0", "-map", "0:a:0", "-f", "null", "-"); e != nil {
		checks.CleanDecode = Result{false, e.Error()}
		checks.ClosedGOP = checks.CleanDecode
	}
	r.IDRStart, r.ClosedGOP, r.PTSContinuity = checks.IDRStart, checks.ClosedGOP, checks.PTSContinuity
	r.CleanDecode, r.AudioContinuity, r.GridDurations = checks.CleanDecode, checks.AudioContinuity, checks.GridDurations
	r.VideoFrames, r.AudioAUs, r.Boundaries = checks.VideoFrames, checks.AudioAUs, checks.Boundaries
	r.IndependentValidation = summarize(r.IDRStart, r.ClosedGOP, r.PTSContinuity, r.CleanDecode, r.AudioContinuity, r.GridDurations)
	return obs, nil
}
