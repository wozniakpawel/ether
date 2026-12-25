package core

import (
	"context"
	"net/http"
	"time"
)

// RangeRepresentation lets an adapter render byte-response headers and ranges
// while the shared source retains ownership of reads and cancellation.
type RangeRepresentation struct {
	Size              int64
	ETag, ContentType string
	ModTime           time.Time
	ServeBody         func(status int, start, length int64) error
}
type RangeResponse struct {
	// StrictRanges prevents an original-byte client from receiving a full file
	// after a malformed range or a failed representation precondition.
	StrictRanges bool
	MIME         func(string) string
	// FilterContentType can sanitize the selected representation MIME type.
	FilterContentType func(string) string
	Serve             func(http.ResponseWriter, *http.Request, RangeRepresentation) error
}
type rangeResponseKey struct{}

func WithRangeResponse(ctx context.Context, policy RangeResponse) context.Context {
	return context.WithValue(ctx, rangeResponseKey{}, policy)
}
func RangeResponseFrom(ctx context.Context) (RangeResponse, bool) {
	p, ok := ctx.Value(rangeResponseKey{}).(RangeResponse)
	return p, ok
}

// DeliveryHopHeader marks peer-forwarded delivery requests. Its presence can
// only suppress provisional reads. Peer authentication is handled separately.
const DeliveryHopHeader = "X-Ether-Delivery-Hop"

// EncoderPacedHeader reports whether Ether limited the delivery rate of media.
const EncoderPacedHeader = "X-Ether-Paced"

// SetMediaPaced records the pacing of this transfer before its headers are sent.
func SetMediaPaced(w http.ResponseWriter, paced bool) {
	value := "0"
	if paced {
		value = "1"
	}
	w.Header().Set(EncoderPacedHeader, value)
}

type downloadRangeKey struct{}

// WithDownloadRange binds a transfer to the source's actual byte coordinates.
func WithDownloadRange(ctx context.Context) context.Context {
	return context.WithValue(ctx, downloadRangeKey{}, true)
}

func DownloadRange(ctx context.Context) bool {
	enabled, _ := ctx.Value(downloadRangeKey{}).(bool)
	return enabled
}

type downloadSourceEndedKey struct{}

// WithDownloadSourceEnded registers a callback that playback runs when a
// download-range read hits a permanent source failure and ends the session.
// The caller uses it to refuse stale ranged retries (see DownloadSourceEnded).
func WithDownloadSourceEnded(ctx context.Context, ended func()) context.Context {
	return context.WithValue(ctx, downloadSourceEndedKey{}, ended)
}

// DownloadSourceEnded returns the callback bound by WithDownloadSourceEnded,
// or nil.
func DownloadSourceEnded(ctx context.Context) func() {
	ended, _ := ctx.Value(downloadSourceEndedKey{}).(func())
	return ended
}
