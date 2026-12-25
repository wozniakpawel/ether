package playback

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

var errStalledPlaybackRead = errors.New("playback: source read made no progress")

type stalledReleaseKey struct {
	title   core.RatingKey
	release string
}

type stalledFileRange struct {
	name           string
	size           int64
	offset, length int64
}

func (m *Manager) recoverStalledRead(s *session, g *generation, hls core.HLSSession, seekSource core.RecoveryBufferSource, recovery core.RecoveryBuffer, read *sourceRead, now time.Time, realPlay bool) {
	if s.current() != g || !g.reads.contains(read) {
		return
	}
	previous := g.deadRead.Swap(read)
	if previous != read {
		m.rememberStalledRead(g, read)
		// A live read that made no progress is source evidence on its
		// own. Keep the verdict even if this client can't switch sources.
		if observer, ok := m.deps.Resolver.(core.PlaybackSourceSpeedObserver); ok && realPlay {
			g.observePlaybackSpeed(observer, s.ident.key, now, true)
		}
	}

	at := g.directFailureTime(read.offset)
	if position, ok := hls.(core.PlaybackPosition); ok {
		at = position.RequestedPosition()
	}
	if output, ok := hls.(interface {
		NoteStalledInput(string, time.Duration, time.Time, func() bool)
	}); ok && previous != read {
		output.NoteStalledInput(m.urlFor(g), at, recovery.SeekAt, func() bool { return g.reads.contains(read) })
	}

	attempted := g.deadReadAttempt.Load()
	sameRange := attempted != nil && attempted.offset == read.offset && attempted.length == read.length
	if !sameRange {
		if m.startDownFailover(s, g, at, failoverOpts{
			reason: "media source stalled", hardStall: true, followPlayer: true, preserveBuffer: true,
			stillNeeded: func() bool {
				s.mu.Lock()
				active := s.cur == g && !s.closed && s.viewerState != "paused" && s.viewerState != "stopped"
				s.mu.Unlock()
				return active && (seekSource == nil || seekSource.RecoveryBuffer().SeekAt == recovery.SeekAt)
			},
		}) {
			g.deadReadAttempt.Store(read)
		}
	}
	if read.interrupt != nil {
		read.interrupt(errStalledPlaybackRead)
	}
}

func (m *Manager) rememberStalledRead(g *generation, read *sourceRead) {
	if read.length <= 0 {
		return
	}
	key := stalledReleaseKey{g.sess.ident.key, g.releaseID()}
	span := stalledFileRange{g.src.Name(), g.src.Size(), read.offset, read.length}
	m.stalledMu.Lock()
	defer m.stalledMu.Unlock()
	if m.stalledRanges == nil {
		m.stalledRanges = make(map[stalledReleaseKey]map[stalledFileRange]uint64)
	}
	if m.stalledRanges[key] == nil {
		m.stalledRanges[key] = make(map[stalledFileRange]uint64)
	}
	m.stalledVersion++
	m.stalledRanges[key][span] = m.stalledVersion
}

func (m *Manager) releaseNeedsStallVerification(key core.RatingKey, id string) bool {
	m.stalledMu.Lock()
	defer m.stalledMu.Unlock()
	return len(m.stalledRanges[stalledReleaseKey{key, id}]) != 0
}

func (m *Manager) clearStalledRangeLocked(key stalledReleaseKey, span stalledFileRange) {
	delete(m.stalledRanges[key], span)
	if len(m.stalledRanges[key]) == 0 {
		delete(m.stalledRanges, key)
	}
}

// Only a successful read covering the failed range can repair its verdict.
func (m *Manager) noteStalledRangeRead(g *generation, offset, length int64) {
	if read := g.deadRead.Load(); read != nil && offset <= read.offset && offset+length >= read.offset+read.length {
		g.deadRead.CompareAndSwap(read, nil)
	}
	if read := g.deadReadAttempt.Load(); read != nil && offset <= read.offset && offset+length >= read.offset+read.length {
		g.deadReadAttempt.CompareAndSwap(read, nil)
	}
	if !g.waitsSilently() {
		return
	}
	key := stalledReleaseKey{g.sess.ident.key, g.releaseID()}
	m.stalledMu.Lock()
	defer m.stalledMu.Unlock()
	for span := range m.stalledRanges[key] {
		if offset <= span.offset && offset+length >= span.offset+span.length &&
			g.src.Name() == span.name && g.src.Size() == span.size {
			m.clearStalledRangeLocked(key, span)
		}
	}
}

func (m *Manager) verifyStalledRanges(ctx context.Context, g *generation) error {
	key := stalledReleaseKey{g.sess.ident.key, g.releaseID()}
	m.stalledMu.Lock()
	pending := make(map[stalledFileRange]uint64, len(m.stalledRanges[key]))
	for span, version := range m.stalledRanges[key] {
		if g.src.Name() == span.name && g.src.Size() == span.size {
			pending[span] = version
		}
	}
	m.stalledMu.Unlock()
	if len(pending) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	for span, version := range pending {
		if _, err := m.trialSourceRange(ctx, g, span.offset, span.length); err != nil {
			return errors.Join(core.ErrSourceUnavailable, err)
		}
		m.stalledMu.Lock()
		if m.stalledRanges[key][span] == version {
			m.clearStalledRangeLocked(key, span)
		}
		m.stalledMu.Unlock()
	}
	return nil
}

// StalledSourceContinuation authorizes an existing encoder grant after its
// pinned tracks have been checked against a replacement for a stalled input.
func (m *Manager) StalledSourceContinuation(id, encoderID, requestedRevision, currentRevision string) bool {
	s := m.lookup(id)
	if s == nil || requestedRevision == "" || currentRevision == "" {
		return false
	}
	g := s.current()
	return g != nil && g.stalledFromRevision == requestedRevision && g.stalledEncoderID == encoderID &&
		core.SourceRevision(&core.PlaySession{Key: s.ident.key, Source: g.src}) == currentRevision
}
