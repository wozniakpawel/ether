package plex

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/plexextra"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rangefile"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// Extras (trailers and other clips) and Cinema Trailers. Extras never go
// through the Usenet playback manager: they resolve to a direct URL or a
// local file and are remuxed/transcoded like any other transcode session,
// or direct-played through the part proxy.
// While a trailer plays, the feature behind it is prewarmed so it starts
// instantly when the trailer ends.

func (s *Server) extrasSource() frontend.ExtrasSource {
	return s.svc().extras
}

func (s *Server) extrasEnabled() bool {
	ex := s.svc().extras
	return ex != nil && ex.Enabled()
}

func (s *Server) extrasList(ctx context.Context, parent *frontend.Title, lang string) ([]frontend.ExtraClip, error) {
	ex := s.svc().extras
	if ex == nil {
		return nil, nil
	}
	return ex.List(ctx, parent, lang)
}

func (s *Server) extrasLookup(key frontend.RatingKey) (frontend.ExtraClip, bool) {
	ex := s.svc().extras
	if ex == nil {
		return frontend.ExtraClip{}, false
	}
	return ex.Clip(key)
}

func (s *Server) extrasResolve(ctx context.Context, e frontend.ExtraClip) (frontend.ResolvedExtra, error) {
	ex := s.svc().extras
	if ex == nil {
		return frontend.ResolvedExtra{}, frontend.ErrNotFound
	}
	return ex.Resolve(ctx, e)
}

func (s *Server) extrasPrewarmBytes() (int64, bool) {
	ex := s.svc().extras
	if ex == nil {
		return 0, false
	}
	return ex.PrewarmBytes(), true
}

// extraSession is one resolved extra playback (decision + transcode).
type extraSession struct {
	id        string
	userID    int64
	clientID  string
	extra     frontend.ExtraClip
	resolved  frontend.ResolvedExtra
	info      frontend.MediaInfo
	decision  frontend.Decision
	caps      frontend.ClientCaps
	opts      frontend.DecideOptions
	offset    time.Duration
	started   bool
	updatedAt time.Time
}

type extraPlayStore struct {
	mu       sync.Mutex
	sessions map[string]*extraSession
	warmed   map[string]time.Time
	client   *http.Client // part proxy; no total timeout (trailers stream)
}

func newExtraPlayStore(client *http.Client) *extraPlayStore {
	if client == nil {
		client = &http.Client{Transport: http.DefaultTransport}
	}
	return &extraPlayStore{
		sessions: map[string]*extraSession{},
		warmed:   map[string]time.Time{},
		client:   client,
	}
}

func (st *extraPlayStore) setClient(client *http.Client) {
	if st == nil || client == nil {
		return
	}
	st.mu.Lock()
	st.client = client
	st.mu.Unlock()
}

func (st *extraPlayStore) httpClient() *http.Client {
	if st == nil {
		return http.DefaultClient
	}
	st.mu.Lock()
	c := st.client
	st.mu.Unlock()
	if c == nil {
		return http.DefaultClient
	}
	return c
}

func (st *extraPlayStore) get(id string) (*extraSession, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	s, ok := st.sessions[id]
	if !ok {
		return nil, false
	}
	cp := *s
	return &cp, true
}

func (st *extraPlayStore) put(s *extraSession) {
	st.mu.Lock()
	defer st.mu.Unlock()
	cp := *s
	st.sessions[s.id] = &cp
}

// shouldWarm deduplicates feature prewarms per viewer for ten minutes.
func (st *extraPlayStore) shouldWarm(userID int64, feature frontend.RatingKey, now time.Time) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	k := fmt.Sprintf("%d|%d", userID, int64(feature))
	if at, ok := st.warmed[k]; ok && now.Sub(at) < 10*time.Minute {
		return false
	}
	st.warmed[k] = now
	return true
}

func (st *extraPlayStore) expire(now time.Time, ttl time.Duration) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for id, s := range st.sessions {
		if now.Sub(s.updatedAt) > ttl {
			delete(st.sessions, id)
		}
	}
	for k, at := range st.warmed {
		if now.Sub(at) > ttl {
			delete(st.warmed, k)
		}
	}
}

// ---------------------------------------------------------------------------
// Listing and rendering

func (s *Server) viewerLanguage(pr *Request) string {
	if pr.Language != "" {
		return pr.Language
	}
	return s.cfg().Catalog.Language
}

func requestedExtraTypes(extraTypes string) map[int]bool {
	want := map[int]bool{}
	for _, part := range strings.Split(extraTypes, ",") {
		if n, err := strconv.Atoi(strings.TrimSpace(part)); err == nil {
			want[n] = true
		}
	}
	return want
}

// extrasFor lists a title's playable extras, honouring the extraTypes filter.
func (s *Server) extrasFor(ctx context.Context, pr *Request, parent *frontend.Title, extraTypes string) []frontend.ExtraClip {
	list, err := s.exp().DetailExtras(ctx, s.extrasSource(), parent, s.viewerLanguage(pr), requestedExtraTypes(extraTypes))
	if err != nil {
		s.log.Debug("extras list", "key", parent.Key, "err", err)
		return nil
	}
	return list
}

// extraEstimateInfo is the virtual media info of an extra before (or
// without) a probe. What the extra's source reported is used; the rest is
// estimated: hosted trailers are overwhelmingly H.264/AAC MP4.
func extraEstimateInfo(e frontend.ExtraClip) frontend.MediaInfo {
	h := e.Size
	if h <= 0 {
		h = 720
	}
	w := h * 16 / 9
	return frontend.MediaInfo{
		Container: cmp.Or(e.Container, "mp4"), Duration: e.Duration, BitrateKbps: cmp.Or(max(e.BitrateKbps, 0), 8000), Estimated: true,
		Streams: []frontend.StreamInfo{
			{Index: 0, Type: "video", Codec: cmp.Or(e.VideoCodec, "h264"), Width: w, Height: h, Default: true},
			{Index: 1, Type: "audio", Codec: cmp.Or(e.AudioCodec, "aac"), Channels: 2, Default: true, Language: e.Language},
		},
	}
}

