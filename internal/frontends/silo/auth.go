package silo

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/authhdr"
	"github.com/braedonsaunders/ether/internal/frontend/kit/support"
)

// reply encodes before writing the status, so an unencodable value is a 500,
// never an empty 200.
func reply(w http.ResponseWriter, status int, body any) {
	b, err := json.Marshal(body)
	if err != nil {
		slog.Error("encode response", "component", "silo", "err", err)
		b, status = []byte(`{"error":{"code":"encode_failed","message":"the server could not encode this response"}}`), http.StatusInternalServerError
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(append(b, '\n'))
}

func problemReply(w http.ResponseWriter, status int, body any) {
	b, err := json.Marshal(body)
	if err != nil {
		slog.Error("encode response", "component", "silo", "err", err)
		b, status = []byte(`{"type":"about:blank","title":"Internal Server Error","status":500,"detail":"The server could not encode this response."}`), http.StatusInternalServerError
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_, _ = w.Write(append(b, '\n'))
}
func decode(r *http.Request, v any) error {
	return json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20)).Decode(v)
}
func (i *instance) identityContext(r *http.Request) context.Context {
	if i.host.ClientIP != nil {
		if ip, ok := i.host.ClientIP(r); ok {
			return frontend.WithClientIP(r.Context(), ip)
		}
	}
	return r.Context()
}
func device(r *http.Request) frontend.Device {
	client := r.Header.Get("X-Silo-Client")
	return frontend.Device{ID: r.Header.Get("X-Silo-Device-Id"), Client: client, Product: client, Version: r.Header.Get("X-Silo-Client-Version"), DeviceName: r.Header.Get("X-Silo-Device-Name"), Platform: r.Header.Get("X-Silo-Device-Platform"), Language: r.Header.Get("Accept-Language")}
}

func (i *instance) resolveDevice(ctx context.Context, token string, d frontend.Device) (*frontend.Viewer, int64, error) {
	identity, ok := i.host.Identity.(frontend.DeviceIdentity)
	if !ok || d.ID == "" {
		return nil, 0, errors.New("device authentication unavailable")
	}
	v, expiry, err := identity.ResolveDevice(ctx, token, d)
	if errors.Is(err, frontend.ErrIdentityUnavailable) {
		return nil, 0, err
	}
	seconds := i.grantSeconds(expiry)
	if err != nil || v == nil || seconds <= 0 || i.viewerWireID(ctx, v.ID) == "" {
		return nil, 0, errors.New("invalid device grant")
	}
	return v, seconds, nil
}

func (i *instance) grantSeconds(expiry time.Time) int64 {
	now := time.Now
	if i.authNow != nil {
		now = i.authNow
	}
	return max(0, int64(expiry.Sub(now())/time.Second))
}

func (i *instance) deviceViewer(r *http.Request) (*frontend.Viewer, string, error) {
	token, ok := authhdr.Bearer(r.Header.Get("Authorization"))
	if !ok {
		return nil, "", errors.New("missing credential")
	}
	v, _, err := i.resolveDevice(r.Context(), token, device(r))
	if err != nil {
		return nil, "", err
	}
	if profile := r.Header.Get("X-Profile-Id"); profile != "" && profile != i.viewerWireID(r.Context(), v.ID) {
		return nil, "", errors.New("profile mismatch")
	}
	i.observeAuthenticatedDevice(r)
	support.Seen(r, i.host.Support, "silo", v, device(r))
	return v, token, nil
}
func (i *instance) viewer(r *http.Request) (*frontend.Viewer, string, error) {
	token, ok := authhdr.Bearer(r.Header.Get("Authorization"))
	if !ok {
		return nil, "", errors.New("missing credential")
	}
	v, err := i.host.Identity.Resolve(r.Context(), token)
	if err == nil && v != nil {
		if i.viewerWireID(r.Context(), v.ID) == "" {
			return nil, "", errors.New("profile ID unavailable")
		}
		if profile := r.Header.Get("X-Profile-Id"); profile != "" && profile != i.viewerWireID(r.Context(), v.ID) {
			return nil, "", errors.New("profile mismatch")
		}
	}
	if err == nil && v != nil {
		i.observeAuthenticatedDevice(r)
	}
	return v, token, err
}
func (i *instance) observeAuthenticatedDevice(r *http.Request) {
	if !frontend.QuietIdentity(r.Context()) && i.host.ClientSeen != nil {
		i.host.ClientSeen(device(r).ID)
	}
}

