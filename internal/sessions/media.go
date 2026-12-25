package sessions

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/caps"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/mediasafety"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/streamgrant"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func interruptMediaReads(reads []*core.ReadRetirement) {
	for _, tracker := range reads {
		if tracker != nil {
			tracker.Interrupt()
		}
	}
}

func waitReadRetirement(reads []*core.ReadRetirement) {
	interruptMediaReads(reads)
	for _, tracker := range reads {
		if tracker != nil {
			<-tracker.Seal()
		}
	}
}

func (b *Broker) stopBeforeStream(ctx context.Context, id string, req frontend.StreamRequest) error {
	if !req.NoEncoderWait {
		b.transcodeStop(id)
		return nil
	}
	wait, cancel := context.WithTimeout(ctx, versionSwitchRetireWait)
	defer cancel()
	return b.retireVersionPrimary(wait, id)
}

// MintEncoderInput reserves a local encoder input lease for playID.
func (b *Broker) MintEncoderInput(ctx context.Context, playID string) (core.EncoderInputLease, error) {
	return b.mintEncoderInput(ctx, playID)
}

func (b *Broker) mintEncoderInput(ctx context.Context, playID string) (core.EncoderInputLease, error) {
	return frontend.ReservePlaybackEncoderInput(ctx, b.deps.Playback, playID)
}

func androidMediaBrowser(c core.ClientCaps) bool {
	return (c.Protocol == "jellyfin" || c.Protocol == "emby") && caps.AndroidMobile(c)
}

type hlsSeekHandover struct {
	session *brokerSession
	output  *transcode.Session
}

