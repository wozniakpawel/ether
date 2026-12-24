package mediabrowser

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/clientnet"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rangefile"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
)

func (i *instance) localTrailers(w http.ResponseWriter, r *http.Request) {
	i.writeExtras(w, r, true)
}

func (i *instance) specialFeatures(w http.ResponseWriter, r *http.Request) {
	i.writeExtras(w, r, false)
}

func (i *instance) writeExtras(w http.ResponseWriter, r *http.Request, trailers bool) {
	if i.catchUpNoRelatedItems(w, r, r.PathValue("id"), []any{}) {
		return
	}
	detail, ok := i.authorizedItem(w, r)
	if !ok {
		return
	}
	i.warmPageMarkers(r, detail)
	items := []any{}
	for _, extra := range detail.Extras {
		if extra.Key == 0 || isTrailerExtra(extra) != trailers {
			continue
		}
		items = append(items, i.extraItem(r, detail, extra))
	}
	jsonReply(w, items)
}

func isTrailerExtra(extra frontend.Extra) bool {
	return extra.Kind == "trailer" || extra.Kind == "teaser"
}

func (i *instance) extraItem(r *http.Request, parent frontend.ItemDetail, clip frontend.Extra) map[string]any {
	id := ids.RatingKeyGUID(clip.Key)
	parentKey := clip.ParentKey
	if parentKey == 0 {
		parentKey = parent.Title.Key
	}
	name := clip.Title
	if name == "" {
		name = "Trailer"
	}
	kind := "Video"
	if isTrailerExtra(clip) {
		kind = "Trailer"
	}
	item := map[string]any{
		"Id": id, "Name": name, "Type": kind, "MediaType": "Video", "IsFolder": false,
		"ServerId": i.info.ID, "ParentId": ids.RatingKeyGUID(parentKey),
		"UserData":          i.userDataDTO(id, frontend.WatchStatus{}),
		"ImageTags":         map[string]string{},
		"BackdropImageTags": []string{},
	}
	if clip.Duration > 0 {
		item["RunTimeTicks"] = clip.Duration.Nanoseconds() / 100
	}
	if !clip.PublishedAt.IsZero() {
		item["PremiereDate"] = wireTime(clip.PublishedAt)
	}
	height := clip.Height
	if height <= 0 {
		height = 720
	}
	media := frontend.MediaInfo{Container: "mp4", Duration: clip.Duration, Estimated: true, Streams: []frontend.StreamInfo{
		{Index: 0, Type: "video", Codec: "h264", Width: height * 16 / 9, Height: height, Default: true},
		{Index: 1, Type: "audio", Codec: "aac", Channels: 2, Language: clip.Language, Default: true},
	}}
	if clip.Preroll != nil {
		media = frontend.PrerollMediaInfo(*clip.Preroll)
	}
	source := i.mediaSourceDTO(id, media)
	playable := i.host.ExtraStreams != nil || (clip.Key.IsPreroll() && i.host.Prerolls != nil)
	source["SupportsDirectPlay"] = playable
	source["SupportsDirectStream"] = playable
	source["SupportsTranscoding"] = false
	source["IsRemote"] = false
	if !clip.Key.IsPreroll() {
		// Jellyfin's Android player treats Http direct-play sources as HLS.
		// File makes it build the static MP4 URL with the issued source ID.
		source["Protocol"] = "File"
	}
	if i.protocol == "emby" {
		i.embyMediaSourceDTO(source, id, media)
		delete(source, "ETag")
	} else {
		item["LocationType"] = "FileSystem"
		switch strings.ToLower(clip.Kind) {
		case "trailer", "teaser":
			item["ExtraType"] = "Trailer"
		case "behindthescenes":
			item["ExtraType"] = "BehindTheScenes"
		case "featurette":
			item["ExtraType"] = "Featurette"
		case "clip":
			item["ExtraType"] = "Clip"
		}
		item["Etag"] = itemEtag(id)
	}
	if i.protocol == "emby" {
		item["Etag"] = embyETag(id)
	}
	i.completeFileSource(r, source, frontend.Title{Key: clip.Key}, "")
	i.mediaSourceDialect(source)
	if i.protocol == "jellyfin" {
		jellyfinMediaSourceShape(source, name)
	}
	item["MediaStreams"] = source["MediaStreams"]
	item["Path"] = source["Path"]
	item["MediaSources"] = []any{source}
	return item
}

