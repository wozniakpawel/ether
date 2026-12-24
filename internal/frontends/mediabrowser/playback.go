package mediabrowser

import (
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/caps"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	wirelanguage "github.com/braedonsaunders/ether/internal/frontend/kit/language"
	"github.com/braedonsaunders/ether/internal/frontend/kit/mediasafety"
	"github.com/braedonsaunders/ether/internal/frontend/kit/quality"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/logredact"
)

type playbackRequest struct {
	ScreenResolution    string             `json:"-"`
	DevicePixelRatio    string             `json:"-"`
	MediaSourceId       string             `json:"MediaSourceId"`
	LiveStreamId        string             `json:"LiveStreamId"`
	OpenToken           string             `json:"OpenToken"`
	ItemId              string             `json:"ItemId"`
	PlaySessionId       string             `json:"PlaySessionId"`
	DeviceProfile       caps.DeviceProfile `json:"DeviceProfile"`
	MaxWidth            int                `json:"MaxWidth"`
	MaxHeight           int                `json:"MaxHeight"`
	ExplicitMaxBitrate  bool               `json:"-"`
	RequestedMaxBitrate int                `json:"-"`
	IsPlayback          *bool              `json:"IsPlayback"`
	AutoOpenLiveStream  *bool              `json:"AutoOpenLiveStream"`
	EnableDirectPlay    *bool              `json:"EnableDirectPlay"`
	EnableDirectStream  *bool              `json:"EnableDirectStream"`
	EnableTranscoding   *bool              `json:"EnableTranscoding"`
	StartTimeTicks      int64              `json:"StartTimeTicks"`
	AudioStreamIndex    *int               `json:"AudioStreamIndex"`
	SubtitleStreamIndex *int               `json:"SubtitleStreamIndex"`
	// SubtitleIndexQuoted marks a SubtitleStreamIndex posted as a string,
	// the way Jellyfin Web copies its subtitle menu's value.
	SubtitleIndexQuoted bool `json:"-"`
}

// UnmarshalJSON decodes a PlaybackInfo body through the caps Flex types
// so a client that quotes a number/boolean (or sends MaxAudioChannels as
// a number inside DeviceProfile) still plays instead of 400ing (#404).
func (p *playbackRequest) UnmarshalJSON(data []byte) error {
	var raw struct {
		MaxWidth            json.RawMessage
		MaxHeight           json.RawMessage
		ScreenResolution    json.RawMessage
		ScreenWidth         json.RawMessage
		ScreenHeight        json.RawMessage
		DevicePixelRatio    json.RawMessage
		MediaSourceId       caps.FlexString    `json:"MediaSourceId"`
		LiveStreamId        caps.FlexString    `json:"LiveStreamId"`
		OpenToken           caps.FlexString    `json:"OpenToken"`
		ItemId              caps.FlexString    `json:"ItemId"`
		PlaySessionId       caps.FlexString    `json:"PlaySessionId"`
		DeviceProfile       caps.DeviceProfile `json:"DeviceProfile"`
		IsPlayback          *caps.FlexBool     `json:"IsPlayback"`
		AutoOpenLiveStream  *caps.FlexBool     `json:"AutoOpenLiveStream"`
		EnableDirectPlay    *caps.FlexBool     `json:"EnableDirectPlay"`
		EnableDirectStream  *caps.FlexBool     `json:"EnableDirectStream"`
		EnableTranscoding   *caps.FlexBool     `json:"EnableTranscoding"`
		StartTimeTicks      caps.FlexInt64     `json:"StartTimeTicks"`
		MaxStreamingBitrate caps.FlexInt64     `json:"MaxStreamingBitrate"`
		AudioStreamIndex    json.RawMessage    `json:"AudioStreamIndex"`
		SubtitleStreamIndex json.RawMessage    `json:"SubtitleStreamIndex"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	flexBool := func(f *caps.FlexBool) *bool {
		if f == nil {
			return nil
		}
		b := bool(*f)
		return &b
	}
	// Jellyfin Web posts "SubtitleStreamIndex":"" when no subtitle is
	// chosen; an empty string (or null) is no choice, not stream 0, which
	// is the video stream and made every plan NoCompatibleStream.
	flexInt := func(raw json.RawMessage) *int {
		t := strings.TrimSpace(string(raw))
		if t == "" || t == "null" || t == `""` {
			return nil
		}
		var f caps.FlexInt
		if json.Unmarshal(raw, &f) != nil {
			return nil
		}
		n := int(f)
		return &n
	}
	// A malformed optional screen report must never invalidate PlaybackInfo.
	screenValue := func(raw json.RawMessage) string {
		var value string
		if json.Unmarshal(raw, &value) == nil {
			return value
		}
		return string(raw)
	}
	resolution := screenValue(raw.ScreenResolution)
	if w, h := screenValue(raw.ScreenWidth), screenValue(raw.ScreenHeight); resolution == "" && w != "" && h != "" {
		resolution = w + "x" + h
	}
	*p = playbackRequest{
		ScreenResolution:    resolution,
		DevicePixelRatio:    screenValue(raw.DevicePixelRatio),
		MediaSourceId:       string(raw.MediaSourceId),
		LiveStreamId:        string(raw.LiveStreamId),
		OpenToken:           string(raw.OpenToken),
		ItemId:              string(raw.ItemId),
		PlaySessionId:       string(raw.PlaySessionId),
		DeviceProfile:       raw.DeviceProfile,
		IsPlayback:          flexBool(raw.IsPlayback),
		AutoOpenLiveStream:  flexBool(raw.AutoOpenLiveStream),
		EnableDirectPlay:    flexBool(raw.EnableDirectPlay),
		EnableDirectStream:  flexBool(raw.EnableDirectStream),
		EnableTranscoding:   flexBool(raw.EnableTranscoding),
		StartTimeTicks:      int64(raw.StartTimeTicks),
		AudioStreamIndex:    flexInt(raw.AudioStreamIndex),
		SubtitleStreamIndex: flexInt(raw.SubtitleStreamIndex),
		SubtitleIndexQuoted: strings.HasPrefix(strings.TrimSpace(string(raw.SubtitleStreamIndex)), `"`),
	}
	if width := flexInt(raw.MaxWidth); width != nil && *width >= 2 && *width <= 1<<31-1 {
		p.MaxWidth = *width
	}
	if height := flexInt(raw.MaxHeight); height != nil && *height >= 2 && *height <= 1<<31-1 {
		p.MaxHeight = *height
	}
	// Jellyfin's PlaybackInfoDto carries the player's quality choice as its
	// own MaxStreamingBitrate; Jellyfin Web leaves the device profile's at the
	// device maximum. The lower of the two is the limit, as with the query.
	if limit := int64(raw.MaxStreamingBitrate); limit > 0 && limit <= 1<<31-1 {
		p.ExplicitMaxBitrate = true
		p.RequestedMaxBitrate = int(limit)
		if p.DeviceProfile.MaxStreamingBitrate == 0 || int(limit) < p.DeviceProfile.MaxStreamingBitrate {
			p.DeviceProfile.MaxStreamingBitrate = int(limit)
		}
	}
	return nil
}

func boolValue(p *bool, def bool) bool {
	if p == nil {
		return def
	}
	return *p
}

// jellyfinStaticPlayable is Infuse/Swiftfin GET /Videos/{id}/stream?Static=true.
func jellyfinStaticPlayable(protocol frontend.Protocol, channel string, opts frontend.DecideOptions) bool {
	return protocol == "jellyfin" && channel == "" && (opts.DirectPlay || opts.DirectStream)
}

func jellyfinStaticFallback(err error) bool {
	return err != nil && !errors.Is(err, frontend.ErrSessionBusy) && !errors.Is(err, frontend.ErrTranscodeCapacity) && !retryableMediaOpen(err) && !errors.Is(err, frontend.ErrJobsBusy)
}

func offerJellyfinStatic(source map[string]any, opts frontend.DecideOptions) {
	if source == nil {
		return
	}
	if opts.DirectPlay {
		source["SupportsDirectPlay"] = true
	}
	if opts.DirectPlay || opts.DirectStream {
		source["SupportsDirectStream"] = true
	}
	source["IsRemote"] = false
	source["Protocol"] = "File"
}

const msgVideoTranscodingOff = "This title needs a video transcode to play on this device, and video transcoding is turned off."

func streamError(protocol frontend.Protocol, w http.ResponseWriter, err error, languages ...string) {
	if msg := frontend.PlaybackWithoutConversionMessage(err, languages...); msg != "" {
		http.Error(w, msg, http.StatusUnprocessableEntity)
		return
	}
	if code, status, msg := frontend.PlaybackSourceProblem(err, languages...); msg != "" {
		w.Header().Set("X-Ether-Media-Error", code)
		w.Header().Set("Cache-Control", "no-store")
		if protocol == "jellyfin" {
			msg = frontend.PlaybackSourceProblemText(err, languages...)
		}
		http.Error(w, msg, status)
		return
	}
	var serverLimit *frontend.ServerStreamLimitError
	if errors.As(err, &serverLimit) {
		http.Error(w, frontend.PlaybackUnavailableMessage(languages...), http.StatusServiceUnavailable)
		return
	}
	var bedtime *frontend.ErrBedtime
	if errors.As(err, &bedtime) {
		http.Error(w, bedtime.Error(), http.StatusForbidden)
		return
	}
	if errors.Is(err, frontend.ErrVideoTranscodingDisabled) {
		http.Error(w, msgVideoTranscodingOff, http.StatusUnprocessableEntity)
		return
	}
	var reqLang *frontend.RequiredAudioLanguageError
	if errors.As(err, &reqLang) {
		http.Error(w, reqLang.Error(), http.StatusUnprocessableEntity)
		return
	}
	if errors.Is(err, frontend.ErrArchiveUnstreamable) {
		http.Error(w, "This archive format or compression method cannot be streamed.", http.StatusUnprocessableEntity)
		return
	}
	if errors.Is(err, frontend.ErrReleaseRejected) || errors.Is(err, frontend.ErrArticleMissing) || errors.Is(err, frontend.ErrArticleCorrupt) {
		http.Error(w, "The source is incomplete or cannot be played.", http.StatusUnprocessableEntity)
		return
	}

	if frontend.WritePlaybackPending(w, err, languages...) {
		return
	}
	if errors.Is(err, frontend.ErrSourceUnavailable) {
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "Playback unavailable", http.StatusBadGateway)
		return
	}
	if errors.Is(err, frontend.ErrJobsBusy) {
		w.Header().Set("Retry-After", strconv.Itoa(frontend.JobsBusyRetrySeconds(err, 5)))
		w.Header().Set("X-Ether-Media-Error", "jobs_busy")
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write(frontend.JobsBusyErrorBody(err))
		return
	}
	if errors.Is(err, frontend.ErrNotFound) || errors.Is(err, frontend.ErrNotAvailable) || errors.Is(err, frontend.ErrSourceGone) {
		if protocol == "jellyfin" {
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, "Error processing request.")
			return
		}
		http.Error(w, "Not Found", http.StatusNotFound)
		return
	}
	var capacity *frontend.TranscodeCapacityError
	var busy *frontend.SessionBusyError
	var retryAfter time.Duration
	if errors.Is(err, frontend.ErrTranscodeCapacity) && errors.As(err, &capacity) && capacity != nil {
		retryAfter = capacity.RetryAfter
	}
	if errors.Is(err, frontend.ErrSessionBusy) && errors.As(err, &busy) && busy != nil {
		retryAfter = busy.RetryAfter
	}
	if retryAfter > 0 {
		seconds := retryAfter / time.Second
		if retryAfter%time.Second != 0 {
			seconds++
		}
		w.Header().Set("Retry-After", strconv.FormatInt(int64(seconds), 10))
	}
	if msg := frontend.VideoEncoderCapacityMessage(err, languages...); msg != "" {
		http.Error(w, msg, http.StatusServiceUnavailable)
		return
	}
	http.Error(w, "Playback unavailable", http.StatusServiceUnavailable)
}
func queryBool(r *http.Request, key string, def bool) bool {
	values := route.Query(r.URL.Query(), key)
	if len(values) != 1 {
		return def
	}
	v, err := strconv.ParseBool(values[0])
	if err != nil {
		return def
	}
	return v
}

func playbackInfoIntent(r *http.Request, body playbackRequest) (bool, bool, bool) {
	// Native clients commonly omit IsPlayback on POST when starting a stream.
	// GET is informational by default and must not open a release.
	playback := boolValue(body.IsPlayback, r.Method != http.MethodGet && r.Method != http.MethodHead)
	explicitPlayback := boolValue(body.IsPlayback, false)
	if values := route.Query(r.URL.Query(), "IsPlayback"); len(values) > 1 {
		return false, false, false
	} else if len(values) == 1 {
		var e error
		playback, e = strconv.ParseBool(values[0])
		if e != nil {
			return false, false, false
		}
		explicitPlayback = playback
	}
	return playback, explicitPlayback, true
}

type playbackDelivery struct {
	position    time.Duration
	options     frontend.DecideOptions
	transcoding bool
}

