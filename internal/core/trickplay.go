package core

import (
	"context"
	"time"
)

// TrickplaySource identifies one playable source thumbnails can be
// extracted from: the release being streamed and the loopback URL its
// bytes are readable through (Playback.InputURL). Info carries the
// duration and, when known, the container keyframe index used to align
// extractions to keyframes.
type TrickplaySource struct {
	// Current fences publication after the owning source changes or disappears.
	Current func() bool `json:"-"`
	// LocalLifetime permits independent seeks through an open local source.
	LocalLifetime context.Context `json:"-"`
	ReleaseID     string
	InputURL      string
	Info          MediaInfo
	// AvailableUntil is the playback position already read by the client.
	// Generators must only fill intervals at or before this point and may
	// advance it on later calls as playback progresses.
	AvailableUntil time.Duration
	Request        *TrickplayRequest
}

// TrickplayProvider supplies on-the-fly preview thumbnails (Plex "BIF"
// indexes) for releases as they stream. It is an optional capability:
// callers reach it through a type assertion or an optional dependency and
// must tolerate its absence. Implementations only extract from sources
// handed to EnsureTrickplay (an active playback or warmup session); they
// never resolve or download a title just for thumbnails.
type TrickplayProvider interface {
	// EnsureTrickplay starts (or continues) progressive thumbnail
	// generation for the source in the background. It returns
	// immediately; duplicate calls for a release already generating are
	// no-ops.
	EnsureTrickplay(ctx context.Context, src TrickplaySource)
	// TrickplayAvailable reports whether thumbnails for the release
	// exist or are being generated, so a front end can advertise them
	// (Plex's indexes="sd").
	TrickplayAvailable(releaseID string) bool
	// TrickplayBIF returns a snapshot of the release's sparse BIF index
	// built from the frames generated so far.
	TrickplayBIF(releaseID string) ([]byte, bool)
	// TrickplayFrame returns the JPEG of the latest generated frame at
	// or before at (a fallback still when no real frame precedes it).
	TrickplayFrame(releaseID string, at time.Duration) ([]byte, bool)
	// SetTrickplayFallback records a low-fidelity still (TMDB episode
	// still or backdrop, already JPEG at roughly BIF width) used to fill
	// not-yet-generated intervals. Real frames replace it as they arrive.
	SetTrickplayFallback(releaseID string, jpeg []byte)
}

// TrickplayLeaser is supplied by the runtime-owned shared provider. Acquire
// registers a holder and starts generation atomically with idle cancellation.
// Calls return promptly; consumers retain one lease until their source ends.
type TrickplayLeaser interface {
	AcquireTrickplay(context.Context, TrickplaySource) (TrickplayLease, error)
}

// TrickplayLease holds one release. Ensure after Release is inert. Release is
// idempotent; cancelIfIdle applies the caller's idle policy only when no other
// holder remains. Only the runtime owner can Close the provider.
type TrickplayLease interface {
	Ensure(context.Context, TrickplaySource)
	Release(cancelIfIdle bool)
}

// TrickplayState describes what a shared provider has published for one
// release without starting generation.
type TrickplayState struct {
	SampleJPEG    []byte
	CoverageUntil time.Duration
	Revision      uint64
	Generating    bool
}

// TrickplaySheetSnapshot captures one sheet's addressable cell JPEGs and
// metadata atomically from the provider.
type TrickplaySheetSnapshot struct {
	State       TrickplayState
	NearestJPEG []byte // closest published frame when this sheet has no frames
	Cells       [][]byte
	Fallback    bool
	Drawn       bool
}

// TrickplayInspector is an optional read-only capability on TrickplayProvider
// implementations that expose per-slot real-frame coverage, revision, and
// fallback status without starting generation.
type TrickplayInspector interface {
	TrickplayState(releaseID string, duration time.Duration) (TrickplayState, bool)
	TrickplaySheetSnapshot(releaseID string, duration time.Duration, startSlot, slotCount int) (TrickplaySheetSnapshot, bool)
}

const (
	TrickplayPreviewHeight   = 180
	TrickplayCoarseInterval  = time.Minute
	TrickplayMaxJPEGBytes    = 32 << 10
	TrickplayMaxDuration     = 24 * time.Hour
	TrickplayMaxWindowSlots  = 100
	TrickplayMaxCells        = 100000
	TrickplayDefaultInterval = 10 * time.Second
	TrickplayDefaultWidth    = 320
)

// TrickplayCellCount checks the bounds of the timestamp grid for a source.
func TrickplayCellCount(duration, interval time.Duration) int {
	if duration <= 0 || duration > TrickplayMaxDuration || interval <= 0 {
		return 0
	}
	count := 1 + (duration-1)/interval
	if count > TrickplayMaxCells {
		return 0
	}
	return int(count)
}

// TrickplayGrid describes the playable cells and their packing into sheets.
type TrickplayGrid struct {
	CellCount  int
	SheetCount int
	perSheet   int
}

func NewTrickplayGrid(cells, columns, rows int) TrickplayGrid {
	if cells <= 0 || cells > TrickplayMaxCells || columns <= 0 || rows <= 0 ||
		columns > TrickplayMaxWindowSlots/rows {
		return TrickplayGrid{}
	}
	per := columns * rows
	return TrickplayGrid{CellCount: cells, SheetCount: 1 + (cells-1)/per, perSheet: per}
}

// Window returns the first cell and the playable cell count for a sheet.
func (g TrickplayGrid) Window(index int) (start, slots int) {
	if index < 0 || index >= g.SheetCount {
		return 0, 0
	}
	start = index * g.perSheet
	return start, min(g.perSheet, g.CellCount-start)
}

// TrickplayRequest selects either the whole-title coarse index or a bounded
// set of fine slots in a requested sheet or around a scrub position.
type TrickplayRequest struct {
	Coarse     bool
	Start      time.Duration
	Slots      int
	EarlyFrame bool // seek directly to missing cells for an interactive sheet
}

// BoundTrickplayRequest checks source eligibility and clips the final window.
func BoundTrickplayRequest(duration, interval time.Duration, request TrickplayRequest) (TrickplayRequest, bool) {
	request.Slots = min(request.Slots, TrickplayMaxWindowSlots)
	return ClipTrickplayRange(duration, interval, request)
}

// ClipTrickplayRange clips a range to the title, including coalesced queued windows.
func ClipTrickplayRange(duration, interval time.Duration, request TrickplayRequest) (TrickplayRequest, bool) {
	count := TrickplayCellCount(duration, interval)
	if count == 0 {
		return TrickplayRequest{}, false
	}
	if request.Coarse {
		return TrickplayRequest{Coarse: true}, true
	}
	if request.Start < 0 || request.Start >= duration || request.Slots <= 0 {
		return TrickplayRequest{}, false
	}
	request.Slots = min(request.Slots, count-int(request.Start/interval))
	return request, true
}

// TrickplayDemand distinguishes live capability advertisement from readiness.
type TrickplayDemand interface {
	TrickplayEnabled() bool
	RequestTrickplay(context.Context, TrickplaySource)
}

// StoredTrickplay is a provider that can find a preview index another program
// already made for a local source. The file is complete, or there is no path.
type StoredTrickplay interface {
	StoredTrickplayIndex(TrickplaySource) (path string)
}

// TrickplayFailures reports terminal failure for a release or requested window.
// A nil request checks release-wide failure only.
type TrickplayFailures interface {
	TrickplayFailed(releaseID string, request *TrickplayRequest) bool
}
