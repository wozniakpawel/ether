package sessions

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// DownloadJob owns one offline source lease, including bounded quality retries
// and retirement on every exit. Queue IDs, status rendering and track intent
// stay with the caller. A run must be unique within that caller's queue store.
type DownloadJob struct {
	Playback core.Playback
	Remuxer  core.DownloadRemuxer
}

// Run makes the file. When the source stops on the way it is opened anew once,
// since the address it had may be gone with it.
func (j DownloadJob) Run(ctx context.Context, q DownloadRequest) (string, int64, error) {
	path, size, err := j.run(ctx, q, 0)
	var source *core.DownloadSourceError
	if errors.As(err, &source) && ctx.Err() == nil {
		return j.run(ctx, q, source.EndedAt)
	}
	return path, size, err
}

func (j DownloadJob) run(ctx context.Context, q DownloadRequest, endedAt time.Duration) (string, int64, error) {
	caps := q.Caps
	caps.Download = true
	// Separate jobs must not share a source with live playback or another run.
	caps.ClientID += "/download/" + strconv.FormatInt(q.Run, 10)
	ps, err := j.Playback.Prepare(ctx, q.Viewer, q.Item, caps)
	for _, height := range []int{1080, 2160} {
		if !q.NoRelease(err) || ctx.Err() != nil || caps.MaxHeight <= 0 || height <= caps.MaxHeight || caps.NoVideoTranscode {
			continue
		}
		sourceCaps := caps
		sourceCaps.DownloadSourceMaxHeight = height
		ps, err = j.Playback.Prepare(ctx, q.Viewer, q.Item, sourceCaps)
	}
	if err != nil {
		return "", 0, &DownloadPreparationError{Err: err}
	}
	defer j.Playback.Stop(ps.ID)
	defer j.hold(ps.ID)()
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}
	opts, err := q.Prepared(ps)
	if err != nil {
		return "", 0, err
	}
	var viewer int64
	if q.Viewer != nil {
		viewer = q.Viewer.ID
	}
	return j.Remuxer.RemuxDownload(ctx, core.DownloadRemuxRequest{
		InputURL: j.Playback.InputURL(ps.ID), Info: ps.Info, AudioStream: opts.AudioStream,
		ViewerID: viewer, Caps: caps, Options: opts, EndedAt: endedAt,
	}, q.Progress)
}

// downloadHoldInterval is well below the two minutes after which playback ends
// a source that nobody asks for.
const downloadHoldInterval = 30 * time.Second

// hold says that the source is still in use for as long as the job runs. No
// player reports for it, and what ffmpeg reads is not a viewer's demand. The
// job ends by itself when ffmpeg stalls or the item is cancelled.
func (j DownloadJob) hold(id string) (release func()) {
	keeper, ok := j.Playback.(frontend.PrerollSourceKeeper)
	if !ok {
		return func() {}
	}
	done := make(chan struct{})
	go func() {
		tick := time.NewTicker(downloadHoldInterval)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-tick.C:
				keeper.KeepPrerollAlive(id)
			}
		}
	}()
	return func() { close(done) }
}

// DownloadRequest and DownloadPreparationError live in internal/frontend
// (host_sessions_experience.go).
type DownloadRequest = frontend.DownloadRequest
type DownloadPreparationError = frontend.DownloadPreparationError

// WithExactSource owns a pinned source for an explicit offline recipe.
// The source cannot switch releases once the encoder starts reading it.
func (j DownloadJob) WithExactSource(ctx context.Context, viewer *core.Viewer, item core.RatingKey, caps core.ClientCaps, jobID, release string, kind *core.KindInput, run func(*core.PlaySession, string, string) error) error {
	caps.Download, caps.NoPlaybackTelemetry, caps.DeferSourceCodecValidation = true, true, true
	caps.ClientID += "/download/" + jobID
	var ps *core.PlaySession
	var err error
	if kind != nil {
		p, ok := j.Playback.(interface {
			PrepareKind(context.Context, *core.Viewer, core.KindInput, core.ClientCaps) (*core.PlaySession, error)
		})
		if !ok {
			return core.ErrNotAvailable
		}
		kind.PreferSourceID, kind.Exact = release, true
		ps, err = p.PrepareKind(ctx, viewer, *kind, caps)
	} else if p, ok := j.Playback.(core.SurfaceScopedPlayback); ok {
		ps, err = p.PrepareSurface(ctx, viewer, item, caps, release, true)
	} else {
		return core.ErrNotAvailable
	}
	if err != nil {
		return &DownloadPreparationError{Err: err}
	}
	defer j.Playback.Stop(ps.ID)
	defer j.hold(ps.ID)()
	revision := core.SourceRevision(ps)
	pin, ok := j.Playback.(core.PlaybackRevisionPin)
	if !ok || revision == "" {
		return core.ErrSourceChanged
	}
	if err := pin.PinSourceRevision(ctx, ps.ID, revision); err != nil {
		return err
	}
	defer pin.UnpinSourceRevision(ps.ID)
	return run(ps, j.Playback.InputURL(ps.ID), revision)
}
