package sessions

import (
	"context"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/mediasafety"
	"github.com/braedonsaunders/ether/internal/handles/capability"
)

// LazyGrants authenticates an issuing surface credential and rechecks the
// non-secret grant reference without extending its lifetime.
type LazyGrants interface {
	GrantReference(context.Context, string, string) (string, *core.Viewer, error)
	ValidateGrantReference(context.Context, string, string, int64) error
}

type lazySession struct {
	id         string
	expires    int64
	viewer     int64
	renewAfter time.Time
	idleSince  time.Time // Raw reads keep a short warm session after their last range.
	redirected bool      // Direct-URL redirect hands bytes off to the source; do not reap after 10s.
}

type lazyStreams struct {
	db                   *sql.DB
	broker               *Broker
	protocol             frontend.Protocol
	grants               LazyGrants
	ttl                  time.Duration
	remote               func(*http.Request) bool
	clientIP             func(*http.Request) (netip.Addr, bool)
	playbackLAN          func(netip.Addr) bool
	newHeartbeat         func(time.Duration) (<-chan time.Time, func())
	directTickets        cipher.AEAD
	statelessLinks       bool
	listedTicketVersions frontend.ListedVersionHandles
}

// SetClientIP binds a host peer resolver so every lazy stream request updates
// both ClientIP and Remote directly from the authenticated source address.
func (s *lazyStreams) SetClientIP(fn func(*http.Request) (netip.Addr, bool), playbackLAN func(netip.Addr) bool) {
	s.clientIP = fn
	s.playbackLAN = playbackLAN
}

// NewLazyStreams creates a surface-bound durable, reusable capability issuer.
// Capabilities expire after at most one hour of inactivity and are
// revalidated on every request.
func NewLazyStreams(db *sql.DB, b *Broker, protocol frontend.Protocol, grants LazyGrants, ttl time.Duration, remote func(*http.Request) bool) (frontend.LazyStreams, error) {
	if db == nil || b == nil || protocol == "" || grants == nil || remote == nil {
		return nil, errors.New("sessions: missing lazy stream dependency")
	}
	if ttl <= 0 {
		ttl = time.Hour
	}
	if ttl > time.Hour {
		return nil, errors.New("sessions: lazy stream lifetime exceeds one hour")
	}
	if ttl < 3*time.Second {
		return nil, errors.New("sessions: lazy stream lifetime below three seconds")
	}
	if protocol == "webdav" {
		// Each GET authenticates again. Expire probe capabilities sooner so
		// directory scans release their capability slots promptly.
		ttl = min(ttl, time.Minute)
	}
	return &lazyStreams{db: db, broker: b, protocol: protocol, grants: grants, ttl: ttl, remote: remote}, nil
}

func lazyHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (s *lazyStreams) Issue(ctx context.Context, credential string, req frontend.PlanRequest) (string, error) {
	return s.issue(ctx, credential, req, false)
}

// Warm implements frontend.LazyStreamWarmer with playback's detail warm-up:
// the same viewer, device caps and title a GET of the issued URL plays, so
// that Prepare joins or takes the warm resolution instead of resolving after
// the pick. It rechecks the grant, policy and title like Issue.
func (s *lazyStreams) Warm(ctx context.Context, credential string, req frontend.PlanRequest) {
	if req.Protocol != s.protocol || req.Device.ID == "" || req.Viewer == nil || req.Item == 0 || req.Channel != "" || req.Intent.Hints != nil {
		return
	}
	warm, ok := s.broker.deps.Playback.(core.Prewarmer)
	if !ok || s.broker.deps.MediaLookup == nil {
		return
	}
	_, viewer, err := s.grants.GrantReference(ctx, string(s.protocol), credential)
	if err != nil || viewer == nil || viewer.ID != req.Viewer.ID {
		return
	}
	if viewer, err = s.broker.confirmPreview(ctx, viewer, req.Caps, true); err != nil {
		return
	}
	title, err := s.broker.deps.MediaLookup(core.WithLiveApp(ctx, string(req.Protocol)), viewer, req.Device, req.Item)
	if err != nil || title == nil || title.Key != req.Item || s.broker.titleUnreleased(ctx, title) {
		return
	}
	// Plan keys and profiles the later Prepare with the broker's caps, not
	// the declaration; warm with the same caps or Play never finds the entry.
	warm.Prewarm(context.WithoutCancel(ctx), viewer, req.Item, s.broker.playCaps(viewer, req.Protocol, req.Device, req.Caps), core.PrewarmOptions{Reason: core.PrewarmDetail})
}

func (s *lazyStreams) issue(ctx context.Context, credential string, req frontend.PlanRequest, stable bool) (string, error) {
	return s.issueOutput(ctx, credential, req, stable, nil, false, false)
}

// IssueHLS keeps the scoped capability in every playlist and segment URL.
// Planning and encoder startup are deferred until the master is requested.
func (s *lazyStreams) IssueHLS(ctx context.Context, credential string, req frontend.PlanRequest, output frontend.StreamRequest) (string, error) {
	if req.Channel != "" || output.Format != frontend.StreamHLS || output.Position < 0 || output.SegmentDuration < 0 {
		return "", core.ErrNotAvailable
	}
	return s.issueOutput(ctx, credential, req, false, &output, false, false)
}

// IssueLineup binds one media-only capability to an M3U viewer and device.
// The channel remains a request-time policy decision, never a stored wildcard
// authorization. It is isolated from ordinary item and live capabilities.
func (s *lazyStreams) IssueLineup(ctx context.Context, credential string, req frontend.PlanRequest) (string, error) {
	if s.protocol != "m3u" || req.Item != 0 || req.Channel != "" {
		return "", core.ErrUnauthorized
	}
	return s.issueOutput(ctx, credential, req, true, nil, true, false)
}

