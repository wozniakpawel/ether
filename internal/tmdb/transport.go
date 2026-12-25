package tmdb

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/keypause"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/retryafter"
	"github.com/braedonsaunders/ether/internal/textclip"
)

// rateLimiter is a token bucket whose rate can change at run time (a
// cluster divides TMDB's per-key budget among live nodes). Callers reserve
// a token and sleep until it is due, so concurrent waiters are served in
// order without polling.
type rateLimiter struct {
	mu     sync.Mutex
	rate   float64 // tokens per second
	burst  float64
	tokens float64 // may go negative: tokens reserved by waiters
	last   time.Time
	stop   chan struct{}
}

func newRateLimiter(perSec float64, burst int) *rateLimiter {
	perSec, b := limiterParams(perSec, burst)
	return &rateLimiter{rate: perSec, burst: b, tokens: b, last: time.Now(), stop: make(chan struct{})}
}

func limiterParams(perSec float64, burst int) (float64, float64) {
	if burst <= 0 {
		burst = 1
	}
	if perSec <= 0 {
		perSec = 40
	}
	return perSec, float64(burst)
}

// refillLocked adds the tokens earned since the last refill.
func (r *rateLimiter) refillLocked(now time.Time) {
	if el := now.Sub(r.last).Seconds(); el > 0 {
		r.tokens = min(r.burst, r.tokens+el*r.rate)
	}
	r.last = now
}

// setRate changes the rate and burst; tokens earned so far are kept (up
// to the new burst).
func (r *rateLimiter) setRate(perSec float64, burst int) {
	perSec, b := limiterParams(perSec, burst)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refillLocked(time.Now())
	r.rate, r.burst = perSec, b
	r.tokens = min(r.tokens, b)
}

func (r *rateLimiter) current() (float64, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rate, int(r.burst)
}

// Background marks ctx's requests as bulk work: the catalogue sync, the
// per-id fill, the names walk and the tail build. They share the client's
// one request budget with viewer-facing requests (a poster lookup, the
// detail fetch that promotes a title on open, the live search fallback) but
// always yield to them: a background request takes a token only while the
// bucket holds more than a reserve kept for viewer-facing requests, and it
// never queues a reservation ahead of them. Unmarked requests are
// viewer-facing.
func Background(ctx context.Context) context.Context {
	return context.WithValue(ctx, backgroundKey{}, true)
}

type backgroundKey struct{}

// IsBackground reports whether the request must preserve the viewer reserve.
func IsBackground(ctx context.Context) bool {
	b, _ := ctx.Value(backgroundKey{}).(bool)
	return b || core.KeepWork(ctx)
}

// reserveLocked is the tokens background requests leave for viewer-facing
// ones: a quarter of the burst (10 of 40), enough for a search page's
// poster lookups and an open's detail fetch to start at once.
func (r *rateLimiter) reserveLocked() float64 {
	return math.Floor(r.burst / 4)
}

