package debrid

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/retryafter"
)

const (
	// TorBox was measured to allow 300 requests a minute. The gap allows 240.
	torBoxRequestGap = 250 * time.Millisecond
	// So many requests a minute go out without the gap, which makes 270 at most.
	// A film asks on several connections at once, and one that needs them all
	// stops when each of its requests waits for the one before.
	torBoxFreeRequests = 30
	// A request-rate lockout was observed to last 60–67 minutes.
	torBoxHostCooldown = 67 * time.Minute
	// Without a time from TorBox the lockout is only assumed. This often one
	// viewer's read may ask whether it is over, for everybody.
	torBoxAssumedRetry = 30 * time.Second
)

type torBoxHostThrottle struct {
	origin  string
	until   time.Time
	assumed bool
	viewer  bool // told to a viewer's read, which may ask sooner than others
}

func (e *torBoxHostThrottle) Error() string {
	return fmt.Sprintf("TorBox download host asked Ether to try again at %s: %v",
		e.until.UTC().Format("2006-01-02 15:04:05 MST"), ErrRateLimited)
}

func (e *torBoxHostThrottle) RetryAt() time.Time { return e.until }
func (e *torBoxHostThrottle) Unwrap() []error {
	return []error{
		core.ErrSourceUnavailable,
		ErrRateLimited,
		&core.DebridThrottleError{Provider: "TorBox download host", Until: e.until, Assumed: e.assumed},
	}
}

type torBoxMediaBudget struct {
	mu        sync.Mutex
	hosts     map[string]*torBoxMediaHost
	nextSweep time.Time
	log       *slog.Logger
}

type torBoxRequest struct {
	at     time.Time
	reader string
}

type torBoxMediaHost struct {
	next, pausedUntil time.Time
	// retryAt is when a viewer's read may next ask during an assumed pause.
	// It is zero when TorBox named the end itself.
	retryAt time.Time
	trial   *http.Request // the read that asks during an assumed pause
	waiters []*http.Request
	changed chan struct{}
	sent    []torBoxRequest // the last minute's, oldest first
}

const torBoxRequestWindow = time.Minute

func (h *torBoxMediaHost) noteSent(req *http.Request, now time.Time) {
	old := 0
	for old < len(h.sent) && now.Sub(h.sent[old].at) >= torBoxRequestWindow {
		old++
	}
	h.sent = append(slices.Delete(h.sent, 0, old), torBoxRequest{now, core.SourceReadOrigin(req.Context()).Component})
}

// quiet reports that the last minute had no request, so nothing has to be counted.
func (h *torBoxMediaHost) quiet(now time.Time) bool {
	return len(h.sent) == 0 || now.Sub(h.sent[len(h.sent)-1].at) >= torBoxRequestWindow
}

// readers counts the last minute's requests by the reader that sent them,
// the busiest first.
func (h *torBoxMediaHost) readers(now time.Time) string {
	counts := map[string]int{}
	for _, r := range h.sent {
		if now.Sub(r.at) < torBoxRequestWindow {
			counts[cmp.Or(r.reader, "other")]++
		}
	}
	names := slices.SortedFunc(maps.Keys(counts), func(a, b string) int {
		return cmp.Or(cmp.Compare(counts[b], counts[a]), cmp.Compare(a, b))
	})
	for i, name := range names {
		names[i] = name + " " + strconv.Itoa(counts[name])
	}
	return strings.Join(names, ", ")
}

// refuses reports a pause that req has to respect. While a viewer's read asks
// whether an assumed one is over, the others wait for its answer.
func (h *torBoxMediaHost) refuses(req *http.Request, now time.Time) bool {
	return now.Before(h.pausedUntil) &&
		(h.retryAt.IsZero() || now.Before(h.retryAt) && h.trial == nil || !torBoxPlayback(req.Context()))
}

// awaitsTrial reports that another read is asking for req too.
func (h *torBoxMediaHost) awaitsTrial(req *http.Request, now time.Time) bool {
	return h.trial != nil && h.trial != req && now.Before(h.pausedUntil) && now.Before(h.retryAt)
}

// throttle is what req is told: when it may ask, which for a viewer during an
// assumed pause is the next trial and not the end of the lockout.
func (h *torBoxMediaHost) throttle(req *http.Request, origin string) *torBoxHostThrottle {
	e := &torBoxHostThrottle{origin: origin, until: h.pausedUntil, assumed: !h.retryAt.IsZero()}
	if e.assumed && torBoxPlayback(req.Context()) {
		e.until, e.viewer = h.retryAt, true
	}
	return e
}

