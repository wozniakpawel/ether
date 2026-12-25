package silo

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/braedonsaunders/ether/internal/conform/openapi/spectest"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

type deviceTestIdentity struct {
	frontendtest.Identity
	resolveDevice func(context.Context, string, frontend.Device) (*frontend.Viewer, time.Time, error)
}

func (i deviceTestIdentity) ResolveDevice(ctx context.Context, token string, d frontend.Device) (*frontend.Viewer, time.Time, error) {
	return i.resolveDevice(ctx, token, d)
}

func (i deviceTestIdentity) RefreshDevice(ctx context.Context, token string, d frontend.Device) (string, string, time.Time, error) {
	access, refresh, err := i.Refresh(ctx, token, d)
	return access, refresh, time.Now().Add(73 * time.Second), err
}

func testDeviceIdentity(i frontendtest.Identity, v *frontend.Viewer) deviceTestIdentity {
	return deviceTestIdentity{Identity: i, resolveDevice: func(_ context.Context, token string, d frontend.Device) (*frontend.Viewer, time.Time, error) {
		if d.ID != "tv" || (token != "access" && token != "next" && token != "account-secret" && token != "grant") {
			return nil, time.Time{}, errors.New("invalid grant binding")
		}
		return v, time.Now().Add(73 * time.Second), nil
	}}
}