// extraReportedInfo is what an extra's source reported about its streams,
// and nothing more: the picture height, the codecs and the audio language
// when the source gave them. The layout is the one the Media element already
// describes: one video stream, then one audio stream (the trailer muxer
// writes exactly 0:v:0 and 1:a:0). A field the source did not report is left
// out rather than estimated.
func extraReportedInfo(e frontend.ExtraClip) frontend.MediaInfo {
	return frontend.MediaInfo{
		Container: e.Container, Duration: e.Duration, Estimated: true,
		Streams: []frontend.StreamInfo{
			{Index: 0, Type: "video", Codec: e.VideoCodec, Height: max(e.Size, 0), Default: true},
			{Index: 1, Type: "audio", Codec: e.AudioCodec, Language: e.Language, Default: true},
		},
	}
}

// describeExtraStreams gives a hosted extra's Part the Stream elements PMS
// gives an analyzed file. Plex apps refuse a play queue item whose Part has
// none as one "the server hasn't analyzed" (#1691), so a Cinema Trailer is
// described like a pre-roll. Only stored facts are read; nothing is probed.
func (s *Server) describeExtraStreams(pr *Request, e frontend.ExtraClip, md *model.Metadata) {
	if len(md.Media) == 0 || len(md.Media[0].Part) == 0 {
		return
	}
	var viewer *frontend.User
	if pr != nil {
		viewer = pr.User
	}
	media := &md.Media[0]
	// Every reported stream is listed: a language from the source is not a
	// reason to hide the only audio track.
	media.Part[0].Stream, _ = s.issuedStreamsWithSourcesMode(e.Key, playIdentityKey{}, media.ID, extraReportedInfo(e),
		selection{subtitle: -1}, viewer, estimatedAudioAll, pr)
}

// extraMetadata renders one extra as PMS does: a clip Video with a
// subtype and numeric extra type, carrying a single Media/Part.
func (s *Server) extraMetadata(ctx context.Context, e frontend.ExtraClip, parent *frontend.Title, withMedia bool) model.Metadata {
	sec, _ := s.sectionForTitle(ctx, parent)
	return s.extraMetadataInSection(e, parent, withMedia, sec)
}

func (s *Server) extraMetadataInSection(e frontend.ExtraClip, parent *frontend.Title, withMedia bool, sec Section) model.Metadata {
	if e.Source == prerollSource {
		return s.prerollMetadata(nil, e, frontend.PrerollClip{UpdatedAt: e.PublishedAt}, false)
	}
	thumb := s.thumbURL(parent)
	if parent.BackdropPath != "" {
		thumb = s.artURL(parent) // 16:9 backdrop suits trailer thumbs
	}
	md := model.Metadata{
		RatingKey:       e.Key.String(),
		Key:             "/library/metadata/" + e.Key.String(),
		ParentRatingKey: parent.Key.String(),
		GUID:            guidFor(&frontend.Title{Key: e.Key}),
		Type:            "clip",
		Subtype:         e.Subtype,
		Title:           e.Title,
		ParentKey:       "/library/metadata/" + parent.Key.String(),
		ParentTitle:     parent.Title,
		Thumb:           thumb,
		Art:             s.artURL(parent),
		ContentRating:   parent.ContentRating,
		Duration:        ms(e.Duration),
		Extra:           []model.Attr{model.A("extraType", plexextra.Number(e.Subtype, e.ExtraType))},
	}
	if !e.PublishedAt.IsZero() {
		md.Year = e.PublishedAt.Year()
		md.OriginallyAvailableAt = e.PublishedAt.Format("2006-01-02")
		md.AddedAt = e.PublishedAt.Unix()
	}
	if sec.ID != 0 {
		md.LibrarySectionID = sec.ID
		md.LibrarySectionKey = "/library/sections/" + strconv.Itoa(sec.ID)
		md.LibrarySectionTitle = sec.Title
	}
	if withMedia {
		syn := &frontend.Title{Key: e.Key, Type: frontend.TypeMovie, Title: e.Title, Runtime: e.Duration}
		info := extraEstimateInfo(e)
		file := displayPartFile(syn, md.LibrarySectionTitle, frontend.ReleaseVariant{Info: info})
		md.Media = []model.Media{buildFileMedia(syn, info, 1, file)}
		if md.Duration == 0 {
			md.Duration = md.Media[0].Duration
		}
	}
	return md
}

// extraMetadataByKey renders a registered extra whose parent the viewer
// may see.
func (s *Server) extraMetadataByKey(ctx context.Context, pr *Request, key frontend.RatingKey) (model.Metadata, bool) {
	if key.IsPreroll() {
		e, clip, ok := s.prerollExtra(ctx, key)
		if !ok {
			return model.Metadata{}, false
		}
		return s.prerollMetadata(pr, e, clip, true), true
	}
	if s.svc().extras == nil {
		return model.Metadata{}, false
	}
	e, ok := s.extrasLookup(key)
	if !ok {
		return model.Metadata{}, false
	}
	parent, err := s.metadataTitle(ctx, pr, e.ParentKey)
	if err != nil || !s.visibleOrWatchlistTitle(ctx, pr, parent) {
		return model.Metadata{}, false
	}
	md := s.extraMetadata(ctx, e, parent, true)
	s.describeExtraStreams(pr, e, &md)
	return md, true
}

