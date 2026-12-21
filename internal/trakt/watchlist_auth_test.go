package trakt

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestWatchlistNotConnectedReturnsSentinel(t *testing.T) {
	db, err := store.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	c := New(Options{
		Config: config.Trakt{Enabled: true, ClientID: "cid"},
		DB:     db,
	})
	if _, err := c.Watchlist(context.Background(), 42, 100); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("unlinked viewer: err = %v, want ErrNotConnected", err)
	}

	cDisabled := New(Options{
		Config: config.Trakt{Enabled: false, ClientID: "cid"},
		DB:     db,
	})
	if _, err := cDisabled.Watchlist(context.Background(), 42, 100); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("disabled client: err = %v, want ErrNotConnected", err)
	}
}

func TestRefreshNonInvalidGrantDoesNotRevokeTokens(t *testing.T) {
	db, err := store.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	for _, tc := range []struct {
		name         string
		body         string
		wantRevoked  bool
		wantKeptInDB bool
	}{
		{"invalid_client keeps tokens", `{"error":"invalid_client"}`, false, true},
		{"empty response keeps tokens", "", false, true},
		{"malformed response keeps tokens", `{"error":"invalid_grant"`, false, true},
		{"invalid_grant revokes tokens", `{"error":"invalid_grant"}`, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
			c := New(Options{
				Config:          config.Trakt{Enabled: true, ClientID: "cid", ClientSecret: "sec"},
				DB:              db,
				BaseURL:         srv.URL,
				HTTPClient:      srv.Client(),
				Now:             func() time.Time { return now },
				MinPostInterval: -1,
			})
			tok := Tokens{
				UserID:       7,
				AccessToken:  "expired-access",
				RefreshToken: "keep-refresh",
				ExpiresAt:    now.Add(-time.Hour),
				Username:     "alice",
			}
			if err := c.saveTokens(context.Background(), tok); err != nil {
				t.Fatal(err)
			}
			loaded, ok, err := c.Tokens(context.Background(), 7)
			if err != nil || !ok {
				t.Fatalf("load tokens: ok=%v err=%v", ok, err)
			}
			_, err = c.refreshFrom(context.Background(), loaded)
			if errors.Is(err, ErrRevoked) != tc.wantRevoked {
				t.Fatalf("refreshFrom err = %v, wantRevoked=%v", err, tc.wantRevoked)
			}
			_, stillThere, err := c.Tokens(context.Background(), 7)
			if err != nil {
				t.Fatal(err)
			}
			if stillThere != tc.wantKeptInDB {
				t.Fatalf("tokens kept in DB = %v, want %v", stillThere, tc.wantKeptInDB)
			}
		})
	}
}

func TestSetWatchlistReportsAccountLimit(t *testing.T) {
	db, err := store.OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	status := 420
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
	}))
	defer srv.Close()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	c := New(Options{
		Config:          config.Trakt{Enabled: true, ClientID: "cid", ClientSecret: "sec"},
		DB:              db,
		BaseURL:         srv.URL,
		HTTPClient:      srv.Client(),
		Now:             func() time.Time { return now },
		MinPostInterval: -1,
	})
	if err := c.saveTokens(context.Background(), Tokens{UserID: 7, AccessToken: "a", RefreshToken: "r", ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	title := core.Title{Key: core.MovieKey(10), Type: core.TypeMovie, Title: "Heat"}
	if _, err := c.SetWatchlist(context.Background(), 7, title, true); !errors.Is(err, core.ErrTraktWatchlistFull) {
		t.Fatalf("HTTP 420: err = %v, want ErrTraktWatchlistFull", err)
	}
	status = http.StatusInternalServerError
	if _, err := c.SetWatchlist(context.Background(), 7, title, true); err == nil || errors.Is(err, core.ErrTraktWatchlistFull) {
		t.Fatalf("HTTP 500: err = %v, want a plain failure", err)
	}
}

// Trakt can list a title without a TMDB ID. Ether cannot import it, and the
// snapshot says so instead of passing for a list without it.
func TestWatchlistSnapshotReportsEntriesWithoutTMDB(t *testing.T) {
	db, err := store.OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"type":"movie","movie":{"title":"Heat","ids":{"trakt":5,"imdb":"tt0113277"}}},{"type":"show","show":{"title":"Lost","ids":{"trakt":6,"tvdb":73739}}}]`))
	}))
	defer srv.Close()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	c := New(Options{
		Config:     config.Trakt{Enabled: true, ClientID: "cid", ClientSecret: "sec"},
		DB:         db,
		BaseURL:    srv.URL,
		HTTPClient: srv.Client(),
		Now:        func() time.Time { return now },
	})
	if err := c.saveTokens(context.Background(), Tokens{UserID: 7, AccessToken: "a", RefreshToken: "r", ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	snapshot, err := c.WatchlistSnapshot(context.Background(), 7)
	if err != nil || !snapshot.Complete || snapshot.Observed != 2 || len(snapshot.Titles) != 0 {
		t.Fatalf("snapshot = %+v, %v", snapshot, err)
	}
	if got := snapshot.Unidentified; len(got) != 2 || got[0].Type != core.TypeMovie || got[0].IDs != (core.IDs{IMDB: "tt0113277"}) ||
		got[1].Type != core.TypeShow || got[1].IDs != (core.IDs{TVDB: 73739}) {
		t.Fatalf("unidentified = %+v", got)
	}
}
