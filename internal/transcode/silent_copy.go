package transcode

import (
	"errors"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/logredact"
)

var errSilentCopy = errors.New("transcode: copy read its source without publishing a segment")

// copyInput measures the source bytes given to one run. The lease counts for
// the whole session, so each run keeps the count it started from.
type copyInput struct {
	lease interface{ EncoderInputWritten() int64 }
	start int64
}

func trackCopyInput(lease core.EncoderInputLease) copyInput {
	counted, ok := lease.(interface{ EncoderInputWritten() int64 })
	if !ok {
		return copyInput{}
	}
	return copyInput{lease: counted, start: counted.EncoderInputWritten()}
}

// delivered reports whether the run was given at least film's worth of the
// file at its average bitrate. Unknown delivery or bitrate proves nothing.
func (in copyInput) delivered(info core.MediaInfo, film time.Duration) bool {
	kbps := SourceBitrateKbps(info)
	return in.lease != nil && kbps > 0 &&
		float64(in.lease.EncoderInputWritten()-in.start) >= float64(kbps)*125*film.Seconds()
}

// reportSilentCopy moves the play to another source when a segment request
// gave up on a video copy that has published nothing. A copy only repackages
// the video, so once it was given as much film as the request waited, it had
// enough to publish. An encode may just be slow to start, and a source below
// that rate is a slow source, which playback already handles.
func (s *Session) reportSilentCopy() {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.cur
	if s.closed || s.liveInput || s.inputFailed || s.pausedAt.Load() != 0 ||
		r == nil || r.finished || r.stopped || r.stalled || r.paused ||
		s.stalledInputLocked(r.startSeg) || r.produced > 0 || !r.spec.Decision.VideoCopy ||
		!r.copyInput.delivered(r.spec.Info, s.m.opts.segmentPadLimit) {
		return
	}
	s.failCopyLocked(r, errSilentCopy, "copy published no segment; changing source")
}

// failCopyLocked reports the input of a copy that ffmpeg is still running.
// The run is replaced, not failed, so nothing else would log what ffmpeg said.
func (s *Session) failCopyLocked(r *run, cause error, msg string) {
	s.failErr = cause
	s.log.Warn(msg, "run", r.seq, "segment", r.startSeg, "stderr", r.stderrTail())
	s.notifyInputFailureLocked(r)
}

func (r *run) stderrTail() string {
	if r.stderr == nil {
		return ""
	}
	return tail(logredact.Source(r.stderr.String()), 1500)
}

var errRejectedCopy = errors.New("ffmpeg could not convert the video packets for this player")

// rejectedCopyPackets is how many refused video packets end a copy that has
// published nothing: about one second of film. A few can be a damaged opening.
const rejectedCopyPackets = 24

// rejectedVideoPacket reports ffmpeg's line for one video packet that a
// bitstream filter refused. ffmpeg drops the packet and keeps running.
func rejectedVideoPacket(line string) bool {
	return strings.Contains(line, "[vost#") && strings.Contains(line, "Error applying bitstream filters to a packet")
}

// reportRejectedCopyLocked moves the play to another source while ffmpeg is
// still running, when its bitstream filter refuses the video packets and no
// segment was published. The file causes this, so playback also remembers not
// to open the release again. H.264 copies are encoded instead (recoverCopyLocked).
func (s *Session) reportRejectedCopyLocked(r *run) {
	if r.rejectedPackets.Load() < rejectedCopyPackets || s.cur != r ||
		s.closed || s.liveInput || s.inputFailed || r.finished || r.stopped || r.stalled ||
		r.produced > 0 || !r.spec.Decision.VideoCopy {
		return
	}
	if v := r.spec.Info.Video(); v == nil || v.Codec != "hevc" {
		return
	}
	if r.spec.stripsWithDoviRPU() {
		s.stripDVUnits = true
		s.log.Warn("copy rejects its video packets; stripping Dolby Vision with filter_units", "run", r.seq, "segment", r.startSeg, "stderr", r.stderrTail())
		err := s.startRunForLocked(r.startSeg, r.spec.BigProbe, "Dolby Vision strip fallback")
		if err == nil || errors.Is(err, errStartInterrupted) || errors.Is(err, errStartSuperseded) {
			return
		}
		// The refused run is already stopped. Without a source change the
		// waiting request would only see the start error.
		s.log.Warn("could not start the Dolby Vision strip fallback", "segment", r.startSeg, "err", err)
	}
	s.failCopyLocked(r, &core.PlaybackFileError{Cause: errRejectedCopy}, "copy rejects its video packets; changing source")
}

// stripsWithDoviRPU reports whether the run strips Dolby Vision with dovi_rpu
// and may be tried once more with filter_units. Only dovi_rpu removes the
// Dolby Vision configuration record. FFmpeg's Matroska muxer writes that
// record whenever it is present, so a Matroska copy changes source instead.
// hevc_metadata reads every NAL as dovi_rpu does, so a copy that rebuilds its
// parameter sets with it would be refused again.
func (s runSpec) stripsWithDoviRPU() bool {
	return s.Decision.VideoCopy && s.Decision.StripDolbyVision && !s.StripDVUnits &&
		s.Decision.Container != ContainerMatroska && s.rebuildParameterSets() != "hevc_metadata"
}