func readPlaybackDelivery(r *http.Request, body playbackRequest) (playbackDelivery, bool) {
	ticks := body.StartTimeTicks
	value, present, valid := route.SingleQuery(r.URL.Query(), "StartTimeTicks")
	if !valid {
		return playbackDelivery{}, false
	}
	if present {
		var err error
		ticks, err = strconv.ParseInt(value, 10, 64)
		if err != nil {
			return playbackDelivery{}, false
		}
	}
	const tick = 100 * time.Nanosecond
	if ticks < 0 || ticks > (1<<63-1)/int64(tick) {
		return playbackDelivery{}, false
	}
	return playbackDelivery{
		position: time.Duration(ticks) * tick,
		options: frontend.DecideOptions{
			DirectPlay:     queryBool(r, "EnableDirectPlay", boolValue(body.EnableDirectPlay, true)),
			DirectStream:   queryBool(r, "EnableDirectStream", boolValue(body.EnableDirectStream, true)),
			AudioStream:    -1,
			SubtitleStream: -1,
		},
		transcoding: queryBool(r, "EnableTranscoding", boolValue(body.EnableTranscoding, true)),
	}, true
}

func (i *instance) playbackInfo(w http.ResponseWriter, r *http.Request) {
	requested := time.Now()
	v, credential, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	if themeParentID(r.PathValue("id")) != "" {
		i.themePlaybackInfo(w, r)
		return
	}
	wireID := r.PathValue("id")
	catchUp := frontend.IsCatchUpGUID(wireID)
	dev := device(r)
	playback, _, _ := playbackInfoIntent(r, playbackRequest{})
	recordFailure := func(err error) {
		if catchUp && playback {
			client := frontend.ClientCaps{Protocol: i.protocol, ClientID: dev.ID, Product: dev.Client, Platform: dev.Platform, DeviceName: dev.DeviceName, Version: dev.Version}
			frontend.RecordCatchUpPlaybackFailure(r.Context(), i.host.LiveTV, v, client, "", err)
		}
	}
	if i.host.Sessions == nil || i.host.Capabilities == nil {
		recordFailure(frontend.ErrNotAvailable)
		http.Error(w, "Unavailable", 503)
		return
	}
	key, err := ids.ParseRatingKeyGUID(wireID)
	channel := ""
	channelName := ""
	itemIDError := err
	var body playbackRequest
	if r.Body != nil && r.ContentLength != 0 {
		if err := decode(r, &body); err != nil {
			recordFailure(err)
			http.Error(w, "Bad Request", 400)
			return
		}
	}
	r = tracePlaybackInfoBody(r, body)
	requestedPlayback, explicitPlayback, ok := playbackInfoIntent(r, body)
	if !ok {
		recordFailure(errors.New("invalid playback request"))
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	playback = requestedPlayback
	delivery, valid := readPlaybackDelivery(r, body)
	if !valid {
		recordFailure(frontend.ErrInvalidCatchUpRange)
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	if values := route.Query(r.URL.Query(), "MaxStreamingBitrate"); len(values) == 1 {
		n, e := strconv.Atoi(values[0])
		if e != nil || n < 0 {
			recordFailure(errors.New("invalid streaming bitrate"))
			http.Error(w, "Bad Request", 400)
			return
		}
		if n > 0 {
			body.ExplicitMaxBitrate = true
			body.RequestedMaxBitrate = n
			if body.DeviceProfile.MaxStreamingBitrate == 0 || n < body.DeviceProfile.MaxStreamingBitrate {
				body.DeviceProfile.MaxStreamingBitrate = n
			}
		}
	}
	width, height := caps.VideoSizeLimits(r.URL.Query())
	width = caps.TighterVideoSize(width, body.MaxWidth)
	height = caps.TighterVideoSize(height, body.MaxHeight)
	infusePlayback := !catchUp && infuseVideoClient(i.protocol, dev.Client) &&
		queryBool(r, "IsPlayback", boolValue(body.IsPlayback, true))
	if infusePlayback && body.RequestedMaxBitrate > 0 {
		// An explicit per-play value names the pick, including Original,
		// even when the profile still contains the previous preset bitrate.
		body.DeviceProfile.MaxStreamingBitrate = body.RequestedMaxBitrate
	}
	requestMaxWidth, requestMaxHeight := caps.VideoMaxDimensions(r.URL.Query())
	requestMaxWidth = caps.TighterVideoSize(requestMaxWidth, body.MaxWidth)
	requestMaxHeight = caps.TighterVideoSize(requestMaxHeight, body.MaxHeight)
	bitrate := body.DeviceProfile.MaxStreamingBitrate
	infuseBitrateCapped := bitrate > 0 && bitrate < infuseOriginalBitrate
	infuseQuality := infusePlayback && (infuseBitrateCapped || requestMaxWidth > 0 || requestMaxHeight > 0)
	var presetWidth, presetHeight int
	if infuseQuality && infuseBitrateCapped {
		presetWidth, presetHeight = infusePresetSize(bitrate)
	}
	width = caps.TighterVideoSize(width, body.DeviceProfile.MaxWidth)
	height = caps.TighterVideoSize(height, body.DeviceProfile.MaxHeight)
	capability, err := i.host.Capabilities.Build(i.identityContext(r), frontend.CapabilityRequest{
		Viewer: v, Device: caps.DeviceInfo{Protocol: i.protocol, ClientID: dev.ID, Product: dev.Client, Platform: dev.Platform, DeviceName: dev.DeviceName, Version: dev.Version},
		Profile: body.DeviceProfile, UserAgent: r.UserAgent(), RequestedMaxWidth: width, RequestedMaxHeight: height,
		PresetMaxWidth: presetWidth, PresetMaxHeight: presetHeight,
	})
	if err != nil {
		recordFailure(err)
		http.Error(w, "Unavailable", 503)
		return
	}
	if catchUp {
		i.catchUpPlaybackInfo(w, r, v, credential, wireID, body.PlaySessionId, capability.Client, delivery, playback)
		return
	}
	capability.Client.Screen = playbackScreen(r, dev.Client, dev.Platform, body.ScreenResolution, body.DevicePixelRatio)
	adaptiveHLS := queryBool(r, "EnableAdaptiveBitrateStreaming", false)
	capability.Client.AwaitAdmissionIndex = capability.Client.AwaitAdmissionIndex || adaptiveHLS
	scope := frontend.VersionScope{Viewer: v, Device: dev, Protocol: i.protocol, Caps: capability.Client}
	timings := newPlaybackInfoTimings(r)
	defer i.logPlaybackInfoTimings(r, timings)
	versionFromItem := ""
	staleVersionFromItem := false
	// itemSource is the version an item id that is itself a version handle
	// resolved to; the version check below reuses it rather than resolving
	// the same handle for the same item again.
	var itemSource *resolvedPlaybackSource
	if itemIDError != nil {
		started := time.Now()
		target, kind, tag, e := i.resolvePlaybackSource(r, scope, 0, wireID)
		timings.handle += time.Since(started)
		if e == nil && target != 0 {
			key, versionFromItem = target, wireID
			itemSource = &resolvedPlaybackSource{target: target, kind: kind, tag: tag}
		} else if staleItem, staleVersion := i.resolveStaleSource(r, scope, wireID); staleItem != 0 {
			key = staleItem
			if staleVersion {
				versionFromItem = wireID
				staleVersionFromItem = true
			}
		}
		if key == 0 && versionFromItem == "" {
			if i.host.LiveTV == nil {
				http.NotFound(w, r)
				return
			}
			// A program plays by tuning the channel it is on. A channel id
			// tunes that channel directly.
			if _, e := ids.ParseGUID(ids.Programme, wireID); e == nil {
				p, e := i.host.LiveTV.ResolveProgrammeGUID(r.Context(), v, wireID, i.programmeLookupQuery(r))
				if e != nil || p.ChannelID == "" {
					http.NotFound(w, r)
					return
				}
				channel, channelName, key = p.ChannelID, p.Title, 0
			} else {
				ch, e := i.host.LiveTV.ResolveChannelGUID(r.Context(), v, wireID)
				if e != nil || ch.ID == "" {
					http.NotFound(w, r)
					return
				}
				channel, channelName, key = ch.ID, ch.Name, 0
			}
		}
	}
	var playbackItem frontend.Title
	// A version the client picked is looked up in its stored row (one quiet
	// read, no write) while the item is authorized; the result is used only
	// after authorization passed, exactly as if it had been read then.
	var storedLookup <-chan storedSourceLookup
	storedHandle := ""
	if channel == "" && key != 0 && key.Kind() != frontend.KindExtra && versionFromItem == "" {
		if storedHandle = requestedPlaybackVersion(r, body.MediaSourceId, wireID, key); storedHandle != "" {
			lookupCtx, cancelLookup := context.WithCancel(r.Context())
			defer cancelLookup()
			storedLookup = i.startStoredSourceLookup(r.WithContext(lookupCtx), scope, storedHandle)
			timings.handleOverlap = storedLookup != nil
		}
	}
	if channel == "" && key != 0 && key.Kind() != frontend.KindExtra {
		var ok bool
		started := time.Now()
		playbackItem, ok = i.authorizePlaybackItem(r, v, key)
		timings.authorize = time.Since(started)
		if !ok {
			err := i.host.UnreleasedPlaybackError(r.Context(), frontend.ItemRequest{Viewer: v, Device: dev, Key: key}, time.Now(), frontend.ErrNotFound)
			if errors.Is(err, frontend.ErrUnreleased) {
				i.playbackInfoFailure(w, r, v, "placeholder", err)
				return
			}
			http.NotFound(w, r)
			return
		}
		if key.IsPluginKey() && mbIsBookItem(playbackItem) {
			i.playbackInfoFailure(w, r, v, "plan", frontend.ErrNotAvailable)
			return
		}
	}
	if channel != "" && queryBool(r, "AutoOpenLiveStream", boolValue(body.AutoOpenLiveStream, false)) {
		playback = true
	}
	infuseCapped := channel == "" && !mbDeclaredNonVideo(playbackItem) && infuseQuality
	if infuseCapped {
		playback = true
	}
	// A queue prefetch from a device playing another title is answered from
	// the plan alone; its stream opens the session when the player gets to it.
	queued := false
	if playback && channel == "" && !infuseCapped && i.deferQueuedPlayback(r, v, dev, key) {
		playback, queued = false, true
	}
	timings.playback = playback
	if playback {
		// Background writes (a viewer's saved library list) wait for this.
		defer i.plays.begin()()
	}
	if channel == "" && body.EnableTranscoding == nil && len(route.Query(r.URL.Query(), "EnableTranscoding")) == 0 &&
		len(body.DeviceProfile.DirectPlayProfiles) > 0 && body.DeviceProfile.TranscodingProfiles != nil && len(body.DeviceProfile.TranscodingProfiles) == 0 {
		// An explicit direct-play list with no conversion targets is copy-only.
		// Clients such as Findroid leave both lists empty to omit declarations.
		delivery.transcoding = false
	}
	opts := delivery.options
	if body.AudioStreamIndex != nil && *body.AudioStreamIndex >= 0 {
		opts.AudioStream = *body.AudioStreamIndex
	}
	if body.SubtitleStreamIndex != nil {
		opts.SubtitleStream = *body.SubtitleStreamIndex
	}
	audioSet, subtitleSet := body.AudioStreamIndex != nil && *body.AudioStreamIndex >= 0, body.SubtitleStreamIndex != nil
	audioFromBody, subtitleFromBody := audioSet, subtitleSet
	// A subtitle index Jellyfin Web copied from its menu (a quoted body
	// value); a query parameter below replaces it with an explicit one.
	subtitleFromMenu := subtitleSet && body.SubtitleIndexQuoted
	for _, field := range []struct {
		name string
		dest *int
		set  *bool
	}{{"AudioStreamIndex", &opts.AudioStream, &audioSet}, {"SubtitleStreamIndex", &opts.SubtitleStream, &subtitleSet}} {
		values := route.Query(r.URL.Query(), field.name)
		if len(values) > 1 {
			http.Error(w, "Bad Request", 400)
			return
		}
		if len(values) == 1 {
			n, e := strconv.Atoi(values[0])
			if e != nil || n < -1 {
				http.Error(w, "Bad Request", 400)
				return
			}
			*field.dest = n
			*field.set = field.name != "AudioStreamIndex" || n >= 0
			if field.name == "SubtitleStreamIndex" {
				subtitleFromMenu = false
				subtitleFromBody = false
			} else {
				audioFromBody = false
			}
		}
	}
	opts.UserSelectedQuality = infusePlayback && channel == "" && !mbDeclaredNonVideo(playbackItem)
	opts.QualityPinned = body.ExplicitMaxBitrate || opts.UserSelectedQuality
	if channel == "" && !mbDeclaredNonVideo(playbackItem) {
		opts.EncodeMaxWidth, opts.EncodeMaxHeight = width, height
	}
	if infuseCapped {
		// A per-play maximum overrides the preset on its own axis. Generic
		// Width/Height and device dimensions may tighten it, but cannot replace it.
		if requestMaxWidth == 0 {
			requestMaxWidth = presetWidth
		}
		if requestMaxHeight == 0 {
			requestMaxHeight = presetHeight
		}
		opts.MaxWidth = caps.TighterVideoSize(width, requestMaxWidth)
		opts.MaxHeight = caps.TighterVideoSize(height, requestMaxHeight)
		opts.AllowStreamSizeLimit = true
		if infuseBitrateCapped {
			opts.MaxBitrateKbps = max(1, bitrate/1000)
		}
		// Request a segmented delivery path. DirectStream here permits video
		// copy inside HLS, independently of the response's direct-stream flag.
		opts.DirectPlay, opts.DirectStream, opts.Protocol = false, true, "hls"
	}
	intent := frontend.PlayIntent{Estimate: !playback, Options: opts, Position: delivery.position, AllowTranscoding: &delivery.transcoding, AudioSet: audioSet, SubtitleSet: subtitleSet}
	product := strings.TrimSpace(dev.Client)
	intent.PlaybackInfoPlay = playback && explicitPlayback && channel == "" && i.protocol == "jellyfin" &&
		frontend.InfuseJellyfin(product) && !strings.EqualFold(product, "Infuse-Download")
	// A posted DeviceProfile is this device's real declaration; detail pages
	// warm with it later (frontend.DetailWarmer).
	if playback && channel == "" {
		intent.ViewerPlay = true
		intent.RetrySessionID = canonicalPlaySessionID(body.PlaySessionId)
	}
	intent.DeclaredCaps = channel == "" && (len(body.DeviceProfile.DirectPlayProfiles) > 0 || len(body.DeviceProfile.TranscodingProfiles) > 0)
	sourceID := body.MediaSourceId
	idsQuery := route.Query(r.URL.Query(), "MediaSourceId")
	if len(idsQuery) > 1 {
		http.Error(w, "Bad Request", 400)
		return
	}
	if len(idsQuery) == 1 {
		sourceID = idsQuery[0]
	}
	if sourceID != "" && key.Kind() == frontend.KindExtra {
		if grant, ok := i.extraGrants.get(sourceID, key); ok && grant.credential == credential {
			sourceID = wireID
		}
	}
	version := versionFromItem
	if sourceID != "" && !strings.EqualFold(sourceID, wireID) {
		sameLiveChannel := false
		if channel != "" {
			if chGUID, e := ids.StringGUID(ids.Channel, channel); e == nil && strings.EqualFold(sourceID, chGUID) {
				sameLiveChannel = true
			}
		}
		if !sameLiveChannel {
			if parsed, e := ids.ParseRatingKeyGUID(sourceID); e != nil || parsed != key || channel != "" {
				version = sourceID
			}
		}
	}
	detailSource, expectedETag, resolvedRelease := "", "", ""
	if version != "" {
		if channel != "" {
			http.NotFound(w, r)
			return
		}
		if versionFromItem != "" && !sameVersionHandle(version, versionFromItem) {
			http.NotFound(w, r)
			return
		}
		started := time.Now()
		var (
			target    frontend.RatingKey
			kind, tag string
			e         error
		)
		prefixResolver, canResolvePrefix := i.host.VersionHandles.(frontend.ListedVersionPrefixResolver)
		switch {
		case staleVersionFromItem:
			i.playbackInfoFailure(w, r, v, "plan", frontend.ErrVersionUnavailable)
			return
		case canResolvePrefix && len(version) == 8 && versionFromItem == "" &&
			i.protocol == "jellyfin" && key.IsLocalFileKey() && frontend.InfuseJellyfin(product):
			var full string
			var resolved frontend.VersionTarget
			full, resolved, e = prefixResolver.ResolveListedPrefix(i.identityContext(r), scope, key, version)
			if e == nil {
				version, target, kind, tag = full, resolved.Item, "version", resolved.Release
			}
		case storedLookup != nil && version == storedHandle:
			target, kind, tag, e = i.finishPlaybackSource(r, scope, key, version, <-storedLookup)
		case itemSource != nil && sameVersionHandle(version, versionFromItem) && itemSource.target == key:
			target, kind, tag = itemSource.target, itemSource.kind, itemSource.tag
		default:
			target, kind, tag, e = i.resolvePlaybackSource(r, scope, key, version)
		}
		timings.handle += time.Since(started)
		if e != nil || target != key {
			if versionFromItem == "" {
				if staleItem, staleVersion := i.resolveStaleSource(r, scope, version); staleItem == key {
					if staleVersion {
						i.playbackInfoFailure(w, r, v, "plan", frontend.ErrVersionUnavailable)
						return
					}
					version = ""
				} else {
					http.NotFound(w, r)
					return
				}
			} else {
				http.NotFound(w, r)
				return
			}
		} else if kind == "detail" {
			detailSource, expectedETag, version = version, tag, ""
		} else {
			intent.ExactVersion = true
			intent.AllowVersionFallback = true
			intent.KeepVersion = true
			// Selecting a version is foreground playback preparation, even
			// when a client omits IsPlayback on its PlaybackInfo request.
			// Probe this release so its own embedded tracks reach the picker.
			intent.Estimate = false
			resolvedRelease = tag
		}
	}
	if i.extraPlayback(w, r, v, key, credential, playback) {
		return
	}
	versionRequested := version != "" || detailSource != ""
	// Web keeps the menu alongside the explicit release's plan. Native
	// clients can use a targeted PlaybackInfo response as a single offer.
	keepVersionMenu := i.protocol == "jellyfin" && version != "" && isJellyfinWebClient(product)
	// Only Auto can switch releases when the planned source is incompatible.
	titleLanguage, titleName := playbackItem.Language, playbackItem.Title
	// Jellyfin Web posts its hidden subtitle menu's "-1" (a quoted body
	// value) when the detail page it showed had no subtitle list (the release
	// was not probed yet). Nobody chose "off" from a list never sent: the
	// viewer's rules decide. Clients that send a number keep their explicit
	// choice, Emby's included: native Emby apps and Infuse send Off from list
	// endpoints that never record a list here.
	if i.protocol == "jellyfin" && channel == "" && (audioFromBody || subtitleFromBody) {
		page := i.subtitleLists.recent(v, key, dev.ID, time.Now())
		if subtitleFromMenu && opts.SubtitleStream < 0 && !page.listed {
			subtitleSet, intent.SubtitleSet = false, false
		}
		// Nor is what the menus of a page sent before the file was read hold
		// when they offered no choice. The Android app's native player posts
		// those values as numbers.
		if playback && jellyfinDetailMenuClient(product) && body.PlaySessionId == "" {
			source := cmp.Or(version, detailSource, ids.RatingKeyGUID(key))
			audioRepeated, subtitleRepeated := page.repeats(source, opts.AudioStream, opts.SubtitleStream)
			if audioFromBody && audioRepeated {
				intent.AudioSet, intent.Options.AudioStream = false, -1
			}
			if subtitleFromBody && subtitleRepeated {
				subtitleSet, intent.SubtitleSet, intent.Options.SubtitleStream = false, false, -1
			}
		}
	}
	autoSwitchedRelease := ""
	capability.Client.ExplicitMaxBitrate = body.ExplicitMaxBitrate || infuseCapped
	if infuseCapped {
		capability.Client.PreferredSourceHeight = opts.MaxHeight
	}
	planBase := frontend.PlanRequest{Viewer: v, Device: dev, Protocol: i.protocol, Item: key, Channel: channel, Version: version, ResolvedRelease: resolvedRelease, DetailSource: detailSource, ExpectedSourceETag: expectedETag, Caps: capability.Client, Intent: intent}
	if channel == "" {
		// The file read that follows is a play and never waits (coldReadSpacing).
		i.listings.open(v.ID, dev.ID, key)
	}
	planCtx := r.Context()
	if playback && channel == "" {
		planCtx = frontend.WithPlaybackRequestTime(frontend.WithPlaybackDelivery(planCtx), requested)
	}
	var menu <-chan []frontend.ReleaseVariant
	if i.host.Editions != nil && (!versionRequested || keepVersionMenu) && channel == "" && !key.IsPluginKey() && !key.IsLocalPersonalKey() && playbackItem.Title != "" {
		result := make(chan []frontend.ReleaseVariant, 1)
		menu = result
		go func() { result <- i.releaseVariants(r, scope, playbackItem) }()
	}
	planStarted := time.Now()
	plan, err := i.host.Sessions.Plan(planCtx, planBase)
	var variants []frontend.ReleaseVariant
	if menu != nil {
		variants = <-menu
	}
	listVersions := len(variants) > 1
	if err != nil && errors.Is(err, frontend.ErrVideoTranscodingDisabled) && detailSource != "" && version == "" {
		planBase.Intent.AudioSet, planBase.Intent.SubtitleSet = false, false
		planBase.Intent.Options.AudioStream, planBase.Intent.Options.SubtitleStream = -1, -1
		planBase.Intent.Options.BurnSubtitles = false
		plan, err = i.host.Sessions.Plan(planCtx, planBase)
	}
	var incompatible *frontend.NoCompatiblePathError
	if playback && version == "" && errors.As(err, &incompatible) && len(variants) > 1 && !variants[0].Pinned {
		planBase, plan, autoSwitchedRelease, version = i.tryCompatibleRelease(planCtx, r, scope, planBase, variants)
		if version != "" {
			err = nil
		}
	}
	timings.plan = time.Since(planStarted)
	if err != nil {
		err = i.host.UnreleasedPlaybackError(r.Context(), frontend.ItemRequest{Viewer: v, Device: dev, Key: key}, time.Now(), err)
		if errors.Is(err, frontend.ErrVersionUnavailable) && !intent.AllowVersionFallback {
			http.Error(w, "Version unavailable", http.StatusConflict)
		} else if i.protocol == "jellyfin" {
			i.playbackInfoFailure(w, r, v, "plan", err)
		} else if frontend.WritePlaybackSourceProblem(w, err, r.Header.Get("Accept-Language")) {
			return
		} else if noCompatibleStream(err) {
			i.playbackInfoFailure(w, r, v, "plan", err)
		} else if retryableMediaOpen(err) || errors.Is(err, frontend.ErrJobsBusy) {
			streamError(i.protocol, w, err, r.Header.Get("Accept-Language"))
		} else {
			http.Error(w, "Playback unavailable", 503)
		}
		return
	}
	if playback && (plan.Estimated || (channel == "" && plan.Media.Estimated)) {
		i.playbackInfoFailure(w, r, v, "plan", frontend.ErrNotAvailable)
		return
	}
	if !delivery.transcoding && plan.Decision.Kind == "transcode" {
		i.playbackInfoFailure(w, r, v, "transcoding disabled", frontend.ErrNotAvailable)
		return
	}
	// The version list's handle batch and track defaults depend only on the
	// variants, and the plan now settled that the list is sent: read them
	// while the session opens, the stream starts and subtitles arrive.
	var menuPrefetch *releaseMenuPrefetch
	if listVersions && !versionRequested && autoSwitchedRelease == "" {
		menuCtx, cancelMenu := context.WithCancel(r.Context())
		defer cancelMenu()
		menuPrefetch = i.prefetchReleaseMenu(r.WithContext(menuCtx), scope, key, titleLanguage, variants)
	}

	sourceID = ids.RatingKeyGUID(key)
	if channel != "" {
		sourceID = wireID
	} else if autoSwitchedRelease != "" {
		// Auto played a different release than it would have: identify it by
		// its scoped handle (the session was planned through it), never the
		// raw release id.
		sourceID = version
	} else if version != "" {
		sourceID = version
	} else if detailSource != "" {
		sourceID = detailSource
	}
	// A declared device profile is authoritative. Static-file clients without
	// one can use the generic static endpoint; Roku must follow the broker
	// decision instead of being told to direct-play an incompatible source.
	staticClient := !infuseCapped && jellyfinStaticPlayable(i.protocol, channel, opts) && !intent.DeclaredCaps
	// A static file cannot satisfy a request that the planner needs to scale.
	interleaveRemux := plan.Decision.RemuxesForMP4Interleave()
	staticPlayable := staticClient && !interleaveRemux && !caps.AndroidMobile(capability.Client) &&
		((opts.MaxWidth == 0 && opts.MaxHeight == 0) || plan.Decision.VideoCopy)
	media := plan.Media
	media.Estimated = media.Estimated || plan.Estimated
	source := i.mediaSourceDTO(sourceID, media)
	if !versionRequested && len(variants) == 1 && variants[0].Auto && variants[0].Info.Estimated {
		i.applyVersionMediaFacts(source, wireID, variants[0].DisplayMedia(0))
	}
	if versionRequested || autoSwitchedRelease != "" {
		source["Name"] = plannedMediaSourceName(plan)
	}
	if channel != "" || plan.Decision.Kind == "transcode" {
		// These streams are produced by Ether, even when their input is remote.
		source["IsRemote"] = false
	}
	if i.protocol == "jellyfin" && channel == "" && (!media.Estimated || staticClient) {
		// Infuse and Swiftfin direct-play a Jellyfin file with
		// GET /Videos/{id}/stream?Static=true. They do not open Path.
		// IsRemote true would tell Infuse that Path is an upstream URL to
		// fetch itself. Ether never publishes that URL.
		source["IsRemote"] = false
		source["Protocol"] = "File"
	}
	if plan.ETag != "" {
		source["ETag"] = plan.ETag
	}
	source["SupportsDirectPlay"], source["SupportsDirectStream"], source["SupportsTranscoding"] = plan.DirectPlay, plan.DirectStream, plan.Transcoding
	if interleaveRemux {
		source["SupportsDirectPlay"], source["SupportsDirectStream"] = false, false
	} else if staticPlayable {
		offerJellyfinStatic(source, opts)
	}
	source["IsInfiniteStream"] = channel != ""
	if channel != "" {
		i.shapeLiveMediaSource(source, sourceID, channelName, "", "", media, false)
	}
	for _, stream := range plan.Media.Streams {
		if media.Estimated {
			break
		}
		if stream.Type == "audio" && stream.Default {
			source["DefaultAudioStreamIndex"] = stream.Index
			break
		}
	}

	playID := ""
	if queued {
		i.rememberQueuedPlayback(r, v, key, dev, version, detailSource, sourceID, planBase)
	}
	if !playback && channel == "" && !interleaveRemux && (opts.DirectPlay || opts.DirectStream) {
		if path := i.lazySourceURL(r, credential, planBase); path != "" {
			source["Path"] = path
		}
	}
	if playback {
		timings.decision = string(plan.Decision.Kind)
		openStarted := time.Now()
		session, err := i.host.Sessions.Open(r.Context(), frontend.OpenRequest{Protocol: i.protocol, PlanID: plan.ID, Viewer: v, Device: dev})
		openedAt := time.Now()
		timings.open = openedAt.Sub(openStarted)
		if err != nil {
			if channel != "" {
				i.liveTuneError(w, r, err)
				return
			}
			if !jellyfinStaticFallback(err) || !staticPlayable {
				if i.protocol == "jellyfin" {
					i.playbackInfoFailure(w, r, v, "open", err)
				} else if frontend.WritePlaybackSourceProblem(w, err, r.Header.Get("Accept-Language")) {
					return
				} else if noCompatibleStream(err) {
					i.playbackInfoFailure(w, r, v, "open", err)
				} else if retryableMediaOpen(err) || errors.Is(err, frontend.ErrJobsBusy) {
					streamError(i.protocol, w, err, r.Header.Get("Accept-Language"))
				} else {
					http.Error(w, "Playback unavailable", 503)
				}
				return
			}
			if i.host.Log != nil {
				i.host.Log.Warn("jellyfin static PlaybackInfo open", "err", err)
			}
		} else {
			i.noteRenegotiatedFeature(frontend.SessionAccess{Viewer: v, Device: dev, Protocol: i.protocol}, key, session.ID, requested)
			i.introStarts.supersede(v.ID, dev.ID, session.ID)
			timings.session = session.ID
			i.rememberAnonymousSession(r, v, session.ID, key, channel, dev, version, detailSource, sourceID, planBase)
			if channel == "" {
				// The preferred subtitle lookup runs beside the stream start;
				// AddStartupSubtitle below claims it once the stream is up.
				frontend.BeginStartupSubtitle(r.Context(), i.host.Sessions, frontend.SessionAccess{Viewer: v, Device: dev, Protocol: i.protocol}, session.ID, &plan, requested, openedAt)
			}
			format := frontend.StreamDirect
			audioOnly := channel == "" && plan.Media.Video() == nil && plan.Media.HasPlayableMedia()
			findroidVideo := i.protocol == "jellyfin" && strings.EqualFold(product, "Findroid") && channel == "" && plan.Media.Video() != nil
			if channel != "" || interleaveRemux || (plan.Decision.Kind != "directplay" && ((i.protocol == "jellyfin" && intent.DeclaredCaps) || plan.Decision.Kind != "copy" || !plan.Decision.AudioCopy)) {
				if plan.HTTP && (!plan.HLS || audioOnly && !mbIsHLSContainer(plan.Decision.Container)) {
					format = frontend.StreamHTTP
				} else {
					format = frontend.StreamHLS
				}
			}
			if infuseCapped || (adaptiveHLS && plan.Media.Video() != nil && plan.HLS) {
				format = frontend.StreamHLS
			}
			// The progressive client requires an active playback demuxer. A
			// direct-file plan becomes HLS (copy remux where codecs allow it),
			// so all embedded text rides the same input read as the picture.
			if i.protocol == "jellyfin" && channel == "" && format == frontend.StreamDirect && (plan.Media.Size == 0 || plan.Media.Size > 32<<20) {
				progressive := false
				for _, p := range body.DeviceProfile.SubtitleProfiles {
					if p.Format == "ether-progressive-vtt" {
						progressive = true
					}
				}
				if progressive {
					for _, track := range plan.Media.Streams {
						if track.Type == "subtitle" && !track.External && frontend.IsTextSubtitle(track.Codec) {
							format = frontend.StreamHLS
							break
						}
					}
				}
			}
			// MediaBrowser clients seek within the HLS playlist to resume.
			// Keep the entire title on the timeline even with StartTimeTicks.
			fullTimeline := channel == "" && format == frontend.StreamHLS
			output := plan.Decision
			startStreamStarted := time.Now()
			streamRequest := frontend.StreamRequest{Format: format, Position: intent.Position, FullTimeline: fullTimeline, AdaptiveHLS: adaptiveHLS, StartedDecision: &output}
			url, err := i.host.Sessions.StartStream(r.Context(), frontend.SessionAccess{Viewer: v, Device: dev, Protocol: i.protocol}, session.ID, streamRequest)
			if err != nil && format == frontend.StreamHLS && staticPlayable {
				streamRequest = frontend.StreamRequest{Format: frontend.StreamDirect, Position: intent.Position}
				url, err = i.host.Sessions.StartStream(r.Context(), frontend.SessionAccess{Viewer: v, Device: dev, Protocol: i.protocol}, session.ID, streamRequest)
				if err == nil {
					format = frontend.StreamDirect
				}
			}
			timings.startStream = time.Since(startStreamStarted)
			timings.format = string(format)
			if err != nil {
				_ = i.host.Sessions.Stop(r.Context(), frontend.SessionAccess{Viewer: v, Device: dev, Protocol: i.protocol}, session.ID)
				if !jellyfinStaticFallback(err) || !staticPlayable {
					i.playbackInfoFailure(w, r, v, "start stream", err)
					return
				}
				if i.host.Log != nil {
					i.host.Log.Warn("jellyfin static PlaybackInfo stream", "err", err)
				}
			} else {
				i.rememberIntroStart(planBase, streamRequest, session.ID, url, requested)
				scopedURL := url
				if format == frontend.StreamDirect {
					if prefix, ok := r.Context().Value(prefixKey{}).(string); ok {
						url = prefix + url
					}
				}
				if format == frontend.StreamHLS {
					url = videoHLSURL(videoHLSItem(key, channel), url)
				}
				if channel != "" {
					if session.Media != nil {
						media = *session.Media
					}
					media = defaultLiveMediaInfo(media)
					source = i.mediaSourceDTO(sourceID, media)
					i.shapeLiveMediaSource(source, sourceID, channelName, session.ID, url, media, true)
				} else if subtitleService := i.host.Sessions; subtitleService != nil {
					subAccess := frontend.SessionAccess{Viewer: v, Device: dev, Protocol: i.protocol}
					subStarted := time.Now()
					subCtx := frontend.WithStartupTrackDeadline(r.Context(), requested, openedAt)
					plannedSubtitle := plan.SubtitleStream()
					frontend.AddStartupSubtitle(subCtx, subtitleService, subAccess, session.ID, &plan)
					timings.subtitle = time.Since(subStarted)
					selectedSubtitle := plan.SubtitleStream()
					media.Streams = plan.Media.Streams
					streams := i.mediaStreams(media.Streams)
					type subSlot struct {
						dtoIndex  int
						stream    frontend.StreamInfo
						delivery  frontend.SubtitleDelivery
						hlsReqIdx int
						vttReqIdx int
					}
					var slots []subSlot
					var reqs []frontend.SubtitleURLRequest
					n := -1
					subCaps := body.DeviceProfile.WithSubtitleDeclarations(capability.Client)
					for _, stream := range plan.Media.Streams {
						if mediaStreamKind(stream.Type) == "" {
							continue
						}
						n++
						if stream.Type != "subtitle" {
							continue
						}
						target := frontend.SubtitleTarget{
							SourceContainer: plan.Media.Container, Container: output.Container,
							Original:  format == frontend.StreamDirect,
							Rendition: format == frontend.StreamHLS,
						}
						selected := !target.Original && stream.Index == output.SubtitleStream
						target.Burn = selected && output.BurnSubtitles
						target.BurnText = target.Burn
						if !selected {
							// The mux maps only the selected subtitle.
							target.Container = ""
						}
						slot := subSlot{dtoIndex: n, stream: stream, hlsReqIdx: -1, vttReqIdx: -1,
							delivery: frontend.ResolveSubtitleDelivery(stream, subCaps, target)}
						// Infuse can select a carried text track in the master.
						// If the rendition is unavailable, use its declared method.
						infuseRendition := infuseCapped && format == frontend.StreamHLS && !stream.External && frontend.IsTextSubtitle(stream.Codec) &&
							(slot.delivery == frontend.SubtitleExternal || slot.delivery == frontend.SubtitleEmbedded)
						if slot.delivery == frontend.SubtitleRendition || infuseRendition {
							slot.hlsReqIdx = len(reqs)
							reqs = append(reqs, frontend.SubtitleURLRequest{Index: stream.Index, Format: "hls"})
						}
						if slot.delivery == frontend.SubtitleRendition || slot.delivery == frontend.SubtitleExternal {
							slot.vttReqIdx = len(reqs)
							reqs = append(reqs, frontend.SubtitleURLRequest{Index: stream.Index, Format: jellyfinTextFormat(dev, body.DeviceProfile, stream)})
						}
						slots = append(slots, slot)
					}
					var urls []string
					if len(reqs) > 0 {
						if batch, ok := subtitleService.(frontend.SubtitleURLBatch); ok {
							if got, err := batch.SubtitleURLs(r.Context(), subAccess, session.ID, reqs); err == nil && len(got) == len(reqs) {
								urls = got
							}
						}
						if urls == nil {
							urls = make([]string, len(reqs))
							for idx, req := range reqs {
								if u, e := subtitleService.SubtitleURL(r.Context(), subAccess, session.ID, req.Index, req.Format); e == nil {
									urls[idx] = u
								}
							}
						}
					}
					for _, slot := range slots {
						dto := streams[slot.dtoIndex].(map[string]any)
						if selectedSubtitle >= 0 && selectedSubtitle != plannedSubtitle {
							// Clients can read either the selected index or the
							// stream flag. A startup choice supersedes the file flag.
							dto["IsDefault"] = slot.stream.Index == selectedSubtitle
						}
						// A track the HLS stream carries as a rendition is
						// delivered there, as Jellyfin does for "Hls" clients.
						if slot.hlsReqIdx >= 0 && slot.hlsReqIdx < len(urls) && urls[slot.hlsReqIdx] != "" {
							dto["DeliveryMethod"] = "Hls"
							delete(dto, "DeliveryUrl")
							dto["IsTextSubtitleStream"] = true
							dto["SupportsExternalStream"] = !infuseCapped
							continue
						}
						if slot.delivery == frontend.SubtitleEmbedded {
							dto["DeliveryMethod"] = "Embed"
							delete(dto, "DeliveryUrl")
							dto["IsTextSubtitleStream"] = frontend.IsTextSubtitle(slot.stream.Codec)
							continue
						}
						if slot.delivery == frontend.SubtitleBurn && slot.stream.Index == output.SubtitleStream && output.BurnSubtitles && format != frontend.StreamDirect {
							dto["DeliveryMethod"] = "Encode"
							continue
						}
						if slot.vttReqIdx < 0 || slot.vttReqIdx >= len(urls) {
							continue
						}
						subtitleURL := urls[slot.vttReqIdx]
						if !strings.HasPrefix(subtitleURL, "/sessions/media/") || strings.ContainsAny(subtitleURL, "\r\n") {
							continue
						}
						dto["DeliveryUrl"] = subtitleURL
						dto["DeliveryMethod"] = "External"
						dto["IsTextSubtitleStream"] = true
						dto["SupportsExternalStream"] = true
					}
					if format == frontend.StreamHLS && capability.Client.HLSSelectTextAsEmbedded && media.Video() != nil {
						streams = jellyfinAndroidHLSStreams(streams, plan.Decision.AudioStream >= 0)
					}
					source["MediaStreams"] = streams
				}
				playID = session.ID
				if format == frontend.StreamDirect {
					if path := i.absoluteMediaURL(r, scopedURL); path != "" {
						source["Path"] = path
					} else if i.host.SurfaceURL == nil {
						// Older embedded hosts without a URL facade can still use the
						// broker's same-origin scoped path. Production uses verified URLs.
						source["Path"] = url
					}
				} else {
					if !plan.Decision.AudioCopy {
						source["SupportsDirectPlay"] = plan.DirectPlay
						source["SupportsDirectStream"] = plan.DirectStream
						delete(source, "Path")
					}
					if i.protocol == "jellyfin" && intent.DeclaredCaps {
						source["SupportsDirectPlay"] = false
						source["SupportsDirectStream"] = false
						// Jellyfin opens TranscodingUrl only when SupportsTranscoding
						// is true. Video conversion can be off while this stream copies
						// the original video into a supported container.
						if delivery.transcoding && plan.VideoTranscodingOff && plan.Decision.VideoCopy {
							source["SupportsTranscoding"] = true
						}
						if !findroidVideo || format != frontend.StreamHTTP {
							source["Protocol"] = "Http"
						}
						delete(source, "Path")
					}
					if interleaveRemux {
						source["SupportsTranscoding"] = true
						source["Protocol"] = "Http"
						delete(source, "Path")
					}
					if infuseCapped {
						source["SupportsDirectPlay"] = false
						source["SupportsDirectStream"] = false
						source["SupportsTranscoding"] = true
						source["IsRemote"] = false
						delete(source, "Path")
					}
					source["TranscodingUrl"] = url
					// Findroid 1.2 reads Path for an HTTP source. Its file
					// source builds a static URL without an .m3u8 suffix, so
					// ExoPlayer would select the progressive media source.
					if findroidVideo && format == frontend.StreamHLS {
						if path := i.absoluteMediaURL(r, scopedURL); path != "" {
							source["Protocol"] = "Http"
							source["Path"] = path
							source["SupportsDirectPlay"] = false
							source["SupportsDirectStream"] = false
						}
					}
					if format == frontend.StreamHTTP {
						source["TranscodingSubProtocol"] = "http"
						if c := plan.HTTPContainer; c != "" {
							source["TranscodingContainer"] = c
						} else if c := plan.Decision.Container; c != "" {
							source["TranscodingContainer"] = c
						}
					} else {
						source["TranscodingSubProtocol"] = "hls"
						if channel != "" {
							source["TranscodingContainer"] = "ts"
						} else if container := hlsContainerDTO(plan); container != "" {
							source["TranscodingContainer"] = container
						}
					}
				}
			}
		}
	}
	i.mediaSourceDialect(source)
	if i.protocol == "emby" {
		i.embyMediaSourceDTO(source, wireID, media)
	}
	if i.protocol == "jellyfin" {
		i.jellyfinMediaSourceDTO(source, media, channel != "")
		if body.DeviceProfile.AlwaysUseMostCompatibleTranscodingProfile {
			source["UseMostCompatibleTranscodingProfile"] = true
		}
		if name, _ := source["Name"].(string); name == "" && key != 0 {
			if titleName == "" {
				if title, ok := i.playbackTitle(r, v, key); ok {
					titleName = title.Title
				}
			}
			if titleName != "" {
				source["Name"] = titleName
			}
		}
	}
	if !media.Estimated && channel == "" {
		applyPlannedStreamIndexes(source, media, plan.Decision, plan.SubtitleStream())
	}
	// A version chosen by ID describes that copy, not Auto's stored tracks.
	if !versionRequested && len(variants) == 1 && variants[0].Auto {
		i.applyProbedAutoSource(r, v, playbackItem, source, variants[0])
	}
	sources := []any{source}
	if listVersions && !versionRequested && autoSwitchedRelease == "" {
		if alternatives := i.releaseVersionSourcesWith(r, scope, key, playbackItem, variants, source, menuPrefetch); alternatives != nil {
			sources = alternatives
		}
		timings.addMenu(menuPrefetch)
	} else if keepVersionMenu && len(variants) > 0 {
		alternatives := i.unselectedVersionSources(r, scope, key, playbackItem, variants, resolvedRelease)
		for _, raw := range alternatives {
			// Web's player can prefer another direct-play source over the
			// selected copy. Only that copy has this request's delivery plan.
			alternative := raw.(map[string]any)
			alternative["SupportsDirectPlay"] = false
			alternative["SupportsDirectStream"] = false
			alternative["SupportsTranscoding"] = false
		}
		sources = versionFirstSources(source, alternatives)
	}
	if channel == "" {
		playbackItem.Key = key
		for _, raw := range sources {
			file := raw.(map[string]any)
			i.completeFileSource(r, file, playbackItem, "")
			if i.protocol == "jellyfin" {
				delete(file, "Chapters")
			}
		}
		if playID != "" {
			i.subtitleLists.notePlay(v, key, dev.ID, sources, playID, intent.AudioSet || intent.SubtitleSet, time.Now())
		} else {
			i.subtitleLists.note(v, key, dev.ID, sources, !playback && media.Estimated, time.Now())
		}
	}
	jsonReply(w, map[string]any{"MediaSources": sources, "PlaySessionId": playID})
}

func (i *instance) liveStreamsOpen(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	if i.host.Sessions == nil || i.host.Capabilities == nil || i.host.LiveTV == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	var body playbackRequest
	if r.Body != nil && r.ContentLength != 0 {
		if decode(r, &body) != nil {
			http.Error(w, "Bad Request", 400)
			return
		}
	}
	r = tracePlaybackInfoBody(r, body)
	if values := route.Query(r.URL.Query(), "OpenToken"); len(values) == 1 && values[0] != "" {
		body.OpenToken = values[0]
	}
	if values := route.Query(r.URL.Query(), "ItemId"); len(values) == 1 && values[0] != "" {
		body.ItemId = values[0]
	}
	wireID := body.OpenToken
	if wireID == "" {
		wireID = body.ItemId
	}
	if wireID == "" {
		http.Error(w, "Bad Request", 400)
		return
	}
	channel, channelName := "", ""
	if _, e := ids.ParseGUID(ids.Programme, wireID); e == nil {
		p, e := i.host.LiveTV.ResolveProgrammeGUID(r.Context(), v, wireID, i.programmeLookupQuery(r))
		if e != nil || p.ChannelID == "" {
			http.NotFound(w, r)
			return
		}
		channel, channelName = p.ChannelID, p.Title
	} else {
		ch, e := i.host.LiveTV.ResolveChannelGUID(r.Context(), v, wireID)
		if e != nil || ch.ID == "" {
			http.NotFound(w, r)
			return
		}
		channel, channelName = ch.ID, ch.Name
	}
	dev := device(r)
	if values := route.Query(r.URL.Query(), "MaxStreamingBitrate"); len(values) == 1 {
		n, e := strconv.Atoi(values[0])
		if e != nil || n < 0 {
			http.Error(w, "Bad Request", 400)
			return
		}
		if n > 0 && (body.DeviceProfile.MaxStreamingBitrate == 0 || n < body.DeviceProfile.MaxStreamingBitrate) {
			body.DeviceProfile.MaxStreamingBitrate = n
		}
	}
	capability, err := i.host.Capabilities.Build(i.identityContext(r), frontend.CapabilityRequest{Viewer: v, Device: caps.DeviceInfo{Protocol: i.protocol, ClientID: dev.ID, Product: dev.Client, Platform: dev.Platform, DeviceName: dev.DeviceName, Version: dev.Version}, Profile: body.DeviceProfile, UserAgent: r.UserAgent()})
	if err != nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	allowed := true
	opts := frontend.DecideOptions{DirectPlay: queryBool(r, "EnableDirectPlay", boolValue(body.EnableDirectPlay, true)), DirectStream: queryBool(r, "EnableDirectStream", boolValue(body.EnableDirectStream, true)), AudioStream: -1, SubtitleStream: -1}
	intent := frontend.PlayIntent{Options: opts, AllowTranscoding: &allowed}
	liveReqStarted := time.Now()
	plan, err := i.host.Sessions.Plan(r.Context(), frontend.PlanRequest{Viewer: v, Device: dev, Protocol: i.protocol, Channel: channel, Caps: capability.Client, Intent: intent})
	if err != nil {
		i.liveTuneError(w, r, err)
		return
	}
	planDur := time.Since(liveReqStarted)
	openStarted := time.Now()
	session, err := i.host.Sessions.Open(r.Context(), frontend.OpenRequest{Protocol: i.protocol, PlanID: plan.ID, Viewer: v, Device: dev})
	if err != nil {
		i.liveTuneError(w, r, err)
		return
	}
	openDur := time.Since(openStarted)
	startHLSStarted := time.Now()
	url, err := i.host.Sessions.StartStream(r.Context(), frontend.SessionAccess{Viewer: v, Device: dev, Protocol: i.protocol}, session.ID, frontend.StreamRequest{Format: frontend.StreamHLS})
	if err != nil {
		_ = i.host.Sessions.Stop(r.Context(), frontend.SessionAccess{Viewer: v, Device: dev, Protocol: i.protocol}, session.ID)
		streamError(i.protocol, w, err, r.Header.Get("Accept-Language"))
		return
	}
	startHLSDur := time.Since(startHLSStarted)
	if i.host.Log != nil {
		i.host.Log.Info("mediabrowser start stream timing",
			"frontend", i.protocol,
			"session", session.ID,
			"format", string(frontend.StreamHLS),
			"plan_ms", planDur.Milliseconds(),
			"open_ms", openDur.Milliseconds(),
			"start_hls_ms", startHLSDur.Milliseconds(),
			"total_ms", time.Since(liveReqStarted).Milliseconds(),
		)
	}
	var media frontend.MediaInfo
	if session.Media != nil {
		media = *session.Media
	}
	media = defaultLiveMediaInfo(media)
	source := i.mediaSourceDTO(wireID, media)
	i.shapeLiveMediaSource(source, wireID, channelName, session.ID, videoHLSURL(videoHLSItem(0, channel), url), media, true)
	i.mediaSourceDialect(source)
	if i.protocol == "emby" {
		i.embyMediaSourceDTO(source, wireID, media)
	}
	if i.protocol == "jellyfin" {
		i.jellyfinMediaSourceDTO(source, media, true)
		if body.DeviceProfile.AlwaysUseMostCompatibleTranscodingProfile {
			source["UseMostCompatibleTranscodingProfile"] = true
		}
	}
	jsonReply(w, map[string]any{"MediaSource": source})
}

// liveStreamsMediaInfo returns the source of an already open, authorized live
// stream. Looking up metadata never opens another provider connection.
func (i *instance) liveStreamsMediaInfo(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	if i.host.Sessions == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	var body struct {
		LiveStreamId string `json:"LiveStreamId"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := decode(r, &body); err != nil && !errors.Is(err, io.EOF) {
			http.Error(w, "Bad Request", 400)
			return
		}
	}
	streamID := body.LiveStreamId
	if values := route.Query(r.URL.Query(), "LiveStreamId"); len(values) > 1 {
		http.Error(w, "Bad Request", 400)
		return
	} else if len(values) == 1 && values[0] != "" {
		streamID = values[0]
	}
	if streamID == "" {
		http.Error(w, "Bad Request", 400)
		return
	}
	access := frontend.SessionAccess{Viewer: v, Device: device(r), Protocol: i.protocol}
	sessions, err := i.host.Sessions.Sessions(r.Context(), access)
	if err != nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	for _, session := range sessions {
		if session.ID != streamID || session.Channel == "" {
			continue
		}
		url, err := i.host.Sessions.StartStream(r.Context(), access, streamID, frontend.StreamRequest{Format: frontend.StreamHLS})
		if err != nil {
			streamError(i.protocol, w, err, r.Header.Get("Accept-Language"))
			return
		}
		id, err := ids.StringGUID(ids.Channel, session.Channel)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		var media frontend.MediaInfo
		if session.Media != nil {
			media = *session.Media
		}
		media = defaultLiveMediaInfo(media)
		source := i.mediaSourceDTO(id, media)
		i.shapeLiveMediaSource(source, id, "", streamID, videoHLSURL(id, url), media, true)
		i.mediaSourceDialect(source)
		if i.protocol == "jellyfin" {
			i.jellyfinMediaSourceDTO(source, media, true)
		}
		if i.protocol == "emby" {
			i.embyMediaSourceDTO(source, id, media)
		}
		jsonReply(w, source)
		return
	}
	http.NotFound(w, r)
}

func (i *instance) liveStreamsClose(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	if i.host.Sessions == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	var body struct {
		LiveStreamId  string `json:"LiveStreamId"`
		PlaySessionId string `json:"PlaySessionId"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if e := decode(r, &body); e != nil && !errors.Is(e, io.EOF) {
			http.Error(w, "Bad Request", 400)
			return
		}
	}
	liveStreamID := body.LiveStreamId
	if values := route.Query(r.URL.Query(), "liveStreamId"); len(values) > 1 {
		http.Error(w, "Bad Request", 400)
		return
	} else if len(values) == 1 && values[0] != "" {
		liveStreamID = values[0]
	}
	if liveStreamID == "" {
		if values := route.Query(r.URL.Query(), "PlaySessionId"); len(values) == 1 && values[0] != "" {
			liveStreamID = values[0]
		} else {
			liveStreamID = body.PlaySessionId
		}
	}
	if liveStreamID == "" {
		http.Error(w, "Bad Request", 400)
		return
	}
	access := frontend.SessionAccess{Viewer: v, Device: device(r), Protocol: i.protocol}
	if err := i.host.Sessions.Stop(r.Context(), access, liveStreamID); err != nil && !errors.Is(err, frontend.ErrNotFound) {
		http.Error(w, "Unavailable", 503)
		return
	}
	if i.protocol == "emby" {
		w.WriteHeader(http.StatusOK)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (i *instance) mediaSourceDialect(source map[string]any) {
	if i.protocol != "emby" {
		return
	}
	// These Jellyfin properties are absent from Emby's pinned DTO.
	for _, key := range []string{"ETag", "GenPtsInput", "HasSegments", "IgnoreDts", "IgnoreIndex", "MediaAttachments"} {
		delete(source, key)
	}
	if streams, ok := source["MediaStreams"].([]any); ok {
		for _, stream := range streams {
			if dto, ok := stream.(map[string]any); ok {
				delete(dto, "IsOriginal")
			}
		}
	}
}

// mediaSourceDTO describes the operations this frontend offers, not an
// upstream URL. Compatibility is filled in only from the broker's plan.
func mediaSourceDTO(id string, media frontend.MediaInfo) map[string]any {
	source := map[string]any{
		"Id": id, "Container": media.Container, "RunTimeTicks": media.Duration.Nanoseconds() / 100,
		"Protocol": "Http", "Type": "Default", "IsRemote": true, "ReadAtNativeFramerate": false, "IgnoreDts": false, "IgnoreIndex": false, "GenPtsInput": false,
		"SupportsDirectPlay": false, "SupportsDirectStream": false, "SupportsTranscoding": false, "IsInfiniteStream": false,
		// Jellyfin's strict SDK requires a boolean. Until the broker exposes
		// version-scoped marker status, use the conservative false fallback.
		"RequiresOpening": false, "RequiresClosing": false, "RequiresLooping": false, "SupportsProbing": !media.Estimated && len(media.Streams) > 0, "TranscodingSubProtocol": "http", "HasSegments": false,
		"Formats": []string{}, "MediaAttachments": []any{}, "RequiredHttpHeaders": map[string]string{}, "MediaStreams": mediaStreams(publishedMediaStreams(media)),
	}
	if rate := (frontend.ReleaseVariant{Info: media}).DisplayBitrateKbps(0); rate > 0 {
		source["Bitrate"] = rate * 1000
	}
	if size := mediaSourceSize(media); size > 0 {
		source["Size"] = size
	}
	if !media.Estimated {
		addChapters(source, media)
	}
	return source
}

func mediaSourceSize(media frontend.MediaInfo) int64 {
	return quality.VersionPayloadSize(0, media)
}

func (i *instance) mediaSourceDTO(id string, media frontend.MediaInfo) map[string]any {
	source := mediaSourceDTO(id, media)
	source["MediaStreams"] = i.mediaStreams(publishedMediaStreams(media))
	return source
}

func publishedMediaStreams(media frontend.MediaInfo) []frontend.StreamInfo {
	if media.SyntheticBitrate || media.SyntheticVideoCodec {
		media = (frontend.ReleaseVariant{Info: media}).DisplayMedia(0)
	}
	if !frontend.HideEstimatedAudioTracks(media) {
		return media.Streams
	}
	return slices.DeleteFunc(slices.Clone(media.Streams), func(stream frontend.StreamInfo) bool {
		return stream.Type == "audio"
	})
}

func (i *instance) mediaStreams(streams []frontend.StreamInfo) []any {
	out := mediaStreams(streams)
	n := 0
	for _, stream := range streams {
		if mediaStreamKind(stream.Type) == "" {
			continue
		}
		dto := out[n].(map[string]any)
		if i.protocol == "emby" {
			i.embyMediaStreamDTO(dto, stream)
		} else if i.protocol == "jellyfin" {
			publishedLanguage, _ := dto["Language"].(string)
			if stream.Type == "audio" && (strings.TrimSpace(publishedLanguage) == "" || strings.EqualFold(publishedLanguage, "undetermined")) {
				stream.Language = "und"
				dto["Language"] = stream.Language
			}
			i.jellyfinStreamDTO(dto, stream)
		}
		n++
	}
	return out
}

// mediaStreamKind maps a probe stream type to its MediaBrowser kind, or
// "" for streams (data, attachments) that have none.
func mediaStreamKind(t string) string {
	return map[string]string{"video": "Video", "audio": "Audio", "subtitle": "Subtitle"}[t]
}

func mediaStreams(streams []frontend.StreamInfo) []any {
	out := make([]any, 0, len(streams))
	for _, s := range streams {
		kind := mediaStreamKind(s.Type)
		if kind == "" {
			// MediaStream.Type is a required enum in the Jellyfin SDK;
			// an empty value fails decoding of the whole item (#614).
			// Data/attachment streams have no MediaBrowser kind.
			continue
		}
		m := map[string]any{"Index": s.Index, "Type": kind, "Language": s.Language, "IsDefault": s.Default, "IsForced": s.Forced, "IsExternal": s.External, "Width": s.Width, "Height": s.Height, "Channels": s.Channels, "IsInterlaced": s.Interlaced, "IsHearingImpaired": false, "IsOriginal": false, "IsTextSubtitleStream": false, "SupportsExternalStream": false}
		if s.Codec != "" {
			m["Codec"] = s.Codec
		}
		if s.DefaultDisposition != nil {
			m["IsDefault"] = *s.DefaultDisposition
		}
		if s.ForcedDisposition != nil {
			m["IsForced"] = *s.ForcedDisposition
		}
		if s.HearingImpaired != nil {
			m["IsHearingImpaired"] = *s.HearingImpaired
		}
		if s.Type == "audio" || s.Type == "subtitle" {
			effective := frontend.DescribeTrack(s)
			if effective.Language() != "" && effective.Language() != wirelanguage.Canonical(s.Language) {
				m["Language"] = effective.Language()
			}
			if s.Type == "subtitle" {
				code, _ := m["Language"].(string)
				m["Language"] = subtitleLanguageCode(code)
				m["IsForced"] = effective.Partial
				m["IsHearingImpaired"] = streamFlag(effective.SDH, s.HearingImpaired)
			}
		}
		if s.Original != nil {
			m["IsOriginal"] = *s.Original
		}
		if s.Profile != "" {
			m["Profile"] = s.Profile
		}
		if s.Title != "" {
			m["Title"] = s.Title
		}
		if s.Level > 0 {
			m["Level"] = s.Level
		}
		if s.FrameRate > 0 {
			m["RealFrameRate"] = s.FrameRate
		}
		if s.BitDepth > 0 {
			m["BitDepth"] = s.BitDepth
		}
		if s.SampleRate > 0 {
			m["SampleRate"] = s.SampleRate
		}
		if s.BitrateKbps > 0 {
			m["BitRate"] = s.BitrateKbps * 1000
		}
		if s.ChannelLayout != "" {
			m["ChannelLayout"] = s.ChannelLayout
		}
		out = append(out, m)
	}
	return out
}

func addChapters(source map[string]any, media frontend.MediaInfo) {
	if len(media.Chapters) > 0 || media.ChaptersProbed {
		source["Chapters"] = chapterDTOs(media.Chapters)
	}
}

func chapterDTOs(known []frontend.Chapter) []any {
	chapters := make([]any, 0, len(known))
	for _, chapter := range known {
		entry := map[string]any{"StartPositionTicks": chapter.Start.Nanoseconds() / 100, "ImageDateModified": wireTime(time.Time{})}
		if chapter.Title != "" {
			entry["Name"] = chapter.Title
		}
		chapters = append(chapters, entry)
	}
	return chapters
}
func (i *instance) playbackRoutes() error {
	if err := i.router.Handle("GET", "/Items/{id}/ThumbnailSet", http.HandlerFunc(i.thumbnailSet)); err != nil {
		return err
	}
	if err := i.router.Handle("GET", "/Playback/BitrateTest", http.HandlerFunc(i.bitrateTest)); err != nil {
		return err
	}
	for _, method := range []string{"GET", "HEAD"} {
		if err := i.router.Handle(method, "/Items/{id}/Images/Thumbnail", http.HandlerFunc(i.thumbnailFrame)); err != nil {
			return err
		}
		if err := i.router.Handle(method, "/Videos/{id}/index.bif", http.HandlerFunc(i.trickplayBIF)); err != nil {
			return err
		}
		if err := i.router.Handle(method, trickplaySheetRoute, http.HandlerFunc(i.trickplayImage)); err != nil {
			return err
		}
		if err := i.router.Handle(method, "/Videos/{id}/CatchUp/{session}/{file}", http.HandlerFunc(i.catchUpStream)); err != nil {
			return err
		}
		if err := i.router.Handle(method, "/Videos/{id}/{name}", http.HandlerFunc(i.streamAlias)); err != nil {
			return err
		}
		if i.protocol == "jellyfin" {
			if err := i.router.Handle(method, hlsRenditionAlias, http.HandlerFunc(i.streamAlias)); err != nil {
				return err
			}
		}
		for _, pattern := range []string{videoHLSSegments, videoHLSLegacy, videoHLSJoined} {
			if err := i.router.Handle(method, pattern, http.HandlerFunc(i.serveVideoHLS)); err != nil {
				return err
			}
		}
		if err := i.router.Handle(method, "/Audio/{id}/{name}", http.HandlerFunc(i.streamAlias)); err != nil {
			return err
		}
		if err := i.router.Handle(method, "/Items/{id}/Download", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			i.serveItemFile(w, r, true)
		})); err != nil {
			return err
		}
		if err := i.router.Handle(method, "/Items/{id}/File", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			i.serveItemFile(w, r, false)
		})); err != nil {
			return err
		}
	}
	if err := i.router.Handle("GET", "/MediaSegments/{itemId}", http.HandlerFunc(i.mediaSegments)); err != nil {
		return err
	}
	if err := i.router.Handle("GET", "/Items/{id}/RemoteSearch/Subtitles/{language}", http.HandlerFunc(i.remoteSubtitles)); err != nil {
		return err
	}
	if err := i.router.Handle("POST", "/Items/{id}/RemoteSearch/Subtitles/{subtitleId}", http.HandlerFunc(i.downloadSubtitle)); err != nil {
		return err
	}
	for _, entry := range []struct {
		path    string
		stopped bool
	}{{"/Sessions/Playing", false}, {"/Sessions/Playing/Progress", false}, {"/Sessions/Playing/Stopped", true}} {
		stop := entry.stopped
		started := entry.path == "/Sessions/Playing"
		if err := i.router.Handle("POST", entry.path, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { i.timeline(w, r, stop, started) })); err != nil {
			return err
		}
	}
	if err := i.router.Handle("POST", "/Sessions/Playing/Ping", http.HandlerFunc(i.playingPing)); err != nil {
		return err
	}
	for _, path := range []string{"/Users/{userId}/PlayingItems/{itemId}", "/PlayingItems/{itemId}"} {
		itemPath := path
		if err := i.router.Handle("POST", itemPath, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { i.timeline(w, r, false, true) })); err != nil {
			return err
		}
		if err := i.router.Handle("POST", itemPath+"/Progress", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { i.timeline(w, r, false, false) })); err != nil {
			return err
		}
		if err := i.router.Handle("DELETE", itemPath, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { i.timeline(w, r, true, false) })); err != nil {
			return err
		}
	}
	if err := i.router.Handle("POST", "/Items/{id}/PlaybackInfo", http.HandlerFunc(i.playbackInfo)); err != nil {
		return err
	}
	if err := i.router.Handle("POST", "/LiveStreams/Open", http.HandlerFunc(i.liveStreamsOpen)); err != nil {
		return err
	}
	if err := i.router.Handle("POST", "/LiveStreams/MediaInfo", http.HandlerFunc(i.liveStreamsMediaInfo)); err != nil {
		return err
	}
	if err := i.router.Handle("POST", "/LiveStreams/Close", http.HandlerFunc(i.liveStreamsClose)); err != nil {
		return err
	}
	for _, method := range []string{"GET", "HEAD"} {
		if err := i.router.Handle(method, "/sessions/lazy/{path...}", http.HandlerFunc(i.lazyMedia)); err != nil {
			return err
		}
		if err := i.router.Handle(method, "/sessions/media/{path...}", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mediasafety.SetHeaders(w)
			if i.host.Sessions == nil {
				http.Error(w, "Unavailable", 503)
				return
			}
			i.serveSessionMedia(w, r)
		})); err != nil {
			return err
		}
	}
	return nil
}

