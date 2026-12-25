package admin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/clientnet"
	"github.com/braedonsaunders/ether/internal/identity"
)

func writePasswordError(w http.ResponseWriter, err error, fallback string) {
	if errors.Is(err, identity.ErrPasswordTooShort) {
		writeError(w, 400, "invalid", "password must be at least 12 characters")
		return
	}
	writeError(w, 400, "invalid", fallback)
}

type localLogin struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

func (h *Handler) readLocalLogin(w http.ResponseWriter, r *http.Request) (localLogin, bool) {
	controller := http.NewResponseController(w)
	_ = controller.SetReadDeadline(time.Now().Add(5 * time.Second))
	select {
	case h.loginBodySlots <- struct{}{}:
		defer func() { <-h.loginBodySlots }()
	default:
		writeError(w, 503, "unavailable", "sign in unavailable")
		return localLogin{}, false
	}
	if !csrfOK(r) {
		writeError(w, 403, "csrf", "request rejected")
		return localLogin{}, false
	}
	if h.deps.LocalIdentity == nil || h.deps.IdentityGrants == nil || h.deps.IdentityLimiter == nil {
		writeError(w, 503, "unavailable", "sign in unavailable")
		return localLogin{}, false
	}
	var body localLogin
	if decodeLoginJSON(w, r, &body) != nil {
		writeError(w, 400, "invalid", "invalid request")
		return localLogin{}, false
	}
	_ = controller.SetReadDeadline(time.Time{})
	return body, true
}

func (h *Handler) localLogin(w http.ResponseWriter, r *http.Request, surface string) {
	body, ok := h.readLocalLogin(w, r)
	if !ok {
		return
	}
	ip, _ := identity.ClientNet(r, h.proxyPrefixes()...)
	appName := "Ether viewer portal"
	if surface == "owner" {
		appName = "Ether console"
	}
	attempt, allowed, _, err := h.deps.IdentityLimiter.AdmitPassword(identity.WithRateLimitApp(r.Context(), appName), body.Username, ip)
	if err != nil || !allowed {
		h.emitLoginFailed(body.Username, "password", "rate_limited", "Ether browser", "Web", ip.String())
		writeError(w, 429, "rate_limit", "try again later")
		return
	}
	unavailable := func(err error) bool {
		if !errors.Is(err, frontend.ErrIdentityUnavailable) && !errors.Is(err, identity.ErrNotJudged) {
			return false
		}
		if errors.Is(err, identity.ErrNotJudged) {
			attempt.Refund(r.Context())
		}
		h.emitLoginFailed(body.Username, "password", "unavailable", "Ether browser", "Web", ip.String())
		writeError(w, 503, "unavailable", "Sign-in is temporarily unavailable. Try again later.")
		return true
	}
	viewerID, identityID, err := h.deps.LocalIdentity.SignInPassword(r.Context(), body.Username, body.Password)
	if unavailable(err) {
		return
	}
	if err != nil {
		h.emitLoginFailed(body.Username, "password", "invalid_credentials", "Ether browser", "Web", ip.String())
		writeError(w, 401, "unauthorized", "invalid credentials")
		return
	}
	issue := h.deps.IdentityGrants.IssueLogin
	if surface == "owner" {
		issue = h.deps.IdentityGrants.IssueOwnerLogin
	}
	token, err := issue(r.Context(), viewerID, &identityID, surface, core.Device{Client: "Ether browser"})
	adminsLogin := false
	if err != nil && surface == "owner" && h.deps.Admins != nil {
		// Serialize membership checks and issuance with role changes.
		unlock, lockErr := h.deps.Admins.Lock(r.Context())
		if lockErr == nil {
			if h.isAdminsMember(r.Context(), viewerID) {
				token, err = h.deps.IdentityGrants.IssueLogin(r.Context(), viewerID, &identityID, adminsSurface, core.Device{Client: "Ether browser"})
				adminsLogin = err == nil
			}
			unlock()
		}
	}
	if unavailable(err) {
		return
	}
	if err != nil {
		h.emitLoginFailed(body.Username, "password", "grant_refused", "Ether browser", "Web", ip.String())
		writeError(w, 401, "unauthorized", "invalid credentials")
		return
	}
	if surface == "owner" && !adminsLogin {
		u, e := h.deps.IdentityGrants.Resolve(r.Context(), surface, token)
		if e != nil || !u.IsOwner {
			sum := sha256.Sum256([]byte(token))
			_ = h.deps.IdentityGrants.RevokeGrant(r.Context(), viewerID, hex.EncodeToString(sum[:]))
			h.emitLoginFailed(body.Username, "password", "not_owner", "Ether browser", "Web", ip.String())
			writeError(w, 401, "unauthorized", "invalid credentials")
			return
		}
		h.ownerCredentialChanged(r)
	}
	_ = h.deps.IdentityLimiter.ResetIdentity(r.Context(), body.Username, ip)
	h.emitLoginSucceeded(viewerID, body.Username, "password", "Ether browser", "Web", ip.String())
	writeJSON(w, 200, map[string]any{"token": token})
}

