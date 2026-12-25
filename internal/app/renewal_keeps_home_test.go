package app

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
)

type countingLog struct {
	mu    sync.Mutex
	lines bytes.Buffer
}

func (l *countingLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lines.Write(p)
}

// count returns how often the text was logged since the last call.
func (l *countingLog) count(text string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := strings.Count(l.lines.String(), text)
	l.lines.Reset()
	return n
}

// The stored Plex Home of a viewer stays when somebody's Vela app renews its
// sign-in, and goes when a sign-in is taken away.
func TestARenewedSignInKeepsTheStoredHome(t *testing.T) {
	logs := &countingLog{}
	a := setupTestAppOwnerWith(t, Options{Logger: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	ctx := t.Context()
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.catalog.UpsertTitle(ctx, core.Title{Key: core.MovieKey(7), Type: core.TypeMovie, Title: "Film", Released: time.Now().AddDate(-1, 0, 0)}, true); err != nil {
		t.Fatal(err)
	}
	plex := newMountedClient(ctx, t, a, owner, "plex", "Plex for iOS")
	vela := newMountedClient(ctx, t, a, owner, "vela", "Vela")
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil, a.cfg)
	if err != nil {
		t.Fatal(err)
	}
	phone := core.Device{ID: "phone", Client: "Vela", Product: "Vela"}
	access, err := grants.Issue(ctx, owner.ID, nil, "vela", phone)
	if err != nil {
		t.Fatal(err)
	}
	refresh, err := grants.IssueRefresh(ctx, "vela", access, phone)
	if err != nil {
		t.Fatal(err)
	}
	renew := func(key, token string) (code int, next string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/vela/v0/auth/refresh", strings.NewReader(`{"idempotencyKey":"`+key+`","refreshToken":"`+token+`","device":{"id":"phone","name":"Phone"}}`)).WithContext(ctx)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		vela.handler.ServeHTTP(w, r)
		var out struct{ RefreshToken string }
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out.RefreshToken
	}
	home := func() (rights int) {
		t.Helper()
		logs.count("")
		plex.call(http.MethodGet, "/hubs/promoted?count=20", "")
		return logs.count("why=rights")
	}
	home()
	home()
	code, next := renew("first", refresh)
	if code != http.StatusOK || next == "" {
		t.Fatalf("renewal: %d", code)
	}
	if home() != 0 {
		t.Error("a renewed sign-in threw the stored Home away")
	}
	// A token that was used already takes the whole sign-in away.
	if code, _ := renew("second", refresh); code != http.StatusUnauthorized {
		t.Fatalf("a used renewal token: %d", code)
	}
	if home() == 0 {
		t.Error("a sign-in that was taken away left the stored Home standing")
	}
}
