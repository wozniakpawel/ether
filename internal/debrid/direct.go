package debrid

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/httpclient"
	"github.com/braedonsaunders/ether/internal/safefetch"
)

// Direct HTTP streams (core.ProtocolHTTP): a link a Stremio addon resolved
// itself, often through the addon owner's own debrid account. Ether needs
// no debrid account for them: the engine reads the link with the same
// block cache, read-ahead and stall handling as a debrid file.
//
// The link is untrusted remote data. Every request goes through a
// safefetch guard: only the owner-configured addon origin (Payload.Origin)
// may be a private address, every other destination and redirect hop must
// be public. The addon's request headers are sent only to its own link's
// origin and dropped on any redirect away from it. The link, its headers
// and the redirect target can carry credentials: they stay in memory and
// in the server's own payload rows, never in logs or errors.

// KindHTTP is the Payload.Kind of a direct HTTP stream.
const KindHTTP = "http"

const (
	// minDirectBytes: an addon answering an uncached torrent with a short
	// "downloading" clip, or an error page, is not the release.
	minDirectBytes = 32 << 20
	probeTimeout   = 20 * time.Second
)

// IsDirect reports a direct HTTP stream payload.
func (p Payload) IsDirect() bool { return p.Kind == KindHTTP }

// redirectedFromAddon reports whether an add-on link can be asked for a new target.
func (p Payload) redirectedFromAddon() bool {
	return p.hasAddonLink() && p.Link != p.URL
}

func (p Payload) hasAddonLink() bool {
	return p.IsDirect() && !p.MediaLink && p.StreamProvider == "" && p.Link != ""
}

// directClients are the guarded clients for direct streams: a primary
// and a hedge pool, like the engine's debrid clients.
type directClients struct {
	once    sync.Once
	guard   *safefetch.Guard
	primary *http.Client
	hedge   *http.Client
	open    *http.Client
}

func (d *directClients) init() {
	d.once.Do(func() {
		g := d.guard
		if g == nil {
			g = &safefetch.Guard{}
		}
		mk := func(acquisition bool) *http.Client {
			base := egress.Client(egress.CapStremio, 0)
			tr := base.Transport.(*http.Transport)
			configureStreamingTransport(tr, nil)
			if acquisition {
				// The request deadline bounds the add-on's preparation.
				// A fresh connection also avoids HTTP retries on stale pooled connections.
				tr.ResponseHeaderTimeout = 0
				tr.DisableKeepAlives = true
			}
			// Xtream VOD shares these guarded stream pools with addon files.
			tr.Proxy = func(req *http.Request) (*url.URL, error) {
				cap := egress.CapStremio
				if p, ok := req.Context().Value(directKey{}).(Payload); ok {
					if p.StreamProvider != "" {
						cap = egress.CapLiveTV
					} else if p.IsPluginProvider() {
						ctx := egress.WithPluginSourceRoute(req.Context(), egress.CapDebrid)
						req = req.WithContext(ctx)
					}
				}
				return egress.ProxyFunc(cap)(req)
			}
			base.CheckRedirect = dropHeadersAcrossOrigins
			return g.Client(base)
		}
		d.primary, d.hedge, d.open = mk(false), mk(false), mk(true)
	})
}

// dropHeadersAcrossOrigins keeps the addon's request headers on redirects
// within its link's origin only; elsewhere only Range and User-Agent go.
func dropHeadersAcrossOrigins(req *http.Request, via []*http.Request) error {
	p, _ := req.Context().Value(directKey{}).(Payload)
	if p.MediaLink && invalidMediaLink(req.URL) {
		return core.ErrSourceUnavailable
	}
	if p.OnDemand && p.Link != "" {
		if link, err := url.Parse(p.Link); err == nil && strings.EqualFold(req.URL.Host, link.Host) && req.URL.Path == link.Path {
			return http.ErrUseLastResponse
		}
	}
	if st, _ := req.Context().Value(directHopStateKey{}).(*directHopState); st != nil {
		if req.URL.Scheme != "https" {
			st.unsafe = true
		} else if proxy, _, perr := egress.Current().Connection(egress.CapStremio, req.URL, false); perr != nil || proxy != "" {
			st.unsafe = true
		}
	}
	if len(via) > 0 && !safefetch.SameOrigin(via[0].URL.String(), req.URL.String()) {
		for k := range req.Header {
			if k != "Range" && k != "User-Agent" {
				req.Header.Del(k)
			}
		}
	}
	return nil
}