// handleExtras serves /library/metadata/{key}/extras.
func (s *Server) handleExtras(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	pr := FromContext(ctx)
	k, err := keyParam(r)
	if err != nil || k.Kind() == frontend.KindExtra {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	parent, err := s.metadataTitle(ctx, pr, k)
	if err == nil && !k.IsPluginKey() && !s.visibleOrWatchlistTitle(ctx, pr, parent) {
		err = frontend.ErrNotFound
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	mc := s.titleContainer(ctx, parent)
	ctx, pr, cancel := optionalDetailRequest(ctx, pr)
	defer cancel()
	extraTypes := r.URL.Query().Get("extraTypes")
	clips := s.extrasFor(ctx, pr, parent, extraTypes)
	offset, limit := pr.pageOf(0)
	start := min(offset, len(clips))
	end := start + min(limit, len(clips)-start)
	for _, e := range clips[start:end] {
		if ctx.Err() != nil {
			break
		}
		mc.Metadata = append(mc.Metadata, s.extraMetadata(ctx, e, parent, true))
	}
	total := len(clips)
	want := requestedExtraTypes(extraTypes)
	if ctx.Err() == nil && (len(want) == 0 || want[musicVideoExtraType] || want[concertExtraType]) {
		videoLimit := limit - (end - start)
		page := s.artistMusicVideos(ctx, pr, parent, max(offset-len(clips), 0), max(videoLimit, 1), want)
		total += page.Total
		if videoLimit > 0 && pr.versionErr == nil {
			mc.Metadata = append(mc.Metadata, page.Items...)
		}
	}
	mc.SetPage(offset, total)
	mc.Size = len(mc.Metadata)
	s.write(w, r, mc)
}

// ---------------------------------------------------------------------------
// Playback

// extraKeyFromRequest returns the KindExtra key a universal playback
// request addresses, when it addresses one.
func extraKeyFromRequest(r *http.Request) (frontend.RatingKey, bool) {
	q := r.URL.Query()
	for _, name := range []string{"path", "key", "ratingKey"} {
		if k := keyFromPath(q.Get(name)); k.Kind() == frontend.KindExtra {
			return k, true
		}
	}
	return 0, false
}

func (s *Server) parseExtraPlayRequest(r *http.Request, key frontend.RatingKey) playRequest {
	pr := FromContext(r.Context())
	q := r.URL.Query()
	caps := s.clientCaps(pr)
	applyDecisionQuery(&caps, q)
	p := playRequest{key: key, caps: caps, audioSel: -1, subSel: -1, protocol: q.Get("protocol"), mde: q.Get("hasMDE") == "1", listAllTracks: androidFamilyClient(pr)}
	p.autoAdjustQuality, _ = strconv.ParseBool(q.Get("autoAdjustQuality"))
	if p.protocol == "" {
		p.protocol = "hls"
	}
	p.opts = frontend.DecideOptions{
		DirectPlay: q.Get("directPlay") != "0", DirectStream: q.Get("directStream") != "0",
		MaxBitrateKbps: caps.MaxBitrateKbps, MaxHeight: parseResolutionHeight(q.Get("videoResolution")),
		AudioStream: -1, SubtitleStream: -1,
		QualityPinned: plexQualityPinned(q, p.autoAdjustQuality),
	}
	if vb, err := strconv.Atoi(q.Get("videoBitrate")); err == nil && vb > 0 && (p.opts.MaxBitrateKbps == 0 || vb < p.opts.MaxBitrateKbps) {
		p.opts.MaxBitrateKbps = vb
	}
	p.sessionID = cmp.Or(q.Get("session"), q.Get("transcodeSessionId"), pr.SessionID)
	if p.sessionID == "" {
		p.sessionID = sanitizeSessionID(pr.ClientID + "-" + key.String())
	}
	p.sessionID = sanitizeSessionID(p.sessionID)
	p.offset = durationParam(q.Get("offset"), time.Second)
	return p
}

// handleExtraPlayback hooks the universal decision/start endpoints for
// KindExtra keys, like handleLiveTVPlayback does for live sessions.
func (s *Server) handleExtraPlayback(w http.ResponseWriter, r *http.Request) bool {
	if s.refuseCapability(w, r) {
		return true
	}
	key, isExtra := extraKeyFromRequest(r)
	if !isExtra {
		return false
	}
	if key.IsPreroll() {
		s.prerollPlayback(w, r, key)
		return true
	}
	ctx := r.Context()
	pr := FromContext(ctx)
	if !s.extrasEnabled() || pr.User == nil {
		writeHTTPError(w, http.StatusNotFound)
		return true
	}
	e, ok := s.extrasLookup(key)
	if !ok {
		writeHTTPError(w, http.StatusNotFound)
		return true
	}
	parent, err := s.catalogueOrLocalTitle(ctx, pr, e.ParentKey)
	if err != nil || !s.visibleOrWatchlistTitle(ctx, pr, parent) {
		writeHTTPError(w, http.StatusNotFound)
		return true
	}
	if policy, ok := s.policy().(frontend.PlaybackAccessPolicy); ok && !policy.CanPlay(pr.User, pr.Remote, s.now()) {
		writeHTTPError(w, http.StatusForbidden)
		return true
	}
	s.serveExtraPlayback(w, r, pr, key, e, parent)
	return true
}

// serveExtraPlayback runs an authorized extra's decision or start request.
func (s *Server) serveExtraPlayback(w http.ResponseWriter, r *http.Request, pr *Request, key frontend.RatingKey, e frontend.ExtraClip, parent *frontend.Title) {
	ctx := r.Context()
	p := s.parseExtraPlayRequest(r, key)
	if policy, ok := s.policy().(frontend.BitrateAccessPolicy); ok {
		if limit := policy.BitrateLimit(pr.User); limit > 0 && (p.caps.MaxBitrateKbps == 0 || limit < p.caps.MaxBitrateKbps) {
			p.caps.MaxBitrateKbps = limit
			p.opts.MaxBitrateKbps = limit
		}
	}
	decision := strings.HasSuffix(r.URL.Path, "/decision")
	if r.Method != http.MethodHead {
		// iOS can start the feature after a pre-roll without asking for another
		// decision. Arm it and warm it while the trailer plays.
		feature := s.featureForExtra(pr, e)
		if feature != 0 {
			s.armDecision(pr, feature)
		}
		if !decision {
			s.rememberPlayingExtra(pr, feature, key)
		}
		s.prewarmFeature(ctx, pr, feature, p.caps)
	}
	switch {
	case decision:
		s.extraDecision(w, r, pr, p, e, parent)
	case strings.HasSuffix(r.URL.Path, "/start.mpd"):
		p.protocol = frontend.ProtocolDASH
		s.extraStart(w, r, pr, p, e, parent, true)
	case strings.HasSuffix(r.URL.Path, "/start"):
		p.protocol = frontend.ProtocolHTTP
		p.opts.Protocol = frontend.ProtocolHTTP
		s.extraStart(w, r, pr, p, e, parent, false)
	default:
		s.extraStart(w, r, pr, p, e, parent, false)
	}
}

// prepareExtra plans playback and records the decision for start and stop.
// A HEAD probe checks ownership and plans without reserving or publishing a session.
// Streamable extras can use their advertised tracks for a decision. A client
// requesting conversion still gets a resolved, probed input at transcode start.
func (s *Server) prepareExtra(ctx context.Context, pr *Request, p *playRequest, e frontend.ExtraClip, decisionOnly bool) (*extraSession, error) {
	head := frontend.IsPlaybackProbe(ctx)
	if head {
		if s.transcodes.checkPlaybackOwner(p.sessionID, pr.User.ID, pr.ClientID) != nil {
			return nil, frontend.ErrUnauthorized
		}
	} else if !s.transcodes.claim(p.sessionID, pr.User.ID, pr.ClientID, s.now()) {
		return nil, frontend.ErrUnauthorized
	}
	info := extraEstimateInfo(e)
	var resolved frontend.ResolvedExtra
	progressive, ok := s.extrasSource().(frontend.ProgressiveExtraStreams)
	advertised := decisionOnly && ok && e.Source != prerollSource && progressive.CanStreamExtra(e)
	if head {
		// Resolve can fill the trailer cache. Use the facts we already have.
		if e.Source == prerollSource {
			clip, ok := s.prerollsClip(ctx, e.Key)
			if !ok {
				return nil, frontend.ErrNotFound
			}
			info = frontend.PrerollMediaInfo(clip)
		} else if !advertised && s.extraPlay != nil {
			if prior, ok := s.extraPlay.get(p.sessionID); ok && prior.extra.Key == e.Key && prior.userID == pr.User.ID && prior.clientID == pr.ClientID && prior.resolved.Input() != "" &&
				(prior.resolved.Expires.IsZero() || s.now().Before(prior.resolved.Expires)) {
				info, resolved = prior.info, prior.resolved
			}
		}
	} else if !advertised {
		var err error
		resolved, err = s.resolveExtra(ctx, e)
		if err != nil {
			return nil, err
		}
		if resolved.Container != "" {
			info.Container = resolved.Container
		}
		var remoteProxy *url.URL
		if resolved.LocalPath == "" && resolved.URL != "" {
			var perr error
			remoteProxy, perr = s.extraRemoteProxy(resolved.URL)
			if perr != nil {
				return nil, perr
			}
		}
		if s.transcoder() != nil && remoteProxy == nil {
			if pi, perr := s.transcoder().Probe(ctx, resolved.Input()); perr == nil && pi != nil && pi.Video() != nil {
				info = *pi
			}
		}
	}
	if info.Duration == 0 {
		info.Duration = e.Duration
	}
	applySelections(p, info, s.audioLanguages(pr.User))
	extraCaps := p.caps
	if s.cfg().Transcode.VideoTranscodingOff() {
		extraCaps.NoVideoTranscode = true
	}
	var dec frontend.Decision
	if s.transcoder() != nil {
		dec = s.transcoder().Decide(info, extraCaps, p.opts)
	} else {
		dec = frontend.DecideTranscode(info, extraCaps, p.opts, frontend.TranscodePolicy{RemoteMaxBitrateKbps: s.cfg().Transcode.RemoteMaxBitrateKbps})
		if dec.Kind != frontend.DecisionDirectPlay {
			return nil, errors.New("this client requires media conversion; install or configure FFmpeg")
		}
	}
	if extraCaps.NoVideoTranscode && info.Video() != nil && dec.Kind == frontend.DecisionTranscode && !dec.VideoCopy {
		return nil, frontend.ErrVideoTranscodingDisabled
	}
	if head {
		return &extraSession{info: info, decision: dec, resolved: resolved}, nil
	}
	sessionCaps := p.caps
	if sessionCaps.Product == "" {
		// Resolving a trailer at start can replace its decision-only session.
		if prior, ok := s.transcodes.get(p.sessionID); ok && prior.key == e.Key && prior.userID == pr.User.ID {
			if profile := mergeSessionProfile(pr, prior); joinsDASHAudio(profile) {
				sessionCaps.Product = profile.Product
			}
		}
	}
	sess := &extraSession{
		id: p.sessionID, userID: pr.User.ID, clientID: pr.ClientID, extra: e,
		resolved: resolved, info: info, decision: dec, caps: sessionCaps, opts: p.opts,
		offset: p.offset, updatedAt: s.now(),
	}
	if s.extraPlay != nil {
		s.extraPlay.put(sess)
	}
	s.transcodes.put(&transcodeEntry{
		localOnly: frontend.LocalPlayback(ctx),
		id:        p.sessionID, playID: "extra:" + p.sessionID, userID: pr.User.ID,
		clientID: pr.ClientID, key: e.Key, decision: dec, info: info,
		caps: sessionCaps, opts: p.opts, offset: p.offset, updatedAt: s.now(),
	})
	return sess, nil
}

func (s *Server) extraRemoteProxy(rawURL string) (*url.URL, error) {
	if s.host.DirectProxy == nil || rawURL == "" {
		return nil, nil
	}
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	return s.host.DirectProxy(req)
}

func redactProxyError(err error, proxy *url.URL) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if proxy == nil {
		return msg
	}
	if full, redacted := proxy.String(), proxy.Redacted(); full != "" && full != redacted {
		msg = strings.ReplaceAll(msg, full, redacted)
	}
	if proxy.User != nil {
		if pass, ok := proxy.User.Password(); ok && pass != "" {
			msg = strings.ReplaceAll(msg, pass, "xxxxx")
		}
	}
	return msg
}

// resolveExtra returns an extra's playable input; a pre-roll is its
// converted local MP4. It is a local file, not a URL: a URL input goes
// through the extras proxy check, which would skip the probe and refuse
// the transcode start whenever trailers are routed through a proxy.
func (s *Server) resolveExtra(ctx context.Context, e frontend.ExtraClip) (frontend.ResolvedExtra, error) {
	if e.Source == prerollSource {
		clip, ok := s.prerollsClip(ctx, e.Key)
		if !ok {
			return frontend.ResolvedExtra{}, frontend.ErrNotFound
		}
		return frontend.ResolvedExtra{LocalPath: clip.Path, Container: "mp4"}, nil
	}
	return s.extrasResolve(ctx, e)
}

func (s *Server) extraSessionFor(ctx context.Context, pr *Request, p *playRequest, e frontend.ExtraClip) (*extraSession, error) {
	binding, bound := s.transcodes.table.Get(p.sessionID)
	if s.extraPlay != nil && bound && binding.Key == e.Key && binding.UserID == pr.User.ID {
		if sess, ok := s.extraPlay.get(p.sessionID); ok && sess.extra.Key == e.Key && sess.userID == pr.User.ID {
			if sess.resolved.Input() != "" && (sess.resolved.Expires.IsZero() || s.now().Before(sess.resolved.Expires)) {
				if sess.resolved.LocalPath != "" {
					if _, err := os.Stat(sess.resolved.LocalPath); err != nil {
						return s.prepareExtra(ctx, pr, p, e, false)
					}
				}
				return sess, nil
			}
		}
	}
	return s.prepareExtra(ctx, pr, p, e, false)
}

func (s *Server) extraDecision(w http.ResponseWriter, r *http.Request, pr *Request, p playRequest, e frontend.ExtraClip, parent *frontend.Title) {
	ctx := r.Context()
	sess, err := s.prepareExtra(ctx, pr, &p, e, true)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		// Shared fill failures are logged by the extras service.
		msg := "This trailer could not be played right now. Try again in a moment."
		mc := s.titleContainer(ctx, parent)
		md := s.extraMetadata(ctx, e, parent, false)
		decisionItem(&md)
		mc.Metadata = []model.Metadata{md}
		mc.Size = 1
		mc.SetDecision()
		mc.Extra = []model.Attr{
			model.A("directPlayDecisionCode", codeDirectPlayError), model.A("directPlayDecisionText", msg),
			model.A("generalDecisionCode", codeGeneralError), model.A("generalDecisionText", msg),
			model.A("transcodeDecisionCode", codeTranscodeError), model.A("transcodeDecisionText", msg),
			model.A("resourceSession", cmp.Or(pr.ClientID, p.sessionID)),
		}
		s.write(w, r, mc)
		return
	}
	if r.Method == http.MethodHead {
		if pr.versionErr != nil {
			s.write(w, r, nil)
			return
		}
		// Rendering the body binds stream IDs. Omit its length on a probe.
		w.Header().Set("Content-Type", pr.Format.ContentType())
		if w.Header().Get("Cache-Control") == "" {
			w.Header().Set("Cache-Control", "no-cache")
		}
		w.WriteHeader(http.StatusOK)
		return
	}
	syn := &frontend.Title{Key: e.Key, Type: frontend.TypeMovie, Title: e.Title, Runtime: sess.info.Duration}
	ps := &frontend.PlaySession{ID: "extra:" + p.sessionID, UserID: pr.User.ID, ClientID: pr.ClientID, Key: e.Key, Info: sess.info, StartedAt: s.now()}
	md := s.extraMetadata(ctx, e, parent, false)
	decisionItem(&md)
	md.Media = []model.Media{s.decisionMedia(syn, ps, sess.decision, p, pr.User, md.LibrarySectionTitle)}
	if md.Duration == 0 {
		md.Duration = md.Media[0].Duration
	}
	mc := s.titleContainer(ctx, parent)
	mc.Metadata = []model.Metadata{md}
	mc.Size = 1
	mc.SetDecision()
	if sess.decision.Kind == frontend.DecisionDirectPlay {
		mc.Extra = []model.Attr{
			model.A("directPlayDecisionCode", codeDirectPlayOK), model.A("directPlayDecisionText", textDirectPlayOK),
			model.A("generalDecisionCode", codeDirectPlayOK), model.A("generalDecisionText", textDirectPlayOK),
		}
	} else {
		mc.Extra = []model.Attr{
			model.A("directPlayDecisionCode", codeDirectPlayError), model.A("directPlayDecisionText", textDirectPlayDisable),
			model.A("generalDecisionCode", codeConversionOK), model.A("generalDecisionText", textConversionOK),
			model.A("transcodeDecisionCode", codeConversionOK), model.A("transcodeDecisionText", textConversionOK),
		}
	}
	mc.Extra = append(mc.Extra, model.A("resourceSession", cmp.Or(pr.ClientID, p.sessionID)))
	s.write(w, r, mc)
}

