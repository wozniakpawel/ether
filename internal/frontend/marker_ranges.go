package frontend

import (
	"context"
	"time"
)

// MarkerRange is a source-specific skip range. Final identifies a terminal
// credits range; adapters decide how to encode that hint on their wire.
type MarkerRange struct {
	Type    string `json:"type"`
	StartMS int64  `json:"startTimeOffset"`
	EndMS   int64  `json:"endTimeOffset"`
	Final   bool   `json:"final"`
	Source  string `json:"source"`
}

type MarkerRanges interface {
	Markers(context.Context, RatingKey, MediaInfo) ([]MarkerRange, error)
}

// CachedMarkerRanges reads skip ranges already held locally for a probed
// source: embedded chapters, the marker cache and plugin results. It never
// fetches, aligns or detects, so request paths can call it without waiting.
type CachedMarkerRanges interface {
	CachedMarkers(context.Context, RatingKey, MediaInfo) ([]MarkerRange, error)
}

// RemoteMarkerWarmer starts enabled lookups for a probed source without
// waiting for them. Each returned channel closes when one lookup finishes.
type RemoteMarkerWarmer interface {
	CachedMarkerRanges
	CanWarmMarkers(Title) bool
	WarmMarkers(Title, MediaInfo) []<-chan struct{}
}

// PageMarkerRanges looks up skip ranges when a viewer opens a title's page,
// before any release is known. WarmPageMarkers never waits for the lookup, and
// PageMarkers only reads what it cached. Runtime may be zero in both.
type PageMarkerRanges interface {
	WarmPageMarkers(ctx context.Context, title Title, runtime time.Duration) <-chan struct{}
	PageMarkers(ctx context.Context, key RatingKey, runtime time.Duration) []MarkerRange
}

// CachedMarkerPageReader loads locally cached skip markers for a page in one batch.
type CachedMarkerPageReader interface {
	WithCachedMarkerPage(context.Context, []RatingKey) context.Context
}
