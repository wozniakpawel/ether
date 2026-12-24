package mediabrowser

import (
	"context"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/lru"
)

// segmentBudget bounds how long a segment request waits for remote markers.
const segmentBudget = 2 * time.Second
const rokuSegmentSourceTTL = 30 * time.Second

type rokuSegmentKey struct {
	viewer int64
	device string
	item   string
}

type rokuSegmentSource struct {
	media       frontend.MediaInfo
	version     string
	expires     time.Time
	playPending bool
}

type rokuSegmentSources struct {
	mu    sync.Mutex
	items *lru.Cache[rokuSegmentKey, rokuSegmentSource]
}

// Roku uses these fields both on detail screens and when loading the player.
func rokuSegmentDetail(r *http.Request) bool {
	if !isJellyfinRoku(device(r)) {
		return false
	}
	fields := fieldSet(r)
	return len(fields) == 2 && fields["chapters"] && fields["trickplay"]
}

func (i *instance) noteRokuPreroll(r *http.Request, detail frontend.ItemDetail) {
	warmer, ok := i.host.SkipMarkers.(frontend.RemoteMarkerWarmer)
	if !ok || !warmer.CanWarmMarkers(detail.Title) {
		return
	}
	v := detailViewer(r, i)
	if v == nil {
		return
	}
	key := rokuSegmentKey{v.ID, device(r).ID, strings.ToLower(r.PathValue("id"))}
	i.rokuSegments.set(key, rokuSegmentSource{playPending: true, expires: time.Now().Add(rokuSegmentSourceTTL)})
}

func (i *instance) stageRokuSegments(r *http.Request, v *frontend.Viewer, wireID string, dto map[string]any, media frontend.MediaInfo, version string, title frontend.Title, warmer frontend.RemoteMarkerWarmer) {
	sources, _ := dto["MediaSources"].([]any)
	if len(sources) == 0 {
		return
	}
	sources[0].(map[string]any)["HasSegments"] = true
	key := rokuSegmentKey{v.ID, device(r).ID, strings.ToLower(wireID)}
	previous := i.rokuSegments.set(key, rokuSegmentSource{media: media, version: version, expires: time.Now().Add(rokuSegmentSourceTTL)})
	// The pre-roll query identifies a fresh play. A detail read alone is
	// ambiguous, so let /MediaSegments start the work on other paths.
	if previous.playPending && time.Now().Before(previous.expires) && media.Duration > 0 && !media.Estimated {
		warmer.WarmMarkers(title, media)
	}
}

func (s *rokuSegmentSources) set(key rokuSegmentKey, source rokuSegmentSource) rokuSegmentSource {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.items == nil {
		s.items = lru.New(lru.Options[rokuSegmentKey, rokuSegmentSource]{MaxEntries: 128})
	}
	previous, _ := s.items.Peek(key)
	s.items.Add(key, source)
	return previous
}

func (s *rokuSegmentSources) get(key rokuSegmentKey) rokuSegmentSource {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.items == nil {
		return rokuSegmentSource{}
	}
	source, _ := s.items.Get(key)
	return source
}

// segmentMarkers waits a bounded time for the remote markers of the source being
// played. Apps read the segments once as a play starts, so an answer without
// them would leave a first play with no skip button.
func (i *instance) segmentMarkers(r *http.Request, v *frontend.Viewer, key frontend.RatingKey, detail frontend.ItemDetail) []frontend.Marker {
	markers := detail.Markers
	if i.protocol != "jellyfin" {
		return markers
	}
	warmer, ok := i.host.SkipMarkers.(frontend.RemoteMarkerWarmer)
	if !ok || !warmer.CanWarmMarkers(detail.Title) {
		return markers
	}
	source := rokuSegmentSource{media: detail.MarkerMedia}
	roku := isJellyfinRoku(device(r))
	if roku {
		source = i.rokuSegments.get(rokuSegmentKey{v.ID, device(r).ID, strings.ToLower(r.PathValue("itemId"))})
		if source.playPending || !time.Now().Before(source.expires) {
			return markers
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), segmentBudget)
	defer cancel()
	// Leave part of the same budget to read any sources already cached.
	waitCtx, stopWait := context.WithTimeout(ctx, segmentBudget-100*time.Millisecond)
	defer stopWait()
	if source.media.Estimated || source.media.Duration <= 0 {
		if !roku {
			return markers
		}
		plan, ok := i.planRokuSource(r.WithContext(waitCtx), v, key, source.version)
		if !ok || plan.Media.Duration <= 0 {
			return markers
		}
		source.media = plan.Media
	}
wait:
	for _, done := range warmer.WarmMarkers(detail.Title, source.media) {
		select {
		case <-ctx.Done():
			return markers
		case <-waitCtx.Done():
			break wait
		case <-done:
		}
	}
	ranges, _ := warmer.CachedMarkers(ctx, key, source.media)
	if len(ranges) == 0 {
		return markers
	}
	kinds := make(map[string]bool)
	result := make([]frontend.Marker, 0, len(ranges)+len(markers))
	for _, segment := range ranges {
		if segment.StartMS < 0 || segment.EndMS <= segment.StartMS || segment.EndMS > source.media.Duration.Milliseconds() {
			continue
		}
		m := frontend.Marker{Type: segment.Type, Start: time.Duration(segment.StartMS) * time.Millisecond, End: time.Duration(segment.EndMS) * time.Millisecond}
		if kind := mediaSegmentKind(m); kind != "" {
			kinds[kind] = true
			result = append(result, m)
		}
	}
	for _, m := range markers {
		if !kinds[mediaSegmentKind(m)] {
			result = append(result, m)
		}
	}
	sort.SliceStable(result, func(a, b int) bool { return result[a].Start < result[b].Start })
	return result
}