func (r *rateLimiter) wait(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if IsBackground(ctx) {
		return r.waitBackground(ctx)
	}
	r.mu.Lock()
	r.refillLocked(time.Now())
	r.tokens--
	if r.tokens >= 0 {
		r.mu.Unlock()
		return nil
	}
	delay := time.Duration(-r.tokens / r.rate * float64(time.Second))
	r.mu.Unlock()
	t := time.NewTimer(delay)
	defer t.Stop()
	select {
	case <-ctx.Done():
		r.mu.Lock()
		r.tokens++ // give the reservation back
		r.mu.Unlock()
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// waitBackground takes a token only above the reserve and above every
// viewer-facing reservation (which drive tokens below zero), polling until
// one is free.
func (r *rateLimiter) waitBackground(ctx context.Context) error {
	for {
		r.mu.Lock()
		r.refillLocked(time.Now())
		floor := r.reserveLocked() + 1
		if r.tokens >= floor {
			r.tokens--
			r.mu.Unlock()
			return nil
		}
		delay := time.Duration((floor - r.tokens) / r.rate * float64(time.Second))
		r.mu.Unlock()
		t := time.NewTimer(max(delay, time.Millisecond))
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-r.stop:
			t.Stop()
			return ErrUnavailable
		case <-t.C:
		}
	}
}

// Close releases the client's rate limiter and disk-cache writer.
func (c *Client) Close() {
	if c.lim != nil {
		select {
		case <-c.lim.stop:
		default:
			close(c.lim.stop)
		}
	}
	if c.disk != nil {
		c.disk.close()
	}
}

func (c *Client) saveDiskResponse(ctx context.Context, digest [32]byte, entry cacheEntry, seed bool) {
	// Catalogue jobs consume these responses into the mirror. Letting bulk
	// walks fill the disk cache also evicts the entries viewers reuse.
	bulk, _ := ctx.Value(backgroundKey{}).(bool)
	if c.disk == nil || bulk {
		return
	}
	c.disk.queuePut(digest, entry, seed)
}

func (c *Client) buildURLs(path string, q url.Values, cfg clientSettings) (fullURL, sanitizedURL string) {
	// Work on a copy: the caller's values may be reused (a coalesced
	// waiter retries with them) and must never accumulate the api_key.
	if q == nil {
		q = url.Values{}
	} else {
		q = cloneValues(q)
	}
	if q.Get("language") == "" && cfg.language != "" {
		q.Set("language", cfg.language)
	}
	if lang := q.Get("language"); lang != "" {
		q.Set("language", MetadataLanguage(lang))
	}
	q.Del("api_key")
	base := c.opts.baseURL + path
	sanitizedURL = base
	if enc := q.Encode(); enc != "" {
		sanitizedURL += "?" + enc
	}
	if !cfg.bearer && cfg.key != "" {
		q.Set("api_key", cfg.key)
	}
	fullURL = base
	if enc := q.Encode(); enc != "" {
		fullURL += "?" + enc
	}
	return fullURL, sanitizedURL
}

// getJSON performs a cached, coalesced GET and decodes into out.
func (c *Client) getJSON(ctx context.Context, path string, q url.Values, out any) error {
	if core.MetadataRefreshRequested(ctx) {
		return c.getFreshJSON(ctx, path, q, out)
	}

	body, err := c.get(ctx, path, q, jsonValidator(path, out))
	if err != nil {
		return err
	}
	return decodeJSON(path, body, out)
}

// Flights return bytes. Validate with a separate value before caching.
func jsonValidator(path string, out any) func([]byte) error {
	typ := reflect.TypeOf(out)
	if typ == nil {
		return nil
	}
	return func(body []byte) error {
		if typ.Kind() == reflect.Pointer {
			return decodeJSON(path, body, reflect.New(typ.Elem()).Interface())
		}
		return decodeJSON(path, body, out)
	}
}

func decodeJSON(path string, body []byte, out any) error {
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("tmdb: decode %s: %w", path, err)
	}
	return nil
}