func (h *Handler) emitLoginSucceeded(viewerID int64, username, method, client, platform, remoteIP string) {
	if h == nil || h.deps.EventBus == nil {
		return
	}
	_ = h.deps.EventBus.PublishTyped(events.EventAuthLoginSucceeded, events.AuthLoginSucceededPayload{
		ViewerID: viewerID,
		Username: username,
		Method:   method,
		Client:   client,
		Platform: platform,
		RemoteIP: remoteIP,
	}, events.WithSource("admin.auth"), events.WithCorrelation(events.Correlation{ViewerID: viewerID}))
}

func (h *Handler) emitLoginFailed(username, method, reason, client, platform, remoteIP string) {
	if h == nil || h.deps.EventBus == nil {
		return
	}
	_ = h.deps.EventBus.PublishTyped(events.EventAuthLoginFailed, events.AuthLoginFailedPayload{
		Username: username,
		Method:   method,
		Reason:   reason,
		Client:   client,
		Platform: platform,
		RemoteIP: remoteIP,
	}, events.WithSource("admin.auth"))
}

// ownerCredentialChanged tells the app an owner credential may have changed.
func (h *Handler) ownerCredentialChanged(r *http.Request) {
	if h.deps.OwnerCredentialChanged != nil {
		h.deps.OwnerCredentialChanged(r.Context())
	}
}
func (h *Handler) handleOwnerReset(w http.ResponseWriter, r *http.Request) {
	if !csrfOK(r) || !sameOrigin(r) {
		writeError(w, 403, "csrf", "request rejected")
		return
	}
	controller := http.NewResponseController(w)
	if err := controller.SetReadDeadline(time.Now().Add(5 * time.Second)); err == nil {
		defer controller.SetReadDeadline(time.Time{})
	}
	select {
	case h.loginBodySlots <- struct{}{}:
		defer func() { <-h.loginBodySlots }()
	default:
		writeError(w, 503, "unavailable", "too many sign-in requests")
		return
	}
	h.deps.OwnerReset(w, r)
}

