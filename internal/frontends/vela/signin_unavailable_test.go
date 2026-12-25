package vela

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/store"
)

// The password was right and the sign-in is stored. A database that is locked right
// after it is no wrong password; a sign-in that was refused still is.
func TestSignInTheDatabaseCannotFinishIsNotAWrongPassword(t *testing.T) {
	for _, tc := range []struct {
		name             string
		resolve, refresh error
		after            int // the questions whose sign-in it is that are still answered
		want             int
	}{
		{"whose sign-in it is", frontend.ErrIdentityUnavailable, nil, 0, http.StatusServiceUnavailable},
		{"the same, asked once more", frontend.ErrIdentityUnavailable, nil, 1, http.StatusServiceUnavailable},
		{"the second token", nil, frontend.ErrIdentityUnavailable, 0, http.StatusServiceUnavailable},
		{"refused", frontend.ErrUnauthorized, nil, 0, http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			asked := 0
			id := scopedTestIdentity{Identity: frontendtest.Identity{
				AuthenticationFeaturesFunc: func() frontend.AuthenticationFeatures { return frontend.AuthenticationFeatures{Password: true} },
				SignInFunc:                 func(context.Context, string, string, frontend.Device) (string, error) { return "tok-viewer", nil },
				ResolveDeviceFunc: func(context.Context, string, frontend.Device) (*frontend.Viewer, time.Time, error) {
					if asked++; asked <= tc.after {
						return &frontend.Viewer{ID: 7, Username: "alice"}, time.Now().Add(time.Hour), nil
					}
					return &frontend.Viewer{ID: 7, Username: "alice"}, time.Now().Add(time.Hour), tc.resolve
				},
				IssueRefreshFunc: func(context.Context, string, frontend.Device) (string, error) { return "refresh", tc.refresh },
			}}
			mounted, err := (Frontend{DB: store.OpenTest(t), ReplayKey: make([]byte, 32)}).Mount(t.Context(), frontend.Host{
				Identity: id, Experience: frontendtest.Experience{}, Sessions: frontendtest.Sessions{},
				HostConfig: func() config.Config { return config.Config{} },
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = mounted.Close(context.Background()) })
			w := httptest.NewRecorder()
			mounted.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/vela/v0/auth/sign-in",
				strings.NewReader(`{"idempotencyKey":"k","username":"alice","password":"right","device":{"id":"tv","name":"TV","platform":"android","version":"1"}}`)))
			if w.Code != tc.want || strings.Contains(w.Body.String(), "identity_unavailable") != (tc.want == http.StatusServiceUnavailable) {
				t.Fatalf("%d %s, want %d", w.Code, w.Body, tc.want)
			}
		})
	}
}