func (i *instance) user(r *http.Request, v *frontend.Viewer) map[string]any {
	role := "user"
	if v.IsOwner {
		role = "admin"
	}
	return map[string]any{"id": i.viewerWireID(r.Context(), v.ID), "username": frontend.ViewerDisplayName(v), "email": v.Email, "role": role, "permissions": []string{}, "download_allowed": false, "password_change_required": false}
}
func (i *instance) login(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Provider string `json:"provider"`
	}
	if decode(r, &b) != nil || b.Username == "" || (b.Provider != "" && b.Provider != "local") {
		http.Error(w, "Bad Request", 400)
		return
	}
	token, err := i.host.Identity.SignIn(i.identityContext(r), b.Username, b.Password, device(r))
	if err != nil {
		switch {
		case errors.Is(err, frontend.ErrRateLimited):
			http.Error(w, "Too Many Requests", 429)
		case errors.Is(err, frontend.ErrIdentityUnavailable):
			http.Error(w, "Unavailable", 503)
		default:
			http.Error(w, "Unauthorized", 401)
		}
		return
	}
	v, ttl, err := i.resolveDevice(r.Context(), token, device(r))
	if err != nil || v == nil {
		_ = i.host.Identity.Revoke(r.Context(), token)
		if errors.Is(err, frontend.ErrIdentityUnavailable) {
			http.Error(w, "Unavailable", 503)
			return
		}
		http.Error(w, "Unauthorized", 401)
		return
	}
	refresh, err := i.host.Identity.IssueRefresh(r.Context(), token, device(r))
	if err != nil {
		_ = i.host.Identity.Revoke(r.Context(), token)
		http.Error(w, "Unavailable", 503)
		return
	}
	i.observeAuthenticatedDevice(r)
	reply(w, 200, map[string]any{"access_token": token, "refresh_token": refresh, "expires_in": ttl, "user": i.user(r, v)})
}

func (*instance) authProviders(w http.ResponseWriter, _ *http.Request) {
	reply(w, http.StatusOK, map[string]any{"password_login": true, "items": []any{map[string]any{"id": "local", "display_name": "Ether account", "mode": "credentials", "default": true}}})
}

func (*instance) oauthCapabilities(w http.ResponseWriter, _ *http.Request) {
	reply(w, http.StatusOK, map[string]any{"available": false, "native": false, "linking": false, "provider_logout": false, "select_account": false, "revision": "ether-oauth-v1", "state": "unsupported", "allowed": false})
}

func (*instance) externalSignInCapabilities(w http.ResponseWriter, _ *http.Request) {
	reply(w, http.StatusOK, map[string]any{"available": false, "identities": false, "admin_identities": false, "break_glass": false, "connection_test": false, "live_provider_changes": false, "provider_recheck": false, "credentials_linking": false, "network_sign_in": false, "network_link_keeps_password": false, "revision": "ether-external-sign-in-v1", "state": "unsupported", "allowed": false})
}
func (i *instance) authRoutes() error {
	for _, entry := range []struct {
		method, path string
		handler      http.HandlerFunc
	}{
		{"GET", "/api/v2/auth/providers", i.authProviders},
		{"GET", "/api/v2/auth/oauth/capabilities", i.oauthCapabilities},
		{"GET", "/api/v2/auth/external-sign-in/capabilities", i.externalSignInCapabilities},
		{"POST", "/api/v2/auth/login", i.login},
		{"POST", "/api/v2/auth/refresh", i.refresh},
		{"POST", "/api/v2/auth/logout", i.logout},
		{"GET", "/api/v2/auth/device/capability", i.deviceCapability},
		{"POST", "/api/v2/auth/device/start", i.deviceStart},
		{"POST", "/api/v2/auth/device/poll", i.devicePoll},
	} {
		if err := i.router.Handle(entry.method, entry.path, entry.handler); err != nil {
			return err
		}
	}
	return nil
}