func (s *Server) extraStart(w http.ResponseWriter, r *http.Request, pr *Request, p playRequest, e frontend.ExtraClip, parent *frontend.Title, dash bool) {
	ctx := r.Context()
	if s.transcoder() == nil {
		writeHTTPError(w, http.StatusServiceUnavailable)
		return
	}
	if r.Method == http.MethodHead {
		s.extraStartHead(w, r, pr, p, e, dash)
		return
	}
	unlockOwner, locked := s.lockPlaybackRequest(w, r)
	if !locked {
		return
	}
	defer unlockOwner()
	unlockEncoder, err := s.lockEncoder(ctx, p.sessionID)
	if err != nil {
		s.writeStartErr(w, r, pr, err)
		return
	}
	defer unlockEncoder()
	if !s.transcodes.claim(p.sessionID, pr.User.ID, pr.ClientID, s.now()) {
		writeHTTPError(w, http.StatusForbidden)
		return
	}
	sess, err := s.extraSessionFor(ctx, pr, &p, e)
	if err != nil {
		if e.Source == prerollSource || errors.Is(err, frontend.ErrUnauthorized) {
			s.writeErr(w, r, err)
		} else {
			// Shared fill failures are logged by the extras service.
			w.WriteHeader(http.StatusNotFound)
		}
		return
	}
	dec := sess.decision
	if dec.Kind == frontend.DecisionDirectPlay {
		caps := sess.caps
		if s.cfg().Transcode.VideoTranscodingOff() {
			caps.NoVideoTranscode = true
		}
		if sess.info.Video() != nil && caps.EffectiveAlwaysEncodeVideo() {
			opts := sess.opts
			opts.DirectPlay = false
			opts.DirectStream = false
			dec = s.transcoder().Decide(sess.info, caps, opts)
		} else {
			dec.Kind, dec.VideoCopy, dec.AudioCopy, dec.Container = frontend.DecisionRemux, true, true, "mpegts"
		}
	}
	if dec.Container == "" {
		dec.Container = "mpegts"
	}
	entry, _ := s.transcodes.get(p.sessionID)
	if existing, ok := s.transcoder().Session(p.sessionID); ok && existing != nil {
		if sess.started && sess.offset == p.offset && !frontend.OutputStopped(existing) {
			if dash {
				if ds, isDASH := existing.(frontend.DASHSession); isDASH {
					unlockEncoder()
					unlockOwner()
					s.serveStreamManifest(w, r, p.sessionID, ds.ServeManifest)
					return
				}
			} else if p.protocol == frontend.ProtocolHTTP {
				if hs, ok := existing.(frontend.HTTPSession); ok {
					unlockEncoder()
					unlockOwner()
					hs.ServeHTTP(s.prerollEncodedBytes(w, r, e.Key), r)
					return
				}
			} else {
				body := s.masterPlaylist(r, entry, existing, sess.info, dec)
				unlockEncoder()
				unlockOwner()
				writeMasterPlaylist(w, r, body)
				return
			}
		}
		s.transcoder().Stop(p.sessionID)
	}
	proto := ""
	if dash {
		proto = frontend.ProtocolDASH
	} else if p.protocol == frontend.ProtocolHTTP {
		proto = frontend.ProtocolHTTP
		dec.Container = frontend.ContainerMatroska
	}
	if sess.resolved.LocalPath == "" && sess.resolved.URL != "" {
		if remoteProxy, perr := s.extraRemoteProxy(sess.resolved.URL); perr != nil || remoteProxy != nil {
			writeHTTPError(w, http.StatusBadGateway)
			return
		}
	}
	activityCaps := sess.caps
	if activityCaps.DeviceName == "" && activityCaps.Device == "" && activityCaps.Product == "" {
		client := *pr
		client.adoptNativeDevice(r)
		activityCaps.ClientID, activityCaps.Product = client.ClientID, client.Product
		activityCaps.DeviceName = cmp.Or(client.Model, client.Platform)
	}
	startPR := *pr
	startPR.Product = cmp.Or(pr.Product, sess.caps.Product)
	hs, err := s.transcoder().StartHLS(context.WithoutCancel(ctx), frontend.HLSRequest{
		SessionID: p.sessionID, InputURL: sess.resolved.Input(), ShortMedia: true, EncoderViewer: pr.User.Username,
		MediaOwnerAlive: s.mediaOwnerCheck(p.sessionID, "extra:"+p.sessionID, pr.User.ID, e.Key),
		ShortMediaActivity: &frontend.PlaySession{
			Key: e.Key, TitleName: cmp.Or(e.Title, parent.Title), UserID: pr.User.ID,
			Username: cmp.Or(pr.User.Username, pr.User.Title),
			ClientID: activityCaps.ClientID, Client: activityCaps, Info: sess.info,
		},
		InputHeaders: sess.resolved.Headers, NoVideoTranscode: sess.caps.NoVideoTranscode,
		Info: sess.info, Decision: dec, StartOffset: p.offset, Protocol: proto,
		QualityPinned:      p.opts.QualityPinned,
		PMSDASH:            dash && !strings.EqualFold(strings.TrimSpace(pr.Product), "Plex Web"),
		JoinAudioFragments: dash && joinsDASHAudio(&startPR),
	})
	if err != nil {
		s.log.Warn("start extra session", "session", p.sessionID, "key", e.Key, "err", err)
		writeHTTPError(w, http.StatusInternalServerError)
		return
	}
	sess.decision, sess.offset, sess.started, sess.updatedAt = dec, p.offset, true, s.now()
	if s.extraPlay != nil {
		s.extraPlay.put(sess)
	}
	if entry != nil {
		s.bindTranscodeStarted(entry, dec, p.offset)
	}
	if dash {
		ds, ok := hs.(frontend.DASHSession)
		if !ok {
			s.transcoder().Stop(p.sessionID)
			writeHTTPError(w, http.StatusInternalServerError)
			return
		}
		unlockEncoder()
		unlockOwner()
		s.serveStreamManifest(w, r, p.sessionID, ds.ServeManifest)
		return
	}
	if p.protocol == frontend.ProtocolHTTP {
		stream, ok := hs.(frontend.HTTPSession)
		if !ok {
			s.transcoder().Stop(p.sessionID)
			writeHTTPError(w, http.StatusInternalServerError)
			return
		}
		unlockEncoder()
		unlockOwner()
		stream.ServeHTTP(s.prerollEncodedBytes(w, r, e.Key), r)
		return
	}
	body := s.masterPlaylist(r, entry, hs, sess.info, dec)
	unlockEncoder()
	unlockOwner()
	writeMasterPlaylist(w, r, body)
}

