package app

import (
	"cmp"
	"context"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/langtag"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/subtitles"
	"github.com/braedonsaunders/ether/internal/trackprefs"
)

var _ frontend.SourceTrackReader = subtitleSurface{}

func subtitleTrackScope(title *core.Title, device string) trackprefs.Scope {
	scope := trackprefs.Scope{Device: device}
	if title.ShowKey != 0 {
		scope.Series = strconv.FormatInt(int64(title.ShowKey), 10)
	} else if title.Key.Kind() == core.KindEpisode {
		scope.Series = strconv.FormatInt(int64(core.ShowKey(title.Key.TMDB())), 10)
	}
	if section, ok := brokerSectionFor(func(core.MediaType) (int, bool) { return 0, false })(title.Type); ok {
		scope.Library = strconv.Itoa(section)
	}
	return scope
}

func (s subtitleSurface) ProjectSourceTracks(ctx context.Context, request frontend.SourceTrackRequest) core.MediaInfo {
	info := request.Media
	if s.app == nil || s.app.subtitles == nil || request.Access.Viewer == nil || request.Title == nil ||
		request.Access.Device.ID == "" || info.Estimated || info.ExternalProbe || info.StreamListIncomplete || info.Video() == nil ||
		request.ReleaseName == "" || (request.ReleaseID == "" && request.SourceRevision == "") || ctx.Err() != nil {
		return info
	}
	user, title := request.Access.Viewer, request.Title
	src := subtitles.PreparedTrackSource{ReleaseID: request.ReleaseID, Revision: request.SourceRevision, Size: cmp.Or(info.FileSize, info.Size)}
	rel := core.Release{ID: request.ReleaseID, Name: request.ReleaseName, GUID: request.ReleaseGUID}
	info.Streams = append(core.CloneMediaInfo(info).Streams, s.CachedReleaseSidecars(ctx, title, user, info, rel)...)
	if s.app.trackprefs == nil || s.app.cfg == nil || request.ManualSubtitle || !s.app.subtitles.Enabled() {
		return info
	}
	rules, understood, remembered, err := s.app.trackprefs.AutomaticSubtitleRules(ctx, user.ID, title.Key, title.Language, subtitleTrackScope(title, request.Access.Device.ID))
	if err != nil {
		return info
	}
	p := subtitles.AutomaticPlayback{Title: title, Viewer: user.ID, Release: request.ReleaseName, Playing: true,
		Remembered: remembered, Languages: rules.SubtitleLanguages, UnderstoodAudio: understood,
		Preferences: subtitles.Preferences{Mode: rules.SubtitleMode, Style: rules.SubtitleStyle}, Streams: info.Streams}
	deadline := request.BackgroundUntil
	p.AtStart = request.AtStart
	if !request.RequestedAt.IsZero() {
		p.AtStart, p.Foreground, p.RequestedAt = true, true, request.RequestedAt
		deadline = frontend.StartupTrackDeadline(request.RequestedAt, request.SourceOpenedAt)
	}
	if request.Access.Protocol == "plex" {
		p.Streams = s.app.subtitles.WithoutMaterializedPreparedTracks(p, src)
	}
	budget := subtitles.NewAutomaticBudget(s.app.db)
	tracks := s.app.subtitles.PrepareTracks(ctx, s.app.background.Start, budget, p, src, deadline)
	checkCtx := ctx
	if len(tracks) != 0 && !deadline.IsZero() {
		var cancel context.CancelFunc
		checkCtx, cancel = context.WithDeadline(ctx, subtitles.StartupSearchDeadline(deadline, request.RequestedAt, time.Now()))
		defer cancel()
	}
	tracks = slices.DeleteFunc(tracks, func(track core.StreamInfo) bool {
		return !s.app.subtitles.CanSelectPreparedTrack(checkCtx, budget, user.ID, title.Key, request.PlayID, src, track.ExternalURL)
	})
	if request.Access.Protocol == "plex" && len(tracks) == 0 {
		// A running play keeps its track when the search result has expired
		// and the viewer's rules still ask for it.
		needed := subtitles.NeededAutomaticLanguages(p)
		for _, stream := range info.Streams {
			if subtitles.IsPreparedTrack(stream.ExternalURL) && stream.PreparedSubtitleCacheURL != "" &&
				slices.ContainsFunc(needed, func(lang string) bool { return langtag.MatchTier(lang, stream.Language) > 0 }) &&
				s.app.subtitles.CanSelectPreparedTrack(checkCtx, budget, user.ID, title.Key, request.PlayID, src, stream.ExternalURL) {
				stream.Default = false
				tracks = append(tracks, stream)
				break
			}
		}
	}
	if len(tracks) != 0 && !request.SuppressAutomaticSelection && s.app.cfg.Read().OpenSubtitles.AutomaticPreferred {
		tracks[0].Default = true
	}
	if request.Access.Protocol == "plex" {
		info.Streams = slices.DeleteFunc(info.Streams, func(stream core.StreamInfo) bool {
			return subtitles.IsPreparedTrack(stream.ExternalURL) && !slices.ContainsFunc(tracks, func(track core.StreamInfo) bool {
				return core.PreparedSubtitleWireKey(track.ExternalURL) == core.PreparedSubtitleWireKey(stream.ExternalURL)
			})
		})
		for i := range tracks {
			tracks[i].ExternalURL = core.PreparedSubtitleWireKey(tracks[i].ExternalURL)
			replaced := false
			streams := info.Streams[:0]
			for _, stream := range info.Streams {
				if stream.ExternalURL != tracks[i].ExternalURL && stream.ExternalURL != tracks[i].PreparedSubtitleCacheURL {
					streams = append(streams, stream)
				} else if !replaced {
					tracks[i].Index = stream.Index
					streams = append(streams, tracks[i])
					replaced = true
				}
			}
			info.Streams = streams
		}
	}
	info.Streams = append(info.Streams, core.MergeSidecars(info.Streams, tracks)...)
	return info
}

