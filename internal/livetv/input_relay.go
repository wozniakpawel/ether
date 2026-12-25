package livetv

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"hash"
	"io"
	"log"
	"log/slog"
	"math"
	"mime"
	"net"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// The input relay hands ffmpeg and ffprobe a loopback URL for a session's
// selected input instead of the provider URL and headers. Those would
// otherwise sit on the tools' argv, which every local user can read through
// ps, and in their logs.
//
// Each tune attempt gets one grant: an unguessable token bound to that
// stream source. A grant serves the source URL itself and only the
// resources named by the HLS playlists and DASH manifests it served; it is
// not a proxy for anything else. Provider headers go only to the source's
// own origin; explicitly declared channel identity/referrer may follow media.
const (
	relayPathPrefix    = "/livetv/input/"
	relayManifestLimit = 4 << 20
	relayResourceLimit = 8192
	relayGrantLimit    = 1024
	relayConcurrency   = 8
)

// relayIOTimeout matches the -rw_timeout ffmpeg applies to HTTP inputs: the
// longest wait for response headers or for one upstream read.
var relayIOTimeout = 30 * time.Second

var (
	errRelayUnsupported = errors.New("livetv input relay: unsupported manifest")
	relayExt            = regexp.MustCompile(`^\.[a-z0-9]{1,8}$`)
)

type inputRelay struct {
	taps       tapRegistry // shared provider connections (upstream_tap.go)
	mu         sync.Mutex
	host       string // 127.0.0.1:port; "" until first use
	grants     map[[sha256.Size]byte]*inputGrant
	bySess     map[*session]*inputGrant
	copyInputs map[copyInputKey]*sharedCopyInput
	// health mirrors bySess for inputHealth, which must never wait on mu:
	// grant changes hold it across a synchronous provider close.
	health sync.Map // *session -> *inputGrant
}

// cachedManifest holds the bytes of a manifest fetched during input sniff so
// subsequent readers (ffprobe, passthrough open, or ffmpeg relay failover) can
// consume it without issuing a second GET against single-use token master URLs.
type cachedManifest struct {
	raw      string
	body     []byte
	base     *url.URL
	hls      bool
	isMaster bool
}

type inputGrant struct {
	policy              streamURLPolicy
	finite              bool
	copyInput           *sharedCopyInput
	copyInputGeneration uint64
	copyObjectFallback  sync.Once
	variantCaps         core.ClientCaps // immutable input quality ceilings
	variantLogged       sync.Once
	networkDenialLogged sync.Once

	login        *loginLease
	releaseSlot  func()
	inputRef     providerInputRef
	provider     servingProvider
	log          *slog.Logger // immutable, credential-free session correlation
	token        string
	origin       string      // the only origin that receives authentication
	headers      http.Header // provider headers; immutable
	mediaHeaders http.Header // explicit per-channel playback headers; immutable
	ctx          context.Context
	cancel       context.CancelFunc
	slots        chan struct{}
	source       string // the capped provider account behind this input; "" none
	// reserve is how far behind the live edge this input's reader plays
	// (stabilityReserve for a Steady input, else zero); immutable.
	reserve time.Duration
	lead    time.Duration // extra join depth for a start window (grantSteadyInputLead); immutable
	steady  bool          // feeds a real-time consumer (grantSteadyInput); immutable
	// splitPrograms ends each reader's playlist at the provider's next
	// discontinuity, so one ffmpeg run never crosses a program change
	// (an owned relay producer; see hlsMedia.programCut).
	splitPrograms  atomic.Bool
	ownedRelay     atomic.Bool
	renewalBacklog atomic.Bool
	copyFallback   atomic.Pointer[relayCopyInput]
	refreshable    bool
	streamRenewAt  time.Time
	streamDenied   atomic.Bool
	// histChannel/histSrc name the source in its history (the session's
	// original source entry, not the resolved URL); immutable.
	histChannel string
	histSrc     StreamSource
	admitting   atomic.Bool // cold admission tries another input after one refusal
	paced       atomic.Bool // initial provider tune-gap slot booked once per grant
	reported    atomic.Bool // the grant's session has been counted in history
	service     *Service
	direct      *directStreamState // shared reuse/re-resolve state for direct live streams

	mu               sync.Mutex
	directGen        uint64
	tap              *upstreamTap    // the shared connection the root input reads through
	manifest         *cachedManifest // cached root manifest (master kept for grant lifetime; media consumed once)
	hls              *hlsInput       // provider playlist state when the root input is HLS
	watchers         map[*func(UpstreamEvent)]struct{}
	stalledAt        time.Time                  // guarded by mu; tracks stall onset for downtimeMs
	snap             atomic.Pointer[healthSnap] // published health; see inputHealth
	resources        map[string]*relayResource
	byKey            map[string]string
	order            []string
	next             int
	upstreamFailures int
	upstreamPending  int
	upstreamRetryAt  time.Time
}

func (g *inputGrant) needsStreamRenewal(now time.Time) bool {
	return g != nil && g.refreshable &&
		(g.streamDenied.Load() || !g.streamRenewAt.IsZero() && !now.Before(g.streamRenewAt))
}

func streamAccessExpired(status int) bool {
	return status == http.StatusUnauthorized || isExpiredStatus(status)
}

// relayResource is an exact upstream URL, or a DASH SegmentTemplate whose
// identifiers are filled from the request path.
type relayResource struct {
	key   string // registration key, for eviction
	name  string
	url   string
	vars  []mpdVar
	scope *mpdScope
}

func relayOrigin(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	return u.Scheme + "://" + strings.ToLower(u.Hostname()) + ":" + port
}

func relayName(stem, p string) string {
	if ext := strings.ToLower(path.Ext(p)); relayExt.MatchString(ext) {
		return stem + ext
	}
	return stem
}

// relaySegmentExt are the media extensions a provider may carry in a query
// value (a redirect target) for an extensionless segment URL.
var relaySegmentExt = map[string]bool{".ts": true, ".m4s": true, ".mp4": true, ".m4a": true, ".m4v": true, ".aac": true, ".ac3": true, ".ec3": true, ".mp3": true, ".vtt": true, ".webvtt": true, ".cmfv": true, ".cmfa": true, ".m3u8": true}

// relayMediaName names a resource a playlist refers to. ffmpeg refuses an HLS
// segment whose URL has no media extension (allowed_segment_extensions), and
// FAST providers (Amagi, ad-insertion beacons) name segments without one, so
// such a resource takes the extension its URL carries elsewhere (a
// redirect_url query value), else ".ts". ffmpeg still probes the bytes.
func relayMediaName(u *url.URL) string {
	if ext := strings.ToLower(path.Ext(u.Path)); relayExt.MatchString(ext) {
		return "media" + ext
	}
	for _, vals := range u.Query() {
		for _, v := range vals {
			if inner, err := url.Parse(v); err == nil && inner.Host != "" {
				if ext := strings.ToLower(path.Ext(inner.Path)); relaySegmentExt[ext] {
					return "media" + ext
				}
			}
		}
	}
	return "media.ts"
}

func tokenKey(token string) [sha256.Size]byte { return sha256.Sum256([]byte(token)) }

// grantInput replaces the session's grant with one for src. The token is
// the only credential; it reaches ffmpeg as a path component.
func (s *Service) grantInput(ss *session, src StreamSource, headers http.Header) error {
	return s.grantInputFor(ss, src, headers, false, 0)
}

// grantSteadyInput is grantInput for a consumer that reads its input at
// real time: Steady's frame clock, or an owned relay whose timeline paces
// its output. A reader started behind the live edge then stays there, and
// that distance is the channel's stability reserve. A consumer that reads
// as fast as bytes arrive (an unpaced relay) would only turn a reserve into
// a burst of segments; it uses grantInput.
func (s *Service) grantSteadyInput(ss *session, src StreamSource, headers http.Header) error {
	return s.grantInputFor(ss, src, headers, true, 0)
}