type directKey struct{}

type directHopState struct {
	unsafe bool
}

type directHopStateKey struct{}

// withDirect marks a media request as a direct stream request for p.
func withDirect(ctx context.Context, p Payload) context.Context {
	return context.WithValue(ctx, directKey{}, p)
}

// prepareDirect applies a direct payload's policy to a media request:
// the trusted origin and, on the link's own origin, the addon's headers.
func prepareDirect(req *http.Request, p Payload) *http.Request {
	st := &directHopState{unsafe: req.URL.Scheme != "https"}
	ctx := context.WithValue(req.Context(), directHopStateKey{}, st)
	ctx = withMediaOrigin(withDirect(ctx, p), p.Origin, req.URL.String())
	if p.MediaLink {
		ctx = safefetch.WithMediaURLPolicy(ctx)
	}
	req = req.WithContext(ctx)
	if safefetch.SameOrigin(p.Link, req.URL.String()) {
		for k, v := range p.Headers {
			if k != "Range" && k != "Host" {
				req.Header.Set(k, v)
			}
		}
	}
	return req
}

// DirectPayload probes an HTTP stream release and returns its payload:
// a ranged request learns the file's size and final location. Opening a
// Stremio play URL can submit a download. Once preparation starts, poll
// the response's status URL if available and hold this candidate until
// media is ready, playback is cancelled, or its deadline expires.
func (s *Service) DirectPayload(ctx context.Context, rel core.Release) ([]byte, error) {
	return s.directPayload(ctx, rel, false)
}

// MediaLinkPayload uses the same Range engine for owner-managed .strm
// files, including LAN links to existing media.
func (s *Service) MediaLinkPayload(ctx context.Context, rel core.Release) ([]byte, error) {
	return s.directPayload(ctx, rel, true)
}

func invalidMediaLink(u *url.URL) bool {
	return u.User != nil || u.Fragment != "" ||
		strings.Contains("/"+strings.TrimPrefix(path.Clean(u.Path), "/"), "/arr-download/")
}

