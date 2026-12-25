package plex

import (
	"context"
	"hash/fnv"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// Live TV viewers appear in /status/sessions and in "playing" notifications
// the way PMS lists them, so the plex.tv dashboard, Plex Dash and Tautulli
// show them (#1754).

// liveSessionKeyBase keeps Live TV sessionKeys clear of the catalogue's
// sequential ones. Every node derives the same key from the session ID.
const liveSessionKeyBase = 1_000_000_000

func liveSessionKey(id string) int {
	h := fnv.New32a()
	h.Write([]byte(id))
	return liveSessionKeyBase + int(h.Sum32()%liveSessionKeyBase)
}

// liveTerminationID keys an owner stop for a viewer's Live TV session; that
// viewer's next timeline carries the reason.
func liveTerminationID(userID int64, id string) string {
	return "live/" + strconv.FormatInt(userID, 10) + "/" + id
}

// liveReport is the last timeline a Plex player sent for a Live TV session.
type liveReport struct {
	userID   int64
	clientID string
	state    string
	offset   time.Duration
	at       time.Time
}

type liveReports struct {
	mu sync.Mutex
	m  map[string]liveReport
}

func (l *liveReports) set(id string, r liveReport) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.m == nil {
		l.m = map[string]liveReport{}
	}
	l.m[id] = r
}

func (l *liveReports) get(id string) (liveReport, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, ok := l.m[id]
	return r, ok
}

func (l *liveReports) take(id string) (liveReport, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, ok := l.m[id]
	delete(l.m, id)
	return r, ok
}

func (l *liveReports) snapshot() map[string]liveReport {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.m) == 0 {
		return nil
	}
	out := make(map[string]liveReport, len(l.m))
	for id, r := range l.m {
		out[id] = r
	}
	return out
}

// liveViewers lists the Plex players watching Live TV that viewer may see:
// every one for the owner, their own for anyone else. A clustered host lists
// every node's viewers once from the shared session list.
func (s *Server) liveViewers(ctx context.Context, viewer *frontend.User) []*frontend.PlaySession {
	ltv := s.svc().liveTV
	if ltv == nil || viewer == nil {
		return nil
	}
	var all []*frontend.PlaySession
	if activity, ok := ltv.(frontend.LiveTVActivity); ok {
		all = activity.LiveViewers(ctx)
	} else {
		all = ltv.ViewingSessions()
	}
	out := make([]*frontend.PlaySession, 0, len(all))
	for _, ps := range all {
		if ps == nil || ps.LiveChannel == nil || ps.Archive != nil || ps.Client.Protocol != "plex" ||
			frontend.IsChannelInput(ps.ClientID) || !frontend.SessionVisible(ps) {
			continue
		}
		if !viewer.IsOwner && ps.UserID != viewer.ID {
			continue
		}
		out = append(out, ps)
	}
	slices.SortFunc(out, func(a, b *frontend.PlaySession) int { return liveSessionKey(a.ID) - liveSessionKey(b.ID) })
	return out
}

