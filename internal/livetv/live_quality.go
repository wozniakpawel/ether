package livetv

import (
	"cmp"
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// SessionWithQuality is Session for an app that names the viewer's quality only
// after the tune, as Plex does. The choice stays with the session: later requests
// without one, and rejoins, keep it.
func (s *Service) SessionWithQuality(ctx context.Context, id string, u *core.User, quality frontend.LiveTVPlaybackQuality) (SessionInfo, error) {
	ss, err := s.getSession(ctx, id, u)
	if err != nil {
		return SessionInfo{}, err
	}
	if quality.MaxBitrateKbps > 0 || quality.MaxHeight > 0 {
		s.limitSession(ctx, ss, quality)
	}
	return s.Session(ctx, id, u)
}

// limitSession applies a late quality to a channel in shared pictures. It never
// waits for media, restarts the source or refuses the viewer.
//
// The bitrate is a limit. The size is what the viewer would like, not what their
// device can show: they get it where that leaves an encoder free.
func (s *Service) limitSession(ctx context.Context, ss *session, quality frontend.LiveTVPlaybackQuality) {
	ss.prepareMu.Lock()
	defer ss.prepareMu.Unlock()
	ss.mu.Lock()
	if !ss.lateQuality {
		ss.lateQuality, ss.tuneKbps = true, ss.caps.MaxBitrateKbps
	}
	kbps := cmp.Or(quality.MaxBitrateKbps, ss.caps.MaxBitrateKbps)
	if ss.tuneKbps > 0 {
		kbps = min(kbps, ss.tuneKbps)
	}
	lease := ss.broadcast
	if ss.closed || lease == nil || !lease.broadcast.shared() || ss.caps.MaxBitrateKbps == kbps && ss.lateHeight == quality.MaxHeight {
		ss.mu.Unlock()
		return
	}
	ss.caps.MaxBitrateKbps, ss.lateHeight = kbps, quality.MaxHeight
	caps, c, user := ss.caps, ss.info.Channel, ss.user
	ss.mu.Unlock()

	b := lease.broadcast
	step := b.steps().step(caps)
	if quality.MaxHeight > 0 && (caps.MaxHeight <= 0 || quality.MaxHeight < caps.MaxHeight) {
		wanted := caps
		wanted.MaxHeight = quality.MaxHeight
		if liked := b.steps().step(wanted); b.makes(liked) || s.encodersToSpare() {
			step = liked
		}
	}
	if lease.limitTo(kbps, step) {
		s.logViewerLimit(ss, kbps, step)
		return
	}
	key, running := s.broadcasts.keyOf(b)
	runner, ok := s.transcoder().(transcode.ContinuousRunner)
	if running && ok {
		launch := broadcastLaunch{channel: c, user: user, caps: caps, key: key, runner: runner, format: b.format, outputHeight: step.height, bitrate: step.kbps, picture: b.pictureNow(), late: true}
		next, info, err := s.launchBroadcast(ctx, ss, launch)
		if err != nil && kbps < lastShareKbps && b.steps().full.height > 1080 {
			// Before a 4K picture is squeezed into this limit, the channel goes to
			// 1080p, as it would for a new viewer with a higher one.
			launch.caps.MaxBitrateKbps = lastShareKbps
			if next, info, err = s.launchBroadcast(ctx, ss, launch); err == nil {
				next.limitTo(kbps, pictureStep{})
			}
		}
		if err == nil {
			ss.mu.Lock()
			if ss.closed || ss.broadcast != lease {
				ss.mu.Unlock()
				next.close()
				return
			}
			ss.broadcast, ss.info.MediaInfo = next, &info
			if !ss.firstMediaDelivered {
				// Nothing was seen of the first picture. Start with this one.
				ss.delivery.reset()
			}
			ss.mu.Unlock()
			lease.close()
			s.logViewerLimit(ss, kbps, step)
			return
		}
		s.sessionLog(ss).Info("live viewer quality has no picture of its own", "limit_kbps", kbps, "reason", err)
	}
	if lease.limitTo(kbps, pictureStep{}) {
		s.logViewerLimit(ss, kbps, step)
	}
	// Otherwise that encoder just ended, and the session rejoins with the limit.
}

// makes reports whether step is one of the pictures running now.
func (b *broadcast) makes(step pictureStep) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, r := range b.renditions {
		if r.own.height == step.height && r.own.kbps == step.kbps {
			return true
		}
	}
	return false
}

// encodersToSpare reports that one more encoder still leaves one for a movie.
func (s *Service) encodersToSpare() bool {
	encoders, ok := s.transcoder().(interface {
		VideoEncoderLimit() int
		EncodingCount() int
	})
	if !ok {
		return false
	}
	limit := encoders.VideoEncoderLimit()
	return limit <= 0 || limit-encoders.EncodingCount() >= 2
}

func (s *Service) logViewerLimit(ss *session, kbps int, step pictureStep) {
	s.sessionLog(ss).Info("live viewer limit applied", "limit_kbps", kbps, "picture_height", step.height, "picture_kbps", step.kbps)
}

// limitTo changes the viewer's limit where they are, if step is that picture. The
// zero step applies it whatever the picture: with no other to move to, everyone on
// it gets what this viewer allows, but no less than lastShareKbps before the others left.
func (l *broadcastLease) limitTo(kbps int, step pictureStep) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.broadcast
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.renditions[l.rendition]
	if l.closed || r == nil || l.attached != nil && l.attached != r {
		return false
	}
	if step != (pictureStep{}) && (step.height != r.own.height || step.kbps != r.own.kbps) {
		return false
	}
	delete(r.alone, l)
	if r.viewers > 1 && kbps < lastShareKbps {
		// Their choice must not spoil the picture of the others on it.
		if r.alone == nil {
			r.alone = map[*broadcastLease]int{}
		}
		r.alone[l] = kbps
		kbps = lastShareKbps
	}
	l.startBefore = nextSegment(r)
	b.unlimitLocked(r, l.limit)
	l.limit, l.fromSet = kbps, kbps >= r.own.kbps // decided again for a viewer who has seen nothing
	b.limitLocked(r, kbps)
	b.updateExtraLocked()
	return true
}

func (t *broadcastTimeline) reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for len(t.spans) > 0 {
		t.dropLocked()
	}
	t.opened, t.epoch, t.cutoff = 0, time.Time{}, time.Time{}
}