func (b *Broker) StartStream(ctx context.Context, a frontend.SessionAccess, id string, req frontend.StreamRequest) (_ string, streamErr error) {
	streamReqStarted := time.Now()
	if (req.AudioStream != nil || req.SubtitleStream != nil) && req.Format != frontend.StreamHLS && req.Format != frontend.StreamDASH {
		return "", core.ErrNotAvailable
	}
	if req.CopyRecovery != nil && (a.Protocol != "vela" || req.Format != frontend.StreamHLS ||
		!req.ReencodeVideo || !req.AdaptiveHLS || req.PrepareOnly) {
		return "", core.ErrNotAvailable
	}
	if req.FixedQualityRung != "" && (a.Protocol != "vela" || req.Format != frontend.StreamHLS ||
		req.PrepareOnly || !req.Continuous || req.RestoreVideoCopy) {
		return "", core.ErrNotAvailable
	}
	if req.PrepareOnly && (a.Protocol != "vela" || req.Format != frontend.StreamHLS) {
		return "", core.ErrNotAvailable
	}
	if req.Position < 0 || req.SegmentDuration < 0 {
		return "", core.ErrNotAvailable
	}
	if path, handled, err := b.forwardNeutralControl(ctx, a, id, "stream", frontend.Timeline{}, req); handled {
		return path, err
	}
	s, viewer, err := b.access(ctx, a, id)
	if err != nil {
		return "", err
	}
	if s.allowTranscoding != nil && !*s.allowTranscoding {
		defer func() { streamErr = frontend.WithoutPlaybackConversion(streamErr) }()
	}
	if !req.PrepareOnly && viewer.ID == s.public.ViewerID {
		request := frontend.PlanRequest{Viewer: viewer, Item: s.public.Item, Channel: s.public.Channel, Protocol: a.Protocol, Device: a.Device, Caps: s.caps, Intent: frontend.PlayIntent{AllowTranscoding: s.allowTranscoding}}
		defer func() { b.reportPlaybackFailure(ctx, "delivery", request, nil, streamErr, time.Time{}) }()
	}

	if err := ctx.Err(); err != nil {
		return "", err
	}
	select {
	case b.startSlots <- struct{}{}:
		defer func() { <-b.startSlots }()
	default:
		return "", &frontend.SessionBusyError{RetryAfter: time.Second}
	}
	gateKey := ownerGateKey(s.public.ViewerID, s.clientID)
	if s.live && s.multiviewGroup != "" {
		gateKey = tileGateKey(s.public.ViewerID, s.clientID, s.multiviewGroup, s.multiviewTile)
	}
	unlock, err := b.gates.Acquire(ctx, gateKey)
	if err != nil {
		return "", err
	}
	defer unlock()
	s, viewer, err = b.access(ctx, a, id)
	if err != nil {
		return "", err
	}
	if viewer.ID != s.public.ViewerID {
		viewer, err = b.deps.ActiveViewer(ctx, s.public.ViewerID)
	}
	if err != nil || !b.currentMediaPolicy(ctx, viewer, s) {
		return "", core.ErrUnauthorized
	}
	if !s.live {
		b.stampViewerTranscoding(viewer, &s.caps)
	}
	if s.restored {
		if req.AudioStream != nil || req.SubtitleStream != nil || req.StreamMaxWidth > 0 || req.StreamMaxHeight > 0 {
			return "", core.ErrNotAvailable
		}
		if req.Format != s.format || req.Position != s.streamPosition || req.SegmentDuration != s.segmentDuration {
			return "", core.ErrNotAvailable
		}
		if hs, ok := b.transcodeSession(id); !ok || hs == nil {
			return "", core.ErrNotAvailable
		}
		if err = b.saveNeutralBinding(ctx, id, false); err != nil {
			return "", err
		}
		return "/sessions/media/" + s.public.ID + "/" + s.grant + "/master.m3u8", nil
	}
	if remote, ok := b.deps.Playback.(interface {
		RevalidateSession(context.Context, string) error
	}); ok {
		if err := remote.RevalidateSession(ctx, s.playID); err != nil {
			return "", err
		}
	}
	if s.originalFailure {
		return "", frontend.ErrVersionUnavailable
	}
	if req.ExpectedOriginalRevision != nil {
		revision := ""
		if s.originalReplaced {
			revision = s.sourceETag
		}
		if *req.ExpectedOriginalRevision != revision {
			return "", frontend.ErrSourceGone
		}
	}

	if s.sourcePinned {
		ps, ok := b.deps.Playback.Session(s.playID)
		if !ok || ps == nil || sourceRevision(ps) != s.sourceETag {
			return "", frontend.ErrSourceGone
		}
	}
	if req.Format != frontend.StreamDirect && req.Format != frontend.StreamHLS && req.Format != frontend.StreamDASH && req.Format != frontend.StreamHTTP {
		return "", core.ErrNotAvailable
	}
	if !req.PrepareOnly && (s.format == "" || req.Position != s.streamPosition) {
		if noter, ok := b.deps.Playback.(interface{ NoteStartPosition(string, time.Duration) }); ok {
			noter.NoteStartPosition(s.playID, req.Position)
		}
	}
	path := "/sessions/media/" + s.public.ID + "/" + s.grant + "/"
	if s.live {
		if req.AudioStream != nil || req.SubtitleStream != nil {
			return "", core.ErrNotAvailable
		}
		if req.Format != frontend.StreamHLS {
			return "", core.ErrNotAvailable
		}
		if req.ReencodeVideo || req.MaxHeight != nil {
			if req.ReencodeVideo && a.Protocol != "silo" && a.Protocol != "vela" {
				return "", core.ErrNotAvailable
			}
			return b.replanLive(ctx, viewer, s, req.MaxHeight, req.ReencodeVideo)
		}
		return path + "live/index.m3u8", nil
	}
	// A MediaBrowser size limit may require progressive conversion on a file
	// URL. Android clients also use the legacy static URL for other conversions.
	mediaBrowser := s.public.Protocol == "jellyfin" || s.public.Protocol == "emby"
	hardSizeLimit := mediaBrowser && (s.opts.AllowStreamSizeLimit || !req.StreamSizeHint)
	encodeStaticVideo := false
	if req.Format == frontend.StreamDirect {
		if ps, ok := b.deps.Playback.Session(s.playID); ok && ps != nil {
			v := ps.Info.Video()
			width := caps.TighterVideoSize(s.opts.MaxWidth, req.StreamMaxWidth)
			height := caps.TighterVideoSize(s.opts.MaxHeight, req.StreamMaxHeight)
			if hardSizeLimit && v != nil &&
				(width > 0 && v.Width > width || height > 0 && v.Height > height) {
				req.Format = frontend.StreamHTTP
				encodeStaticVideo = true
			} else if androidMediaBrowser(s.caps) {
				encodeStaticVideo = s.decision.EncodesVideo(ps.Info)
				if encodeStaticVideo || s.decision.StripDolbyVision || (s.decision.Kind != core.DecisionDirectPlay && !s.decision.AudioCopy && mediaBrowserFallbackTarget(s.caps, ps.Info, "http")) {
					req.Format = frontend.StreamHTTP
				}
			}
		}
	}
	if req.Format == frontend.StreamDirect {
		// Infuse Static=true is Jellyfin DirectStream: serve the original
		// file. Remux is the same bytes. A transcode plan still serves the
		// file when the client asked for DirectPlay or DirectStream; Infuse
		// opens /Videos/{id}/stream?Static=true instead of waiting on HLS.
		if !s.opts.DirectPlay && !s.opts.DirectStream {
			return "", core.ErrNotAvailable
		}
		if b.deps.Transcoder != nil {
			if s.public.Protocol == "vela" && !s.live {
				b.rememberVelaMediaGeneration(id)
			}
			if err := b.stopBeforeStream(ctx, id, req); err != nil {
				return "", err
			}
		}
		if entry, ok := b.bindings.Get(id); ok {
			entry.Started = false
			b.bindings.Put(entry)
		}
		b.mu.Lock()
		if live := b.sessions[id]; live != nil {
			live.format = req.Format
			live.adaptiveHLS = false
			live.fixedQualityRung = ""
			live.adaptiveMaxBitrate = 0
			live.streamPosition = req.Position
			if req.Position != s.streamPosition {
				live.originalPosition = nil
			}
			live.public.MediaPath = path + "file"
			live.public.PlayMethod = "DirectPlay"
		}
		b.mu.Unlock()
		// The original file is what the client now plays, whatever the
		// plan said; say so even if an encoder ran for this session before.
		ps, _ := b.deps.Playback.Session(s.playID)
		b.recordPlaybackDecision(ctx, s.playID, core.Decision{Kind: core.DecisionDirectPlay, VideoCopy: ps == nil || !ps.Info.AudioOnly(), AudioCopy: true, AudioStream: s.decision.AudioStream}, req.VelaFileOpening)
		// The file URL is an in-memory grant. ServeMedia rechecks the viewer
		// and the current policy on every byte. The durable delivery row is
		// published beside that, not in front of the first byte.
		if b.deliveryWrites != nil {
			b.queueDeliveryAuthority(s, ps)
		} else {
			sealed := *s
			go func() {
				c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
				defer cancel()
				if err := b.bindDeliveryAuthority(c, &sealed, ps); err != nil && b.deps.OnEventError != nil {
					b.deps.OnEventError(fmt.Errorf("delivery authority (viewer %d, surface %s): %w", sealed.public.ViewerID, sealed.public.Protocol, err))
				}
			}()
		}
		if b.deps.Logger != nil {
			b.deps.Logger.Info("session start stream timing",
				"protocol", string(s.public.Protocol),
				"session", id,
				"format", string(req.Format),
				"start_hls_ms", int64(0),
				"total_ms", time.Since(streamReqStarted).Milliseconds(),
			)
		}
		return path + "file", nil
	}
	if b.deps.Transcoder == nil {
		return "", core.ErrNotAvailable
	}
	adaptive := req.AdaptiveHLS && req.Format == frontend.StreamHLS && (s.public.Protocol == "vela" || s.public.Protocol == "jellyfin" || s.public.Protocol == "emby")
	if req.PrepareOnly && !req.AdaptiveHLS {
		adaptive = s.adaptiveHLS
		req.AdaptiveMaxBitrate = s.adaptiveMaxBitrate
	}
	fixedRung := req.FixedQualityRung
	if req.PrepareOnly {
		fixedRung = s.fixedQualityRung
	}
	var previousRendition core.HLSRung
	var openingBudget int
	if adaptive && !s.live && !req.PrepareOnly && req.KeepAdaptiveRendition && s.adaptiveHLS && s.format == frontend.StreamHLS {
		// Keep the client's requested cap, rather than feeding the reported
		// output bitrate back into the next ladder as a new limit.
		req.AdaptiveMaxBitrate = s.adaptiveMaxBitrate
		if old, ok := b.transcodeSession(id); ok {
			if current, ok := old.(interface{ AdaptivePlaybackRendition() core.HLSRung }); ok {
				previousRendition = current.AdaptivePlaybackRendition()
			}
			if measured, ok := old.(core.GoodputSession); ok {
				openingBudget = measured.GoodputKbps() * 3 / 4
			}
		}
	}
	qualityChanged := req.MaxHeight != nil && *req.MaxHeight >= 0 && (req.Format == frontend.StreamHLS || req.Format == frontend.StreamDASH)
	streamOptions := s.opts
	if mediaBrowser && (req.Format == frontend.StreamHLS || req.Format == frontend.StreamHTTP) && !qualityChanged {
		if hardSizeLimit {
			streamOptions.MaxWidth = caps.TighterVideoSize(streamOptions.MaxWidth, req.StreamMaxWidth)
			streamOptions.MaxHeight = caps.TighterVideoSize(streamOptions.MaxHeight, req.StreamMaxHeight)
		} else {
			streamOptions.EncodeMaxWidth = caps.TighterVideoSize(streamOptions.EncodeMaxWidth, req.StreamMaxWidth)
			streamOptions.EncodeMaxHeight = caps.TighterVideoSize(streamOptions.EncodeMaxHeight, req.StreamMaxHeight)
		}
	}
	sizeChanged := streamOptions.MaxWidth != s.opts.MaxWidth || streamOptions.MaxHeight != s.opts.MaxHeight ||
		streamOptions.EncodeMaxWidth != s.opts.EncodeMaxWidth || streamOptions.EncodeMaxHeight != s.opts.EncodeMaxHeight
	tracksChanged := req.AudioStream != nil || req.SubtitleStream != nil || qualityChanged || sizeChanged
	reencode := req.ReencodeVideo && (s.opts.DirectStream || s.decision.VideoCopy)
	recovering := false
	var startupRetry *startupRetryFailure
	if !req.PrepareOnly && (req.StartupRetry || req.ReencodeVideo || (s.format != "" && req.Format != s.format)) {
		if req.StartupRetry {
			if s.public.Protocol == "vela" {
				startupRetry = b.notePlayerStartupVideoFailure(ctx, s, true)
			}
			if local := b.noteStartupVideoFailure(ctx, s); local != nil {
				startupRetry = local
			}
		}
		if ps, ok := b.deps.Playback.Session(s.playID); ok && ps != nil {
			d := s.decision
			if ps.DeliveryDecision != nil {
				d = *ps.DeliveryDecision
			}
			retry := frontend.PlanRequest{Viewer: viewer, Device: s.public.Device, Protocol: s.public.Protocol, Item: s.public.Item, Caps: s.caps, Intent: frontend.PlayIntent{Options: s.opts, AllowTranscoding: s.allowTranscoding}}
			if b.applyStartupRecovery(ctx, &retry, ps, ps.Info, d, startupRetry) {
				s.caps, s.opts = retry.Caps, retry.Intent.Options
				recovering, reencode = true, true
			}
		}
	}
	if req.StartupRetry && s.format == req.Format && !recovering {
		return "", core.ErrNotAvailable
	}
	explicitAdaptiveCap := s.decision.ClientOpeningCapKbps > 0 && req.AdaptiveMaxBitrate > 0 && !req.PrepareOnly
	if req.CopyRecovery != nil && (!reencode || s.opts.QualityPinned || !s.acceptsHLSMedia() || b.videoOff(s.caps)) {
		return "", core.ErrNotAvailable
	}
	if req.RestoreVideoCopy && (s.public.Protocol != "vela" || req.Format != frontend.StreamHLS ||
		s.decision.ClientOpeningCopyKbps <= 0 || !s.opts.DirectStream || reencode) {
		return "", core.ErrNotAvailable
	}
	if !tracksChanged && !reencode && (fixedRung != "" || s.fixedQualityRung == "" &&
		s.adaptiveHLS == adaptive && s.adaptiveMaxBitrate == req.AdaptiveMaxBitrate) &&
		(s.format == req.Format || (s.public.Protocol == "vela" && s.format == frontend.StreamDirect && req.Format == frontend.StreamHLS)) &&
		s.segmentDuration == req.SegmentDuration {
		if hs, ok := b.transcodeSession(id); ok && hs != nil && !core.OutputStopped(hs) {
			sameClock := s.streamPosition == req.Position
			if clock, ok := hs.(interface{ TimelineOrigin() time.Duration }); ok && fixedRung != "" {
				sameClock = sameClock || clock.TimelineOrigin() == req.Position
			}
			if sameClock && fixedRung != "" {
				if req.PrepareOnly {
					return path + "master.m3u8", nil
				}
				if pin, ok := hs.(interface {
					SetFixedVelaRung(string) bool
					Decision() core.Decision
				}); ok && pin.SetFixedVelaRung(fixedRung) {
					decision := pin.Decision()
					mediaPath := path + "master.m3u8"
					b.mu.Lock()
					if live := b.sessions[id]; live != nil {
						live.format, live.public.MediaPath = req.Format, mediaPath
						live.public.PlayMethod = playMethod(decision.Kind)
						live.fixedQualityRung = fixedRung
						live.adaptiveHLS = false
						live.adaptiveMaxBitrate = 0
					}
					b.mu.Unlock()
					if entry, ok := b.bindings.Get(id); ok {
						entry.Started = true
						entry.Decision = decision
						entry.Offset = req.Position
						entry.UpdatedAt = b.deps.Now()
						b.bindings.Put(entry)
					}
					b.recordPlaybackDecision(ctx, s.playID, decision)
					if req.StartedDecision != nil {
						*req.StartedDecision = decision
					}
					return mediaPath, nil
				}
			}
			var mediaPath string
			if req.Format == frontend.StreamDASH {
				if _, ok := hs.(core.DASHSession); ok {
					mediaPath = path + "manifest.mpd"
				}
			} else if req.Format == frontend.StreamHTTP {
				if _, ok := hs.(core.HTTPSession); ok {
					ext := s.httpExt
					if ext == "" {
						ext = httpStreamExt(s.decision.Container, s.decision.AudioCodec)
					}
					mediaPath = path + "stream." + ext
				}
			} else {
				mediaPath = path + "master.m3u8"
			}
			if sameClock && fixedRung == "" && mediaPath != "" {
				if !req.PrepareOnly && s.format != req.Format {
					b.mu.Lock()
					if live := b.sessions[id]; live != nil {
						live.format = req.Format
						live.public.MediaPath = mediaPath
					}
					b.mu.Unlock()
				}
				if entry, ok := b.bindings.Get(id); ok && entry.Started && !req.PrepareOnly {
					b.recordPlaybackDecision(ctx, s.playID, entry.Decision)
					if ps, ok := b.deps.Playback.Session(s.playID); ok && ps != nil {
						mediaPath = b.openingPath(req, s, ps, hs, entry.Decision.EncodesVideo(ps.Info), adaptive, mediaPath, previousRendition, openingBudget)
					}
				}
				if b.deps.Logger != nil {
					b.deps.Logger.Info("session start stream timing",
						"protocol", string(s.public.Protocol),
						"session", id,
						"format", string(req.Format),
						"reused", true,
						"prepare_only", req.PrepareOnly,
						"start_hls_ms", int64(0),
						"total_ms", time.Since(streamReqStarted).Milliseconds(),
					)
				}
				return mediaPath, nil
			}
		}
	}
	if fixedRung != "" {
		adaptive = false
	}
	ps, ok := b.deps.Playback.Session(s.playID)
	if !ok || ps == nil {
		return "", core.ErrNotAvailable
	}

	dec := s.decision
	if req.CopyRecovery != nil {
		// Recovery applies to the effective HLS output, which can use a
		// different mux and track mapping from the admitted playback plan.
		entry, bound := b.bindings.Get(id)
		if !bound || !entry.Decision.VideoCopy {
			return "", core.ErrNotAvailable
		}
		dec = entry.Decision
	}
	if ps.ReplacementRestartHeight > 0 || tracksChanged || reencode || explicitAdaptiveCap || req.RestoreVideoCopy || dec.Reason == "original_runtime" || ((req.Format == frontend.StreamHLS || req.Format == frontend.StreamHTTP) && dec.Kind == core.DecisionDirectPlay) {
		options := s.opts
		if sizeChanged {
			options.MaxWidth, options.MaxHeight = streamOptions.MaxWidth, streamOptions.MaxHeight
			options.EncodeMaxWidth, options.EncodeMaxHeight = streamOptions.EncodeMaxWidth, streamOptions.EncodeMaxHeight
		}
		if reencode {
			// No copy: the client refused the copied video. Later restarts
			// (seeks) keep encoding.
			options.DirectStream = false
		}
		if qualityChanged {
			cap := *req.MaxHeight
			options.MaxHeight = cap
			options.QualityPinned = cap > 0
			source := 0
			if v := ps.Info.Video(); v != nil {
				source = v.Height
			}
			if cap > 0 && source > cap {
				// A copy cannot be smaller: encode to the picked height.
				if options.DirectStream {
					s.qualityCapped = true
				}
				options.DirectStream = false
			} else if s.qualityCapped {
				options.DirectStream = true
				s.qualityCapped = false
			}
		}
		if req.AudioStream != nil {
			if !validObservedTrack(ps.Info, "audio", *req.AudioStream) {
				return "", core.ErrNotAvailable
			}
			options.AudioStream = *req.AudioStream
		}
		if req.SubtitleStream != nil {
			if !validObservedTrack(ps.Info, "subtitle", *req.SubtitleStream) {
				return "", core.ErrNotAvailable
			}
			options.SubtitleStream = *req.SubtitleStream
			// A new selection replaces the burned one: switching from a burned
			// PGS track to a text track or to Off must stop burning it.
			options.BurnSubtitles = false
			if req.BurnImageSubtitles {
				for _, st := range ps.Info.Streams {
					if st.Type == "subtitle" && st.Index == *req.SubtitleStream && transcode.IsImageSubtitle(st.Codec) {
						options.BurnSubtitles = true
					}
				}
			}
		}
		// Track restarts must package the selected source tracks, never silently
		// return the original file's default audio selection.
		options.DirectPlay = false
		if req.RestoreVideoCopy {
			options.BudgetedDolbyVisionEncode = false
		}
		decisionOptions := options
		if req.CopyRecovery != nil {
			decisionOptions.AudioStream = dec.AudioStream
			if req.SubtitleStream == nil {
				decisionOptions.SubtitleStream, decisionOptions.BurnSubtitles = dec.SubtitleStream, dec.BurnSubtitles
			}
			decisionOptions.MaxBitrateKbps = stricterLimit(options.MaxBitrateKbps, req.AdaptiveMaxBitrate/1000)
			options.BudgetedDolbyVisionEncode = transcode.OutputDynamicRange(ps.Info, dec) == "dv"
			decisionOptions.BudgetedDolbyVisionEncode = options.BudgetedDolbyVisionEncode
		}
		if !req.RestoreVideoCopy && dec.ClientOpeningCapKbps > 0 {
			decisionOptions.DirectStream = false
			limit := dec.ClientOpeningCapKbps
			if explicitAdaptiveCap {
				limit = max(1, req.AdaptiveMaxBitrate/1000)
			}
			decisionOptions.MaxBitrateKbps = stricterLimit(options.MaxBitrateKbps, limit)
			decisionOptions.BudgetedDolbyVisionEncode = ps.Info.Video() != nil && ps.Info.Video().DolbyVision
		}
		d, e := b.decideProfile(ps, frontend.PlanRequest{Viewer: viewer, Device: s.public.Device, Protocol: s.public.Protocol, Item: s.public.Item, Caps: s.caps, Intent: frontend.PlayIntent{Options: decisionOptions, AllowTranscoding: s.allowTranscoding}})
		if e != nil {
			return "", e
		}
		// The server, not the app, turned off direct play for this restart (and
		// direct stream when the player refused the copy). Activity must not
		// read that as "the app's own quality settings".
		if entry, ok := b.bindings.Get(id); ok {
			if entry.Requested.Options.DirectPlay {
				d.Reason = strings.Replace(d.Reason, "direct play not allowed by client", "server stream restarted", 1)
			}
			if entry.Requested.Options.DirectStream && reencode {
				d.Reason = strings.Replace(d.Reason, "direct stream not allowed by client", "player refused the copied stream", 1)
			}
		}
		if !req.RestoreVideoCopy {
			d.ClientOpeningCapKbps = dec.ClientOpeningCapKbps
			d.ClientOpeningCopyKbps = dec.ClientOpeningCopyKbps
		}
		if req.CopyRecovery != nil {
			if !d.EncodesVideo(ps.Info) || d.AudioStream != dec.AudioStream {
				return "", core.ErrNotAvailable
			}
			options.AudioStream, options.SubtitleStream, options.BurnSubtitles = d.AudioStream, d.SubtitleStream, d.BurnSubtitles
			d.ClientOpeningCopyKbps = transcode.HLSCopyPeakKbps(ps.Info, req.SegmentDuration)
		}
		dec = d
		s.opts = options
	}
	proto := core.ProtocolHLS
	if req.Format == frontend.StreamDASH {
		proto = core.ProtocolDASH
		if dec.Kind == core.DecisionDirectPlay {
			if ps.Info.Video() != nil && s.caps.EffectiveAlwaysEncodeVideo() && (s.live || !b.videoOff(s.caps)) {
				options := s.opts
				options.DirectPlay = false
				options.DirectStream = false
				options.Protocol = core.ProtocolDASH
				dec = b.deps.Transcoder.Decide(ps.Info, s.caps, options)
			} else {
				dec.Kind, dec.VideoCopy, dec.AudioCopy = core.DecisionRemux, !ps.Info.AudioOnly(), true
			}
		}
	} else if req.Format == frontend.StreamHTTP {
		proto = core.ProtocolHTTP
		var allowed bool
		opts := s.opts
		if encodeStaticVideo {
			opts.DirectStream = false
		}
		dec, allowed = b.httpOutputDecision(ps, s.caps, opts, s.allowTranscoding, dec)
		if !allowed {
			if !s.live && b.videoOff(s.caps) && decisionEncodesVideo(dec, ps.Info) {
				return "", &frontend.NoCompatiblePathError{
					RejectedPaths: []frontend.RejectedPlaybackPath{{Path: string(req.Format), Reasons: []string{reasonVideoTranscodingOff}}},
					Cause:         core.ErrVideoTranscodingDisabled,
				}
			}
			return "", &frontend.NoCompatiblePathError{RejectedPaths: []frontend.RejectedPlaybackPath{{Path: string(req.Format), Reasons: []string{outputRejection(dec, ps.Info, s.allowTranscoding)}}}}
		}
	} else {
		if len(textSubtitleStreams(string(s.public.Protocol), s.caps, ps.Info)) > 0 && dec.Kind == core.DecisionDirectPlay {
			// Negotiate the real segmented container/codecs, rather than
			// assuming a direct-file codec can be copied into MPEG-TS.
			options := s.opts
			options.ServerHLS = options.DirectPlay
			options.DirectPlay = false
			dec = b.deps.Transcoder.Decide(ps.Info, s.caps, options)
		}
		var allowed bool
		dec, allowed = b.hlsOutputDecision(ps, s.caps, s.opts, s.allowTranscoding, dec)
		if !allowed {
			if !s.live && b.videoOff(s.caps) && decisionEncodesVideo(dec, ps.Info) {
				return "", &frontend.NoCompatiblePathError{
					RejectedPaths: []frontend.RejectedPlaybackPath{{Path: string(req.Format), Reasons: []string{reasonVideoTranscodingOff}}},
					Cause:         core.ErrVideoTranscodingDisabled,
				}
			}
			return "", &frontend.NoCompatiblePathError{RejectedPaths: []frontend.RejectedPlaybackPath{{Path: string(req.Format), Reasons: []string{outputRejection(dec, ps.Info, s.allowTranscoding)}}}}
		}
	}
	// MediaBrowser negotiates the opening quality when it creates this
	// HLS session. A measured ceiling applies only to adaptive Auto starts.
	if mediaBrowser && adaptive && s.format == "" && !s.opts.QualityPinned && !req.PrepareOnly &&
		req.MaxHeight == nil && (s.allowTranscoding == nil || *s.allowTranscoding) && !b.videoOff(s.caps) && uhdVideoCopy(ps.Info, dec) {
		if estimator, ok := b.deps.Playback.(interface{ ClientOpeningBudgetKbps(*core.PlaySession) int }); ok {
			budget := estimator.ClientOpeningBudgetKbps(ps)
			if budget >= 1000 && transcode.HLSCopyPeakKbps(ps.Info, req.SegmentDuration) > budget {
				if encoded, ok := b.budgetedHLSEncode(ps, s, dec, budget); ok {
					dec = encoded
					req.AdaptiveMaxBitrate = stricterLimit(req.AdaptiveMaxBitrate, budget*1000)
				}
			}
		}
	}
	if !s.live && b.videoOff(s.caps) && decisionEncodesVideo(dec, ps.Info) {
		return "", &frontend.NoCompatiblePathError{
			RejectedPaths: []frontend.RejectedPlaybackPath{{Path: string(req.Format), Reasons: []string{reasonVideoTranscodingOff}}},
			Cause:         core.ErrVideoTranscodingDisabled,
		}
	}
	if req.RestoreVideoCopy {
		limit := b.qualityBitrateCap(ctx, s, viewer, s.decision.ClientOpeningCopyKbps)
		if !dec.VideoCopy || limit > 0 && transcode.HLSCopyPeakKbps(ps.Info, req.SegmentDuration) > limit {
			return "", core.ErrNotAvailable
		}
	}
	if s.allowTranscoding != nil && !*s.allowTranscoding && decisionEncodes(dec, ps.Info) {
		return "", &frontend.NoCompatiblePathError{RejectedPaths: []frontend.RejectedPlaybackPath{{Path: string(req.Format), Reasons: []string{outputRejection(dec, ps.Info, s.allowTranscoding)}}}}
	}
	if req.Format == frontend.StreamDASH && !profileDeliveryAllowed(s.caps.Profiles, dec, ps.Info, string(req.Format)) {
		return "", &frontend.NoCompatiblePathError{RejectedPaths: []frontend.RejectedPlaybackPath{{Path: string(req.Format), Reasons: []string{outputRejection(dec, ps.Info, s.allowTranscoding)}}}}
	}
	if dec.Kind == core.DecisionRemux && !s.opts.DirectStream {
		return "", &frontend.NoCompatiblePathError{RejectedPaths: []frontend.RejectedPlaybackPath{{Path: string(req.Format), Reasons: []string{outputRejection(dec, ps.Info, s.allowTranscoding)}}}}
	}
	// A combined multi-episode file starts at the requested episode's
	// segment: the client's position is episode-relative, the source's
	// timeline is not. DASH spans the whole file whatever the offset, and
	// a live channel's position is already in source time.
	startAt := req.Position
	var firstSegmentAt time.Duration
	if req.FullTimeline && proto == core.ProtocolHLS && !s.live {
		// The playlist starts at the title's (or episode's) beginning; the
		// client seeks to its resume point, so encode from there first.
		startAt = 0
		if req.Position > 0 {
			firstSegmentAt = ps.SourcePosition(req.Position)
		}
	}
	if proto != core.ProtocolDASH && !s.live {
		startAt = ps.SourcePosition(startAt)
		if ps.ReplacementRestartHeight > 0 && req.Position == 0 {
			if req.FullTimeline {
				firstSegmentAt = ps.DirectRestartAt
			} else {
				startAt = ps.DirectRestartAt
			}
		}
	}
	if proto == core.ProtocolHLS && s.public.Protocol == "stremio" && s.caps.Platform == "Web" && !s.live && ps.Info.Duration <= startAt {
		// A growing playlist would present this on-demand title as live.
		return "", &frontend.NoCompatiblePathError{RejectedPaths: []frontend.RejectedPlaybackPath{
			{Path: "hls", Reasons: []string{"source duration unavailable for seekable HLS"}},
		}}
	}
	unpinnedDecision := dec
	request := core.HLSRequest{WaitForEncoder: !req.PrepareOnly && !req.NoEncoderWait, EncoderViewer: viewer.Username, FirstSegmentAt: firstSegmentAt, LazyStart: req.LazyStart, Diagnostics: req.Continuous, Continuous: req.Continuous, RequireIndependentProof: b.policy(s.public.Protocol).DistributedBindings, SessionID: id, ReleaseID: ps.SourceReleaseID(), InputURL: b.deps.Playback.InputURL(s.playID), NoVideoTranscode: !s.live && b.videoOff(s.caps), Info: ps.Info, Decision: dec, StartOffset: startAt, SegmentDuration: req.SegmentDuration, Protocol: proto}
	request.QualityPinned = s.opts.QualityPinned
	request.CopyRecovery = req.CopyRecovery
	request.VelaRungSwitch = s.public.Protocol == "vela" && (adaptive || proto == core.ProtocolDASH)
	// MediaBrowser profiles describe supported formats, but do not declare
	// that a decoder can reconfigure inside a media playlist.
	request.StableTSOpening = s.public.Protocol == "jellyfin" || s.public.Protocol == "emby"
	// A client that uses a single-variant master still needs a budgeted
	// opening encode when its direct file exceeds the measured link.
	budgetedOpening := req.VelaABR != nil && proto == core.ProtocolHLS && s.public.Protocol == "vela" &&
		!s.live && !req.PrepareOnly && s.format == "" && !s.opts.QualityPinned &&
		!b.videoOff(s.caps) && (s.allowTranscoding == nil || *s.allowTranscoding)
	var openingDecision core.VelaOpeningDecision
	if req.Continuous && s.public.Protocol == "vela" && !adaptive && !budgetedOpening {
		if err := b.addVelaQualityRungs(ctx, &request, s, viewer); err != nil {
			return "", err
		}
		b.addSDRFallback(&request, ps.Info, dec, s, b.qualityBitrateCap(ctx, s, viewer, ps.Info.BitrateKbps))
		if fixedRung != "" {
			index := slices.IndexFunc(request.QualityVariants, func(v core.QualityVariant) bool {
				return v.Rung.ID == fixedRung
			})
			if index < 0 {
				return "", core.ErrNotAvailable
			}
			// Use the selected encode to admit the presentation and set its
			// clock. Keep the named track and the full quality catalogue.
			request.Decision = request.QualityVariants[index].Decision
			if !transcode.HDROutput(ps.Info, request.Decision) {
				request.SDRFallbackRungID = ""
			}
			request.QualityPinned = true
			request.FixedVelaRung = fixedRung
		}
	}
	if (adaptive || budgetedOpening) && ps.Info.Video() != nil {
		request.AdaptiveHLS = true
		request.AdaptiveEncodeTop = !s.live
		// The upload allocation is an admission-time ceiling. Budget the
		// peak of the base rather than the source's average bitrate.
		demand := 0
		if s.caps.Remote && dec.VideoCopy {
			demand = transcode.HLSCopyPeakKbps(ps.Info, req.SegmentDuration)
		}
		hardCap := b.qualityBitrateCap(ctx, s, viewer, demand)
		request.AdaptiveMaxKbps = hardCap
		if req.AdaptiveMaxBitrate > 0 {
			request.AdaptiveMaxKbps = stricterLimit(hardCap, max(1, req.AdaptiveMaxBitrate/1000))
		}
		request.LazyStart, request.Continuous, request.QualityRungs = true, true, true
		var base core.Decision
		var variants []core.QualityVariant
		var limits []core.QualityLimitation
		var unavailable string
		if budgetedOpening {
			base, variants, limits, unavailable = b.velaOpeningSet(ps, s, &request, dec, req.VelaABR, request.AdaptiveMaxKbps)
			if unavailable == "bitrate_limit" {
				return "", &frontend.NoCompatiblePathError{RejectedPaths: []frontend.RejectedPlaybackPath{{Path: "hls", Reasons: []string{"bitrate_limit"}}}}
			}
			policy := request.VelaOpening
			openingDecision = core.VelaOpeningDecision{RouteKbps: policy.RouteKbps, Reason: "measured"}
			if policy.Uncertain {
				openingDecision.Reason = "seed"
			}
		} else {
			base, variants, limits, unavailable = b.adaptiveSet(ps, s, dec, request.AdaptiveMaxKbps)
		}
		switch {
		case unavailable == "local_video_copy":
			openingDecision.Reason = unavailable
			request.VelaOpening = nil
			request.AdaptiveUnavailable = unavailable
			if err := b.addVelaQualityRungs(ctx, &request, s, viewer); err != nil {
				return "", err
			}
		case unavailable != "":
			if request.VelaOpening != nil {
				request.Decision = base
			}
			request.AdaptiveUnavailable = unavailable
		default:
			request.Decision = base
			// Keep an admitted UHD copy if its index cannot support switching.
			if len(variants) > 0 && uhdVideoCopy(ps.Info, base) && (request.AdaptiveMaxKbps == 0 ||
				transcode.HLSCopyPeakKbps(ps.Info, req.SegmentDuration) <= request.AdaptiveMaxKbps) {
				request.AdaptiveEncodeTop = false
			}
			if len(variants) == 0 && s.public.Protocol == "vela" && req.AdaptiveMaxBitrate > 0 && request.AdaptiveMaxKbps != hardCap {
				// A client bandwidth estimate can fall below the encoder floor.
				// Find the lowest rendition that still fits every policy cap.
				allowed, _ := b.qualityVariants(ps.Info, base, s, s.caps, hardCap, adaptiveQuality)
				if len(allowed) > 0 {
					lowest := slices.MinFunc(allowed, func(a, b core.QualityVariant) int {
						return cmp.Compare(a.Rung.Bandwidth, b.Rung.Bandwidth)
					})
					request.Decision = lowest.Decision
					variants = []core.QualityVariant{lowest}
					request.AdaptiveMaxKbps = lowest.Rung.Bandwidth / 1000
				}
			}
			if len(variants) == 0 && request.VelaOpening == nil {
				request.Decision = dec
				b.addSDRFallback(&request, ps.Info, dec, s, request.AdaptiveMaxKbps)
				request.AdaptiveUnavailable = noAdaptiveRungs(limits)
				break
			}
			for _, variant := range variants {
				request.QualityVariants = append(request.QualityVariants, variant)
				request.QualityRungIDs = append(request.QualityRungIDs, variant.Rung.ID)
			}
			b.addSDRFallback(&request, ps.Info, request.Decision, s, request.AdaptiveMaxKbps)
		}
	}
	if request.AdaptiveHLS && request.AdaptiveMaxKbps > 0 && request.Decision.VideoCopy && len(request.QualityVariants) == 0 {
		if peak := transcode.HLSCopyPeakKbps(ps.Info, req.SegmentDuration); peak == 0 || peak > request.AdaptiveMaxKbps {
			return "", &frontend.NoCompatiblePathError{RejectedPaths: []frontend.RejectedPlaybackPath{{Path: "hls", Reasons: []string{"bitrate_limit"}}}}
		}
	}
	if codecs := s.caps.DeliveryVideoCodecs(); request.Continuous || len(codecs) > 0 {
		request.LadderVideoCodecs = append([]string{}, codecs...)
	}
	if !s.live && (s.allowTranscoding != nil && !*s.allowTranscoding || b.videoOff(s.caps)) {
		request.LadderVideoCodecs = []string{}
	}
	if s.public.Protocol == "jellyfin" && dec.VideoCopy && !s.live && !adaptive {
		// Jellyfin apps play a copied original alone, as Jellyfin serves it
		// (owner decision, 0.3.21). Their Media3 players pick the first
		// variant by an initial bandwidth guess, so they started on the 360p
		// rung and, with the original advertised at its true peak, rarely
		// climbed back to it. Apple players start on the first entry and keep
		// the encoded fallback rungs on the other surfaces (8a3d68cef).
		request.LadderVideoCodecs = []string{}
	}
	if !s.live && proto == core.ProtocolHLS && !request.AdaptiveHLS && !request.QualityRungs && request.Decision.VideoCopy &&
		(request.Decision.Container == transcode.ContainerFMP4 || request.Decision.Container == transcode.ContainerMatroska) {
		// Indexed fMP4 and Matroska copy starts can open with shorter
		// keyframe-aligned segments on one continuous copy run.
		request.IndexedCopyOpening = 3
	}
	if !req.PrepareOnly || s.public.Protocol == "vela" && proto == core.ProtocolHLS {
		request.ReplaySource = sourceRevision(ps)
	}
	if !req.PrepareOnly {
		if _, local := ps.Source.(core.LocalFileSource); local {
			request.OpeningSourceBufferedUntil = ps.Info.Duration
		} else if ps.Decision == core.DecisionDirectPlay {
			request.OpeningSourceBufferedUntil = ps.BufferedUntil
		}
	}
	protocol := string(s.public.Protocol)
	request.TextSubtitleStreams = textSubtitleStreams(protocol, s.caps, ps.Info)
	remote := b.deps.DistributedHLS
	distributed := remote != nil && !request.QualityRungs && len(request.TextSubtitleStreams) == 0 && remote.Supports(request)
	if !distributed {
		b.logLocalConversion(id, remote, request, true)
	}
	var revision string
	if distributed {
		revision = sourceRevision(ps)
		if checker, ok := remote.(interface {
			CheckDistributedHLSSource(int64, string, string, core.HLSRequest) error
		}); ok {
			if err := checker.CheckDistributedHLSSource(viewer.ID, s.playID, revision, request); err != nil {
				if b.canFallbackLocally() && ctx.Err() == nil {
					if b.deps.Logger != nil {
						b.deps.Logger.Warn("remote transcode source check failed; falling back to local transcoder", "session", id, "err", err)
					}
					distributed = false
				} else {
					return "", err
				}
			}
		}
	}
	// The encoder registry has a gap between stopping an HLS producer and
	// installing its replacement. Requests from the outgoing playlist can
	// arrive during this gap, even though the public media grant stays valid.
	if req.Format == frontend.StreamHLS && s.acceptsHLSMedia() {
		defer b.markStreamReplacing(id)()
		if s.public.Protocol == "vela" && !s.live {
			b.rememberVelaMediaGeneration(id)
		}
	}
	var outgoing *transcode.Session
	var finishHandover func()
	if req.FinishHLSHandover != nil && req.LazyStart && req.Format == frontend.StreamHLS &&
		s.public.Protocol == "vela" && s.format == frontend.StreamHLS && !distributed &&
		!ownsDistributed(remote, id) {
		if _, local := b.deps.Transcoder.(*transcode.Manager); local {
			old, _ := b.transcodeSession(id)
			outgoing, _ = old.(*transcode.Session)
		}
	}
	if outgoing != nil {
		request.PreviousHLS = outgoing
		b.mu.Lock()
		entry := b.sessions[id]
		if entry == nil || b.closed {
			b.mu.Unlock()
			return "", core.ErrNotAvailable
		}
		handover := &hlsSeekHandover{session: s, output: outgoing}
		entry.streamOutgoing = handover
		b.mu.Unlock()
		clear := func() {
			b.mu.Lock()
			if entry.streamOutgoing == handover {
				entry.streamOutgoing = nil
			}
			b.mu.Unlock()
		}
		defer func() {
			if streamErr != nil {
				clear()
			}
		}()
		finishHandover = func() {
			clear()
			_ = outgoing.RetireEncoder()
		}
	} else if err := b.stopBeforeStream(ctx, id, req); err != nil {
		return "", err
	}
	var hs core.HLSSession
	var lease core.EncoderInputLease
	if req.NoEncoderWait && b.deps.Logger != nil {
		b.deps.Logger.Debug("starting version switch delivery", "session", id, "playback", s.playID, "format", req.Format, "decision", dec.Kind)
	}
	startHLSStarted := time.Now()
	if distributed {
		startCtx := ctx
		if !req.NoEncoderWait {
			startCtx = context.WithoutCancel(ctx)
		}
		hs, err = remote.StartDistributedHLS(startCtx, viewer.ID, s.playID, revision, request)
		if (err != nil || hs == nil) && b.canFallbackLocally() && ctx.Err() == nil {
			if b.deps.Logger != nil {
				b.deps.Logger.Warn("remote transcode start failed; falling back to local transcoder", "session", id, "err", err)
			}
			if fb, ok := remote.(distributedLocalFallback); ok {
				fb.AbandonForLocalFallback(id)
			}
			distributed = false
			hs, err = nil, nil
		}
	}
	if !distributed {
		if ownsDistributed(remote, id) {
			return "", core.ErrNotAvailable
		}
		if b.deps.Transcoder == nil {
			return "", core.ErrNotAvailable
		}
		// The distributed and native RTX encoders do not expose the text
		// output. Keep their existing delivery and attach the additional
		// renditions to sessions that use the shared FFmpeg demuxer.
		if proto == core.ProtocolHLS && request.Decision.Enhancement.State != "selected" {
			renditions := hlsStreamTextTracks(protocol, s.caps, ps.Info)
			request.SeekableTextSubtitles = len(renditions) > 0
			for _, index := range renditions {
				if !slices.Contains(request.TextSubtitleStreams, index) {
					request.TextSubtitleStreams = append(request.TextSubtitleStreams, index)
				}
			}
		}
		if len(request.TextSubtitleStreams) > 0 {
			request.TextSubtitleSource = sourceRevision(ps)
			if request.TextSubtitleSource == "" && proto == core.ProtocolHLS && (protocol == "jellyfin" || protocol == "emby") {
				request.TextSubtitleSource = "session-" + id + "-" + ps.ID
			}
		}
		var leaseErr error
		lease, leaseErr = b.mintEncoderInput(ctx, s.playID)
		if leaseErr != nil {
			return "", leaseErr
		}
		request.InputLease = lease
		// Local startup timing only; distributed requests keep their wire shape.
		local := request
		local.PlaybackStartedAt = ps.StartedAt
		if owned, ok := b.deps.Transcoder.(core.OwnedTranscoder); ok && req.NoEncoderWait {
			hs, _, err = owned.StartHLSOwned(ctx, local)
		} else {
			hs, err = b.deps.Transcoder.StartHLS(ctx, local)
		}
	}

	startHLSDur := time.Since(startHLSStarted)
	if err == nil && hs != nil && finishHandover != nil {
		// After install, always release the outgoing producer, even if the
		// new session is concurrently being stopped.
		*req.FinishHLSHandover = finishHandover
	}
	if err != nil || hs == nil {
		if lease != nil {
			lease.SealInput()
		}
		if err != nil {
			return "", b.recordEncoderFailure(s.playID, err)
		}
		b.transcodeStop(id)
		return "", core.ErrNotAvailable
	}
	// StartHLS owns a detached lifetime, but a request canceled during startup
	// must not leave an encoder and permit behind. Close also prevents a
	// concurrently starting encoder from surviving shutdown.
	b.mu.Lock()
	closed := b.closed
	b.mu.Unlock()
	if err := ctx.Err(); err != nil || closed {
		if owned, ok := hs.(core.OwnedEncoderSession); ok && req.NoEncoderWait {
			_ = owned.RetireEncoder()
		} else {
			b.transcodeStop(id)
		}
		if err != nil {
			return "", err
		}
		return "", core.ErrNotAvailable
	}
	if req.Format == frontend.StreamDASH {
		if _, ok := hs.(core.DASHSession); !ok {
			b.transcodeStop(id)
			return "", core.ErrNotAvailable
		}
	}
	if req.Format == frontend.StreamHTTP {
		if _, ok := hs.(core.HTTPSession); !ok {
			b.transcodeStop(id)
			return "", core.ErrNotAvailable
		}
	}
	if request.AdaptiveHLS {
		if diagnostics, ok := hs.(interface{ AdaptiveHLSUnavailable() string }); ok && b.deps.Logger != nil {
			if reason := diagnostics.AdaptiveHLSUnavailable(); reason != "" {
				b.deps.Logger.Debug("adaptive HLS unavailable", "session", id, "reason", reason)
			}
		}
		if local, ok := hs.(core.AdaptiveHLSSession); ok {
			if rungs := local.AdaptiveRungs(); rungs != nil && len(rungs) == 0 {
				b.transcodeStop(id)
				return "", &frontend.NoCompatiblePathError{RejectedPaths: []frontend.RejectedPlaybackPath{{Path: string(req.Format), Reasons: []string{"bitrate_limit"}}}}
			}
		}
	}
	if proto == core.ProtocolHLS {
		// Use the encoder's admitted output for single-variant masters too.
		// Startup admission may have selected a lower resolution.
		if output, ok := hs.(interface{ Decision() core.Decision }); ok {
			if actual := output.Decision(); actual.Kind != "" {
				dec = actual
			}
		}
	}
	httpExt := ""
	if !dec.VideoCopy {
		dec.ClientOpeningCopyKbps = max(dec.ClientOpeningCopyKbps, request.Decision.ClientOpeningCopyKbps, unpinnedDecision.ClientOpeningCopyKbps)
	}
	if req.Format == frontend.StreamHTTP {
		httpExt = httpStreamExt(dec.Container, dec.AudioCodec)
		if ps.Info.Video() != nil && dec.Container == transcode.ContainerFMP4 {
			httpExt = "mp4"
		}
	}
	entry, ok := b.bindings.Get(id)
	if ok {
		entry.Started = true
		entry.Requested.AudioSet = entry.Requested.AudioSet || req.AudioStream != nil
		entry.Decision = dec
		entry.Offset = req.Position
		entry.UpdatedAt = b.deps.Now()
		b.bindings.Put(entry)
	}
	mediaPath := path + "master.m3u8"
	if req.Format == frontend.StreamDASH {
		mediaPath = path + "manifest.mpd"
	} else if req.Format == frontend.StreamHTTP {
		mediaPath = path + "stream." + httpExt
	}
	b.mu.Lock()
	if live := b.sessions[id]; live != nil {
		if !req.PrepareOnly || live.format != frontend.StreamDirect {
			live.format = req.Format
			live.public.MediaPath = mediaPath
		}
		live.httpExt = httpExt
		live.streamPosition = req.Position
		live.segmentDuration = req.SegmentDuration
		live.adaptiveHLS = adaptive
		if !req.PrepareOnly {
			live.fixedQualityRung = req.FixedQualityRung
		}
		live.adaptiveMaxBitrate = req.AdaptiveMaxBitrate
		if recovering {
			live.caps, live.opts = s.caps, s.opts
		}
		if tracksChanged || reencode {
			// Keep explicit original-file selection available after a normal handoff.
			if req.CopyRecovery != nil {
				// Preserve explicit copy and the chosen tracks after Auto steps down.
				live.opts.AudioStream, live.opts.SubtitleStream = s.opts.AudioStream, s.opts.SubtitleStream
				live.opts.BurnSubtitles = s.opts.BurnSubtitles
			} else if tracksChanged || !req.AdaptiveHLS || s.public.Protocol != "vela" || s.format != frontend.StreamDirect {
				live.opts = s.opts
			}
			if !req.RestoreVideoCopy {
				if fixedRung != "" {
					live.decision = unpinnedDecision
				} else {
					live.decision = dec
				}
			}
			live.qualityCapped = s.qualityCapped
		}
		if adaptive && dec.ClientOpeningCopyKbps > 0 {
			live.decision.ClientOpeningCopyKbps = dec.ClientOpeningCopyKbps
		}
		if req.AudioStream != nil {
			live.originalAudio = nil
		}
		if req.SubtitleStream != nil {
			live.originalSubtitle = nil
			live.manualSubtitle = true
		}
	}
	b.mu.Unlock()
	if !req.PrepareOnly || s.format != frontend.StreamDirect {
		b.recordPlaybackDecision(ctx, s.playID, dec, openingDecision)
	}
	if b.deliveryWrites != nil {
		b.queueDeliveryAuthority(s, ps)
	} else if err := b.bindDeliveryAuthority(ctx, s, ps); err != nil {
		b.transcodeStop(id)
		return "", err
	}
	if err = b.saveNeutralBinding(ctx, id, true); err != nil {
		b.transcodeStop(id)
		return "", err
	}
	if req.PrimeAdaptiveBurnIn && !s.live && request.AdaptiveHLS && request.AdaptiveUnavailable == "" && request.Decision.BurnSubtitles {
		req.PrimeOpening = true
	}
	if req.StartedDecision != nil {
		*req.StartedDecision = dec
	}
	result := b.openingPath(req, s, ps, hs, dec.EncodesVideo(request.Info), request.AdaptiveHLS, mediaPath, previousRendition, openingBudget)
	if b.deps.Logger != nil {
		b.deps.Logger.Info("session start stream timing",
			"protocol", string(s.public.Protocol),
			"session", id,
			"format", string(req.Format),
			"decision", string(dec.Kind),
			"container", dec.Container,
			"video_copy", dec.VideoCopy,
			"prepare_only", req.PrepareOnly,
			"start_hls_ms", startHLSDur.Milliseconds(),
			"total_ms", time.Since(streamReqStarted).Milliseconds(),
		)
	}
	return result, nil
}