// grantSteadyInputLead is grantSteadyInput for a consumer that publishes a
// start window ahead of real time as soon as it starts (an owned relay's
// first segments): its reader joins lead deeper than the reserve, so the
// reserve is still whole once that window is out. No lead is added when the
// channel's preset holds no reserve (Fastest).
func (s *Service) grantSteadyInputLead(ss *session, src StreamSource, headers http.Header, lead time.Duration) error {
	return s.grantInputFor(ss, src, headers, true, max(lead, 0))
}

func (s *Service) grantInputFor(ss *session, src StreamSource, headers http.Header, steady bool, lead time.Duration) error {
	ctx := ss.ctx
	if ctx == nil {
		ctx = s.serviceContext()
	}
	return s.grantInputForContext(ctx, ss, src, headers, steady, lead)
}

func (s *Service) grantInputForContext(ctx context.Context, ss *session, src StreamSource, headers http.Header, steady bool, lead time.Duration) error {
	c := ss.info.Channel
	source := providerSourceID(c, src)
	entry, err := s.sourceEntry(ctx, source)
	if err != nil {
		return err
	}
	leaseKey := src.URL
	if ss.archiveInput {
		// The archive was built for the primary account and opens a distinct
		// connection even when another viewer requests the same time range.
		leaseKey = "vod:archive:" + randomID()
	}
	inputKey := providerInputKey(leaseKey, headers, src.Headers)
	release, err := s.acquireProviderInput(ctx, source, inputKey, entry.limit)
	if err != nil {
		return err
	}
	accepted := false
	defer func() {
		if !accepted && release != nil {
			release()
		}
	}()
	lease, err := s.leaseLoginFor(ctx, entry, source, leaseKey, headers, inputKey)
	if err != nil {
		return err
	}
	defer func() {
		if !accepted {
			s.releaseLogin(lease)
		}
	}()
	if lease != nil && !ss.archiveInput {
		src.URL = lease.raw
		headers = lease.headers
	}
	ss.mu.Lock()
	direct := ss.direct
	ephemeral := ss.ephemeral
	ss.mu.Unlock()
	var directGen uint64
	manifest := ss.sniffedManifestFor(src.URL)
	if direct != nil {
		dURL, dRawHdrs, dHdrs, dCM, dGen, _, _ := direct.current()
		if dURL != "" && (dURL == src.URL || ephemeral) {
			src.URL = dURL
			src.Headers = dRawHdrs
			headers = dHdrs
			manifest = dCM
			directGen = dGen
		}
	} else if manifest == nil {
		s.inputRelay.mu.Lock()
		old := s.inputRelay.bySess[ss]
		s.inputRelay.mu.Unlock()
		if old != nil {
			if cm := old.peekManifest(src.URL); cm != nil && cm.isMaster {
				manifest = cm
			}
		}
	}
	u, err := url.Parse(src.URL)
	if err != nil || !validHTTP(src.URL) {
		return core.ErrNotAvailable
	}
	policy, err := s.streamPolicy(ctx, c, src)
	if err != nil {
		return err
	}
	if _, _, err := policy.authorizeURL(ctx, u); err != nil {
		return err
	}
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return err
	}
	var reserve time.Duration
	if steady {
		reserve = s.stabilityReserve(c)
	}
	if reserve == 0 {
		lead = 0
	}
	grantCtx, cancel := context.WithCancel(s.serviceContext())
	histSrc := src
	if ss.inputSource.ID != "" {
		histSrc = ss.inputSource
	}
	g := &inputGrant{policy: policy, finite: ss.archiveInput, variantCaps: core.ClientCaps{MaxHeight: ss.caps.MaxHeight, MaxBitrateKbps: ss.caps.MaxBitrateKbps}, login: lease, provider: providerForInput(entry, src, lease), reserve: reserve, lead: lead, steady: steady, service: s, direct: direct, directGen: directGen, histChannel: c.ID, histSrc: histSrc,
		log:   s.sessionLog(ss).With("input", src.ID),
		token: base64.RawURLEncoding.EncodeToString(b[:]), origin: relayOrigin(u), headers: headers.Clone(), mediaHeaders: redirectMediaHeaders(src.Headers),
		ctx: grantCtx, cancel: cancel, releaseSlot: release, inputRef: providerInputRef{source, inputKey}, slots: make(chan struct{}, relayConcurrency), source: source,
		manifest: manifest, refreshable: src.streamOpenURL != "", streamRenewAt: src.streamRenewAt,
		resources: map[string]*relayResource{"0": {name: relayName("stream", u.Path), url: src.URL}},
		byKey:     map[string]string{},
	}
	r := &s.inputRelay
	r.mu.Lock()
	var old *inputGrant
	defer func() {
		r.mu.Unlock()
		r.releaseGrant(old)
	}()
	if err := ss.live(ctx); err != nil {
		cancel()
		return err
	}
	if old = r.bySess[ss]; old != nil {
		r.dropLocked(ss, old)
	}
	if err := s.startRelayLocked(); err != nil {
		cancel()
		return err
	}
	if len(r.grants) >= relayGrantLimit {
		cancel()
		return core.ErrNotAvailable
	}
	if lease != nil {
		s.loginPool.mu.Lock()
		if lease.lost.Load() {
			s.loginPool.mu.Unlock()
			cancel()
			return ErrProviderBusy
		}
		lease.grants[g] = struct{}{}
		s.loginPool.mu.Unlock()
	}
	if ss.copyFirst && !g.finite {
		r.acquireCopyInputLocked(g, ss, src.ID, src.URL)
	}
	accepted = true
	r.grants[tokenKey(g.token)] = g
	r.bySess[ss] = g
	r.health.Store(ss, g)
	return nil
}

// transferInput re-keys a grant created for a staged session copy to the
// real session once the staged tune is published. The token (and therefore
// the URL ffmpeg/ffprobe already received) is unchanged. The caller
// releases the displaced grant after dropping any session lock.
func (s *Service) transferInput(from, to *session) *inputGrant {
	r := &s.inputRelay
	r.mu.Lock()
	g := r.bySess[from]
	if g == nil || from == to {
		r.mu.Unlock()
		return nil
	}
	delete(r.bySess, from)
	old := r.bySess[to]
	if old != nil && old != g {
		r.dropLocked(to, old)
	}
	r.bySess[to] = g
	r.health.Delete(from)
	r.health.Store(to, g)
	r.mu.Unlock()
	if old == g {
		return nil
	}
	return old
}

// revokeInput ends the session's grant and any relay request using it.
func (s *Service) revokeInput(ss *session) {
	r := &s.inputRelay
	r.mu.Lock()
	g := r.bySess[ss]
	if g != nil {
		r.dropLocked(ss, g)
	}
	r.mu.Unlock()
	r.releaseGrant(g)
}

// markInputPaced records that ss shares a tune open whose provider gap has
// already been booked (for example, Steady's companion probe grant).
func (s *Service) markInputPaced(ss *session) {
	s.inputRelay.mu.Lock()
	g := s.inputRelay.bySess[ss]
	s.inputRelay.mu.Unlock()
	if g != nil {
		g.paced.Store(true)
	}
}

// paceSessionInput waits out the provider's minimum inter-tune gap before a
// tune starts its probe timer, so provider pacing never consumes the tune's
// own probe or stream-start budget. Joining an already-open tap does not book
// a new provider stream.
func (s *Service) paceSessionInput(ctx context.Context, ss *session) (time.Duration, error) {
	r := &s.inputRelay
	r.mu.Lock()
	g := r.bySess[ss]
	r.mu.Unlock()
	if g == nil || g.ctx.Err() != nil {
		return 0, core.ErrNotAvailable
	}
	if g.source == "" || g.paced.Load() {
		return 0, nil
	}
	if g.copyInput != nil {
		return g.copyInput.pace(ctx, g, func() (time.Duration, error) {
			return s.paceNewSessionInput(ctx, g)
		})
	}
	return s.paceNewSessionInput(ctx, g)
}