func (h *Handler) handleLocalOwnerLogin(w http.ResponseWriter, r *http.Request) {
	h.localLogin(w, r, "owner")
}
func (h *Handler) handleLocalViewerLogin(w http.ResponseWriter, r *http.Request) {
	h.localLogin(w, r, "viewer-portal")
}
func (h *Handler) handleLocalSetup(w http.ResponseWriter, r *http.Request) {
	if !csrfOK(r) || !h.setupAccess(r, h.setupClosed(r)) {
		writeError(w, 403, "forbidden", "setup is local only")
		return
	}
	if h.deps.LocalIdentity == nil || h.deps.RefreshViewers == nil {
		writeError(w, 503, "unavailable", "setup unavailable")
		return
	}
	var body localLogin
	if decodeJSON(r, &body) != nil {
		writeError(w, 400, "invalid", "invalid request")
		return
	}
	_, err := h.deps.LocalIdentity.CreateOwner(r.Context(), body.Username, body.Password)
	if err != nil {
		writePasswordError(w, err, "could not create owner")
		return
	}
	if err = h.deps.RefreshViewers(r.Context()); err != nil {
		writeError(w, 500, "unavailable", "could not refresh viewers")
		return
	}
	h.localLoginBody(w, r, body)
}
func (h *Handler) localLoginBody(w http.ResponseWriter, r *http.Request, body localLogin) {
	viewerID, identityID, err := h.deps.LocalIdentity.Authenticate(r.Context(), body.Username, body.Password)
	if err != nil || h.deps.IdentityGrants == nil {
		writeError(w, 500, "unavailable", "sign in unavailable")
		return
	}
	token, err := h.deps.IdentityGrants.IssueOwnerLogin(r.Context(), viewerID, &identityID, "owner", core.Device{Client: "Ether browser"})
	if err != nil {
		writeError(w, 500, "unavailable", "sign in unavailable")
		return
	}
	h.ownerCredentialChanged(r)
	writeJSON(w, 200, map[string]any{"token": token})
}
func (h *Handler) portalViewer(r *http.Request) (*core.Viewer, error) {
	if h.deps.IdentityGrants == nil {
		return nil, core.ErrUnauthorized
	}
	return h.deps.IdentityGrants.Resolve(r.Context(), "viewer-portal", tokenFromRequest(r))
}
func (h *Handler) handleMe(w http.ResponseWriter, r *http.Request) {
	u, err := h.portalViewer(r)
	if err != nil {
		writeError(w, 401, "unauthorized", "sign in required")
		return
	}
	localOn, plexOn := h.portalSignInMethods(h.deps.Config.Read().Plex.Claimed)
	needsSetup := (!plexOn || u.PlexID == 0) && (h.deps.LocalIdentity == nil || !h.deps.LocalIdentity.IsProviderViewer(r.Context(), u.ID))
	username := u.Username
	if needsSetup && localOn {
		ready, err := h.deps.LocalIdentity.HasPassword(r.Context(), u.ID)
		if err != nil {
			writeError(w, 503, "unavailable", "sign in unavailable")
			return
		}
		needsSetup = !ready
		if needsSetup {
			// A cleared password retains its sign-in name for the next reset.
			username, err = h.deps.LocalIdentity.LocalUsername(r.Context(), u.ID)
			if err != nil {
				writeError(w, 503, "unavailable", "sign in unavailable")
				return
			}
		}
	}
	body := map[string]any{
		"id": u.ID, "username": username, "title": u.Title, "needsSignInSetup": needsSetup,
	}
	if u.IsOwner {
		body["isOwner"] = true
	}
	if h.deps.HasSeasons != nil && h.deps.HasSeasons(r.Context()) {
		body["hasSeasons"] = true
	}
	writeJSON(w, 200, body)
}
func (h *Handler) handleApproveQuickConnect(w http.ResponseWriter, r *http.Request) {
	if !csrfOK(r) {
		writeError(w, 403, "csrf", "request rejected")
		return
	}
	u, err := h.portalViewer(r)
	if err != nil || h.deps.QuickConnect == nil || h.deps.IdentityLimiter == nil {
		writeError(w, 401, "unauthorized", "sign in required")
		return
	}
	var body struct {
		Code string `json:"code"`
	}
	if decodeJSON(r, &body) != nil {
		writeError(w, 400, "invalid", "invalid request")
		return
	}
	ip, _ := identity.ClientNet(r, h.proxyPrefixes()...)
	ok, err := h.deps.IdentityLimiter.Allow(identity.WithRateLimitApp(r.Context(), "Ether viewer portal"), "quickconnect", ip)
	if err != nil || !ok {
		writeError(w, 429, "rate_limit", "try again later")
		return
	}
	if err = h.deps.QuickConnect.Approve(r.Context(), body.Code, u.ID); err != nil {
		writeQuickConnectApproveError(w, err)
		return
	}
	writeJSON(w, 200, quickConnectApproval(r, h, body.Code, u.ID))
}

func writeQuickConnectApproveError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, frontend.ErrIdentityUnavailable):
		writeError(w, 503, "unavailable", "Sign-in is temporarily unavailable. Try again later.")
	case errors.Is(err, identity.ErrQuickConnectExpired):
		writeError(w, 400, "expired", "code expired")
	case errors.Is(err, identity.ErrQuickConnectUsed):
		writeError(w, 400, "used", "code already used")
	default:
		writeError(w, 400, "invalid", "invalid code")
	}
}