func (a *App) prepareDetailTracks(title *core.Title, user *core.User, caps core.ClientCaps, rel core.Release, info core.MediaInfo) {
	if a.markers != nil && title != nil {
		a.markers.WarmForViewer(title.Key, info) // so that Play has them without waiting
	}
	if a.subtitles == nil || !a.subtitles.Enabled() || title == nil || user == nil || caps.ClientID == "" {
		return
	}
	a.background.Start(func(ctx context.Context) {
		surface := subtitleSurface{app: a, surface: string(caps.Protocol)}
		protocol := frontend.Protocol(caps.Protocol)
		device := caps.ClientID
		if protocol != "plex" {
			device = strings.TrimPrefix(device, frontend.PlaybackClientID(protocol, ""))
		}
		media := surface.ProjectSourceTracks(ctx, frontend.SourceTrackRequest{
			Access: frontend.SessionAccess{Viewer: user, Device: frontend.Device{ID: device}, Protocol: protocol},
			Title:  title, Media: info, ReleaseID: rel.ID, ReleaseName: rel.Name, BackgroundUntil: time.Now().Add(15 * time.Second),
		})
		for _, track := range media.Streams[len(info.Streams):] {
			if frontend.IsPreparedSourceTrack(track.ExternalURL) {
				a.notifySourceTracks(ctx, title, user.ID)
				break
			}
		}
	})
}

// beginPlayTracks starts the subtitle search of a Play before its queue and menu
// are written, which can take seconds on a busy server. They join the search.
func (a *App) beginPlayTracks(title *core.Title, user *core.User, caps core.ClientCaps, rel core.Release, info core.MediaInfo) {
	if a.subtitles == nil || !a.subtitles.Enabled() || title == nil || user == nil || caps.ClientID == "" {
		return
	}
	a.background.Start(func(ctx context.Context) {
		subtitleSurface{app: a, surface: string(caps.Protocol)}.ProjectSourceTracks(ctx, frontend.SourceTrackRequest{
			Access: frontend.SessionAccess{Viewer: user, Device: frontend.Device{ID: caps.ClientID}, Protocol: frontend.Protocol(caps.Protocol)},
			Title:  title, Media: info, ReleaseID: rel.ID, ReleaseName: rel.Name, AtStart: true, SuppressAutomaticSelection: true,
		})
	})
}

func (a *App) notifySourceTracks(ctx context.Context, title *core.Title, viewer int64) {
	if ctx.Err() != nil || a.frontends == nil || a.frontends.registry == nil {
		return
	}
	if inst, ok := a.frontends.registry.Instance("plex"); ok {
		if observer, ok := inst.(frontend.DetailMediaObserver); ok {
			observer.NotifyDetailMedia(title.Key, title.Type, title.Title, viewer)
		}
	}
	if a.sessionEvents != nil {
		_ = a.sessionEvents.Publish(ctx, frontend.Event{Type: "LibraryChanged", Cause: frontend.EventCauseItemUpdated, ViewerID: viewer, Item: title.Key})
	}
}

