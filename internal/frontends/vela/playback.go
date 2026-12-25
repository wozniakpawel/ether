package vela

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/quality"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reading"
	"github.com/braedonsaunders/ether/internal/frontend/kit/support"
)

type client struct {
	Features struct {
		AdaptiveHLS  bool                     `json:"adaptiveHLS,omitempty"`
		AudioShaping audioShapingCapabilities `json:"audioShaping,omitzero"`
		// RecapPreviewMarkers: the app can label recap and preview skip
		// ranges. Older apps showed "Skip credits" over them.
		RecapPreviewMarkers bool `json:"recapPreviewMarkers,omitempty"`
	} `json:"features,omitempty,omitzero"`
	OriginalPlayback *frontend.OriginalPlaybackCapabilities `json:"originalPlayback,omitempty"`
	Device           device                                 `json:"device"`
	ProtocolVersions []int                                  `json:"protocolVersions"`
	Containers       []string                               `json:"containers"`
	VideoCodecs      []string                               `json:"videoCodecs"`
	AudioCodecs      []string                               `json:"audioCodecs"`
	SubtitleFormats  []string                               `json:"subtitleFormats"`
	HLS              bool                                   `json:"hls"`
	MSE              bool                                   `json:"mse"`
	MaxWidth         int                                    `json:"maxWidth,omitempty"`
	MaxHeight        int                                    `json:"maxHeight,omitempty"`
	MaxBitrate       int                                    `json:"maxBitrate,omitempty"`
	HDR              []string                               `json:"hdr,omitempty"`

	// Nil keeps legacy embedded delivery. Only an explicit list can enable windows.
	ImageSubtitleWindowFormats []string `json:"imageSubtitleWindowFormats,omitzero"`

	// Dolby Vision variants shown as Dolby Vision ("5", "8.1", "8.4") and
	// variants the client reshapes itself. Nil is a client that does not
	// declare them; an empty list declares none.
	DolbyVisionProfiles *[]string    `json:"dolbyVisionProfiles,omitempty"`
	DolbyVisionReshape  *[]string    `json:"dolbyVisionReshape,omitempty"`
	AudioOutput         *audioOutput `json:"audioOutput,omitempty"`
}

// audioOutput is what the client's audio route delivers. It is advisory: the
// route can change after negotiation, so it never limits what is played as it
// is. In a browser, MaxChannels limits audio that is converted to AAC.
type audioOutput struct {
	Passthrough   []string `json:"passthrough"`
	Immersive     []string `json:"immersive"`
	MaxChannels   int      `json:"maxChannels"`
	MaxSampleRate int      `json:"maxSampleRate,omitempty"`
	Lossless      bool     `json:"lossless"`
}
type playSession struct {
	// endReason is a stop's reason sent just before the stop (a sticky
	// CommandMessage); the ended event carries it so Vela shows it.
	endReason        string
	archive          *catchUpPlayback
	id               string
	item             frontend.RatingKey
	titleID          string
	channelID        string
	liveProgrammeKey string
	liveEvent        *frontend.LiveEventRef
	liveDecoderRetry bool
	client           client
	declaredCaps     frontend.ClientCaps
	// active is the admitted version handle and the release the session
	// reads now; pollPlayingRelease moves it after an in-session failover.
	active activeVersion
	// versionsCold: the version menu was built before the title's search
	// finished; snapshots rebuild it from the cached results until it is not.
	versionsCold      bool
	versionRefresh    bool
	versionsDeferred  bool
	versionSources    []versionHealthRow
	qualityRungs      map[string]string
	mediaReplacement  string
	scope             string
	media             frontend.MediaInfo
	canBurn           bool
	canHandoff        bool
	waitingReads      atomic.Int64 // reads of the file that Ether holds back (sourceWaits)
	waitingPath       object       // the path that says so
	mse               bool
	preparation       []frontend.HLSPreparationEvent
	diagnostics       any
	observedRecords   []object
	diagnosticHistory []object
	clientErrors      []object
	// adaptiveUnavailable: why an adaptive start from the original would
	// carry one variant, known from the decisions when it was offered.
	adaptiveUnavailable  string
	adaptiveOffered      bool
	adaptiveOfferOmitted bool // the last availability answer withdrew the on-demand offer
	// observedState and observedAt are the client's last reported player
	// state, logged on change so a rebuffer shows beside the server's log.
	observedState  string
	observedAt     time.Time
	directDelivery directDeliveryWindow

	unavailableSubtitleID string

	warmRefusals     atomic.Uint64
	mediaReads       atomic.Int32
	lastActivityNano atomic.Int64

	commandActive                            bool
	goingLive                                bool
	stopping                                 bool
	commandMu                                sync.Mutex
	observationMu                            sync.RWMutex
	observationFloor                         observationFence
	publishedCoverage                        publishedCoverage
	mu                                       sync.Mutex
	viewer                                   int64
	device                                   string
	accessViewer                             *frontend.Viewer
	accessDevice                             frontend.Device
	plan                                     object
	source, seek, revision, sequence         uint64
	observedSource                           uint64
	position                                 time.Duration
	cursor                                   uint64
	lastPlanEvent                            time.Time
	lastObservationWarning                   time.Time
	events                                   []object
	signal                                   chan struct{}
	stream                                   context.CancelFunc
	streamSeq                                uint64
	streamOpen                               bool
	disconnectTimer                          *time.Timer
	ended                                    time.Time
	previewExpires                           time.Time
	multiviewGroup                           string
	multiviewTile                            int
	trickplayCurrent                         trickplayOfferKey
	trickplayPublished                       trickplayOfferKey
	trickplayLastPublish                     time.Time
	trickplayGenerating                      bool
	trickplayRefreshSeq, trickplayAppliedSeq uint64
}

const observationPlanInterval = 10 * time.Second

func seconds(n float64) (time.Duration, bool) {
	if math.IsNaN(n) || math.IsInf(n, 0) || n < 0 || n > float64(math.MaxInt64)/float64(time.Second) {
		return 0, false
	}
	return time.Duration(n * float64(time.Second)), true
}
func (i *instance) access(r *http.Request, v *frontend.Viewer) frontend.SessionAccess {
	return frontend.SessionAccess{Viewer: v, Device: requestDevice(r), Protocol: "vela"}
}

type sdrViewport struct {
	MaxWidth  int `json:"maxWidth"`
	MaxHeight int `json:"maxHeight"`
}

type playbackRequest struct {
	PIN                         string `json:"pin,omitempty"`
	CreatePIN                   bool   `json:"createPin,omitempty"`
	TitleID, ChannelID, ExtraID string
	catchUpTarget
	Kind            string
	VersionID       string
	IdempotencyKey  string
	LiveMode        string
	GuidePreview    bool `json:"guidePreview,omitempty"`
	Client          client
	ABR             *frontend.VelaABRHint `json:"abr,omitempty"`
	SDRViewport     *sdrViewport          `json:"sdrViewport,omitempty"`
	PositionSeconds *float64
	AllowTranscode  *bool
	AudioShaping    audioShapingOverride `json:"audioShaping,omitzero"`
	AudioTrackID    string
	SubtitleTrackID json.RawMessage
	Multiview       *multiviewPlaybackRequest `json:"multiview,omitempty"`
	// Context: what this play started from (features.playContexts).
	Context *playContextRequest `json:"context,omitempty"`
	// Queued: the next item of the device's play queue, opened ahead of
	// time for gapless audio (features.queuedPlayback).
	Queued       bool `json:"queued,omitempty"`
	discAuthored bool
}

func (i *instance) playback(w http.ResponseWriter, r *http.Request) {
	handlerAt := i.serverNow()
	v, token, e := i.viewer(r)
	if e != nil {
		fail(w, e, r)
		return
	}
	var b playbackRequest
	if body(r, &b) != nil || b.Client.Device.ID != requestDevice(r).ID || !b.AudioShaping.valid() {
		problem(w, 400, "request", "invalid_target")
		return
	}
	if b.ChannelID != "" && !b.catchUpTarget.specified() {
		r = r.WithContext(frontend.WithLivePIN(r.Context(), frontend.LivePIN{PIN: b.PIN, Create: b.CreatePIN, Device: requestDevice(r).ID}))
	}
	b.ABR = playbackABR(b)
	if b.ABR != nil {
		b.Client.Features.AdaptiveHLS = true
	}
	i.rememberNegotiatedClient(r, b.Client)
	if b.Context != nil && b.TitleID != "" {
		i.recordPlayContext(r, v, *b.Context)
	}
	targets := 0
	for _, id := range []string{b.TitleID, b.ChannelID, b.ExtraID} {
		if id != "" {
			targets++
		}
	}
	if targets != 1 || b.catchUpTarget.specified() && (b.ChannelID == "" || b.Kind != "" && b.Kind != "channel" || b.Multiview != nil) {
		problem(w, 400, "request", "invalid_target")
		return
	}
	if b.VersionID != "" {
		if b.TitleID == "" {
			problem(w, 400, "request", "invalid_request")
			return
		}
		if !i.versionsAvailable() {
			i.unavailable(w, r)
			return
		}
	}
	if b.ExtraID != "" {
		if _, err := ids.ParseRatingKeyGUID(b.ExtraID); err != nil {
			problem(w, 400, "request", "invalid_target")
			return
		}
		i.extraPlayback(w, r, v, token, b.ExtraID, b.IdempotencyKey, b.Client)
		return
	}
	if b.LiveMode != "" && b.LiveMode != "adaptive" && b.LiveMode != "low-delay" {
		problem(w, 400, "request", "invalid_live_mode")
		return
	}
	var mvTarget *frontend.MultiviewTarget
	if b.Multiview != nil {
		if b.ChannelID == "" {
			problem(w, 400, "request", "invalid_request")
			return
		}
		if !i.multiviewAvailable() {
			i.unavailable(w, r)
			return
		}
		var ok bool
		mvTarget, ok = parseMultiviewPlayback(b.Multiview)
		if !ok {
			problem(w, 400, "request", "invalid_multiview")
			return
		}
	}
	var pos time.Duration
	if b.PositionSeconds != nil {
		var ok bool
		pos, ok = seconds(*b.PositionSeconds)
		if !ok {
			problem(w, 400, "request", "invalid_position")
			return
		}
	}
	scope, e := i.grantScope(r.Context(), token, requestDevice(r))
	if e != nil {
		fail(w, e, r)
		return
	}
	options := frontend.DecideOptions{MaxWidth: max(b.Client.MaxWidth, 0), MaxHeight: max(b.Client.MaxHeight, 0), MaxBitrateKbps: clientBitrateKbps(b.Client.MaxBitrate), DirectPlay: true, DirectStream: b.Client.HLS || b.Client.MSE, AudioStream: -1, SubtitleStream: -1}
	if vp := b.SDRViewport; vp != nil && vp.MaxWidth >= 2 && vp.MaxHeight >= 2 {
		if hdr, dv := b.Client.declaredHDR(); !hdr && !dv {
			options.SDRViewportMaxWidth = vp.MaxWidth
			options.SDRViewportMaxHeight = vp.MaxHeight
		}
	}
	audioSet, subtitleSet := false, false
	if b.AudioTrackID != "" {
		n, err := strconv.Atoi(b.AudioTrackID)
		if err != nil || n < 0 {
			problem(w, 400, "request", "invalid_audio_track")
			return
		}
		options.AudioStream = n
		audioSet = true
	}
	if len(b.SubtitleTrackID) > 0 {
		subtitleSet = true
		if string(b.SubtitleTrackID) != "null" {
			var id string
			if json.Unmarshal(b.SubtitleTrackID, &id) != nil {
				problem(w, 400, "request", "invalid_subtitle_track")
				return
			}
			n, err := strconv.Atoi(id)
			if err != nil || n < 0 {
				problem(w, 400, "request", "invalid_subtitle_track")
				return
			}
			options.SubtitleStream = n
		}
	}
	if i.host.Capabilities == nil {
		i.unavailable(w, r)
		return
	}
	declared, e := i.clientCapabilities(r, v, b.Client)
	if e != nil {
		fail(w, e, r)
		return
	}
	// Released Vela guide clients identify their tune with a tune-* key.
	// The resulting session can still be promoted to full-screen playback.
	declared.Client.GuidePreview = b.ChannelID != "" && mvTarget == nil &&
		!b.catchUpTarget.specified() && (b.GuidePreview || strings.HasPrefix(b.IdempotencyKey, "tune-"))
	options.AudioProcessing = b.AudioShaping.processing(b.Client.Features.AudioShaping)
	if b.ChannelID != "" {
		declared.Client.LiveAudioProcessing = options.AudioProcessing
	}
	if b.catchUpTarget.specified() {
		req, ok := b.catchUpTarget.selection(b.ChannelID)
		if !ok {
			problem(w, 400, "request", "invalid_target")
			return
		}
		if b.AllowTranscode != nil && !*b.AllowTranscode {
			declared.Client.NoVideoTranscode = true
		}
		i.startCatchUp(w, r, v, token, req, b.Client, declared.Client)
		return
	}
	var item frontend.RatingKey
	if b.TitleID != "" {
		item, e = ids.ParseRatingKeyGUID(b.TitleID)
		if e != nil {
			problem(w, 404, "not-found", "not_found")
			return
		}
		if item.Kind() == frontend.KindShow || item.Kind() == frontend.KindSeason {
			problem(w, 400, "request", "not_playable")
			return
		}
		if item.IsPluginKey() && i.isBookTitle(r, v, item) {
			problemMessage(w, 400, "request", "not_playable", "This title is a book and opens via reading rather than playback.")
			return
		}
		// Omission delegates resume to current server-owned watch state. An
		// explicit zero is an independent start-over choice and skips this read.
		if b.PositionSeconds == nil {
			states, err := i.host.Experience.UserData(r.Context(), v, []frontend.RatingKey{item})
			if err != nil {
				fail(w, err, r)
				return
			}
			pos = states[item].ViewOffset
			if pos < 0 {
				problem(w, 503, "transient", "invalid_resume_position")
				return
			}
		}
	}
	// POST /playback is Vela's start request: the viewer pressed Play.
	if item != 0 && !b.Queued {
		received, _ := r.Context().Value(requestReceivedKey{}).(time.Time)
		if !received.IsZero() {
			now := i.serverNow()
			slog.DebugContext(r.Context(), "Vela Play request ready for admission", "title_key", item,
				"request_to_handler_ms", handlerAt.Sub(received).Milliseconds(),
				"handler_to_admission_ms", now.Sub(handlerAt).Milliseconds())
		}
	}
	clientOpening := item != 0 && (b.Client.HLS || b.Client.MSE)
	plan, e := i.host.Sessions.Plan(r.Context(), frontend.PlanRequest{Protocol: "vela", Viewer: v, Device: requestDevice(r), Item: item, Channel: b.ChannelID, Multiview: mvTarget, Version: b.VersionID, Caps: declared.Client, VelaClientOpening: clientOpening, Intent: frontend.PlayIntent{StartOver: item != 0 && b.PositionSeconds != nil && *b.PositionSeconds == 0, Options: options, AudioSet: audioSet, SubtitleSet: subtitleSet, Position: pos, ExactVersion: b.VersionID != "", AllowVersionFallback: true, KeepVersion: b.VersionID != "", AllowTranscoding: b.AllowTranscode, DeclaredCaps: true, OriginalPlayback: b.Client.OriginalPlayback, Queued: b.Queued && b.TitleID != "", ViewerPlay: true, AdaptiveHLS: b.Client.Features.AdaptiveHLS}})
	if e != nil {
		e = i.host.UnreleasedPlaybackError(r.Context(), frontend.ItemRequest{Viewer: v, Device: requestDevice(r), Key: item}, i.serverNow(), e)
		if b.VersionID != "" && errors.Is(e, frontend.ErrNotFound) {
			if _, itemErr := i.host.Experience.Item(frontend.WithColdDetail(r.Context(), item), frontend.ItemRequest{Viewer: v, Device: requestDevice(r), Key: item}); itemErr == nil {
				problem(w, 400, "request", "invalid_version")
				return
			}
		}
		if b.ChannelID != "" && frontend.DiagnoseLiveTV("tune", e).Code == "live_tv_worker_unavailable" {
			i.liveTuneProblem(w, r, e)
			return
		}
		i.failFor(w, v, e, r)
		return
	}
	i.finishPlayback(w, r, v, scope, item, b, declared.Client, plan, options, subtitleSet, pos, mvTarget)
}