// mayAskItself reports a viewer's read that shared the request of work nobody
// waits for and got its refusal. During an assumed pause it may ask sooner.
func mayAskItself(ctx context.Context, mode fetchMode, err error) bool {
	var refused *torBoxHostThrottle
	return errors.As(err, &refused) && refused.assumed && !refused.viewer &&
		torBoxPlayback(context.WithValue(ctx, fetchModeKey{}, mode))
}

func (h *torBoxMediaHost) signal() {
	close(h.changed)
	h.changed = make(chan struct{})
}

func torBoxPlayback(ctx context.Context) bool {
	// Discovery probes recover a route for an active stream. Give them the
	// same place in the host queue as playback, while keeping the request gap.
	if ctx.Value(hedgeDialKey{}) != nil || ctx.Value(speedDialKey{}) != nil {
		return false
	}
	if ctx.Value(edgeDiscoveryKey{}) != nil {
		// Discovery uses fetchEdgeProbe, which gateUrgent excludes.
		return callerUrgent(ctx)
	}
	// A Play that somebody has pressed begins with checks of the copy and of its
	// tracks. He waits for those as he does for the film.
	return gateUrgent(ctx) && (providerPlayback(ctx) || pressedPlay(ctx))
}

// Waiters share a single clock per hostname across accounts and transports.
// Recheck priority before each admission because a waiting prefetch can be
// promoted when a viewer needs its range.
func (b *torBoxMediaBudget) admit(req *http.Request, host, origin string, now func() time.Time) (*torBoxMediaHost, error) {
	ctx := req.Context()
	b.mu.Lock()
	wall := time.Now()
	if !wall.Before(b.nextSweep) {
		clock := now()
		for k, h := range b.hosts {
			if len(h.waiters) == 0 && !wall.Before(h.next) && !clock.Before(h.pausedUntil) && h.quiet(wall) {
				delete(b.hosts, k)
			}
		}
		b.nextSweep = wall.Add(time.Minute)
	}
	h := b.hosts[host]
	if h == nil {
		if b.hosts == nil {
			b.hosts = make(map[string]*torBoxMediaHost)
		}
		h = &torBoxMediaHost{changed: make(chan struct{})}
		b.hosts[host] = h
	}
	h.waiters = append(h.waiters, req)
	defer func() {
		i := slices.Index(h.waiters, req)
		h.waiters = slices.Delete(h.waiters, i, i+1)
		h.signal()
		b.mu.Unlock()
	}()
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if h.refuses(req, now()) {
			return nil, h.throttle(req, origin)
		}
		if expired, ok := ctx.Value(linkExpiredKey{}).(func() bool); ok && expired() {
			return nil, errLinkExpired
		}
		wall = time.Now()
		wait := h.next.Sub(wall)
		if wait <= 0 {
			first := h.waiters[0]
			if h.awaitsTrial(req, now()) {
				first = nil
			}
			for _, waiter := range h.waiters {
				if first != nil && torBoxPlayback(waiter.Context()) {
					first = waiter
					break
				}
			}
			if first == req {
				if clock := now(); clock.Before(h.pausedUntil) {
					h.retryAt, h.trial = clock.Add(torBoxAssumedRetry), req
				}
				if h.noteSent(req, wall); len(h.sent) > torBoxFreeRequests {
					h.next = wall.Add(torBoxRequestGap)
				}
				return h, nil
			}
			// Another waiter has priority. Its departure will wake us.
			wait = torBoxRequestGap
		}
		changed := h.changed
		b.mu.Unlock()
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
		case <-changed:
		case <-timer.C:
		}
		timer.Stop()
		b.mu.Lock()
	}
}

func torBoxMediaHostKey(u *url.URL) string {
	return strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
}

func (b *torBoxMediaBudget) paused(raw string, now time.Time) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return now.Before(b.pauseUntil(torBoxMediaHostKey(u)))
}

func (b *torBoxMediaBudget) pauseUntil(host string) time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	if h := b.hosts[host]; h != nil {
		return h.pausedUntil
	}
	return time.Time{}
}