func (i *instance) intros(w http.ResponseWriter, r *http.Request) {
	if id := r.PathValue("id"); i.protocol == "jellyfin" && frontend.IsCatchUpGUID(id) {
		viewer, _, err := i.viewer(r)
		if err != nil || viewer == nil {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		lib, ok := i.host.LiveTV.(frontend.CatchUpLibrary)
		if !ok {
			http.NotFound(w, r)
			return
		}
		item, err := lib.CatchUpItem(r.Context(), viewer, id)
		if err != nil || item.Type != frontend.TypeEpisode {
			http.NotFound(w, r)
			return
		}
		jsonReply(w, i.queryResult([]any{}, 0, 0))
		return
	}
	detail, ok := i.authorizedItemRequest(w, r, true)
	if !ok {
		return
	}
	limit := 2
	if values := route.Query(r.URL.Query(), "Limit"); len(values) == 1 {
		n, err := strconv.Atoi(values[0])
		if err != nil || n < 0 {
			http.Error(w, "Bad Request", http.StatusBadRequest)
			return
		}
		limit = n
	}
	if i.protocol == "jellyfin" && isJellyfinRoku(device(r)) && limit > 0 {
		i.noteRokuPreroll(r, detail)
	}
	viewer := detailViewer(r, i)
	dev := device(r)
	var clips []frontend.Extra
	var preroll frontend.Extra
	prerollOrder := ""
	if i.host.Prerolls != nil && limit > 0 && (detail.Title.Type == "movie" || detail.Title.Type == "episode") {
		clip, order, ok, err := i.host.Prerolls.Intro(i.identityContext(r), viewer, dev, detail, i.away(r))
		if err != nil {
			if errors.Is(err, frontend.ErrNotFound) {
				http.NotFound(w, r)
				return
			}
			http.Error(w, "Unavailable", http.StatusServiceUnavailable)
			return
		}
		if ok && clip.Key != 0 {
			preroll, prerollOrder = clip, order
			limit--
		}
	}
	if i.host.Cinema != nil && limit > 0 && detail.Title.Type == "movie" {
		// Cinema trailers are optional once the feature itself is authorized.
		clips, _ = i.host.Cinema.Trailers(r.Context(), viewer, dev, detail.Title, limit)
	}
	if preroll.Key != 0 {
		if prerollOrder == frontend.PrerollAfterTrailers {
			clips = append(clips, preroll)
		} else {
			clips = append([]frontend.Extra{preroll}, clips...)
		}
	}
	items := make([]any, 0, len(clips))
	introKeys := make([]frontend.RatingKey, 0, len(clips))
	for _, clip := range clips {
		if clip.Key == 0 || (isTrailerExtra(clip) && clip.ParentKey == detail.Title.Key) {
			continue
		}
		items = append(items, i.extraItem(r, detail, clip))
		introKeys = append(introKeys, clip.Key)
	}
	if len(items) > 0 && viewer != nil {
		i.introsPlaying.Remember(viewer.ID, dev.ID, detail.Title.Key, introKeys, time.Now())
		if i.host.Sessions != nil && i.host.Capabilities != nil &&
			!detail.Title.Key.IsPluginKey() && !detail.Title.Key.IsLocalPersonalKey() {
			featureReady := frontend.PreparePreroll(r.Context(), func(ctx context.Context) error {
				return i.prepareIntroFeature(r.WithContext(ctx), viewer, detail.Title.Key)
			})
			if !featureReady() {
				i.introsPlaying.Forget(viewer.ID, dev.ID, detail.Title.Key)
				items = []any{}
			}
		}
	}
	jsonReply(w, i.queryResult(items, len(items), 0))
}

func (i *instance) prepareIntroFeature(r *http.Request, viewer *frontend.Viewer, key frontend.RatingKey) error {
	scope, err := i.versionScope(r, viewer)
	if err != nil {
		return err
	}
	req := frontend.PlanRequest{
		Viewer: viewer, Device: scope.Device, Protocol: i.protocol, Item: key, Caps: scope.Caps,
		Intent: frontend.PlayIntent{Options: frontend.DecideOptions{
			DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: -1,
		}},
	}
	handle := r.PathValue("id")
	if _, err := ids.ParseRatingKeyGUID(handle); err == nil {
		handle = ""
	}
	if sources := route.Query(r.URL.Query(), "MediaSourceId"); len(sources) == 1 && sources[0] != "" {
		if sourceKey, err := ids.ParseRatingKeyGUID(sources[0]); err != nil || sourceKey != key {
			handle = sources[0]
		}
	}
	if handle != "" {
		item, kind, tag, err := i.resolvePlaybackSource(r, scope, key, handle)
		if err != nil {
			if parent, version := i.resolveStaleSource(r, scope, handle); parent == key && version {
				return frontend.ErrVersionUnavailable
			}
			// An unrecognized or foreign selection cannot establish that
			// the authorized feature is unavailable.
			return nil
		}
		if item != key {
			return nil
		}
		if kind == "detail" {
			req.DetailSource, req.ExpectedSourceETag = handle, tag
		} else {
			req.Version, req.ResolvedRelease = handle, tag
			req.Intent.ExactVersion, req.Intent.AllowVersionFallback = true, true
		}
	}
	plan, err := i.host.Sessions.Plan(i.identityContext(r), req)
	if err == nil && plan.PrerollSource != "" {
		i.introsPlaying.BindSource(viewer.ID, req.Device.ID, key, plan.PrerollSource, time.Now())
	}
	return err
}

func detailViewer(r *http.Request, i *instance) *frontend.Viewer {
	viewer, _, _ := i.viewer(r)
	return viewer
}

func (i *instance) authorizedItem(w http.ResponseWriter, r *http.Request) (frontend.ItemDetail, bool) {
	return i.authorizedItemRequest(w, r, false)
}

func (i *instance) authorizedItemRequest(w http.ResponseWriter, r *http.Request, introOnly bool) (frontend.ItemDetail, bool) {
	viewer, _, err := i.viewer(r)
	if err != nil || viewer == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return frontend.ItemDetail{}, false
	}
	if i.host.Experience == nil {
		http.NotFound(w, r)
		return frontend.ItemDetail{}, false
	}
	key, err := i.resolveItemKey(r, viewer, r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return frontend.ItemDetail{}, false
	}
	detail, err := i.host.Experience.Item(frontend.WithColdDetail(i.identityContext(r), key), frontend.ItemRequest{Viewer: viewer, Device: device(r), Key: key, IntroOnly: introOnly})
	if err != nil {
		http.NotFound(w, r)
		return frontend.ItemDetail{}, false
	}
	return detail, true
}

