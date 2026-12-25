package app

import (
	"context"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

// Owner status presents one row per viewer, including passthrough IPTV.
// Programme sources stay private to the playout service.
type ownerPlayback struct {
	core.Playback
	app *App
}

// Sessions lists every node's visible sessions for a request.
func (p ownerPlayback) Sessions(ctx context.Context) []*core.PlaySession {
	return p.sessionsWhere(ctx, core.SessionVisible)
}

// frontendActivitySessions shares one source snapshot across the native and
// projected protocol views of the same request.
func (a *App) frontendActivitySessions(ctx context.Context) []*core.PlaySession {
	rows, _ := reqmemo.Do(ctx, "frontend:activity-sessions", func() ([]*core.PlaySession, error) {
		return (ownerPlayback{Playback: a.playback, app: a}).Sessions(ctx), nil
	})
	return rows
}

func (p ownerPlayback) consoleSessions(ctx context.Context) []*core.PlaySession {
	return p.sessionsWhere(ctx, core.SessionConsoleVisible)
}

// sessionsWhere is this node's sessions plus the other nodes' ones. The
// shared session registry is the one source for other nodes, a placed Live
// TV node included: that node writes each viewing unit there under its own
// node ID. Asking the Live TV node for its viewers as well listed every
// placed stream twice and doubled every count built on this list (#1740).
func (p ownerPlayback) sessionsWhere(ctx context.Context, keep func(*core.PlaySession) bool) []*core.PlaySession {
	out := p.localSessionsWhere(keep)
	// Other cluster nodes' streams (nil on a standalone server).
	if p.app != nil && p.app.playback != nil {
		if ctx == nil {
			ctx = context.Background()
		}
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		for _, s := range p.app.playback.RemoteSessions(ctx) {
			if keep(s) {
				out = append(out, s)
			}
		}
	}
	return out
}

// activeSessions returns only actively playing sessions under the shared
// liveness rule (excluding paused, away, starting/abandoned, idle, and stopped).
func (p ownerPlayback) activeSessions(ctx context.Context) []*core.PlaySession {
	all := p.Sessions(ctx)
	out := make([]*core.PlaySession, 0, len(all))
	for _, s := range all {
		if core.SessionActiveStream(s) && !liveProgrammeSource(s) {
			out = append(out, s)
		}
	}
	return out
}

// activeLocalSessions returns this node's actively playing sessions only.
func (p ownerPlayback) activeLocalSessions() []*core.PlaySession {
	all := p.localSessions()
	out := make([]*core.PlaySession, 0, len(all))
	for _, s := range all {
		if core.SessionActiveStream(s) && !liveProgrammeSource(s) {
			out = append(out, s)
		}
	}
	return out
}

// localSessions is this node's share of Sessions: in-memory snapshots only,
// no cluster calls, excluding away sessions.
func (p ownerPlayback) localSessions() []*core.PlaySession {
	return p.localSessionsWhere(core.SessionVisible)
}

// localConsoleSessions includes non-expired away sessions so Overview and
// Activity can render them outside the active Now Playing list.
func (p ownerPlayback) localConsoleSessions() []*core.PlaySession {
	return p.localSessionsWhere(core.SessionConsoleVisible)
}

func (p ownerPlayback) localSessionsWhere(keep func(*core.PlaySession) bool) []*core.PlaySession {
	var live []*core.PlaySession
	backends := []core.Playback{p.Playback}
	if p.app != nil {
		if p.app.livetv != nil {
			live = p.app.livetv.ViewingSessions()
		}
		if p.app.brokerPlayback != nil {
			backends = append(backends, p.app.brokerPlayback)
		}
		if p.app.spikeLibrary != nil {
			backends = append(backends, p.app.spikeLibrary.Playback())
		}
	}

	var rows []*core.PlaySession
	seen := make(map[string]int)
	add := func(s *core.PlaySession) {
		if s == nil {
			return
		}
		if i, exists := seen[s.ID]; exists {
			if core.SessionActiveStream(s) && !core.SessionActiveStream(rows[i]) {
				rows[i] = s
			}
			return
		}
		seen[s.ID] = len(rows)
		rows = append(rows, s)
	}
	encoderOwner := make(map[string]string)
	liveIDs := make(map[string]bool, len(live))
	for _, s := range live {
		add(s)
		liveIDs[s.ID] = true
		for _, id := range s.DeliveryEncoderIDs {
			encoderOwner[id] = s.ID
		}
	}
	if p.app != nil && p.app.frontends != nil && p.app.frontends.broker != nil {
		for _, s := range p.app.frontends.broker.ShortMediaSessions() {
			add(s)
		}
	}
	for _, backend := range backends {
		var snapshots []*core.PlaySession
		if manager, ok := backend.(*playback.Manager); ok {
			if manager != nil {
				snapshots = manager.ActivitySessions()
			}
		} else if backend != nil {
			snapshots = backend.Sessions()
		}
		for _, s := range snapshots {
			if s != nil && liveIDs[s.PlaybackGroup] {
				i := seen[s.PlaybackGroup]
				if core.SessionActiveStream(s) && !liveProgrammeSource(s) && !core.SessionActiveStream(rows[i]) {
					row := *rows[i]
					row.Liveness = core.SessionLivenessPlaying
					rows[i] = &row
				}
				continue
			}
			if s != nil && liveProgrammeSource(s) {
				continue // Ether reads for a channel: nobody pressed this
			}
			add(s)
		}
	}
	if p.app != nil && p.app.stats != nil {
		for _, resumed := range p.app.stats.RestartedSessions() {
			matched := false
			for _, row := range rows {
				if row.UserID == resumed.UserID && row.Key == resumed.Key &&
					row.Client.Protocol == resumed.Client.Protocol &&
					(row.ClientID == resumed.ClientID || row.Client.ClientID == resumed.ClientID) &&
					keep(row) {
					matched = true
					break
				}
			}
			if !matched {
				add(resumed)
			}
		}
	}

	if p.app != nil && p.app.transcoder != nil {
		for _, enc := range p.app.transcoder.ActiveMediaSessions() {
			id := enc.ID
			if ownerID := encoderOwner[id]; ownerID != "" {
				id = ownerID
			} else if enc.ActivitySourceID != "" {
				id = enc.ActivitySourceID
			} else if f := p.app.frontends; f != nil && f.broker != nil {
				if source := f.broker.EncoderPlayback(id); source != nil {
					id = source.ID
				}
			}
			if i, ok := seen[id]; ok {
				source := rows[i]
				if !core.SessionPaused(source) && !core.SessionAway(source) && !core.SessionActiveStream(source) {
					row := *source
					row.PreparedOnly = false
					row.Liveness = core.SessionLivenessPlaying
					row.Encoder = enc.Encoder
					row.Decision = enc.Decision
					row.DecisionVideoCopy, row.DecisionAudioCopy = enc.DecisionVideoCopy, enc.DecisionAudioCopy
					rows[i] = &row
				}
				continue
			}
			// A bare encoder can be a cluster worker or a retired input. Only
			// standalone clips supply their own playback identity.
			if enc.Key != 0 && enc.TitleName != "" && enc.UserID != 0 {
				add(enc)
			}
		}
	}
	out := make([]*core.PlaySession, 0, len(rows))
	for _, s := range rows {
		if keep(s) {
			out = append(out, s)
		}
	}
	return out
}

// liveProgrammeSource reports Ether's own reading of a film for a channel. The
// channel's viewers are listed; this is not one of them.
func liveProgrammeSource(s *core.PlaySession) bool {
	return core.IsChannelInput(s.ClientID) || core.IsChannelInput(s.Client.ClientID)
}

func (p ownerPlayback) Session(ctx context.Context, id string) (*core.PlaySession, bool) {
	for _, s := range p.consoleSessions(ctx) {
		if s.ID == id {
			return s, true
		}
	}
	return nil, false
}

const ownerStopMessage = "The server owner has ended this stream."

func (a *App) stopOwnerSession(id string) error {
	return a.terminateSession(context.Background(), id, "owner", "owner_stopped", ownerStopMessage)
}

// stopOwnerSessionWithReason stops a session with a custom client-visible
// message (Flows' playback.stop_session action, Plex terminate). It shares
// terminateSession's single stop path, so playback.session.terminated fires
// exactly once.
func (a *App) stopOwnerSessionWithReason(ctx context.Context, id, reason string) error {
	if strings.TrimSpace(reason) == "" {
		reason = ownerStopMessage
	}
	return a.terminateSession(ctx, id, "owner", "owner_stopped", reason)
}

func (a *App) terminateSession(ctx context.Context, id, actor, reason, message string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var viewerID int64
	if ps, ok := (ownerPlayback{Playback: a.playback, app: a}).Session(ctx, id); ok && ps != nil {
		viewerID = ps.UserID
	}
	if a.frontends != nil {
		a.frontends.noteOwnerStop(id, message)
		if a.frontends.broker != nil {
			a.frontends.broker.StopPlayback(ctx, id)
		}
	}
	var stopErr error
	stoppedLive := false
	if a.liveTVRemote() {
		for _, s := range a.placedViewingSessions() {
			if s.ID == id {
				_, stopErr = callLiveTVWorker[any](ctx, a, "owner-stop", liveTVWorkRequest{ID: id})
				stoppedLive = true
				break
			}
		}
	}
	if a.livetv != nil && !stoppedLive {
		for _, s := range a.livetv.ViewingSessions() {
			if s.ID == id {
				stopErr = a.livetv.Stop(ctx, id, &core.User{IsOwner: true})
				stoppedLive = true
				break
			}
		}
	}
	if !stoppedLive {
		// Broker retirement can leave the source on the owner list. The named
		// session still has to stop.
		if a.brokerPlayback != nil {
			a.brokerPlayback.Stop(id)
		}
		if a.spikeLibrary != nil {
			a.spikeLibrary.Playback().Stop(id)
		}
		if a.playback != nil {
			a.playback.Stop(id)
		}
		if a.transcoder != nil {
			a.transcoder.Stop(id)
		}
	}
	a.publishEvent(
		events.EventPlaybackSessionTerminated,
		events.PlaybackSessionTerminatedPayload{
			SessionID: id,
			PlayID:    id,
			ViewerID:  viewerID,
			Actor:     actor,
			Reason:    reason,
			Message:   message,
		},
		events.WithCorrelation(events.Correlation{
			SessionID: id,
			PlayID:    id,
			ViewerID:  viewerID,
		}),
	)
	return stopErr
}