// liveStatusSessions renders Live TV viewers as PMS /status/sessions rows.
func (s *Server) liveStatusSessions(r *http.Request, viewer *frontend.User, vela []frontend.VelaPlayback) []model.Metadata {
	ctx := r.Context()
	viewers := s.liveViewers(ctx, viewer)
	if len(viewers) == 0 && len(vela) == 0 {
		return nil
	}
	// One lookup supplies programme and stream details for this node's (or
	// the placed Live TV node's) sessions; others render from the session list.
	infos := make(map[string]frontend.LiveTVSessionInfo)
	if ltv := s.svc().liveTV; ltv != nil {
		for _, info := range ltv.Sessions(ctx, viewer) {
			infos[info.ID] = info
		}
	}
	users := map[int64]frontend.User{viewer.ID: *viewer}
	out := make([]model.Metadata, 0, len(viewers)+len(vela))
	add := func(ps *frontend.PlaySession, row frontend.VelaPlayback) {
		info, ok := infos[ps.ID]
		if !ok {
			info = liveInfoFromSession(ps)
		}
		u, ok := users[ps.UserID]
		if !ok {
			if found, exists := s.lookupUser(ctx, ps.UserID); exists {
				u = found
			} else {
				u = frontend.User{ID: ps.UserID, Username: ps.Username, Title: ps.Username}
			}
			users[ps.UserID] = u
		}
		out = append(out, s.liveStatusMetadata(r, ps, info, u, row))
	}
	for _, ps := range viewers {
		add(ps, frontend.VelaPlayback{})
	}
	slices.SortFunc(vela, func(a, b frontend.VelaPlayback) int { return velaSessionKey(a.SessionID) - velaSessionKey(b.SessionID) })
	for _, row := range vela {
		add(row.Playback, row)
	}
	return out
}

// liveInfoFromSession describes a session another node serves from its
// shared session row.
func liveInfoFromSession(ps *frontend.PlaySession) frontend.LiveTVSessionInfo {
	info := frontend.LiveTVSessionInfo{ID: ps.ID, StartedAt: ps.StartedAt,
		Channel: frontend.LiveTVChannel{ID: ps.LiveChannel.ID, Name: ps.LiveChannel.Name, Number: ps.LiveChannel.Number}}
	if ps.Info.Video() != nil {
		mi := ps.Info
		info.MediaInfo = &mi
	}
	if ps.TitleName != "" && ps.TitleName != ps.LiveChannel.Name {
		info.Programme = &frontend.LiveTVProgramme{ChannelID: ps.LiveChannel.ID, Item: frontend.LiveTVItem{Key: ps.Key, Title: ps.TitleName, Live: true}}
	}
	return info
}

func (s *Server) liveStatusMetadata(r *http.Request, ps *frontend.PlaySession, info frontend.LiveTVSessionInfo, u frontend.User, vela frontend.VelaPlayback) model.Metadata {
	md := s.liveSessionMetadataWithLogo(info, s.liveGuideLogo(r, info.Channel), vela.SessionID == "")
	accountID := plexAccountID(u)
	if u.Delegated {
		accountID = s.plexAccountIDFor(r.Context(), &u)
	}
	md.User = &model.SessionUser{ID: strconv.FormatInt(accountID, 10), Thumb: s.accountAvatarURL(r, &u), Title: u.Title}
	if md.User.Title == "" {
		md.User.Title = u.Username
	}
	c := ps.Client
	sessionID := ps.ID
	state := "playing"
	if vela.SessionID != "" {
		sessionID = vela.SessionID
		md.SessionKey = strconv.Itoa(velaSessionKey(sessionID))
		md.ViewOffset = ms(velaViewOffset(ps))
		state = velaPlaybackState(ps)
		c.Product, c.ClientID = "Vela", vela.DeviceID
	} else {
		report, reported := s.liveReports.get(ps.ID)
		switch {
		case reported && report.state != "" && report.state != "stopped":
			state = report.state
		case frontend.SessionPaused(ps):
			state = "paused"
		case ps.ViewerState == "" && !ps.StartupMediaServed && ps.BytesServed == 0:
			state = "buffering"
		}
		md.SessionKey = strconv.Itoa(liveSessionKey(ps.ID))
		if reported {
			md.ViewOffset = ms(report.offset)
		}
	}
	client := &Request{Product: c.Product, Platform: c.Platform, PlatformVersion: c.PlatformVersion, Device: c.Device, DeviceName: c.DeviceName, Model: c.Model, ClientID: c.ClientID, Version: c.Version}
	title := c.DeviceName
	if title == "" {
		title = c.Device
	}
	var remotePublic string
	if c.Remote {
		remotePublic = c.ClientIP
	}
	md.Player = &model.Player{
		Address:             c.ClientIP,
		Device:              c.Device,
		MachineIdentifier:   c.ClientID,
		Model:               c.Model,
		Platform:            c.Platform,
		PlatformVersion:     c.PlatformVersion,
		Product:             c.Product,
		Profile:             resolvedPlayerProfile(client),
		RemotePublicAddress: remotePublic,
		State:               state,
		Title:               title,
		Version:             c.Version,
		Local:               !c.Remote,
		UserID:              accountID,
	}
	loc := "lan"
	if c.Remote {
		loc = "wan"
	}
	md.Session = &model.Session{ID: sessionID, Location: loc}
	decision := snapshotDeliveryDecision(ps)
	if info.MediaInfo != nil {
		md.Session.Bandwidth = plannedBandwidth(*info.MediaInfo, decision)
	}
	if ts, ok := snapshotTranscodeSession(ps, info.MediaInfo, sessionID, decision); ok {
		md.TranscodeSession = ts
		markSessionTranscoding(&md)
	}
	return md
}