func (i *instance) extraPlayback(w http.ResponseWriter, r *http.Request, viewer *frontend.Viewer, key frontend.RatingKey, credential string, playback bool) bool {
	if key.IsPreroll() && i.host.Prerolls != nil {
		i.prerollPlayback(w, r, key)
		return true
	}
	if key.Kind() != frontend.KindExtra || i.host.ExtraStreams == nil {
		return false
	}
	clip, ok := i.host.ExtraStreams.Lookup(key)
	if !ok || clip.ParentKey == 0 || i.host.Experience == nil {
		http.NotFound(w, r)
		return true
	}
	if _, err := i.host.Experience.Item(i.identityContext(r), frontend.ItemRequest{Viewer: viewer, Device: device(r), Key: clip.ParentKey}); err != nil {
		http.NotFound(w, r)
		return true
	}
	item := i.extraItem(r, frontend.ItemDetail{Title: frontend.Title{Key: clip.ParentKey}}, clip)
	sources, _ := item["MediaSources"].([]any)
	if len(sources) != 1 {
		http.Error(w, "Playback unavailable", http.StatusServiceUnavailable)
		return true
	}
	source := sources[0].(map[string]any)
	if playback {
		sourceID := i.extraGrants.issue(key, credential, device(r))
		relative := staticSourcePath(nil, key, sourceID, false)
		path := staticSourcePath(r, key, sourceID, false)
		source["Id"] = sourceID
		source["Path"] = path
		source["DirectStreamUrl"] = path
		base := i.verifiedMediaBase(r)
		if base != "" {
			source["Path"] = base + relative
		}
		if i.protocol == "emby" {
			// Emby adds its configured server base to this URL.
			source["DirectStreamUrl"] = relative
			source["AddApiKeyToDirectStreamUrl"] = false
			if base != "" {
				source["Protocol"] = "Http"
			}
		}
	}
	jsonReply(w, map[string]any{"MediaSources": []any{source}, "PlaySessionId": ""})
	return true
}