// get returns immutable JSON bytes shared by the cache and coalesced readers.
func (c *Client) get(ctx context.Context, path string, q url.Values, validate func([]byte) error) ([]byte, error) {
	cfg := c.settings()
	if cfg.key == "" {
		return nil, ErrNoKey
	}
	full, sanitized := c.buildURLs(path, q, cfg)
	cacheKey := strconv.FormatUint(cfg.generation, 10) + ":" + sanitized
	valid := func(body []byte) bool { return validate == nil || validate(body) == nil }
	readCache := func() (cacheEntry, bool, uint64) {
		c.mu.Lock()
		entry, found := c.cache.get(cacheKey)
		epoch := c.cacheEpoch
		c.mu.Unlock()
		if !found || valid(entry.body) {
			return entry, found, epoch
		}
		c.mu.Lock()
		if current, ok := c.cache.get(cacheKey); ok && bytes.Equal(entry.body, current.body) {
			c.cache.lru.Remove(cacheKey)
		}
		c.mu.Unlock()
		return cacheEntry{}, false, epoch
	}
	if entry, ok, _ := readCache(); ok && time.Now().Before(entry.expires) {
		c.logCache(ctx, "tmdb: cache hit", path, false)
		return entry.body, nil
	}
	digest := cacheDigest(sanitized)
	// The request runs on the leading caller's context; if that caller gives
	// up, a waiter retries with its own.
	return c.flights.Do(ctx, cacheKey, func(ctx context.Context) ([]byte, error) {
		now := time.Now()
		e, cached, epoch := readCache()
		if cached && now.Before(e.expires) {
			// Filled by a request that finished as this one started.
			c.logCache(ctx, "tmdb: cache hit", path, false)
			return e.body, nil
		}
		// Keep the stale body with its ETag: the entry may be evicted while
		// the revalidation is in flight, and a 304 must still have a body to
		// serve. Cached bodies are never mutated, so sharing the slice is safe.
		var etag string
		var staleBody []byte
		if cached {
			etag, staleBody = e.etag, e.body
		}

		if !cached && c.disk != nil {
			if de, ok := c.disk.get(digest); ok && valid(de.body) {
				if now.Before(de.expires) {
					c.mu.Lock()
					if c.generation == cfg.generation && c.cacheEpoch == epoch {
						c.cache.put(cacheKey, de, now)
					}
					c.mu.Unlock()
					c.logCache(ctx, "tmdb: disk cache hit", path, false)
					return de.body, nil
				} else if de.etag != "" && now.Sub(de.expires) <= staleRetention {
					etag, staleBody = de.etag, de.body
				}
			}
		}

		c.logCache(ctx, "tmdb: cache miss", path, etag != "")
		body, newETag, notModified, err := c.doWithRetry(ctx, path, full, etag, cfg)
		if err != nil {
			return nil, err
		}
		now = time.Now()
		if notModified {
			body = staleBody
		}
		if validate != nil {
			if err := validate(body); err != nil {
				return nil, err
			}
		}
		if notModified {
			newETag = etag
		} else {
			// Keep a compact copy of the HTTP read buffer for the cache and
			// share it with all readers of this flight.
			body = compactResponse(body)
		}
		entry := cacheEntry{body: body, etag: newETag, expires: now.Add(c.opts.cacheTTL)}
		c.mu.Lock()
		shouldStore := c.generation == cfg.generation && c.cacheEpoch == epoch
		if shouldStore {
			c.cache.put(cacheKey, entry, now)
		}
		c.mu.Unlock()
		if shouldStore {
			c.saveDiskResponse(ctx, digest, entry, false)
		}
		return body, nil
	})
}

func compactResponse(body []byte) []byte {
	if len(body) == cap(body) {
		return body
	}
	compact := make([]byte, len(body))
	copy(compact, body)
	return compact
}

// endpointGroup exposes a fixed endpoint category in place of a request URL
// or provider-specific identifier embedded in the path.
func endpointGroup(path string) string {
	group, _, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	switch group {
	case "movie", "tv", "person", "collection", "search", "discover", "find", "genre", "trending", "configuration", "watch":
		return group
	default:
		return "other"
	}
}

func (c *Client) logCache(ctx context.Context, message, path string, revalidating bool) {
	if debuggate.Enabled(ctx, c.log) {
		c.log.DebugContext(ctx, message, "endpoint", endpointGroup(path), "revalidating", revalidating)
	}
}

func (c *Client) logAttempt(ctx context.Context, start time.Time, message, path string, attempt, status int, retryIn time.Duration, err error) {
	if start.IsZero() {
		return
	}
	c.log.DebugContext(ctx, message, "endpoint", endpointGroup(path), "attempt", attempt,
		"status", status, "duration", time.Since(start), "retry_in", retryIn, "outcome", logredact.ErrorKind(err))
}

type wireResponse struct {
	body        []byte
	etag        string
	notModified bool
}

const (
	// negativeTTL is how long background work takes TMDB's "not found" for
	// granted. A sync meets the same missing titles again and again.
	negativeTTL = 6 * time.Hour
	// openedNegativeTTL is the same for somebody who opens a title: TMDB can
	// have added it a moment ago.
	openedNegativeTTL = 2 * time.Minute
)

type freshRequestKey struct{}

// asksAgain reports whether a request under ctx goes to TMDB although it
// answered "not found" before; the answer is remembered until expires.
// "Refresh metadata" always does.
func asksAgain(ctx context.Context, now, expires time.Time) bool {
	if ctx.Value(freshRequestKey{}) != nil || core.MetadataRefreshRequested(ctx) {
		return true
	}
	return !IsBackground(ctx) && now.Sub(expires.Add(-negativeTTL)) >= openedNegativeTTL
}