func (b *Broker) openingPath(req frontend.StreamRequest, s *brokerSession, ps *core.PlaySession, hs core.HLSSession, videoEncode, adaptive bool, path string, previous core.HLSRung, budget int) string {
	if req.PrepareOnly || req.FixedQualityRung != "" || req.Format != frontend.StreamHLS {
		return path
	}
	if adaptive && !s.live && s.public.Protocol == "vela" {
		if req.VelaABR != nil {
			if started, ok := hs.(interface {
				VelaOpeningVariant() (core.HLSRung, string)
			}); ok {
				if rung, reason := started.VelaOpeningVariant(); rung.ID != "" {
					if req.VelaOpening != nil {
						*req.VelaOpening = frontend.VelaOpeningVariant{Rung: rung, Reason: reason}
					}
					if req.VelaOpeningReason != nil {
						if timeline, ok := b.deps.Playback.(interface {
							NoteVelaOpening(string, core.HLSRung, string)
						}); ok {
							timeline.NoteVelaOpening(ps.ID, rung, req.VelaOpeningReason(reason))
						}
					}
					if req.PrimeOpening {
						if encoder, ok := hs.(interface{ PrimeOpening() }); ok {
							go encoder.PrimeOpening()
						}
					}
					return path + "?start=opening"
				}
			}
		}
		// Only the player's first init or segment request starts an adaptive
		// encoder. Master ordering and the plan use the same preferred rung.
		if opening, ok := hs.(interface {
			PreferAdaptiveOpening(core.HLSRung, int) string
		}); ok {
			if budget <= 0 && previous.ID == "" {
				if measured, ok := b.deps.Playback.(interface{ ClientOpeningBudgetKbps(*core.PlaySession) int }); ok {
					budget = measured.ClientOpeningBudgetKbps(ps)
				}
			}
			if (videoEncode && (req.PrimeOpening || budget > 0) || req.KeepAdaptiveRendition) &&
				opening.PreferAdaptiveOpening(previous, budget) != "" {
				return path + "?start=opening"
			}
		}
		if req.PrimeOpening && videoEncode {
			return path + "?start=opening"
		}
		return path
	}
	if !req.PrimeOpening || (!s.discAuthored && !videoEncode && s.public.Protocol != "vela") {
		return path
	}
	if opening, ok := hs.(interface{ PrimeOpening() }); ok {
		go opening.PrimeOpening()
	}
	return path
}

