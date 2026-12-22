package mediabrowser

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/perftrace"
)

const browseCacheLimit = 128
const browseCacheMaxBody = 1 << 20

// cachedDetailWarmLimit bounds the background admission a cached detail page
// starts for its play warm-up.
const cachedDetailWarmLimit = 5 * time.Second

type cachedBody struct {
	code               int
	ctype              string
	body               []byte
	at                 time.Time
	until              time.Time
	checks             responseexpiry.Checks
	availability       uint64
	availabilityScoped bool
	// partial pages lack rows deferred work had not prepared yet. They are
	// kept under the home-work epoch check in checks and sent as no-store.
	partial bool

	// warm is the title page this is, with the play warm-up its handler
	// started; a cached copy repeats both (zero item for other pages).
	warm detailWarm
}

// detailWarm is the warm-up a detail page started: the item's, or for a
// version's item read, that version's source check (version is its handle,
// release what the handle resolved to).
type detailWarm struct {
	item     frontend.RatingKey
	version  string
	release  string
	played   bool // watched to the end
	pageOnly bool // a page without a warm-up, such as a season's
}

type changingVersionMenuKey struct{}

// An indexer search can change the version menu without changing any of the
// catalogue revisions in the browse cache key.
func noteChangingVersionMenu(r *http.Request) {
	if changing, ok := r.Context().Value(changingVersionMenuKey{}).(*bool); ok {
		*changing = true
	}
}

// detailWarmKey carries a *detailWarm the detail handler sets when it starts
// an item's play warm-up, so the cached page can repeat it.
type detailWarmKey struct{}

// noteDetailPage records that the page being rendered is key's own.
func noteDetailPage(r *http.Request, key frontend.RatingKey) {
	noteWarm(r, detailWarm{item: key, pageOnly: true})
}

// noteVersionWarm records that the version item page being rendered started
// the source check of version (a handle naming release of key).
func noteVersionWarm(r *http.Request, key frontend.RatingKey, version, release string) {
	noteWarm(r, detailWarm{item: key, version: version, release: release})
}

func noteWarm(r *http.Request, w detailWarm) {
	if p, ok := r.Context().Value(detailWarmKey{}).(*detailWarm); ok {
		*p = w
	}
}

type browseCache struct {
	mu sync.Mutex
	m  map[string]cachedBody
}

func newBrowseCache() *browseCache {
	return &browseCache{m: map[string]cachedBody{}}
}