func quickConnectApproval(r *http.Request, h *Handler, code string, viewerID int64) map[string]any {
	out := map[string]any{"ok": true}
	target, err := h.deps.QuickConnect.ApprovedTarget(r.Context(), code, viewerID)
	if err != nil {
		return out
	}
	device := strings.TrimSpace(target.DeviceName)
	if device == "" {
		device = strings.TrimSpace(target.Product)
	}
	if device == "" {
		device = strings.TrimSpace(target.Client)
	}
	if device != "" {
		out["device"] = device
	}
	if app := strings.TrimSpace(target.Surface); app != "" {
		if !strings.HasPrefix(app, "plugin:") {
			out["app"] = app
		} else if h.deps.Frontends != nil {
			if infos, err := h.deps.Frontends.List(r.Context()); err == nil {
				for _, info := range infos {
					if string(info.Descriptor.ID) == app {
						out["app"] = info.Descriptor.Name
						break
					}
				}
			}
		}
	}
	return out
}

func (h *Handler) handlePortalPIN(w http.ResponseWriter, r *http.Request) {
	if !csrfOK(r) {
		writeError(w, 403, "csrf", "request rejected")
		return
	}
	if h.deps.SignIn == nil {
		writeError(w, 503, "unavailable", "sign in unavailable")
		return
	}
	origin, ok := clientnet.Origin(r, h.proxyPrefixes()...)
	if !ok {
		writeError(w, 400, "invalid_origin", "could not determine the sign-in address")
		return
	}
	id, code, url, err := h.deps.SignIn.StartPIN(r.Context(), origin.BaseURL("/ether/me"))
	if err != nil {
		writeError(w, 502, "plextv", "sign in unavailable")
		return
	}
	writeJSON(w, 200, map[string]any{"handle": h.portalPins.add(id), "code": code, "authUrl": url})
}
func (h *Handler) handlePortalPINPoll(w http.ResponseWriter, r *http.Request) {
	id, ok := h.portalPins.get(r.PathValue("handle"))
	if !ok || h.deps.SignIn == nil || h.deps.AuthenticatePlex == nil || h.deps.IdentityGrants == nil {
		writeError(w, 404, "expired", "sign in expired")
		return
	}
	token, err := h.deps.SignIn.PINToken(r.Context(), id)
	if err != nil {
		writeError(w, 502, "plextv", "sign in unavailable")
		return
	}
	if token == "" {
		writeJSON(w, 200, map[string]any{"done": false})
		return
	}
	h.portalPins.remove(r.PathValue("handle"))
	ip, _ := identity.ClientNet(r, h.proxyPrefixes()...)
	u, err := h.deps.AuthenticatePlex(r.Context(), token)
	if err != nil {
		h.emitLoginFailed("", "plex", "unauthorized", "Ether browser", "Web", ip.String())
		writeError(w, 401, "unauthorized", "sign in rejected")
		return
	}
	grant, err := h.deps.IdentityGrants.IssueLogin(r.Context(), u.ID, nil, "viewer-portal", core.Device{Client: "Ether browser"})
	if err != nil {
		h.emitLoginFailed(u.Username, "plex", "grant_refused", "Ether browser", "Web", ip.String())
		writeError(w, 401, "unauthorized", "sign in rejected")
		return
	}
	name := u.Username
	if name == "" {
		name = u.Title
	}
	h.emitLoginSucceeded(u.ID, name, "plex", "Ether browser", "Web", ip.String())
	writeJSON(w, 200, map[string]any{"done": true, "token": grant})
}