func (i *instance) refresh(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Token string `json:"refresh_token"`
	}
	if decode(r, &b) != nil || b.Token == "" {
		http.Error(w, "Bad Request", 400)
		return
	}
	identity, ok := i.host.Identity.(frontend.DeviceRefreshIdentity)
	if !ok {
		http.Error(w, "Unavailable", 503)
		return
	}
	access, refresh, expiry, err := identity.RefreshDevice(i.identityContext(r), b.Token, device(r))
	if err != nil {
		switch {
		case errors.Is(err, frontend.ErrRateLimited):
			http.Error(w, "Too Many Requests", 429)
		case errors.Is(err, frontend.ErrUnauthorized):
			http.Error(w, "Unauthorized", 401)
		default:
			// The app signs the user out on a 401 here, so a database
			// that is merely busy (a long writer hold) must not read as a
			// revoked credential: answer 503 and let it retry.
			http.Error(w, "Unavailable", 503)
		}
		return
	}
	i.observeAuthenticatedDevice(r)
	reply(w, 200, map[string]any{"access_token": access, "refresh_token": refresh, "expires_in": i.grantSeconds(expiry)})
}
func (i *instance) logout(w http.ResponseWriter, r *http.Request) {
	v, token, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	if i.host.Identity.Revoke(r.Context(), token) != nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (i *instance) deviceCapability(w http.ResponseWriter, r *http.Request) {
	reply(w, 200, map[string]any{"state": "available", "protocol_versions": []int{2}, "remote_playback_handoff": false, "cancel": false, "opened_signal": false})
}
func (i *instance) deviceStart(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Name      string `json:"device_name"`
		Platform  string `json:"device_platform"`
		Purpose   string `json:"client_purpose"`
		Temporary bool   `json:"temporary"`
	}
	if decode(r, &b) != nil || b.Temporary {
		http.Error(w, "Bad Request", 400)
		return
	}
	d := device(r)
	d.DeviceName = b.Name
	d.Platform = b.Platform
	if i.host.ViewerPortalURL == nil {
		http.Error(w, "Portal unavailable", 503)
		return
	}
	verify, err := i.host.ViewerPortalURL(r.Context(), r)
	if err != nil || verify == "" {
		http.Error(w, "Portal unavailable", 503)
		return
	}
	code, secret, err := i.host.Identity.QuickConnectInitiate(i.identityContext(r), d)
	if err != nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	details, err := i.host.Identity.QuickConnectDetails(i.identityContext(r), secret)
	if err != nil || details.ExpiresAt.IsZero() || time.Until(details.ExpiresAt) < time.Second {
		http.Error(w, "Unavailable", 503)
		return
	}
	complete := verify + "?code=" + url.QueryEscape(code)
	reply(w, 201, map[string]any{"device_code": secret, "user_code": code, "match_code": code, "verification_uri": verify, "verification_uri_complete": complete, "expires_at": details.ExpiresAt.UTC().Format(time.RFC3339Nano), "expires_in": int64(time.Until(details.ExpiresAt) / time.Second), "interval": 5, "device_name": b.Name, "device_platform": b.Platform, "client_purpose": "device_login", "temporary": false})
}
func (i *instance) devicePoll(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Code string `json:"device_code"`
	}
	if decode(r, &b) != nil || b.Code == "" {
		http.Error(w, "Bad Request", 400)
		return
	}
	ctx := i.identityContext(r)
	details, err := i.host.Identity.QuickConnectDetails(ctx, b.Code)
	if err != nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	if !details.Approved {
		reply(w, 200, map[string]any{"status": "pending", "poll_after": 5, "opened": false, "profile_id": "", "profile_token": "", "temporary": false})
		return
	}
	access, err := i.host.Identity.QuickConnectPoll(ctx, b.Code)
	if err != nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	v, ttl, err := i.resolveDevice(ctx, access, details.Device)
	if err != nil || v == nil {
		_ = i.host.Identity.Revoke(ctx, access)
		if errors.Is(err, frontend.ErrIdentityUnavailable) {
			http.Error(w, "Unavailable", 503)
			return
		}
		http.Error(w, "Unauthorized", 401)
		return
	}
	refresh, err := i.host.Identity.IssueRefresh(ctx, access, details.Device)
	if err != nil {
		_ = i.host.Identity.Revoke(ctx, access)
		http.Error(w, "Unavailable", 503)
		return
	}
	i.observeAuthenticatedDevice(r)
	reply(w, 200, map[string]any{"status": "approved", "poll_after": 5, "profile_id": "", "profile_token": "", "temporary": false, "tokens": map[string]any{"access_token": access, "refresh_token": refresh, "expires_in": ttl, "user": i.user(r, v)}})
}