// wrap serves cacheable browse pages from memory. warm, when set, restarts
// the play warm-up the handler began for a cached detail page: apps such as
// Jellyfin Web fetch that page again right before Play.
func (c *browseCache) wrap(next http.Handler, host frontend.Host, warm func(*http.Request, detailWarm)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		homeFeed := r.Method == http.MethodGet && (strings.HasSuffix(path, "/Latest") ||
			strings.HasSuffix(path, "/Resume") || strings.HasSuffix(path, "/NextUp"))
		output := w
		var cap *bodyCapture
		var partial atomic.Bool
		var expiry *responseexpiry.Expiry
		if homeFeed {
			// Completion can be reported after a handler writes its first
			// JSON chunk. Hold Home feeds until their cache policy is known.
			cap = &bodyCapture{ResponseWriter: w, buffered: true}
			w = cap
			parent := r.Context()
			var ctx context.Context
			ctx, expiry = host.TrackScopedBrowseExpiry(parent)
			r = r.WithContext(frontend.WithHomeWorkPending(ctx, func() {
				partial.Store(true)
				frontend.ReportHomeWorkPending(parent)
			}))
			defer func() { cap.flush(partial.Load() || expiry.Partial()) }()
		}
		if !cacheableBrowse(r) || host.PageFreshness == nil {
			next.ServeHTTP(w, r)
			return
		}
		fresh := host.PageFreshness()
		var listing string
		if homeFeed {
			viewer, _, err := requestViewer(r)
			if err != nil {
				next.ServeHTTP(w, r)
				return
			}
			revision, supported, err := homeListing(r.Context(), host.Experience, viewer)
			if err != nil {
				next.ServeHTTP(w, r)
				return
			}
			if supported {
				listing, fresh.Watch = revision, 0
			}
		}
		availability := fresh.Availability
		fresh.Availability = 0
		key := browseCacheKey(fresh, r) + "|" + listing
		if body, ok := c.get(key, host.BrowseClock()); ok && !partial.Load() && !expiry.Partial() &&
			(body.availability == availability || body.availabilityScoped) && body.checks.Valid(r.Context()) {
			perftrace.CacheHit(r.Context())
			if body.warm.item != 0 && warm != nil {
				warm(r, body.warm)
			}
			h := output.Header()
			h.Set("Content-Type", body.ctype)
			if body.partial {
				h.Set("Cache-Control", "no-store")
				h.Del("ETag")
			}
			output.WriteHeader(body.code)
			_, _ = output.Write(body.body)
			return
		}
		if cap == nil {
			cap = &bodyCapture{ResponseWriter: w}
		}
		// A stored hash is joined inside the handler. Hashing that has not
		// finished stays on the background worker; the cache must not wait for it.
		var warmed detailWarm
		var changingVersionMenu bool
		ctx := frontend.WithoutSynchronousArtworkMetadata(r.Context())
		if expiry == nil {
			ctx, expiry = host.TrackScopedBrowseExpiry(ctx)
		}
		if strings.HasSuffix(r.URL.Path, "/Items") {
			expiry.TrackAvailability()
		}
		ctx = context.WithValue(ctx, detailWarmKey{}, &warmed)
		ctx = context.WithValue(ctx, changingVersionMenuKey{}, &changingVersionMenu)
		next.ServeHTTP(cap, r.WithContext(ctx))
		incomplete := partial.Load() || expiry.Partial()
		if incomplete {
			// Kept until pending work finishes (core.HomeWorkSettled):
			// rebuilding before then reads the same unfinished inputs.
			expiry.MarkPartial()
		}
		if changingVersionMenu || cap.code != http.StatusOK || cap.buf.Len() == 0 || cap.buf.Len() > browseCacheMaxBody || cap.Header().Get("Cache-Control") == "no-store" {
			return
		}
		until, err := expiry.Resolve(ctx)
		checks := expiry.Checks()
		if err == nil && responseexpiry.Valid(until, host.BrowseClock()) && checks.Valid(ctx) &&
			host.PageFreshness().Availability == availability {
			c.put(key, cachedBody{code: cap.code, ctype: cap.Header().Get("Content-Type"), body: append([]byte(nil), cap.buf.Bytes()...), at: time.Now(), until: until, checks: checks, warm: warmed,
				availability: availability, availabilityScoped: expiry.TracksAvailability() && expiry.AvailabilityScoped(), partial: incomplete})
		}
	})
}

func (c *browseCache) get(key string, now time.Time) (cachedBody, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	body, ok := c.m[key]
	if ok && !responseexpiry.Valid(body.until, now) {
		delete(c.m, key)
		return cachedBody{}, false
	}
	return body, ok
}

func (c *browseCache) put(key string, body cachedBody) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.m) >= browseCacheLimit {
		var oldest string
		var at time.Time
		for k, v := range c.m {
			if oldest == "" || v.at.Before(at) {
				oldest, at = k, v.at
			}
		}
		delete(c.m, oldest)
	}
	c.m[key] = body
}

func cacheableBrowse(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	p := r.URL.Path
	if caller, _ := r.Context().Value(principalKey{}).(principal); caller.apiKey && strings.EqualFold(p, "/Items") {
		// Local paths and Arr snapshots can change independently of the
		// catalogue generations used to cache ordinary browse pages.
		fields := fieldSet(r)
		if fields["path"] && fields["providerids"] {
			return false
		}
	}
	if uncachedItemBrowse(r) {
		return false
	}
	if strings.HasSuffix(p, "/NextUp") && (frontend.MixedNextUp(r) || firstQuery(r, "fromItemId") != "") {
		return false
	}
	if strings.Contains(p, "/Images/") || strings.Contains(p, "/Playback") || strings.Contains(p, "/Download") || strings.Contains(p, "/File") || strings.Contains(p, "/Subtitles/") || strings.Contains(p, "/Videos/") {
		return false
	}
	// Views, bare Items and their children expire with the Home snapshot.
	if strings.HasSuffix(strings.TrimRight(p, "/"), "/Items") && folderQuery(r) ||
		strings.HasSuffix(p, "/Views") || strings.HasSuffix(p, "/UserViews") || personalParent(r) {
		return false
	}
	// Search responses can reflect superseded search-as-you-type waits or
	// bounded AI partial/keyword fallbacks before the background AI job caches
	// its finished set, so search requests must not be frozen in browseCache.
	if strings.HasSuffix(p, "/Search/Hints") || len(route.Query(r.URL.Query(), "SearchTerm")) > 0 || len(route.Query(r.URL.Query(), "AnyProviderIdEquals")) > 0 || sortByRandom(r) {
		return false
	}
	return strings.Contains(p, "/Items") || strings.HasSuffix(p, "/NextUp")
}