func (h *Handler) handleMeIdentities(w http.ResponseWriter, r *http.Request) {
	u, err := h.portalViewer(r)
	if err != nil || h.deps.LocalIdentity == nil {
		writeError(w, 401, "unauthorized", "sign in required")
		return
	}
	items, err := h.deps.LocalIdentity.Links(r.Context(), u.ID)
	if err != nil {
		writeError(w, 500, "unavailable", "unavailable")
		return
	}
	hasPassword, err := h.deps.LocalIdentity.HasPassword(r.Context(), u.ID)
	if err != nil {
		writeError(w, 500, "unavailable", "unavailable")
		return
	}
	writeJSON(w, 200, map[string]any{"identities": items, "hasPassword": hasPassword})
}
func (h *Handler) handleMePassword(w http.ResponseWriter, r *http.Request) {
	if !csrfOK(r) {
		writeError(w, 403, "csrf", "request rejected")
		return
	}
	u, err := h.portalViewer(r)
	if err != nil || h.deps.LocalIdentity == nil {
		writeError(w, 401, "unauthorized", "sign in required")
		return
	}
	var body struct {
		localLogin
		CurrentPassword string `json:"currentPassword"`
	}
	if decodeJSON(r, &body) != nil {
		writeError(w, 400, "invalid", "invalid request")
		return
	}
	if err = h.deps.LocalIdentity.ChangePassword(r.Context(), u.ID, body.Username, body.CurrentPassword, body.Password); err != nil {
		if errors.Is(err, identity.ErrCurrentPassword) {
			writeError(w, 400, "current_password", "enter your current password")
			return
		}
		writePasswordError(w, err, "could not set password")
		return
	}
	h.ownerCredentialChanged(r)
	writeJSON(w, 200, map[string]bool{"ok": true})
}
func (h *Handler) handleMeDevices(w http.ResponseWriter, r *http.Request) {
	u, err := h.portalViewer(r)
	if err != nil {
		writeError(w, 401, "unauthorized", "sign in required")
		return
	}
	items, err := h.deps.IdentityGrants.List(r.Context(), u.ID)
	if err != nil {
		writeError(w, 500, "unavailable", "unavailable")
		return
	}
	writeJSON(w, 200, map[string]any{"devices": items})
}
func (h *Handler) handleMeRevoke(w http.ResponseWriter, r *http.Request) {
	if !csrfOK(r) {
		writeError(w, 403, "csrf", "request rejected")
		return
	}
	u, err := h.portalViewer(r)
	if err != nil {
		writeError(w, 401, "unauthorized", "sign in required")
		return
	}
	var b struct {
		Hash string `json:"hash"`
	}
	if decodeJSON(r, &b) != nil {
		writeError(w, 400, "invalid", "invalid request")
		return
	}
	if err = h.deps.IdentityGrants.RevokeGrant(r.Context(), u.ID, b.Hash); err != nil {
		writeError(w, 400, "invalid", "invalid request")
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (h *Handler) handleOwnerQuickConnect(w http.ResponseWriter, r *http.Request) {
	access, _ := RequestAccess(r.Context())
	if !access.Owner || h.deps.QuickConnect == nil || h.deps.IdentityLimiter == nil {
		writeError(w, 403, "forbidden", "owner required")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, 400, "invalid", "invalid viewer")
		return
	}
	var body struct {
		Code string `json:"code"`
	}
	if decodeJSON(r, &body) != nil {
		writeError(w, 400, "invalid", "invalid request")
		return
	}
	ip, _ := identity.ClientNet(r, h.proxyPrefixes()...)
	ok, err := h.deps.IdentityLimiter.Allow(identity.WithRateLimitApp(r.Context(), "Ether console"), "quickconnect", ip)
	if err != nil || !ok {
		writeError(w, 429, "rate_limit", "try again later")
		return
	}
	if err = h.deps.QuickConnect.Approve(r.Context(), body.Code, id); err != nil {
		writeQuickConnectApproveError(w, err)
		return
	}
	writeJSON(w, 200, quickConnectApproval(r, h, body.Code, id))
}

func (h *Handler) handleInviteCreate(w http.ResponseWriter, r *http.Request) {
	if !csrfOK(r) {
		writeError(w, 403, "csrf", "request rejected")
		return
	}
	u, err := h.portalViewer(r)
	if err != nil || h.deps.Invites == nil {
		writeError(w, 401, "unauthorized", "sign in required")
		return
	}
	secret, err := h.deps.Invites.Create(r.Context(), u.ID)
	if err != nil {
		writeError(w, 500, "unavailable", "unavailable")
		return
	}
	writeJSON(w, 200, map[string]string{"url": h.inviteURL(secret)})
}
func (h *Handler) handleInviteRedeem(w http.ResponseWriter, r *http.Request) {
	if !csrfOK(r) {
		writeError(w, 403, "csrf", "request rejected")
		return
	}
	if h.deps.Invites == nil || h.deps.IdentityLimiter == nil {
		writeError(w, 503, "unavailable", "unavailable")
		return
	}
	ip, _ := identity.ClientNet(r, h.proxyPrefixes()...)
	ok, err := h.deps.IdentityLimiter.Allow(identity.WithRateLimitApp(r.Context(), "Ether viewer portal"), "invite", ip)
	if err != nil || !ok {
		writeError(w, 429, "rate_limit", "try again later")
		return
	}
	var body struct {
		Secret string `json:"secret"`
	}
	if decodeJSON(r, &body) != nil {
		writeError(w, 400, "invalid", "invalid request")
		return
	}
	token, err := h.deps.Invites.Redeem(r.Context(), body.Secret)
	if errors.Is(err, core.ErrUnauthorized) {
		writeError(w, 401, "invite_unavailable", "invalid invite")
		return
	}
	if err != nil {
		writeError(w, 503, "unavailable", "unavailable")
		return
	}
	writeJSON(w, 200, map[string]string{"token": token})
}

func (h *Handler) ownerIdentityManagement(w http.ResponseWriter, r *http.Request) {
	access, _ := RequestAccess(r.Context())
	if !access.Owner || h.deps.LocalIdentity == nil || h.deps.IdentityGrants == nil {
		writeError(w, 403, "forbidden", "owner required")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, 400, "invalid", "invalid viewer")
		return
	}
	read := r.Method == http.MethodGet || r.Method == http.MethodHead
	switch {
	case read && strings.HasSuffix(r.URL.Path, "/identities"):
		items, e := h.deps.LocalIdentity.Links(r.Context(), id)
		if e != nil {
			writeError(w, 500, "unavailable", "unavailable")
			return
		}
		writeJSON(w, 200, map[string]any{"identities": items})
	case read && strings.HasSuffix(r.URL.Path, "/devices"):
		items, e := h.deps.IdentityGrants.List(r.Context(), id)
		if e != nil {
			writeError(w, 500, "unavailable", "unavailable")
			return
		}
		writeJSON(w, 200, map[string]any{"devices": items, "xtreamUrl": h.xtreamServerURL(r)})
	case strings.HasSuffix(r.URL.Path, "/password"):
		var body localLogin
		if decodeJSON(r, &body) != nil {
			writeError(w, 400, "invalid", "invalid request")
			return
		}
		if err = h.deps.LocalIdentity.UpsertPassword(r.Context(), id, body.Username, body.Password); err != nil {
			writePasswordError(w, err, "could not set password")
			return
		}
		h.ownerCredentialChanged(r)
		writeJSON(w, 200, map[string]bool{"ok": true})
	case strings.HasSuffix(r.URL.Path, "/devices/revoke"):
		var body struct {
			Hash string `json:"hash"`
		}
		if decodeJSON(r, &body) != nil {
			writeError(w, 400, "invalid", "invalid request")
			return
		}
		if err = h.deps.IdentityGrants.RevokeGrant(r.Context(), id, body.Hash); err != nil {
			writeError(w, 400, "invalid", "invalid request")
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	case strings.HasSuffix(r.URL.Path, "/invite"):
		if h.deps.Invites == nil {
			writeError(w, 503, "unavailable", "unavailable")
			return
		}
		secret, e := h.deps.Invites.Create(r.Context(), id)
		if e != nil {
			writeError(w, 400, "invalid", "could not create invite")
			return
		}
		writeJSON(w, 200, map[string]string{"url": h.inviteURL(secret)})
	default:
		writeError(w, 404, "not_found", "not found")
	}
}

func (h *Handler) limitIdentityAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.deps.IdentityLimiter == nil {
			writeError(w, 503, "unavailable", "sign in unavailable")
			return
		}
		ip, _ := identity.ClientNet(r, h.proxyPrefixes()...)
		ok, err := h.deps.IdentityLimiter.Allow(identity.WithRateLimitApp(r.Context(), "Ether viewer portal"), "plex-pin", ip)
		if err != nil || !ok {
			writeError(w, 429, "rate_limit", "try again later")
			return
		}
		next(w, r)
	}
}

