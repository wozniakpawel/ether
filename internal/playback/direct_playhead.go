package playback

import (
	"time"

	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

// directReadGap joins the ranges of a player that reads its file piece by
// piece. A larger step, or one back, is a seek. It is at most the part of the
// file that half a minute of a two-hour film takes.
const directReadGap = 8 << 20

// directRead is the stretch of the original file a direct-play client is
// reading. A player buffers ahead, so its end is not where the picture is.
type directRead struct {
	from, to int64
	since    time.Time // the first read of the stretch
}

func (s *session) noteDirectRead(from, to, size int64, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := &s.directRead
	if r.since.IsZero() || from < r.from || from > r.to+min(directReadGap, size/240) {
		*r = directRead{from: from, to: to, since: now}
		return
	}
	r.to = max(r.to, to)
}

// directPlayhead is where the viewer is when the source fails at failedAt:
// the player's last report, or the start of a seek it has not reported yet,
// and up to viewerReportGap more while it plays. The picture is never ahead
// of the failed read. Without any report the picture runs since the player
// began to read there.
func (s *session) directPlayhead(g *generation, failedAt time.Duration, now time.Time) time.Duration {
	s.mu.Lock()
	since, at, playing, read := s.viewerAt, s.viewerPosition, s.viewerState == "playing", s.directRead
	s.mu.Unlock()
	// Players also go back to the header at the start of a file and to the
	// index at its end. That moves no picture.
	size := g.src.Size()
	if since.IsZero() {
		if read.since.IsZero() || read.from >= size-size/100 {
			return failedAt
		}
		return min(g.timeMapSnapshot().TimeAt(read.from)+max(0, now.Sub(read.since)), failedAt)
	}
	seek := read.since.After(since) && read.from > size/100 && read.from < size-size/100
	// Zero is also what is kept of a report that could not be true yet. A
	// player that resumed in the middle started to read there.
	if seek || at == 0 {
		at, since = g.timeMapSnapshot().TimeAt(read.from), read.since
	}
	if playing {
		at += min(max(0, now.Sub(since)), viewerReportGap)
	}
	return min(max(0, at), failedAt)
}

// SetDirectAudio notes the audio track an app was given for the original file it
// plays by itself, so that a replacement goes on in its language.
func (m *Manager) SetDirectAudio(id string, stream int) {
	if s := m.lookup(id); s != nil {
		s.mu.Lock()
		s.directAudio = &stream
		s.mu.Unlock()
	}
}

// viewerReportGap bounds how far the picture moves on from its last report.
const viewerReportGap = 30 * time.Second

// carryAudio picks the track for the restart: the language being heard, else
// one the viewer prefers. It reports whether the language stays the same, or
// nothing says that it does not.
//
// Without a known language it leaves the choice to the rules of the restart.
func (g *generation) carryAudio(playing, wanted []string) bool {
	if len(playing) == 0 {
		return true
	}
	info := g.infoSnapshot()
	pos, lang := failoverAudioTrack(info, playing)
	keeps := pos >= 0
	if !keeps {
		pos, lang = failoverAudioTrack(info, wanted)
	}
	if pos >= 0 {
		index := info.Streams[pos].Index
		g.mu.Lock()
		g.info.PreferredAudioLanguage = lang
		g.restartAudioStream = &index
		g.mu.Unlock()
	}
	return keeps || info.Estimated || info.StreamListIncomplete ||
		len(releasepolicy.ProbedAudioLanguages(info.Streams)) == 0
}