func (s *lazyStreams) issueOutput(ctx context.Context, credential string, req frontend.PlanRequest, stable bool, output *frontend.StreamRequest, lineup, activeReuse bool) (string, error) {
	// Issuing a link does not start playback. Classify the eventual media
	// request when it arrives, after validating the grant.
	req.Intent.ViewerPlay = false
	if req.Protocol != s.protocol || req.Device.ID == "" || req.Viewer == nil || req.Intent.Hints != nil || (!lineup && (req.Item == 0) == (req.Channel == "")) || (stable && req.Channel != "") {
		return "", core.ErrUnauthorized
	}
	ref, viewer, err := s.grants.GrantReference(ctx, string(s.protocol), credential)
	if err != nil || viewer == nil || viewer.ID != req.Viewer.ID || ref == "" {
		return "", core.ErrUnauthorized
	}
	// Validate policy and item without resolving a release or consuming a stream.
	req.Viewer = viewer
	if lineup {
		if _, err = s.broker.confirmPreview(ctx, viewer, req.Caps, true); err != nil || s.broker.deps.Live == nil {
			return "", core.ErrUnauthorized
		}
	} else if !stable {
		estimate := req
		estimate.Version = "" // Version lookup may resolve releases; defer it until GET.
		// Track positions can only be validated against the opened source.
		// The original request is retained for the later playback admission.
		estimate.Intent.AudioOrdinal = nil
		estimate.Intent.SubtitleOrdinal = nil
		estimate.Intent.Estimate = true
		if _, err = s.broker.Plan(ctx, estimate); err != nil {
			return "", err
		}
	}
	req.Viewer = nil
	req.Intent.Estimate = false
	data, err := json.Marshal(struct {
		frontend.PlanRequest
		HLS    *frontend.StreamRequest `json:"_lazyHLS,omitempty"`
		Lineup bool                    `json:"_lazyLineup,omitempty"`
	}{req, output, lineup})
	if err != nil || len(data) > 65536 {
		return "", core.ErrNotAvailable
	}
	token := rand.Text()
	if stable {
		if lineup {
			identity, err := json.Marshal(req)
			if err != nil {
				return "", core.ErrNotAvailable
			}
			token = authenticatedLazyToken(credential, append([]byte("lineup\x00"), identity...))
		} else {
			token = authenticatedFileToken(credential, viewer.ID, req)
		}
	}
	if stable && !lineup {
		// Authenticated paths are requested for every range. Check only local
		// policy facts here; resolving a release belongs to the first GET.
		if s.broker.deps.MediaLookup == nil {
			return "", core.ErrUnauthorized
		}
		confirm := s.broker.confirm
		if s.statelessLinks {
			confirm = func(ctx context.Context, v *core.Viewer, caps core.ClientCaps) (*core.Viewer, error) {
				return s.broker.confirmPreview(ctx, v, caps, true)
			}
		}
		if viewer, err = confirm(ctx, viewer, req.Caps); err != nil {
			return "", core.ErrUnauthorized
		}
		lookup := s.broker.deps.MediaLookup
		if activeReuse && s.broker.deps.CurrentMediaLookup != nil && s.broker.activeLazyBinding(lazyHash(token), viewer.ID, s.protocol, req.Device.ID) {
			lookup = s.broker.deps.CurrentMediaLookup
		}
		title, err := lookup(core.WithLiveApp(ctx, string(req.Protocol)), viewer, req.Device, req.Item)
		if err != nil || title == nil || title.Key != req.Item || s.broker.titleUnreleased(ctx, title) {
			if errors.Is(err, core.ErrUnauthorized) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return "", err
			}
			return "", core.ErrNotFound
		}
	}
	now := s.broker.deps.Now()
	expires := now.Add(s.ttl)
	if expiring, ok := s.grants.(interface {
		GrantReferenceExpiry(context.Context, string, string, int64) (time.Time, error)
	}); ok {
		grantExpiry, err := expiring.GrantReferenceExpiry(ctx, string(s.protocol), ref, viewer.ID)
		if err != nil {
			return "", core.ErrUnauthorized
		}
		if !grantExpiry.IsZero() && grantExpiry.Before(expires) {
			expires = grantExpiry
		}
	}
	if !expires.After(now) {
		return "", core.ErrUnauthorized
	}
	path := lazyStreamPath(token, req, output, lineup)
	if s.statelessLinks {
		claims := lazyDirectTicket{Viewer: viewer.ID, Reference: ref, Request: data, Expires: expires.UnixMilli()}
		if stable {
			claims.Binding = lazyHash(token)
		}
		if s.protocol == "xtream" {
			if ip, ok := frontend.ClientIP(ctx); ok {
				claims.Peer = lazyHash(ip.String())
			}
		}
		link, err := s.sealDirectTicket(lazyLinkPrefix, claims)
		if err != nil {
			return "", err
		}
		return lazyStreamPath(link, req, output, lineup), nil
	}
	if s.directTickets != nil && !stable && !lineup && output == nil && req.Channel == "" &&
		(s.listedTicketVersions == nil || frontend.QuietIdentity(ctx)) {
		ticket, err := s.sealDirectTicket(lazyDirectPrefix, lazyDirectTicket{
			Viewer: viewer.ID, Reference: ref, Request: data, Expires: expires.UnixMilli(),
		})
		if err != nil {
			return "", err
		}
		return lazyStreamPath(ticket, req, output, lineup), nil
	}
	if s.queuesLazy() {
		err = s.queueLazy(ctx, lazyWrite{surface: s, token: token, reference: ref, viewer: viewer.ID, request: req, raw: string(data), at: now, expires: expires, stable: stable, activeReuse: activeReuse})
	} else {
		err = s.persistLazy(ctx, token, ref, viewer.ID, req, string(data), now, expires, stable, activeReuse, false, "")
	}
	if err != nil {
		return "", err
	}
	if stable {
		s.broker.mu.Lock()
		if entry, ok := s.broker.lazySessions[lazyHash(token)]; ok {
			entry.expires = expires.UnixMilli()
			s.broker.lazySessions[lazyHash(token)] = entry
		}
		s.broker.mu.Unlock()
	}
	return path, nil
}

func lazyStreamPath(token string, req frontend.PlanRequest, output *frontend.StreamRequest, lineup bool) string {
	if lineup {
		return "/sessions/lineup/" + token + "/"
	}
	if req.Channel != "" {
		return frontend.LazyStreamPathPrefix + token + "/live/index.m3u8"
	}
	if output != nil {
		return frontend.LazyStreamPathPrefix + token + "/hls/master.m3u8"
	}
	return frontend.LazyStreamPathPrefix + token + "/file"
}