func snapshotDeliveryDecision(ps *frontend.PlaySession) frontend.Decision {
	if ps.DeliveryDecision != nil {
		return *ps.DeliveryDecision
	}
	return frontend.Decision{Kind: ps.Decision, VideoCopy: ps.DecisionVideoCopy, AudioCopy: ps.DecisionAudioCopy}
}

// snapshotTranscodeSession describes an HLS remux or conversion from the
// shared playback status, including Live TV and Vela's broker sessions.
func snapshotTranscodeSession(ps *frontend.PlaySession, info *frontend.MediaInfo, id string, dec frontend.Decision) (*model.TranscodeSess, bool) {
	if dec.Kind != frontend.DecisionRemux && dec.Kind != frontend.DecisionTranscode {
		return nil, false
	}
	streamDecision := func(copied bool) string {
		if copied {
			return "copy"
		}
		return "transcode"
	}
	container := dec.Container
	if container == "" {
		container = "mpegts"
	}
	ts := &model.TranscodeSess{
		Key: "/transcode/sessions/" + id, Context: "streaming", Protocol: frontend.ProtocolHLS, Container: container,
		VideoDecision: streamDecision(dec.VideoCopy), AudioDecision: streamDecision(dec.AudioCopy),
		VideoCodec: dec.VideoCodec, AudioCodec: dec.AudioCodec,
	}
	if info != nil {
		if v := info.Video(); v != nil {
			ts.SourceVideoCodec = v.Codec
			if dec.VideoCopy {
				ts.VideoCodec, ts.Width, ts.Height = v.Codec, v.Width, v.Height
			}
		}
		for _, st := range info.Streams {
			if st.Type == "audio" {
				ts.SourceAudioCodec = st.Codec
				if dec.AudioCopy {
					ts.AudioCodec, ts.AudioChannels = st.Codec, st.Channels
				}
				break
			}
		}
	}
	if enc := ps.Encoder; enc != nil {
		ts.Speed = enc.Speed
		ts.TranscodeHwDecoding, ts.TranscodeHwEncoding = enc.HWDecoder, enc.HWEncoder
		ts.TranscodeHwRequested = enc.HWDecoder != "" || enc.HWEncoder != ""
		if !dec.VideoCopy && enc.OutputHeight > 0 {
			ts.Height = enc.OutputHeight
		}
	}
	return ts, true
}

// notifyLivePlaying sends the "playing" notification a catalogue play sends,
// for a Live TV session.
func (s *Server) notifyLivePlaying(id string, userID int64, clientID, state string, offset time.Duration, transcoding bool) {
	n := model.PlaySessionStateNotification{
		SessionKey:       strconv.Itoa(liveSessionKey(id)),
		ClientIdentifier: clientID,
		RatingKey:        id,
		Key:              "/livetv/sessions/" + id,
		ViewOffset:       ms(offset),
		State:            state,
	}
	if transcoding && state != "stopped" {
		n.TranscodeSession = id
	}
	s.publishNotification(model.NotificationContainer{Type: "playing", Size: 1, PlaySessionStateNotification: []model.PlaySessionStateNotification{n}}, userID)
}