// Share wire work across cached, fresh and sync reads when they use the same
// representation and validator. Store misses in the bounded response cache.
func (c *Client) doWithRetry(ctx context.Context, path, full, etag string, cfg clientSettings) ([]byte, string, bool, error) {
	key := "wire:" + strconv.FormatUint(cfg.generation, 10) + ":" + fmt.Sprintf("%x", cacheDigest(full))
	again := false
	readMiss := func() error {
		c.mu.Lock()
		defer c.mu.Unlock()
		now := time.Now()
		entry, ok := c.cache.get(key)
		if !ok || entry.miss == nil || !now.Before(entry.expires) {
			return nil
		}
		if asksAgain(ctx, now, entry.expires) {
			again = true
			return nil
		}
		return entry.miss
	}
	if err := readMiss(); err != nil {
		return nil, "", false, err
	}
	flightKey := key + ":" + etag
	if again {
		// Not together with a caller that takes the remembered answer.
		flightKey += ":again"
	}
	if core.KeepWork(ctx) {
		flightKey += ":keep"
	}
	response, err := c.wireFlights.Do(ctx, flightKey, func(ctx context.Context) (wireResponse, error) {
		if err := readMiss(); err != nil {
			return wireResponse{}, err
		}
		body, etag, unchanged, err := c.requestWithRetry(ctx, path, full, etag, cfg)
		if err == nil || errors.Is(err, core.ErrNotFound) {
			c.mu.Lock()
			if c.generation == cfg.generation {
				if err == nil {
					c.cache.lru.Remove(key)
				} else {
					now := time.Now()
					c.cache.put(key, cacheEntry{expires: now.Add(negativeTTL), miss: err}, now)
				}
			}
			c.mu.Unlock()
		}
		return wireResponse{body, etag, unchanged}, err
	})
	return response.body, response.etag, response.notModified, err
}

func (c *Client) requestWithRetry(ctx context.Context, path, full, etag string, cfg clientSettings) (body []byte, newETag string, notModified bool, err error) {
	if err := c.pauses.Check(ctx, keypause.For(cfg.key)); err != nil {
		return nil, "", false, err
	}
	// Keep observes a viewer outage but only updates its own failure state.
	brk := &c.brk
	if core.KeepWork(ctx) {
		brk = &c.keepBrk
	}
	if c.brk.open(time.Now()) || (brk == &c.keepBrk && brk.open(time.Now())) {
		if debuggate.Enabled(ctx, c.log) {
			c.log.DebugContext(ctx, "tmdb: circuit open", "endpoint", endpointGroup(path))
		}
		return nil, "", false, ErrUnavailable
	}
	body, newETag, notModified, err = c.doAttempts(ctx, path, full, etag, cfg, brk)
	switch {
	case err != nil && ctx.Err() != nil:
		// The caller gave up; that says nothing about TMDB.
	case err != nil && !errors.Is(err, core.ErrNotFound) && retryableFailure(err):
		var he *HTTPError
		if errors.As(err, &he) && !he.keyWait {
			// Transport failures were counted per attempt; an exhausted
			// 429/5xx ladder counts once.
			brk.failure(time.Now())
		}
	default:
		// A definite answer (data, 304, 404, 401) proves TMDB is reachable.
		brk.success()
	}
	return body, newETag, notModified, err
}

// retryableFailure reports transport errors and exhausted 429/5xx answers.
func retryableFailure(err error) bool {
	var he *HTTPError
	if errors.As(err, &he) {
		return he.StatusCode == http.StatusTooManyRequests || he.StatusCode >= 500
	}
	return true
}