func httpStreamExt(container, audioCodec string) string {
	switch strings.ToLower(strings.TrimSpace(container)) {
	case "mp3":
		return "mp3"
	case "aac", "adts":
		return "aac"
	case "mp4", "m4a", "m4b", "fmp4":
		return "m4a"
	case "ogg", "oga":
		return "ogg"
	case "opus":
		return "opus"
	case "webm", "weba":
		return "webm"
	case "flac":
		return "flac"
	case "wav":
		return "wav"
	case "ts", "mpegts":
		return "ts"
	case "mkv", "matroska", "mka":
		return "mkv"
	}
	switch strings.ToLower(strings.TrimSpace(audioCodec)) {
	case "mp3":
		return "mp3"
	case "opus", "vorbis":
		return "ogg"
	case "flac":
		return "flac"
	case "aac":
		return "m4a"
	}
	return "mkv"
}

// httpOutputDecision is shared by advisory planning and StreamHTTP startup.
func (b *Broker) httpOutputDecision(ps *core.PlaySession, caps core.ClientCaps, opts core.DecideOptions, allowTranscoding *bool, dec core.Decision) (core.Decision, bool) {
	if ps == nil || b.deps.Transcoder == nil {
		return core.Decision{}, false
	}
	if ps.Info.Video() == nil && ps.Info.HasPlayableMedia() {
		if dec.Kind != core.DecisionDirectPlay && profileDeliveryAllowed(caps.Profiles, dec, ps.Info, "http") {
			if allowTranscoding != nil && !*allowTranscoding && decisionEncodes(dec, ps.Info) {
				return dec, false
			}
			if dec.Kind == core.DecisionRemux && !opts.DirectStream {
				return dec, false
			}
			return dec, true
		}
		return b.decideAudioProfile(ps, caps, opts, allowTranscoding, "http")
	}
	opts.DirectPlay = false
	opts.Protocol = core.ProtocolHTTP
	opts.PreferMP4InterleaveRemux = dec.RemuxesForMP4Interleave()
	if b.videoOff(caps) {
		caps.NoVideoTranscode = true
	}
	target := cmp.Or(opts.HTTPContainer, transcode.ContainerMatroska)
	if dec.Kind == core.DecisionDirectPlay || !selectedBitmapDelivered(ps.Info, caps, opts, dec) || (dec.Container != target &&
		(caps.Profiles == nil || !profileDeliveryAllowed(caps.Profiles, dec, ps.Info, "http"))) {
		dec = b.deps.Transcoder.Decide(ps.Info, caps, opts)
	}
	matched := profileDeliveryAllowed(caps.Profiles, dec, ps.Info, "http")
	if !matched || (!dec.AudioCopy && androidMediaBrowser(caps)) {
		if fallback, ok := b.mediaBrowserFallback(ps, caps, opts, allowTranscoding, "http"); ok {
			return fallback, selectedBitmapDelivered(ps.Info, caps, opts, fallback)
		}
	}
	if caps.StartupAVC {
		var ok bool
		dec, ok = constrainedH264(dec, ps.Info, caps, true)
		if !ok || dec.VideoCopy || dec.VideoCodec != "h264" {
			return dec, false
		}
		markStartupAVC(&dec)
		matched = profileDeliveryAllowed(caps.Profiles, dec, ps.Info, "http")
	}
	if b.videoOff(caps) && decisionEncodesVideo(dec, ps.Info) {
		return dec, false
	}
	if allowTranscoding != nil && !*allowTranscoding && decisionEncodes(dec, ps.Info) {
		return dec, false
	}
	if dec.Kind == core.DecisionRemux && !opts.DirectStream {
		return dec, false
	}
	return dec, matched && selectedBitmapDelivered(ps.Info, caps, opts, dec)
}

