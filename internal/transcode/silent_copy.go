package transcode

import (
	"errors"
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
	s.failErr = errSilentCopy
	// The run is replaced, not failed, so nothing else would log what ffmpeg said.
	stderr := ""
	if r.stderr != nil {
		stderr = tail(logredact.Source(r.stderr.String()), 1500)
	}
	s.log.Warn("copy published no segment; changing source", "run", r.seq, "segment", r.startSeg, "stderr", stderr)
	s.notifyInputFailureLocked(r)
}