func (i *instance) liveTuneProblem(w http.ResponseWriter, r *http.Request, err error) {
	languages := []string{requestDevice(r).Language, r.Header.Get("Accept-Language")}
	detail := frontend.DiagnoseLiveTV("tune", err, languages...)
	if detail.UpstreamStatus >= 300 || detail.Code == "source_cooldown" {
		w.Header().Set("X-Ether-Media-Error", "channel_unavailable")
		problemMessage(w, http.StatusConflict, "source", "channel_unavailable", frontend.LiveTVChannelUnavailableMessage(languages...))
		return
	}
	w.Header().Set("X-Ether-Media-Error", detail.Code)
	problemMessage(w, http.StatusServiceUnavailable, "source", detail.Code, detail.Message)
}

func (i *instance) finishPlayback(w http.ResponseWriter, r *http.Request, v *frontend.Viewer, scope string, item frontend.RatingKey, b playbackRequest, clientCaps frontend.ClientCaps, plan frontend.PlayPlan, options frontend.DecideOptions, subtitleSet bool, pos time.Duration, mvTarget *frontend.MultiviewTarget) {
	started := time.Now()
	if plan.Estimated {
		problem(w, 502, "source", "source_unresolved")
		return
	}
	s, e := i.host.Sessions.Open(r.Context(), frontend.OpenRequest{Protocol: "vela", PlanID: plan.ID, Viewer: v, Device: requestDevice(r)})
	openedAt := time.Now()
	if e != nil {
		var capErr *frontend.ProviderConnectionCapError
		if errors.As(e, &capErr) {
			sendProviderConnectionCap(w, requestDevice(r).Language)
			return
		}
		if b.ChannelID != "" {
			var limited *frontend.IdentityRateLimitError
			if frontend.LivePINCode(e) != "" || errors.As(e, &limited) {
				i.failFor(w, v, e, r)
				return
			}
			if errors.Is(e, frontend.ErrTooManyTranscodes) || errors.Is(e, frontend.ErrTranscodeCapacity) || errors.Is(e, frontend.ErrStreamLimit) || errors.Is(e, frontend.ErrSessionBusy) {
				i.failFor(w, v, e, r)
				return
			}
			var mvErr *frontend.MultiviewError
			if mvTarget != nil && (errors.As(e, &mvErr) || errors.Is(e, frontend.ErrInvalidMultiview)) {
				i.failFor(w, v, e, r)
				return
			}
			if _, _, seconds := frontend.PlaybackPending(e, requestDevice(r).Language); seconds > 0 {
				i.failFor(w, v, e, r)
				return
			}
			i.liveTuneProblem(w, r, e)
		} else {
			i.failFor(w, v, e, r)
		}
		return
	}
	stop := func() {
		// An error after Open must release the session even if starting its
		// stream failed because the request was canceled or timed out.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
		defer cancel()
		_ = i.host.Sessions.Stop(ctx, i.access(r, v), s.ID)
	}
	if clientCaps.GuidePreview && r.Context().Err() != nil {
		stop()
		return
	}
	support.BindSession(r, s.ID)
	access := i.access(r, v)
	startupSubtitle := !b.Queued && !b.discAuthored && item != 0
	startupContext := r.Context()
	if startupSubtitle {
		requestedAt, _ := r.Context().Value(playbackRequestTimeKey{}).(time.Time)
		if requestedAt.IsZero() {
			requestedAt = started
		}
		startupContext = frontend.WithStartupTrackDeadline(startupContext, requestedAt, openedAt)
		frontend.BeginStartupSubtitle(startupContext, i.host.Sessions, access, s.ID, &plan, requestedAt, openedAt)
	}
	if b.ChannelID != "" && s.Media != nil && !s.Media.Estimated {
		plan.Media = *s.Media
	}
	audioOnly := b.ChannelID == "" && plan.Media.Video() == nil && plan.Media.HasPlayableMedia()
	format, transport, mime := playbackTransport(plan, audioOnly, b.Client, clientCaps.EffectiveAlwaysEncodeVideo())
	var fileOpening frontend.VelaOpeningDecision
	if plan.Decision.Kind == frontend.DecisionDirectPlay && plan.Decision.Reason != "original_runtime" &&
		b.ChannelID == "" && !audioOnly && plan.HLS && (b.Client.HLS || b.Client.MSE) &&
		!plan.VideoTranscodingOff && (b.AllowTranscode == nil || *b.AllowTranscode) {
		video := plan.Media.Video()
		auto := frontend.IsAutoVersionSelector(b.VersionID) && !options.QualityPinned
		tryAutoDirect := auto && b.ABR != nil && !clientCaps.EffectiveAlwaysEncodeVideo()
		webSDR4K := video != nil && b.ABR != nil && !clientCaps.EffectiveAlwaysEncodeVideo() &&
			strings.EqualFold(b.Client.Device.Platform, "web") && strings.EqualFold(plan.Media.Container, "mp4") &&
			video.Codec == "h264" && !video.DolbyVision && video.ColorTransfer != "smpte2084" && video.ColorTransfer != "arib-std-b67" &&
			frontend.ResolutionTier(video.Width, video.Height) == 2160
		if format == frontend.StreamDirect || webSDR4K || tryAutoDirect {
			fits := b.ABR == nil
			if admission, ok := i.host.Sessions.(frontend.VelaDirectOpeningAdmitter); ok {
				fits, fileOpening = admission.VelaDirectOpeningFits(r.Context(), i.access(r, v), s.ID, b.ABR)
			}
			if fits && (webSDR4K || tryAutoDirect) {
				format, transport, mime = frontend.StreamDirect, "file", sourceMIME(plan.Media.Container)
			} else if !fits {
				format, transport, mime = frontend.StreamHLS, "hls", "application/vnd.apple.mpegurl"
				if b.ABR == nil {
					b.ABR = &frontend.VelaABRHint{NetworkClass: "unmetered"}
				}
			}
		}
	}
	var abrOriginal bool
	if b.ABR != nil && format == frontend.StreamHLS && plan.Decision.Kind == frontend.DecisionDirectPlay &&
		plan.OriginalOverClientCap == nil {
		original := plan.Decision
		plan.OriginalOverClientCap, abrOriginal = &original, true
	}
	var opening frontend.VelaOpeningVariant
	var startedDecision frontend.Decision
	if format == "" {
		stop()
		problem(w, 422, "decoder", "unsupported_transport")
		return
	}
	stream := frontend.StreamRequest{
		Format: format, Position: pos, LazyStart: true, PrimeOpening: format == frontend.StreamHLS && (b.discAuthored || b.TitleID != "" && !b.Queued && !audioOnly),
		Continuous: true, AdaptiveHLS: b.Client.Features.AdaptiveHLS,
	}
	if format == frontend.StreamDirect {
		stream.VelaFileOpening = fileOpening
	}
	if b.ABR != nil && format == frontend.StreamHLS && !audioOnly {
		stream.VelaABR, stream.VelaOpening, stream.StartedDecision = b.ABR, &opening, &startedDecision
		languages := requestDevice(r).Language
		stream.VelaOpeningReason = func(reason string) string { return openingVariantReason(reason, languages) }
	}
	url, e := i.host.Sessions.StartStream(r.Context(), access, s.ID, stream)
	if e != nil {
		stop()
		i.failFor(w, v, e, r)
		return
	}
	streamReady := time.Now()
	if startedDecision.Kind != "" && (opening.Rung.ID != "" || startedDecision.ClientOpeningCopyKbps > 0 || abrOriginal && !stream.AdaptiveHLS) {
		plan.Decision = startedDecision
	}
	kind := "direct"
	if plan.Decision.Kind == frontend.DecisionRemux {
		kind = "remux"
	}
	if format == frontend.StreamHLS && plan.Decision.Kind == frontend.DecisionDirectPlay {
		kind = "remux"
	}
	if plan.Decision.Kind == frontend.DecisionTranscode {
		kind = "transcode"
	}
	original := b.ChannelID == "" && plan.Decision.Reason == "original_runtime"
	path := object{"id": "primary", "kind": kind, "transport": transport, "url": url, "mimeType": mime, "readiness": "ready", "timelineOriginSeconds": float64(0), "qualities": []object{}, "boundaries": []object{}}
	if transport == "hls" {
		path["timelineOriginSeconds"] = pos.Seconds()
	}
	if plan.ETag != "" {
		path["timelineId"] = plan.ETag
	}
	if original {
		if !audioOnly {
			if facts := originalVideo(plan.Media); facts != nil {
				path["originalVideo"] = facts
			}
		}
		path["original"], path["range"] = true, true
		if plan.Media.Size > 0 {
			path["byteLength"] = plan.Media.Size
		}
	} else if audioOnly && transport == "file" {
		if format == frontend.StreamDirect {
			path["range"] = true
			if plan.Media.Size > 0 {
				path["byteLength"] = plan.Media.Size
			}
		} else if pos == 0 && plan.Media.Duration > 0 && plan.Media.Duration <= 30*time.Minute {
			path["range"] = true
		}
	}
	setPlaybackDecisionReason(path, plan.Decision, requestDevice(r).Language)
	if plan.ETag != "" {
		path["sourceId"] = plan.ETag
	}
	_, trackChanges := i.host.Sessions.(frontend.StreamDecisionReader)
	canBurn := !audioOnly && trackChanges && plan.Transcoding && !plan.VideoTranscodingOff && plan.HLS && (b.Client.HLS || b.Client.MSE)
	if startupSubtitle {
		frontend.AddStartupSubtitle(startupContext, i.host.Sessions, access, s.ID, &plan)
	}
	selectedSubIndex := plan.SubtitleStream()
	if subtitleSet {
		selectedSubIndex = options.SubtitleStream
	}
	audio, subs, selectedAudio, selectedSub := i.playbackTracks(r.Context(), access, s.ID, plan.Media, plan.Decision, selectedSubIndex, b.Client.usesEmbeddedSubtitles(path), b.Client, canBurn)
	tracksReady := time.Now()
	p := object{"sessionId": s.ID, "revision": uint64(1), "sourceGeneration": uint64(1), "seekGeneration": uint64(1), "state": "ready", "positionSeconds": pos.Seconds(), "durationSeconds": plan.Media.Duration.Seconds(), "paths": []object{path}, "selectedPathId": "primary", "audioTracks": audio, "subtitleTracks": subs, "selectedSubtitleTrackId": selectedSub, "chapters": chapters(plan.Media), "fallback": object{"state": "unsupported"}}
	if opening.Rung.ID != "" {
		p["openingVariant"] = openingVariantWire(opening, requestDevice(r).Language)
	}
	p["audioDefaults"] = i.audioDefaults(r.Context(), v)
	logBitmapSubtitleDelivery(r.Context(), s.ID, 1, plan.Media, b.Client, path, p)
	if audioOnly {
		p["media"] = "audio"
		if q := audioQualityWire(plan.Media); q != nil {
			p["audioQuality"] = q
		}
		if i.host.Loudness != nil && s.Item != 0 {
			source := frontend.AudioSourceForMedia(plan.Media, plan.ReleaseID)
			if l, ok := i.host.Loudness.ForSource(r.Context(), s.Item, source.ID()); ok {
				p["loudness"] = loudnessWire(l)
			}
		}
	} else if b.ChannelID == "" {
		i.setVideoLoudness(p, s.Item, plan.Media, plan.Decision.AudioStream)
	}
	if plan.Media.Duration <= 0 {
		delete(p, "durationSeconds")
	}
	if selectedAudio != "" {
		p["selectedAudioTrackId"] = selectedAudio
	}
	if b.TitleID != "" {
		p["titleId"] = b.TitleID
		if !audioOnly {
			setSkipMarkers(p, i.skipMarkers(r.Context(), item, plan.Media, b.Client.Features.RecapPreviewMarkers))
		}
	} else {
		p["channelId"] = b.ChannelID
		mode := b.LiveMode
		if mode == "" {
			mode = "adaptive"
		}
		p["live"] = object{"mode": mode}
		if s.Multiview != nil {
			mvDoc := object{
				"groupId": s.Multiview.GroupID,
				"tile":    s.Multiview.Tile,
			}
			if s.Multiview.MaxHeight > 0 {
				mvDoc["maxHeight"] = s.Multiview.MaxHeight
			}
			p["multiview"] = mvDoc
		}
		delete(p, "durationSeconds")
	}
	if (original || (audioOnly && transport == "file")) && (b.Client.HLS || b.Client.MSE) && plan.HLS && (!b.Client.Features.AdaptiveHLS || audioOnly) {
		fallbackKind := "transcode"
		if plan.DirectStream {
			fallbackKind = "remux"
		}
		p["paths"] = []object{path, {"id": "fallback-hls", "kind": fallbackKind, "transport": "hls", "mimeType": "application/vnd.apple.mpegurl", "readiness": "on-demand", "sourceId": plan.ETag, "timelineId": plan.ETag, "qualities": []object{}, "boundaries": []object{}}}
	}
	if b.TitleID != "" && !original {
		if choice := originalChoicePath(plan, audioOnly, b.Client); choice != nil {
			if abrOriginal {
				delete(choice, "exceedsClientCap")
			}
			p["paths"] = append(p["paths"].([]object), choice)
		}
		if plan.Decision.ClientOpeningCopyKbps > 0 && transport == "hls" {
			p["paths"] = append(p["paths"].([]object), openingCopyPath(plan))
		}
	}
	dev := requestDevice(r)
	mvGroup := ""
	mvTile := 0
	if s.Multiview != nil {
		mvGroup = s.Multiview.GroupID
		mvTile = s.Multiview.Tile
	}
	ps := &playSession{id: s.ID, item: item, titleID: b.TitleID, channelID: b.ChannelID, client: b.Client, declaredCaps: clientCaps, active: planActiveVersion(plan, b.Client, b.AllowTranscode), scope: scope, canBurn: canBurn, canHandoff: plan.Transcoding && !plan.VideoTranscodingOff, media: plan.Media, mse: b.Client.MSE, viewer: v.ID, device: dev.ID, accessViewer: v, accessDevice: dev, plan: p, source: 1, seek: 1, revision: 1, cursor: 1, signal: make(chan struct{}), position: pos, multiviewGroup: mvGroup, multiviewTile: mvTile}
	if _, ok := i.host.Sessions.(frontend.VelaPublishedOutput); ok && b.ChannelID == "" {
		p["publishedSeek"] = true
	}
	ps.setSubtitleSelection(selectedSubIndex, selectedSub)
	if b.ChannelID != "" && i.host.LiveEventLink != nil {
		if progKey, ref, err := i.host.LiveEventLink.LiveEventForChannel(r.Context(), v, b.ChannelID); err == nil {
			ps.liveProgrammeKey = progKey
			ps.liveEvent = cloneLiveEventRef(ref)
			if ref != nil {
				p["liveEvent"] = liveEventObject(ref)
			}
		}
	}
	ps.noteActivity()

	if !plan.SourceChosenAt.IsZero() {
		ps.preparation = append(ps.preparation, frontend.HLSPreparationEvent{Stage: "source-chosen", At: plan.SourceChosenAt})
	}
	if !plan.DecisionAt.IsZero() {
		ps.preparation = append(ps.preparation, frontend.HLSPreparationEvent{Stage: "decision", At: plan.DecisionAt})
	}
	if transport == "hls" {
		i.refreshTrackDelivery(r.Context(), i.access(r, v), s.ID, ps)
	}
	i.offerAdaptive(r.Context(), i.access(r, v), ps, format == frontend.StreamDirect, plan.HLS)
	i.addQualityPaths(r.Context(), i.access(r, v), s.ID, ps)
	i.refreshOutput(r.Context(), s.ID, ps)
	outputReady := time.Now()
	ps.updateServerHandoff()
	if b.ChannelID != "" {
		alignUnobservedLivePosition(ps)
	}
	versionStarted := time.Now()
	deferVersions := !b.discAuthored && b.TitleID != ""
	if b.TitleID != "" {
		if b.discAuthored || deferVersions {
			ps.versionsDeferred = deferVersions
			// Publish the playlist without waiting to rank and issue handles
			// for every alternative. Session updates carry the complete menu.
			if deferVersions {
				i.attachActivePlaybackVersion(r.Context(), v, dev, item, clientCaps, ps.active, p)
			}
			if reason := autoSelectionReason(ps.active.autoReason, dev.Language); reason != nil {
				p["autoSelectionReason"] = reason
			}
			ps.versionsCold = i.versionsAvailable()
			playing := ps.active.variant()
			setPlanStereo(p, versionStereo(quality.StereoLayout(playing.Release, playing.Info)))
		} else {
			ps.versionsCold, ps.versionSources = i.attachPlaybackVersions(r.Context(), v, dev, item, clientCaps, ps.active, p)
		}
	}
	versionReady := time.Now()
	i.refreshInitialTrickplay(r.Context(), i.access(r, v), s.ID, ps)
	ps.updatePlaybackSource()
	if clientCaps.GuidePreview && r.Context().Err() != nil {
		stop()
		return
	}
	i.carryStalls(ps, time.Now())
	i.registerPlaySession(ps)
	send(w, 200, p)
	projectedAt := time.Now()
	i.watchSession(v, dev, s.ID, scope, ps)
	if deferVersions {
		i.refreshColdVersions(r.Context(), v, dev, ps)
	}
	if b.discAuthored {
		slog.InfoContext(r.Context(), "Vela authored playback plan projected", "session", s.ID,
			"open", openedAt.Sub(started), "stream", streamReady.Sub(openedAt), "tracks", tracksReady.Sub(streamReady),
			"output", outputReady.Sub(tracksReady), "finalize", projectedAt.Sub(outputReady), "watch", time.Since(projectedAt))
	} else {
		slog.DebugContext(r.Context(), "Vela playback plan projected", "session", s.ID,
			"open", openedAt.Sub(started), "stream", streamReady.Sub(openedAt), "tracks", tracksReady.Sub(streamReady),
			"output", outputReady.Sub(tracksReady), "versions", versionReady.Sub(versionStarted),
			"finalize", projectedAt.Sub(versionReady), "watch", time.Since(projectedAt))
	}
}