// Let net/http close a cancelled media request without writing a failure.
func abortCanceledStream(r *http.Request) {
	if errors.Is(r.Context().Err(), context.Canceled) {
		panic(http.ErrAbortHandler)
	}
}

func (i *instance) serveExtra(w http.ResponseWriter, r *http.Request, viewer *frontend.Viewer, key frontend.RatingKey) {
	if key.IsPreroll() && i.host.Prerolls != nil {
		i.servePreroll(w, r, viewer, key)
		return
	}
	if i.host.ExtraStreams == nil {
		http.NotFound(w, r)
		return
	}
	clip, ok := i.host.ExtraStreams.Lookup(key)
	if !ok || clip.ParentKey == 0 || i.host.Experience == nil {
		http.NotFound(w, r)
		return
	}
	if _, err := i.host.Experience.Item(i.identityContext(r), frontend.ItemRequest{Viewer: viewer, Device: device(r), Key: clip.ParentKey}); err != nil {
		http.NotFound(w, r)
		return
	}

	dev := device(r)
	w, r, finish := frontend.TrackExtraResponse(i.host.ExtraStreams, w, r, frontend.PlaySession{
		UserID: viewer.ID, Username: viewer.Username, ClientID: dev.ID, Key: key, TitleName: clip.Title,
		Client: frontend.ClientCaps{Protocol: i.protocol, ClientID: dev.ID, Product: dev.Product, DeviceName: dev.DeviceName},
	})
	defer finish()

	if streams, ok := i.host.ExtraStreams.(frontend.TrailerStreams); ok &&
		streams.ServeTrailer(w, r, key, "extra:"+key.String()+":", publicExtraURL) {
		return
	}
	if streams, ok := i.host.ExtraStreams.(frontend.ProgressiveExtraStreams); ok {
		err := rangefile.ServeExtra(w, r, streams, key, "extra:"+key.String()+":")
		if err == nil {
			return
		}
		abortCanceledStream(r)
		if !errors.Is(err, frontend.ErrNotAvailable) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
	}
	if cached, ok := i.host.ExtraStreams.(frontend.CachedExtraStreams); ok {
		file, mime, err := cached.OpenCachedExtra(r.Context(), key)
		if err == nil {
			defer file.Close()
			w.Header().Set("Content-Type", mime)
			if err := rangefile.ServeFile(w, r, "trailer.mp4", "extra:"+key.String()+":"+filepath.Base(file.Name()), time.Time{}, file); err != nil {
				http.NotFound(w, r)
				return
			}
			return
		}
		abortCanceledStream(r)
		if !errors.Is(err, frontend.ErrNotAvailable) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
	}
	_, rawURL, headers, err := i.host.ExtraStreams.Open(r.Context(), key)
	if err != nil || !publicExtraURL(rawURL) {
		abortCanceledStream(r)
		w.WriteHeader(http.StatusNotFound)
		return
	}
	upstream, err := http.NewRequestWithContext(r.Context(), http.MethodGet, rawURL, nil)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if r.Method == http.MethodHead {
		upstream.Method = http.MethodHead
	}
	if value := r.Header.Get("Range"); rangeHeader(value) {
		upstream.Header.Set("Range", value)
	}
	for name, value := range headers {
		if value == "" || strings.ContainsAny(name, "\r\n") || strings.ContainsAny(value, "\r\n") {
			continue
		}
		upstream.Header.Set(name, value)
	}
	response, err := i.extraClient.Do(upstream)
	if err != nil {
		abortCanceledStream(r)
		w.WriteHeader(http.StatusNotFound)
		return
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusRequestedRangeNotSatisfiable && upstream.Header.Get("Range") != "" {
		if value := response.Header.Get("Content-Range"); value != "" {
			w.Header().Set("Content-Range", value)
		}
		w.WriteHeader(response.StatusCode)
		return
	}
	if (response.StatusCode != http.StatusOK && response.StatusCode != http.StatusPartialContent) || response.ContentLength == 0 {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	for _, name := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges"} {
		if value := response.Header.Get(name); value != "" && !strings.ContainsAny(value, "\r\n") {
			w.Header().Set(name, value)
		}
	}
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "video/mp4")
	}
	w.WriteHeader(response.StatusCode)
	if r.Method != http.MethodHead {
		_, _ = io.Copy(w, response.Body)
	}
}

func rangeHeader(value string) bool {
	if !strings.HasPrefix(value, "bytes=") || strings.ContainsAny(value, "\r\n") {
		return false
	}
	_, err := http.NewRequest(http.MethodGet, "https://example.com/", nil)
	return err == nil && len(value) < 64
}

