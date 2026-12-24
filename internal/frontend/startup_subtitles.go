package frontend

import (
	"context"
	"slices"
	"time"
)

// StartupSubtitleReader offers the primary automatic sidecar during a
// foreground play response, within the session broker's startup budget.
type StartupSubtitleReader interface {
	PreferredSubtitleAtStart(ctx context.Context, access SessionAccess, sessionID, sourceRevision string) (StreamInfo, bool)
}

// StartupSubtitleLister lists the offers in the viewer's other languages that
// were attached to the source by the time the play response leaves.
type StartupSubtitleLister interface {
	OfferedSubtitlesAtStart(ctx context.Context, access SessionAccess, sessionID, sourceRevision string) []StreamInfo
}

// StartupSubtitleStarter begins the startup subtitle lookup right after Open,
// beside the stream start. It publishes nothing until the same request reaches
// PreferredSubtitleAtStart; if the request ends first, the work is abandoned.
type StartupSubtitleStarter interface {
	StartPreferredSubtitle(ctx context.Context, access SessionAccess, sessionID, sourceRevision string, requested time.Time) bool
}

// BeginStartupSubtitle starts AddStartupSubtitle's lookup early. Call it after
// Open only where the same request then calls AddStartupSubtitle (or stops the
// session) once the stream has started. requested is when the play request
// arrived, for timing logs only.
func BeginStartupSubtitle(ctx context.Context, sessions Sessions, access SessionAccess, sessionID string, plan *PlayPlan, requested time.Time, opened ...time.Time) {
	starter, ok := sessions.(StartupSubtitleStarter)
	if !ok || plan.Media.Estimated || plan.Media.Video() == nil {
		return
	}
	if len(opened) != 0 {
		ctx = context.WithValue(ctx, startupSourceOpenedKey{}, opened[0])
	}
	starter.StartPreferredSubtitle(ctx, access, sessionID, plan.ETag, requested)
}

type startupSourceOpenedKey struct{}

func StartupSourceOpenedAt(ctx context.Context) time.Time {
	opened, _ := ctx.Value(startupSourceOpenedKey{}).(time.Time)
	return opened
}

type startupSubtitleSelectionKey struct{}
type startupTrackDeadlineKey struct{}

// WithStartupSubtitleSelection lets an adapter keep a matching track listed
// without making it the default on a delivery without external text support.
func WithStartupSubtitleSelection(ctx context.Context, allowed bool) context.Context {
	return context.WithValue(ctx, startupSubtitleSelectionKey{}, allowed)
}

func StartupSubtitleSelectionAllowed(ctx context.Context) bool {
	allowed, explicit := ctx.Value(startupSubtitleSelectionKey{}).(bool)
	return !explicit || allowed
}

// WithStartupTrackDeadline anchors the wait even when the early worker was
// never admitted, or opened a source superseded during stream startup.
func WithStartupTrackDeadline(ctx context.Context, requested, opened time.Time) context.Context {
	if requested.IsZero() || opened.IsZero() {
		return ctx
	}
	return context.WithValue(ctx, startupTrackDeadlineKey{}, StartupTrackDeadline(requested, opened))
}

func StartupTrackWaitDeadline(ctx context.Context) time.Time {
	deadline, _ := ctx.Value(startupTrackDeadlineKey{}).(time.Time)
	return deadline
}

// AddStartupSubtitle refreshes the play response with an authorized sidecar.
// The stream decision still describes the video and its in-band tracks.
func AddStartupSubtitle(ctx context.Context, sessions Sessions, access SessionAccess, sessionID string, plan *PlayPlan) {
	reader, ok := sessions.(StartupSubtitleReader)
	if !ok || plan.Media.Estimated || plan.Media.Video() == nil {
		return
	}
	track, ok := reader.PreferredSubtitleAtStart(ctx, access, sessionID, plan.ETag)
	if lister, lists := sessions.(StartupSubtitleLister); lists {
		for _, offer := range lister.OfferedSubtitlesAtStart(ctx, access, sessionID, plan.ETag) {
			if slices.ContainsFunc(plan.Media.Streams, func(st StreamInfo) bool { return st.Index == offer.Index }) {
				continue
			}
			plan.Media.Streams = append(slices.Clone(plan.Media.Streams), offer)
		}
	}
	if !ok {
		return
	}
	plan.Media.Streams = slices.Clone(plan.Media.Streams)
	if i := slices.IndexFunc(plan.Media.Streams, func(st StreamInfo) bool { return st.Type == "subtitle" && st.Index == track.Index }); i >= 0 {
		plan.Media.Streams[i] = track
	} else {
		plan.Media.Streams = append(plan.Media.Streams, track)
	}
	if track.Default {
		plan.SelectedSubtitle = &track.Index
	}
}