func TestPasswordAndRefresh(t *testing.T) {
	v := &frontend.Viewer{ID: 7, Username: "alice"}
	var revoked string
	ident := frontendtest.Identity{SignInFunc: func(ctx context.Context, u, p string, d frontend.Device) (string, error) {
		ip, ok := frontend.ClientIP(ctx)
		if !ok || ip.String() != "192.0.2.1" || u != "alice" || p != "pw" || d.ID != "tv" {
			return "", errors.New("bad")
		}
		return "access", nil
	}, ResolveFunc: func(_ context.Context, token string) (*frontend.Viewer, error) {
		if token != "access" {
			return nil, errors.New("bad")
		}
		return v, nil
	}, IssueRefreshFunc: func(_ context.Context, token string, d frontend.Device) (string, error) {
		if token != "access" || d.ID != "tv" {
			return "", errors.New("bad")
		}
		return "refresh", nil
	}, RefreshFunc: func(_ context.Context, token string, d frontend.Device) (string, string, error) {
		if token != "refresh" || d.ID != "tv" {
			return "", "", errors.New("bad")
		}
		return "next", "next-refresh", nil
	}, RevokeFunc: func(_ context.Context, token string) error { revoked = token; return nil }}
	deviceIdentity := testDeviceIdentity(ident, v)
	resolve := deviceIdentity.resolveDevice
	deviceIdentity.resolveDevice = func(ctx context.Context, token string, d frontend.Device) (*frontend.Viewer, time.Time, error) {
		if token == "next" {
			t.Fatal("refresh looked up the grant after rotation committed")
		}
		return resolve(ctx, token, d)
	}
	inst, err := (Frontend{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: deviceIdentity, ClientIP: func(*http.Request) (netip.Addr, bool) { return netip.MustParseAddr("192.0.2.1"), true }})
	if err != nil {
		t.Fatal(err)
	}
	call := func(path, body, auth string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", path, strings.NewReader(body))
		r.Header.Set("Authorization", auth)
		r.Header.Set("X-Silo-Device-Id", "tv")
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	doc := spectest.Document(t, "silo")
	w := call("/api/v2/auth/login", `{"username":"alice","password":"pw"}`, "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"refresh_token":"refresh"`) {
		t.Fatalf("login: %d %s", w.Code, w.Body.String())
	}
	var login struct {
		ExpiresIn int64 `json:"expires_in"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &login); err != nil || login.ExpiresIn < 60 || login.ExpiresIn > 73 {
		t.Fatalf("login must use stored grant expiry: %s", w.Body.String())
	}
	if doc != nil {
		if err := doc.Validate("POST", "/api/v2/auth/login", w.Code, w.Header().Get("Content-Type"), w.Body.Bytes()); err != nil {
			t.Errorf("login spec: %v", err)
		}
	}
	w = call("/api/v2/auth/refresh", `{"refresh_token":"refresh"}`, "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"access_token":"next"`) {
		t.Fatalf("refresh: %d %s", w.Code, w.Body.String())
	}
	if revoked != "" {
		t.Fatalf("refresh unexpectedly revoked %q", revoked)
	}
	var refreshed struct {
		ExpiresIn int64 `json:"expires_in"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &refreshed); err != nil || refreshed.ExpiresIn < 60 || refreshed.ExpiresIn > 73 {
		t.Fatalf("refresh must use stored grant expiry: %s", w.Body.String())
	}
	if doc != nil {
		if err := doc.Validate("POST", "/api/v2/auth/refresh", w.Code, w.Header().Get("Content-Type"), w.Body.Bytes()); err != nil {
			t.Errorf("refresh spec: %v", err)
		}
	}
	w = call("/api/v2/auth/logout", "", "Bearer access")
	if w.Code != 204 || revoked != "access" {
		t.Fatalf("logout: %d", w.Code)
	}
}

func TestCurrentClientCapabilityDiscovery(t *testing.T) {
	viewer := &frontend.Viewer{ID: 7}
	identity := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}
	inst, err := (Frontend{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: identity})
	if err != nil {
		t.Fatal(err)
	}
	doc := spectest.Document(t, "silo")
	for _, tc := range []struct {
		path, expected string
		authenticated  bool
	}{
		{"/api/v2/theme/branding", `"server_name":"Ether"`, false},
		{"/api/v2/auth/providers", `"password_login":true`, false},
		{"/api/v2/auth/oauth/capabilities", `"state":"unsupported"`, false},
		{"/api/v2/auth/external-sign-in/capabilities", `"state":"unsupported"`, false},
		{"/api/v2/playback/sessions/control/capabilities", `"available":false`, true},
		{"/api/v2/capabilities/metadata-ai", `"state":"unsupported"`, true},
		{"/api/v2/subtitles/ai/status", `"enabled":false`, true},
		{"/api/v2/shuffles/capabilities", `"scope_kinds":[]`, true},
		{"/api/v2/subtitles/providers/status", `"providers":[]`, true},
		{"/api/v2/watch-together/capabilities", `"allowed":false`, true},
	} {
		r := httptest.NewRequest("GET", tc.path, nil)
		if tc.authenticated {
			r.Header.Set("Authorization", "Bearer access")
		}
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		if w.Code != 200 || !strings.Contains(w.Body.String(), tc.expected) {
			t.Errorf("%s: %d %s", tc.path, w.Code, w.Body.String())
		}
		if doc != nil {
			if e := doc.Validate("GET", tc.path, w.Code, w.Header().Get("Content-Type"), w.Body.Bytes()); e != nil {
				t.Errorf("%s spec: %v", tc.path, e)
			}
		}
	}
	r := httptest.NewRequest("GET", "/api/v2/playback/sessions/control/capabilities", nil)
	w := httptest.NewRecorder()
	inst.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("control capability without auth: %d", w.Code)
	}
}

func TestDevicePairing(t *testing.T) {
	approved := false
	ident := frontendtest.Identity{
		InitiateFunc: func(_ context.Context, d frontend.Device) (string, string, error) {
			if d.ID != "tv" {
				t.Fatal("wrong device")
			}
			return "ABC234", "secret", nil
		},
		DetailsFunc: func(_ context.Context, s string) (frontend.QuickConnectDetails, error) {
			if s != "secret" {
				return frontend.QuickConnectDetails{}, errors.New("bad")
			}
			return frontend.QuickConnectDetails{Approved: approved, Device: frontend.Device{ID: "tv"}, ExpiresAt: time.Now().Add(73 * time.Second)}, nil
		},
		PollFunc: func(context.Context, string) (string, error) { return "access", nil },
		ResolveFunc: func(_ context.Context, s string) (*frontend.Viewer, error) {
			if s != "access" {
				return nil, errors.New("bad")
			}
			return &frontend.Viewer{ID: 7, Username: "alice"}, nil
		},
		IssueRefreshFunc: func(_ context.Context, s string, d frontend.Device) (string, error) {
			if s != "access" || d.ID != "tv" {
				t.Fatal("wrong grant scope")
			}
			return "refresh", nil
		},
	}
	devices, locked := testDeviceIdentity(ident, &frontend.Viewer{ID: 7, Username: "alice"}), false
	answer := devices.resolveDevice
	devices.resolveDevice = func(ctx context.Context, token string, d frontend.Device) (*frontend.Viewer, time.Time, error) {
		if locked {
			return nil, time.Time{}, frontend.ErrIdentityUnavailable
		}
		return answer(ctx, token, d)
	}
	inst, err := (Frontend{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: devices, ViewerPortalURL: func(context.Context, *http.Request) (string, error) { return "https://ether.example/ether/me", nil }})
	if err != nil {
		t.Fatal(err)
	}
	call := func(path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", path, strings.NewReader(body))
		r.Header.Set("X-Silo-Device-Id", "tv")
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	w := call("/api/v2/auth/device/start", `{"device_name":"TV","device_platform":"tvos"}`)
	if w.Code != 201 || !strings.Contains(w.Body.String(), "https://ether.example/ether/me?code=ABC234") {
		t.Fatalf("start %d %s", w.Code, w.Body.String())
	}
	var pairing struct {
		ExpiresIn int64 `json:"expires_in"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &pairing); err != nil || pairing.ExpiresIn < 60 || pairing.ExpiresIn > 73 {
		t.Fatalf("pairing must use stored expiry: %s", w.Body.String())
	}
	w = call("/api/v2/auth/device/poll", `{"device_code":"secret"}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"status":"pending"`) {
		t.Fatalf("pending %d %s", w.Code, w.Body.String())
	}
	approved, locked = true, true // the database can't say whose sign-in it is
	if w = call("/api/v2/auth/device/poll", `{"device_code":"secret"}`); w.Code != 503 {
		t.Fatalf("locked database %d %s", w.Code, w.Body.String())
	}
	locked = false
	w = call("/api/v2/auth/device/poll", `{"device_code":"secret"}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"refresh_token":"refresh"`) {
		t.Fatalf("approved %d %s", w.Code, w.Body.String())
	}
}