// namedEnd is the end of a pause that TorBox named, zero without one.
func (b *torBoxMediaBudget) namedEnd(raw string) time.Time {
	u, err := url.Parse(raw)
	if err != nil {
		return time.Time{}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if h := b.hosts[torBoxMediaHostKey(u)]; h != nil && h.retryAt.IsZero() {
		return h.pausedUntil
	}
	return time.Time{}
}

// viewerPause is until when a viewer's read of raw is refused without asking.
func (b *torBoxMediaBudget) viewerPause(raw string) time.Time {
	u, err := url.Parse(raw)
	if err != nil {
		return time.Time{}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	h := b.hosts[torBoxMediaHostKey(u)]
	switch {
	case h == nil:
		return time.Time{}
	case h.retryAt.IsZero():
		return h.pausedUntil
	}
	return h.retryAt
}

func (b *torBoxMediaBudget) refusal(req *http.Request, host, origin string, now time.Time) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	h := b.hosts[host]
	if h == nil || !h.refuses(req, now) {
		return nil
	}
	return h.throttle(req, origin)
}

// answered ends an assumed pause once the host served the read that asked. A
// read sent before the refusal says nothing about it, nor does one that failed.
func (b *torBoxMediaBudget) answered(host string, req *http.Request, served bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if h := b.hosts[host]; h != nil && h.trial == req && !h.retryAt.IsZero() {
		h.trial = nil
		if served {
			h.pausedUntil, h.retryAt = time.Time{}, time.Time{}
		}
		h.signal()
	}
}

var defaultMediaTransport = newDebridClient(0).Transport

func (b *torBoxMediaBudget) client(hc *http.Client, now func() time.Time, atConnection bool, sent func(*http.Request)) *http.Client {
	// Keep the existing transports and their pools. The wrapper sees each
	// redirect hop before the guard rewrites addresses for safe dialing.
	client := *hc
	next := hc.Transport
	if next == nil {
		next = defaultMediaTransport
	}
	client.Transport = torBoxMediaTransport{b, next, now, atConnection, sent}
	return &client
}

type torBoxMediaTransport struct {
	budget       *torBoxMediaBudget
	next         http.RoundTripper
	now          func() time.Time
	atConnection bool
	sent         func(*http.Request)
}

func (t torBoxMediaTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	host := torBoxMediaHostKey(req.URL)
	origin := (&url.URL{Scheme: req.URL.Scheme, Host: req.URL.Host}).String()
	b := t.budget
	if err := b.refusal(req, host, origin, t.now()); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancelCause(req.Context())
	queued := req.WithContext(ctx)
	var h *torBoxMediaHost
	admit := func() error {
		var err error
		h, err = b.admit(queued, host, origin, t.now)
		if err == nil && t.sent != nil {
			t.sent(req)
		}
		return err
	}
	// Engine-owned transports report every connection handoff, including
	// HTTP/1 stale-socket retries and HTTP/2 stream retries. Injected
	// round trippers may send without reporting a connection.
	first := !t.atConnection
	if first {
		if err := admit(); err != nil {
			cancel(err)
			return nil, err
		}
	}
	trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
		if first {
			first = false
			return
		}
		if err := admit(); err != nil {
			cancel(err)
			// HTTP/1 handed this attempt an exclusive socket. Returning
			// from the hook can still start its write, so close the socket
			// here. HTTP/2 checks the canceled stream without closing peers.
			if conn, ok := info.Conn.(*tls.Conn); !ok || conn.ConnectionState().NegotiatedProtocol != "h2" {
				if info.Conn != nil {
					info.Conn.Close()
				}
			}
		}
	}}
	resp, err := t.next.RoundTrip(req.WithContext(httptrace.WithClientTrace(ctx, trace)))
	if cause := context.Cause(ctx); cause != nil {
		if resp != nil {
			resp.Body.Close()
		}
		cancel(cause)
		b.answered(host, queued, false)
		return nil, cause
	}
	if err != nil {
		b.answered(host, queued, false)
		cancel(err)
		return nil, err
	}
	if resp.StatusCode != http.StatusTooManyRequests {
		b.answered(host, queued, resp.StatusCode/100 == 2)
		resp.Body = cancelOnClose{resp.Body, func() { cancel(nil) }}
		return resp, nil
	}

	now := t.now()
	delay, named := retryafter.Parse(resp.Header.Get("Retry-After"), now, 0)
	if !named {
		delay = torBoxHostCooldown
	}
	until := now.Add(delay)
	b.mu.Lock()
	// Sweep can retire a host while a very long request is in flight.
	// Apply its response to whichever state currently owns the hostname.
	if current := b.hosts[host]; current != nil {
		h = current
	} else {
		b.hosts[host] = h
	}
	// A time TorBox named counts more than an assumed one.
	paused, assumed := now.Before(h.pausedUntil), !h.retryAt.IsZero()
	switch {
	case named && (!paused || assumed || until.After(h.pausedUntil)):
		h.pausedUntil, h.retryAt = until, time.Time{}
	case !named && (!paused || assumed):
		h.pausedUntil, h.retryAt = until, now.Add(torBoxAssumedRetry)
	}
	until, h.trial = h.pausedUntil, nil
	readers := h.readers(time.Now())
	refused := h.throttle(req, origin)
	h.signal()
	b.mu.Unlock()
	if b.log != nil {
		b.log.Warn("TorBox download host refused a read", "region", torBoxCDNRegion(host), "pause", until.Sub(now).Round(time.Second), "named", named,
			"reader", core.SourceReadOrigin(req.Context()).Component, "requests_last_minute", readers)
	}
	resp.Body.Close()
	cancel(nil)
	return nil, refused
}