func (b *Broker) budgetedHLSEncode(ps *core.PlaySession, s *brokerSession, copied core.Decision, budgetKbps int) (core.Decision, bool) {
	opts := s.opts
	opts.DirectPlay, opts.DirectStream, opts.Protocol = false, false, core.ProtocolHLS
	opts.AudioStream, opts.SubtitleStream, opts.BurnSubtitles = copied.AudioStream, copied.SubtitleStream, copied.BurnSubtitles
	if budgetKbps > 0 {
		opts.MaxBitrateKbps = stricterLimit(opts.MaxBitrateKbps, max(1, budgetKbps*4/5))
	}
	opts.BudgetedDolbyVisionEncode = transcode.OutputDynamicRange(ps.Info, copied) == "dv"
	encoded, allowed := b.hlsOutputDecision(ps, s.caps, opts, s.allowTranscoding, core.Decision{Kind: core.DecisionDirectPlay})
	return encoded, allowed && encoded.EncodesVideo(ps.Info) && encoded.AudioStream == copied.AudioStream &&
		encoded.SubtitleStream == copied.SubtitleStream && encoded.BurnSubtitles == copied.BurnSubtitles
}

// hlsOutputDecision is shared by advisory planning and stream startup, so a
// detail response cannot advertise HLS from an unsupported delivery profile.
// Capacity remains an atomic StartHLS check, not a planning reservation.
func (b *Broker) hlsOutputDecision(ps *core.PlaySession, caps core.ClientCaps, opts core.DecideOptions, allowTranscoding *bool, dec core.Decision) (core.Decision, bool) {
	if ps == nil || b.deps.Transcoder == nil {
		return core.Decision{}, false
	}
	if ps.Info.Video() == nil && ps.Info.HasPlayableMedia() {
		if opts.Protocol != core.ProtocolHTTP && opts.Protocol != core.ProtocolDASH && dec.Kind != core.DecisionDirectPlay &&
			(dec.Container == transcode.ContainerFMP4 || dec.Container == transcode.ContainerMPEGTS || dec.Container == transcode.ContainerMatroska) &&
			profileDeliveryAllowed(caps.Profiles, dec, ps.Info, "hls") {
			if allowTranscoding != nil && !*allowTranscoding && decisionEncodes(dec, ps.Info) {
				return dec, false
			}
			if dec.Kind == core.DecisionRemux && !opts.DirectStream {
				return dec, false
			}
			return dec, true
		}
		return b.decideAudioProfile(ps, caps, opts, allowTranscoding, "hls")
	}
	if b.videoOff(caps) {
		caps.NoVideoTranscode = true
	}
	hlsOpts := opts
	hlsOpts.Protocol = core.ProtocolHLS
	hlsOpts.PreferMP4InterleaveRemux = dec.RemuxesForMP4Interleave()
	hlsOpts.ServerHLS = opts.ServerHLS || opts.DirectPlay
	hlsOpts.DirectPlay = false
	if allowTranscoding != nil && !*allowTranscoding {
		hlsOpts.PreserveLosslessAudio = true
	}
	forceEncode := caps.EffectiveAlwaysEncodeVideo()
	if forceEncode {
		hlsOpts.DirectStream = false
	}
	// Rebuild decisions made for another container and decisions that would
	// lose the selected bitmap subtitle in the HLS mux.
	if dec.Kind == core.DecisionDirectPlay || opts.Protocol == core.ProtocolHTTP || opts.Protocol == core.ProtocolDASH ||
		forceEncode && !dec.EncodesVideo(ps.Info) || !selectedBitmapDelivered(ps.Info, caps, hlsOpts, dec) {
		if caps.Protocol == "vela" {
			// The original-file player can declare codecs that its HLS
			// player lacks. Rebuild against the actual HLS profile.
			output, err := b.decideProfile(ps, frontend.PlanRequest{Protocol: caps.Protocol, Caps: caps,
				Intent: frontend.PlayIntent{Options: hlsOpts, AllowTranscoding: allowTranscoding}})
			if err != nil {
				return output, false
			}
			dec = output
		} else {
			dec = b.deps.Transcoder.Decide(ps.Info, caps, hlsOpts)
		}
	}
	if dec.Kind != core.DecisionRemux && dec.Kind != core.DecisionTranscode {
		return dec, false
	}
	matched := profileDeliveryAllowed(caps.Profiles, dec, ps.Info, "hls")
	if !matched && dec.AudioCopy && caps.Profiles != nil && profileStream(ps.Info, "audio", dec.AudioStream) != nil {
		// A rejected copy may need an audio encode for the declared HLS target.
		// Keep alternate transports out of the retry.
		profile := *caps.Profiles
		profile.Transcoding = slices.DeleteFunc(slices.Clone(profile.Transcoding), func(target core.ClientTranscodeProfile) bool {
			return !strings.EqualFold(strings.TrimSpace(target.Delivery), core.ProtocolHLS) ||
				target.MediaType != "" && !strings.EqualFold(target.MediaType, "video")
		})
		if len(profile.Transcoding) > 0 {
			hlsCaps := caps
			hlsCaps.Profiles = &profile
			if output, err := b.decideProfile(ps, frontend.PlanRequest{Protocol: caps.Protocol, Caps: hlsCaps,
				Intent: frontend.PlayIntent{Options: hlsOpts, AllowTranscoding: allowTranscoding}}); err == nil &&
				(output.Kind == core.DecisionRemux || output.Kind == core.DecisionTranscode) &&
				profileDeliveryAllowed(&profile, output, ps.Info, core.ProtocolHLS) {
				dec, matched = output, true
			}
		}
	}
	if !matched || (!dec.AudioCopy && androidMediaBrowser(caps)) {
		if fallback, ok := b.mediaBrowserFallback(ps, caps, hlsOpts, allowTranscoding, "hls"); ok {
			return fallback, selectedBitmapDelivered(ps.Info, caps, hlsOpts, fallback)
		}
	}
	if b.videoOff(caps) && decisionEncodesVideo(dec, ps.Info) {
		return dec, false
	}
	if allowTranscoding != nil && !*allowTranscoding && decisionEncodes(dec, ps.Info) {
		return dec, false
	}
	if dec.Kind == core.DecisionRemux && !opts.DirectStream {
		return dec, false
	}
	return dec, matched && selectedBitmapDelivered(ps.Info, caps, hlsOpts, dec)
}

func (s *brokerSession) acceptsHLSMedia() bool {
	return s.format == frontend.StreamHLS || (s.public.Protocol == "vela" && s.format == frontend.StreamDirect)
}

type retiredVelaPresentation struct {
	generation   string
	presentation *transcode.HLSMediaPresentation
}

func (b *Broker) rememberVelaMediaGeneration(id string) {
	hs, _ := b.transcodeSession(id)
	output, ok := hs.(interface{ HLSMediaGeneration() string })
	if !ok || output.HLSMediaGeneration() == "" {
		return
	}
	old := retiredVelaPresentation{generation: output.HLSMediaGeneration()}
	if local, ok := hs.(*transcode.Session); ok {
		old.presentation = local.HLSMediaPresentation()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if live := b.sessions[id]; live != nil {
		const retainedGenerations = 64
		if len(live.retiredVelaMedia) == retainedGenerations {
			copy(live.retiredVelaMedia, live.retiredVelaMedia[1:])
			live.retiredVelaMedia = live.retiredVelaMedia[:retainedGenerations-1]
		}
		live.retiredVelaMedia = append(live.retiredVelaMedia, old)
	}
}

func (b *Broker) retiredVelaGeneration(id, name string) *transcode.HLSMediaPresentation {
	generation := transcode.HLSMediaGenerationFromName(name)
	b.mu.Lock()
	defer b.mu.Unlock()
	if live := b.sessions[id]; live != nil {
		for _, old := range slices.Backward(live.retiredVelaMedia) {
			if old.generation == generation {
				return old.presentation
			}
		}
	}
	return nil
}

func (b *Broker) retryRetiredVelaMedia(w http.ResponseWriter, r *http.Request, s *brokerSession, generation string) {
	const retriesPerResource, maxRetryResources = 3, 4096
	b.mu.Lock()
	retries := uint8(retriesPerResource)
	if live := b.sessions[s.public.ID]; live != nil {
		copy := *live
		s = &copy
		if live.velaMediaRetries == nil {
			live.velaMediaRetries = make(map[string]uint8)
		}
		if count, ok := live.velaMediaRetries[r.URL.Path]; ok || len(live.velaMediaRetries) < maxRetryResources {
			retries = count
			if retries < retriesPerResource {
				live.velaMediaRetries[r.URL.Path]++
			}
		}
	}
	b.mu.Unlock()
	w.Header().Set("Cache-Control", "no-store")
	if retries < retriesPerResource {
		w.Header().Set("Retry-After", "1")
		http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
		return
	}
	frontend.PublishVelaMediaReplacement(r.Context(), generation, s.public.MediaPath, s.streamPosition, s.fixedQualityRung)
	w.Header().Set("X-Ether-Playback-Error", "original_lost")
	http.Error(w, http.StatusText(http.StatusConflict), http.StatusConflict)
}

func (b *Broker) markStreamReplacing(id string) func() {
	done := make(chan struct{})
	b.mu.Lock()
	s := b.sessions[id]
	if s != nil {
		s.streamReplacing = done
	}
	b.mu.Unlock()
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		close(done)
		if s != nil {
			s.streamReplacing = nil
		}
	}
}

func (b *Broker) waitForStreamReplacement(ctx context.Context, id string) bool {
	b.mu.Lock()
	var done <-chan struct{}
	if s := b.sessions[id]; s != nil {
		done = s.streamReplacing
	}
	b.mu.Unlock()
	if done == nil {
		return false
	}
	timer := time.NewTimer(250 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	case <-ctx.Done():
	}
	return true
}

// ServeMedia validates a session-scoped capability on every request.
func (b *Broker) ServeMedia(w http.ResponseWriter, r *http.Request) {
	b.serveMedia("", nil, w, r)
}

// ServeMediaFor binds a mounted handler to its protocol surface.
func (b *Broker) ServeMediaFor(protocol frontend.Protocol, w http.ResponseWriter, r *http.Request) {
	b.serveMedia(protocol, nil, w, r)
}

// ServeMediaAccess additionally binds the grant to the authenticated device.
func (b *Broker) ServeMediaAccess(w http.ResponseWriter, r *http.Request, a frontend.SessionAccess) {
	b.serveMedia(a.Protocol, &a, w, r)
}

// ServeSessionMedia serves one session resource for a device that already
// proved it owns the session. The grant stays on the internal path; callers
// must not copy it into a client URL.
func (b *Broker) ServeSessionMedia(w http.ResponseWriter, r *http.Request, a frontend.SessionAccess, sessionID, resource string) {
	if !sessionResource(sessionID, resource) {
		http.NotFound(w, r)
		return
	}
	if err := b.restoreNeutralBindingMode(r.Context(), sessionID, &a, "", string(a.Protocol), true); err != nil && err != core.ErrNotFound {
		http.NotFound(w, r)
		return
	}
	b.mu.Lock()
	live := b.sessions[sessionID]
	grant := ""
	tuned := false
	recovery := false
	replacementRevision := ""
	if live != nil {
		grant = live.grant
		tuned = live.live
		recovery = live.caps.LiveRecoveryEncode
		if live.originalReplaced && resource == "file" && a.Viewer != nil && a.Viewer.ID == live.public.ViewerID && a.Protocol == live.public.Protocol && a.Device.ID != "" && a.Device.ID == live.public.Device.ID {
			replacementRevision = live.sourceETag
		}
	}
	b.mu.Unlock()
	if grant == "" {
		http.NotFound(w, r)
		return
	}
	if replacementRevision != "" && r.URL.Query().Get("sourceRevision") != replacementRevision {
		w.Header().Set("X-Ether-Playback-Error", "source_replaced")
		w.WriteHeader(http.StatusConflict)
		return
	}
	resourcePath := resource
	liveBase := ""
	// Silo plays the session master. A live tune's playlist and segments stay
	// under Silo's scoped /segment/<name> prefix so the client never sees the
	// media grant and every URI satisfies PlaybackMediaAuthorization.Scope.
	if tuned && a.Protocol == "silo" {
		liveBase = "/api/v2/playback/transcode/" + sessionID + "/segment/"
		if recovery {
			name, ok := strings.CutPrefix(resource, frontend.SiloLiveRecoveryPrefix)
			if !ok || strings.Contains(name, "/") || !sessionResource(sessionID, name) {
				http.NotFound(w, r)
				return
			}
			resource = "segment/" + name
			liveBase = "/api/v2/playback/transcode/" + sessionID + "/" + frontend.SiloLiveRecoveryPrefix
		} else if strings.HasPrefix(resource, frontend.SiloLiveRecoveryPrefix) {
			http.NotFound(w, r)
			return
		}
		switch {
		case resource == "master.m3u8":
			resourcePath = "live/index.m3u8"
		case strings.HasPrefix(resource, "segment/"):
			resourcePath = "live/" + siloLiveSegmentPath(strings.TrimPrefix(resource, "segment/"))
		}
	}
	forward := r.Clone(r.Context())
	u := *r.URL
	u.Path = "/sessions/media/" + sessionID + "/" + grant + "/" + resourcePath
	u.RawPath = ""
	forward.URL = &u
	if liveBase != "" {
		b.serveMediaAt(a.Protocol, &a, w, forward, liveBase)
		return
	}
	b.ServeMediaAccess(w, forward, a)
}