func (h *Handler) handlePlexLinkStart(w http.ResponseWriter, r *http.Request) {
	if !csrfOK(r) {
		writeError(w, 403, "csrf", "request rejected")
		return
	}
	u, err := h.portalViewer(r)
	if err != nil || h.deps.SignIn == nil {
		writeError(w, 401, "unauthorized", "sign in required")
		return
	}
	origin, ok := clientnet.Origin(r, h.proxyPrefixes()...)
	if !ok {
		writeError(w, 400, "invalid_origin", "could not determine the sign-in address")
		return
	}
	id, code, url, err := h.deps.SignIn.StartPIN(r.Context(), origin.BaseURL("/ether/me"))
	if err != nil {
		writeError(w, 502, "plextv", "sign in unavailable")
		return
	}
	writeJSON(w, 200, map[string]any{"handle": h.linkPins.addLinked(id, u.ID), "code": code, "authUrl": url})
}
func (h *Handler) handlePlexLinkPoll(w http.ResponseWriter, r *http.Request) {
	u, err := h.portalViewer(r)
	if err != nil || h.deps.SignIn == nil || h.deps.LinkPlex == nil {
		writeError(w, 401, "unauthorized", "sign in required")
		return
	}
	id, ok := h.linkPins.linked(r.PathValue("handle"), u.ID)
	if !ok {
		writeError(w, 404, "expired", "sign in expired")
		return
	}
	token, err := h.deps.SignIn.PINToken(r.Context(), id)
	if err != nil {
		writeError(w, 502, "plextv", "sign in unavailable")
		return
	}
	if token == "" {
		writeJSON(w, 200, map[string]bool{"done": false})
		return
	}
	h.linkPins.remove(r.PathValue("handle"))
	if err = h.deps.LinkPlex(r.Context(), u.ID, token); err != nil {
		writeError(w, 403, "identity_conflict", "Unable to link Plex identity")
		return
	}
	writeJSON(w, 200, map[string]bool{"done": true})
}