// persistLazy reserves capability capacity on issuance or first redemption.
func (s *lazyStreams) persistLazy(ctx context.Context, token, ref string, viewerID int64, req frontend.PlanRequest, data string, now, expires time.Time, stable, activeReuse, redeem bool, retireHash string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Serialize with old writers before taking the shared reservation lock.
	if _, err = tx.ExecContext(ctx, `UPDATE sessions_lazy_capacity SET used=used WHERE id=1`); err != nil {
		return err
	}
	// Domain guards account for every writer, including binaries without common admission.
	if _, err = capability.PruneHeadersInTx(ctx, tx, "lazy-stream", now.UnixMilli(), capability.HeaderBatchMax); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM sessions_lazy_streams WHERE hash IN (
		SELECT s.hash FROM sessions_lazy_streams s WHERE s.expires<=?
		AND NOT EXISTS (SELECT 1 FROM capability_headers h WHERE h.namespace='lazy-stream' AND h.digest=s.hash)
		ORDER BY s.expires LIMIT ?)`, now.UnixMilli(), capability.HeaderBatchMax); err != nil {
		return err
	}

	var present int
	if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions_lazy_streams WHERE hash=?`, lazyHash(token)).Scan(&present); err != nil {
		return err
	}
	if present != 0 && redeem {
		return nil
	}
	if present == 0 {
		header := capability.Header{HeaderScope: capability.HeaderScope{Namespace: "lazy-stream", ViewerID: viewerID, Surface: string(s.protocol)}, Digest: lazyHash(token), ExpiresMillis: expires.UnixMilli()}
		if retireHash != "" {
			unlock, idle := s.broker.lockIdleWebDAV(retireHash)
			if !idle {
				return context.DeadlineExceeded
			}
			defer unlock()
			defer tx.Rollback()
			if err := retireWebDAVCapability(ctx, tx, header.HeaderScope, retireHash); err != nil {
				return err
			}
		}
		if s.protocol == "webdav" {
			// The domain quota counts all surfaces together. Check it before
			// inserting, since a PostgreSQL trigger error aborts the transaction.
			used, err := viewerLazyUsedInTx(ctx, tx, viewerID)
			if err != nil {
				return err
			}
			if used >= maxLazyViewerCapabilities {
				// Expired rows keep their slots until their headers are pruned.
				// Drain this viewer's expired rows before refusing or evicting live work.
				if err = capability.LockHeaderScopeInTx(ctx, s.db, tx, header.HeaderScope); err != nil {
					return err
				}
				if err = pruneExpiredViewerLazyInTx(ctx, tx, viewerID, now.UnixMilli()); err != nil {
					return err
				}
				if used, err = viewerLazyUsedInTx(ctx, tx, viewerID); err != nil {
					return err
				}
			}
			if used > maxLazyViewerCapabilities {
				// Keep the bounded cleanup even when a grandfathered viewer
				// still exceeds the quota, so the next retry makes progress.
				if err := tx.Commit(); err != nil {
					return err
				}
				return &capability.CapacityError{Scope: "viewer", Domain: "lazy-stream"}
			}
			if used == maxLazyViewerCapabilities {
				unlock, err := s.evictIdleWebDAVInTx(ctx, tx, header.HeaderScope)
				if err != nil {
					return err
				}
				if unlock == nil {
					if err := tx.Commit(); err != nil {
						return err
					}
					return &capability.CapacityError{Scope: "viewer", Domain: "lazy-stream"}
				}
				// Release only after commit or rollback, so local requests
				// cannot begin using the selected row during eviction.
				defer unlock()
				defer tx.Rollback()
			}
		}
		if err = capability.AdmitHeadersInTx(ctx, s.db, tx, []capability.Header{header}, capability.Limits{PerScope: maxLazyViewerCapabilities, PerShard: maxLazyCapabilities}); err != nil {
			return tagCapacityDomain(err, "lazy-stream")
		}
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO sessions_lazy_streams(hash,protocol,viewer_id,grant_reference,request,expires) VALUES(?,?,?,?,?,?) ON CONFLICT(hash) DO NOTHING`, lazyHash(token), string(s.protocol), viewerID, ref, data, expires.UnixMilli())
	if err != nil {
		return err
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if inserted == 0 {
		if !stable {
			return core.ErrNotAvailable
		}
		var oldRaw, oldRef string
		var oldViewer int64
		if err := tx.QueryRowContext(ctx, `SELECT request,grant_reference,viewer_id FROM sessions_lazy_streams WHERE hash=? AND protocol=? AND expires>?`, lazyHash(token), string(s.protocol), now.UnixMilli()).Scan(&oldRaw, &oldRef, &oldViewer); err != nil {
			return core.ErrNotAvailable
		}
		var previous frontend.PlanRequest
		if oldRef != ref || oldViewer != viewerID || json.Unmarshal([]byte(oldRaw), &previous) != nil || !sameLazyDecision(previous, req) {
			return core.ErrNotAvailable
		}
		var viewerCount, totalCount int
		if err = tx.QueryRowContext(ctx, `SELECT used FROM sessions_lazy_viewer_capacity WHERE viewer_id=?`, viewerID).Scan(&viewerCount); err != nil {
			return err
		}
		if err = tx.QueryRowContext(ctx, `SELECT used FROM sessions_lazy_capacity WHERE id=1`).Scan(&totalCount); err != nil {
			return err
		}
		if (viewerCount > maxLazyViewerCapabilities || totalCount > maxLazyCapabilities) && !(activeReuse && s.broker.activeLazyBinding(lazyHash(token), viewerID, s.protocol, req.Device.ID)) {
			return &capability.CapacityError{Scope: "viewer", Domain: "lazy-stream"}
		}
		if err = s.renewHeader(ctx, tx, lazyHash(token), viewerID, expires.UnixMilli(), now.UnixMilli()); err != nil {
			return err
		}
		result, err = tx.ExecContext(ctx, `UPDATE sessions_lazy_streams SET expires=? WHERE hash=? AND protocol=? AND request=? AND expires>?`, expires.UnixMilli(), lazyHash(token), string(s.protocol), oldRaw, now.UnixMilli())
		if err != nil {
			return err
		}
		if updated, err := result.RowsAffected(); err != nil || updated != 1 {
			return core.ErrNotAvailable
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	return nil
}

// sameLazyDecision ignores display-only fields and the current network flag.
// Current locality is re-derived on every request before the broker uses it.
func sameLazyDecision(a, b frontend.PlanRequest) bool {
	normalize := func(r frontend.PlanRequest) frontend.PlanRequest {
		r.Device.Client = ""
		r.Device.DeviceName = ""
		r.Caps.DeviceName = ""
		r.Caps.ClientID = ""
		r.Caps.Remote = false
		return r
	}
	x, errX := json.Marshal(normalize(a))
	y, errY := json.Marshal(normalize(b))
	return errX == nil && errY == nil && string(x) == string(y)
}

// ServeAuthenticated is for a surface such as WebDAV or Infuse Static=true
// that authenticates every GET/HEAD and has a stable logical path rather
// than an issued capability URL.
type staticReadKey struct{}

// webdavPrepareWait bounds how long a WebDAV read waits on the shared prepare
// flight. rclone's default HTTP response-header timeout is 10 s and cancels the
// request, so a cold read is answered 503 (Retry-After 2) at 7 s instead, which
// leaves headroom for the ~50 ms of pre-plan work and the response. The flight
// keeps running detached, and the client's retry joins it or reuses its result.
const webdavPrepareWait = 7 * time.Second

type prepareDeadlineKey struct{}

// The deadline is a wait budget, so it does not cancel either the request
// (which still needs to send a response) or the shared preparation.
func withPrepareWait(ctx context.Context, wait time.Duration) context.Context {
	return context.WithValue(ctx, prepareDeadlineKey{}, time.Now().Add(wait))
}

func (s *lazyStreams) ServeAuthenticated(w http.ResponseWriter, r *http.Request, credential string, req frontend.PlanRequest) {
	if s.protocol == "webdav" {
		r = r.WithContext(withPrepareWait(r.Context(), webdavPrepareWait))
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.NotFound(w, r)
		return
	}
	r = r.WithContext(context.WithValue(r.Context(), staticReadKey{}, s.protocol == "jellyfin" || s.protocol == "emby"))
	path, err := s.issueOutput(r.Context(), credential, req, true, nil, false, true)
	if err != nil {
		if errors.Is(err, core.ErrUnauthorized) {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		s.writePlaybackError(w, r, err)
		return
	}
	clone := r.Clone(r.Context())
	u := *r.URL
	u.Path = path
	u.RawPath = ""
	clone.URL = &u
	s.ServeHTTP(w, clone)
}

// These tokens are internal bindings, never issued as bearer capabilities.
func authenticatedFileToken(credential string, viewerID int64, req frontend.PlanRequest) string {
	identity, _ := json.Marshal(struct {
		Protocol           frontend.Protocol
		ViewerID           int64
		DeviceID           string
		Item               core.RatingKey
		Version            string
		ExpectedSourceETag string
		DetailSource       string
	}{req.Protocol, viewerID, req.Device.ID, req.Item, req.Version, req.ExpectedSourceETag, req.DetailSource})
	return authenticatedLazyToken(credential, identity)
}

func authenticatedLazyToken(credential string, identity []byte) string {
	mac := hmac.New(sha256.New, []byte(credential))
	_, _ = mac.Write([]byte("ether-authenticated-lazy-v1\x00"))
	_, _ = mac.Write(identity)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// HoldsSource implements frontend.AuthenticatedHeldSource for the automatic
// version, with the caps Plan prepares with.
func (s *lazyStreams) HoldsSource(ctx context.Context, req frontend.PlanRequest) bool {
	playback, ok := s.broker.deps.Playback.(interface {
		HoldsSource(context.Context, *core.User, core.RatingKey, core.ClientCaps) bool
	})
	return ok && req.Protocol == s.protocol && req.Viewer != nil && req.Version == "" && req.DetailSource == "" &&
		playback.HoldsSource(ctx, req.Viewer, req.Item, s.broker.playCaps(req.Viewer, req.Protocol, req.Device, req.Caps))
}

func (s *lazyStreams) OpenFileMetadata(ctx context.Context, credential string, req frontend.PlanRequest) (int64, string, bool) {
	playback, ok := s.broker.deps.Playback.(interface {
		WebDAVFileMetadata(string) (int64, string, bool)
	})
	if !ok || s.protocol != "webdav" || req.Protocol != s.protocol || req.Viewer == nil {
		return 0, "", false
	}
	ref, viewer, err := s.grants.GrantReference(ctx, string(s.protocol), credential)
	if err != nil || viewer == nil || viewer.ID != req.Viewer.ID || ref == "" {
		return 0, "", false
	}
	binding := lazyHash(authenticatedFileToken(credential, viewer.ID, req))
	s.broker.mu.Lock()
	entry := s.broker.lazySessions[binding]
	s.broker.mu.Unlock()
	if entry.id == "" || entry.expires <= s.broker.deps.Now().UnixMilli() {
		return 0, "", false
	}
	access := frontend.SessionAccess{Viewer: viewer, Device: req.Device, Protocol: s.protocol}
	active, viewer, err := s.broker.accessSessionBinding(ctx, access, entry.id, true, false)
	if err != nil || active.public.Item != req.Item || active.format != frontend.StreamDirect ||
		active.caps.Remote != req.Caps.Remote || active.originalFailure || active.originalReplaced ||
		!s.broker.currentItemPolicy(ctx, viewer, active) {
		return 0, "", false
	}
	return playback.WebDAVFileMetadata(active.playID)
}

func (s *lazyStreams) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	mediasafety.SetHeaders(w)
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.NotFound(w, r)
		return
	}
	rest, ok := strings.CutPrefix(r.URL.Path, frontend.LazyStreamPathPrefix)
	lineup := false
	if !ok {
		rest, ok = strings.CutPrefix(r.URL.Path, "/sessions/lineup/")
		lineup = ok
	}
	if !ok {
		http.NotFound(w, r)
		return
	}
	token, tail, ok := strings.Cut(rest, "/")
	channel := ""
	if lineup {
		encoded, remaining, found := strings.Cut(tail, "/")
		decoded, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
		if !found || err != nil || len(decoded) == 0 || len(decoded) > 512 || base64.RawURLEncoding.EncodeToString(decoded) != encoded {
			http.NotFound(w, r)
			return
		}
		channel, tail = string(decoded), remaining
	}
	if !ok || token == "" || len(tail) > 1024 || !validLazyTail(tail) {
		http.NotFound(w, r)
		return
	}
	hash := lazyHash(token)
	ctx := r.Context()
	var viewerID, expires int64
	var reference, raw, tokenPeer string
	var err error
	redeem := false
	stateless := s.statelessLinks && strings.HasPrefix(token, lazyLinkPrefix)
	ticketed := s.directTickets != nil && !lineup && tail == "file" && strings.HasPrefix(token, lazyDirectPrefix)
	var queued lazyWrite
	var pending bool
	if s.broker.lazyWrites != nil {
		queued, pending = s.broker.lazyWrites.Pending(hash)
		pending = pending && queued.surface.protocol == s.protocol && s.broker.deps.Now().Before(queued.expires)
	}
	if stateless {
		ticket, openErr := s.openDirectTicket(lazyLinkPrefix, token)
		viewerID, reference, raw, expires = ticket.Viewer, ticket.Reference, string(ticket.Request), ticket.Expires
		err = openErr
		tokenPeer = ticket.Peer
		if ticket.Binding != "" {
			hash = ticket.Binding
		}
	} else if pending {
		viewerID, reference, raw, expires = queued.viewer, queued.reference, queued.raw, queued.expires.UnixMilli()
	} else if ticketed {
		ticket, openErr := s.openDirectTicket(lazyDirectPrefix, token)
		if openErr == nil {
			viewerID, reference, raw, expires = ticket.Viewer, ticket.Reference, string(ticket.Request), ticket.Expires
			err = s.db.QueryRowContext(ctx, `SELECT expires FROM sessions_lazy_streams WHERE hash=? AND protocol=? AND viewer_id=? AND grant_reference=?`, hash, string(s.protocol), viewerID, reference).Scan(&expires)
			if errors.Is(err, sql.ErrNoRows) {
				expires, redeem, err = ticket.Expires, !s.statelessLinks, nil
			}
		} else {
			err = openErr
		}
	} else {
		err = s.db.QueryRowContext(ctx, `SELECT viewer_id,grant_reference,request,expires FROM sessions_lazy_streams WHERE hash=? AND protocol=?`, hash, string(s.protocol)).Scan(&viewerID, &reference, &raw, &expires)
	}
	if err != nil || expires <= s.broker.deps.Now().UnixMilli() || s.grants.ValidateGrantReference(ctx, string(s.protocol), reference, viewerID) != nil {
		http.NotFound(w, r)
		return
	}
	if tokenPeer != "" {
		peer, _, err := xtreamBinding(r, "")
		if err != nil || peer != tokenPeer {
			http.NotFound(w, r)
			return
		}
	}
	viewer, err := s.broker.deps.ActiveViewer(ctx, viewerID)
	if err != nil || viewer == nil {
		http.NotFound(w, r)
		return
	}
	var stored struct {
		frontend.PlanRequest
		HLS    *frontend.StreamRequest `json:"_lazyHLS,omitempty"`
		Lineup bool                    `json:"_lazyLineup,omitempty"`
	}
	if json.Unmarshal([]byte(raw), &stored) != nil || stored.Protocol != s.protocol || stored.Device.ID == "" {
		http.NotFound(w, r)
		return
	}
	if stored.Lineup != lineup || (lineup && (s.protocol != "m3u" || stored.Item != 0 || stored.Channel != "" || stored.HLS != nil)) {
		http.NotFound(w, r)
		return
	}
	req := stored.PlanRequest
	req.Caps.StaticRead, _ = r.Context().Value(staticReadKey{}).(bool)
	binding := hash
	if lineup {
		req.Channel = channel
		binding = hash + "/" + base64.RawURLEncoding.EncodeToString([]byte(channel))
	}
	if stored.HLS != nil && (stored.HLS.Format != frontend.StreamHLS || stored.HLS.Position < 0 || stored.HLS.SegmentDuration < 0 || req.Channel != "") {
		http.NotFound(w, r)
		return
	}

	if s.clientIP != nil {
		if ip, ok := s.clientIP(r); ok && ip.IsValid() && !ip.IsUnspecified() && !ip.IsMulticast() {
			req.Caps.ClientIP = ip.Unmap().String()
			req.Caps.Remote = !s.playbackLAN(ip)
		} else {
			req.Caps.ClientIP = ""
			req.Caps.Remote = true
		}
	} else {
		req.Caps.Remote = s.remote(r)
	}
	confirm := s.broker.confirmCurrent
	if (s.statelessLinks || ticketed) && r.Method == http.MethodHead {
		confirm = func(ctx context.Context, u *core.Viewer, caps core.ClientCaps) (*core.Viewer, error) {
			return s.broker.confirmPreview(ctx, u, caps, false)
		}
	}
	req.Viewer = viewer
	reportFailure := func(err error, title *core.Title) {
		if r.Method == http.MethodGet {
			s.broker.reportPlaybackFailure(ctx, "delivery", req, title, err, time.Time{})
		}
	}

	fresh, err := confirm(ctx, viewer, req.Caps)
	if err != nil || (req.Item == 0) == (req.Channel == "") {
		reportFailure(err, nil)
		http.NotFound(w, r)
		return
	}
	viewer = fresh
	req.Viewer = viewer
	if req.Channel != "" {
		if !strings.HasPrefix(tail, "live/") || s.broker.deps.Live == nil || s.broker.deps.Live.Allowed(core.WithLiveApp(ctx, string(s.protocol)), viewer, req.Channel) != nil {
			http.NotFound(w, r)
			return
		}
	} else {
		// Missing cache facts fail closed rather than causing network lookups on
		// every range request.
		if (stored.HLS == nil && tail != "file") || (stored.HLS != nil && !strings.HasPrefix(tail, "hls/")) || s.broker.deps.MediaLookup == nil {
			http.NotFound(w, r)
			return
		}
		lookup := s.broker.deps.MediaLookup
		s.broker.mu.Lock()
		existingID := s.broker.lazySessions[binding].id
		s.broker.mu.Unlock()
		access := frontend.SessionAccess{Viewer: viewer, Device: req.Device, Protocol: s.protocol}
		if existingID != "" && s.broker.deps.CurrentMediaLookup != nil {
			if _, _, err := s.broker.access(ctx, access, existingID); err == nil {
				lookup = s.broker.deps.CurrentMediaLookup
			}
		}
		title, err := lookup(core.WithLiveApp(ctx, string(req.Protocol)), viewer, req.Device, req.Item)
		if err == nil && (title == nil || title.Key != req.Item) {
			err = core.ErrNotFound
		}
		if err == nil && s.broker.titleUnreleased(ctx, title) {
			err = &core.UnreleasedError{Title: title.Title, Date: title.Released}
		}
		if err != nil {
			reportFailure(err, title)
			http.NotFound(w, r)
			return
		}
	}
	fileHead := r.Method == http.MethodHead && req.Item != 0 && stored.HLS == nil
	if r.Method == http.MethodHead {
		if expires <= s.broker.deps.Now().UnixMilli() || s.grants.ValidateGrantReference(ctx, string(s.protocol), reference, viewerID) != nil {
			http.NotFound(w, r)
			return
		}
		if fileHead {
			s.broker.mu.Lock()
			id := s.broker.lazySessions[binding].id
			s.broker.mu.Unlock()
			access := frontend.SessionAccess{Viewer: viewer, Device: req.Device, Protocol: s.protocol}
			if existing, _, err := s.broker.access(ctx, access, id); err == nil && existing.format == frontend.StreamDirect && req.Caps.Remote == existing.caps.Remote {
				if existing.originalReplaced && r.URL.Query().Get("sourceRevision") != existing.sourceETag {
					w.Header().Set("Cache-Control", "no-store")
					w.WriteHeader(http.StatusConflict)
					return
				}
				s.serveFileHead(w, r, existing.public.MediaPath)
				return
			}
		}
		// MediaBrowser clients use a cold HEAD as a file probe. Resolve it
		// on demand so Content-Length comes from the same source as GET.
		// Other cold HEAD requests remain capability or playlist probes.
		if !fileHead || (s.protocol != "jellyfin" && s.protocol != "emby") {
			if (req.Channel != "" && !liveEntryTail(tail)) || (stored.HLS != nil && tail != "hls/master.m3u8") {
				s.broker.mu.Lock()
				id := s.broker.lazySessions[binding].id
				s.broker.mu.Unlock()
				access := frontend.SessionAccess{Viewer: viewer, Device: req.Device, Protocol: s.protocol}
				if existing, _, err := s.broker.access(ctx, access, id); id == "" || err != nil || (req.Caps.Remote && !existing.caps.Remote) {
					http.NotFound(w, r)
					return
				}
			} else if req.Channel != "" && tail == "live/stream.ts" {
				w.Header().Set("Content-Type", "video/mp2t")
			} else if stored.HLS != nil {
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			} else if req.Item != 0 {
				w.Header().Set("Accept-Ranges", "bytes")
			}
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusOK)
			return
		}
	}
	if redeem {
		if s.listedTicketVersions != nil && req.Version != "" && req.Intent.ExactVersion {
			scope := frontend.VersionScope{Viewer: viewer, Device: req.Device, Protocol: s.protocol, Caps: req.Caps}
			if _, err := s.listedTicketVersions.ResolveListed(ctx, scope, req.Item, req.Version); err != nil {
				http.NotFound(w, r)
				return
			}
		}
		now := s.broker.deps.Now()
		if now.UnixMilli() >= expires {
			http.Error(w, "playback unavailable", http.StatusServiceUnavailable)
			return
		}
		if s.queuesLazy() {
			err = s.queueLazy(ctx, lazyWrite{surface: s, token: token, reference: reference, viewer: viewerID, request: req, raw: raw, at: now, expires: time.UnixMilli(expires)})
		} else {
			err = s.persistLazy(ctx, token, reference, viewerID, req, raw, now, time.UnixMilli(expires), false, false, true, "")
		}
		if err != nil {
			markViewerCapacity(w, err)
			http.Error(w, "playback unavailable", http.StatusServiceUnavailable)
			return
		}
	}

	// Reserve before opening a source. Stuck dependencies retain a slot, so
	// they cannot create an unbounded number of heartbeat goroutines.
	if !fileHead && !s.broker.reserveLazyHeartbeat() {
		http.Error(w, "playback unavailable", http.StatusServiceUnavailable)
		return
	}
	heartbeatOwned := !fileHead
	defer func() {
		if heartbeatOwned {
			s.broker.releaseLazyHeartbeat()
		}
	}()
	if s.protocol == "xtream" {
		target := strconv.FormatInt(int64(req.Item), 10) + "/" + req.Channel
		if stateless && (tail == "file" || tail == "hls/master.m3u8" || liveEntryTail(tail)) {
			if err := s.prepareXtreamConnection(r, reference, viewerID, target, req.Device.ID); err != nil {
				frontend.WriteAppConnectionError(w, r, err)
				return
			}
		}
		streamCtx, release, err := s.acquireXtreamConnection(r, reference, viewerID, target)
		if err != nil {
			http.Error(w, "Connection limit reached", http.StatusTooManyRequests)
			return
		}
		defer release()
		ctx = streamCtx
		r = r.WithContext(ctx)
	}
	unlock, err := s.broker.gates.Acquire(ctx, "lazy/"+hash)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer func() { unlock() }()
	if s.protocol == "webdav" && s.pendingWebDAVRetirement(hash) {
		http.NotFound(w, r)
		return
	}
	if s.grants.ValidateGrantReference(ctx, string(s.protocol), reference, viewerID) != nil {
		http.NotFound(w, r)
		return
	}
	s.broker.mu.Lock()
	for key, entry := range s.broker.lazySessions {
		if entry.id != "" && s.broker.sessions[entry.id] == nil {
			delete(s.broker.lazySessions, key)
		}
	}
	id := s.broker.lazySessions[binding].id
	s.broker.mu.Unlock()
	access := frontend.SessionAccess{Viewer: viewer, Device: req.Device, Protocol: s.protocol}
	var existingLive, existingHLS *brokerSession
	progressive := (s.protocol == "stremio" || s.protocol == "xtream") && req.Intent.Options.Protocol == core.ProtocolHTTP
	var decision core.DecisionKind
	if id != "" {
		if existing, _, err := s.broker.access(ctx, access, id); err != nil {
			id = ""
		} else if req.Caps.Remote != existing.caps.Remote {
			if err := s.broker.Stop(ctx, access, id); err != nil {
				http.NotFound(w, r)
				return
			}
			id = ""
		} else if req.Channel != "" && existing.live && existing.public.Channel == req.Channel {
			existingLive = existing
		} else if req.Channel != "" {
			id = ""
		} else if existing.originalReplaced && stored.HLS == nil && r.URL.Query().Get("sourceRevision") != existing.sourceETag {
			w.Header().Set("Cache-Control", "no-store")
			if r.Header.Get("Range") != "" || r.Header.Get("If-Range") != "" {
				w.Header().Set("X-Ether-Playback-Error", "source_replaced")
				w.WriteHeader(http.StatusConflict)
				return
			}
			target := *r.URL
			query := target.Query()
			query.Set("sourceRevision", existing.sourceETag)
			target.RawQuery = query.Encode()
			http.Redirect(w, r, target.RequestURI(), http.StatusTemporaryRedirect)
			return
		} else if stored.HLS != nil && existing.format == frontend.StreamHLS && !existing.live {
			existingHLS = existing
		} else {
			decision = existing.decision.Kind
		}
	}
	if req.Channel != "" && !liveEntryTail(tail) && id == "" {
		http.NotFound(w, r)
		return
	}
	if stored.HLS != nil && tail != "hls/master.m3u8" && existingHLS == nil {
		http.NotFound(w, r)
		return
	}
	opened := false
	reserved := false
	defer func() {
		if reserved {
			s.broker.releaseLazyCleanup()
		}
	}()
	if id == "" {
		if !s.broker.reserveLazyBinding(binding, viewerID) {
			if s.protocol != "webdav" || !s.evictIdleWebDAVBinding(ctx, viewerID) || !s.broker.reserveLazyBinding(binding, viewerID) {
				if s.protocol == "webdav" {
					frontend.SetPlaybackRetry(w, "viewer_capacity", 5)
				}
				reportFailure(core.ErrStreamLimit, nil)
				http.Error(w, "playback unavailable", http.StatusServiceUnavailable)
				return
			}
		}
		defer s.broker.releaseLazyBindingFlight(binding)
		if !s.broker.reserveLazyCleanup() {
			http.Error(w, "playback unavailable", http.StatusServiceUnavailable)
			return
		}
		reserved = true
		planCtx := ctx
		if r.Method == http.MethodGet {
			planCtx = core.WithPlaybackDelivery(ctx)
		}
		// Only media GETs from player surfaces can start a Play here. This
		// covers Stremio's native file and web HLS paths and MediaBrowser's
		// lazy and static stream routes. Link issuance and HEAD are probes.
		req.Intent.ViewerPlay = r.Method == http.MethodGet && req.Item != 0 &&
			(s.protocol == "stremio" || s.protocol == "jellyfin" || s.protocol == "emby")
		plan, err := s.broker.Plan(planCtx, req)
		if err != nil {
			s.writePlaybackError(w, r, err)
			return
		}
		decision = plan.Decision.Kind
		session, err := s.broker.Open(ctx, frontend.OpenRequest{Viewer: viewer, Device: req.Device, Protocol: s.protocol, PlanID: plan.ID})
		if err != nil {
			s.writePlaybackError(w, r, err)
			return
		}
		id = session.ID
		opened = true
		s.broker.mu.Lock()
		if s.broker.lazySessions == nil {
			s.broker.lazySessions = make(map[string]lazySession)
		}
		entry := lazySession{id: id, expires: expires, viewer: viewerID}
		if s.protocol == "webdav" || req.Caps.StaticRead {
			entry.idleSince = s.broker.deps.Now()
			s.broker.startPlanSweeperLocked()
		}
		s.broker.lazySessions[binding] = entry
		s.broker.mu.Unlock()
	}
	format := frontend.StreamDirect
	if req.Channel != "" || stored.HLS != nil {
		format = frontend.StreamHLS
	} else if progressive && (decision == core.DecisionTranscode || decision == core.DecisionRemux) {
		format = frontend.StreamHTTP
	}
	var path string
	if existingLive != nil {
		// Live sessions are already started; the scoped media handler below
		// revalidates current channel policy again before serving each resource.
		path = "/sessions/media/" + id + "/" + existingLive.grant + "/live/index.m3u8"
	} else if existingHLS != nil && tail != "hls/master.m3u8" {
		path = "/sessions/media/" + id + "/" + existingHLS.grant + "/master.m3u8"
	} else {
		stream := frontend.StreamRequest{Format: format, LazyStart: fileHead}
		if format == frontend.StreamDirect {
			revision := r.URL.Query().Get("sourceRevision")
			stream.ExpectedOriginalRevision = &revision
		}
		if stored.HLS != nil {
			stream = *stored.HLS
		}
		path, err = s.broker.StartStream(ctx, access, id, stream)
	}
	if err != nil {
		if opened {
			if s.discardOpened(ctx, access, id) {
				reserved = false // retry worker owns the reservation
			}
			s.broker.mu.Lock()
			delete(s.broker.lazySessions, binding)
			s.broker.mu.Unlock()
		}
		s.writePlaybackError(w, r, err)
		return
	}
	renewBinding := s.renewActiveBinding
	if format == frontend.StreamHLS || s.queuesLazy() {
		renewBinding = s.renewBindingIfDue
	}
	renew := func(ctx context.Context) error {
		if s.statelessLinks {
			return nil // New links have no row. Legacy links use their recorded expiry.
		}
		return renewBinding(ctx, hash, binding, reference, viewerID, id)
	}
	if expires <= s.broker.deps.Now().UnixMilli() || s.grants.ValidateGrantReference(ctx, string(s.protocol), reference, viewerID) != nil || renew(ctx) != nil {
		if opened {
			if s.discardOpened(ctx, access, id) {
				reserved = false // retry worker owns the reservation
			}
			s.broker.mu.Lock()
			delete(s.broker.lazySessions, binding)
			s.broker.mu.Unlock()
		}
		http.NotFound(w, r)
		return
	}
	if fileHead && !req.Caps.StaticRead {
		s.serveFileHead(w, r, path)
		return
	}
	// The scoped path remains internal; every client request must pass this
	// handler so revoking the issuing grant revokes the capability as well.
	streamCtx, cancelStream := context.WithCancel(ctx)
	unregister, ok := s.broker.registerLazyTransfer(binding, id, cancelStream)
	if !ok {
		cancelStream()
		if opened && s.discardOpened(ctx, access, id) {
			reserved = false // retry worker owns the reservation
		}
		http.NotFound(w, r)
		return
	}
	defer unregister()
	if fileHead {
		defer cancelStream()
		s.serveFileHead(w, r.WithContext(streamCtx), path)
		return
	}
	endFlight := func() {}
	var flightErr error
	if !s.statelessLinks {
		sourceHeader := capability.Header{HeaderScope: capability.HeaderScope{Namespace: "lazy-stream", ViewerID: viewerID, Surface: string(s.protocol)}, Digest: hash, ExpiresMillis: expires}
		targetHeader := capability.Header{HeaderScope: capability.HeaderScope{Namespace: brokerTransferNamespace, ViewerID: viewerID, Surface: string(s.protocol), DeviceID: req.Device.ID}, Digest: lazyHash(hash + "\x00" + id + "\x00" + rand.Text()), ExpiresMillis: s.broker.deps.Now().Add(2 * time.Hour).UnixMilli()}
		endFlight, flightErr = s.broker.beginLazyFlight(ctx, id, s.db, sourceHeader, targetHeader)
	}
	if flightErr != nil {
		cancelStream()
		if !errors.Is(flightErr, errTransferCommitUnknown) {
			if opened && s.discardOpened(ctx, access, id) {
				reserved = false // retry worker owns the reservation
			}
			if s.broker.deps.OnEventError != nil {
				s.broker.deps.OnEventError(flightErr)
			}
		}
		http.Error(w, "playback unavailable", http.StatusServiceUnavailable)
		return
	}
	defer endFlight()
	if reserved {
		s.broker.releaseLazyCleanup()
		reserved = false
	}
	done := make(chan struct{})
	heartbeatOwned = false
	go func() {
		defer close(done)
		defer s.broker.releaseLazyHeartbeat()
		s.heartbeatBinding(streamCtx, cancelStream, reference, viewerID, id, req, renew)
	}()
	defer func() {
		cancelStream()
		// Real dependencies honor context cancellation. A broken dependency
		// must not hold HTTP teardown forever; its slot remains reserved until
		// its worker actually exits.
		timer := time.NewTimer(time.Second)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
			if s.broker.deps.OnEventError != nil {
				s.broker.deps.OnEventError(errors.New("sessions: lazy heartbeat ignored cancellation; its capacity remains reserved until it exits or the process restarts"))
			}
		}
	}()
	clone := r.Clone(streamCtx)
	u := *r.URL
	u.Path = path
	if req.Channel != "" {
		u.Path = strings.TrimSuffix(path, "index.m3u8") + strings.TrimPrefix(tail, "live/")
	} else if stored.HLS != nil {
		u.Path = strings.TrimSuffix(path, "master.m3u8") + strings.TrimPrefix(tail, "hls/")
	}
	u.RawPath = ""
	clone.URL = &u
	unlock()
	unlock = func() {}
	if req.Channel != "" {
		depth := len(strings.Split(strings.TrimPrefix(tail, "live/"), "/")) - 1
		base := "./"
		if depth > 0 {
			base = strings.Repeat("../", depth)
		}
		s.broker.serveMediaAt(s.protocol, nil, w, clone, base)
	} else {
		s.broker.ServeMediaFor(s.protocol, w, clone)
	}
}

func (s *lazyStreams) serveFileHead(w http.ResponseWriter, r *http.Request, path string) {
	clone := r.Clone(r.Context())
	clone.URL.Path = path
	clone.URL.RawPath = ""
	w.Header().Set("Cache-Control", "no-store")
	s.broker.ServeMediaFor(s.protocol, w, clone)
}

func (s *lazyStreams) sourceGone(w http.ResponseWriter, r *http.Request) {
	serveSourceGone(s.broker.policy(s.protocol), w, r)
}

// writePlaybackError answers a static open. A missing file is Jellyfin's
// 404. Only a full encoder or admission slot stays 503, with Retry-After
// when the broker named a delay.
func (s *lazyStreams) writePlaybackError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, core.ErrVersionUnavailable) {
		w.Header().Set("X-Ether-Playback-Error", "version_unavailable")
	}
	if frontend.WritePlaybackSourceProblem(w, err, r.Header.Get("Accept-Language")) {
		return
	}
	if errors.Is(err, core.ErrVersionUnavailable) {
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusConflict)
		return
	}
	if frontend.WritePlaybackPending(w, err, r.Header.Get("Accept-Language")) {
		return
	}
	if errors.Is(err, core.ErrJobsBusy) {
		w.Header().Set("Retry-After", strconv.Itoa(core.JobsBusyRetrySeconds(err, 5)))
		w.Header().Set("X-Ether-Media-Error", "jobs_busy")
		http.Error(w, core.JobsBusyMessage(err), http.StatusServiceUnavailable)
		return
	}
	if (s.protocol == "webdav" || r.Context().Value(staticReadKey{}) == nil) && markViewerCapacity(w, err) {
		http.Error(w, "playback unavailable", http.StatusServiceUnavailable)
		return
	}
	var reqLang *core.RequiredAudioLanguageError
	if errors.As(err, &reqLang) {
		http.Error(w, reqLang.Error(), http.StatusUnprocessableEntity)
		return
	}
	if errors.Is(err, core.ErrNotFound) || errors.Is(err, core.ErrNotAvailable) || errors.Is(err, frontend.ErrSourceGone) {
		s.sourceGone(w, r)
		return
	}
	if errors.Is(err, core.ErrArchiveUnstreamable) {
		http.Error(w, "This archive format or compression method cannot be streamed.", http.StatusUnprocessableEntity)
		return
	}
	if errors.Is(err, core.ErrReleaseRejected) || errors.Is(err, core.ErrArticleMissing) || errors.Is(err, core.ErrArticleCorrupt) {
		http.Error(w, "The source is incomplete or cannot be played.", http.StatusUnprocessableEntity)
		return
	}
	var capacity *frontend.TranscodeCapacityError
	var busy *frontend.SessionBusyError
	var retry time.Duration
	if errors.As(err, &capacity) && capacity != nil {
		retry = capacity.RetryAfter
	} else if errors.As(err, &busy) && busy != nil {
		retry = busy.RetryAfter
	}
	if retry > 0 {
		seconds := int64(retry / time.Second)
		if retry%time.Second != 0 {
			seconds++
		}
		w.Header().Set("Retry-After", strconv.FormatInt(seconds, 10))
	}
	if msg := frontend.VideoEncoderCapacityMessage(err, r.Header.Get("Accept-Language")); msg != "" {
		http.Error(w, msg, http.StatusServiceUnavailable)
		return
	}
	http.Error(w, "playback unavailable", http.StatusServiceUnavailable)
}

// markViewerCapacity marks a full viewer or transfer quota as retryable. It
// sets the headers only; the caller writes the 503. The 409 conflicts for
// replaced or unavailable sources stay separate.
func markViewerCapacity(w http.ResponseWriter, err error) bool {
	var capacity *capability.CapacityError
	if !errors.As(err, &capacity) {
		return false
	}
	frontend.SetPlaybackRetry(w, "viewer_capacity", 5)
	return true
}

func serveSourceGone(policy core.SessionPolicy, w http.ResponseWriter, r *http.Request) {
	if policy.PlainSourceGone {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusNotFound)
		if r.Method != http.MethodHead {
			_, _ = io.WriteString(w, "Error processing request.")
		}
		return
	}
	http.NotFound(w, r)
}

// Once all slots are held (including by dependencies that ignored cancellation),
// new transfers fail closed with 503 until a worker exits or the process restarts.
const maxLazyHeartbeats = 1024

type lazyTransfer struct{ _ byte }

func (b *Broker) registerLazyTransfer(binding, id string, cancel context.CancelFunc) (func(), bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || b.sessions[id] == nil {
		return nil, false
	}
	if b.lazyTransfers == nil {
		b.lazyTransfers = make(map[string]map[*lazyTransfer]context.CancelFunc)
	}
	if b.lazyTransfers[id] == nil {
		b.lazyTransfers[id] = make(map[*lazyTransfer]context.CancelFunc)
	}
	session := b.sessions[id].public
	idleTracked := session.Protocol == "webdav" || session.StaticRead
	key := &lazyTransfer{}
	b.lazyTransfers[id][key] = cancel
	return func() {
		b.mu.Lock()
		delete(b.lazyTransfers[id], key)
		if len(b.lazyTransfers[id]) == 0 {
			delete(b.lazyTransfers, id)
			if entry, ok := b.lazySessions[binding]; idleTracked && ok && entry.id == id && !entry.redirected {
				entry.idleSince = b.deps.Now()
				b.lazySessions[binding] = entry
			}
		}
		b.mu.Unlock()
	}, true
}

func (b *Broker) reserveLazyHeartbeat() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || b.lazyHeartbeatCount >= maxLazyHeartbeats {
		return false
	}
	b.lazyHeartbeatCount++
	return true
}

func (b *Broker) releaseLazyHeartbeat() {
	b.mu.Lock()
	b.lazyHeartbeatCount--
	b.mu.Unlock()
}

func (s *lazyStreams) heartbeatBinding(ctx context.Context, cancel context.CancelFunc, reference string, viewerID int64, id string, req frontend.PlanRequest, renew func(context.Context) error) {
	interval := min(time.Minute, s.ttl/3)
	var ticks <-chan time.Time
	var stop func()
	if s.newHeartbeat != nil {
		ticks, stop = s.newHeartbeat(interval)
	} else {
		ticker := time.NewTicker(interval)
		ticks, stop = ticker.C, ticker.Stop
	}
	defer stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			viewer, err := s.broker.deps.ActiveViewer(ctx, viewerID)
			if _, confirmErr := s.broker.confirmCurrent(ctx, viewer, req.Caps); err != nil || viewer == nil || s.grants.ValidateGrantReference(ctx, string(s.protocol), reference, viewerID) != nil || confirmErr != nil {
				cancel()
				return
			}
			access := frontend.SessionAccess{Viewer: viewer, Device: req.Device, Protocol: s.protocol}
			if _, _, err = s.broker.access(ctx, access, id); err != nil {
				cancel()
				return
			}
			if req.Channel != "" {
				if s.broker.deps.Live == nil || s.broker.deps.Live.Allowed(core.WithLiveApp(ctx, string(s.protocol)), viewer, req.Channel) != nil {
					cancel()
					return
				}
			} else {
				if s.broker.deps.MediaLookup == nil {
					cancel()
					return
				}
				lookup := s.broker.deps.CurrentMediaLookup
				if lookup == nil {
					lookup = s.broker.deps.MediaLookup
				}
				title, err := lookup(core.WithLiveApp(ctx, string(req.Protocol)), viewer, req.Device, req.Item)
				if err != nil || title == nil || title.Key != req.Item || s.broker.titleUnreleased(ctx, title) {
					cancel()
					return
				}
			}
			if renew(ctx) != nil {
				cancel()
				return
			}
		}
	}
}

func (s *lazyStreams) renewBindingIfDue(ctx context.Context, hash, binding, reference string, viewerID int64, sessionID string) error {
	if !s.bindingRenewalDue(binding, sessionID) {
		return ctx.Err()
	}
	unlock, err := s.broker.gates.Acquire(ctx, "lazy-renew/"+hash)
	if err != nil {
		return err
	}
	defer unlock()
	if !s.bindingRenewalDue(binding, sessionID) {
		return ctx.Err()
	}
	return s.renewActiveBinding(ctx, hash, binding, reference, viewerID, sessionID)
}

func (s *lazyStreams) renewActiveBinding(ctx context.Context, hash, binding, reference string, viewerID int64, sessionID string) error {
	now := s.broker.deps.Now()
	until := now.Add(s.ttl)
	if expiring, ok := s.grants.(interface {
		GrantReferenceExpiry(context.Context, string, string, int64) (time.Time, error)
	}); ok {
		grantExpiry, err := expiring.GrantReferenceExpiry(ctx, string(s.protocol), reference, viewerID)
		if err != nil {
			return err
		}
		if !grantExpiry.IsZero() && grantExpiry.Before(until) {
			until = grantExpiry
		}
	}
	if !until.After(now) {
		return core.ErrUnauthorized
	}
	if s.queuesLazy() {
		if pending, ok := s.broker.lazyWrites.Pending(hash); ok && pending.reference == reference && pending.viewer == viewerID {
			// The pending admission already carries its full initial lifetime.
			return nil
		}
		var current bool
		if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM capability_headers WHERE namespace='lazy-stream' AND digest=? AND viewer_id=? AND surface=? AND expires>?)`,
			hash, viewerID, string(s.protocol), now.UnixMilli()).Scan(&current); err != nil {
			return err
		}
		if !current {
			return core.ErrUnauthorized
		}
		if !s.broker.deliveryWrites.Enqueue("lazy-renew/"+hash, func(ctx context.Context) error {
			return s.persistActiveBinding(ctx, hash, binding, reference, viewerID, sessionID, now, until)
		}) {
			return core.ErrNotAvailable
		}
		s.cacheBindingRenewal(binding, sessionID, now, until, false)
		return nil
	}
	return s.persistActiveBinding(ctx, hash, binding, reference, viewerID, sessionID, now, until)
}