func (i *instance) registerPlaySession(ps *playSession) {
	ps.lastPlanEvent = time.Now()
	i.mu.Lock()
	for id, old := range i.sessions {
		old.mu.Lock()
		expired := !old.ended.IsZero() && time.Since(old.ended) > 10*time.Minute
		if expired {
			old.clearDisconnectTimerLocked()
		}
		old.mu.Unlock()
		if expired {
			delete(i.sessions, id)
		}
	}
	if i.sessions == nil {
		i.sessions = make(map[string]*playSession)
	}
	i.sessions[ps.id] = ps
	i.mu.Unlock()
}

func (i *instance) session(w http.ResponseWriter, r *http.Request) (*frontend.Viewer, *playSession) {
	v, token, e := i.viewer(r)
	if e != nil {
		fail(w, e, r)
		return nil, nil
	}
	dev := requestDevice(r)
	scope, e := i.grantScope(r.Context(), token, dev)
	if e != nil {
		fail(w, e, r)
		return nil, nil
	}
	id := r.PathValue("id")
	i.mu.Lock()
	s := i.sessions[id]
	if s != nil {
		s.mu.Lock()
		now := time.Now()
		expired := (!s.ended.IsZero() && now.Sub(s.ended) >= 10*time.Minute) || (!s.previewExpires.IsZero() && !s.previewExpires.After(now))
		remove := expired
		if s.plan["purpose"] == "preview" {
			remove = !now.Before(s.previewRouteExpiryLocked())
		}
		if remove {
			s.clearDisconnectTimerLocked()
		}
		s.mu.Unlock()
		if remove {
			delete(i.sessions, id)
		}
		if expired || remove {
			s = nil
		}
	}
	i.mu.Unlock()
	if s == nil || s.viewer != v.ID || s.device != dev.ID || s.scope != scope {
		problem(w, 404, "not-found", "session_not_found")
		return nil, nil
	}
	support.BindSession(r, id)
	s.noteActivity()
	s.mu.Lock()
	if s.id == "" {
		s.id = id
	}
	s.accessViewer = v
	s.accessDevice = dev
	s.mu.Unlock()
	return v, s
}
func (s *playSession) snapshot() object {
	out := object{"cursor": strconv.FormatUint(s.cursor, 10), "revision": s.revision, "plan": s.plan, "publishedRanges": s.snapshotPublishedRanges(), "lastObservationSequence": s.sequence, "diagnostics": object{"encoder": s.diagnostics, "media": s.observedRecords, "history": s.diagnosticHistory, "clientErrors": s.clientErrors}}
	if s.channelID != "" {
		out["liveEvent"] = liveEventObject(s.liveEvent)
	}
	return out
}
func (s *playSession) revisePlan() {
	s.updateServerHandoff()
	s.updatePlaybackSource()
	s.revision++
	s.plan["revision"] = s.revision
	s.plan["sourceGeneration"] = s.source
	s.plan["seekGeneration"] = s.seek
	s.plan["positionSeconds"] = s.position.Seconds()
	s.updateBehindLive()
}