func publicExtraURL(raw string) bool {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.User != nil || parsed.Host == "" || (parsed.Scheme != "https" && parsed.Scheme != "http") {
		return false
	}
	host := parsed.Hostname()
	if ip := net.ParseIP(host); ip != nil && (ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast()) {
		return false
	}
	switch strings.ToLower(host) {
	case "localhost", "metadata.google.internal":
		return false
	}
	return true
}

func newExtraHTTPClient(proxy func(*http.Request) (*url.URL, error)) *http.Client {
	if proxy == nil {
		proxy = http.ProxyFromEnvironment
	}
	return &http.Client{
		Timeout: 0,
		Transport: &http.Transport{
			Proxy:                 proxy,
			ResponseHeaderTimeout: 20 * time.Second,
			IdleConnTimeout:       30 * time.Second,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 || !publicExtraURL(req.URL.String()) {
				return errors.New("refused trailer redirect")
			}
			return nil
		},
	}
}

// away reports whether the client is outside the local network.
func (i *instance) away(r *http.Request) bool {
	if i.host.ClientIP == nil {
		return false
	}
	ip, ok := i.host.ClientIP(r)
	if !ok {
		return true
	}
	return !i.playbackLAN(ip)
}

func (i *instance) playbackLAN(ip netip.Addr) bool {
	if i.host.HostConfig == nil {
		return clientnet.LAN(ip)
	}
	return clientnet.PlaybackLAN(ip, i.host.HostConfig().Server.HomeNetworks)
}

// prerollPlayback answers PlaybackInfo for a pre-roll: a direct-play MP4.
func (i *instance) prerollPlayback(w http.ResponseWriter, r *http.Request, key frontend.RatingKey) {
	clip, ok := i.host.Prerolls.Lookup(r.Context(), key)
	if !ok {
		http.NotFound(w, r)
		return
	}
	item := i.extraItem(r, frontend.ItemDetail{Title: frontend.Title{Key: clip.ParentKey}}, clip)
	sources, _ := item["MediaSources"].([]any)
	if len(sources) != 1 {
		http.Error(w, "Playback unavailable", http.StatusServiceUnavailable)
		return
	}
	source := sources[0].(map[string]any)
	jsonReply(w, map[string]any{"MediaSources": []any{source}, "PlaySessionId": ""})
}

// servePreroll streams the converted pre-roll with byte ranges and
// records the play.
func (i *instance) servePreroll(w http.ResponseWriter, r *http.Request, viewer *frontend.Viewer, key frontend.RatingKey) {
	file, modified, err := i.host.Prerolls.Open(r.Context(), key)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer file.Close()
	w = rangefile.OnMediaBytes(w, r, func() {
		i.host.Prerolls.Started(context.WithoutCancel(r.Context()), viewer, device(r), key)
	})
	w.Header().Set("Content-Type", "video/mp4")
	rangefile.ServeSeeker(w, r, "", "preroll:"+key.String(), modified, file)
}

// writeExtraDetail answers an item request for a trailer or pre-roll. Jellyfin
// Web reads each intro's item before playing it; the detail route answered 404
// for these keys, which made the player give up on the feature too ("Unable to
// find a valid media source").
func (i *instance) writeExtraDetail(w http.ResponseWriter, r *http.Request, viewer *frontend.Viewer, key frontend.RatingKey) bool {
	var clip frontend.Extra
	var ok bool
	switch {
	case key.IsPreroll() && i.host.Prerolls != nil:
		clip, ok = i.host.Prerolls.Lookup(r.Context(), key)
	case key.Kind() == frontend.KindExtra && i.host.ExtraStreams != nil:
		clip, ok = i.host.ExtraStreams.Lookup(key)
	default:
		return false
	}
	if !ok {
		http.NotFound(w, r)
		return true
	}
	if clip.ParentKey != 0 && i.host.Experience != nil {
		if _, err := i.host.Experience.Item(i.identityContext(r), frontend.ItemRequest{Viewer: viewer, Device: device(r), Key: clip.ParentKey}); err != nil {
			http.NotFound(w, r)
			return true
		}
	}
	jsonReply(w, i.extraItem(r, frontend.ItemDetail{Title: frontend.Title{Key: clip.ParentKey}}, clip))
	return true
}