func (s *Service) paceNewSessionInput(ctx context.Context, g *inputGrant) (time.Duration, error) {
	r := &s.inputRelay
	g.mu.Lock()
	raw := g.resources["0"].url
	headers := g.headers.Clone()
	mediaHeaders := g.mediaHeaders.Clone()
	g.mu.Unlock()
	source, limit := s.tapSource(ctx, g)
	tapLimit := limit
	if g.releaseSlot != nil {
		tapLimit = 0
	}
	joined, err := r.taps.canJoinOrOpen(g.rootTapKey(raw, headers, mediaHeaders), source, tapLimit)
	if err != nil {
		return 0, err
	}
	if joined || g.copyInput != nil && g.copyInput.rootManifest(raw) != nil {
		g.paced.Store(true)
		return 0, nil
	}
	wait, err := s.paceGrant(ctx, g)
	now := time.Now()
	if err == nil && !g.finite && r.taps.providerReleaseAt(source, limit, now).After(now) {
		// Like the tune gap, an existing cooldown belongs to provider
		// admission. Keep it outside the candidate's probe window.
		err = r.taps.waitForProviderRelease(ctx, source, limit)
		wait += time.Since(now)
	}
	return wait, err
}

// paceGrant books and waits the provider's tune gap at most once for g.
// Subsequent HLS manifest reloads on the same grant reuse that initial open
// instead of pacing the stream against itself.
func (s *Service) paceGrant(ctx context.Context, g *inputGrant) (time.Duration, error) {
	if g == nil || g.source == "" || !g.paced.CompareAndSwap(false, true) {
		return 0, nil
	}
	e, _ := s.sourceEntry(ctx, g.source)
	wait, err := s.inputRelay.taps.reserveOpen(g.source, e.gap, e.perHour, time.Now())
	if err != nil || wait <= 0 {
		return 0, err
	}
	if g.log != nil {
		g.log.Info("live provider tune gap", "wait", wait)
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return wait, nil
	case <-ctx.Done():
		return 0, context.Cause(ctx)
	case <-g.ctx.Done():
		return 0, context.Cause(g.ctx)
	}
}

func (r *inputRelay) dropLocked(ss *session, g *inputGrant) {
	r.health.CompareAndDelete(ss, g)
	g.cancel()
	delete(r.grants, tokenKey(g.token))
	delete(r.bySess, ss)
}

func (r *inputRelay) releaseGrant(g *inputGrant) {
	if g == nil {
		return
	}
	if h := g.hlsIfAny(); h != nil {
		h.flushEvidence()
	}
	// Synchronous: a retune that follows finds the old connection closed.
	r.taps.release(g)
	if g.login != nil {
		g.service.loginPool.mu.Lock()
		delete(g.login.grants, g)
		g.service.loginPool.mu.Unlock()
		g.service.releaseLogin(g.login)
	}
	if g.releaseSlot != nil {
		g.releaseSlot()
	}
	if g.copyInput != nil {
		r.releaseCopyInput(g.copyInput)
	}
}

// prepareLiveOutputInput is used on demand by direct DASH and HTTP output.
// A passthrough viewer keeps no probe grant once its shared producer has
// started. Keep a new grant only if this output actually starts.
func (s *Service) prepareLiveOutputInput(ctx context.Context, ss *session) (bool, error) {
	if _, err := s.relayInput(ss); err == nil {
		return false, nil
	}
	ss.mu.Lock()
	c, src, headers := ss.info.Channel, ss.inputSource, ss.inputHeaders
	serving := ss.servingProviderLocked()
	ss.mu.Unlock()
	if err := ss.live(ctx); err != nil {
		return false, err
	}
	if serving != nil && serving.active.sourceID != src.ID {
		for _, candidate := range c.StreamSources {
			if candidate.ID == serving.active.sourceID {
				raw, resolveHeaders, err := s.resolveStreamSource(ctx, c, &candidate)
				if err != nil {
					return false, err
				}
				src, headers = candidate, resolveHeaders
				src.URL = raw
				break
			}
		}
	}
	err := s.withProviderCapacity(ctx, c, src, func(admitCtx context.Context) error {
		return s.grantInputForContext(admitCtx, ss, src, headers, true, s.latencyPolicy().TargetLatency())
	})
	return err == nil, err
}

// relayInput is the URL ffmpeg and ffprobe read the session's input from.
func (s *Service) relayInput(ss *session) (string, error) {
	r := &s.inputRelay
	r.mu.Lock()
	defer r.mu.Unlock()
	if ss != nil {
		if owner := ss.sharedInput.Load(); owner != nil {
			ss = owner
		}
	}
	g := r.bySess[ss]
	if g == nil || g.ctx.Err() != nil {
		return "", core.ErrNotAvailable
	}
	return "http://" + r.host + relayPathPrefix + g.token + "/0/" + g.resources["0"].name, nil
}

func (s *Service) startRelayLocked() error {
	r := &s.inputRelay
	if s.serviceContext().Err() != nil {
		return core.ErrNotAvailable
	}
	if r.host != "" {
		return nil
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("livetv input relay: %w", err)
	}
	srv := &http.Server{
		Handler:           http.HandlerFunc(s.serveInputRelay),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    16 << 10,
		// net/http's own messages can quote request paths, which hold tokens.
		ErrorLog: log.New(io.Discard, "", 0),
	}
	r.host = ln.Addr().String()
	r.grants, r.bySess = map[[sha256.Size]byte]*inputGrant{}, map[*session]*inputGrant{}
	go srv.Serve(ln)
	go func() {
		<-s.serviceContext().Done()
		srv.Close()
	}()
	return nil
}

func (g *inputGrant) requestScope() (origin string, headers, mediaHeaders http.Header) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.origin, g.headers.Clone(), g.mediaHeaders.Clone()
}

func (g *inputGrant) rootURL() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if res := g.resources["0"]; res != nil {
		return res.url
	}
	return ""
}

// syncDirect aligns this grant with the latest resolved direct-stream URL and
// headers. Replacing resource "0" with a fresh struct keeps lookupResource
// lock-free on the resource value while preserving the loopback path name so
// existing ffmpeg/client URLs stay valid across a re-resolve.
func (g *inputGrant) syncDirect() (raw string, cm *cachedManifest, gen uint64, invalidated bool, expStatus int) {
	g.mu.Lock()
	direct := g.direct
	if res := g.resources["0"]; res != nil {
		raw = res.url
	}
	cm = g.manifest
	gen = g.directGen
	if direct == nil {
		g.mu.Unlock()
		return raw, cm, gen, false, 0
	}
	g.mu.Unlock()

	dURL, dRawHdrs, dHdrs, dCM, dGen, dInvalid, dStatus := direct.current()
	g.mu.Lock()
	defer g.mu.Unlock()
	if dGen > g.directGen && dURL != "" {
		if u, err := url.Parse(dURL); err == nil && validHTTP(dURL) {
			name := relayName("stream", u.Path)
			if old := g.resources["0"]; old != nil {
				name = old.name
			}
			g.resources["0"] = &relayResource{name: name, url: dURL}
			g.origin = relayOrigin(u)
			g.headers = dHdrs.Clone()
			g.mediaHeaders = redirectMediaHeaders(dRawHdrs)
			g.directGen = dGen
			g.manifest = dCM
			g.upstreamFailures = 0
			g.upstreamRetryAt = time.Time{}
		}
	} else if dInvalid {
		g.manifest = nil
	} else if g.manifest == nil && dCM != nil {
		if res := g.resources["0"]; res != nil && dCM.raw == res.url {
			g.manifest = dCM
		}
	}
	if res := g.resources["0"]; res != nil {
		raw = res.url
	}
	return raw, g.manifest, g.directGen, dInvalid, dStatus
}