func (s *playSession) updatePlaybackSource() {
	if s.active.sourceOrigin != "" {
		s.plan["sourceOrigin"] = s.active.sourceOrigin
	} else {
		delete(s.plan, "sourceOrigin")
	}
	paths, _ := s.plan["paths"].([]object)
	for _, path := range paths {
		if path["id"] == s.plan["selectedPathId"] && s.active.releaseName != "" {
			path["releaseName"] = s.active.releaseName
		} else {
			delete(path, "releaseName")
		}
	}
}

func (s *playSession) publish(kind string) {
	s.revisePlan()
	s.publishPlanState(kind)
}

func (s *playSession) publishPlanState(kind string) {
	s.cursor++
	if kind == "plan" {
		s.lastPlanEvent = time.Now()
		if s.trickplayCurrent != s.trickplayPublished {
			s.trickplayPublished = s.trickplayCurrent
			s.trickplayLastPublish = s.lastPlanEvent
		}
	}
	b, _ := json.Marshal(s.plan)
	var p object
	_ = json.Unmarshal(b, &p)
	event := object{"type": kind, "cursor": strconv.FormatUint(s.cursor, 10), "revision": s.revision, "sessionId": s.plan["sessionId"]}
	if kind == "ended" {
		event["reason"] = "stopped"
		if s.endReason != "" {
			event["reason"] = s.endReason
		}
	} else {
		event["plan"] = p
	}
	s.appendEvent(event)
}

func (s *playSession) appendEvent(event object) {
	s.events = append(s.events, event)
	if len(s.events) > 64 {
		s.events = s.events[len(s.events)-64:]
	}
	close(s.signal)
	s.signal = make(chan struct{})
}
func (i *instance) snapshot(w http.ResponseWriter, r *http.Request) {
	v, s := i.session(w, r)
	if s == nil {
		return
	}
	i.pollOriginalRecovery(r.Context(), v, requestDevice(r), r.PathValue("id"), s)
	i.refreshColdVersions(r.Context(), v, requestDevice(r), s)
	i.pollPlayingRelease(r.Context(), v, requestDevice(r), r.PathValue("id"), s)
	i.refreshVersionHealth(s)
	i.refreshSessionLiveEvent(r.Context(), v, s)
	i.refreshSessionTrickplay(r.Context(), i.access(r, v), r.PathValue("id"), s)
	s.mu.Lock()
	defer s.mu.Unlock()
	i.refreshPublishedCoverage(r.Context(), i.access(r, v), s)
	send(w, 200, s.snapshot())
}

const versionProjectionBudget = 15 * time.Second