func (s *lazyStreams) persistActiveBinding(ctx context.Context, hash, binding, reference string, viewerID int64, sessionID string, now, until time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `UPDATE sessions_lazy_capacity SET used=used WHERE id=1`); err != nil {
		return err
	}
	if err = s.renewHeader(ctx, tx, hash, viewerID, until.UnixMilli(), now.UnixMilli()); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE sessions_lazy_streams SET expires=? WHERE hash=? AND protocol=? AND viewer_id=? AND grant_reference=? AND expires>?`, until.UnixMilli(), hash, string(s.protocol), viewerID, reference, now.UnixMilli())
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return core.ErrUnauthorized
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.cacheBindingRenewal(binding, sessionID, now, until, true)
	return nil
}

func (s *lazyStreams) cacheBindingRenewal(binding, sessionID string, now, until time.Time, saved bool) {
	s.broker.mu.Lock()
	defer s.broker.mu.Unlock()
	if entry, ok := s.broker.lazySessions[binding]; ok && entry.id == sessionID {
		if saved {
			entry.expires = max(entry.expires, until.UnixMilli())
		}
		next := now.Add(min(time.Minute, until.Sub(now)/3))
		if next.After(entry.renewAfter) {
			entry.renewAfter = next
		}
		s.broker.lazySessions[binding] = entry
	}
}

func (s *lazyStreams) bindingRenewalDue(binding, id string) bool {
	s.broker.mu.Lock()
	entry := s.broker.lazySessions[binding]
	s.broker.mu.Unlock()
	return entry.id != id || !s.broker.deps.Now().Before(entry.renewAfter)
}

func validLazyTail(tail string) bool {
	if tail == "file" {
		return true
	}
	if !strings.HasPrefix(tail, "live/") && !strings.HasPrefix(tail, "hls/") {
		return false
	}
	for _, part := range strings.Split(tail, "/") {
		if part == "" || part == "." || part == ".." || strings.ContainsAny(part, "\\\x00\r\n") {
			return false
		}
	}
	return true
}

// discardOpened rolls back a session that this request just opened, even when
// its viewer is no longer active. It only operates on the matching local
// session and takes the same ownership gate as normal stop operations.
func (s *lazyStreams) discardOpened(ctx context.Context, access frontend.SessionAccess, id string) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.broker.lazyCleanupWait)
	defer cancel()
	s.broker.mu.Lock()
	entry := s.broker.sessions[id]
	if entry == nil || access.Viewer == nil || entry.public.ViewerID != access.Viewer.ID || entry.public.Protocol != access.Protocol || entry.public.Device.ID != access.Device.ID {
		s.broker.mu.Unlock()
		return false
	}
	cleanup := lazyCleanupEntry{session: entry, viewerID: access.Viewer.ID, deviceID: access.Device.ID, protocol: access.Protocol, clientID: entry.clientID}
	s.broker.mu.Unlock()
	if s.broker.attemptLazyCleanup(ctx, cleanup) {
		return false
	}
	return s.broker.queueLazyCleanup(id, cleanup)
}

// Renewal extends an in-use capability without adding a reservation. Current
// policy and source-grant lifetime are checked before this transaction.
func (s *lazyStreams) renewHeader(ctx context.Context, tx *sql.Tx, hash string, viewer, until, now int64) error {
	h := capability.Header{HeaderScope: capability.HeaderScope{Namespace: "lazy-stream", ViewerID: viewer, Surface: string(s.protocol)}, Digest: hash, ExpiresMillis: until}
	renewed, err := capability.RenewHeaderInTx(ctx, s.db, tx, h, now)
	if err != nil {
		return err
	}
	if !renewed {
		return core.ErrUnauthorized
	}
	return nil
}

// liveEntryTail is a path that may open a lazy live session: the HLS playlist,
// or the continuous MPEG-TS stream for IPTV apps that request ".ts".
func liveEntryTail(tail string) bool {
	return tail == "live/index.m3u8" || tail == "live/stream.ts"
}