func (c *Client) doAttempts(ctx context.Context, path, full, etag string, cfg clientSettings, brk *breaker) (body []byte, newETag string, notModified bool, err error) {
	if cfg.operator {
		ctx = egress.WithOperatorCredential(ctx)
	}
	fp := keypause.For(cfg.key)
	var lastErr error
	backoff := 500 * time.Millisecond
	group := endpointGroup(path)
	if strings.HasSuffix(path, "/changes") {
		group += "/changes"
	}
	counter := requestCounter(group)
	// Keep stops when either breaker opens during its ladder: before a
	// retry sleep, before taking a token and after the wait.
	keep := brk == &c.keepBrk
	stopped := func() bool {
		now := time.Now()
		return brk.open(now) || keep && c.brk.open(now)
	}
	// A ladder cut short reports its most recent failure, or unavailable.
	stop := func() error {
		if lastErr != nil {
			return lastErr
		}
		return ErrUnavailable
	}
	for attempt := 0; attempt <= c.opts.maxRetries; attempt++ {
		if keep && stopped() {
			return nil, "", false, stop()
		}
		if err := c.pauses.Check(ctx, fp); err != nil {
			return nil, "", false, err
		}
		if err := c.lim.wait(ctx); err != nil {
			return nil, "", false, err
		}
		if keep && stopped() {
			return nil, "", false, stop()
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, full, nil)
		if err != nil {
			return nil, "", false, err
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", c.opts.userAgent)
		if cfg.bearer {
			req.Header.Set("Authorization", "Bearer "+cfg.key)
		}
		if etag != "" {
			req.Header.Set("If-None-Match", etag)
		}
		start := debuggate.Start(ctx, c.log)
		if err := c.pauses.Check(ctx, fp); err != nil {
			return nil, "", false, err
		}
		sent := time.Now()
		counter.Add(1)
		resp, err := c.opts.httpClient.Do(req)
		if err != nil {
			lastErr = redactURLError(err)
			c.logAttempt(ctx, start, "tmdb: request failed", path, attempt+1, 0, 0, lastErr)
			if ctx.Err() != nil {
				return nil, "", false, ctx.Err()
			}
			// Every unreachable attempt counts, so an outage opens the
			// breaker within the first request's retries.
			brk.failure(time.Now())
		} else {
			b, rerr := io.ReadAll(io.LimitReader(resp.Body, (32<<20)+1))
			resp.Body.Close()
			if rerr != nil {
				lastErr = rerr
				c.logAttempt(ctx, start, "tmdb: request read failed", path, attempt+1, resp.StatusCode, 0, rerr)
			} else if resp.StatusCode == http.StatusNotModified {
				c.logAttempt(ctx, start, "tmdb: request", path, attempt+1, resp.StatusCode, 0, nil)
				c.pauses.Accepted(fp, sent)
				return nil, etag, true, nil
			} else if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				// Validate before caching: a gateway's malformed 200 response
				// must not keep failing metadata reads for the entire cache TTL.
				if len(b) > 32<<20 || !json.Valid(b) {
					err := ErrInvalidResponse
					c.logAttempt(ctx, start, "tmdb: invalid response", path, attempt+1, resp.StatusCode, 0, err)
					return nil, "", false, err
				}
				c.logAttempt(ctx, start, "tmdb: request", path, attempt+1, resp.StatusCode, 0, nil)
				c.pauses.Accepted(fp, sent)
				return b, resp.Header.Get("ETag"), false, nil
			} else {
				he := parseHTTPError(resp.StatusCode, b)
				// Only TMDB's invalid or suspended API key codes identify a key refusal.
				if he.StatusCode == http.StatusUnauthorized && (he.TMDBCode == 7 || he.TMDBCode == 10) {
					// Only later callers were prevented from checking their title.
					paused := *he
					paused.keyWait = true
					c.pauses.Refused(fp, sent, &paused)
				}
				if resp.StatusCode == http.StatusNotFound {
					c.logAttempt(ctx, start, "tmdb: request", path, attempt+1, resp.StatusCode, 0, he)
					c.pauses.Accepted(fp, sent)
					return nil, "", false, fmt.Errorf("%w: %w", core.ErrNotFound, he)
				}
				if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
					lastErr = he
					wait := backoff
					if ra, _ := retryafter.Parse(resp.Header.Get("Retry-After"), time.Now(), time.Hour); ra > 0 {
						// Keep short waits and gateway failures local to this request.
						if resp.StatusCode == http.StatusTooManyRequests && ra > time.Minute {
							he.keyWait = true
							c.pauses.Wait(fp, ra, he)
							c.logAttempt(ctx, start, "tmdb: request", path, attempt+1, resp.StatusCode, 0, he)
							return nil, "", false, he
						}
						wait = min(ra, time.Minute)
					}
					if attempt < c.opts.maxRetries && !stopped() {
						c.logAttempt(ctx, start, "tmdb: rate-limit backoff", path, attempt+1, resp.StatusCode, wait, he)
						if err := sleepCtx(ctx, wait); err != nil {
							return nil, "", false, err
						}
						backoff *= 2
						continue
					}
					c.logAttempt(ctx, start, "tmdb: request", path, attempt+1, resp.StatusCode, 0, he)
					return nil, "", false, he
				}
				c.logAttempt(ctx, start, "tmdb: request", path, attempt+1, resp.StatusCode, 0, he)
				return nil, "", false, he
			}
		}
		if attempt < c.opts.maxRetries && !stopped() {
			if err := sleepCtx(ctx, backoff); err != nil {
				return nil, "", false, err
			}
			backoff *= 2
			continue
		}
	}
	if lastErr != nil {
		return nil, "", false, lastErr
	}
	return nil, "", false, fmt.Errorf("tmdb: request failed")
}