// CreateLocalViewerRequest is shared by the owner API and approved MCP calls.
type CreateLocalViewerRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Name     string `json:"name,omitempty"`
	identity.ViewerSettings
}

type CreateInviteViewerRequest struct {
	Display string `json:"display"`
	identity.ViewerSettings
}

func (b CreateLocalViewerRequest) Validate() bool {
	return (b.Name == "" || validProfileName(strings.TrimSpace(b.Name))) && b.ViewerSettings.Valid()
}

func (h *Handler) handleCreateLocalViewer(w http.ResponseWriter, r *http.Request) {
	access, _ := RequestAccess(r.Context())
	if !access.Owner || h.deps.LocalIdentity == nil || h.deps.RefreshViewers == nil {
		writeError(w, 403, "forbidden", "owner required")
		return
	}
	var body CreateLocalViewerRequest
	if decodeJSON(r, &body) != nil || !body.Validate() {
		writeError(w, 400, "invalid", "invalid viewer settings")
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		name = body.Username
	}
	id, err := h.deps.LocalIdentity.CreateNamedViewer(r.Context(), body.Username, name, body.Password, body.ViewerSettings)
	switch {
	case errors.Is(err, identity.ErrPasswordTooShort), errors.Is(err, identity.ErrInvalidUsername), errors.Is(err, identity.ErrUsernameExists):
		writePasswordError(w, err, "could not create viewer")
	case err != nil:
		writeError(w, 500, "unavailable", "could not create viewer")
	default:
		h.refreshAfterViewerCreation(r.Context(), id)
		writeJSON(w, 201, map[string]int64{"id": id})
	}
}

func (h *Handler) handleCreateInviteViewer(w http.ResponseWriter, r *http.Request) {
	access, _ := RequestAccess(r.Context())
	if !access.Owner || h.deps.Invites == nil || h.deps.RefreshViewers == nil {
		writeError(w, 403, "forbidden", "owner required")
		return
	}
	var body CreateInviteViewerRequest
	if decodeJSON(r, &body) != nil || !body.ViewerSettings.Valid() {
		writeError(w, 400, "invalid", "invalid viewer settings")
		return
	}
	id, secret, err := h.deps.Invites.CreateViewerWithSettings(r.Context(), body.Display, r.Header.Get("Idempotency-Key"), body.ViewerSettings)
	switch {
	case errors.Is(err, identity.ErrInvalidInviteRequest):
		writeError(w, 400, "invalid", "could not create viewer")
	case errors.Is(err, identity.ErrInviteRequestConflict):
		writeError(w, 409, "conflict", "could not create viewer")
	case err != nil:
		writeError(w, 500, "unavailable", "could not create viewer")
	default:
		h.refreshAfterViewerCreation(r.Context(), id)
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, 201, map[string]any{"id": id, "url": h.inviteURL(secret)})
	}
}