// refreshColdVersions builds a deferred or incomplete menu from known
// releases. A snapshot can retry if the background read didn't finish.
func (i *instance) refreshColdVersions(ctx context.Context, v *frontend.Viewer, dev frontend.Device, s *playSession) {
	s.mu.Lock()
	if !s.versionsCold || s.versionRefresh || s.item == 0 || v == nil || s.commandActive || !s.ended.IsZero() {
		s.mu.Unlock()
		return
	}
	item, caps, active, source, background := s.item, s.declaredCaps, s.active, s.source, s.versionsDeferred
	s.versionRefresh = true
	s.mu.Unlock()

	project := func(ctx context.Context) {
		started := time.Now()
		versionPlan := object{}
		stillCold, sources := i.attachPlaybackVersions(ctx, v, dev, item, caps, active, versionPlan)
		slog.DebugContext(ctx, "Vela session versions projected", "session", s.id, "duration", time.Since(started), "err", ctx.Err())
		s.mu.Lock()
		defer s.mu.Unlock()
		s.versionRefresh = false
		if _, ok := versionPlan["versions"]; !ok || ctx.Err() != nil {
			return
		}
		if !s.versionsCold || s.commandActive || !s.ended.IsZero() || s.source != source || s.active.release.ID != active.release.ID || s.active.handle != active.handle {
			return // a command or failover superseded this read
		}
		changed := false
		for _, key := range versionPlanFields {
			if !reflect.DeepEqual(s.plan[key], versionPlan[key]) {
				changed = true
				break
			}
		}
		if changed {
			applyVersionPlan(s.plan, versionPlan)
			s.publish("plan")
		}
		s.versionsCold, s.versionSources = stillCold, sources
	}
	if background {
		go func() {
			ctx, cancel := context.WithTimeout(i.ctx, versionProjectionBudget)
			defer cancel()
			project(ctx)
		}()
		return
	}
	project(ctx)
}
func stale(w http.ResponseWriter, s *playSession, source, seek uint64) bool {
	if source == s.source && seek == s.seek {
		return false
	}
	send(w, 409, object{"error": object{"class": "conflict", "code": "stale_generation", "message": "stale generation", "retry": object{"allowed": false}, "currentGenerations": object{"sourceGeneration": s.source, "seekGeneration": s.seek}}})
	return true
}
func (i *instance) command(w http.ResponseWriter, r *http.Request) {
	v, s := i.session(w, r)
	if s == nil {
		return
	}
	var b struct {
		Kind, PathID, AudioTrackID       string
		VersionID                        string
		MaxBitrate                       *int
		MaxHeight                        *int
		AtSeconds                        *float64
		SubtitleTrackID                  json.RawMessage
		BurnImageSubtitles               bool
		PositionSeconds                  *float64
		ReusePublishedOutput             json.RawMessage
		SourceGeneration, SeekGeneration *uint64
	}
	if body(r, &b) != nil {
		problem(w, 400, "request", "invalid_request")
		return
	}
	if b.Kind == "version" {
		// Leave room inside Vela's 8 s deadline to send a retry response.
		ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
		defer cancel()
		r = r.WithContext(ctx)
		if !s.commandMu.TryLock() {
			i.failFor(w, v, &frontend.SessionBusyError{RetryAfter: time.Second}, r)
			return
		}
	} else {
		s.commandMu.Lock()
	}
	defer s.commandMu.Unlock()
	if b.ReusePublishedOutput != nil {
		if b.Kind != "seek" {
			problem(w, 400, "request", "invalid_request")
			return
		}
		position := b.PositionSeconds
		if b.AtSeconds != nil {
			position = b.AtSeconds
		}
		i.seekPublishedOutput(w, r, v, s, position, b.SourceGeneration, b.SeekGeneration, b.ReusePublishedOutput)
		return
	}
	i.pollOriginalRecovery(r.Context(), v, requestDevice(r), r.PathValue("id"), s)
	s.mu.Lock()
	s.commandActive = true
	defer func() { s.commandActive = false; s.mu.Unlock() }()
	var srcGen, seekGen uint64
	if b.SourceGeneration != nil {
		srcGen = *b.SourceGeneration
	}
	if b.SeekGeneration != nil {
		seekGen = *b.SeekGeneration
	}
	if !(b.Kind == "replan" && b.SourceGeneration == nil && b.SeekGeneration == nil) {
		if stale(w, s, srcGen, seekGen) {
			return
		}
	}
	if !s.ended.IsZero() {
		problem(w, 409, "conflict", "session_ended")
		return
	}
	if s.plan["purpose"] == "preview" && b.Kind != "stop" {
		problem(w, 400, "request", "preview_command_unsupported")
		return
	}
	position := b.PositionSeconds
	if b.AtSeconds != nil {
		position = b.AtSeconds
	}
	if _, live := s.plan["live"]; live && (s.archive == nil || s.archive.info.ChannelID == "") {
		switch b.Kind {
		case "pause", "resume", "seek", "goLive":
			i.commandLive(w, r, v, s, b.Kind, position)
			return
		}
	}
	if s.archive != nil {
		i.catchUpCommand(w, r, v, s, b.Kind, position)
		return
	}
	if b.Kind == "goLive" {
		problem(w, 400, "request", "invalid_command")
		return
	}
	id := r.PathValue("id")
	if _, extra := s.plan["extraId"]; extra {
		if b.Kind != "stop" && b.Kind != "seek" && b.Kind != "pause" && b.Kind != "resume" {
			problem(w, 400, "request", "extra_command_unsupported")
			return
		}
	}
	var finishHLSHandover func()
	defer func() {
		if finishHLSHandover != nil {
			finishHLSHandover()
		}
	}()
	switch b.Kind {
	case "stop":
		s.stopping = true
		defer func() { s.stopping = false }()
		var e error
		if !s.stopPort(w, func() { e = i.host.Sessions.Stop(r.Context(), i.access(r, v), id) }) {
			return
		}
		if e != nil {
			fail(w, e, r)
			return
		}
		s.ended = time.Now()
		s.clearDisconnectTimerLocked()
		s.plan["state"] = "ended"
	case "prepare-fallback":
		if b.MaxBitrate == nil || *b.MaxBitrate <= 0 {
			problem(w, 400, "request", "invalid_bitrate")
			return
		}
		if !i.prepareFallback(w, r, v, s, id, *b.MaxBitrate) {
			return
		}
	case "switch":
		pos := s.position
		if b.MaxBitrate != nil && b.PathID != "" {
			problem(w, 400, "request", "invalid_request")
			return
		}
		ok := true
		if b.PositionSeconds != nil {
			pos, ok = seconds(*b.PositionSeconds)
		}
		if b.AtSeconds != nil {
			pos, ok = seconds(*b.AtSeconds)
		}
		if !ok {
			problem(w, 400, "request", "invalid_position")
			return
		}
		pathID := b.PathID
		adaptiveCap := 0
		if b.MaxBitrate != nil {
			if *b.MaxBitrate <= 0 {
				problem(w, 400, "request", "invalid_bitrate")
				return
			}
			fallback, _ := s.plan["fallback"].(object)
			preparedCopyFallback := fallback["state"] == "ready" && s.playsLocalVideoCopy()
			if s.client.Features.AdaptiveHLS && s.channelID == "" && s.media.Video() != nil && !preparedCopyFallback {
				adaptiveCap = *b.MaxBitrate
				pathID = adaptivePathID
			} else {
				rung, ok := i.selectQualityRung(w, r, v, s, id, *b.MaxBitrate)
				if !ok {
					return
				}
				pathID = "quality-" + rung.ID
			}
		}
		paths := s.plan["paths"].([]object)
		var path object
		for _, candidate := range paths {
			if candidate["id"] == pathID {
				path = candidate
				break
			}
		}
		if path == nil {
			if pathID != adaptivePathID || (adaptiveCap == 0 && !s.adaptiveOfferOmitted) {
				problem(w, 400, "request", "invalid_path")
				return
			}
			// Add the path to the plan only after the stream starts.
			path = newAdaptivePath(paths[0], adaptivePathID)
		}
		if b.MaxBitrate == nil {
			adaptiveCap = s.restartAdaptiveCap(path)
		}
		if rung := s.rungFor(path); rung != "" && b.MaxBitrate == nil {
			allowed := false
			if !s.port(w, func() { allowed = i.qualityAllowed(r.Context(), i.access(r, v), id, rung) }) {
				return
			}
			if !allowed {
				problem(w, 403, "policy", "quality_unavailable")
				return
			}
		}
		if ok, err := i.switchPlaybackPath(w, r, v, s, path, pos, adaptiveCap, false, false, nil); !ok {
			if err != nil {
				i.failFor(w, v, err, r)
			}
			return
		}
	case "seek":
		var pos time.Duration
		ok := true
		if b.PositionSeconds != nil {
			pos, ok = seconds(*b.PositionSeconds)
		}
		if b.AtSeconds != nil {
			pos, ok = seconds(*b.AtSeconds)
		}
		if !ok {
			problem(w, 400, "request", "invalid_position")
			return
		}
		if _, extra := s.plan["extraId"]; extra {
			var e error
			if !s.port(w, func() {
				e = i.host.Sessions.Report(r.Context(), i.access(r, v), id, frontend.Timeline{Position: pos, State: "playing", UserAction: true})
			}) {
				return
			}
			if e != nil {
				fail(w, e, r)
				return
			}
			s.position = pos
			s.seek++
			break
		}
		paths := s.plan["paths"].([]object)
		path := selectedPlaybackPath(s.plan, paths)
		if path["transport"] == "hls" {
			duration := s.media.Duration
			if duration > time.Millisecond && pos >= duration-time.Millisecond && pos-duration <= time.Millisecond && !s.media.Estimated &&
				s.titleID != "" && s.media.Video() != nil && !strings.HasPrefix(s.active.release.ID, "disc:") {
				// End targets the duration itself. A restarted HLS stream has
				// no playable frame beyond that position for the client to land on.
				// Allow for rounding when the client sums playlist durations.
				s.stopping = true
				defer func() { s.stopping = false }()
				var err error
				if !s.stopPort(w, func() {
					access := i.access(r, v)
					err = i.host.Sessions.Report(r.Context(), access, id, frontend.Timeline{Position: duration, Duration: duration, State: "ended", UserAction: true})
					if err == nil {
						err = i.host.Sessions.Stop(r.Context(), access, id)
					}
				}) {
					return
				}
				if err != nil {
					fail(w, err, r)
					return
				}
				s.seek++
				s.position = duration
				s.ended = time.Now()
				s.clearDisconnectTimerLocked()
				s.plan["state"] = "ended"
				// Send the full plan so event-only clients see the new position
				// and seek generation along with the terminal state.
				s.publish("plan")
				send(w, 200, s.plan)
				return
			}
			var url string
			var e error
			cap := s.restartAdaptiveCap(path)
			if !s.port(w, func() {
				copyVideo := path["id"] == openingCopyPathID
				url, e = i.host.Sessions.StartStream(r.Context(), i.access(r, v), id, frontend.StreamRequest{Format: frontend.StreamHLS, Position: pos, LazyStart: true, Continuous: true, AdaptiveHLS: !copyVideo && s.client.Features.AdaptiveHLS && s.rungFor(path) == "", AdaptiveMaxBitrate: cap, KeepAdaptiveRendition: true, FixedQualityRung: s.rungFor(path), RestoreVideoCopy: copyVideo, FinishHLSHandover: &finishHLSHandover})
			}) {
				return
			}
			if e != nil {
				i.failFor(w, v, e, r)
				return
			}
			if rung := s.rungFor(path); rung != "" {
				url = fixedQualityURL(url, rung)
			}
			path["url"] = url
			path["timelineOriginSeconds"] = pos.Seconds()
		}
		s.invalidatePrepared(path)
		s.retainDiagnostics()
		s.seek++
		s.position = pos
		if !s.portSnapshot(w, func(copy *playSession) { i.refreshRestartedOutput(r.Context(), i.access(r, v), id, copy) }) {
			return
		}

	case "tracks":
		if _, ok := i.host.Sessions.(frontend.StreamDecisionReader); !ok {
			i.unavailable(w, r)
			return
		}
		if _, live := s.plan["live"]; live {
			i.unavailable(w, r)
			return
		}
		var audio, sub *int
		if b.AudioTrackID != "" {
			n, ok := offeredTrack(s.plan, "audioTracks", b.AudioTrackID)
			if !ok {
				problem(w, 400, "request", "invalid_audio_track")
				return
			}
			audio = &n
		}
		var subID any = s.plan["selectedSubtitleTrackId"]
		localSubtitle := false
		externalImage := false
		externalText := false
		burnImage := true
		if len(b.SubtitleTrackID) > 0 {
			n := -1
			if string(b.SubtitleTrackID) != "null" {
				var track string
				if json.Unmarshal(b.SubtitleTrackID, &track) != nil {
					problem(w, 400, "request", "invalid_subtitle_track")
					return
				}
				var ok bool
				n, ok = offeredTrack(s.plan, "subtitleTracks", track)
				if !ok {
					problem(w, 400, "request", "invalid_subtitle_track")
					return
				}
				subID = track
				delivery := subtitleDelivery(s.plan, track)
				localSubtitle = delivery["kind"] == "embedded"
				externalImage = delivery["kind"] == "external" && (delivery["format"] == "pgs" || delivery["format"] == "vobsub")
				externalText = s.fullTextSidecar(n, delivery)
				if b.BurnImageSubtitles && (!s.canBurn || (!externalImage && delivery["kind"] != "burn-in")) {
					problem(w, 400, "request", "invalid_subtitle_track")
					return
				}
				burnImage = b.BurnImageSubtitles || (!externalImage && delivery["canRenderExternally"] != true)
				if b.BurnImageSubtitles {
					localSubtitle, externalImage = false, false
				}
			} else {
				subID = nil
				localSubtitle = true
				burnImage = false
			}
			sub = &n
		}
		if (audio == nil && sub == nil) || (b.BurnImageSubtitles && (sub == nil || *sub < 0)) {
			problem(w, 400, "request", "invalid_request")
			return
		}
		currentPath := selectedPlaybackPath(s.plan, s.plan["paths"].([]object))
		previousID, _ := s.plan["selectedSubtitleTrackId"].(string)
		previousDelivery := subtitleDelivery(s.plan, previousID)
		previousBitmap := previousDelivery["format"] == "pgs" || previousDelivery["format"] == "vobsub"
		previousSidecar := s.fullTextSidecar(s.desiredSubtitleIndex(), previousDelivery)
		turningOff := sub != nil && *sub < 0
		sidecarOnly := previousDelivery["kind"] != "burn-in" && (externalImage || externalText || (turningOff && (previousBitmap || previousSidecar || previousID == "")))
		if audio == nil && (sidecarOnly || (localSubtitle && s.client.usesEmbeddedSubtitles(currentPath))) {
			if s.desiredSubtitleIndex() != *sub {
				s.setSubtitleSelection(*sub, subID)
				// Fence observations from before the track change without
				// replacing the original file or restarting its delivery.
				s.seek++
			}
			break
		}
		desired := s.desiredSubtitleIndex()
		if sub != nil {
			desired = *sub
		}
		position := s.position
		var url string
		var err error
		cap := s.restartAdaptiveCap(currentPath)
		if sub == nil {
			sub = s.selectedEmbeddedImageSubtitle(currentPath)
		}
		if !s.port(w, func() {
			url, err = i.host.Sessions.StartStream(r.Context(), i.access(r, v), id, frontend.StreamRequest{
				Format: frontend.StreamHLS, Position: position, LazyStart: true, Continuous: true,
				AdaptiveHLS: s.client.Features.AdaptiveHLS && s.rungFor(currentPath) == "", AdaptiveMaxBitrate: cap,
				FixedQualityRung: s.rungFor(currentPath), AudioStream: audio, SubtitleStream: sub, BurnImageSubtitles: burnImage, PrimeAdaptiveBurnIn: true, KeepAdaptiveRendition: true,
			})
		}) {
			return
		}
		if err != nil {
			i.failFor(w, v, err, r)
			return
		}
		paths := s.plan["paths"].([]object)
		path := selectedPlaybackPath(s.plan, paths)
		if path["original"] == true || path["id"] == "original" {
			// This change needs server processing. Keep the original as
			// a fallback and move playback to its HLS path.
			if s.adaptiveOfferOmitted {
				adaptivePath(s.plan, adaptivePathID)
				paths = s.plan["paths"].([]object)
			}
			for _, candidate := range paths {
				if candidate["id"] == "fallback-hls" || candidate["id"] == adaptivePathID || (candidate["id"] == "primary" && candidate["transport"] == "hls") {
					delete(path, "url")
					path["readiness"] = "on-demand"
					path = candidate
					s.plan["selectedPathId"] = path["id"]
					break
				}
			}
		}
		path["readiness"] = "ready"
		delete(path, "original")
		delete(path, "range")
		delete(path, "originalVideo")
		delete(path, "byteLength")
		if rung := s.rungFor(path); rung != "" {
			url = fixedQualityURL(url, rung)
		}
		path["url"], path["transport"], path["mimeType"] = url, "hls", "application/vnd.apple.mpegurl"
		path["qualities"] = []object{}
		path["timelineOriginSeconds"] = s.position.Seconds()
		if reader, ok := i.host.Sessions.(frontend.StreamDecisionReader); ok {
			var d frontend.Decision
			var e error
			if !s.port(w, func() { d, e = reader.StreamDecision(r.Context(), i.access(r, v), id) }) {
				return
			}
			if e == nil {
				kind := "remux"
				// A quality rung is always re-encoded, whatever the
				// session's main decision is.
				if d.Kind == frontend.DecisionTranscode || s.rungFor(path) != "" {
					kind = "transcode"
				}
				path["kind"] = kind
				setPlaybackDecisionReason(path, d, s.accessDevice.Language)
				if len(s.media.Streams) > 0 {
					var audioTracks, subtitleTracks []object
					media, client, burn := s.media, s.client, s.canBurn
					if !s.port(w, func() {
						audioTracks, subtitleTracks, _, subID = i.playbackTracks(r.Context(), i.access(r, v), id, media, d, desired, false, client, burn)
					}) {
						return
					}
					s.plan["audioTracks"], s.plan["subtitleTracks"] = audioTracks, subtitleTracks
				}
			}
		}
		if audio != nil {
			s.plan["selectedAudioTrackId"] = b.AudioTrackID
			i.setVideoLoudness(s.plan, s.item, s.media, *audio)
		}
		s.setSubtitleSelection(desired, subID)
		s.invalidatePrepared(path)
		if path["id"] != adaptivePathID && !i.recheckAdaptiveOffer(w, r, v, s, id) {
			return
		}
		s.retainDiagnostics()
		s.source++
		s.seek++
		s.resetTrickplayForSourceLocked()
		s.preparation = []frontend.HLSPreparationEvent{{Stage: "decision", At: time.Now().UTC()}}
		if !s.portSnapshot(w, func(copy *playSession) { i.refreshRestartedOutput(r.Context(), i.access(r, v), id, copy) }) {
			return
		}
	case "version":
		switcher, canSwitch := i.host.Sessions.(frontend.VersionSwitcher)
		if !canSwitch || !i.versionsAvailable() {
			i.unavailable(w, r)
			return
		}
		if _, live := s.plan["live"]; live {
			i.unavailable(w, r)
			return
		}
		if b.VersionID == "" {
			problem(w, 400, "request", "invalid_version")
			return
		}
		pos := s.position
		ok := true
		if b.PositionSeconds != nil {
			pos, ok = seconds(*b.PositionSeconds)
		}
		if b.AtSeconds != nil {
			pos, ok = seconds(*b.AtSeconds)
		}
		if !ok {
			problem(w, 400, "request", "invalid_position")
			return
		}
		var plan frontend.PlayPlan
		var err error
		if !s.port(w, func() {
			plan, err = switcher.SwitchVersion(r.Context(), i.access(r, v), id, b.VersionID, pos)
		}) {
			return
		}
		if err != nil {
			i.refreshVersionHealthLocked(s)
			switch {
			case errors.Is(err, frontend.ErrPreparing), errors.Is(err, frontend.ErrPrepareSlow):
				versionPreparing(w, err, requestDevice(r).Language)
			case errors.Is(err, frontend.ErrNotFound):
				problem(w, 400, "request", "invalid_version")
			default:
				i.failFor(w, v, err, r)
			}
			return
		}
		if plan.DeliveryUnchanged {
			s.active.handle, s.active.autoReason = plan.VersionHandle, plan.AutoSelectionReason
			s.active.releaseName, s.active.sourceOrigin = plan.ReleaseName, plan.SourceOrigin
			if i.refreshSwitchVersions(w, r, v, s) {
				s.publish("plan")
				send(w, 200, s.plan)
			}
			return
		}
		audioOnly := plan.Media.Video() == nil && plan.Media.HasPlayableMedia()
		format, transport, mime := playbackTransport(plan, audioOnly, s.client, s.declaredCaps.EffectiveAlwaysEncodeVideo())
		if format == "" {
			problem(w, 422, "decoder", "unsupported_transport")
			return
		}
		var url string
		if !s.port(w, func() {
			url, err = i.host.Sessions.StartStream(r.Context(), i.access(r, v), id, frontend.StreamRequest{
				Format: format, Position: pos, LazyStart: true, Continuous: true,
				AdaptiveHLS: s.client.Features.AdaptiveHLS, NoEncoderWait: true,
			})
		}) {
			return
		}
		if err != nil {
			i.failFor(w, v, err, r)
			return
		}
		kind := "direct"
		if plan.Decision.Kind == frontend.DecisionRemux {
			kind = "remux"
		}
		if format == frontend.StreamHLS && plan.Decision.Kind == frontend.DecisionDirectPlay {
			kind = "remux"
		}
		if plan.Decision.Kind == frontend.DecisionTranscode {
			kind = "transcode"
		}
		original := plan.Decision.Reason == "original_runtime"
		path := object{"id": "primary", "kind": kind, "transport": transport, "url": url, "mimeType": mime, "readiness": "ready", "timelineOriginSeconds": float64(0), "qualities": []object{}, "boundaries": []object{}}
		if transport == "hls" {
			path["timelineOriginSeconds"] = pos.Seconds()
		}
		if plan.ETag != "" {
			path["timelineId"] = plan.ETag
			path["sourceId"] = plan.ETag
		}
		if original {
			if facts := originalVideo(plan.Media); facts != nil {
				path["originalVideo"] = facts
			}
			path["original"], path["range"] = true, true
			if plan.Media.Size > 0 {
				path["byteLength"] = plan.Media.Size
			}
		}
		setPlaybackDecisionReason(path, plan.Decision, s.accessDevice.Language)
		paths := []object{path}
		if original && (s.client.HLS || s.client.MSE) && plan.HLS && !s.client.Features.AdaptiveHLS {
			fallbackKind := "transcode"
			if plan.DirectStream {
				fallbackKind = "remux"
			}
			paths = append(paths, object{"id": "fallback-hls", "kind": fallbackKind, "transport": "hls", "mimeType": "application/vnd.apple.mpegurl", "readiness": "on-demand", "sourceId": plan.ETag, "timelineId": plan.ETag, "qualities": []object{}, "boundaries": []object{}})
		}
		if !original {
			if choice := originalChoicePath(plan, audioOnly, s.client); choice != nil {
				paths = append(paths, choice)
			}
		}
		_, trackChanges := i.host.Sessions.(frontend.StreamDecisionReader)
		canBurn := !audioOnly && trackChanges && plan.Transcoding && !plan.VideoTranscodingOff && plan.HLS && (s.client.HLS || s.client.MSE)
		client := s.client
		var audioTracks, subtitleTracks []object
		var selectedAudio string
		var selectedSub any
		var markers []object
		markerItem := s.item
		if !s.port(w, func() {
			audioTracks, subtitleTracks, selectedAudio, selectedSub = i.playbackTracks(r.Context(), i.access(r, v), id, plan.Media, plan.Decision, plan.SubtitleStream(), client.usesEmbeddedSubtitles(path), client, canBurn)
			if !audioOnly {
				markers = i.skipMarkers(r.Context(), markerItem, plan.Media, s.client.Features.RecapPreviewMarkers)
			}
		}) {
			return
		}
		s.media = plan.Media
		s.canBurn = canBurn
		s.qualityRungs = nil
		active := planActiveVersion(plan, s.client, nil)
		active.intent = s.active.intent
		s.active = active
		delete(s.plan, "sourceFailure")
		delete(s.plan, "replacementSourceId")
		s.plan["paths"] = paths
		delete(s.plan, "serverHandoff")
		s.plan["selectedPathId"] = "primary"
		s.plan["audioTracks"] = audioTracks
		s.plan["subtitleTracks"] = subtitleTracks
		if selectedAudio != "" {
			s.plan["selectedAudioTrackId"] = selectedAudio
		} else {
			delete(s.plan, "selectedAudioTrackId")
		}
		i.setVideoLoudness(s.plan, s.item, plan.Media, plan.Decision.AudioStream)
		s.setSubtitleSelection(plan.SubtitleStream(), selectedSub)
		s.plan["chapters"] = chapters(plan.Media)
		setSkipMarkers(s.plan, markers)
		s.plan["fallback"] = object{"state": "unsupported"}
		delete(s.plan, "qualityLimitations")
		if plan.Media.Duration > 0 {
			s.plan["durationSeconds"] = plan.Media.Duration.Seconds()
		} else {
			delete(s.plan, "durationSeconds")
		}
		s.position = pos
		s.retainDiagnostics()
		s.source++
		s.seek++
		s.resetTrickplayForSourceLocked()
		s.preparation = nil
		if !plan.SourceChosenAt.IsZero() {
			s.preparation = append(s.preparation, frontend.HLSPreparationEvent{Stage: "source-chosen", At: plan.SourceChosenAt})
		}
		if !plan.DecisionAt.IsZero() {
			s.preparation = append(s.preparation, frontend.HLSPreparationEvent{Stage: "decision", At: plan.DecisionAt})
		}
		if transport == "hls" {
			if !s.portSnapshot(w, func(copy *playSession) { i.refreshTrackDelivery(r.Context(), i.access(r, v), id, copy) }) {
				return
			}
		}
		qSnap := s.outputSnapshot()
		qSnap.id = id
		if !s.port(w, func() {
			i.offerAdaptive(r.Context(), i.access(r, v), qSnap, format == frontend.StreamDirect, plan.HLS)
			i.addQualityPaths(r.Context(), i.access(r, v), id, qSnap)
		}) {
			return
		}
		s.qualityRungs = qSnap.qualityRungs
		s.adaptiveUnavailable, s.adaptiveOffered, s.adaptiveOfferOmitted = qSnap.adaptiveUnavailable, qSnap.adaptiveOffered, qSnap.adaptiveOfferOmitted
		s.canHandoff = plan.Transcoding && !plan.VideoTranscodingOff
		s.plan["paths"] = qSnap.plan["paths"]
		if fb, ok := qSnap.plan["fallback"]; ok {
			s.plan["fallback"] = fb
		}
		if limits, ok := qSnap.plan["qualityLimitations"]; ok {
			s.plan["qualityLimitations"] = limits
		}
		if !s.portSnapshot(w, func(copy *playSession) { i.refreshOutput(r.Context(), id, copy) }) {
			return
		}
		if !i.refreshSwitchVersions(w, r, v, s) {
			return
		}
	case "replan":
		ok, changed := i.replanLiveSession(w, r, v, s, id, b.MaxHeight, false)
		if !ok {
			return
		}
		if !changed {
			send(w, 200, s.plan)
			return
		}
	case "pause", "resume":
		state := "paused"
		if b.Kind == "resume" {
			state = "playing"
		}
		position := s.position
		var e error
		if !s.port(w, func() {
			e = i.host.Sessions.Report(r.Context(), i.access(r, v), id, frontend.Timeline{Position: position, State: state, UserAction: true})
		}) {
			return
		}
		if e != nil {
			fail(w, e, r)
			return
		}
		s.plan["state"] = state
	default:
		i.unavailable(w, r)
		return
	}
	kind := "plan"
	if b.Kind == "stop" {
		kind = "ended"
	}
	if kind == "plan" && s.isTrickplayEligibleLocked() {
		refresh := s.beginTrickplayRefreshLocked()
		var key trickplayOfferKey
		var generating, ok bool
		if !s.port(w, func() {
			key, generating, ok = i.queryTrickplay(r.Context(), i.access(r, v), id)
		}) {
			return
		}
		if ok {
			s.commitTrickplayRefreshLocked(refresh, key, generating)
		}
	}
	if b.Kind == "tracks" && len(b.SubtitleTrackID) > 0 {
		logBitmapSubtitleDelivery(r.Context(), id, s.source, s.media, s.client, selectedPlaybackPath(s.plan, s.plan["paths"].([]object)), s.plan)
	}
	s.publish(kind)
	if finishHLSHandover != nil {
		finishHLSHandover()
		finishHLSHandover = nil
	}
	send(w, 200, s.plan)
}

