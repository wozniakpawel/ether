package markers

import (
	"context"
	"log/slog"
	"math"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

var _ frontend.PageMarkerRanges = (*Service)(nil)

const (
	// referenceRuntime keys the ranges an opened page asked for. They stay on
	// the timeline TheIntroDB holds them for; no played release has runtime 0.
	referenceRuntime time.Duration = 0
	// pageSource gives page lookups slots of their own, so browsing never
	// takes one from a play.
	pageSource = "theintrodb-page"
	// pageRetryAfter pauses page lookups after TheIntroDB failed or refused one.
	pageRetryAfter = time.Minute
)

// WarmPageMarkers asks TheIntroDB for the title of an opened page, once per
// cache lifetime. No release is opened and nothing is aligned, which could
// download subtitles for a title that is only looked at. Runtime helps
// TheIntroDB to choose between cuts and may be zero. The channel closes when
// the lookup ends, or at once when none starts.
func (s *Service) WarmPageMarkers(ctx context.Context, title core.Title, runtime time.Duration) <-chan struct{} {
	target, _, _, _ := s.remoteMarkerIDs(title)
	if target.tmdb <= 0 || s.o.Now().Unix() < s.pageRetryAt.Load() {
		return completedWarm()
	}
	if _, known, _ := s.cached(ctx, title.Key, referenceRuntime); known {
		return completedWarm()
	}
	return s.warm(title.Key, referenceRuntime, pageSource, func(ctx context.Context) {
		if _, known, _ := s.cached(ctx, title.Key, referenceRuntime); known {
			return
		}
		_, apiKey, _, _ := s.lookup()
		ranges, _, err := s.fetch(ctx, target, runtime, apiKey)
		if err != nil {
			s.pageRetryAt.Store(s.o.Now().Add(pageRetryAfter).Unix())
			s.logOnce(slog.LevelInfo, title.Key, "theintrodb-page-err", "theintrodb page lookup failed", "key", title.Key, "err", err)
			if len(ranges) == 0 {
				return
			}
		}
		if perr := s.putIntroDB(ctx, title.Key, referenceRuntime, ranges, err != nil); perr != nil {
			s.logOnce(slog.LevelWarn, title.Key, "cache-put-err", "marker cache write failed", "key", title.Key, "err", perr)
		}
	})
}

// PageMarkers returns the ranges WarmPageMarkers cached. They are not shifted
// to a release: a cut that differs from TheIntroDB's shows them early or late.
// A known runtime bounds them; zero means that no release is known yet.
func (s *Service) PageMarkers(ctx context.Context, key core.RatingKey, runtime time.Duration) []Marker {
	if s == nil {
		return nil
	}
	enabled, _, intro, credits := s.lookup()
	if !enabled {
		return nil
	}
	cached, _, _ := s.cached(ctx, key, referenceRuntime)
	limit := runtime
	if limit <= 0 {
		limit = math.MaxInt64
	}
	var out []Marker
	for _, m := range dropMovieBumpers(key, cached) {
		if m.Final && runtime > 0 {
			m.EndMS = runtime.Milliseconds()
		}
		if valid(m, limit) {
			out = append(out, m)
		}
	}
	return offer(out, intro, credits)
}