func (s *Service) directPayload(ctx context.Context, rel core.Release, mediaLink bool) (_ []byte, retErr error) {
	link, err := url.Parse(rel.StreamURL)
	if err != nil || (link.Scheme != "http" && link.Scheme != "https") || link.Host == "" || mediaLink && invalidMediaLink(link) {
		return nil, fmt.Errorf("debrid: %q has no HTTP stream link: %w", rel.Name, core.ErrReleaseRejected)
	}
	if rel.OpensOnDemand() && !onDemandAllowed(ctx, rel) {
		return nil, fmt.Errorf("debrid: add-on stream %q opens only for Play: %w", rel.Name, core.ErrForegroundOnly)
	}
	base := Payload{Key: payloadKey(rel), ReleaseID: rel.ID, Kind: KindHTTP, MediaLink: mediaLink, Link: rel.StreamURL, URL: rel.StreamURL,
		PlainAddonStream: rel.PlainAddonStream, AddonStream: rel.AddonStream, PluginStream: rel.PluginStream, StreamProvider: rel.StreamProvider, Headers: rel.StreamHeaders, Origin: rel.StreamOrigin, DisplayOrigin: rel.PlaybackPluginName, Release: rel.Name, Target: rel.Target}
	if err := s.checkMediaPaused("", base.URL); err != nil {
		return nil, err
	}
	budget := probeTimeout
	pending := false
	if rel.OpensOnDemand() {
		if s.Config().CachedOnly && rel.AddonMarkedUncached() {
			return nil, core.ErrNotCached
		}
		var finish func(bool)
		ctx, finish, err = core.BeginOnDemandOpen(ctx, rel)
		if err != nil {
			return nil, err
		}
		defer func() { finish(retErr != nil && (pending || errors.Is(retErr, core.ErrPreparing))) }()
		// Use the caller's normal validation or playback deadline.
		if end, bounded := ctx.Deadline(); bounded {
			budget = time.Until(end)
		}
	}
	pctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	s.direct.init()
	client := *s.direct.primary
	if rel.OpensOnDemand() {
		client = *s.direct.open
	}
	if link.Scheme != "https" {
		base.DirectRedirectUnsafe = true
	}
	previous := client.CheckRedirect
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if rel.OpensOnDemand() && strings.EqualFold(next.URL.Host, link.Host) && next.URL.Path == link.Path {
			return http.ErrUseLastResponse
		}
		if next.URL.Scheme != "https" {
			base.DirectRedirectUnsafe = true
		} else if proxy, _, perr := egress.Current().Connection(egress.CapStremio, next.URL, false); perr != nil || proxy != "" {
			base.DirectRedirectUnsafe = true
		}
		if err := s.checkMediaPaused("", next.URL.String()); err != nil {
			return err
		}
		return previous(next, via)
	}
	target := link
	var resp *http.Response
	var ctype string
	var size int64
	for {
		if pctx.Err() != nil {
			if rel.OpensOnDemand() && errors.Is(pctx.Err(), context.DeadlineExceeded) {
				return nil, fmt.Errorf("debrid: stream from %s: %w", link.Host, core.ErrPreparing)
			}
			return nil, pctx.Err()
		}
		req, err := http.NewRequestWithContext(pctx, http.MethodGet, target.String(), nil)
		if err != nil {
			return nil, core.ErrReleaseRejected
		}
		req.Header.Set("Range", "bytes=0-0")
		req.Header.Set("User-Agent", httpclient.UserAgent())
		resp, err = s.directRequest(&client, prepareDirect(req, base), base)
		if err != nil {
			if errors.Is(err, ErrRateLimited) || errors.Is(err, core.ErrStreamLimit) {
				return nil, sanitize(err)
			}
			if ctx.Err() != nil && !errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, ctx.Err()
			}
			var timeout net.Error
			if pctx.Err() != nil || errors.As(err, &timeout) && timeout.Timeout() {
				reason := core.ErrPrepareSlow
				if rel.OpensOnDemand() {
					reason = core.ErrPreparing
				}
				return nil, fmt.Errorf("debrid: stream from %s did not answer in time: %w: %w", link.Host, core.ErrSourceUnavailable, reason)
			}
			return nil, fmt.Errorf("debrid: stream from %s: %w: %v", link.Host, core.ErrSourceUnavailable, sanitize(err))
		}
		ctype, _, _ = mime.ParseMediaType(resp.Header.Get("Content-Type"))
		r, validRange := parseContentRange(resp.Header.Get("Content-Range"))
		size = r.total
		short := !mediaLink && size > 0 && (size < minDirectBytes || rel.Size > 0 && size < rel.Size/2)
		text := strings.HasPrefix(ctype, "text/") || strings.Contains(ctype, "json") || strings.Contains(ctype, "xml")
		if rel.OpensOnDemand() && (resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusTooEarly ||
			short || resp.StatusCode == http.StatusOK && resp.ContentLength > 0 && resp.ContentLength < minDirectBytes &&
			(strings.HasPrefix(ctype, "video/") || videoFile(resp.Request.URL.Path)) ||
			text && preparingBody(resp)) {
			pending = true
			next, delay := pendingDirectLocation(resp, link)
			resp.Body.Close()
			if next == nil {
				// A terminal wait clip (or an inline status with no monitor)
				// cannot be polled without resubmitting the acquisition.
				<-pctx.Done()
			} else {
				timer := time.NewTimer(delay)
				select {
				case <-timer.C:
				case <-pctx.Done():
				}
				timer.Stop()
				target = next
			}
			continue
		}
		if err := s.pauseDirectMedia(base.URL, resp); err != nil {
			resp.Body.Close()
			return nil, err
		}
		// A host may return a larger prefix than the single byte requested.
		// It must still start at zero and describe a consistent interval.
		if resp.StatusCode != http.StatusPartialContent || text || size <= 0 || short ||
			!validRange || r.first != 0 || r.last >= size || (resp.ContentLength > 0 && resp.ContentLength-1 != r.last) {
			if pending {
				resp.Body.Close()
				return nil, fmt.Errorf("debrid: stream from %s: %w", link.Host, core.ErrPreparing)
			}
			resp.Body.Close()
			reason := core.ErrSourceUnavailable
			if short || text && (resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent) {
				reason = core.ErrNotCached
			}
			return nil, fmt.Errorf("debrid: stream from %s gave no playable range (HTTP %d): %w", link.Host, resp.StatusCode, reason)
		}
		resp.Body.Close()
		break
	}
	base.Size = size
	if rel.OpensOnDemand() {
		base.OnDemand = true
	}
	base.Path = directFileName(rel.Name, resp, ctype)
	// If the HTTP server supplies no filename, directFileName uses our
	// catalogue-renumbered release label, rather than an IMDb filename.
	if base.Target != nil && base.Target.Season == 0 && base.Path == rel.Name+videoTypes[ctype] {
		target := *base.Target
		target.AddonSpecialEpisode = 0
		base.Target = &target
	}
	if final := resp.Request.URL.String(); final != "" {
		base.URL = final // the addon's redirect target; the link stays in Link
	}
	return base.Encode(), nil
}