func (i *instance) refreshSwitchVersions(w http.ResponseWriter, r *http.Request, v *frontend.Viewer, s *playSession) bool {
	if s.item == 0 {
		return true
	}
	item, caps, dev, active := s.item, s.declaredCaps, requestDevice(r), s.active
	versionPlan := object{}
	var cold bool
	var sources []versionHealthRow
	if !s.port(w, func() {
		cold, sources = i.attachPlaybackVersions(r.Context(), v, dev, item, caps, active, versionPlan)
	}) {
		return false
	}
	applyVersionPlan(s.plan, versionPlan)
	if _, ok := versionPlan["versions"]; ok {
		s.versionsCold, s.versionSources = cold, sources
	} else {
		stereo, _ := versionPlan["stereo3d"].(*stereo3D)
		setPlanStereo(s.plan, stereo)
	}
	return true
}

// switchPlaybackPath runs under the command lock and publishes no event itself.
func (i *instance) switchPlaybackPath(w http.ResponseWriter, r *http.Request, v *frontend.Viewer, s *playSession, path object, pos time.Duration, adaptiveCap int, handoff, startupRetry bool, recovery *frontend.HLSCopyDelivery) (bool, error) {
	id := r.PathValue("id")
	pathID := path["id"].(string)
	paths := s.plan["paths"].([]object)
	format := frontend.StreamDirect
	if path["transport"] == "hls" {
		format = frontend.StreamHLS
	} else if path["transport"] == "file" && (path["kind"] == "transcode" || path["kind"] == "remux") {
		format = frontend.StreamHTTP
	}
	origin := pos
	copyVideo := pathID == openingCopyPathID
	fixedRung := s.rungFor(path)
	useAdaptive := !copyVideo && s.client.Features.AdaptiveHLS && fixedRung == ""
	if fallback, ok := s.plan["fallback"].(object); ok && fallback["state"] == "ready" && fallback["pathId"] == pathID && pathBitrate(path) == adaptiveCap {
		if at, ok := path["timelineOriginSeconds"].(float64); ok {
			if prepared, valid := seconds(at); valid && prepared <= pos {
				origin = prepared
				// The local copy session already owns the prepared fixed rung.
				useAdaptive = useAdaptive || s.playsLocalVideoCopy()
			}
		}
	}
	var url string
	var err error
	var subtitle *int
	var burnImage bool
	if format == frontend.StreamHLS {
		current := selectedPlaybackPath(s.plan, paths)
		subtitle = s.selectedEmbeddedImageSubtitle(current)
		// A sidecar selection can be local to the Vela plan. Carry it into
		// Auto so the broker can keep it separate even if an earlier HLS
		// output used burn-in for a different selection.
		if pathID == adaptivePathID && subtitle == nil {
			subtitle, burnImage = s.selectedHLSImageSubtitle()
		}
	}
	if !s.port(w, func() {
		url, err = i.host.Sessions.StartStream(r.Context(), i.access(r, v), id, frontend.StreamRequest{
			Format: format, Position: origin, LazyStart: true, Continuous: true,
			PrimeOpening: useAdaptive && pathID == adaptivePathID && !handoff,
			AdaptiveHLS:  useAdaptive, AdaptiveMaxBitrate: adaptiveCap, PrimeAdaptiveBurnIn: true, FixedQualityRung: fixedRung,
			ReencodeVideo: handoff, CopyRecovery: recovery, StartupRetry: startupRetry, RestoreVideoCopy: copyVideo, SubtitleStream: subtitle, BurnImageSubtitles: burnImage,
		})
	}) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, previous := range paths {
		if previous["id"] != pathID && (previous["original"] != true || previous["transport"] != "file") {
			resetPreparedPath(previous)
		}
	}
	if rung := s.qualityRungs[pathID]; rung != "" {
		url = fixedQualityURL(url, rung)
	}
	path["url"], path["readiness"] = url, "ready"
	if recovery != nil && !slices.ContainsFunc(paths, func(candidate object) bool { return candidate["id"] == openingCopyPathID }) {
		copyPath := openingCopyPath(frontend.PlayPlan{
			Decision: frontend.Decision{ClientOpeningCopyKbps: recovery.MediaKbps},
		})
		copyPath["sourceId"], copyPath["timelineId"] = path["sourceId"], path["timelineId"]
		s.plan["paths"] = append(paths, copyPath)
		paths = s.plan["paths"].([]object)
	}
	if pathID == adaptivePathID && !slices.ContainsFunc(paths, func(candidate object) bool { return candidate["id"] == pathID }) {
		s.plan["paths"] = append(paths, path)
	}
	delete(path, "maxBitrate")
	if adaptiveCap > 0 {
		path["maxBitrate"] = adaptiveCap
	}
	i.forgetStalls(s)
	delete(s.plan, "serverHandoff")
	if handoff && s.client.Features.AdaptiveHLS {
		s.plan["serverHandoff"] = "completed"
	}
	path["timelineOriginSeconds"] = float64(0)
	if format == frontend.StreamHLS {
		path["timelineOriginSeconds"] = origin.Seconds()
	}
	s.plan["selectedPathId"] = pathID
	if s.adaptiveOfferOmitted && pathID != adaptivePathID {
		s.omitAdaptiveOffer()
	}
	s.position = pos
	s.retainDiagnostics()
	s.source++
	s.seek++
	s.resetTrickplayForSourceLocked()
	s.plan["fallback"] = object{"state": "idle"}
	if format == frontend.StreamHLS || s.client.usesEmbeddedSubtitles(path) {
		if !s.portSnapshot(w, func(copy *playSession) { i.refreshTrackDelivery(r.Context(), i.access(r, v), id, copy) }) {
			return false, nil
		}
		logBitmapSubtitleDelivery(r.Context(), id, s.source, s.media, s.client, selectedPlaybackPath(s.plan, s.plan["paths"].([]object)), s.plan)
	}
	if pathID != adaptivePathID && !i.recheckAdaptiveOffer(w, r, v, s, id) {
		return false, nil
	}
	return s.portSnapshot(w, func(copy *playSession) { i.refreshRestartedOutput(r.Context(), i.access(r, v), id, copy) }), nil
}