func (a *App) openPreparedSubtitle(ctx context.Context, ps *core.PlaySession, id, format string) (io.ReadCloser, string, error) {
	if ps == nil || ps.PreparedOnly || a.playback == nil || a.subtitles == nil {
		return nil, "", core.ErrNotFound
	}
	wait := 10 * time.Second
	switch ps.Client.Protocol {
	case "plex", "vela":
		wait = 9 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	revision := core.SourceRevision(ps)
	lease, err := a.leasePreparedSubtitle(ctx, ps, revision)
	if err != nil {
		return nil, "", err
	}
	defer lease.Close()
	defer context.AfterFunc(lease.Context, cancel)()
	src := preparedSubtitleSource(lease, revision)
	return a.subtitles.OpenPreparedTrack(ctx, a.preparedSubtitleWorker(lease.Context), subtitles.NewAutomaticBudget(a.db), ps.UserID, ps.Key, ps.ID, src, id, format)
}

func (a *App) leasePreparedSubtitle(ctx context.Context, ps *core.PlaySession, revision string) (*playback.SubtitleSource, error) {
	lease, err := a.playback.LeaseStartingSubtitleSource(ctx, ps.ID, revision)
	if err != nil && ps.ViewerState == "paused" {
		lease, err = a.playback.LeaseManualSubtitleSource(ctx, ps.ID, revision)
	}
	return lease, err
}

func preparedSubtitleSource(lease *playback.SubtitleSource, revision string) subtitles.PreparedTrackSource {
	return subtitles.PreparedTrackSource{Revision: revision, ReleaseID: lease.Session.Source.ReleaseID(), Size: lease.Session.Source.Size()}
}

func (a *App) matchesPreparedSubtitle(ps *core.PlaySession, id string) bool {
	if ps == nil || ps.PreparedOnly || ps.Source == nil || a.subtitles == nil {
		return false
	}
	src := subtitles.PreparedTrackSource{Revision: core.SourceRevision(ps), ReleaseID: ps.Source.ReleaseID(), Size: ps.Source.Size()}
	return a.subtitles.MatchesPreparedTrack(ps.UserID, ps.Key, src, id)
}

func (a *App) preparedSubtitleWorker(source context.Context) func(func(context.Context)) bool {
	return func(fetch func(context.Context)) bool {
		return a.background.Start(func(parent context.Context) {
			fetch(subtitles.WithPreparedSourceLifetime(parent, source))
		})
	}
}

func (a *App) startPreparedSubtitle(playID, revision, id string) {
	if a.playback == nil || a.subtitles == nil || revision == "" || !subtitles.IsPreparedTrack(id) {
		return
	}
	a.background.Start(func(parent context.Context) {
		ps, ok := a.playback.Session(playID)
		if !ok || ps == nil || ps.PreparedOnly {
			return
		}
		ctx, cancel := context.WithTimeout(parent, time.Second)
		defer cancel()
		lease, err := a.leasePreparedSubtitle(ctx, ps, revision)
		if err != nil {
			return
		}
		defer lease.Close()
		src := preparedSubtitleSource(lease, revision)
		a.subtitles.StartPreparedTrack(ctx, a.preparedSubtitleWorker(lease.Context), subtitles.NewAutomaticBudget(a.db), ps.UserID, ps.Key, playID, src, id)
	})
}

func (s subtitleSurface) StartPreparedSubtitle(access frontend.SessionAccess, playID, revision, id string) {
	if access.Viewer == nil || access.Device.ID == "" || access.Item == 0 || s.app.playback == nil {
		return
	}
	ps, ok := s.app.playback.Session(playID)
	if ok && ps != nil && ps.UserID == access.Viewer.ID && ps.ClientID == access.Device.ID && ps.Key == access.Item {
		s.app.startPreparedSubtitle(playID, revision, id)
	}
}

func (s subtitleSurface) OpenPreparedSubtitle(ctx context.Context, access frontend.SessionAccess, playID, id, format string) (io.ReadCloser, string, error) {
	if access.Viewer == nil || access.Device.ID == "" || access.Item == 0 || s.app.playback == nil {
		return nil, "", core.ErrNotFound
	}
	ps, ok := s.app.playback.Session(playID)
	if !ok || ps == nil || ps.UserID != access.Viewer.ID || ps.ClientID != access.Device.ID || ps.Key != access.Item {
		return nil, "", core.ErrNotFound
	}
	return s.app.openPreparedSubtitle(ctx, ps, id, format)
}
