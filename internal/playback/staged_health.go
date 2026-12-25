package playback

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// Staged health (usenet.stagedHealth): the resolver may answer a Play's
// Usenet check after its first stage while the rest of the same sample is
// checked in the background (core.StagedHealth). Playback is where the
// background verdict must land before the viewer could be hurt by it.
//
// Segmented delivery (HLS or DASH — both video transcode and video-copy
// remux) can move to another release mid-play without the viewer seeing an
// error: its segmented output restarts at a segment boundary through the
// ordinary failover (watchStagedHealth -> failoverWith -> SwapInput). A
// direct-play or progressive non-segmented HTTP client holds the original
// file's or continuous HTTP response's bytes, where a replacement file ends
// its response. Those sessions wait, after their release is opened and
// probed (which overlaps the background stage), for the background verdict
// before Play answers; a damaged release then fails like any release that
// cannot open, and the next candidate is tried.

// Only Play requests whose session can replace its source may stage validation.
func allowStagedHealth(ctx context.Context, s *session) context.Context {
	if s.exact || s.isKind() || s.offlineOriginal != nil || s.caps.Download || s.caps.OriginalDownload ||
		s.caps.BroadcastBitrateKbps > 0 || s.switchFrom != "" || core.DiscNavigation(ctx) {
		return ctx
	}
	return core.AllowStagedHealth(ctx)
}

func (m *Manager) stagedHealthGate(ctx context.Context, s *session, g *generation) error {
	check := g.res.StagedHealth
	if check == nil || !check.Started() {
		return nil
	}
	// DirectPlay and progressive non-segmented HTTP streams keep their full
	// pre-play check. Segmented HLS/DASH sessions (both video transcode and
	// video-copy remux) can fail over cleanly at a segment boundary.
	dec := m.stagedHealthDecision(ctx, s, g)
	if !check.RequireBeforePlayback && core.StagedHealthAllowed(ctx) && canStagedHealthMidPlay(ctx, s.caps, dec) {
		if err, done := check.Verdict(); !done || !errors.Is(err, core.ErrArticleMissing) {
			if done && err == nil {
				g.noteHealthVerified()
			}
			return nil
		}
	}
	err := check.AwaitForViewer(ctx)
	if errors.Is(err, core.ErrArticleMissing) {
		return core.ErrArticleMissing
	}
	if err == nil {
		g.noteHealthVerified()
	}
	return ctx.Err()
}

// noteHealthVerified records that the rest of the sample passed, too, before
// anything was delivered. The delivery is chosen next: a copy whose health is
// not known goes out as a remux, a sound one as the file it is.
func (g *generation) noteHealthVerified() {
	verified := *g.res
	verified.HealthVerified = true
	g.res = &verified
}

func (m *Manager) stagedHealthDecision(ctx context.Context, s *session, g *generation) core.Decision {
	info := g.infoSnapshot()
	if selection, ok := core.PlaybackSourceDecision(ctx); ok {
		if selection.Decide != nil {
			if dec := selection.Decide(info, g.res); dec.Kind != "" {
				return dec
			}
		}
		opts := selection.Options
		if opts.Protocol != "" || opts.DirectPlay || opts.DirectStream || opts.BurnSubtitles || opts.MaxHeight > 0 {
			video := info.Video()
			if !info.Estimated && video != nil {
				caps := s.caps
				if m.videoOff(caps) {
					caps.NoVideoTranscode = true
				}
				if opts.DirectPlay && !opts.BurnSubtitles {
					originalOpts := opts
					if originalOpts.MaxHeight == 0 {
						originalOpts.MaxHeight = caps.MaxHeight
					}
					if caps.OriginalSourceVideoCandidate(info.Container, video.Codec) && caps.OriginalPlayback.SupportsVideo(info) &&
						len(transcode.OriginalPlaybackBudgetRejection(info, caps, originalOpts, m.config().Transcode.RemoteMaxBitrateKbps)) == 0 {
						return core.Decision{Kind: core.DecisionDirectPlay, Container: info.Container, VideoCodec: video.Codec, VideoCopy: true, Reason: "original_runtime"}
					}
				}
				if m.deps.Transcoder != nil {
					if dec := m.deps.Transcoder.Decide(info, caps, opts); dec.Kind != "" {
						return dec
					}
				} else {
					if dec := transcode.Decide(info, caps, opts, transcode.Policy{RemoteMaxBitrateKbps: m.config().Transcode.RemoteMaxBitrateKbps}); dec.Kind != "" {
						return dec
					}
				}
			}
		}
	}
	dec, _ := m.probedNeedsVideoTranscode(info, s.caps)
	return dec
}