func (i *instance) observe(w http.ResponseWriter, r *http.Request) {
	v, s := i.session(w, r)
	if s == nil {
		return
	}
	var b struct {
		SourceGeneration, SeekGeneration, Sequence uint64
		PositionSeconds                            *float64
		ThroughputBps                              json.RawMessage
		State, SelectedPathID                      string
		AudioTrackID, SubtitleTrackID, Error       json.RawMessage
		AudioShaping                               json.RawMessage
	}
	if body(r, &b) != nil {
		problem(w, 400, "request", "invalid_request")
		return
	}
	s.observationMu.RLock()
	reporting := true
	defer func() {
		if reporting {
			s.observationMu.RUnlock()
		}
	}()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.plan["purpose"] == "preview" {
		problem(w, 400, "request", "preview_observation_unsupported")
		return
	}
	if stale(w, s, b.SourceGeneration, b.SeekGeneration) {
		return
	}
	// Go live replaces the archive tune before publishing the new generation.
	// An observation for the retiring archive must not report a lost session.
	if !s.ended.IsZero() || s.stopping || s.goingLive {
		send(w, 200, object{"accepted": true})
		return
	}
	if s.observationObsolete(b.Sequence) {
		send(w, 200, object{"accepted": true})
		return
	}
	if b.PositionSeconds == nil || b.SelectedPathID != s.plan["selectedPathId"] {
		problem(w, 400, "request", "invalid_observation")
		return
	}
	pos, ok := seconds(*b.PositionSeconds)
	if !ok || pos < 0 {
		problem(w, 400, "request", "invalid_observation")
		return
	}
	switch b.State {
	case "playing", "paused", "buffering", "ended":
	default:
		problem(w, 400, "request", "invalid_state")
		return
	}
	var discarded []string
	shaping, validShaping := observedAudioShaping(b.AudioShaping)
	if !validShaping {
		discarded = append(discarded, "audioShaping")
	}
	var throughput float64
	if len(b.ThroughputBps) > 0 {
		if json.Unmarshal(b.ThroughputBps, &throughput) != nil || !frontend.ValidClientThroughput(throughput) {
			throughput = 0
			discarded = append(discarded, "throughputBps")
		}
	}
	var audioIndex, subtitleIndex *int
	if len(b.AudioTrackID) > 0 && string(b.AudioTrackID) != "null" {
		var id string
		if err := json.Unmarshal(b.AudioTrackID, &id); err != nil {
			discarded = append(discarded, "audioTrackId")
		} else if n, offered := offeredTrack(s.plan, "audioTracks", id); offered && id == s.plan["selectedAudioTrackId"] {
			audioIndex = &n
		} else {
			discarded = append(discarded, "audioTrackId")
		}
	}
	var subtitleID any
	if len(b.SubtitleTrackID) > 0 {
		if string(b.SubtitleTrackID) == "null" {
			if s.unavailableSubtitleID == "" {
				off := -1
				subtitleIndex = &off
			}
		} else {
			var id string
			if err := json.Unmarshal(b.SubtitleTrackID, &id); err != nil {
				discarded = append(discarded, "subtitleTrackId")
			} else if n, offered := offeredTrack(s.plan, "subtitleTracks", id); offered {
				subtitleIndex, subtitleID = &n, id
			} else {
				discarded = append(discarded, "subtitleTrackId")
			}
		}
	}
	// A local player observation cannot remove pixels from an encoded stream.
	// Keep the active burn-in selection until the tracks command replaces it.
	if selected, _ := s.plan["selectedSubtitleTrackId"].(string); subtitleIndex != nil && subtitleID != selected && subtitleDelivery(s.plan, selected)["kind"] == "burn-in" {
		subtitleIndex = nil
	}
	var clientError *struct{ Class, Message string }
	if len(b.Error) > 0 {
		if err := json.Unmarshal(b.Error, &clientError); err != nil ||
			clientError != nil && clientError.Class != "source" && clientError.Class != "decoder" && clientError.Class != "transient" {
			clientError = nil
			discarded = append(discarded, "error")
		}
	}
	if now := time.Now(); len(discarded) > 0 && now.Sub(s.lastObservationWarning) >= time.Minute {
		s.lastObservationWarning = now
		slog.WarnContext(r.Context(), "vela observation discarded invalid optional fields", "session", s.id, "fields", discarded)
	}
	playerFailed := clientError != nil && (clientError.Class == "decoder" || strings.HasPrefix(clientError.Message, "Core startup made no "))
	archive := s.archive != nil
	saveInfo, save := s.catchUpToSave(b.State, i.catchUpNow())
	s.mu.Unlock()
	err := func() error {
		defer s.mu.Lock()
		if _, available := i.profileIdentity(); available {
			grants, ok := i.host.Identity.(frontend.GrantScopes)
			if !ok {
				return frontend.ErrUnauthorized
			}
			if _, err := grants.GrantScopeCurrent(r.Context(), s.scope, requestDevice(r)); err != nil {
				return err
			}
		}
		if archive {
			ctx := r.Context()
			if shaping != nil {
				ctx = frontend.WithLiveAudioShaping(ctx, &frontend.LiveAudioShapingReport{State: *shaping, Sequence: b.Sequence})
			}
			ctx = frontend.WithVelaLivePlayback(ctx, frontend.VelaLivePlayback{State: b.State, Position: pos, Sequence: b.Sequence})
			err := i.playbackKeepAlive(ctx, i.access(r, v), r.PathValue("id"), s)
			if err == nil && save {
				i.saveCatchUp(r.Context(), v, saveInfo, pos, b.State)
			}
			return err
		}
		return i.host.Sessions.Report(r.Context(), i.access(r, v), r.PathValue("id"), frontend.Timeline{Sequence: b.Sequence, AudioShaping: shaping, Position: pos, State: b.State, ThroughputBps: throughput, SourceError: clientError != nil && clientError.Class == "source", DecoderError: playerFailed, AudioStreamIndex: audioIndex, SubtitleStreamIndex: subtitleIndex, AllowStaleTrackIndices: true})
	}()
	if stale(w, s, b.SourceGeneration, b.SeekGeneration) {
		return
	}
	if s.observationObsolete(b.Sequence) || !s.ended.IsZero() || s.stopping || s.goingLive {
		send(w, 200, object{"accepted": true})
		return
	}
	// A stream command can hold the owner gate while replacing a rendition.
	// Leave the sequence untouched so a subsequent sample can report progress.
	if errors.Is(err, frontend.ErrSessionBusy) && (b.State == "playing" || b.State == "buffering") {
		send(w, 200, object{"accepted": true})
		return
	}
	if e := err; e != nil {
		i.failFor(w, v, e, r)
		return
	}

	if clientError != nil {
		// Keep correlation without retaining arbitrary client text containing URLs.
		digest := sha256.Sum256([]byte(clientError.Message))
		s.clientErrors = append(s.clientErrors, object{"at": time.Now().UTC(), "sourceGeneration": s.source, "seekGeneration": s.seek, "class": clientError.Class, "messageHash": fmt.Sprintf("%x", digest), "positionSeconds": pos.Seconds()})
		if len(s.clientErrors) > 8 {
			s.clientErrors = s.clientErrors[len(s.clientErrors)-8:]
		}
		// Debug logs carry the player's own reason (e.g. which signals went
		// quiet during a seek), with any URL replaced and the length capped.
		slog.DebugContext(r.Context(), "vela client error", "session", s.id, "class", clientError.Class,
			"sourceGeneration", s.source, "seekGeneration", s.seek, "position", pos, "message", clientErrorLogText(clientError.Message))
	}
	observedAt := time.Now()
	s.observeDirectDelivery(observedAt, b.State, pos, throughput)
	i.noteStalls(s, observedAt)
	if throughput > 0 && (b.State == "playing" || b.State == "buffering") && !archive {
		slog.DebugContext(r.Context(), "vela playback throughput", "session", s.id, "sourceGeneration", s.source,
			"seekGeneration", s.seek, "sequence", b.Sequence, "path", b.SelectedPathID, "throughputBps", throughput)
	}
	s.sequence = b.Sequence
	s.observedSource = s.source
	s.position = pos
	previousShaping, _ := s.plan["audioShaping"].(*frontend.AudioShapingState)
	shapingChanged := shaping != nil && (previousShaping == nil || *shaping != *previousShaping)
	if shapingChanged {
		s.plan["audioShaping"] = shaping
	}
	if b.State != s.observedState {
		attrs := []any{"session", s.id, "state", b.State, "previous", s.observedState, "position", pos.Round(time.Millisecond)}
		if !s.observedAt.IsZero() {
			attrs = append(attrs, "after", time.Since(s.observedAt).Round(time.Millisecond))
		}
		if clientError != nil {
			attrs = append(attrs, "errorClass", clientError.Class)
		}
		slog.Info("vela player state", attrs...)
		s.observedState, s.observedAt = b.State, time.Now()
	}
	tracksChanged := subtitleIndex != nil && s.plan["selectedSubtitleTrackId"] != subtitleID
	if subtitleIndex != nil {
		s.setSubtitleSelection(*subtitleIndex, subtitleID)
	}
	if b.State == "ended" {
		reporting = false
		s.observationMu.RUnlock()
		s.mu.Unlock()
		s.commandMu.Lock()
		s.mu.Lock()
		defer s.commandMu.Unlock()
		if stale(w, s, b.SourceGeneration, b.SeekGeneration) {
			return
		}
		if b.Sequence != s.sequence || s.observationFenced(b.Sequence) || !s.ended.IsZero() {
			send(w, 200, object{"accepted": true})
			return
		}
		s.stopping = true
		defer func() { s.stopping = false }()
		var stopErr error
		if !s.stopPort(w, func() { stopErr = i.stopPlayback(r.Context(), i.access(r, v), r.PathValue("id"), s) }) {
			return
		}
		if e := stopErr; e != nil {
			fail(w, e, r)
			return
		}
		s.ended = time.Now()
		s.clearDisconnectTimerLocked()
		s.plan["state"] = "ended"
		s.publish("ended")
	} else {
		state := b.State
		if state == "buffering" {
			state = "recovering"
		}
		previous, previousHandoff := s.plan["state"], s.plan["serverHandoff"]
		s.plan["state"] = state
		// An explicit live decoder failure needs a fresh media URL and generation.
		// TryLock avoids waiting on a command that may need the observation lock.
		if clientError != nil && clientError.Class == "decoder" && (b.State == "buffering" || b.State == "playing") &&
			s.channelID != "" && !archive && !s.liveDecoderRetry && s.commandMu.TryLock() {
			defer s.commandMu.Unlock()
			reporting = false
			s.observationMu.RUnlock()
			s.mu.Unlock()
			s.observationMu.Lock()
			defer s.observationMu.Unlock()
			s.mu.Lock()
			if stale(w, s, b.SourceGeneration, b.SeekGeneration) {
				return
			}
			if !s.ended.IsZero() || s.sequence != b.Sequence {
				send(w, 200, object{"accepted": true})
				return
			}
			s.liveDecoderRetry = true
			s.commandActive = true
			defer func() { s.commandActive = false }()
			ok, changed := i.replanLiveSession(w, r, v, s, r.PathValue("id"), nil, true)
			if !ok {
				return
			}
			if changed {
				s.plan["state"] = "recovering"
				s.publish("plan")
			}
			send(w, 200, object{"accepted": true})
			return
		}
		adapted, current := i.adaptDirectPlayback(w, r, v, s, playerFailed)
		if !current {
			return
		}
		s.updateServerHandoff()
		clockOnly := !adapted && !tracksChanged && !shapingChanged && previousHandoff == s.plan["serverHandoff"] && (previous == state ||
			((previous == "playing" || previous == "recovering") && (state == "playing" || state == "recovering")))
		if clockOnly && time.Since(s.lastPlanEvent) < observationPlanInterval {
			s.revisePlan()
		} else {
			s.publish("plan")
		}
	}
	send(w, 200, object{"accepted": true})
}
func (i *instance) events(w http.ResponseWriter, r *http.Request) {
	v, s := i.session(w, r)
	if s == nil {
		return
	}
	i.refreshVersionHealth(s)
	s.mu.Lock()
	preview := s.plan["purpose"] == "preview"
	publishedSeek := s.plan["publishedSeek"] == true
	s.mu.Unlock()
	if preview {
		problem(w, 400, "request", "preview_events_unsupported")
		return
	}
	flush, ok := w.(http.Flusher)
	if !ok {
		i.unavailable(w, r)
		return
	}
	frontend.EnableFastDeadPeer(r.Context(), i.deadPeerTimeout())
	writeTimeout := i.streamWriteTimeout()
	rc := http.NewResponseController(unwrapResponseWriter(w))
	defer func() { _ = rc.SetWriteDeadline(time.Time{}) }()

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	id := r.PathValue("id")
	s.mu.Lock()
	if id == "" {
		id = s.id
	}
	if id == "" {
		id, _ = s.plan["sessionId"].(string)
	}
	if s.stream != nil {
		s.stream()
	}
	s.clearDisconnectTimerLocked()
	s.streamSeq++
	seq := s.streamSeq
	s.stream = cancel
	s.streamOpen = true
	s.mu.Unlock()
	s.noteActivity()

	defer func() {
		s.mu.Lock()
		if s.streamSeq == seq {
			s.stream = nil
			s.streamOpen = false
			if s.ended.IsZero() && !s.stopping && id != "" && (i.ctx == nil || i.ctx.Err() == nil) {
				grace := i.streamDisconnectGrace()
				s.armDisconnectTimerLocked(grace, func() { i.checkDisconnectedSession(id, s) })
			}
		}
		s.mu.Unlock()
	}()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	cursor := r.Header.Get("Last-Event-ID")
	if cursor == "" {
		cursor = r.URL.Query().Get("cursor")
	}
	last, _ := strconv.ParseUint(cursor, 10, 64)
	ticker := time.NewTicker(i.heartbeatInterval())
	defer ticker.Stop()
	var coverageTick <-chan time.Time
	if publishedSeek {
		coverage := time.NewTicker(time.Second)
		defer coverage.Stop()
		coverageTick = coverage.C
	}
	sampleCoverage := publishedSeek
	identity, ok := i.host.Identity.(frontend.GrantScopes)
	if !ok {
		return
	}
	device := requestDevice(r)
	keepAlive := true // connect, then on every heartbeat tick
	for {
		if keepAlive {
			viewer, err := identity.GrantScopeCurrent(ctx, s.scope, device)
			if err != nil {
				return
			}
			s.mu.Lock()
			ended, source := !s.ended.IsZero(), s.source
			s.mu.Unlock()
			v = viewer
			// Backends without activity-only renewal retain their existing SSE behavior.
			if !ended {
				err = i.playbackKeepAlive(ctx, i.access(r, viewer), id, s)
				switch {
				case errors.Is(err, frontend.ErrNotFound):
					s.mu.Lock()
					if s.ended.IsZero() && !s.commandActive && s.source == source {
						s.ended = time.Now()
						s.clearDisconnectTimerLocked()
						if s.plan != nil {
							s.plan["state"] = "ended"
						}
						if s.signal != nil {
							s.publish("ended")
						}
					}
					s.mu.Unlock()
				case err != nil && !errors.Is(err, frontend.ErrNotAvailable):
					return
				}
			}
		}
		keepAlive = false
		s.mu.Lock()
		if sampleCoverage {
			i.refreshPublishedCoverage(ctx, i.access(r, v), s)
			sampleCoverage = false
		}
		events := []object{}
		snapshot := last == 0 || last > s.cursor || (len(s.events) > 0 && last+uint64(len(s.events)) < s.cursor)
		if snapshot {
			events = append(events, object{"type": "snapshot", "cursor": strconv.FormatUint(s.cursor, 10), "revision": s.revision, "sessionId": s.plan["sessionId"], "snapshot": s.snapshot()})
			last = s.cursor
		} else {
			for _, e := range s.events {
				n, _ := strconv.ParseUint(e["cursor"].(string), 10, 64)
				if n > last {
					events = append(events, e)
					last = n
				}
			}
		}
		// Serialize while holding the plan lock; the snapshot shares the plan map.
		chunks := []string{}
		for _, e := range events {
			var payload any = e
			if raw, ok := e["data"]; ok {
				payload = raw
			}
			b, _ := json.Marshal(payload)
			chunks = append(chunks, fmt.Sprintf("id: %s\nevent: %s\ndata: %s\n\n", e["cursor"], e["type"], b))
		}
		signal := s.signal
		ended := !s.ended.IsZero()
		s.mu.Unlock()
		if len(chunks) > 0 {
			_ = rc.SetWriteDeadline(time.Now().Add(writeTimeout))
			for _, chunk := range chunks {
				if _, e := fmt.Fprint(w, chunk); e != nil {
					return
				}
			}
			if err := flushSSE(rc, flush, writeTimeout); err != nil {
				return
			}
			s.noteActivity()
		}
		if ended {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-i.done():
			return
		case <-signal:
		case <-coverageTick:
			sampleCoverage = true
		case <-ticker.C:
			keepAlive = true
			_ = rc.SetWriteDeadline(time.Now().Add(writeTimeout))
			if _, e := fmt.Fprint(w, ": heartbeat\n\n"); e != nil {
				return
			}
			if err := flushSSE(rc, flush, writeTimeout); err != nil {
				return
			}
			s.noteActivity()
		}
	}
}