// extraStartHead describes the output without starting or replacing an encoder.
func (s *Server) extraStartHead(w http.ResponseWriter, r *http.Request, pr *Request, p playRequest, e frontend.ExtraClip, dash bool) {
	ctx := r.Context()
	sess, err := s.prepareExtra(ctx, pr, &p, e, false)
	if err != nil {
		switch {
		case errors.Is(err, frontend.ErrUnauthorized):
			writeHTTPError(w, http.StatusForbidden)
		case e.Source == prerollSource:
			s.writeErr(w, r, err)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
		return
	}
	if sess.resolved.LocalPath == "" && sess.resolved.URL != "" {
		if proxy, err := s.extraRemoteProxy(sess.resolved.URL); err != nil || proxy != nil {
			writeHTTPError(w, http.StatusBadGateway)
			return
		}
	}
	h := w.Header()
	h.Set("Cache-Control", "no-cache")
	switch {
	case dash:
		h.Set("Content-Type", "application/dash+xml")
	case p.protocol == frontend.ProtocolHTTP:
		h.Set("Content-Type", "video/x-matroska")
		h.Set("Accept-Ranges", "none")
		h.Set("Cache-Control", "no-store")
	default:
		h.Set("Content-Type", "application/vnd.apple.mpegurl")
	}
	w.WriteHeader(http.StatusOK)
}

// handleExtraPart serves complete cached extras with byte-range support,
// or proxies a single-file resolved URL.
// It returns false when the part is not an extra.
func (s *Server) handleExtraPart(w http.ResponseWriter, r *http.Request) bool {
	id, err := strconv.ParseInt(chi.URLParam(r, "part"), 10, 64)
	key := frontend.RatingKey(id)
	if err != nil || key.Kind() != frontend.KindExtra {
		return false
	}
	if key.IsPreroll() {
		s.prerollPart(w, r, key)
		return true
	}
	ctx := r.Context()
	pr := FromContext(ctx)
	if !s.extrasEnabled() || pr.User == nil {
		writeHTTPError(w, http.StatusNotFound)
		return true
	}
	e, ok := s.extrasLookup(key)
	if !ok {
		writeHTTPError(w, http.StatusNotFound)
		return true
	}
	parent, err := s.catalogueOrLocalTitle(ctx, pr, e.ParentKey)
	if err != nil || !s.visibleOrWatchlistTitle(ctx, pr, parent) {
		writeHTTPError(w, http.StatusNotFound)
		return true
	}
	if policy, ok := s.policy().(frontend.PlaybackAccessPolicy); ok && !policy.CanPlay(pr.User, pr.Remote, s.now()) {
		writeHTTPError(w, http.StatusForbidden)
		return true
	}
	caps := s.clientCaps(pr)
	feature := s.featureForExtra(pr, e)
	s.rememberPlayingExtra(pr, feature, e.Key)
	s.prewarmFeature(ctx, pr, feature, caps)
	w, r, finish := frontend.TrackExtraResponse(s.extrasSource(), w, r, frontend.PlaySession{
		UserID: pr.User.ID, Username: pr.User.Username, ClientID: caps.ClientID, Client: caps, Key: key, TitleName: e.Title,
	})
	defer finish()
	ctx = r.Context()
	if streams, ok := s.extrasSource().(frontend.TrailerStreams); ok && streams.ServeTrailer(w, r, key, "", nil) {
		return true
	}
	if streams, ok := s.extrasSource().(frontend.ProgressiveExtraStreams); ok && streams.CanStreamExtra(e) {
		err := rangefile.ServeExtra(w, r, streams, key, "")
		if err == nil {
			return true
		}
		if !errors.Is(err, frontend.ErrNotAvailable) {
			w.WriteHeader(http.StatusNotFound)
			return true
		}
	}
	resolved, err := s.extrasResolve(ctx, e)
	if err != nil {
		// The extras service logs shared fill failures once per cooldown.
		w.WriteHeader(http.StatusNotFound)
		return true
	}
	if resolved.LocalPath != "" {
		file, err := frontend.KeepOpen(os.Open(resolved.LocalPath))
		if err != nil {
			w.WriteHeader(http.StatusNotFound)
			return true
		}
		defer file.Close()
		w.Header().Set("Content-Type", "video/mp4")
		if err := rangefile.ServeFile(w, r, "extra.mp4", filepath.Base(resolved.LocalPath), time.Time{}, file); err != nil {
			w.WriteHeader(http.StatusNotFound)
			return true
		}
		return true
	}
	req, err := http.NewRequestWithContext(ctx, r.Method, resolved.URL, nil)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return true
	}
	for k, v := range resolved.Headers {
		req.Header.Set(k, v)
	}
	if rng := r.Header.Get("Range"); rng != "" {
		req.Header.Set("Range", rng)
	}
	client := s.extraPlay.httpClient()
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() == nil {
			proxyURL, _ := s.extraRemoteProxy(resolved.URL)
			s.log.Info("extra part proxy failed", "key", e.Key, "err", redactProxyError(err, proxyURL))
			w.WriteHeader(http.StatusNotFound)
		}
		return true
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable && req.Header.Get("Range") != "" {
		if value := resp.Header.Get("Content-Range"); value != "" {
			w.Header().Set("Content-Range", value)
		}
		w.WriteHeader(resp.StatusCode)
		return true
	}
	if (resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent) || resp.ContentLength == 0 {
		w.WriteHeader(http.StatusNotFound)
		return true
	}
	for _, h := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "ETag", "Last-Modified"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	if w.Header().Get("Accept-Ranges") == "" {
		w.Header().Set("Accept-Ranges", "bytes")
	}
	w.WriteHeader(resp.StatusCode)
	if r.Method != http.MethodHead {
		_, _ = io.Copy(w, resp.Body)
	}
	return true
}