// refreshDirect asks the direct-stream resolver for a fresh URL after expiry
// and syncs this grant to it.
func (g *inputGrant) refreshDirect(ctx context.Context, failedGen uint64) (string, error) {
	if g.direct == nil {
		return g.rootURL(), providerResponseError(http.StatusForbidden)
	}
	if _, _, _, _, err := g.direct.refresh(ctx, failedGen); err != nil {
		return g.rootURL(), err
	}
	raw, _, _, _, _ := g.syncDirect()
	return raw, nil
}

// noteExpiredManifest drops any cached master manifest on this grant and marks
// its direct-stream state as expired so the next root open re-resolves instead
// of reusing stale variant URLs or re-fetching a dead single-use master.
func (g *inputGrant) noteExpiredManifest(status int) {
	if g == nil || !isExpiredStatus(status) {
		return
	}
	g.mu.Lock()
	g.manifest = nil
	gen := g.directGen
	direct := g.direct
	g.mu.Unlock()
	if direct != nil {
		direct.invalidate(gen, status)
	}
}

// relayURL registers an exact upstream URL with the grant.
func (g *inputGrant) relayURL(host, raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		u = &url.URL{}
	}
	return g.register(host, "e\x00"+raw, &relayResource{name: relayMediaName(u), url: raw})
}

func (g *inputGrant) register(host, key string, res *relayResource) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	id, ok := g.byKey[key]
	if !ok {
		g.next++
		id = fmt.Sprintf("%x", g.next)
		g.byKey[key] = id
		g.order = append(g.order, id)
		// Live manifests keep naming new segments; forget the oldest.
		for len(g.order) > relayResourceLimit {
			old := g.order[0]
			g.order = g.order[1:]
			delete(g.byKey, g.resources[old].key)
			delete(g.resources, old)
		}
	}
	res.key = key
	g.resources[id] = res
	tail := res.name
	if len(res.vars) > 0 {
		parts := make([]string, 0, len(res.vars)+1)
		for _, v := range res.vars {
			parts = append(parts, "$"+v.raw+"$")
		}
		tail = strings.Join(append(parts, res.name), "/")
	}
	return "http://" + host + relayPathPrefix + g.token + "/" + id + "/" + tail
}

// lookup maps a request path to its grant and upstream URL. root reports
// the grant's own input (resource 0) rather than a manifest's resource.
func (r *inputRelay) lookup(p string) (g *inputGrant, raw string, root, ok bool) {
	g, raw, ok = r.lookupResource(p)
	if ok {
		parts := strings.SplitN(strings.TrimPrefix(p, relayPathPrefix), "/", 3)
		root = len(parts) == 3 && parts[1] == "0"
	}
	return g, raw, root, ok
}

func (r *inputRelay) lookupResource(p string) (*inputGrant, string, bool) {
	parts := strings.Split(strings.TrimPrefix(p, relayPathPrefix), "/")
	if !strings.HasPrefix(p, relayPathPrefix) || len(parts) < 3 {
		return nil, "", false
	}
	r.mu.Lock()
	g := r.grants[tokenKey(parts[0])]
	r.mu.Unlock()
	if g == nil || g.ctx.Err() != nil {
		return nil, "", false
	}
	g.mu.Lock()
	res := g.resources[parts[1]]
	g.mu.Unlock()
	tail := parts[2:]
	if res == nil || len(tail) != len(res.vars)+1 || tail[len(tail)-1] != res.name {
		return nil, "", false
	}
	if len(res.vars) == 0 {
		return g, res.url, true
	}
	raw, ok := res.fill(tail[:len(tail)-1])
	return g, raw, ok
}