// redactURLError strips the query (which carries a v3 api_key) from the
// URL net/http embeds in transport errors, so the key never reaches logs or
// API responses.
func redactURLError(err error) error {
	return logredact.TransportError(err, "", func(raw string) string {
		if u, e := url.Parse(raw); e == nil {
			if q := u.Query(); q.Has("api_key") {
				q.Set("api_key", "REDACTED")
				u.RawQuery = q.Encode()
			}
			return u.String()
		}
		return "tmdb"
	})
}

func parseHTTPError(code int, b []byte) *HTTPError {
	var payload struct {
		StatusCode    int    `json:"status_code"`
		StatusMessage string `json:"status_message"`
	}
	_ = json.Unmarshal(b, &payload)
	body := strings.TrimSpace(string(b))
	if len(body) > 512 {
		body = textclip.Bytes(body, 512)
	}
	return &HTTPError{StatusCode: code, TMDBCode: payload.StatusCode, StatusMsg: payload.StatusMessage, Body: body}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func values(pairs ...string) url.Values {
	q := url.Values{}
	for i := 0; i+1 < len(pairs); i += 2 {
		if pairs[i+1] != "" {
			q.Set(pairs[i], pairs[i+1])
		}
	}
	return q
}
func pageQ(q url.Values, page int) url.Values {
	if q == nil {
		q = url.Values{}
	}
	if page > 0 {
		q.Set("page", strconv.Itoa(page))
	}
	return q
}

// getFreshJSON contacts TMDB and replaces the ordinary cached response.
func (c *Client) getFreshJSON(ctx context.Context, path string, q url.Values, out any) error {
	ctx = context.WithValue(ctx, freshRequestKey{}, true)
	cfg := c.settings()
	if cfg.key == "" {
		return ErrNoKey
	}
	full, sanitized := c.buildURLs(path, q, cfg)
	key := strconv.FormatUint(cfg.generation, 10) + ":" + sanitized
	validate := jsonValidator(path, out)
	// Share live requests with other fresh callers. The ordinary flight may
	// return an older cached response.
	body, err := c.flights.Do(ctx, "fresh:"+key, func(ctx context.Context) ([]byte, error) {
		body, etag, _, err := c.doWithRetry(ctx, path, full, "", cfg)
		if err != nil {
			return nil, err
		}
		if validate != nil {
			if err := validate(body); err != nil {
				return nil, err
			}
		}
		now := time.Now()
		entry := cacheEntry{
			body:    compactResponse(body),
			etag:    etag,
			expires: now.Add(c.opts.cacheTTL),
		}
		c.mu.Lock()
		shouldStore := c.generation == cfg.generation
		if shouldStore {
			c.cacheEpoch++
			c.cache.put(key, entry, now)
		}
		c.mu.Unlock()
		if shouldStore {
			c.saveDiskResponse(ctx, cacheDigest(sanitized), entry, false)
		}
		return body, nil
	})
	if err != nil {
		return err
	}
	return decodeJSON(path, body, out)
}