// ---------------------------------------------------------------------------
// Trailer-masked pre-buffering and Cinema Trailers

// featureForExtra finds the feature an extra is masking: the first
// non-extra playable item after it in the viewer's play queue (a Cinema
// Trailer's feature), else the extra's own parent when playable.
func (s *Server) featureForExtra(pr *Request, e frontend.ExtraClip) frontend.RatingKey {
	if pr.User != nil && s.queues != nil {
		if key := s.queues.FollowingPlayable(pr.User.ID, pr.ClientID, e.Key, isPlayableKey); key != 0 {
			return key
		}
	}
	if isPlayableKey(e.ParentKey) {
		return e.ParentKey
	}
	return 0
}

// prewarmFeature starts background resolution and pre-buffering of the
// feature while its trailer plays, deduplicated per viewer and feature.
func (s *Server) prewarmFeature(ctx context.Context, pr *Request, feature frontend.RatingKey, caps frontend.ClientCaps) {
	if feature == 0 || pr.User == nil || s.playback() == nil {
		return
	}
	pw, ok := s.playback().(frontend.Prewarmer)
	if !ok {
		return
	}
	if s.extraPlay != nil && !s.extraPlay.shouldWarm(pr.User.ID, feature, s.now()) {
		return
	}
	bytes := s.cfg().Extras.PrewarmBytesOr()
	if b, ok := s.extrasPrewarmBytes(); ok {
		bytes = b
	}
	scheduled := pw.Prewarm(context.WithoutCancel(ctx), pr.User, feature, caps, frontend.PrewarmOptions{
		Reason: frontend.PrewarmTrailer, PrefetchBytes: bytes, DuringPlayback: true,
	})
	s.log.Info("trailer prewarm", "feature", feature, "user", pr.User.Username, "scheduled", scheduled, "bytes", bytes)
}