type providerMediaCredentialKey struct{}
type providerMediaRedirectKey struct{}

type providerRedirectTransport struct {
	next             http.RoundTripper
	key, tokenTarget string
	debrider         bool
}

type protectedMediaBody struct {
	io.ReadCloser
	ctx context.Context
	key string
}

func (b protectedMediaBody) Read(p []byte) (n int, err error) {
	n, err = b.ReadCloser.Read(p)
	scrubProviderError(b.ctx, &err, b.key)
	return n, err
}

func (b protectedMediaBody) Close() (err error) {
	err = b.ReadCloser.Close()
	scrubProviderError(b.ctx, &err, b.key)
	return err
}

func (t providerRedirectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := guardProviderURL(t.key, req.URL.String(), true); err != nil {
		return nil, err
	}
	out := req
	redirected, _ := req.Context().Value(providerMediaRedirectKey{}).(bool)
	if !redirected && t.tokenTarget != "" && req.URL.String() == t.tokenTarget {
		out = req.Clone(req.Context())
		if t.debrider {
			out.URL.RawQuery = url.Values{"api_key": {t.key}}.Encode()
		} else {
			raw, ok := torBoxTokenSlot(t.tokenTarget, "", t.key)
			if !ok || t.key == "" {
				return nil, errProviderCredentialEcho
			}
			dest, err := url.Parse(raw)
			if err != nil {
				return nil, errMalformedProviderLink
			}
			out.URL = dest
		}
		out.Header.Del("Referer")
	}
	resp, err := t.next.RoundTrip(out)
	if err != nil {
		scrubProviderError(req.Context(), &err, t.key)
	}
	if resp != nil && out != req {
		resp.Request = req
	}
	if resp != nil && resp.Body != nil && t.tokenTarget != "" {
		resp.Body = protectedMediaBody{resp.Body, req.Context(), t.key}
	}
	if err == nil && resp != nil && resp.StatusCode/100 == 3 {
		// The HTTP client parses Location before CheckRedirect. Reject
		// malformed values here before net/http quotes them in errors.
		if err := guardProviderURL("", resp.Header.Get("Location"), false); err != nil {
			if resp.Body != nil {
				resp.Body.Close()
			}
			return nil, errMalformedProviderLink
		}
	}
	if resp != nil && t.key != "" {
		for name, values := range resp.Header {
			for _, v := range values {
				if providerCredentialEcho(t.key, v) {
					delete(resp.Header, name)
					break
				}
			}
		}
		if providerCredentialEcho(t.key, resp.Status) {
			resp.Status = http.StatusText(resp.StatusCode)
		}
	}
	return resp, err
}

func providerMediaClient(client *http.Client, key, tokenTarget string) *http.Client {
	wrapped := *client
	if key != "" {
		previous := wrapped.CheckRedirect
		wrapped.CheckRedirect = func(next *http.Request, via []*http.Request) error {
			next.Header.Del("Referer")
			*next = *next.WithContext(context.WithValue(next.Context(), providerMediaRedirectKey{}, true))
			if providerCredentialEcho(key, next.URL.String()) {
				return http.ErrUseLastResponse
			}
			if previous != nil {
				return previous(next, via)
			}
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			return nil
		}
	}
	next := wrapped.Transport
	if next == nil {
		next = defaultMediaTransport
	}
	wrapped.Transport = providerRedirectTransport{next: next, key: key, tokenTarget: tokenTarget}
	return &wrapped
}

