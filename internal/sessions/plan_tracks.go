package sessions

import (
	"context"
	"errors"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func (b *Broker) selectPlanTracks(ctx context.Context, req *frontend.PlanRequest, title *core.Title, ps *core.PlaySession) error {
	audioSet, subtitleSet := req.Intent.AudioSet, req.Intent.SubtitleSet
	opts := &req.Intent.Options
	if defaults := ps.AudioFallback; defaults != nil {
		if !audioSet && defaults.Audio >= 0 && pickedLanguageTrack(req.Intent, ps.Info) < 0 {
			opts.AudioStream, audioSet = defaults.Audio, true
		}
		if !subtitleSet && defaults.Subtitle >= 0 {
			opts.SubtitleStream, subtitleSet = defaults.Subtitle, true
		}
	}
	err := selectInPickedLanguage(&req.Intent, ps.Info, audioSet, func(opts core.DecideOptions, audioSet bool) (core.DecideOptions, error) {
		return b.selectTracks(ctx, req.Viewer, req.Device, req.Caps, title, ps.Info, opts, audioSet, subtitleSet)
	})
	if err == nil {
		b.notePickedSubtitle(ctx, req, ps.Info)
	}
	return err
}

// notePickedSubtitle marks an image subtitle that came back because the viewer
// picked a subtitle for this title by hand before. decideTracks converts the
// video for it, which it does not do for one that only the rules chose.
func (b *Broker) notePickedSubtitle(ctx context.Context, req *frontend.PlanRequest, info core.MediaInfo) {
	req.Intent.SubtitlePicked = false
	index := req.Intent.Options.SubtitleStream
	if b.deps.DB == nil || req.Viewer == nil || req.Intent.SubtitleSet || index < 0 ||
		!slices.ContainsFunc(info.Streams, func(s core.StreamInfo) bool {
			return s.Type == "subtitle" && s.Index == index && !core.IsTextSubtitle(s.Codec)
		}) {
		return
	}
	// Without a record, or when it can't be read, the rules chose.
	_ = b.deps.DB.QueryRowContext(ctx, `SELECT manual<>0 FROM sessions_subtitle_intent WHERE viewer_id=? AND rating_key=?`, req.Viewer.ID, int64(req.Item)).Scan(&req.Intent.SubtitlePicked)
}

// selectTracks applies the viewer's preferences to what the client left open.
func (b *Broker) selectTracks(ctx context.Context, viewer *core.Viewer, device core.Device, caps core.ClientCaps, title *core.Title, info core.MediaInfo, opts core.DecideOptions, audioSet, subtitleSet bool) (core.DecideOptions, error) {
	asked := opts.SubtitleStream
	var err error
	switch {
	case b.deps.SelectScopedTracks != nil:
		opts, err = b.deps.SelectScopedTracks(ctx, viewer, device, title, info, opts, audioSet, subtitleSet)
	case b.deps.SelectTracks != nil:
		opts, err = b.deps.SelectTracks(ctx, viewer, title, info, opts, audioSet, subtitleSet)
	default:
		return opts, nil
	}
	if err != nil || subtitleSet && opts.SubtitleStream == asked || opts.SubtitleStream < 0 {
		return opts, err
	}
	for pos, stream := range info.Streams {
		if stream.Type == "subtitle" && stream.Index == opts.SubtitleStream {
			opts.SubtitleStream = info.Streams[transcode.TextSubtitleForClient(info, pos, caps)].Index
			break
		}
	}
	return opts, nil
}

// pinRequestedTracks binds a plan to the exact source revision when the
// client asked for a specific audio or subtitle stream, and pins that
// revision so the source cannot silently fail over under the client's track
// choice. It is shared by the catalogue plan and the plugin kind plan so both
// honour explicit stream-index selection with identical ETag and pinning
// semantics (spec §15.1). Requested positions the source cannot honour are
// dropped first (dropStaleTracks), so a stale id never pins or fails a start.
//
// It returns the current session snapshot (which may have been re-read under
// the pin) and whether a pin was taken; the caller must release it with
// releasePlanSource on a plan that is not stored. On error it returns the
// original ps unchanged (never nil) so the caller's deferred release stays
// valid.
func (b *Broker) pinRequestedTracks(ctx context.Context, req *frontend.PlanRequest, ps *core.PlaySession) (*core.PlaySession, bool, error) {
	if req.Protocol == "vela" && ps.Info.Estimated {
		return ps, false, frontend.ErrTrackSourceUnavailable
	}
	dropStaleTracks(&req.Intent, ps.Info)
	if req.Intent.AudioOrdinal != nil || req.Intent.SubtitleOrdinal != nil {
		if ps.Info.Estimated {
			return ps, false, frontend.ErrTrackSourceUnavailable
		}
		if req.ExpectedSourceETag == "" {
			req.ExpectedSourceETag = sourceRevision(ps)
			if req.ExpectedSourceETag == "" {
				return ps, false, frontend.ErrTrackSourceUnavailable
			}
		}
	}
	if req.ExpectedSourceETag == "" {
		return ps, false, nil
	}
	pins, ok := b.deps.Playback.(core.PlaybackRevisionPin)
	if !ok {
		if req.Intent.AudioOrdinal != nil || req.Intent.SubtitleOrdinal != nil {
			return ps, false, frontend.ErrTrackSourceUnavailable
		}
		return ps, false, frontend.ErrSourceGone
	}
	if err := pins.PinSourceRevision(ctx, ps.ID, req.ExpectedSourceETag); err != nil {
		if ctx.Err() != nil {
			return ps, false, ctx.Err()
		}
		if errors.Is(err, core.ErrSourceChanged) {
			return ps, false, frontend.ErrSourceGone
		}
		return ps, false, err
	}
	current, ok := b.deps.Playback.Session(ps.ID)
	if !ok || current == nil || sourceRevision(current) != req.ExpectedSourceETag {
		return ps, true, frontend.ErrSourceGone
	}
	return current, true, nil
}

// pinOriginalRuntime pins the opened source revision only when the admitted
// decision actually uses Vela's custom original-file runtime (and its optional
// sidecar audio rendition), leaving ordinary browser <video> direct play and
// HLS/MSE sessions free to fail over across releases.
func (b *Broker) pinOriginalRuntime(ctx context.Context, req *frontend.PlanRequest, ps *core.PlaySession, dec core.Decision, pinned bool) (*core.PlaySession, bool, error) {
	if pinned || dec.Reason != "original_runtime" {
		return ps, pinned, nil
	}
	if ps.Info.Estimated {
		return ps, false, frontend.ErrTrackSourceUnavailable
	}
	if req.ExpectedSourceETag == "" {
		req.ExpectedSourceETag = sourceRevision(ps)
		if req.ExpectedSourceETag == "" {
			return ps, false, frontend.ErrTrackSourceUnavailable
		}
	}
	return b.pinRequestedTracks(ctx, req, ps)
}

// releaseRuntimePin lets another copy take over once a play of the original file has
// become a conversion. Only the player that reads the file itself needs this very
// one; held on, a conversion of a copy that is too slow could never step down.
func (b *Broker) releaseRuntimePin(s *brokerSession) {
	b.mu.Lock()
	live := b.sessions[s.public.ID]
	held := live != nil && live.runtimePin && live.sourcePinned
	if held {
		live.sourcePinned, s.sourcePinned = false, false
	}
	b.mu.Unlock()
	if pins, ok := b.deps.Playback.(core.PlaybackRevisionPin); ok && held {
		pins.UnpinSourceRevision(s.playID)
	}
}

// restoreRuntimePin holds the file again for a player that goes back to it. When
// another copy has taken over, it hears that the file is gone and plans anew.
func (b *Broker) restoreRuntimePin(ctx context.Context, s *brokerSession) error {
	if !s.runtimePin || s.sourcePinned {
		return nil
	}
	pins, ok := b.deps.Playback.(core.PlaybackRevisionPin)
	if !ok {
		return frontend.ErrSourceGone
	}
	if err := pins.PinSourceRevision(ctx, s.playID, s.sourceETag); err != nil {
		if errors.Is(err, core.ErrSourceChanged) {
			return frontend.ErrSourceGone
		}
		return err
	}
	b.mu.Lock()
	live := b.sessions[s.public.ID]
	held := live != nil && !live.sourcePinned && live.playID == s.playID
	if held {
		live.sourcePinned, s.sourcePinned = true, true
	}
	b.mu.Unlock()
	if !held {
		pins.UnpinSourceRevision(s.playID)
	}
	return nil
}

// decideTracks decides delivery. When a subtitle the viewer's rules chose
// (not one the client named) is what makes the start impossible, such as an
// image subtitle whose burn-in needs a video encode this server or request
// does not allow, it decides again without that subtitle and playback starts.
// The same when such a subtitle is the only reason to convert the video: the
// film keeps its picture, and the viewer can still pick the subtitle.
// A subtitle the client named keeps the clear refusal, and is burned in where
// that is allowed.
func (b *Broker) decideTracks(ps *core.PlaySession, req *frontend.PlanRequest) (core.Decision, error) {
	dec, err := b.decideProfile(ps, *req)
	named := req.Intent.SubtitleSet || (req.Intent.Hints != nil && req.Intent.Hints.ManualSubtitle)
	if named || req.Intent.Options.SubtitleStream < 0 {
		return dec, err
	}
	noEncode := (req.Channel == "" && b.videoOff(req.Caps)) || (req.Intent.AllowTranscoding != nil && !*req.Intent.AllowTranscoding)
	burns := err == nil && dec.BurnSubtitles && decisionEncodesVideo(dec, ps.Info)
	var incompatible *frontend.NoCompatiblePathError
	switch {
	case err == nil && (!burns || !noEncode && req.Intent.SubtitlePicked):
		return dec, nil
	case err != nil && !errors.Is(err, core.ErrVideoTranscodingDisabled) && !errors.As(err, &incompatible):
		return dec, err
	}
	retry := *req
	retry.Intent.Options.SubtitleStream = -1
	retry.Intent.Options.BurnSubtitles = false
	without, retryErr := b.decideProfile(ps, retry)
	if retryErr != nil || burns && !noEncode && decisionEncodesVideo(without, ps.Info) {
		return dec, err
	}
	*req = retry
	return without, nil
}