// cinemaTrailerKeys picks up to n trailers of other, unwatched movies
// for this viewer (PMS Cinema Trailers semantics), in candidate order.
func (s *Server) cinemaTrailerKeys(ctx context.Context, pr *Request, feature frontend.RatingKey, n int) []frontend.RatingKey {
	if n <= 0 || !s.extrasEnabled() || s.catalog() == nil || feature.IsPluginKey() {
		return nil
	}
	candidates, err := s.recommendationCandidates(ctx, pr.User, 24, func(ctx context.Context, fetch int) ([]frontend.Title, error) {
		items, err := s.catalog().Similar(ctx, feature, fetch)
		if err == nil && len(items) > 0 {
			return items, nil
		}
		page, err := s.catalog().Browse(ctx, frontend.BrowseQuery{
			Filter: frontend.Filter{Type: frontend.TypeMovie}, Sort: frontend.SortPopularity, Desc: true, Limit: fetch,
		})
		return page.Items, err
	})
	if err != nil {
		return nil
	}
	featureTitle := frontend.Title{Key: feature}
	if title, err := s.metadataTitle(ctx, pr, feature); err == nil && title != nil {
		featureTitle = *title
	}
	candidates = s.visibleTitles(ctx, pr.User, candidates)
	state := s.stateFor(ctx, pr, candidates)
	lang := s.viewerLanguage(pr)
	availability, _ := s.extrasSource().(frontend.CinemaReadiness)
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	selected := frontend.SelectCinemaTrailers(ctx, featureTitle, candidates, n,
		func(_ int, title frontend.Title) bool { return state[title.Key].ViewCount > 0 },
		func(_ int, title frontend.Title) []frontend.Extra {
			list, err := s.extrasList(ctx, &title, lang)
			if err != nil {
				return nil
			}
			clips := make([]frontend.Extra, 0, len(list))
			for _, clip := range list {
				clips = append(clips, frontend.Extra{Key: clip.Key, ParentKey: clip.ParentKey, Kind: clip.Subtype})
			}
			return clips
		},
		func(key frontend.RatingKey) bool { return availability == nil || availability.CinemaReady(ctx, key) },
	)
	var out []frontend.RatingKey
	for _, clip := range selected {
		out = append(out, clip.Key)
	}
	return out
}

