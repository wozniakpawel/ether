package core

import (
	"context"
	"errors"
	"math"
	"time"
)

// Offline downloads (Plex Downloads / the Download Queue API): a title is
// resolved like a playback session (ClientCaps.Download set), then its
// streams are copied into a standalone MP4 the client fetches whole.

// ErrDownloadNeedsTranscode is returned by DownloadRemuxer when the
// resolved streams cannot be copied or converted into an MP4 the
// requesting client's download profile plays.
var ErrDownloadNeedsTranscode = errors.New("download: source codecs cannot be copied to MP4")

// ErrDownloadBudget is returned when a download would exceed the
// temporary disk budget for remuxed files.
var ErrDownloadBudget = errors.New("download: temporary disk budget exceeded")

// DownloadSourceError is a download that failed because its source stopped, not
// because of the file. Another try needs the source opened anew.
type DownloadSourceError struct {
	// EndedAt is how long the file became when no read failed, else zero. Some
	// files name a longer time than they hold and end there every time.
	EndedAt time.Duration
	Err     error
}

func (e *DownloadSourceError) Error() string { return e.Err.Error() }
func (e *DownloadSourceError) Unwrap() error { return e.Err }

// DownloadRemuxRequest is one whole-file remux to MP4.
type DownloadRemuxRequest struct {
	// InputURL is the loopback URL of the playback session feeding ffmpeg.
	InputURL string
	// Info is the probed media info of the resolved source.
	Info MediaInfo
	// AudioStream is the source stream index to keep; -1 picks the
	// default (first) audio stream.
	AudioStream int
	// ViewerID bounds converting downloads to one encode per viewer.
	// Zero skips the per-viewer encode lock (copy remuxes do not take it).
	ViewerID int64
	// Caps is the requesting client's download profile. Empty uses
	// H.264/HEVC + AAC/AC3 in MP4, the mobile download target.
	Caps ClientCaps
	// Options are the per-request transcode choices (bitrate, height, burn).
	Options DecideOptions
	// EndedAt is DownloadSourceError.EndedAt of the try before. A file that ends
	// there again is whole.
	EndedAt time.Duration
}

// DownloadRemuxer copies a resolved source into a temporary faststart MP4.
// Implemented by internal/transcode. The returned path is owned by the
// remuxer until ReleaseDownload is called; files are never kept
// permanently and are bounded by a disk budget.
type DownloadRemuxer interface {
	// RemuxDownload copies or converts a resolved source to a temp MP4,
	// reporting progress as a fraction in [0,1] when progress is non-nil.
	// Cancelling ctx kills ffmpeg and removes the partial file.
	RemuxDownload(ctx context.Context, req DownloadRemuxRequest, progress func(fraction float64)) (path string, size int64, err error)
	// ReleaseDownload deletes a remuxed file and frees its budget.
	// Releasing an unknown path is a no-op.
	ReleaseDownload(path string)
}

// DownloadSizeMode selects whether the estimate describes the source or an
// output with a planned bitrate. A zero estimate means the size is unknown.
type DownloadSizeMode int

const (
	DownloadSourceSize DownloadSizeMode = iota
	DownloadOutputSize
)

func EstimateDownloadBytes(info MediaInfo, mode DownloadSizeMode, outputKbps int) int64 {
	if mode == DownloadOutputSize && outputKbps > 0 && info.Duration > 0 {
		return downloadBitrateBytes(outputKbps, info.Duration.Seconds())
	}
	if info.Size > 0 {
		return info.Size
	}
	if info.BitrateKbps > 0 && info.Duration > 0 {
		return downloadBitrateBytes(info.BitrateKbps, info.Duration.Seconds())
	}
	return 0
}

func downloadBitrateBytes(kbps int, seconds float64) int64 {
	bytes := float64(kbps) * 125 * seconds
	if bytes >= float64(math.MaxInt64) {
		return math.MaxInt64
	}
	return max(1, int64(bytes))
}