// canStagedHealthMidPlay reports whether a session's delivery path can
// recover from a Stage 2 missing-article verdict at a segment boundary.
func canStagedHealthMidPlay(ctx context.Context, caps core.ClientCaps, dec core.Decision) bool {
	if isProgressiveHTTP(ctx, caps) {
		return false
	}
	switch dec.Kind {
	case core.DecisionTranscode:
		if dec.Container == "" {
			return true
		}
		return isSegmentedContainer(ctx, caps, dec)
	case core.DecisionRemux:
		return isSegmentedContainer(ctx, caps, dec)
	default:
		return false
	}
}

func isProgressiveHTTP(ctx context.Context, caps core.ClientCaps) bool {
	if caps.StaticRead || caps.Download || caps.OriginalDownload {
		return true
	}
	if selection, ok := core.PlaybackSourceDecision(ctx); ok {
		if strings.EqualFold(strings.TrimSpace(selection.Options.Protocol), core.ProtocolHTTP) {
			return true
		}
	}
	switch strings.ToLower(strings.TrimSpace(string(caps.Protocol))) {
	case core.ProtocolHTTP, "webdav", "dlna":
		return true
	}
	if caps.Profiles != nil && len(caps.Profiles.Transcoding) > 0 {
		hasVideo := false
		hasSegmented := false
		for _, p := range caps.Profiles.Transcoding {
			if p.MediaType != "" && !strings.EqualFold(p.MediaType, "video") {
				continue
			}
			hasVideo = true
			d := strings.ToLower(strings.TrimSpace(p.Delivery))
			if d == core.ProtocolHLS || d == core.ProtocolDASH {
				hasSegmented = true
				break
			}
		}
		if hasVideo && !hasSegmented {
			return true
		}
	}
	return false
}

func isSegmentedContainer(ctx context.Context, caps core.ClientCaps, dec core.Decision) bool {
	switch strings.ToLower(strings.TrimSpace(dec.Container)) {
	case transcode.ContainerFMP4, transcode.ContainerMPEGTS:
		return true
	case transcode.ContainerMatroska:
		// Matroska is segmented only when the client uses HLS/DASH Matroska
		// segments, never for a progressive HTTP Matroska response.
		if dec.AndroidMatroskaHLS || slices.Contains(caps.HLSContainers, transcode.ContainerMatroska) {
			return true
		}
		if selection, ok := core.PlaybackSourceDecision(ctx); ok {
			p := strings.ToLower(strings.TrimSpace(selection.Options.Protocol))
			if p == core.ProtocolHLS || p == core.ProtocolDASH {
				return true
			}
		}
		p := strings.ToLower(strings.TrimSpace(string(caps.Protocol)))
		return p == core.ProtocolHLS || p == core.ProtocolDASH
	default:
		return false
	}
}

// watchStagedHealth follows the background verdict of a session that
// started before it (stagedMidPlay). Damage fails the session over through
// the ordinary path, as a failed read of that release would, at the
// viewer's position so the switch lands at a segment boundary before the
// damaged part is reached.
func (m *Manager) watchStagedHealth(s *session, g *generation) {
	if g == nil || g.res.StagedHealth == nil {
		return
	}
	check := g.res.StagedHealth
	if err, done := check.Verdict(); done && !errors.Is(err, core.ErrArticleMissing) {
		return
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.wg.Add(1)
	m.mu.Unlock()
	go func() {
		defer m.wg.Done()
		ctx := g.ctx
		if ctx == nil {
			ctx = s.stopCtx
		}
		err := check.Await(ctx)
		if !errors.Is(err, core.ErrArticleMissing) {
			return
		}
		release := logredact.String(g.res.Release.Name)
		if s.isClosed() || s.current() != g {
			m.log.Info("release health stage 2 found damage after play started; session already moved on", "session", s.id, "release", release)
			return
		}
		g.noteReadFailure(err)
		position, _, known := m.repairHorizon(g, core.RepairEvent{Offset: -1})
		if !known {
			s.mu.Lock()
			position = s.viewerPosition
			s.mu.Unlock()
		}
		fctx, cancel := context.WithTimeout(s.stopCtx, m.opts.FailoverTimeout)
		started := time.Now()
		ng, ferr := m.failoverWith(fctx, s, g, position, failoverOpts{
			reason:       "background health check found missing articles",
			followPlayer: true, preserveBuffer: true, inputFailure: true,
		})
		cancel()
		switched := ferr == nil && ng != nil && ng != g
		m.log.Warn("release health stage 2 found damage after play started", "session", s.id, "release", release,
			"at", position, "failover", switched, "failover_ms", time.Since(started).Milliseconds(), "err", ferr)
	}()
}