func chapters(media frontend.MediaInfo) []object {
	out := []object{}
	for _, c := range media.Chapters {
		out = append(out, object{"id": strconv.FormatInt(c.ID, 10), "name": c.Title, "startSeconds": c.Start.Seconds(), "endSeconds": c.End.Seconds()})
	}
	return out
}

func offeredTrack(plan object, key, id string) (int, bool) {
	tracks, _ := plan[key].([]object)
	for _, track := range tracks {
		if track["id"] == id {
			n, err := strconv.Atoi(id)
			return n, err == nil && n >= 0
		}
	}
	return 0, false
}

// originalChoicePath is the original file the client's own streaming cap
// (client.maxBitrate, together with maxWidth/maxHeight) kept from being
// selected. It is offered on demand, as an explicit choice; nothing starts
// until the client switches to it.
func originalChoicePath(plan frontend.PlayPlan, audioOnly bool, c client) object {
	if len(plan.Decision.AudioFilters) != 0 {
		return nil
	}
	d := plan.OriginalOverClientCap
	if d == nil || d.Kind != frontend.DecisionDirectPlay {
		return nil
	}
	mime := sourceMIME(plan.Media.Container)
	if audioOnly {
		mime = audioSourceMIME(plan.Media.Container, d.AudioCodec)
	}
	path := object{"id": "original", "kind": "direct", "transport": "file", "mimeType": mime, "readiness": "on-demand", "timelineOriginSeconds": float64(0), "qualities": []object{}, "boundaries": []object{}, "range": true, "exceedsClientCap": true, "decisionReason": d.Reason}
	if d.Reason == "original_runtime" {
		path["original"] = true
		if !audioOnly {
			if facts := originalVideo(plan.Media); facts != nil {
				path["originalVideo"] = facts
			}
		}
	}
	if plan.Media.Size > 0 {
		path["byteLength"] = plan.Media.Size
	}
	sourceKbps := (frontend.ReleaseVariant{Info: plan.Media}).DisplayBitrateKbps(0)
	if sourceKbps > 0 {
		path["bitrate"] = sourceKbps * 1000
		if capKbps := clientBitrateKbps(c.MaxBitrate); capKbps > 0 && sourceKbps > capKbps {
			path["exceedsMaxBitrate"] = true
		}
	}
	if plan.ETag != "" {
		path["sourceId"], path["timelineId"] = plan.ETag, plan.ETag
	}
	return path
}

func selectedPlaybackPath(plan object, paths []object) object {
	for _, p := range paths {
		if p["id"] == plan["selectedPathId"] {
			return p
		}
	}
	return object{}
}

func (i *instance) isBookTitle(r *http.Request, v *frontend.Viewer, key frontend.RatingKey) bool {
	if i == nil || i.host.Experience == nil || v == nil || key == 0 {
		return false
	}
	d, err := i.host.Experience.Item(frontend.WithColdDetail(r.Context(), key), frontend.ItemRequest{Viewer: v, Device: requestDevice(r), Key: key})
	if err != nil {
		return false
	}
	return reading.IsBookTitle(d.Title)
}

func audioSourceMIME(container, codec string) string {
	switch strings.ToLower(strings.TrimSpace(container)) {
	case "mp4", "m4a", "m4b", "fmp4", "mov":
		return "audio/mp4"
	case "webm", "weba":
		return "audio/webm"
	case "mkv", "matroska", "mka":
		return "audio/x-matroska"
	}
	if ct := sourceMIME(container); ct != "application/octet-stream" {
		return ct
	}
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "aac", "alac":
		return "audio/mp4"
	case "mp3":
		return "audio/mpeg"
	case "flac":
		return "audio/flac"
	case "opus", "vorbis":
		return "audio/ogg"
	}
	return "application/octet-stream"
}

func sourceMIME(container string) string {
	switch strings.ToLower(container) {
	case "mkv", "matroska":
		return "video/x-matroska"
	case "mka":
		return "audio/x-matroska"
	case "mp4", "mov", "m4v":
		return "video/mp4"
	case "webm":
		return "video/webm"
	case "weba":
		return "audio/webm"
	case "mpegts":
		return "video/mp2t"
	case "avi":
		return "video/x-msvideo"
	case "flac":
		return "audio/flac"
	case "mp3":
		return "audio/mpeg"
	case "aac", "adts":
		return "audio/aac"
	case "m4a", "m4b":
		return "audio/mp4"
	case "ogg", "oga", "opus":
		return "audio/ogg"
	case "wav":
		return "audio/wav"
	case "aif", "aiff":
		return "audio/aiff"
	case "wma":
		return "audio/x-ms-wma"
	case "epub":
		return "application/epub+zip"
	case "pdf":
		return "application/pdf"
	case "cbz":
		return "application/vnd.comicbook+zip"
	}
	return "application/octet-stream"
}

func playbackTransport(plan frontend.PlayPlan, audioOnly bool, c client, forceEncode bool) (frontend.StreamFormat, string, string) {
	supportsHLS := c.HLS || c.MSE
	// Preserve original Dolby Vision and keep direct 4K playback when
	// choosing adaptive HLS would require encoding the video. Adaptive HLS
	// remains available as a separate path.
	video := plan.Media.Video()
	keepDirect := plan.Decision.Kind == frontend.DecisionDirectPlay && video != nil &&
		(video.DolbyVision || !forceEncode && plan.HLSEncodesVideo && frontend.ResolutionTier(video.Width, video.Height) == 2160)
	if supportsHLS && c.Features.AdaptiveHLS && !audioOnly && plan.HLS && plan.Decision.Reason != "original_runtime" && !keepDirect {
		return frontend.StreamHLS, "hls", "application/vnd.apple.mpegurl"
	}
	if plan.Decision.Kind == frontend.DecisionDirectPlay {
		if audioOnly {
			return frontend.StreamDirect, "file", audioSourceMIME(plan.Media.Container, plan.Decision.AudioCodec)
		}
		return frontend.StreamDirect, "file", sourceMIME(plan.Media.Container)
	}
	if audioOnly && plan.HTTP {
		container := plan.HTTPContainer
		if container == "" {
			container = plan.Decision.Container
		}
		return frontend.StreamHTTP, "file", audioSourceMIME(container, plan.Decision.AudioCodec)
	}
	if supportsHLS && plan.HLS {
		return frontend.StreamHLS, "hls", "application/vnd.apple.mpegurl"
	}
	return "", "", ""
}

var clientErrorURL = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://\S+`)

// clientErrorLogText keeps a client-supplied error readable in debug logs
// without retaining URLs, which may carry tokens.
func clientErrorLogText(msg string) string {
	msg = clientErrorURL.ReplaceAllString(msg, "<url>")
	if r := []rune(msg); len(r) > 500 {
		msg = string(r[:500]) + "…"
	}
	return msg
}
