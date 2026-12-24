package mediabrowser

import (
	"context"
	"net/http"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// warmPageMarkers looks up the skip ranges of the movie or episode whose page
// a viewer opened. Infuse reads /MediaSegments once, before PlaybackInfo names
// a source, so a lookup that starts with the play is too late for it.
//
// The read of a title's own trailers or special features tells the opened
// title apart. Infuse reads /Items/{id} with the same parameters for the
// neighbouring episodes too, but their extras only when their page is opened.
// Roku waits for its own lookup on /MediaSegments, and Emby has no such route.
func (i *instance) warmPageMarkers(r *http.Request, detail frontend.ItemDetail) {
	source, ok := i.host.SkipMarkers.(frontend.PageMarkerRanges)
	if !ok || i.protocol != "jellyfin" || isJellyfinRoku(device(r)) || len(detail.Markers) > 0 ||
		(detail.Title.Type != "movie" && detail.Title.Type != "episode") ||
		mbDeclaredNonVideo(detail.Title) || (detail.CanPlay != nil && !*detail.CanPlay) {
		return
	}
	title, runtime := detail.Title, knownRuntime(detail)
	if runtime <= 0 {
		runtime = title.Runtime
	}
	i.startBackground(func(life context.Context) {
		source.WarmPageMarkers(life, title, runtime)
	})
}

// pageMarkers reads what warmPageMarkers found, for a title without markers
// of a known source.
func (i *instance) pageMarkers(r *http.Request, key frontend.RatingKey, detail frontend.ItemDetail) []frontend.Marker {
	source, ok := i.host.SkipMarkers.(frontend.PageMarkerRanges)
	if !ok || i.protocol != "jellyfin" {
		return nil
	}
	var out []frontend.Marker
	for _, m := range source.PageMarkers(r.Context(), key, knownRuntime(detail)) {
		out = append(out, frontend.Marker{Type: m.Type, Start: time.Duration(m.StartMS) * time.Millisecond, End: time.Duration(m.EndMS) * time.Millisecond})
	}
	return out
}

// knownRuntime is the runtime of the default version once it has been probed.
func knownRuntime(detail frontend.ItemDetail) time.Duration {
	if len(detail.Versions) == 0 || detail.Versions[0].Media.Estimated {
		return 0
	}
	return detail.Versions[0].Media.Duration
}
