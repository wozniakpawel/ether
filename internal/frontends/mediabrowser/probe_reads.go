package mediabrowser

import (
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/authhdr"
	"github.com/braedonsaunders/ether/internal/frontend/kit/lru"
)

// Infuse reads files it lists before anyone plays them: after a search it
// sends GET /Videos/{id}/stream?Static=true for one result after another,
// with its own Authorization header, no PlaySessionId and no PlaybackInfo.
// Each read prepares its title as Play does, a source search and a debrid
// lookup: one search for "Matrix" started eighteen.
//
// Such a probe is the same request as the first read of a player that opens
// the file directly, so no first read is refused. What differs is the pace.
// The probes logged came one at a time, the next title 0.1 to 0.3 seconds
// after the last answer; nobody presses Play on another title that fast. So
// reads that follow a search start preparing at least coldReadSpacing apart
// on each device. The first starts at once and none waits longer than
// coldReadSpacing. An app that leaves while its read waits prepares nothing.
//
// Only a sessionless static GET an app makes with its own header can wait,
// for a catalogue movie or episode that a search answered to the same viewer
// and device within listedWindow, that the device has not opened, and whose
// source Ether does not have yet. Each listing covers one GET.
//
// Reads that carry only a token in the URL (an external player handed the
// link, a pasted URL), local files, plugin items, Infuse-Download and every
// read with a session keep the path they had.
const (
	listedWindow    = 3 * time.Minute
	coldReadSpacing = 2 * time.Second
	// openWindow is how long after its last read a title stays opened. A
	// paused player has no session to show it is playing (rangeIdleTimeout).
	openWindow = 6 * time.Hour
)

type listingKey struct {
	viewer int64
	device string
	item   frontend.RatingKey
}

type listingDevice struct {
	viewer int64
	device string
}

type listing struct {
	at     time.Time
	opened bool // the device plays the title; a search does not list it again
}

type searchListings struct {
	mu   sync.Mutex
	seen *lru.Cache[listingKey, listing]
	cold *lru.Cache[listingDevice, time.Time] // when its last cold read started
	now  func() time.Time
	cap  int
}

func (s *searchListings) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// list records that a search answered items to viewer's device.
func (s *searchListings) list(viewer int64, device string, items []frontend.RatingKey) {
	if device == "" || len(items) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.initLocked()
	at := s.clock()
	for _, item := range items {
		if item.Kind() == frontend.KindMovie || item.Kind() == frontend.KindEpisode {
			key := listingKey{viewer, device, item}
			if l, ok := s.seen.Peek(key); ok && l.opened && at.Sub(l.at) < openWindow {
				continue
			}
			s.seen.Add(key, listing{at: at})
		}
	}
}

func (s *searchListings) initLocked() {
	if s.seen == nil {
		entries := s.cap
		if entries <= 0 {
			entries = 4096
		}
		s.seen = lru.New(lru.Options[listingKey, listing]{MaxEntries: entries})
		s.cold = lru.New(lru.Options[listingDevice, time.Time]{MaxEntries: entries})
	}
}

// open records that viewer's device asked PlaybackInfo for item, or read its
// file other than as the first GET after a search: a play until openWindow
// passes.
func (s *searchListings) open(viewer int64, device string, item frontend.RatingKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.initLocked()
	s.seen.Add(listingKey{viewer, device, item}, listing{at: s.clock(), opened: true})
}

// take ends and reports a listing of item to viewer's device within
// listedWindow.
func (s *searchListings) take(viewer int64, device string, item frontend.RatingKey) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seen == nil {
		return false
	}
	key := listingKey{viewer, device, item}
	l, ok := s.seen.Peek(key)
	if !ok || l.opened || s.clock().Sub(l.at) >= listedWindow {
		return false
	}
	s.seen.Remove(key)
	return true
}

// startCold returns how long a cold read by viewer's device waits before it
// prepares, at most coldReadSpacing.
func (s *searchListings) startCold(viewer int64, device string) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.initLocked()
	key, now, wait := listingDevice{viewer, device}, s.clock(), time.Duration(0)
	if last, ok := s.cold.Peek(key); ok {
		wait = min(max(last.Add(coldReadSpacing).Sub(now), 0), coldReadSpacing)
	}
	s.cold.Add(key, now.Add(wait))
	return wait
}

// listSearchResults records the titles a search answers to the viewer's
// device, whose first file reads may be probes (coldReadSpacing).
func (i *instance) listSearchResults(r *http.Request, v *frontend.Viewer, titles []frontend.Title) {
	if v == nil || len(titles) == 0 {
		return
	}
	keys := make([]frontend.RatingKey, 0, len(titles))
	for _, t := range titles {
		keys = append(keys, t.Key)
	}
	i.listings.list(v.ID, device(r).ID, keys)
}

// appHeaderRead reports a request authenticated by an app's own
// MediaBrowser header (one naming its Client), not by a URL token alone.
func appHeaderRead(r *http.Request) bool {
	for _, header := range []string{"Authorization", "X-Emby-Authorization"} {
		if p, _ := authhdr.MediaBrowser(r.Header.Get(header)); strings.TrimSpace(p["Client"]) != "" {
			return true
		}
	}
	return false
}

// awaitStaticRead spaces out the cold reads that follow a search (see
// coldReadSpacing). It returns false when the app left while its read waited.
func (i *instance) awaitStaticRead(r *http.Request, req frontend.PlanRequest) bool {
	if !i.listedRead(r, req) {
		i.listings.open(req.Viewer.ID, req.Device.ID, req.Item)
		return true
	}
	if held, ok := i.host.LazyStreams.(frontend.AuthenticatedHeldSource); ok && held.HoldsSource(r.Context(), req) {
		return true
	}
	wait := i.listings.startCold(req.Viewer.ID, req.Device.ID)
	if wait <= 0 {
		return true
	}
	slog.Debug("static read after a search waits before preparing", "component", "mediabrowser",
		"frontend", string(i.protocol), "client", req.Device.Client, "key", int64(req.Item), "wait", wait)
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-r.Context().Done():
		return false
	}
}

// listedRead reports, once per listing, the first sessionless static GET of
// a title a search listed and its device has not opened.
func (i *instance) listedRead(r *http.Request, req frontend.PlanRequest) bool {
	key := req.Item
	return r.Method == http.MethodGet && (key.Kind() == frontend.KindMovie || key.Kind() == frontend.KindEpisode) &&
		!key.IsLocalFileKey() && !key.IsPluginKey() && !key.IsLocalPersonalKey() &&
		!strings.EqualFold(strings.TrimSpace(req.Device.Client), "Infuse-Download") && appHeaderRead(r) &&
		i.listings.take(req.Viewer.ID, req.Device.ID, key)
}