func (h *Handler) refreshAfterViewerCreation(ctx context.Context, id int64) {
	// Membership is already committed. Retry the refresh alone and preserve
	// the creation response even if the cache remains unavailable.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	err := h.deps.RefreshViewers(ctx)
	if err != nil && ctx.Err() == nil {
		err = h.deps.RefreshViewers(ctx)
	}
	if err != nil {
		h.log.WarnContext(ctx, "could not refresh viewers after creation", "viewer_id", id, "err", err)
	}
}

// limitIdentityPoll is distinct from sign-in limits: normal two-second PIN
// polling must not exhaust password-login attempts. Key by opaque handle.
func (h *Handler) limitIdentityPoll(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.deps.PollLimiter == nil {
			writeError(w, 503, "unavailable", "polling unavailable")
			return
		}
		ip, _ := identity.ClientNet(r, h.proxyPrefixes()...)
		ok, err := h.deps.PollLimiter.Allow(identity.WithRateLimitApp(r.Context(), "Ether viewer portal"), r.PathValue("handle"), ip)
		if err != nil || !ok {
			writeError(w, 429, "rate_limit", "try again later")
			return
		}
		next(w, r)
	}
}

func (h *Handler) handleListLockouts(w http.ResponseWriter, r *http.Request) {
	access, _ := RequestAccess(r.Context())
	if !access.Owner {
		writeError(w, http.StatusForbidden, "forbidden", "owner required")
		return
	}
	lockouts := []identity.RateLockout{}
	for _, limiter := range []*identity.LoginLimiter{h.deps.IdentityLimiter, h.deps.PollLimiter} {
		if limiter == nil {
			continue
		}
		items, err := limiter.ListLockouts(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, "unavailable", "unavailable")
			return
		}
		lockouts = append(lockouts, items...)
	}
	sort.Slice(lockouts, func(i, j int) bool {
		if lockouts[i].RemainingMs != lockouts[j].RemainingMs {
			return lockouts[i].RemainingMs > lockouts[j].RemainingMs
		}
		if lockouts[i].Namespace != lockouts[j].Namespace {
			return lockouts[i].Namespace < lockouts[j].Namespace
		}
		if lockouts[i].RemoteIP != lockouts[j].RemoteIP {
			return lockouts[i].RemoteIP < lockouts[j].RemoteIP
		}
		return lockouts[i].Key < lockouts[j].Key
	})
	writeJSON(w, http.StatusOK, map[string]any{"lockouts": lockouts})
}

func (h *Handler) handleClearLockout(w http.ResponseWriter, r *http.Request) {
	access, _ := RequestAccess(r.Context())
	if !access.Owner {
		writeError(w, http.StatusForbidden, "forbidden", "owner required")
		return
	}
	key := strings.TrimSpace(r.PathValue("key"))
	if key == "" {
		writeError(w, http.StatusBadRequest, "invalid", "invalid lockout key")
		return
	}
	cleared := false
	for _, limiter := range []*identity.LoginLimiter{h.deps.IdentityLimiter, h.deps.PollLimiter} {
		if limiter == nil {
			continue
		}
		ok, err := limiter.ClearLockout(r.Context(), key)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "unavailable", "unavailable")
			return
		}
		if ok {
			cleared = true
			break
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "cleared": cleared})
}

func (h *Handler) handleClearAllLockouts(w http.ResponseWriter, r *http.Request) {
	access, _ := RequestAccess(r.Context())
	if !access.Owner {
		writeError(w, http.StatusForbidden, "forbidden", "owner required")
		return
	}
	var total int64
	for _, limiter := range []*identity.LoginLimiter{h.deps.IdentityLimiter, h.deps.PollLimiter} {
		if limiter == nil {
			continue
		}
		n, err := limiter.ClearAll(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, "unavailable", "unavailable")
			return
		}
		total += n
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "cleared": total})
}