// noteLiveTimeline records a Plex player's Live TV timeline and tells
// dashboards about it.
func (s *Server) noteLiveTimeline(id string, pr *Request, state string, offset time.Duration) {
	if pr == nil || pr.User == nil {
		return
	}
	switch state {
	case "playing", "paused", "buffering":
	default:
		return
	}
	s.liveReports.set(id, liveReport{userID: pr.User.ID, clientID: pr.ClientID, state: state, offset: offset, at: s.now()})
	s.notifyLivePlaying(id, pr.User.ID, pr.ClientID, state, offset, s.liveTranscoding(id))
}

// liveTranscoding reports whether this node remuxes or converts the session.
func (s *Server) liveTranscoding(id string) bool {
	ltv := s.svc().liveTV
	if ltv == nil {
		return false
	}
	for _, ps := range ltv.ViewingSessions() {
		if ps != nil && ps.ID == id {
			k := snapshotDeliveryDecision(ps).Kind
			return k == frontend.DecisionRemux || k == frontend.DecisionTranscode
		}
	}
	return false
}

// endLiveReport sends the stopped notification for a Live TV session that
// ended, once.
func (s *Server) endLiveReport(id string, fallbackUser int64, fallbackClient string) {
	report, ok := s.liveReports.take(id)
	if !ok {
		report = liveReport{userID: fallbackUser, clientID: fallbackClient}
	}
	if report.userID == 0 {
		return
	}
	s.notifyLivePlaying(id, report.userID, report.clientID, "stopped", report.offset, false)
}

// stopLiveSession is a Plex player's own Live TV stop.
func (s *Server) stopLiveSession(ctx context.Context, id string, pr *Request) error {
	if err := s.svc().liveTV.Stop(ctx, id, pr.User); err != nil {
		return err
	}
	if pr.User != nil {
		s.endLiveReport(id, pr.User.ID, pr.ClientID)
	}
	return nil
}

// terminateLive ends a Live TV viewer from /status/sessions/terminate.
func (s *Server) terminateLive(ctx context.Context, owner *frontend.User, id, reason string) bool {
	var target *frontend.PlaySession
	for _, ps := range s.liveViewers(ctx, owner) {
		if ps.ID == id {
			target = ps
			break
		}
	}
	if target == nil {
		return false
	}
	s.setOwnerTermination(liveTerminationID(target.UserID, id), reason)
	report, reported := s.liveReports.take(id)
	if !reported {
		report = liveReport{userID: target.UserID, clientID: target.Client.ClientID}
	}
	ltv := s.svc().liveTV
	var err error
	if activity, ok := ltv.(frontend.LiveTVActivity); ok {
		err = activity.EndLiveViewer(ctx, id, reason)
	} else {
		err = ltv.Stop(ctx, id, owner)
	}
	if err != nil {
		s.log.Warn("end Live TV session", "session", id, "err", err)
	}
	s.notifyLivePlaying(id, report.userID, report.clientID, "stopped", report.offset, false)
	return true
}

// expireLiveReports sends stopped for Live TV sessions that ended without a
// stopped timeline (closed app, reaped session).
func (s *Server) expireLiveReports(now time.Time) {
	reports := s.liveReports.snapshot()
	if len(reports) == 0 {
		return
	}
	ltv := s.svc().liveTV
	active := map[string]bool{}
	if ltv != nil {
		for _, ps := range ltv.ViewingSessions() {
			if ps != nil {
				active[ps.ID] = true
			}
		}
	}
	for id, r := range reports {
		if active[id] && now.Sub(r.at) < 6*time.Hour {
			continue
		}
		s.endLiveReport(id, 0, "")
	}
}