// uncachedItemBrowse reports reads the cache key cannot follow. Playlists
// must reflect edits made through any frontend, and upcoming events follow
// their plugin's schedule and viewer grants.
func uncachedItemBrowse(r *http.Request) bool {
	if strings.HasPrefix(r.URL.Path, "/Playlists/") || requestedSpecialItems(r) == specialPlaylists {
		return true
	}
	uncached := func(id string) bool {
		key, err := ids.ParseRatingKeyGUID(strings.TrimSpace(id))
		return err == nil && (key.Kind() == frontend.KindPlaylist || key.IsEventKey())
	}
	if _, tail, ok := strings.Cut(r.URL.Path, "/Items/"); ok {
		item, _, _ := strings.Cut(tail, "/")
		if uncached(item) {
			return true
		}
	}
	for _, parent := range libraryParents(r) {
		if uncached(parent) {
			return true
		}
	}
	for _, value := range route.Query(r.URL.Query(), "Ids") {
		for _, id := range strings.Split(value, ",") {
			if uncached(id) {
				return true
			}
		}
	}
	return false
}

func personalParent(r *http.Request) bool {
	for _, parent := range libraryParents(r) {
		if n, err := ids.ParseGUID(ids.View, parent); err == nil && ids.PersonalView(n) {
			return true
		}
	}
	return false
}

func browseCacheKey(f frontend.PageFreshness, r *http.Request) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{
		r.Header.Get("Authorization"),
		r.Header.Get("X-Emby-Token"),
		r.Header.Get("X-MediaBrowser-Token"),
		r.Header.Get("X-Emby-Device-Id"),
		r.Header.Get("X-Emby-Authorization"),
		r.Header.Get("X-Emby-Client"),
		r.Header.Get("X-Emby-Device-Name"),
		r.Header.Get("User-Agent"),
	}, "\n")))
	return fmt.Sprintf("%d|%d|%d|%d|%d|%d|%d|%d|%d|%d|%d|%d|%d|%d|%d|%d|%s|%s|%s", f.Catalog, f.Config, f.Watch, f.Favorite, f.Hidden, f.Listed, f.Images, f.Grants, f.Accounts, f.Safety, f.Libraries, f.KindSync, f.Layout, f.Availability, f.StepAside, f.TitleText, r.URL.RequestURI(), hex.EncodeToString(sum[:8]), device(r).Language)
}

type bodyCapture struct {
	http.ResponseWriter
	code     int
	buf      bytes.Buffer
	wrote    bool
	buffered bool
	headers  http.Header
}

func (c *bodyCapture) WriteHeader(code int) {
	if c.wrote {
		return
	}
	c.code = code
	c.wrote = true
	if c.buffered {
		c.headers = c.Header().Clone()
	} else {
		c.ResponseWriter.WriteHeader(code)
	}
}

func (c *bodyCapture) Write(p []byte) (int, error) {
	if c.buffered {
		c.WriteHeader(http.StatusOK)
		return c.buf.Write(p)
	}
	if !c.wrote {
		c.code, c.wrote = http.StatusOK, true
	}
	_, _ = c.buf.Write(p)
	return c.ResponseWriter.Write(p)
}

func (c *bodyCapture) flush(partial bool) {
	headers := c.ResponseWriter.Header()
	if c.wrote {
		clear(headers)
		for name, values := range c.headers {
			headers[name] = values
		}
	}
	if partial {
		headers.Set("Cache-Control", "no-store")
		headers.Del("ETag")
	}
	if c.wrote {
		c.ResponseWriter.WriteHeader(c.code)
		_, _ = c.ResponseWriter.Write(c.buf.Bytes())
	}
}