type timelineRequest struct {
	AudioStreamIndex, SubtitleStreamIndex              *int
	PlaySessionId, LiveStreamId, ItemId, MediaSourceId string
	EventName                                          string
	PositionTicks, RunTimeTicks                        json.Number
	IsPaused, Failed                                   bool
}

func (i *instance) playingPing(w http.ResponseWriter, r *http.Request) {
	v, credential, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	if i.host.Sessions == nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	var id string
	switch values := route.Query(r.URL.Query(), "PlaySessionId"); len(values) {
	case 1:
		id = values[0]
	case 0:
	default:
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	if id == "" && r.Body != nil && r.ContentLength != 0 {
		var body struct{ PlaySessionId string }
		if err := decode(r, &body); err != nil && !errors.Is(err, io.EOF) {
			http.Error(w, "Bad Request", http.StatusBadRequest)
			return
		}
		id = body.PlaySessionId
	}
	if strings.TrimSpace(id) == "" {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	if clip := i.introExtraKey(timelineRequest{ItemId: id, MediaSourceId: id}, credential); clip != 0 {
		i.introProgress(r, v, clip)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	access := frontend.SessionAccess{Viewer: v, Device: device(r), Protocol: i.protocol}
	// A late ping is harmless. The playback manager owns the timeout.
	_ = i.host.Sessions.KeepAlive(r.Context(), access, id)
	w.WriteHeader(http.StatusNoContent)
}

func (i *instance) timeline(w http.ResponseWriter, r *http.Request, stopped, started bool) {
	v, credential, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	var body timelineRequest
	if r.Body != nil && r.ContentLength != 0 {
		if err := decode(r, &body); err != nil && !errors.Is(err, io.EOF) {
			http.Error(w, "Bad Request", 400)
			return
		}
	}
	if pathItem := r.PathValue("itemId"); pathItem != "" {
		body.ItemId = pathItem
	}
	if body.PlaySessionId == "" && body.LiveStreamId != "" {
		body.PlaySessionId = body.LiveStreamId
	}
	if clip := i.introExtraKey(body, credential); clip != 0 {
		if !stopped && !body.IsPaused {
			i.introProgress(r, v, clip)
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if timelineThemeItem(body) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if i.host.Sessions == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	if i.catchUpTimeline(w, r, v, body, stopped) {
		return
	}
	if i.protocol == "jellyfin" && body.LiveStreamId == "" && !timelineLiveItem(body) {
		body.PlaySessionId = canonicalPlaySessionID(body.PlaySessionId)
	}
	i.introFeatureTimeline(r, v, &body, stopped, started)
	// One out-of-range tick field must not drop the whole report (#1315).
	// Clients send -1 for "position unknown" while live, paused or before a
	// seek. An unknown runtime is treated like an omitted one. An unknown
	// position keeps the stored resume point (0 would reset it), so only a
	// stop is still applied.
	ticks, posErr := timelineTicks(body.PositionTicks)
	runtime, runErr := timelineTicks(body.RunTimeTicks)
	if posErr != nil || runErr != nil {
		i.debugTimelineTicks(r, body)
	}
	if runErr != nil {
		runtime = 0
	}
	access := frontend.SessionAccess{Viewer: v, Device: device(r), Protocol: i.protocol}
	// A Jellyfin start with an unknown position still identifies a player
	// start. The zero placeholder leaves the stored resume point alone.
	jellyfinStartWithoutPosition := i.protocol == "jellyfin" && started && body.PositionTicks == "-1"
	if (posErr != nil && !jellyfinStartWithoutPosition && !(stopped && body.Failed)) || (!started && !stopped && body.PositionTicks == "") {
		if stopped && body.PlaySessionId != "" {
			if err := i.host.Sessions.Stop(r.Context(), access, body.PlaySessionId); err != nil && !errors.Is(err, frontend.ErrNotFound) {
				http.Error(w, "Unavailable", 503)
				return
			}
		} else if !stopped && body.PlaySessionId != "" {
			_ = i.host.Sessions.KeepAlive(r.Context(), access, body.PlaySessionId)
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if item, ok := timelineItem(body); ok || !stopped {
		i.noteAnonymousTimeline(r, v, access.Device, item, stopped)
		i.subtitleLists.report(v, item, access.Device.ID, body.PlaySessionId, body.AudioStreamIndex, body.SubtitleStreamIndex, stopped, time.Now())
	}
	state := "playing"
	if body.IsPaused {
		state = "paused"
	}
	if stopped {
		state = "stopped"
	}
	report := frontend.Timeline{Started: started, UserAction: started || stopped || isMediaBrowserUserActionEvent(body.EventName), SourceError: stopped && body.Failed, PlaybackID: body.PlaySessionId, Position: time.Duration(ticks) * 100 * time.Nanosecond, Duration: time.Duration(runtime) * 100 * time.Nanosecond, State: state}
	if !started && !stopped {
		report.AudioStreamIndex = body.AudioStreamIndex
		report.SubtitleStreamIndex = body.SubtitleStreamIndex
		report.AllowStaleTrackIndices = !strings.EqualFold(body.EventName, "AudioTrackChange") &&
			!strings.EqualFold(body.EventName, "SubtitleTrackChange")
	}
	recorded := false
	if body.PlaySessionId != "" {
		err = i.host.Sessions.Report(r.Context(), access, body.PlaySessionId, report)
		if err == nil {
			recorded = true
			if stopped {
				if err = i.host.Sessions.Stop(r.Context(), access, body.PlaySessionId); err != nil && !errors.Is(err, frontend.ErrNotFound) {
					http.Error(w, "Unavailable", 503)
					return
				}
			}
		} else if !errors.Is(err, frontend.ErrNotFound) {
			i.logTimelineReportError(r, "session", err)
			http.Error(w, "Unavailable", 503)
			return
		}
	}
	if !recorded {
		if timelineLiveItem(body) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		item, ok := timelineItem(body)
		if !ok && (body.ItemId != "" || body.MediaSourceId != "") {
			// Version rows can report their scoped source id as the item.
			if scope, e := i.versionScope(r, v); e == nil {
				sourceID := body.ItemId
				if sourceID == "" {
					sourceID = body.MediaSourceId
				}
				item, _, _, e = i.resolvePlaybackSource(r, scope, 0, sourceID)
				if e != nil {
					item, _ = i.resolveStaleSource(r, scope, sourceID)
				}
				ok = item != 0
			}
		}
		if !ok {
			http.Error(w, "Bad Request", 400)
			return
		}
		if body.MediaSourceId != "" {
			sourceKey, err := ids.ParseRatingKeyGUID(body.MediaSourceId)
			report.DefaultSource = err == nil && sourceKey == item
			if !report.DefaultSource {
				report.MediaSourceHandle = body.MediaSourceId
			}
		} else if body.ItemId != "" {
			if sourceKey, err := ids.ParseRatingKeyGUID(body.ItemId); err != nil || sourceKey != item {
				report.MediaSourceHandle = body.ItemId
			}
		}
		progress, ok := i.host.Sessions.(frontend.ItemProgress)
		if !ok {
			http.Error(w, "Unavailable", 503)
			return
		}
		if err = progress.ReportItemProgress(r.Context(), access, item, report); err != nil {
			if errors.Is(err, frontend.ErrNotFound) {
				if i.protocol == "jellyfin" {
					i.logUnappliedTimeline(r, access, item, body.PlaySessionId)
					w.WriteHeader(http.StatusNoContent)
				} else {
					http.NotFound(w, r)
				}
				return
			}
			if errors.Is(err, frontend.ErrUnauthorized) {
				http.Error(w, "Unauthorized", 401)
				return
			}
			i.logTimelineReportError(r, "item", err)
			http.Error(w, "Unavailable", 503)
			return
		}
	}
	if started {
		i.creditPlay(r, v, body.ItemId)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (i *instance) logTimelineReportError(r *http.Request, scope string, err error) {
	if i.host.Log != nil && i.host.Log.Enabled(r.Context(), slog.LevelDebug) {
		i.host.Log.DebugContext(r.Context(), "playback timeline report failed", "scope", scope, "error", logredact.String(err.Error()))
	}
}

func canonicalPlaySessionID(id string) string {
	compact := id
	if len(id) == 36 && id[8] == '-' && id[13] == '-' && id[18] == '-' && id[23] == '-' {
		compact = strings.ReplaceAll(id, "-", "")
	}
	if len(compact) == 32 {
		if _, err := hex.DecodeString(compact); err == nil {
			return strings.ToLower(compact)
		}
	}
	return id
}

func timelineThemeItem(body timelineRequest) bool {
	return themeParentID(body.ItemId) != "" || themeParentID(body.MediaSourceId) != ""
}

func timelineLiveItem(body timelineRequest) bool {
	for _, value := range []string{body.ItemId, body.MediaSourceId} {
		if value == "" {
			continue
		}
		if _, err := ids.ParseGUID(ids.Channel, value); err == nil {
			return true
		}
		if _, err := ids.ParseGUID(ids.Programme, value); err == nil {
			return true
		}
	}
	return false
}

func timelineTicks(value json.Number) (int64, error) {
	if value == "" {
		return 0, nil
	}
	ticks, err := value.Int64()
	if err != nil || !validPositionTicks(ticks) {
		return 0, frontend.ErrNotAvailable
	}
	return ticks, nil
}

// debugTimelineTicks names the tick values a progress report carried when
// one was out of range, so triage needs no packet capture.
func (i *instance) debugTimelineTicks(r *http.Request, body timelineRequest) {
	if i.host.Log == nil || !i.host.Log.Enabled(r.Context(), slog.LevelDebug) {
		return
	}
	i.host.Log.DebugContext(r.Context(), "progress report tick value out of range", "frontend", i.protocol, "position_ticks", string(body.PositionTicks), "runtime_ticks", string(body.RunTimeTicks), "play_session", body.PlaySessionId != "")
}

func validPositionTicks(ticks int64) bool {
	return ticks >= 0 && ticks <= (1<<63-1)/100
}

// timelineItem prefers the item id. A file-shaped MediaSourceId is the same
// rating-key GUID, which Infuse sends when it did not open a broker session.
func timelineItem(body timelineRequest) (frontend.RatingKey, bool) {
	for _, value := range []string{body.ItemId, body.MediaSourceId} {
		if value == "" {
			continue
		}
		key, err := ids.ParseRatingKeyGUID(value)
		if err == nil && key != 0 {
			return key, true
		}
	}
	return 0, false
}

func retryableMediaOpen(err error) bool {
	return errors.Is(err, frontend.ErrPreparing) || errors.Is(err, frontend.ErrPrepareSlow) || errors.Is(err, frontend.ErrDownloadQueued)
}

func noCompatibleStream(err error) bool {
	if retryableMediaOpen(err) || errors.Is(err, frontend.ErrJobsBusy) {
		return false
	}
	var noPath *frontend.NoCompatiblePathError
	return errors.As(err, &noPath) || errors.Is(err, frontend.ErrNotFound) || errors.Is(err, frontend.ErrNotAvailable) || errors.Is(err, frontend.ErrSourceGone)
}

func (i *instance) playbackInfoFailure(w http.ResponseWriter, r *http.Request, v *frontend.Viewer, stage string, err error) {
	dev := device(r)
	roku32 := isJellyfinRoku(dev) && (dev.Version == "" || strings.HasPrefix(dev.Version, "3.2."))
	if i.protocol == "jellyfin" && roku32 && (noCompatibleStream(err) || errors.Is(err, frontend.ErrUnreleased)) {
		// Roku 3.2.4's postJson parses any nonempty JSON body, then its
		// default-subtitle path indexes MediaSources[0]. An empty body
		// makes the task take its existing playback-info error branch.
		if i.host.Log != nil {
			i.host.Log.Warn("PlaybackInfo failed", "protocol", i.protocol, "stage", stage, "err", err)
		}
		w.Header().Set("X-Application-Error-Code", "NoCompatibleStream")
		w.WriteHeader(http.StatusUnprocessableEntity)
		return
	}
	i.playbackInfoError(w, v, stage, err, r.Header.Get("Accept-Language"))
}

// PlaybackInfo errors must be successful protocol responses: jellyfin-web
// reads ErrorCode only on a resolved request, and otherwise shows its generic
// network error. Admission failures retain 503 and Retry-After so clients
// can retry once capacity returns. Keep failure stages in server diagnostics.
func (i *instance) playbackInfoError(w http.ResponseWriter, v *frontend.Viewer, stage string, err error, languages ...string) {
	if i.host.Log != nil {
		i.host.Log.Warn("PlaybackInfo failed", "protocol", i.protocol, "stage", stage, "err", err)
	}
	var serverLimit *frontend.ServerStreamLimitError
	serverFull := errors.As(err, &serverLimit)
	if (i.protocol != "jellyfin" && !serverFull && !noCompatibleStream(err)) || errors.Is(err, frontend.ErrSessionBusy) || errors.Is(err, frontend.ErrTranscodeCapacity) || retryableMediaOpen(err) || errors.Is(err, frontend.ErrJobsBusy) {
		if errors.Is(err, frontend.ErrVideoTranscodingDisabled) {
			// Emby and the pass-through cases get the viewer's own wording too.
			http.Error(w, frontend.VideoTranscodingOffMessage(i.host.ViewerPolicy, v), http.StatusUnprocessableEntity)
			return
		}
		streamError(i.protocol, w, err, languages...)
		return
	}
	code := "NoCompatibleStream"
	if serverFull || errors.Is(err, frontend.ErrUnauthorized) {
		code = "NotAllowed"
	} else if errors.Is(err, frontend.ErrStreamLimit) {
		code = "RateLimitExceeded"
	}
	body := map[string]any{"MediaSources": []any{}, "PlaySessionId": "", "ErrorCode": code}
	var bedtime *frontend.ErrBedtime
	var reqLang *frontend.RequiredAudioLanguageError
	if msg := frontend.PlaybackWithoutConversionMessage(err, languages...); msg != "" {
		body["Message"] = msg
	} else if _, _, msg := frontend.PlaybackSourceProblem(err, languages...); msg != "" {
		if i.protocol == "jellyfin" {
			msg = frontend.PlaybackSourceProblemText(err, languages...)
		}
		body["Message"] = msg
	} else if serverFull {
		body["Message"] = frontend.PlaybackUnavailableMessage(languages...)
	} else if errors.As(err, &bedtime) {
		body["Message"] = bedtime.Error()
	} else if errors.Is(err, frontend.ErrVideoTranscodingDisabled) {
		body["Message"] = frontend.VideoTranscodingOffMessage(i.host.ViewerPolicy, v)
	} else if errors.As(err, &reqLang) {
		body["Message"] = reqLang.Error()
	}
	jsonReply(w, body)
}

func directFilePath(path string) bool {
	return strings.HasPrefix(path, "/sessions/media/") && strings.HasSuffix(path, "/file") && !strings.ContainsAny(path, "\r\n?#")
}

// streamAlias translates client-generated URLs into broker-owned, scoped URLs.
func (i *instance) streamAlias(w http.ResponseWriter, r *http.Request) {
	if parentID := themeParentID(r.PathValue("id")); parentID != "" {
		name := strings.ToLower(r.PathValue("name"))
		if name != "stream" && name != "stream.m4a" && name != "stream.mp3" && name != "universal" {
			http.NotFound(w, r)
			return
		}
		mediasafety.SetHeaders(w)
		if i.protocol == "emby" && queryBool(r, "Static", false) && (name == "stream" || strings.HasPrefix(name, "stream.")) {
			w = &embyStaticResponse{ResponseWriter: w}
		}
		r.SetPathValue("id", parentID)
		i.themeStream(w, r)
		return
	}
	mediasafety.SetHeaders(w)
	name := strings.ToLower(r.PathValue("name"))
	if i.protocol == "emby" && queryBool(r, "Static", false) && (name == "stream" || strings.HasPrefix(name, "stream.")) {
		w = &embyStaticResponse{ResponseWriter: w}
	}
	viewer, credential, err := i.viewer(r)
	if err != nil || viewer == nil {
		// A stream alias with no credential at all is answered from a
		// session the viewer just opened from this peer (anonymousStreamKey
		// is set by the middleware). Anything else stays 401.
		if _, anonymous := r.Context().Value(anonymousStreamKey{}).(bool); anonymous && (i.serveGrantedExtra(w, r, name) || i.serveAnonymousStream(w, r, name)) {
			return
		}
		http.Error(w, "Unauthorized", 401)
		return
	}
	if key, keyErr := ids.ParseRatingKeyGUID(r.PathValue("id")); keyErr == nil && key.Kind() == frontend.KindExtra {
		streamName := strings.ToLower(r.PathValue("name"))
		if streamName == "stream" || strings.HasPrefix(streamName, "stream.") {
			i.serveExtra(w, r, viewer, key)
			return
		}
	}
	if i.host.Sessions == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	key, err := ids.ParseRatingKeyGUID(r.PathValue("id"))
	channel := ""
	version := ""
	detailSource, expectedETag := "", ""
	var versionScope frontend.VersionScope
	if err != nil {
		versionScope, err = i.versionScope(r, viewer)
		if err == nil {
			if target, kind, tag, e := i.resolvePlaybackSource(r, versionScope, 0, r.PathValue("id")); e == nil && target != 0 {
				key = target
				if kind == "detail" {
					detailSource, expectedETag = r.PathValue("id"), tag
				} else {
					version = r.PathValue("id")
				}
			} else if staleItem, staleVersion := i.resolveStaleSource(r, versionScope, r.PathValue("id")); staleItem != 0 {
				if staleVersion {
					http.Error(w, "Version unavailable", http.StatusConflict)
					return
				}
				key = staleItem
			}
		}
		if key == 0 && version == "" && detailSource == "" {
			if i.host.LiveTV == nil {
				http.NotFound(w, r)
				return
			}
			ch, e := i.host.LiveTV.ResolveChannelGUID(r.Context(), viewer, r.PathValue("id"))
			if e != nil || ch.ID == "" {
				http.NotFound(w, r)
				return
			}
			channel, key = ch.ID, 0
		}
	}
	format := frontend.StreamDirect
	switch {
	case r.PathValue("rendition") != "":
		format = frontend.StreamHLS
	case name == "stream", strings.HasPrefix(name, "stream."), name == "universal":
	case name == "master.m3u8", name == "main.m3u8":
		format = frontend.StreamHLS
	default:
		http.NotFound(w, r)
		return
	}
	if channel == "" && key != 0 && key.Kind() != frontend.KindExtra {
		item, ok := i.authorizePlaybackItem(r, viewer, key)
		if !ok {
			http.NotFound(w, r)
			return
		}
		if name == "universal" && key.IsPluginKey() && mbIsBookItem(item) {
			http.NotFound(w, r)
			return
		}
	}
	vals := route.Query(r.URL.Query(), "PlaySessionId")
	if len(vals) > 1 {
		http.Error(w, "Bad Request", 400)
		return
	}
	if len(vals) == 0 || vals[0] == "" {
		liveVals := route.Query(r.URL.Query(), "LiveStreamId")
		if len(liveVals) > 1 {
			http.Error(w, "Bad Request", 400)
			return
		}
		if len(liveVals) == 1 && liveVals[0] != "" {
			vals = liveVals
		}
	}
	sourceIDs := route.Query(r.URL.Query(), "MediaSourceId")
	if len(sourceIDs) > 1 {
		http.Error(w, "Bad Request", 400)
		return
	}
	if len(sourceIDs) == 1 && sourceIDs[0] != "" && !strings.EqualFold(sourceIDs[0], r.PathValue("id")) {
		if sourceKey, e := ids.ParseRatingKeyGUID(sourceIDs[0]); e != nil || sourceKey != key || channel != "" {
			if channel != "" || (version != "" && !sameVersionHandle(version, sourceIDs[0])) || (detailSource != "" && !sameVersionHandle(detailSource, sourceIDs[0])) {
				http.NotFound(w, r)
				return
			}
			if version == "" && detailSource == "" {
				versionScope, err = i.versionScope(r, viewer)
				if err != nil {
					http.NotFound(w, r)
					return
				}
				target, kind, tag, e := i.resolvePlaybackSource(r, versionScope, key, sourceIDs[0])
				if e != nil || target != key {
					if staleItem, staleVersion := i.resolveStaleSource(r, versionScope, sourceIDs[0]); staleItem == key {
						if staleVersion {
							http.Error(w, "Version unavailable", http.StatusConflict)
							return
						}
						// Stale MediaSourceId for this item and viewer: map to
						// the current source for (key, viewer) instead of 404.
					} else {
						http.NotFound(w, r)
						return
					}
				} else if kind == "detail" {
					detailSource, expectedETag = sourceIDs[0], tag
				} else {
					version = sourceIDs[0]
				}
			}
		}
	}
	access := frontend.SessionAccess{Viewer: viewer, Device: device(r), Protocol: i.protocol}
	if access.Device.ID == "" {
		http.Error(w, "Unauthorized", 401)
		return
	}
	sessions, err := i.host.Sessions.Sessions(r.Context(), access)
	if err != nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	explicitSession := len(vals) == 1 && vals[0] != ""
	requestedSession := ""
	if explicitSession {
		requestedSession = vals[0]
		if i.protocol == "jellyfin" && channel == "" {
			requestedSession = canonicalPlaySessionID(requestedSession)
		}
	}
	staticFile := channel == "" && format == frontend.StreamDirect && queryBool(r, "Static", false)
	sessionID := ""
	for _, session := range sessions {
		if session.Item != key || session.Channel != channel || session.Protocol != i.protocol || session.Device.ID != access.Device.ID {
			continue
		}
		// Raw reads must return through their lazy binding to track ranges
		// and renew idle expiry. Only a player session can claim an alias.
		if session.StaticRead || (explicitSession && session.ID != requestedSession) {
			continue
		}
		if staticFile && !explicitSession {
			if version != "" && i.host.VersionHandles != nil &&
				i.host.VersionHandles.MatchSession(i.identityContext(r), versionScope, version, session.ID) != nil {
				continue
			}
			if detailSource != "" {
				planner, ok := i.host.Sessions.(frontend.DetailPlanner)
				if !ok || planner.MatchDetailSession(i.identityContext(r), versionScope, detailSource, session.ID) != nil {
					continue
				}
			}
		}
		if sessionID != "" {
			http.Error(w, "Ambiguous session", 409)
			return
		}
		sessionID = session.ID
	}

	// Infuse opens PlaybackInfo, then ignores PlaySessionId and reads
	// /Videos/{id}/stream?Static=true. Reuse the session PlaybackInfo
	// already started so Range hits the same file. Without a session,
	// open the source through the authenticated lazy broker.
	if channel == "" && r.PathValue("rendition") == "" {
		entry := i.introStarts.lookup(requestedSession, introPlayer{viewer.ID, access.Device.ID})
		if entry != nil && entry.plan.Viewer.ID == viewer.ID && entry.plan.Device.ID == access.Device.ID &&
			entry.plan.Item == key && entry.stream.Format == format &&
			sameVersionHandle(entry.plan.Version, version) && sameVersionHandle(entry.plan.DetailSource, detailSource) &&
			(sessionID == "" || sessionID == entry.originalID) {
			resource := ""
			if format == frontend.StreamHLS && name == "main.m3u8" {
				resource = "base/index.m3u8"
			}
			if path := i.resumeIntroStart(r, entry, resource, sessionID == ""); path != "" {
				if format == frontend.StreamHLS && i.serveAliasVideoHLS(w, r, videoHLSItem(key, ""), path, true) {
					return
				}
				forward := r.Clone(r.Context())
				forward.URL.Path, forward.URL.RawPath = path, ""
				i.serveSessionMedia(w, forward)
				return
			}
		}
	}
	if sessionID == "" && staticFile && !explicitSession {
		lazy, ok := i.host.LazyStreams.(frontend.AuthenticatedLazyStreams)
		if !ok || i.host.Capabilities == nil {
			http.Error(w, "Unavailable", http.StatusServiceUnavailable)
			return
		}
		dev := access.Device
		capability, e := i.host.Capabilities.Build(i.identityContext(r), frontend.CapabilityRequest{Viewer: viewer, Device: caps.DeviceInfo{Protocol: i.protocol, ClientID: dev.ID, Product: dev.Client, Platform: dev.Platform, DeviceName: dev.DeviceName, Version: dev.Version}, UserAgent: r.UserAgent()})
		if e != nil {
			http.Error(w, "Unavailable", http.StatusServiceUnavailable)
			return
		}
		capability.Client.Screen = playbackScreen(r, dev.Client, dev.Platform, "", "")
		request := frontend.PlanRequest{Viewer: viewer, Device: dev, Protocol: i.protocol, Item: key, Version: version, DetailSource: detailSource, ExpectedSourceETag: expectedETag, Caps: capability.Client, Intent: frontend.PlayIntent{ExactVersion: version != "", AllowVersionFallback: true, KeepVersion: true, Options: frontend.DecideOptions{DirectPlay: true, DirectStream: true, UserSelectedQuality: infuseVideoClient(i.protocol, dev.Client)}}}
		if !i.awaitStaticRead(r, request) {
			return
		}
		lazy.ServeAuthenticated(w, r, credential, request)
		return
	}
	if sessionID == "" && channel == "" && name == "universal" {
		i.serveUniversalAudio(w, r, viewer, access, key, version, detailSource, expectedETag)
		return
	}
	if sessionID == "" {
		http.NotFound(w, r)
		return
	}
	i.serveAliasSession(w, r, access, sessions, sessionID, versionScope, version, detailSource, format, explicitSession)
}

// Both MediaBrowser dialects resolve tune failures with a native playback code.
func (i *instance) liveTuneError(w http.ResponseWriter, r *http.Request, err error) {
	detail := frontend.DiagnoseLiveTV("tune", err, r.Header.Get("Accept-Language"))
	var serverLimit *frontend.ServerStreamLimitError
	serverFull := errors.As(err, &serverLimit)
	code := "NoCompatibleStream"
	if serverFull || errors.Is(err, frontend.ErrUnauthorized) {
		code = "NotAllowed"
	} else if errors.Is(err, frontend.ErrStreamLimit) {
		code = "RateLimitExceeded"
	}
	w.Header().Set("X-Ether-LiveTV-Error", detail.Code)
	jsonReply(w, map[string]any{"MediaSources": []any{}, "PlaySessionId": "", "ErrorCode": code, "Message": detail.Message, "LiveTVErrorCode": detail.Code})
}

func isMediaBrowserUserActionEvent(eventName string) bool {
	switch strings.ToLower(strings.TrimSpace(eventName)) {
	case "pause", "unpause", "play", "stop", "seek", "audiotrackchange", "subtitletrackchange", "qualitychange":
		return true
	default:
		return false
	}
}
