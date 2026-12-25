package plex

import (
	"context"
	"hash/fnv"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// Keep these keys separate from native Plex VOD and Live TV session keys.
// The public Vela session ID stays the same when its playback source changes.
func velaSessionKey(id string) int {
	const base = 2 * liveSessionKeyBase
	const limit = 1 << 31
	h := fnv.New32a()
	_, _ = h.Write([]byte(id))
	return base + int(h.Sum32()%(limit-base))
}

func (s *Server) appendVelaSessions(ctx context.Context, viewer *frontend.User, entries []playEntry) ([]playEntry, []frontend.VelaPlayback) {
	list := s.getHost().VelaPlayback
	if list == nil {
		return entries, nil
	}
	users := map[int64]frontend.User{viewer.ID: *viewer}
	owner := viewer.IsOwner && !viewer.Delegated
	seen := make(map[string]bool)
	var live []frontend.VelaPlayback
	for _, row := range list(ctx, viewer) {
		ps := row.Playback
		if row.SessionID == "" || seen[row.SessionID] || ps == nil || ps.Client.Protocol != "vela" || ps.PreparedOnly ||
			!frontend.SessionVisible(ps) || (!owner && ps.UserID != viewer.ID) ||
			frontend.IsChannelInput(ps.ClientID) || frontend.IsChannelInput(ps.Client.ClientID) {
			continue
		}
		seen[row.SessionID] = true
		if ps.LiveChannel != nil {
			live = append(live, row)
			continue
		}
		if ps.Key == 0 {
			continue
		}
		u, ok := users[ps.UserID]
		if !ok {
			u, ok = s.lookupUser(ctx, ps.UserID)
			if !ok {
				continue
			}
			users[ps.UserID] = u
		}
		entries = append(entries, playEntry{
			sessionKey: velaSessionKey(row.SessionID), user: u, key: ps.Key, client: velaPlayer(row),
			state: velaPlaybackState(ps), offset: velaViewOffset(ps), vela: ps,
		})
	}
	return entries, live
}

func velaPlayer(row frontend.VelaPlayback) Request {
	c := row.Playback.Client
	return Request{
		Product: "Vela", ClientID: row.DeviceID, SessionID: row.SessionID,
		Platform: c.Platform, PlatformVersion: c.PlatformVersion, Device: c.Device, DeviceName: c.DeviceName,
		Model: c.Model, Version: c.Version, RemoteIP: parseAddr(c.ClientIP), Remote: c.Remote,
	}
}

func velaPlaybackState(ps *frontend.PlaySession) string {
	if ps.ViewerState == "paused" || frontend.SessionPaused(ps) {
		return "paused"
	}
	if ps.ViewerState == "buffering" || (ps.LiveChannel != nil && ps.ViewerState == "" && !ps.StartupMediaServed && ps.BytesServed == 0) {
		return "buffering"
	}
	return "playing"
}

func velaViewOffset(ps *frontend.PlaySession) time.Duration {
	if ps.ViewOffset == nil {
		return 0
	}
	return time.Duration(*ps.ViewOffset) * time.Millisecond
}

func applyVelaSessionMedia(md *model.Metadata, title *frontend.Title, e playEntry) {
	ps := e.vela
	if title != nil && !ps.Info.Estimated && ps.Info.Container != "" {
		media := buildMedia(title, ps.Info, title.UpdatedAt.Unix())
		md.Media = []model.Media{media}
		if md.Duration == 0 {
			md.Duration = media.Duration
		}
	}
	dec := snapshotDeliveryDecision(ps)
	if ts, ok := snapshotTranscodeSession(ps, &ps.Info, e.client.SessionID, dec); ok {
		ts.Duration = ms(ps.Info.Duration)
		md.TranscodeSession = ts
		markSessionTranscoding(md)
	}
}

func (s *Server) velaPlayingEvents(ctx context.Context, viewer *frontend.User, sub *subscriber) <-chan frontend.Event {
	if len(sub.filters) != 0 && !sub.filters["playing"] {
		return nil
	}
	events := s.getHost().Events
	if events == nil {
		return nil
	}
	ch, _ := events.Subscribe(ctx, frontend.EventScope{Viewer: viewer, Owner: viewer.IsOwner && !viewer.Delegated, VelaPlaybackOnly: true})
	return ch
}

func velaPlayingNotification(event frontend.Event) (notification, bool) {
	session := event.Session
	if session == nil || session.Protocol != "vela" || session.ID == "" || session.Purpose != "" {
		return notification{}, false
	}
	n := model.PlaySessionStateNotification{SessionKey: strconv.Itoa(velaSessionKey(session.ID)), ClientIdentifier: session.Device.ID}
	switch {
	case session.Channel != "" && event.PlaybackID != "":
		n.RatingKey, n.Key = event.PlaybackID, "/livetv/sessions/"+event.PlaybackID
	case session.Item != 0 && session.Channel == "":
		n.RatingKey = session.Item.String()
		n.Key = "/library/metadata/" + n.RatingKey
	default:
		return notification{}, false
	}
	switch {
	case event.Type == "SessionStopped":
		n.State = "stopped"
	case event.Type == "SessionUpdated" && event.Timeline != nil:
		switch event.Timeline.State {
		case "playing", "paused", "buffering":
			n.State = event.Timeline.State
		default:
			// SessionStopped is the terminal event after the broker retires the session.
			return notification{}, false
		}
	default:
		return notification{}, false
	}
	if event.Timeline != nil {
		n.ViewOffset = ms(event.Timeline.Position)
	}
	// The broker's Live TV PlayMethod is a default. The status snapshot
	// supplies its actual delivery decision when the dashboard refreshes.
	if n.State != "stopped" && session.Channel == "" && (session.PlayMethod == "Transcode" || session.PlayMethod == "DirectStream") {
		n.TranscodeSession = session.ID
	}
	return encodeNotification(model.NotificationContainer{
		Type: "playing", Size: 1, PlaySessionStateNotification: []model.PlaySessionStateNotification{n},
	})
}