func (s *Service) refreshAddonStream(ctx context.Context, p Payload, force bool) (Payload, error) {
	// Older payloads may only know the stable add-on redirect endpoint.
	rel := core.Release{Name: p.Release, StreamURL: p.Link, StreamOrigin: p.Origin,
		PlainAddonStream: p.PlainAddonStream, StreamHeaders: p.Headers, StreamOnDemand: p.OnDemand, PluginStream: p.PluginStream, Size: p.Size}
	canReselect := p.AddonStream != nil && p.AddonStream.IndexerID != "" && s.opts.RefreshAddonStream != nil
	if force && p.redirectedFromAddon() {
		// The redirect target expired, so ask the saved link for a new target.
		out, err := s.probeAddonStream(ctx, p, rel)
		if err == nil || !canReselect || ctx.Err() != nil || errors.Is(err, core.ErrPreparing) {
			return out, err
		}
	}
	if canReselect {
		var err error
		rel, err = s.opts.RefreshAddonStream(ctx, *p.AddonStream)
		if err != nil {
			return p, err
		}
	} else if !force && p.Link == p.URL {
		return p, core.ErrSourceUnavailable
	}
	return s.probeAddonStream(ctx, p, rel)
}

func (s *Service) probeAddonStream(ctx context.Context, p Payload, rel core.Release) (Payload, error) {
	rel.ID, rel.Protocol, rel.Target = p.ReleaseID, core.ProtocolHTTP, p.Target
	if s.Config().CachedOnly && rel.AddonMarkedUncached() {
		return p, core.ErrNotCached
	}
	raw, err := s.DirectPayload(ctx, rel)
	if err != nil {
		return p, err
	}
	next, err := DecodePayload(raw)
	if err != nil {
		return p, err
	}
	if next.Size != p.Size {
		return p, fmt.Errorf("the add-on returned a different file size: %w", core.ErrSourceUnavailable)
	}
	p.URL, p.Link, p.Headers, p.Origin = next.URL, next.Link, next.Headers, next.Origin
	p.OnDemand, p.PlainAddonStream = next.OnDemand, next.PlainAddonStream
	p.DirectRedirectUnsafe, p.directUnresolved = next.DirectRedirectUnsafe, false
	return p, nil
}

