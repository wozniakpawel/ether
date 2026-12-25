package frontend

import (
	"context"
	"io"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// SourceTrackRequest describes a copy already authorized for this viewer.
// ReleaseID or SourceRevision must identify that copy. Only trusted adapters
// fill these fields from resolved or issued versions, never from URL parameters.
type SourceTrackRequest struct {
	Access                                     SessionAccess
	Title                                      *Title
	Media                                      MediaInfo
	ReleaseID, ReleaseName                     string
	ReleaseGUID                                string // set when Media lacks the copy's local subtitle files
	SourceRevision, PlayID                     string
	RequestedAt, SourceOpenedAt                time.Time
	BackgroundUntil                            time.Time // optional wait for a detached detail observer
	AtStart                                    bool      // a Play that asks for no answer yet; RequestedAt implies it
	ManualSubtitle, SuppressAutomaticSelection bool
}

type PreparedSubtitleReader interface {
	OpenPreparedSubtitle(ctx context.Context, access SessionAccess, playID, id, format string) (io.ReadCloser, string, error)
}

type PreparedSubtitleStarter interface {
	StartPreparedSubtitle(access SessionAccess, playID, revision, id string)
}

func IsPreparedSourceTrack(id string) bool { return core.IsPreparedSourceTrack(id) }

type SourceTrackReader interface {
	ProjectSourceTracks(context.Context, SourceTrackRequest) MediaInfo
}

// ProjectSourceTracks merges the subtitle matches for an exact copy. With no
// request time it can start search work, but never waits for provider results.
func ProjectSourceTracks(ctx context.Context, subtitles SubtitleCatalog, request SourceTrackRequest) MediaInfo {
	if reader, ok := subtitles.(SourceTrackReader); ok {
		return reader.ProjectSourceTracks(ctx, request)
	}
	return request.Media
}

// StartupTrackLimit is the longest a play response waits for subtitles after the
// request. Tests on a loaded machine raise it.
var StartupTrackLimit = 3 * time.Second

func StartupTrackDeadline(requested, opened time.Time) time.Time {
	deadline := requested.Add(StartupTrackLimit)
	if afterOpen := opened.Add(time.Second); afterOpen.After(deadline) {
		deadline = afterOpen
	}
	return deadline
}
