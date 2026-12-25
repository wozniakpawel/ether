package frontend

import (
	"context"
	"io"

	"github.com/braedonsaunders/ether/internal/core"
)

// OfflineDownloadSource owns one opened, immutable byte representation.
type OfflineDownloadSource struct {
	io.ReaderAt
	io.Closer
	Release, Name, MIME, ETag string
	Size                      int64
	Media                     MediaInfo // Probe facts from the original bytes served by ReaderAt.
	ReleaseName               string    // Internal subtitle cache lookup, never sent to the client.
	ReleaseGUID               string    // Internal identity for release-local subtitles.
	ReadFailed                func(offset int64, cause error)
}

// OfflineDownloadSidecars is optionally implemented by Host.Subtitles. It
// lists the title's already cached sidecars for the opened release.
type OfflineDownloadSidecars interface {
	CachedDownloadSidecars(context.Context, *Title, *Viewer, *OfflineDownloadSource) []StreamInfo
}

type OfflineDownloadSources interface {
	OpenOfflineDownload(context.Context, *Viewer, *Title, ClientCaps, string, *OriginalPlaybackCapabilities) (*OfflineDownloadSource, error)
	// ReleaseBlocked reports a positive blocklist mark on a release. A failed
	// lookup is returned as an error, never as blocked.
	ReleaseBlocked(context.Context, string) (bool, error)
}

// OfflineDownloadOpener opens an original without admitting a playback session.
type OfflineDownloadOpener interface {
	OpenOriginalDownload(context.Context, *Viewer, *Title, ClientCaps, string, *core.KindInput, *OriginalPlaybackCapabilities) (*OfflineDownloadSource, error)
}

type OfflineDownloadBinding = core.OfflineDownloadBinding

// OfflineDownloadQuota binds an idempotency receipt and accounts for the
// original in the same transaction as the shared download quota.
// AdmitOfflineDownload's expected ETag is empty for a new receipt or a replay.
// For a rebind it names the receipt's current ETag: an unpinned, dated receipt
// still bound to it that has not rebound before moves to the new binding and
// records the release it replaced, with the title charged once. The
// binding's HandleIssued says the grant answers with the release's own handle.
type OfflineDownloadQuota interface {
	OfflineDownloadReceipt(context.Context, *Viewer, string) (OfflineDownloadBinding, error)
	AdmitOfflineDownload(ctx context.Context, v *Viewer, key RatingKey, receipt string, binding OfflineDownloadBinding, expectedETag string, bytes int64) (DownloadLimitDecision, error)
	RemainingDailyDownloads(context.Context, *Viewer) (limit, remaining int, ok bool)
}

func WithDownloadRange(ctx context.Context) context.Context { return core.WithDownloadRange(ctx) }

// WithSourceWait tells the reader of a response when its source keeps it
// waiting and when that is over.
func WithSourceWait(ctx context.Context, tell func(waiting bool)) context.Context {
	return core.WithSourceWait(ctx, tell)
}

// WithDownloadSourceEnded runs ended when a download-range read ends its
// session on a permanent source failure.
func WithDownloadSourceEnded(ctx context.Context, ended func()) context.Context {
	return core.WithDownloadSourceEnded(ctx, ended)
}