func preparingBody(resp *http.Response) bool {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	msg := strings.ToLower(string(body))
	for _, marker := range []string{"preparing", "downloading", "processing", "not ready", "please wait", `"queued"`} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

// pendingDirectLocation follows an explicit monitor, or a separate wait
// endpoint. Static clips have no status to poll.
func pendingDirectLocation(resp *http.Response, original *url.URL) (*url.URL, time.Duration) {
	next := resp.Request.URL
	if loc, err := resp.Location(); err == nil {
		next = loc
	} else if videoFile(next.Path) {
		return nil, 0
	}
	if strings.EqualFold(next.Host, original.Host) && next.Path == original.Path {
		return nil, 0
	}
	delay := time.Second
	if v := resp.Header.Get("Retry-After"); v != "" {
		if seconds, err := strconv.Atoi(v); err == nil && seconds > 0 {
			delay = time.Duration(min(seconds, 3600)) * time.Second
		} else if when, err := http.ParseTime(v); err == nil {
			delay = max(delay, time.Until(when))
		}
	}
	return next, delay
}

var videoTypes = map[string]string{
	"video/x-matroska": ".mkv", "video/matroska": ".mkv", "video/mp4": ".mp4", "video/webm": ".webm",
	"video/mp2t": ".ts", "video/x-msvideo": ".avi", "video/quicktime": ".mov",
}

// directFileName names the file so its container can be recognised: the
// served file name (Content-Disposition, then the final URL's base name)
// when it is a video file, else the release name with the extension its
// content type implies.
func directFileName(name string, resp *http.Response, ctype string) string {
	if _, params, err := mime.ParseMediaType(resp.Header.Get("Content-Disposition")); err == nil {
		if fn := path.Base(strings.ReplaceAll(params["filename"], "\\", "/")); videoFile(fn) {
			return fn
		}
	}
	if fn, err := url.PathUnescape(path.Base(resp.Request.URL.Path)); err == nil && videoFile(fn) {
		return fn
	}
	return name + videoTypes[ctype]
}

func videoFile(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".mkv", ".mp4", ".m4v", ".webm", ".ts", ".m2ts", ".avi", ".mov":
		return true
	}
	return false
}

// directMediaError keeps a direct stream's failures from marking the
// release bad: an addon link that changes size or keeps failing may be a
// placeholder for a file the addon is still fetching, or an addon outage.
func directMediaError(p Payload, err error) error {
	if p.IsDirect() && (errors.Is(err, core.ErrArticleCorrupt) || errors.Is(err, core.ErrArticleMissing)) {
		return fmt.Errorf("debrid: addon stream %s is not serving the file now: %w", p.Name(), core.ErrSourceUnavailable)
	}
	return err
}

// directRequest holds the shared provider slot through the response body.
func (s *Service) directRequest(hc *http.Client, req *http.Request, p Payload) (*http.Response, error) {
	if p.PluginStream && s.opts.IsIndexerHost != nil {
		check := func(u *url.URL) error {
			if s.opts.IsIndexerHost(u.Hostname(), safefetch.URLPort(u)) {
				return fmt.Errorf("plugin streams must use the indexer host API (nzb_request): %w", core.ErrReleaseRejected)
			}
			return nil
		}
		if err := check(req.URL); err != nil {
			return nil, err
		}
		client := *hc
		previous := hc.CheckRedirect
		client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
			if err := check(next.URL); err != nil {
				return err
			}
			if previous != nil {
				return previous(next, via)
			}
			if len(via) >= 10 {
				return errors.New("debrid: stopped after 10 redirects")
			}
			return nil
		}
		hc = &client
	}
	release := func() {}
	if p.StreamProvider != "" {
		if s.opts.OpenPlacedProvider != nil {
			if resp, placed, err := s.opts.OpenPlacedProvider(req, p.StreamProvider); placed {
				return resp, err
			}
		}
		if s.opts.AcquireStreamProvider == nil {
			return nil, core.ErrSourceUnavailable
		}
		ctx, cancel := context.WithCancel(req.Context())
		req = req.WithContext(core.WithProviderLeaseCancel(ctx, cancel))
		slot, err := s.opts.AcquireStreamProvider(req.Context(), p.StreamProvider)
		if err != nil {
			cancel()
			return nil, err
		}
		release = func() { slot(); cancel() }
	}
	resp, err := hc.Do(req)
	if err != nil {
		release()
		return nil, err
	}
	resp.Body = &providerBody{ReadCloser: resp.Body, release: release}
	return resp, nil
}

type providerBody struct {
	io.ReadCloser
	release func()
	once    sync.Once
}

func (b *providerBody) Close() error { err := b.ReadCloser.Close(); b.once.Do(b.release); return err }