func siloLiveSegmentPath(seg string) string {
	if seg == "index.m3u8" {
		return "index.m3u8"
	}
	if rest, ok := strings.CutPrefix(seg, "resource-"); ok && rest != "" && !strings.Contains(rest, "/") {
		return "resource/" + rest
	}
	if rest, ok := strings.CutPrefix(seg, "relay-"); ok && rest != "" && !strings.Contains(rest, "/") {
		return "relay/" + rest
	}
	if rest, ok := strings.CutPrefix(seg, "program-"); ok && !strings.Contains(rest, "/") {
		if start, file, ok := strings.Cut(rest, "-"); ok && start != "" && file != "" {
			return "program/" + start + "/" + file
		}
	}
	return seg
}

func sessionResource(sessionID, resource string) bool {
	if sessionID == "" || resource == "" || strings.Contains(sessionID, "/") || strings.HasPrefix(resource, "/") || strings.HasSuffix(resource, "/") {
		return false
	}
	for _, part := range strings.Split(resource, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

func (b *Broker) currentMediaPolicy(ctx context.Context, viewer *core.Viewer, s *brokerSession) bool {
	confirmed, err := b.confirmCurrent(ctx, viewer, s.caps)
	if err != nil || confirmed.ID != s.public.ViewerID {
		return false
	}
	return b.currentItemPolicy(ctx, confirmed, s)
}

func (b *Broker) currentItemPolicy(ctx context.Context, viewer *core.Viewer, s *brokerSession) bool {
	if s.live {
		if b.deps.Live == nil {
			return false
		}
		liveCtx := core.WithLiveApp(ctx, string(s.public.Protocol))
		if s.directLive != nil {
			db, ok := b.deps.Live.(DirectLiveBackend)
			return ok && db.DirectAllowed(liveCtx, viewer, s.directLive) == nil
		}
		if live, ok := b.deps.Live.(interface {
			AllowedSession(context.Context, *core.Viewer, string, string) error
		}); ok {
			return live.AllowedSession(liveCtx, viewer, s.public.Channel, s.playID) == nil
		}
		return b.deps.Live.Allowed(liveCtx, viewer, s.public.Channel) == nil
	}
	lookup := b.deps.CurrentMediaLookup
	if lookup == nil {
		lookup = b.deps.MediaLookup
	}
	if lookup == nil {
		lookup = b.deps.Lookup
	}
	if lookup == nil {
		if b.isKindKey(s.public.Item) && b.deps.KindSource != nil {
			in, err := b.deps.KindSource(core.WithLiveApp(ctx, string(s.public.Protocol)), viewer, s.public.Item)
			return err == nil && in != nil && in.Title != nil && in.Title.Key == s.public.Item && !b.titleUnreleased(ctx, in.Title)
		}
		return false
	}
	title, err := lookup(core.WithLiveApp(ctx, string(s.public.Protocol)), viewer, s.public.Device, s.public.Item)
	return err == nil && title != nil && title.Key == s.public.Item && !b.titleUnreleased(ctx, title)
}

func (b *Broker) serveMedia(protocol frontend.Protocol, access *frontend.SessionAccess, w http.ResponseWriter, r *http.Request) {
	b.serveMediaAt(protocol, access, w, r, "")
}

// serveMediaAt allows a broker-owned wrapper to keep live playlist resources
// on its own authorized path. Empty base preserves the existing media URLs.
func mediaBrowserHLSItemMatches(session frontend.Session, wireID string) bool {
	if session.Channel != "" {
		channel, err := ids.StringGUID(ids.Channel, session.Channel)
		return err == nil && strings.EqualFold(strings.ReplaceAll(wireID, "-", ""), channel)
	}
	item, err := ids.ParseRatingKeyGUID(wireID)
	return err == nil && item == session.Item
}

func (b *Broker) serveMediaAt(protocol frontend.Protocol, access *frontend.SessionAccess, w http.ResponseWriter, r *http.Request, liveBase string) {
	var lost func()
	defer func() {
		if lost != nil {
			lost()
		}
	}()
	mediasafety.SetHeaders(w)
	if b.servePreview(protocol, access, w, r) {
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.NotFound(w, r)
		return
	}
	rest, ok := strings.CutPrefix(r.URL.Path, "/sessions/media/")
	if !ok {
		http.NotFound(w, r)
		return
	}
	parts := strings.Split(rest, "/")
	if len(parts) < 3 || parts[0] == "" || parts[1] == "" {
		http.NotFound(w, r)
		return
	}
	isDirectHop := len(parts) == 4 && parts[1] == "direct" && parts[2] != "" && parts[3] == "file"
	if isDirectHop {
		if r.Method != http.MethodGet ||
			r.URL.RawQuery != "" || r.URL.ForceQuery || strings.Contains(wireURI(r), "?") {
			http.NotFound(w, r)
			return
		}
	} else {
		_ = b.restoreNeutralBindingMode(r.Context(), parts[0], access, parts[1], string(protocol), true)
	}
	b.mu.Lock()
	live, ok := b.sessions[parts[0]]
	var tracker *core.ReadRetirement
	var s *brokerSession
	var interruptMu sync.Mutex
	interruptible := false
	if ok {
		tracker = &core.ReadRetirement{}
		live.servingReads = append(live.servingReads, tracker)
		copied := *live
		s = &copied
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		// Retirement cuts this response short: cancel its reads and fail a
		// write blocked on a client that stopped reading. The response
		// controller is valid only while this handler runs.
		controller := http.NewResponseController(w)
		interruptible = true
		tracker.OnInterrupt(func() {
			cancel()
			interruptMu.Lock()
			defer interruptMu.Unlock()
			if interruptible {
				_ = controller.SetWriteDeadline(time.Now())
			}
		})
		r = r.WithContext(core.WithReadRetirement(ctx, tracker))
	}
	b.mu.Unlock()
	if !ok {
		if access == nil {
			if d, yes := b.deps.DistributedHLS.(interface {
				ForwardMedia(http.ResponseWriter, *http.Request, string, string) bool
			}); yes && d.ForwardMedia(w, r, parts[0], string(protocol)) {
				return
			}
		}
		if !isDirectHop && b.replacedMedia(parts[0], parts[1]) {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "Session replaced", http.StatusConflict)
			return
		}
		b.logMasterFailure(r, parts[0], "session unavailable")
		http.NotFound(w, r)
		return
	}
	defer func() {
		interruptMu.Lock()
		interruptible = false
		interruptMu.Unlock()
		tracker.OnInterrupt(nil)
		<-tracker.Seal()
		b.mu.Lock()
		if cur := b.sessions[parts[0]]; cur != nil {
			kept := cur.servingReads[:0]
			for _, item := range cur.servingReads {
				if item != tracker {
					kept = append(kept, item)
				}
			}
			cur.servingReads = kept
		}
		b.mu.Unlock()
	}()
	if protocol != "" && s.public.Protocol != protocol {
		http.NotFound(w, r)
		return
	}
	if protocol == "jellyfin" || protocol == "emby" {
		if item := r.URL.Query().Get(frontend.MediaBrowserHLSItemParam); item != "" && !mediaBrowserHLSItemMatches(s.public, item) {
			http.NotFound(w, r)
			return
		}
	}
	if access != nil && (access.Owner || access.Viewer == nil || access.Viewer.ID != s.public.ViewerID || access.Protocol == "" || access.Device.ID == "" || access.Device.ID != s.public.Device.ID) {
		http.NotFound(w, r)
		return
	}
	var viewer *core.Viewer
	if isDirectHop {
		if !caps.DirectRequestHeadersSafe(r, s.public.Protocol) {
			http.NotFound(w, r)
			return
		}
		hop, hopOK := b.deliveryHops.take(b.deliveryNow(), parts[2], s.public.ID, s.public.Protocol)
		if !hopOK || hop.viewerID != s.public.ViewerID || hop.playID != s.playID || requestCarriesGrant(r, s) {
			b.logMasterFailure(r, s.public.ID, "media delivery hop denied")
			http.NotFound(w, r)
			return
		}
		v, err := b.deps.ActiveViewer(r.Context(), s.public.ViewerID)
		if err != nil || v == nil || v.ID != s.public.ViewerID {
			b.logMasterFailure(r, s.public.ID, "media delivery hop viewer denied")
			http.NotFound(w, r)
			return
		}
		viewer = v
	} else {
		var grantOK bool
		viewer, grantOK = streamgrant.AuthenticateGrant(r.Context(), r.Method, parts[1], streamgrant.GrantBinding{Token: s.grant, ViewerID: s.public.ViewerID, Started: true}, func(ctx context.Context, id int64) *core.Viewer {
			v, e := b.deps.ActiveViewer(ctx, id)
			if e != nil {
				return nil
			}
			return v
		})
		if !grantOK || viewer.ID != s.public.ViewerID {
			b.logMasterFailure(r, s.public.ID, "media grant denied")
			http.NotFound(w, r)
			return
		}
	}
	// Grants do not freeze library, rating, release, or channel permissions.
	// Check the current policy before handing any bytes to a backend.
	if !b.currentMediaPolicy(r.Context(), viewer, s) {
		b.logMasterFailure(r, s.public.ID, "current media policy denied")
		http.NotFound(w, r)
		return
	}
	if !b.neutralMediaCurrent(r.Context(), s) {
		http.Error(w, "session coordinator unavailable", 503)
		return
	}
	if b.neutralCurrent(r.Context(), s) {
		if err := b.saveNeutralBinding(r.Context(), s.public.ID, false); err != nil {
			http.Error(w, "session state unavailable", 503)
			return
		}
	}
	if remote, ok := b.deps.Playback.(interface{ Touch(string) }); ok {
		remote.Touch(s.playID)
	}
	tail := parts[2:]
	if isDirectHop {
		tail = parts[3:]
	}
	if s.sourcePinned {
		ps, ok := b.deps.Playback.Session(s.playID)
		revision := sourceRevision(ps)
		if !ok || ps == nil || (revision != s.sourceETag && !b.stalledEncoderGrant(s, tail, revision)) {
			serveSourceGone(b.policy(protocol), w, r)
			return
		}
	}
	// The scoped grant ties the GET to the viewer, device and item matched by
	// PlaybackInfo. A stale binding or a header-only request proves no attempt.
	if r.Method == http.MethodGet && len(tail) == 1 && tail[0] == "file" &&
		!s.playbackInfoAt.IsZero() && b.deps.Now().Sub(s.playbackInfoAt) <= 2*time.Minute {
		if observer, ok := b.deps.Playback.(interface{ NotePlaybackInfoRead(string) }); ok {
			observer.NotePlaybackInfoRead(s.playID)
		}
	}
	if s.originalFailure && len(tail) == 1 && tail[0] == "file" {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Ether-Playback-Error", "version_unavailable")
		w.WriteHeader(http.StatusConflict)
		return
	}
	// Replan a tighter client ceiling only after grant and playback policy checks.
	hlsEntry := s.format == frontend.StreamHLS &&
		(len(tail) == 1 && tail[0] == "master.m3u8" || len(tail) == 2 && tail[0] == "base" && tail[1] == "index.m3u8")
	httpEntry := s.format == frontend.StreamHTTP && len(tail) == 1 &&
		(tail[0] == "stream" || strings.HasPrefix(tail[0], "stream."))
	fileEntry := s.format == frontend.StreamDirect && len(tail) == 1 && tail[0] == "file"
	mediaBrowser := !s.live && (s.public.Protocol == "jellyfin" || s.public.Protocol == "emby")
	if r.Method == http.MethodGet && mediaBrowser && (hlsEntry || httpEntry || fileEntry) {
		query := r.URL.Query()
		width, height := caps.VideoSizeLimits(query)
		streamingBitrate, videoBitrate := caps.VideoBitrateLimits(query)
		if b.deps.Logger != nil && (width > 0 || height > 0 || streamingBitrate > 0 || videoBitrate > 0) {
			b.deps.Logger.Info("playback capability selection", "session", s.public.ID, "protocol", s.public.Protocol,
				"format", s.format, "receivedMaxWidth", width, "receivedMaxHeight", height,
				"receivedMaxStreamingBitrateBps", streamingBitrate, "receivedVideoBitrateBps", videoBitrate,
				"maxHeight", s.caps.MaxHeight, "maxBitrateKbps", s.caps.MaxBitrateKbps)
		}
		sizeHint := !caps.ExplicitVideoSizeLimit(query, hlsEntry) && !s.opts.AllowStreamSizeLimit
		maxWidth, maxHeight := s.opts.MaxWidth, s.opts.MaxHeight
		if sizeHint {
			maxWidth, maxHeight = s.opts.EncodeMaxWidth, s.opts.EncodeMaxHeight
		}
		if !fileEntry && (caps.TighterVideoSize(maxWidth, width) != maxWidth || caps.TighterVideoSize(maxHeight, height) != maxHeight) {
			a := frontend.SessionAccess{Viewer: viewer, Device: s.public.Device, Protocol: s.public.Protocol}
			_, err := b.StartStream(r.Context(), a, s.public.ID, frontend.StreamRequest{
				Format: s.format, Position: s.streamPosition, SegmentDuration: s.segmentDuration,
				FullTimeline: hlsEntry, AdaptiveHLS: s.adaptiveHLS, AdaptiveMaxBitrate: s.adaptiveMaxBitrate,
				StreamMaxWidth: width, StreamMaxHeight: height, StreamSizeHint: sizeHint,
			})
			if err != nil {
				http.Error(w, "Unavailable", http.StatusServiceUnavailable)
				return
			}
			b.mu.Lock()
			if updated := b.sessions[s.public.ID]; updated != nil {
				*s = *updated
			}
			b.mu.Unlock()
		}
	}
	if r.Method == http.MethodGet && len(tail) == 1 {
		switch tail[0] {
		case "file", "master.m3u8", "index.m3u8", "stream":
			core.NotePlaybackMediaRequest(r.Context(), b.deps.Playback, s.playID)
		}
	}
	if b.serveAudioRendition(w, r, s, tail) {
		return
	}
	if s.live && len(tail) >= 2 && tail[0] == "live" && b.deps.Live != nil {
		if s.multiviewGroup != "" {
			b.mu.Lock()
			b.touchMultiviewLocked(s.multiviewGroup, b.deps.Now())
			b.mu.Unlock()
		}
		if liveBase == "" {
			switch s.public.Protocol {
			case "jellyfin", "emby":
				// The mounted adapter strips its prefix before serving media.
				// Relative media links keep the playlist on that same mount.
				liveBase = "./"
			default:
				liveBase = "/sessions/media/" + s.public.ID + "/" + s.grant + "/live/"
			}
		}
		b.deps.Live.Serve(w, r, viewer, s.playID, strings.Join(tail[1:], "/"), liveBase)
		return
	}
	trackMedia := func() (http.ResponseWriter, func()) {
		core.SetMediaPaced(w, false)
		return frontend.TrackEncodedResponse(w, r, b.Playback(), s.playID)
	}
	if len(tail) == 2 && tail[0] == "subtitles" {
		b.serveSubtitle(w, r, s, tail[1])
		return
	}
	if len(tail) == 1 && tail[0] == "file" && (s.format == frontend.StreamDirect || (s.public.Protocol == "vela" && (s.opts.DirectPlay || s.opts.DirectStream))) {
		if b.redirectOriginal(w, r, s, isDirectHop) {
			return
		}
		core.SetMediaPaced(w, false)
		if s.decision.Reason == "original_runtime" {
			policy, _ := core.RangeResponseFrom(r.Context())
			policy.StrictRanges = true
			r = r.WithContext(core.WithRangeResponse(r.Context(), policy))
		}
		ctx := r.Context()
		if _, ok := b.deps.Playback.(core.OriginalRecovery); ok && !s.live && !s.restored {
			revision := ""
			if s.sourcePinned || s.originalReplaced {
				revision = s.sourceETag
			}
			request := core.OriginalRange{Revision: revision, Lost: func() {
				lost = func() { b.recoverOriginal(context.WithoutCancel(ctx), s, viewer, false) }
			}}
			r = r.WithContext(core.WithOriginalRange(ctx, request))
		}
		b.deps.Playback.ServeRange(w, r, s.playID)
		b.clearLazyRedirected(s.public.ID, s.public.Protocol == "webdav" || s.public.StaticRead)
		return
	}
	if b.deps.Transcoder == nil {
		http.NotFound(w, r)
		return
	}
	acceptsHLS := s.acceptsHLSMedia()
	name := tail[len(tail)-1]
	scopedHLS := acceptsHLS && len(tail) <= 2 && transcode.IsScopedSegmentName(name)
	scopedPlaylist := acceptsHLS && len(tail) == 2 && transcode.IsScopedRenditionPlaylistName(name)
	playlist := acceptsHLS && ((len(tail) == 1 && name == "master.m3u8") || scopedPlaylist ||
		(name == "index.m3u8" && (len(tail) == 1 || len(tail) == 2 && validRung(tail[0]))))
	hs, ok := b.transcodeSession(s.public.ID)
	if acceptsHLS {
		b.mu.Lock()
		if current := b.sessions[s.public.ID]; current != nil && current.streamOutgoing != nil {
			s, hs, ok = current.streamOutgoing.session, current.streamOutgoing.output, true
		}
		b.mu.Unlock()
	}
	replacing := false
	if (scopedHLS || playlist) && (!ok || hs == nil) {
		replacing = b.waitForStreamReplacement(r.Context(), s.public.ID)
		hs, ok = b.transcodeSession(s.public.ID)
		if replacing && ok && hs != nil {
			b.mu.Lock()
			if current := b.sessions[s.public.ID]; current != nil {
				snapshot := *current
				s = &snapshot
			}
			b.mu.Unlock()
		}
	}
	if r.Context().Err() != nil {
		if scopedHLS {
			http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
		}
		return
	}
	if !ok || hs == nil {
		if (scopedHLS || scopedPlaylist) && s.public.Protocol == "vela" && !s.live {
			b.retryRetiredVelaMedia(w, r, s, "")
			return
		}
		if scopedHLS || replacing {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Retry-After", "1")
			http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
			return
		}
		b.logMasterFailure(r, s.public.ID, "encoder session unavailable")
		http.NotFound(w, r)
		return
	}
	if s.format == frontend.StreamHTTP {
		if httpSess, ok := hs.(core.HTTPSession); ok && len(tail) == 1 && (tail[0] == "stream" || strings.HasPrefix(tail[0], "stream.")) {
			// Byte offsets from a failed source cannot address a fresh
			// progressive remux. A client can start it with a plain GET.
			if r.Header.Get("Range") != "" {
				if ps, ok := b.deps.Playback.Session(s.playID); ok && ps != nil && ps.Failovers > 0 {
					w.Header().Set("Cache-Control", "no-store")
					w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
					return
				}
			}
			w, finish := trackMedia()
			defer finish()
			httpSess.ServeHTTP(w, r)
			return
		}
	}
	if s.acceptsHLSMedia() {
		r = r.WithContext(core.WithHLSCopyDelivery(r.Context(), b.Playback(), s.playID))
		if scopedHLS || scopedPlaylist {
			if scoped, ok := hs.(interface {
				CheckHLSMediaGeneration(http.ResponseWriter, *http.Request, string) bool
			}); ok {
				master := "master.m3u8"
				if len(tail) == 2 {
					master = "../" + master
				}
				if s.fixedQualityRung != "" {
					master += "?rendition=" + url.QueryEscape(s.fixedQualityRung)
				}
				if current, ok := hs.(interface{ HLSMediaGeneration() string }); ok &&
					transcode.HLSMediaGenerationFromName(name) != current.HLSMediaGeneration() && s.public.Protocol == "vela" && !s.live {
					old := b.retiredVelaGeneration(s.public.ID, name)
					var alias *http.Request
					if local, ok := hs.(*transcode.Session); ok && old != nil {
						rung := "base"
						if len(tail) == 2 && tail[0] != "segment" {
							rung = tail[0]
						}
						alias = local.AliasHLSMedia(r, old, rung)
					}
					if alias == nil {
						w.Header().Add("Link", "<"+master+">; rel=alternate; type=application/vnd.apple.mpegurl")
						b.retryRetiredVelaMedia(w, r, s, current.HLSMediaGeneration())
						return
					}
					r = alias
				}
				if !scoped.CheckHLSMediaGeneration(w, r, master) {
					return
				}
			}
		}
		if len(tail) == 1 && tail[0] == "master.m3u8" {
			b.serveMaster(w, r, s, hs)
			return
		}
		if serveTextRendition(w, r, hs, tail) {
			return
		}
		// Keep the initial single-variant URLs working for already-open clients.
		if len(tail) == 1 {
			if tail[0] == "index.m3u8" {
				playlistStarted := time.Now()
				hs.ServePlaylist(w, r)
				if b.deps.Logger != nil {
					playlistWait := time.Since(playlistStarted)
					b.deps.Logger.Info("session playlist timing",
						"protocol", string(s.public.Protocol),
						"session", s.public.ID,
						"rung", "base",
						"playlist_wait_ms", playlistWait.Milliseconds(),
						"total_ms", playlistWait.Milliseconds(),
					)
				}
				return
			}
			if n, ok := transcode.ParseSegmentName(tail[0]); ok {
				w, finish := trackMedia()
				defer finish()
				r = frontend.ObserveStartupSegment(r, b.Playback(), s.playID, n != transcode.InitSegment)
				hs.ServeSegment(w, r, n)
				return
			}
		}
		if len(tail) == 2 {
			rung, name := tail[0], tail[1]
			// Remote sessions expose the ladder interface even when ABR is
			// disabled. An empty ladder still uses the base rendition emitted
			// by serveMaster, through the ordinary playlist/segment operations.
			if ls, ok := hs.(core.HLSLadderSession); ok {
				rungs := ls.Rungs()
				for _, candidate := range rungs {
					if candidate.ID == rung && validRung(rung) {
						if name == "index.m3u8" || scopedPlaylist {
							// The fixed rungs are kept for the quality menu. An old
							// bare URL must not select one on a new copy stream.
							if !scopedPlaylist && !candidate.VideoCopy && rung != "base" && rung != s.fixedQualityRung &&
								s.public.Protocol == "vela" && len(rungs) > 0 && rungs[0].ID == "base" && rungs[0].VideoCopy {
								if scoped, ok := hs.(interface {
									CheckHLSMediaGeneration(http.ResponseWriter, *http.Request, string) bool
								}); ok && !scoped.CheckHLSMediaGeneration(w, r, "../master.m3u8") {
									return
								}
							}
							b.traceFirstRendition(r, live, rung)
							playlistStarted := time.Now()
							ls.ServeRungPlaylist(w, r, rung)
							if b.deps.Logger != nil {
								playlistWait := time.Since(playlistStarted)
								b.deps.Logger.Info("session playlist timing",
									"protocol", string(s.public.Protocol),
									"session", s.public.ID,
									"rung", rung,
									"playlist_wait_ms", playlistWait.Milliseconds(),
									"total_ms", playlistWait.Milliseconds(),
								)
							}
							return
						}
						if n, ok := transcode.ParseSegmentName(name); ok {
							w, finish := trackMedia()
							defer finish()
							b.traceFirstRendition(r, live, rung)
							r = frontend.ObserveStartupSegment(r, b.Playback(), s.playID, n != transcode.InitSegment)
							ls.ServeRungSegment(w, r, rung, n)
							return
						}
					}
				}
				if len(rungs) > 0 {
					http.NotFound(w, r)
					return
				}
			}
			if rung == "base" || rung == "segment" {
				if name == "index.m3u8" {
					b.traceFirstRendition(r, live, rung)
					playlistStarted := time.Now()
					hs.ServePlaylist(w, r)
					if b.deps.Logger != nil {
						playlistWait := time.Since(playlistStarted)
						b.deps.Logger.Info("session playlist timing",
							"protocol", string(s.public.Protocol),
							"session", s.public.ID,
							"rung", rung,
							"playlist_wait_ms", playlistWait.Milliseconds(),
							"total_ms", playlistWait.Milliseconds(),
						)
					}
					return
				}
				if n, ok := transcode.ParseSegmentName(name); ok {
					w, finish := trackMedia()
					defer finish()
					b.traceFirstRendition(r, live, rung)
					r = frontend.ObserveStartupSegment(r, b.Playback(), s.playID, n != transcode.InitSegment)
					hs.ServeSegment(w, r, n)
					return
				}
			}
		}
	}
	if s.format == frontend.StreamDASH {
		ds, ok := hs.(core.DASHSession)
		if !ok {
			http.NotFound(w, r)
			return
		}
		if len(tail) == 1 && tail[0] == "manifest.mpd" {
			ds.ServeManifest(w, r)
			return
		}
		if len(tail) == 4 && tail[0] == "session" && tail[1] == s.public.ID {
			rep, err := strconv.Atoi(tail[2])
			if err == nil && rep >= 0 {
				if tail[3] == "header" {
					w, finish := trackMedia()
					defer finish()
					ds.ServeInit(w, r, rep)
					return
				}
				if n, ok := transcode.ParseSegmentName(tail[3]); ok && n >= 0 {
					w, finish := trackMedia()
					defer finish()
					r = frontend.ObserveStartupSegment(r, b.Playback(), s.playID, rep == 0)
					ds.ServeMedia(w, r, rep, n)
					return
				}
			}
		}
	}
	http.NotFound(w, r)
}

// A recovered encoder may continue its existing media grant. Raw file and
// sidecar requests still use the source revision the client selected.
func (b *Broker) stalledEncoderGrant(s *brokerSession, tail []string, revision string) bool {
	if len(tail) == 0 {
		return false
	}
	name := tail[len(tail)-1]
	_, isSegment := transcode.ParseSegmentName(name)
	hls := s.acceptsHLSMedia() && (len(tail) == 1 && (name == "master.m3u8" || name == "index.m3u8" || isSegment) ||
		len(tail) == 2 && (validRung(tail[0]) || tail[0] == "segment") && (name == "index.m3u8" || isSegment))
	dash := s.format == frontend.StreamDASH && (len(tail) == 1 && name == "manifest.mpd" ||
		len(tail) == 4 && tail[0] == "session" && tail[1] == s.public.ID && (name == "header" || isSegment))
	progressive := s.format == frontend.StreamHTTP && len(tail) == 1 && (name == "stream" || strings.HasPrefix(name, "stream."))
	if !hls && !dash && !progressive {
		return false
	}
	continuation, ok := b.deps.Playback.(interface {
		StalledSourceContinuation(id, encoderID, requestedRevision, currentRevision string) bool
	})
	return ok && continuation.StalledSourceContinuation(s.playID, s.public.ID, s.sourceETag, revision)
}

// The master playlist has no rendition. Record the first authorized video
// playlist or segment that actually selects one.
func (b *Broker) traceFirstRendition(r *http.Request, live *brokerSession, rung string) {
	details := perftrace.FromContext(r.Context())
	if details == nil || r.Method != http.MethodGet {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !live.firstRenditionRequested {
		live.firstRenditionRequested = true
		details.RenditionID = rung
	}
}

// writeRungVariant writes one EXT-X-STREAM-INF entry for a ladder rung.
func writeRungVariant(body *strings.Builder, rung core.HLSRung, withRange, withSpeed bool, playlist string) {
	if !validRung(rung.ID) || rung.Bandwidth <= 0 {
		return
	}
	fmt.Fprintf(body, "#EXT-X-STREAM-INF:BANDWIDTH=%d", rung.Bandwidth)
	if rung.AverageBandwidth > 0 {
		fmt.Fprintf(body, ",AVERAGE-BANDWIDTH=%d", rung.AverageBandwidth)
	}
	if rung.Width > 0 && rung.Height > 0 {
		fmt.Fprintf(body, ",RESOLUTION=%dx%d", rung.Width, rung.Height)
	}
	if rung.Codecs != "" && !strings.ContainsAny(rung.Codecs, "\"\r\n") {
		fmt.Fprintf(body, ",CODECS=%q", rung.Codecs)
	}
	if rung.FrameRate > 0 {
		fmt.Fprintf(body, ",FRAME-RATE=%.3f", rung.FrameRate)
	}
	if rung.SupplementalCodecs != "" && !strings.ContainsAny(rung.SupplementalCodecs, "\"\r\n") {
		fmt.Fprintf(body, ",SUPPLEMENTAL-CODECS=%q", rung.SupplementalCodecs)
	}
	if withRange || rung.SupplementalCodecs != "" {
		videoRange := "SDR"
		switch rung.DynamicRange {
		case "hdr10", "dv":
			videoRange = "PQ"
		case "hlg":
			videoRange = "HLG"
		}
		fmt.Fprintf(body, ",VIDEO-RANGE=%s", videoRange)
	}
	if withSpeed && !rung.VideoCopy && rung.EncodeSpeed > 0 {
		fmt.Fprintf(body, ",X-ETHER-SPEED=%s", strconv.FormatFloat(rung.EncodeSpeed, 'f', -1, 64))
	}
	fmt.Fprintf(body, "\n%s/%s\n", rung.ID, playlist)
}

func validRung(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func renditionEncodeSpeed(hs core.HLSSession, id string) float64 {
	if evidence, ok := hs.(interface{ RungEncodeSpeed(string) float64 }); ok {
		return evidence.RungEncodeSpeed(id)
	}
	return 0
}

func masterRungs(hs core.HLSSession, vela, adaptiveHLS bool, query url.Values) ([]core.HLSRung, string, error) {
	var rungs []core.HLSRung
	fixed := ""
	if vela {
		fixed = query.Get("rendition")
	}
	if fixed != "" {
		ladder, ok := hs.(core.HLSLadderSession)
		if !ok || !validRung(fixed) {
			return nil, fixed, core.ErrNotFound
		}
		for _, rung := range ladder.Rungs() {
			if rung.ID == fixed {
				rungs = append(rungs, rung)
				break
			}
		}
		if len(rungs) == 0 {
			return nil, fixed, core.ErrNotFound
		}
	} else if adaptive, ok := hs.(core.AdaptiveHLSSession); ok && adaptiveHLS {
		rungs = adaptive.AdaptiveRungs()

		if rungs != nil && len(rungs) == 0 {
			return nil, fixed, core.ErrNotAvailable
		}
	} else if !vela {
		if switchable := core.HLSMasterRungs(hs); len(switchable) > 1 {
			rungs = switchable
		}
	}
	if vela {
		if rawCap := query.Get("maxBitrate"); rawCap != "" && fixed == "" {
			cap, err := strconv.Atoi(rawCap)
			if err != nil || cap <= 0 || !adaptiveHLS || len(rungs) == 0 {
				return nil, fixed, core.ErrNotFound
			}
			if capped, ok := hs.(interface{ AdaptiveRungsWithin(int) []core.HLSRung }); ok {
				rungs = frontend.AdaptiveRungsAtOrBelow(capped.AdaptiveRungsWithin(cap), cap)
			} else {
				rungs = frontend.AdaptiveRungsAtOrBelow(rungs, cap)
			}
			if len(rungs) == 0 {
				return nil, fixed, core.ErrNotAvailable
			}
		}
		switch start := query.Get("start"); {
		case start == "low" && adaptiveHLS && len(rungs) > 1:
			rungs = slices.Clone(rungs)
			slices.SortStableFunc(rungs, func(a, b core.HLSRung) int {
				// Keep the existing handoff opening when it still fits the cap.
				aFloor, bFloor := transcode.IsVelaAdaptiveFloor(a), transcode.IsVelaAdaptiveFloor(b)
				switch {
				case aFloor && !bFloor:
					return 1
				case bFloor && !aFloor:
					return -1
				}
				return cmp.Compare(a.Bandwidth, b.Bandwidth)
			})
		case start == "opening" && adaptiveHLS && len(rungs) > 1:
			// First-eligible players should request the actual prime. A cap
			// can remove it, so keep the opening policy for the remaining set.
			var id string
			if preferred, ok := hs.(interface{ PreferredOpeningRenditionID() string }); ok {
				id = preferred.PreferredOpeningRenditionID()
			}
			if id == "" {
				if primed, ok := hs.(interface{ PrimedOpeningRenditionID() string }); ok {
					id = primed.PrimedOpeningRenditionID()
				}
			}
			opening := slices.IndexFunc(rungs, func(rung core.HLSRung) bool { return rung.ID == id })
			if opening < 0 {
				rungs = transcode.AdaptiveOpeningRungs(rungs)
			} else if opening > 0 {
				rungs = slices.Clone(rungs)
				prime := rungs[opening]
				copy(rungs[1:opening+1], rungs[:opening])
				rungs[0] = prime
			}
		}
	}
	if len(rungs) == 1 && rungs[0].ID == "base" && rungs[0].DynamicRange == "dv" {
		// Single-variant Dolby Vision needs the source profile and optional
		// supplemental codec declaration emitted by the canonical writer.
		rungs = nil
	}
	return rungs, fixed, nil
}

func velaSDRFallback(hs core.HLSSession, caps core.ClientCaps, info core.MediaInfo, outputRange string, encodedOutput bool, query url.Values) []core.HLSRung {
	// AVPlayer can stay on SDR even with enough bandwidth for every PQ variant.
	hdr10Client := !caps.ExplicitNoHDR && (slices.Contains(caps.HDRFormats, "hdr10") ||
		(len(caps.HDRFormats) == 0 && caps.HDR10))
	v := info.Video()
	profile7BaseEncode := encodedOutput && v != nil && core.EffectiveDolbyVisionProfile(v) == 7
	if outputRange == "hdr10" && hdr10Client && !profile7BaseEncode {
		return nil
	}
	if fs, ok := hs.(core.HLSSDRFallbackSession); ok {
		if rung, ok := fs.SDRFallbackRung(); ok {
			fallback := []core.HLSRung{rung}
			if cap, err := strconv.Atoi(query.Get("maxBitrate")); err == nil && cap > 0 {
				return frontend.AdaptiveRungsAtOrBelow(fallback, cap)
			}
			return fallback
		}
	}
	return nil
}

// VelaMasterRungs describes the variants of an adaptive Vela master in wire order.
func (b *Broker) VelaMasterRungs(id string, hs core.HLSSession, query url.Values) []core.HLSRung {
	b.mu.Lock()
	live := b.sessions[id]
	if live == nil || live.public.Protocol != "vela" || !live.adaptiveHLS {
		b.mu.Unlock()
		return nil
	}
	playID, caps := live.playID, live.caps
	b.mu.Unlock()
	ps, ok := b.deps.Playback.Session(playID)
	if !ok || ps == nil {
		return nil
	}
	rungs, fixed, err := masterRungs(hs, true, true, query)
	if err != nil || fixed != "" || len(rungs) <= 1 {
		return nil
	}
	rungs = append(slices.Clone(rungs), velaSDRFallback(hs, caps, ps.Info, rungs[0].DynamicRange, !rungs[0].VideoCopy, query)...)
	return slices.DeleteFunc(rungs, func(rung core.HLSRung) bool {
		return !validRung(rung.ID) || rung.Bandwidth <= 0
	})
}

func (b *Broker) serveMaster(w http.ResponseWriter, r *http.Request, s *brokerSession, hs core.HLSSession) {
	if recovery, ok := hs.(interface {
		WaitHLSHeaderRecovery(context.Context) (bool, error)
	}); ok {
		if _, err := recovery.WaitHLSHeaderRecovery(r.Context()); err != nil {
			w.Header().Set("Retry-After", "1")
			http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
			return
		}
	}

	ps, ok := b.deps.Playback.Session(s.playID)
	if !ok || ps == nil {
		b.logMasterFailure(r, s.public.ID, "playback source unavailable")
		http.NotFound(w, r)
		return
	}
	if t, ok := hs.(core.HLSPlaylistToucher); ok {
		t.TouchPlaylist()
	}
	var body strings.Builder
	body.WriteString("#EXTM3U\n")
	vela := s.public.Protocol == "vela"
	query := r.URL.Query()
	if vela && s.fixedQualityRung != "" && query.Get("rendition") == "" {
		query.Set("rendition", s.fixedQualityRung)
	}
	rungs, fixed, err := masterRungs(hs, vela, s.adaptiveHLS, query)
	if errors.Is(err, core.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, "no playable rendition", http.StatusServiceUnavailable)
		return
	}
	encodedPlaylist := "index.m3u8"
	if vela {
		if scoped, ok := hs.(interface{ HLSRenditionPlaylistName() string }); ok {
			encodedPlaylist = scoped.HLSRenditionPlaylistName()
		}
	}
	rungPlaylist := func(rung core.HLSRung) string {
		if rung.ID == "base" || rung.VideoCopy || vela && rung.ID == s.fixedQualityRung {
			return "index.m3u8"
		}
		return encodedPlaylist
	}
	if fixed != "" {
		body.WriteString("#EXT-X-VERSION:7\n")
	}
	outputRange := ""
	encodedOutput := false
	if len(rungs) > 0 {
		outputRange = rungs[0].DynamicRange
		encodedOutput = !rungs[0].VideoCopy
		for _, rung := range rungs {
			if vela && fixed != "" && !rung.VideoCopy {
				rung.EncodeSpeed = renditionEncodeSpeed(hs, rung.ID)
			}
			writeRungVariant(&body, rung, s.adaptiveHLS || fixed != "", vela, rungPlaylist(rung))
		}
	} else {
		entry, ok := b.bindings.Get(s.public.ID)
		if !ok {
			b.logMasterFailure(r, s.public.ID, "encoder binding unavailable")
			http.NotFound(w, r)
			return
		}
		dec := entry.Decision
		outputRange = transcode.OutputDynamicRange(ps.Info, dec)
		encodedOutput = dec.EncodesVideo(ps.Info)
		bw := ps.Info.BitrateKbps
		if (!dec.VideoCopy || !dec.AudioCopy || ps.Info.Video() == nil) && dec.BitrateKbps > 0 {
			bw = dec.BitrateKbps
		}
		if dec.VideoCopy && ps.Info.Video() != nil {
			// BANDWIDTH is the peak segment rate (RFC 8216 4.3.4.2): a copy's
			// segments swing far above the decision's average, and AVPlayer
			// fails a segment over it (-12318). The base rung carries the
			// session's copy peak, as on the adaptive and Plex masters.
			peak := transcode.HLSCopyPeakKbps(ps.Info, 0)
			if ls, ok := hs.(core.HLSLadderSession); ok {
				if rungs := ls.Rungs(); len(rungs) > 0 && rungs[0].ID == "base" && rungs[0].Bandwidth > 0 {
					peak = (rungs[0].Bandwidth + 999) / 1000
				}
			}
			bw = max(bw, peak)
		}
		if bw <= 0 {
			if ps.Info.Video() == nil {
				bw = 192
			} else {
				bw = 8000
			}
		}
		fmt.Fprintf(&body, "#EXT-X-STREAM-INF:BANDWIDTH=%d%s%s", bw*1000, transcode.HLSVariantGeometry(ps.Info, dec), transcode.HLSVariantAttributes(ps.Info, dec))
		if vela && encodedOutput {
			if speed := renditionEncodeSpeed(hs, "base"); speed > 0 {
				fmt.Fprintf(&body, ",X-ETHER-SPEED=%s", strconv.FormatFloat(speed, 'f', -1, 64))
			}
		}
		body.WriteString("\nbase/index.m3u8\n")
	}
	if vela && fixed == "" && body.String() != "#EXTM3U\n" {
		for _, rung := range velaSDRFallback(hs, s.caps, ps.Info, outputRange, encodedOutput, query) {
			writeRungVariant(&body, rung, true, true, rungPlaylist(rung))
		}
	}
	if body.String() == "#EXTM3U\n" {
		http.Error(w, "no playable rendition", http.StatusServiceUnavailable)
		return
	}
	master := body.String()
	if tags, group := textRenditionTags(s, hs, ps.Info); tags != "" {
		lines := strings.Split(strings.TrimPrefix(master, "#EXTM3U\n"), "\n")
		for n, line := range lines {
			if strings.HasPrefix(line, "#EXT-X-STREAM-INF:") {
				lines[n] = line + group
			}
		}
		master = "#EXTM3U\n" + tags + strings.Join(lines, "\n")
	}
	if b.policy(s.public.Protocol).MasterMetadata {
		independent, ok := hs.(core.HLSIndependentSegments)
		version := 7 // conservative if the selected media format is unavailable
		if binding, present := b.bindings.Get(s.public.ID); present && binding.Decision.Container == transcode.ContainerMPEGTS {
			version = 3
		}
		master = embyMasterMetadata(master, version, ok && independent.IndependentSegments())
	}
	if s.adaptiveHLS && b.deps.Logger != nil && b.deps.Logger.Enabled(r.Context(), slog.LevelDebug) {
		var variants []string
		for _, line := range strings.Split(master, "\n") {
			if strings.HasPrefix(line, "#EXT-X-STREAM-INF:") {
				variants = append(variants, strings.TrimPrefix(line, "#EXT-X-STREAM-INF:"))
			}
		}
		b.deps.Logger.Debug("adaptive master variants", "session", s.public.ID, "variants", variants)
	}
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Length", strconv.Itoa(len(master)))
	if r.Method != http.MethodHead {
		_, _ = io.WriteString(w, master)
	}
}

var _ frontend.Sessions = (*Broker)(nil)

// embyMasterMetadata adds the compatibility version supported by the emitted
// master tags. Independence is advertised only from a session-wide guarantee.
func embyMasterMetadata(master string, version int, independent bool) string {
	metadata := fmt.Sprintf("#EXTM3U\n#EXT-X-VERSION:%d\n", version)
	if independent {
		metadata += "#EXT-X-INDEPENDENT-SEGMENTS\n"
	}
	return metadata + strings.TrimPrefix(master, "#EXTM3U\n")
}

// Log only failed master requests, without the URL or its bearer grant. A
// frontend's status-only access log cannot distinguish these failure paths.
func (b *Broker) logMasterFailure(r *http.Request, sessionID, reason string) {
	if b.deps.Logger != nil && strings.HasSuffix(r.URL.Path, "/master.m3u8") {
		b.deps.Logger.Warn("session master unavailable", "session", sessionID, "reason", reason)
	}
}

// PlayingRelease reports the release the session's playback reads now,
// after any failover. It reads the live playback session; it never resolves.
func (b *Broker) PlayingRelease(ctx context.Context, a frontend.SessionAccess, id string) (frontend.PlayingReleaseState, error) {
	s, _, err := b.accessSession(ctx, a, id, false)
	if err != nil {
		return frontend.PlayingReleaseState{}, err
	}
	if s.live || s.playID == "" || b.deps.Playback == nil {
		return frontend.PlayingReleaseState{}, core.ErrNotAvailable
	}
	ps, ok := b.deps.Playback.Session(s.playID)
	if !ok || ps == nil || ps.Resolution == nil || ps.Resolution.Release.ID == "" {
		return frontend.PlayingReleaseState{}, core.ErrNotAvailable
	}
	return frontend.PlayingReleaseState{Release: ps.Resolution.Release, Media: publicMedia(ps.Info),
		ReleaseName: frontend.PlayingReleaseName(ps), SourceOrigin: frontend.PlayingSourceOrigin(ps)}, nil
}

func (b *Broker) StreamDecision(ctx context.Context, a frontend.SessionAccess, id string) (core.Decision, error) {
	s, _, err := b.access(ctx, a, id)
	if err != nil {
		return core.Decision{}, err
	}
	if s.live {
		live, ok := b.deps.Live.(liveEncodingBackend)
		if !ok {
			return core.Decision{}, core.ErrNotAvailable
		}
		encoded, err := live.LiveVideoEncoded(s.playID)
		decision := s.decision
		decision.VideoCopy = !encoded
		if encoded {
			decision.Kind, decision.Reason = core.DecisionTranscode, "live_transcode_hls"
		}
		return decision, err
	}
	entry, ok := b.bindings.Get(id)
	if !ok || !entry.Started {
		return core.Decision{}, core.ErrNotAvailable
	}
	return entry.Decision, nil
}