func (s *Service) serveInputRelay(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	ip := net.ParseIP(host)
	s.inputRelay.mu.Lock()
	want := s.inputRelay.host
	s.inputRelay.mu.Unlock()
	if ip == nil || !ip.IsLoopback() || r.Host != want {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if token, name, ok := strings.Cut(strings.TrimPrefix(r.URL.EscapedPath(), relayPathPrefix), "/copy-fallback/"); ok && strings.HasPrefix(r.URL.EscapedPath(), relayPathPrefix) {
		s.inputRelay.mu.Lock()
		grant := s.inputRelay.grants[tokenKey(token)]
		s.inputRelay.mu.Unlock()
		if grant != nil && grant.ctx.Err() == nil {
			if input := grant.copyFallback.Load(); input != nil {
				input.serve(w, r, name)
				return
			}
		}
		http.NotFound(w, r)
		return
	}
	g, raw, root, ok := s.inputRelay.lookup(r.URL.EscapedPath())
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if h := g.hlsIfAny(); h != nil {
		if s.serveEndedRelayManifest(w, g, h, raw) {
			return
		}
		if g.refreshable && g.ownedRelay.Load() {
			done, ok := h.trackRenewalRead(raw)
			if !ok {
				http.Error(w, "input rendition ended", http.StatusGone)
				return
			}
			if done != nil {
				defer done()
			}
		}
	}
	// The input itself is read through its shared provider connection.
	if root && s.serveTapped(w, r, g, raw) {
		return
	}
	// A Steady grant's segments may already be in memory.
	if !root && s.servePrefetched(w, r, g, raw) {
		return
	}
	// Separate video/audio playlists of a demuxed HLS master align their
	// starting windows on open before ffmpeg begins demuxing.
	if !root && !g.finite && s.serveAlignedDemuxedPlaylist(w, r, g, raw) {
		return
	}
	select {
	case g.slots <- struct{}{}:
		defer func() { <-g.slots }()
	default:
		http.Error(w, "busy", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(g.ctx, cancel)()
	segment := false
	if h := g.hlsIfAny(); h != nil {
		segment = h.isSegment(raw)
	}
	res, err := s.relayFetchAs(ctx, cancel, g, raw, r, segment)
	if !segment {
		// A reload already in flight when a renewal seals this rendition
		// must still see EOF, even if the old token has just expired.
		if h := g.hlsIfAny(); h != nil {
			if s.serveEndedRelayManifest(w, g, h, raw) {
				if res != nil {
					res.Body.Close()
				}
				return
			}
		}
	}
	if err == nil && res.StatusCode >= 400 || err != nil && r.Context().Err() == nil {
		if err == nil && ((!segment && isExpiredStatus(res.StatusCode)) || (segment && res.StatusCode == http.StatusForbidden)) {
			g.noteExpiredManifest(res.StatusCode)
		}
		if h := g.hlsIfAny(); h != nil {
			h.deliver(h.failedFetch(raw))
			if segment {
				h.segmentFailed()
			}
		}
	}
	if err != nil {
		code := http.StatusBadGateway
		if errors.Is(err, context.DeadlineExceeded) {
			code = http.StatusGatewayTimeout
		}
		http.Error(w, "upstream unavailable", code)
		return
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusPartialContent {
		code := res.StatusCode
		if code < 400 || code > 599 {
			code = http.StatusBadGateway
		}
		http.Error(w, "upstream unavailable", code)
		return
	}
	idle := time.AfterFunc(relayIOTimeout, cancel)
	defer idle.Stop()
	body := bufio.NewReaderSize(&idleReader{r: res.Body, t: idle}, 32<<10)
	// Some providers gzip a playlist without saying so (no Content-Encoding),
	// and Go's transport only decodes declared gzip. Decode it here, or ffmpeg
	// reads compressed bytes as a playlist ("Invalid data").
	if magic, _ := body.Peek(2); len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		packed, _ := io.ReadAll(io.LimitReader(body, relayManifestLimit+1))
		if len(packed) <= relayManifestLimit {
			if zr, err := gzip.NewReader(bytes.NewReader(packed)); err == nil {
				plain, err := io.ReadAll(io.LimitReader(zr, relayManifestLimit+1))
				zr.Close()
				if err == nil && len(plain) <= relayManifestLimit {
					if t := trimManifestHead(plain); bytes.HasPrefix(t, []byte("#EXTM3U")) {
						s.serveRelayManifest(w, g, raw, res.Request.URL, bytes.NewReader(plain), true)
						return
					}
				}
			}
		}
		// Not a compressed playlist: relay the bytes untouched.
		body = bufio.NewReaderSize(io.MultiReader(bytes.NewReader(packed), body), 32<<10)
	}
	head := sniffHead(body)
	ctype := strings.ToLower(res.Header.Get("Content-Type"))
	hls := bytes.HasPrefix(head, []byte("#EXTM3U"))
	mpd := bytes.HasPrefix(head, []byte("<?xml")) || bytes.HasPrefix(head, []byte("<MPD")) ||
		(bytes.HasPrefix(head, []byte("<")) && strings.Contains(ctype, "xml"))
	if hls || mpd {
		s.serveRelayManifest(w, g, raw, res.Request.URL, body, hls)
		return
	}
	if h := g.hlsIfAny(); h != nil {
		h.servedSegment(raw)
	}
	for _, name := range []string{"Content-Length", "Content-Range", "Accept-Ranges"} {
		if v := res.Header.Get(name); v != "" {
			w.Header().Set(name, v)
		}
	}
	if mt, params, err := mime.ParseMediaType(res.Header.Get("Content-Type")); err == nil {
		w.Header().Set("Content-Type", mime.FormatMediaType(mt, params))
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(res.StatusCode)
	rc := http.NewResponseController(w)
	buf := make([]byte, 32<<10)
	var fingerprint hash.Hash
	var rangeLen, rangeOff int64
	if segment && g.refreshable && g.ownedRelay.Load() {
		if res.StatusCode == http.StatusOK {
			fingerprint = sha256.New()
		} else if span, size, _ := strings.Cut(res.Header.Get("Content-Range"), "/"); res.StatusCode == http.StatusPartialContent {
			if _, err := fmt.Sscanf(span, "bytes %d-%d", &rangeOff, &rangeLen); err == nil && rangeLen >= rangeOff {
				rangeLen = rangeLen - rangeOff + 1
				if total, err := strconv.ParseInt(size, 10, 64); err == nil && r.Header.Get("Range") == "bytes=0-" && rangeLen == total {
					rangeLen = 0 // FFmpeg requested bytes=0- for a whole segment.
				}
				fingerprint = sha256.New()
			}
		}
	}
	for {
		n, err := body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			if fingerprint != nil {
				_, _ = fingerprint.Write(buf[:n])
			}
			_ = rc.Flush()
		}
		if err != nil {
			if err == io.EOF && fingerprint != nil {
				var digest [sha256.Size]byte
				fingerprint.Sum(digest[:0])
				if h := g.hlsIfAny(); h != nil {
					h.deliveredForRenewal(raw, digest, rangeLen, rangeOff)
				}
			}
			return
		}
	}
}

func (s *Service) serveRelayManifest(w http.ResponseWriter, g *inputGrant, raw string, base *url.URL, body io.Reader, hls bool) {
	b, err := io.ReadAll(io.LimitReader(body, relayManifestLimit+1))
	if err != nil || len(b) > relayManifestLimit {
		http.Error(w, "upstream manifest unavailable", http.StatusBadGateway)
		return
	}
	if hls && g.finite {
		b = selectedHLSMaster(b, base, g.variantCaps)
	} else if hls {
		if isMasterPlaylist(b) {
			if raw == g.rootURL() && g.peekManifest(raw) == nil {
				g.setManifest(newCachedManifest(raw, b, base, true))
			}
			b = selectedHLSMaster(b, base, g.variantCaps)
			m := parseMasterPlaylist(b, base)
			v, picked := pickVariant(m, g.variantCaps)
			g.variantLogged.Do(func() {
				if picked && g.log != nil {
					g.log.Info("live HLS input variant selected", "height", v.height, "bandwidth", v.bandwidth, "audio", variantHasAudio(v), "separate_audio", m.demuxedAudio[v.audio], "max_height", g.variantCaps.MaxHeight, "max_bitrate_kbps", g.variantCaps.MaxBitrateKbps)
				}
			})
			if picked && v.audio != "" && m.demuxedAudio[v.audio] {
				if audioURLs := m.audioGroupURIs(v.audio, v.uri); len(audioURLs) > 0 {
					g.hlsState().noteDemuxedMaster(v.uri, audioURLs)
				}
			}
		}
		// Health, and for Steady the reserve window (reserve_hls.go).
		var events []UpstreamEvent
		h := g.hlsState()
		b, events = h.mediaFor(raw, b, base, true)
		h.deliver(events)
		if g.splitPrograms.Load() {
			if s.serveEndedRelayManifest(w, g, h, raw) {
				return
			}
		}
	}
	s.writeRelayManifest(w, g, base, b, hls)
}

func (s *Service) serveEndedRelayManifest(w http.ResponseWriter, g *inputGrant, h *hlsInput, raw string) bool {
	end, ok := h.endedManifest(raw)
	if !ok {
		return false
	}
	w.Header().Set("Connection", "close")
	s.writeRelayManifest(w, g, end.base, end.body, true)
	return true
}

func (s *Service) writeRelayManifest(w http.ResponseWriter, g *inputGrant, base *url.URL, b []byte, hls bool) {
	s.inputRelay.mu.Lock()
	host := s.inputRelay.host
	s.inputRelay.mu.Unlock()
	exact := func(raw string) (string, error) {
		// A playlist fetched over TLS may name plain-HTTP segment hosts (an
		// https origin serving http://<ip>:80 segments). The provider chose
		// them, and every IPTV player fetches them, exactly as with an http
		// redirect hop (scopeInputRedirects). The source's credentials stay
		// on its own origin: relayFetchAs sends them only there.
		if _, err := url.Parse(raw); err != nil || !validHTTP(raw) {
			return "", errRelayUnsupported
		}
		return g.relayURL(host, raw), nil
	}
	var out []byte
	var err error
	ctype := "application/dash+xml"
	if hls {
		ctype = "application/vnd.apple.mpegurl"
		var rerr error
		out, err = rewriteHLS(b, base, func(raw string) string {
			u, err := exact(raw)
			if err != nil {
				rerr = err
			}
			return u
		})
		if err == nil {
			err = rerr
		}
	} else {
		out, err = rewriteMPD(b, base, exact, func(tmpl string, vars []mpdVar, scope *mpdScope) (string, error) {
			u, err := url.Parse(tmpl)
			if err != nil || !validHTTP(tmpl) {
				return "", errRelayUnsupported
			}
			return g.register(host, "t\x00"+tmpl, &relayResource{name: relayName("media", u.Path), url: tmpl, vars: vars, scope: scope}), nil
		})
	}
	if err != nil {
		http.Error(w, "unsupported upstream manifest", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Length", fmt.Sprint(len(out)))
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(out)
}

type relayPlaylistFetch struct {
	body   []byte
	base   *url.URL
	status int
	ctype  string
	hls    bool
	err    error
}

func (s *Service) fetchRelayPlaylist(ctx context.Context, g *inputGrant, raw string) relayPlaylistFetch {
	select {
	case g.slots <- struct{}{}:
		defer func() { <-g.slots }()
	case <-ctx.Done():
		return relayPlaylistFetch{err: ctx.Err()}
	}
	fctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(g.ctx, cancel)()
	res, err := s.relayFetchAs(fctx, cancel, g, raw, &http.Request{Header: http.Header{}}, false)
	if err != nil {
		return relayPlaylistFetch{err: err}
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusPartialContent {
		return relayPlaylistFetch{status: res.StatusCode}
	}
	idle := time.AfterFunc(relayIOTimeout, cancel)
	defer idle.Stop()
	br := bufio.NewReaderSize(&idleReader{r: res.Body, t: idle}, 32<<10)
	if magic, _ := br.Peek(2); len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		packed, rerr := io.ReadAll(io.LimitReader(br, relayManifestLimit+1))
		if rerr != nil || len(packed) > relayManifestLimit {
			return relayPlaylistFetch{err: errors.New("upstream manifest unavailable")}
		}
		if zr, zerr := gzip.NewReader(bytes.NewReader(packed)); zerr == nil {
			plain, perr := io.ReadAll(io.LimitReader(zr, relayManifestLimit+1))
			zr.Close()
			if perr == nil && len(plain) <= relayManifestLimit {
				if t := trimManifestHead(plain); bytes.HasPrefix(t, []byte("#EXTM3U")) {
					return relayPlaylistFetch{body: plain, base: res.Request.URL, status: res.StatusCode, ctype: res.Header.Get("Content-Type"), hls: true}
				}
			}
		}
		br = bufio.NewReaderSize(io.MultiReader(bytes.NewReader(packed), br), 32<<10)
	}
	// Decide HLS from the body itself: a slice from sniffHead aliases the
	// bufio buffer, which io.ReadAll overwrites once the playlist spans more
	// than one read, so a large playlist read back as "not HLS" and was
	// relayed without its URIs rewritten.
	b, rerr := io.ReadAll(io.LimitReader(br, relayManifestLimit+1))
	if rerr != nil || len(b) > relayManifestLimit {
		return relayPlaylistFetch{err: errors.New("upstream manifest unavailable")}
	}
	head := trimManifestHead(b)
	return relayPlaylistFetch{
		body:   b,
		base:   res.Request.URL,
		status: res.StatusCode,
		ctype:  res.Header.Get("Content-Type"),
		hls:    bytes.HasPrefix(head, []byte("#EXTM3U")),
	}
}

// serveAlignedDemuxedPlaylist intercepts the first video/audio playlist opens
// following a demuxed HLS master so both playlists are fetched together and
// trimmed to start at the same media time before ffmpeg starts demuxing.
func (s *Service) serveAlignedDemuxedPlaylist(w http.ResponseWriter, r *http.Request, g *inputGrant, raw string) bool {
	h := g.hlsIfAny()
	if h == nil {
		return false
	}
	var (
		gen                  uint64
		pairVideo, pairAudio string
		call                 *hlsAlignCall
	)
	for {
		h.mu.Lock()
		if !h.isDemuxedMemberLocked(raw) {
			h.mu.Unlock()
			return false
		}
		if snap, ok := h.demux.snap[raw]; ok {
			delete(h.demux.snap, raw)
			h.mu.Unlock()
			if time.Since(snap.at) < 5*time.Second {
				s.writeRelayManifest(w, g, snap.base, snap.body, true)
				return true
			}
			return false
		}
		if wait := h.demux.inFlight; wait != nil {
			h.mu.Unlock()
			select {
			case <-wait.done:
				continue
			case <-r.Context().Done():
				return true
			case <-g.ctx.Done():
				http.Error(w, "input revoked", http.StatusGone)
				return true
			}
		}
		if !h.demux.pending {
			h.mu.Unlock()
			return false
		}
		gen = h.demux.gen
		pairVideo = h.demux.videoURL
		pairAudio = h.demux.audioURLs[0]
		if raw != pairVideo {
			pairAudio = raw
		}
		call = &hlsAlignCall{done: make(chan struct{})}
		h.demux.inFlight = call
		h.demux.pending = false
		h.mu.Unlock()
		break
	}
	defer func() {
		h.mu.Lock()
		if h.demux.inFlight == call {
			h.demux.inFlight = nil
		}
		h.mu.Unlock()
		close(call.done)
	}()

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(g.ctx, cancel)()

	sequential := g.source != "" && s.sourceConnectionLimit(ctx, g.source) == 1
	var vRes, aRes relayPlaylistFetch
	if sequential {
		vRes = s.fetchRelayPlaylist(ctx, g, pairVideo)
		aRes = s.fetchRelayPlaylist(ctx, g, pairAudio)
	} else {
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			vRes = s.fetchRelayPlaylist(ctx, g, pairVideo)
		}()
		go func() {
			defer wg.Done()
			aRes = s.fetchRelayPlaylist(ctx, g, pairAudio)
		}()
		wg.Wait()
	}

	reqRes, peerURL, peerRes := vRes, pairAudio, aRes
	if raw == pairAudio {
		reqRes, peerURL, peerRes = aRes, pairVideo, vRes
	}
	if s.serveEndedRelayManifest(w, g, h, raw) {
		return true
	}
	if reqRes.err != nil || (reqRes.status != http.StatusOK && reqRes.status != http.StatusPartialContent) {
		if reqRes.err == nil && isExpiredStatus(reqRes.status) {
			g.noteExpiredManifest(reqRes.status)
		}
		if reqRes.err == nil && reqRes.status >= 400 || reqRes.err != nil && r.Context().Err() == nil {
			h.deliver(h.failedFetch(raw))
		}
		if reqRes.err != nil {
			code := http.StatusBadGateway
			if errors.Is(reqRes.err, context.DeadlineExceeded) {
				code = http.StatusGatewayTimeout
			}
			http.Error(w, "upstream unavailable", code)
			return true
		}
		code := reqRes.status
		if code < 400 || code > 599 {
			code = http.StatusBadGateway
		}
		http.Error(w, "upstream unavailable", code)
		return true
	}

	if reqRes.hls && peerRes.err == nil && (peerRes.status == http.StatusOK || peerRes.status == http.StatusPartialContent) && peerRes.hls {
		vm := parseHLSMedia(vRes.body, vRes.base)
		am := parseHLSMedia(aRes.body, aRes.base)
		if vm.live() && am.live() {
			vTimes, vHas, aTimes, aHas, haveTimes := hlsMediaPDTTimes(vm, am)
			method := "pdt"
			if !haveTimes && (len(vm.segs) > 1 || len(am.segs) > 1) {
				vTimes, vHas, aTimes, aHas, haveTimes = s.probeDemuxedSegmentTimes(ctx, g, h, vm, am, sequential)
				method = "segment_ts"
			}
			vOut, aOut, events := h.applyDemuxedPair(pairVideo, vRes.body, vm, pairAudio, aRes.body, am, vTimes, vHas, aTimes, aHas, haveTimes, method)
			h.deliver(events)
			reqOut, peerOut := vOut, aOut
			if raw == pairAudio {
				reqOut, peerOut = aOut, vOut
			}
			h.mu.Lock()
			if h.demux.gen == gen {
				if h.demux.snap == nil {
					h.demux.snap = map[string]hlsAlignedSnap{}
				}
				h.demux.snap[peerURL] = hlsAlignedSnap{body: peerOut, base: peerRes.base, at: time.Now()}
			}
			h.mu.Unlock()
			s.writeRelayManifest(w, g, reqRes.base, reqOut, true)
			return true
		}
	}

	if reqRes.hls {
		s.serveRelayManifest(w, g, raw, reqRes.base, bytes.NewReader(reqRes.body), true)
		return true
	}
	if mt, params, err := mime.ParseMediaType(reqRes.ctype); err == nil {
		w.Header().Set("Content-Type", mime.FormatMediaType(mt, params))
	}
	w.Header().Set("Content-Length", fmt.Sprint(len(reqRes.body)))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(reqRes.status)
	_, _ = w.Write(reqRes.body)
	return true
}

// probeDemuxedSegmentTimes falls back to media timestamps (CMAF tfdt or
// MPEG-TS PTS) when separate video and audio playlists lack usable
// EXT-X-PROGRAM-DATE-TIME tags. Fetched init maps and segments are kept in
// h's startup cache so the reader reuses them without downloading twice.
func (s *Service) probeDemuxedSegmentTimes(ctx context.Context, g *inputGrant, h *hlsInput, vm, am *hlsMedia, sequential bool) ([]time.Duration, []bool, []time.Duration, []bool, bool) {
	depth := g.joinDepth()
	if g.reserve <= 0 {
		fallback := max(vm.target, am.target)
		if fallback <= 0 {
			fallback = 2 * time.Second
		}
		depth = sumLastSegments(vm.segs, 3, fallback)
	}
	vAnchor := vm.startFor(depth)
	aAnchor := am.startFor(depth)
	vSeg, aSeg := vm.segs[vAnchor], am.segs[aAnchor]
	if vSeg.encrypted || aSeg.encrypted || !validHTTP(vSeg.url) || !validHTTP(aSeg.url) {
		return nil, nil, nil, nil, false
	}
	pctx, pcancel := context.WithTimeout(ctx, 2*time.Second)
	defer pcancel()

	fetchBytes := func(raw string, reusable bool) ([]byte, bool) {
		if raw == "" || !validHTTP(raw) {
			return nil, false
		}
		if cached, ok := h.getStartupCache(raw, false); ok {
			return cached.body, true
		}
		select {
		case g.slots <- struct{}{}:
			defer func() { <-g.slots }()
		case <-pctx.Done():
			return nil, false
		}
		fctx, fcancel := context.WithCancel(pctx)
		defer fcancel()
		res, err := s.relayFetchAs(fctx, fcancel, g, raw, &http.Request{Header: http.Header{}}, true)
		if err != nil {
			return nil, false
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			return nil, false
		}
		b, err := io.ReadAll(io.LimitReader(res.Body, hlsSegmentLimit+1))
		if err != nil || len(b) == 0 || len(b) > hlsSegmentLimit {
			return nil, false
		}
		h.putStartupCache(raw, b, res.Header.Get("Content-Type"), reusable)
		return b, true
	}

	var vInit, aInit, vData, aData []byte
	var vInitOK, aInitOK, vOK, aOK bool
	needMaps := vSeg.mapURI != "" && aSeg.mapURI != ""
	sameMap := needMaps && vSeg.mapURI == aSeg.mapURI

	if sequential {
		if needMaps {
			vInit, vInitOK = fetchBytes(vSeg.mapURI, true)
			if sameMap {
				aInit, aInitOK = vInit, vInitOK
			} else {
				aInit, aInitOK = fetchBytes(aSeg.mapURI, true)
			}
		}
		vData, vOK = fetchBytes(vSeg.url, false)
		aData, aOK = fetchBytes(aSeg.url, false)
	} else {
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			vData, vOK = fetchBytes(vSeg.url, false)
		}()
		go func() {
			defer wg.Done()
			aData, aOK = fetchBytes(aSeg.url, false)
		}()
		if needMaps {
			wg.Add(1)
			go func() {
				defer wg.Done()
				vInit, vInitOK = fetchBytes(vSeg.mapURI, true)
			}()
			if !sameMap {
				wg.Add(1)
				go func() {
					defer wg.Done()
					aInit, aInitOK = fetchBytes(aSeg.mapURI, true)
				}()
			}
		}
		wg.Wait()
		if sameMap {
			aInit, aInitOK = vInit, vInitOK
		}
	}
	if !vOK || !aOK {
		return nil, nil, nil, nil, false
	}

	var aRel time.Duration
	haveRel := false
	if needMaps && vInitOK && aInitOK {
		if vSec, ok1 := mp4SegmentStartSeconds(vInit, vData); ok1 {
			if aSec, ok2 := mp4SegmentStartSeconds(aInit, aData); ok2 {
				deltaSec := aSec - vSec
				if math.Abs(deltaSec) <= 3600 {
					aRel = time.Duration(math.Round(deltaSec * float64(time.Second)))
					haveRel = true
				}
			}
		}
	}
	if !haveRel && isTS(vData) && isTS(aData) {
		if vPTS, ok1 := tsSegmentFirstPTS(vData); ok1 {
			if aPTS, ok2 := tsSegmentFirstPTS(aData); ok2 {
				diff := ptsDiff(aPTS, vPTS)
				if absInt64(diff) <= 90000*3600 {
					aRel = time.Duration(diff) * time.Second / 90000
					haveRel = true
				}
			}
		}
	}
	if !haveRel {
		return nil, nil, nil, nil, false
	}

	vTimes, vHas := buildAnchorTimeline(vm, vAnchor, 0)
	aTimes, aHas := buildAnchorTimeline(am, aAnchor, aRel)
	if !timelinesOverlap(vm, vTimes, vHas, am, aTimes, aHas) {
		return nil, nil, nil, nil, false
	}
	return vTimes, vHas, aTimes, aHas, true
}

// scopeInputRedirects confines authentication to the source origin while
// forwarding only explicitly supplied per-channel playback headers.
func scopeInputRedirects(client *http.Client, origin string, headers http.Header, ua string, public ...http.Header) {
	checkRedirect := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if checkRedirect != nil {
			if err := checkRedirect(req, via); err != nil {
				return err
			}
		} else if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		// Providers often bounce through a plain-HTTP edge on their CDN
		// (https panel -> http CDN -> https CDN), and every IPTV player
		// follows it. The redirect itself arrived over TLS, so the provider
		// chose the hop. An http URL is never the source's https origin, so
		// authentication and synthesized Referer are removed below. Explicit
		// channel playback headers are then reapplied.
		if relayOrigin(req.URL) != origin {
			// Go synthesizes Referer from the previous URL, which can carry
			// source query credentials even without a configured header.
			req.Header.Del("Referer")
			for name := range headers {
				req.Header.Del(name)
			}
			if ua != "" && req.Header.Get("User-Agent") == "" {
				req.Header.Set("User-Agent", ua)
			}
		}
		if len(public) > 0 {
			applyMediaHeaders(req, public[0])
		}
		return nil
	}
}

// relayFetch fetches one upstream object. Headers wait at most
// relayIOTimeout; the body is then bounded by the caller's idle reader.
// Errors never carry the upstream URL to the caller's response.
func (s *Service) relayFetch(ctx context.Context, cancel context.CancelFunc, g *inputGrant, raw string, in *http.Request) (*http.Response, error) {
	return s.relayFetchAs(ctx, cancel, g, raw, in, false)
}

// relayFetchAs fetches one upstream object. segment marks a media segment
// named by a live HLS playlist: it is a short request that holds no provider
// connection, so it is outside the grant's refusal accounting (whose 1 s
// spacing exists for refused stream opens). One quick retry, then the error
// goes straight back to ffmpeg, whose HLS demuxer skips the segment while
// the reserve plays on; a slow answer would stall the decoder instead.
func (s *Service) relayFetchAs(ctx context.Context, cancel context.CancelFunc, g *inputGrant, raw string, in *http.Request, segment bool) (*http.Response, error) {
	if input := g.copyInput; input != nil && input.hasManifest() {
		if err := g.policy.checkRaw(ctx, raw); err != nil {
			return nil, err
		}
		key := copyObjectKey{url: raw, byteRange: in.Header.Get("Range"), ifRange: in.Header.Get("If-Range")}
		res, err := input.fetch(ctx, key, segment, func() (*http.Response, error) {
			fctx, stop := context.WithTimeout(ctx, relayIOTimeout)
			res, err := s.fetchRelayUpstream(fctx, stop, g, raw, in, segment)
			if err != nil {
				stop()
				return nil, err
			}
			res.Body = &relayFetchBody{ReadCloser: res.Body, stop: stop}
			return res, nil
		})
		if !errors.Is(err, errCopyObjectTooLarge) {
			if err == nil && g.policy.pluginID != "" {
				if err = g.policy.checkRaw(ctx, res.Request.URL.String()); err != nil {
					res.Body.Close()
					return nil, err
				}
			}
			return res, err
		}
		g.copyObjectFallback.Do(func() {
			g.log.Warn("live copy input could not share an upstream object", "reason", "object exceeded the shared input cache limit")
		})
	}
	return s.fetchRelayUpstream(ctx, cancel, g, raw, in, segment)
}

type relayFetchBody struct {
	io.ReadCloser
	stop context.CancelFunc
}

func (b *relayFetchBody) Close() error {
	b.stop()
	return b.ReadCloser.Close()
}

func (s *Service) fetchRelayUpstream(ctx context.Context, cancel context.CancelFunc, g *inputGrant, raw string, in *http.Request, segment bool) (*http.Response, error) {
	if !segment && g.refreshable && g.ownedRelay.Load() {
		if h := g.hlsIfAny(); h != nil {
			if reload := h.renewalReloadContext(raw); reload != nil {
				if err := reload.Err(); err != nil {
					return nil, err
				}
				defer context.AfterFunc(reload, cancel)()
			}
		}
	}
	client := *s.o.HTTPClient
	client.Timeout = 0 // a live input is endless; idle time is bounded instead
	ua := defaultUserAgent()
	origin, headers, mediaHeaders := g.requestScope()
	scopeInputRedirects(&client, origin, headers, ua, mediaHeaders)
	if observe, ok := ctx.Value(tapRedirectObserverKey{}).(func(*http.Request)); ok {
		validate := client.CheckRedirect
		client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if err := validate(req, via); err != nil {
				return err
			}
			observe(req)
			return nil
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, errRelayUnsupported
	}
	s.applyStreamURLPolicy(&client, g.policy)
	var account string
	var limit int
	if !segment && !g.finite {
		account, limit = s.tapSource(ctx, g)
	}
	cached, _ := ctx.Value(tapRedirectAttemptKey{}).(bool)
	// A provider that sells connections counts every attempt; it gets one,
	// apart from paced retries for a connection-limit refusal.
	attempts := 3
	if cached || g.admitting.Load() && !segment {
		attempts = 1
	} else if segment {
		attempts = 2
	} else if g.source != "" && s.sourceConnectionLimit(ctx, g.source) > 0 {
		attempts = 1
	}
	// Headers wait at most relayIOTimeout, and never past the opener's
	// startup deadline.
	budget := func() time.Duration {
		if dl, ok := ctx.Deadline(); ok && time.Until(dl) < relayIOTimeout {
			return max(time.Until(dl), 0)
		}
		return relayIOTimeout
	}
	var last error
	var limitRetries int
	for attempt := 1; ; {
		if account != "" {
			if err := s.inputRelay.taps.waitForProviderRelease(ctx, account, limit); err != nil {
				if limitRetries > 0 && ctx.Err() == nil {
					return nil, last
				}
				return nil, err
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
		if err != nil {
			return nil, errRelayUnsupported
		}
		if relayOrigin(u) == origin {
			req.Header = headers.Clone()
		}
		applyMediaHeaders(req, mediaHeaders)
		if req.Header.Get("User-Agent") == "" && ua != "" {
			req.Header.Set("User-Agent", ua)
		}
		for _, name := range []string{"Range", "If-Range"} {
			if v := in.Header.Get(name); v != "" {
				req.Header.Set(name, v)
			}
		}
		if !segment && !g.reserveUpstreamAttempt(ctx) {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, errors.New("live provider retry limit reached")
		}
		// Backoff consumes the caller's startup deadline, not the per-I/O
		// response-header timeout for the request that follows it.
		var timedOut atomic.Bool
		t := time.AfterFunc(budget(), func() { timedOut.Store(true); cancel() })
		res, err := client.Do(req)
		if err == nil && g.refreshable && streamAccessExpired(res.StatusCode) {
			g.streamDenied.Store(true)
		}
		if !segment {
			g.finishUpstreamAttempt(err != nil || res.StatusCode >= 400)
		}
		t.Stop()
		if errors.Is(err, errStreamDestination) {
			detail := Diagnose("upstream_headers", err)
			if g.log != nil {
				g.networkDenialLogged.Do(func() {
					g.log.Warn("live input destination blocked", detail.LogAttrs()...)
				})
			}
			return nil, detail
		}
		if timedOut.Load() || errors.Is(err, context.DeadlineExceeded) {
			if res != nil {
				res.Body.Close()
			}
			return nil, context.DeadlineExceeded
		}
		if err == nil && res.StatusCode < 500 && res.StatusCode != 429 {
			return res, nil
		}
		if res != nil {
			res.Body.Close()
		}
		if ctx.Err() != nil {
			return nil, Diagnose("upstream_headers", ctx.Err())
		}
		if err != nil {
			last = Diagnose("upstream_headers", err)
		} else {
			last = providerResponseError(res.StatusCode)
			if res.StatusCode == 509 && account != "" {
				s.inputRelay.taps.noteProviderRelease(account, true, time.Now())
				if cached || limitRetries >= 2 {
					return nil, last
				}
				limitRetries++
				continue
			}
		}
		if attempt >= attempts {
			return nil, last
		}
		select {
		case <-ctx.Done():
			return nil, core.ErrNotAvailable
		case <-time.After(time.Duration(attempt) * 100 * time.Millisecond):
		}
		attempt++
	}
}

const utf8BOM = "\xef\xbb\xbf"

func trimManifestHead(body []byte) []byte {
	body = bytes.TrimLeft(body, " \t\r\n")
	return bytes.TrimLeft(bytes.TrimPrefix(body, []byte(utf8BOM)), " \t\r\n")
}

// sniffHead returns the start of a body after any BOM and whitespace, reading
// only until it can tell a manifest from media: a slow live stream must not
// wait for a fixed-size prefix.
func sniffHead(br *bufio.Reader) []byte {
	for n := 1; ; n++ {
		b, err := br.Peek(n)
		if err != nil || n >= 512 {
			return trimManifestHead(b)
		}
		if bytes.HasPrefix([]byte(utf8BOM), b) {
			continue
		}
		t := trimManifestHead(b)
		if len(t) >= 7 || len(t) > 0 && t[0] != '#' && t[0] != '<' {
			return t
		}
	}
}

// idleReader cancels the upstream request when one read waits longer than
// relayIOTimeout. Time spent writing to a slow reader does not count.
type idleReader struct {
	r io.Reader
	t *time.Timer
}

func (r *idleReader) Read(p []byte) (int, error) {
	r.t.Reset(relayIOTimeout)
	n, err := r.r.Read(p)
	r.t.Stop()
	return n, err
}

// Bound a refusal episode across relay and media-tool retries. Successful
// responses replenish it; concurrent requests reserve before touching the panel.
func (g *inputGrant) reserveUpstreamAttempt(ctx context.Context) bool {
	g.mu.Lock()
	if g.upstreamFailures+g.upstreamPending >= 28 {
		g.mu.Unlock()
		return false
	}
	g.upstreamPending++
	at := g.upstreamRetryAt
	if g.upstreamFailures > 0 {
		if at.Before(time.Now()) {
			at = time.Now()
		}
		g.upstreamRetryAt = at.Add(time.Second)
	}
	g.mu.Unlock()
	if wait := time.Until(at); wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			g.mu.Lock()
			g.upstreamPending--
			g.mu.Unlock()
			return false
		}
	}
	return true
}
func (g *inputGrant) finishUpstreamAttempt(failed bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.upstreamPending--
	if failed {
		g.upstreamFailures++
		if at := time.Now().Add(time.Second); g.upstreamRetryAt.Before(at) {
			g.upstreamRetryAt = at
		}
	} else {
		g.upstreamFailures = 0
		g.upstreamRetryAt = time.Time{}
	}
}

// joinDepth is how far behind the live edge a new reader of this grant
// starts: the reserve plus any start window.
func (g *inputGrant) joinDepth() time.Duration { return g.reserve + g.lead }

// noteEvidence adds evidence to the history of the grant's source, counting
// the grant's session once it has received media.
func (g *inputGrant) noteEvidence(ev SourceEvidence) {
	if g.service == nil || g.histSrc.ID == "" || ev.empty() {
		return
	}
	if ev.Media > 0 && g.reported.CompareAndSwap(false, true) {
		ev.newSession = true
	}
	g.service.noteSourceEvidence(g.histChannel, g.histSrc, ev)
}