func (s *Server) rememberPlayingExtra(pr *Request, feature, clip frontend.RatingKey) {
	if pr.User != nil && !s.introSequences.Feature(pr.User.ID, pr.ClientID, feature, s.now()) {
		s.introSequences.Remember(pr.User.ID, pr.ClientID, feature, []frontend.RatingKey{clip}, s.now())
	}
}

func (s *Server) keepIntroFeatureAlive(pr *Request, clip frontend.RatingKey) {
	sequence, ok := s.introSequences.Report(pr.User.ID, pr.ClientID, clip, s.now())
	if !ok {
		return
	}
	playback := s.playback()
	keeper, ok := playback.(frontend.PrerollSourceKeeper)
	if !ok {
		return
	}
	if sequence.Source != "" {
		keeper.KeepPrerollAlive(sequence.Source)
	}
	if ps, ok := playback.SessionFor(pr.User.ID, pr.ClientID, sequence.Feature); ok && ps != nil && ps.ID != sequence.Source {
		keeper.KeepPrerollAlive(ps.ID)
	}
	for _, id := range s.transcodes.forClient(pr.User.ID, pr.ClientID, sequence.Feature) {
		entry, ok := s.transcodes.get(id)
		if !ok || entry == nil || !keeper.KeepPrerollAlive(entry.playID) {
			continue
		}
		if hs, ok := s.plexHLSSession(id); ok {
			if activity, ok := hs.(frontend.TranscodeActivityToucher); ok {
				activity.Touch()
			}
		}
	}
}
