package frontend

import (
	"context"
	"net/http"
	"net/url"
	"strings"
)

// LazyStreamPathPrefix is the route prefix for tokenized lazy playback.
const LazyStreamPathPrefix = "/sessions/lazy/"

// LazyStreamURL attaches an issued lazy playback path to the surface URL at mountPath.
func LazyStreamURL(base url.URL, mountPath, path string) (string, bool) {
	if !strings.HasPrefix(path, LazyStreamPathPrefix) {
		return "", false
	}
	base.Path = mountPath + path
	return base.String(), true
}

// LazyStreams issues reusable, short-lived playback capabilities without opening
// a playback session. The issuing credential never appears in the returned URL.
type LazyStreams interface {
	Issue(context.Context, string, PlanRequest) (string, error)
	ServeHTTP(http.ResponseWriter, *http.Request)
}

// LazyStreamWarmer is optionally implemented by LazyStreams. Warm starts the
// resolve and probe that a later GET of the URL Issue returned for the same
// request joins, so a client that lists streams before the viewer picks one
// does not pay for resolution after the pick. It is best effort, never
// blocks on the resolve, and never opens a session or consumes a stream.
type LazyStreamWarmer interface {
	Warm(context.Context, string, PlanRequest)
}

// WarmLazyStream starts a best-effort warm-up when the issuer supports it.
func WarmLazyStream(ctx context.Context, issuer LazyStreams, credential string, plan PlanRequest) {
	if warm, ok := issuer.(LazyStreamWarmer); ok {
		warm.Warm(ctx, credential, plan)
	}
}

// DetailWarmer is optionally implemented by Host.Sessions. WarmDetail starts
// the speculative resolve and probe of req.Item that a detail page implies,
// using the caps the same viewer's device last declared for real playback
// (PlayIntent.DeclaredCaps), so the later Play takes the warm result. It
// never warms with req.Caps' generic declaration: that would let a lower
// release than the device can play stand in for Play's pick. req.Caps only
// supplies the request's network locality, unless Intent.DeclaredCaps marks
// caps built from a complete negotiated client declaration. It is best effort
// and never blocks on the resolve, and reports whether a warm-up was scheduled.
type DetailWarmer interface {
	WarmDetail(context.Context, PlanRequest) bool
}

// LazyHLSStreams issues an HLS master capability without opening a session.
// All playlist and segment requests remain under that capability and are
// reauthorized by the broker. IssueHLS alone is not an eligibility check;
// advertise it only when a resolved PlayPlan reports HLS. Capacity and the
// current source and policy are checked again when playback starts.
type LazyHLSStreams interface {
	IssueHLS(context.Context, string, PlanRequest, StreamRequest) (string, error)
}

// AuthenticatedLazyStreams is the optional WebDAV-style capability for a
// surface that authenticates each GET and HEAD instead of issuing a bearer URL.
type AuthenticatedLazyStreams interface {
	ServeAuthenticated(http.ResponseWriter, *http.Request, string, PlanRequest)
}

// AuthenticatedFileMetadata looks up the representation already opened by
// ServeAuthenticated. A miss must not open, prepare, or refresh a source.
type AuthenticatedFileMetadata interface {
	OpenFileMetadata(context.Context, string, PlanRequest) (size int64, etag string, ok bool)
}

// AuthenticatedHeldSource reports whether ServeAuthenticated could serve the
// request from a source Ether already has: one a warm-up found and checked,
// or a local file. It must not search for, open or prepare a source.
type AuthenticatedHeldSource interface {
	HoldsSource(context.Context, PlanRequest) bool
}

// LANLazyStreams issues a capability only for the currently selected DLNA
// viewer and verified network peer. The host derives the viewer and device;
// callers cannot assert either identity. Every use revalidates both.
type LANLazyStreams interface {
	IssueLAN(context.Context, *http.Request, PlanRequest) (string, error)
	ServeHTTP(http.ResponseWriter, *http.Request)
}

// LineupStreams issues a reusable, media-only lineup capability. The issuer
// revalidates the source grant and channel policy on every media request.
// The returned /sessions/lineup/<token>/ prefix is followed by a canonical
// base64url channel ID and /live/index.m3u8.
type LineupStreams interface {
	IssueLineup(context.Context, string, PlanRequest) (string, error)
}