func (e *Engine) doMediaRequest(hc *http.Client, req *http.Request) (*http.Response, error) {
	route, _ := req.Context().Value(providerMediaKey{}).(mediaRoute)
	key, _ := req.Context().Value(providerMediaCredentialKey{}).(string)
	if p, ok := req.Context().Value(torBoxMediaProofKey{}).(Payload); ok {
		key = e.svc.torBoxTokenAccount(p)
		if route.key != config.DebridTorBox || p.URL != req.URL.String() || !e.svc.verifyProviderLink(p, key) {
			return nil, errProviderCredentialEcho
		}
	}
	if err := guardProviderURL(key, req.URL.String(), true); err != nil {
		return nil, err
	}
	client := *hc
	if route.key == config.DebridTorBox {
		atConnection := e.ownedPrimary && (hc == e.hc || hc == e.hcReplay || req.Context().Value(speedDialKey{}) != nil) ||
			e.ownedHedge && (hc == e.hedge || hc == e.hedgeReplay)
		client = *e.torBoxMedia.client(hc, e.now, atConnection, e.noteMediaRequest)
	} else {
		next := hc.Transport
		if next == nil {
			next = defaultMediaTransport
		}
		client.Transport = mediaRequestLogger{next, e}
		if route.key == config.DebridDebrider {
			authenticated, err := debriderMediaClient(&client, req, key)
			if err != nil {
				return nil, err
			}
			client = *authenticated
		}
	}
	var tokenTarget string
	if route.key == config.DebridTorBox {
		tokenTarget, _ = req.Context().Value(torBoxTokenTargetKey{}).(string)
	}
	resp, err := providerMediaClient(&client, key, tokenTarget).Do(req)
	if errors.Is(err, errMalformedProviderLink) {
		return nil, errMalformedProviderLink
	}
	if err != nil {
		err = sanitize(err)
		scrubProviderError(req.Context(), &err, key)
	}
	return resp, err
}

func (e *Engine) torBoxHostPaused(provider, raw string) bool {
	return e.mediaRoute(provider).key == config.DebridTorBox && e.torBoxMedia.paused(raw, e.now())
}

// torBoxViewerPaused reports a host that a viewer may not ask right now. During
// an assumed pause he may from time to time.
func (e *Engine) torBoxViewerPaused(provider, raw string) bool {
	return e.mediaRoute(provider).key == config.DebridTorBox && e.now().Before(e.torBoxMedia.viewerPause(raw))
}

// askPausedTorBox reads the first piece that is missing here while TorBox is
// known to refuse. A Play would start from the disk without asking and end at
// that piece. Told at the start, it can take another copy. A pause that TorBox
// named and that the film outlasts does not keep it from starting.
func (f *remoteFile) askPausedTorBox(ctx context.Context) error {
	p, _ := f.payload()
	if !f.e.torBoxHostPaused(p.Provider, p.URL) {
		return nil
	}
	missing := int64(0)
	for missing < f.nblocks && f.present(missing) {
		missing++
	}
	if missing == f.nblocks {
		return nil
	}
	rate := cmp.Or(f.bitrateFloor.Load(), fastFilm)
	stored := time.Duration(float64(missing*f.e.block) / float64(rate) * float64(time.Second))
	if end := f.e.torBoxMedia.namedEnd(p.URL); !end.IsZero() && end.Sub(f.e.now()) <= max(stored, core.PlayerRefusalWait) {
		return nil
	}
	_, err := f.block(ctx, missing, fetchMetadata, 1, ctx, nil)
	if _, refused := mediaRefusedUntil(err); refused {
		return err
	}
	return nil // any other fault shows where the film is read
}

// fastFilm is counted with, in bytes per second, until a film's speed is known.
const fastFilm = 100e6 / 8

func (e *Engine) torBoxBackground(ctx context.Context, provider string) bool {
	return !gateUrgent(ctx) && e.mediaRoute(provider).key == config.DebridTorBox
}
