package ratings

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// backfillService lists titles 1 to count as unrated and sends their lookups
// to h. It returns the log it writes to.
func backfillService(t *testing.T, count int64, h http.HandlerFunc) (*Service, *bytes.Buffer) {
	t.Helper()
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	var log bytes.Buffer
	s := New(db, Options{
		OMDbBaseURL: srv.URL,
		Log:         slog.New(slog.NewTextHandler(&log, nil)),
		Unrated: func(_ context.Context, after core.RatingKey, limit int) ([]core.Title, error) {
			var out []core.Title
			for i := int64(1); i <= count && len(out) < limit; i++ {
				if key := core.MovieKey(i); key > after {
					out = append(out, core.Title{Key: key, Type: core.TypeMovie, IDs: core.IDs{IMDB: fmt.Sprintf("tt%07d", i)}})
				}
			}
			return out, nil
		},
	})
	if err := s.SaveSettings(ctx, Settings{Enabled: true, Provider: "omdb", APIKey: "synthetic-key", CacheHours: 24}); err != nil {
		t.Fatal(err)
	}
	return s, &log
}

// One title OMDb cannot answer must not keep the titles after it unrated.
func TestUnusableReplySkipsOnlyThatTitle(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		reason string
	}{
		{"server error", 500, "", "HTTP 500"},
		{"error getting data", 200, `{"Response":"False","Error":"Error getting data."}`, "OMDb lookup failed"},
		{"not JSON", 200, "<html>try later</html>", "invalid OMDb response"},
		{"wrong field type", 200, `{"Response":"True","Ratings":"N/A"}`, "invalid OMDb response"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			var asked []string
			s, log := backfillService(t, 6, func(w http.ResponseWriter, r *http.Request) {
				id := r.URL.Query().Get("i")
				asked = append(asked, id)
				if id == "tt0000001" {
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
					return
				}
				_, _ = w.Write([]byte(omdbOK))
			})
			for run := 1; run <= 2; run++ {
				if err := s.RefreshMissing(ctx); err != nil {
					t.Errorf("run %d: %v", run, err)
				}
			}
			// The second run rates the rest, then comes back to the failed title.
			want := []string{"tt0000001", "tt0000002", "tt0000003", "tt0000004", "tt0000005", "tt0000006", "tt0000001"}
			if !slices.Equal(asked, want) {
				t.Fatalf("asked %v, want %v", asked, want)
			}
			line, _, _ := strings.Cut(log.String(), "\n")
			for _, part := range []string{fmt.Sprintf("title=%d", core.MovieKey(1)), "imdb=tt0000001", tc.reason} {
				if !strings.Contains(line, part) {
					t.Errorf("log line %q lacks %q", line, part)
				}
			}
		})
	}
}

// When no title of a run gets a usable answer the task still fails, and the
// next run asks for other titles.
func TestUnusableRepliesOnlyFailRun(t *testing.T) {
	var asked []string
	s, _ := backfillService(t, 6, func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Query().Get("i"))
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	var failure *ProviderError
	if err := s.RefreshMissing(context.Background()); !errors.As(err, &failure) || failure.Code != ProviderUnavailable {
		t.Fatalf("err = %v, want OMDb unavailable", err)
	}
	if len(asked) != backfillBatch || s.backfillAfter != core.MovieKey(backfillBatch) {
		t.Fatalf("asked %v, cursor %d", asked, s.backfillAfter)
	}
}

// Without a connection the run stops at the first title and resumes there.
// The log names the cause, never the request URL with its key.
func TestNoConnectionStopsRunWithoutLoggingKey(t *testing.T) {
	s, log := backfillService(t, 6, nil)
	calls := 0
	s.o.Client = &http.Client{Transport: quotaTransport(func(*http.Request) (*http.Response, error) {
		calls++
		return nil, errors.New("no route to host")
	})}
	var failure *ProviderError
	if err := s.RefreshMissing(context.Background()); !errors.As(err, &failure) || failure.Code != ProviderUnavailable {
		t.Fatalf("err = %v, want OMDb unavailable", err)
	}
	if calls != 1 || s.backfillAfter != 0 {
		t.Fatalf("calls=%d cursor=%d, want 1 and 0", calls, s.backfillAfter)
	}
	out := log.String()
	if !strings.Contains(out, "imdb=tt0000001") || !strings.Contains(out, "no route to host") {
		t.Errorf("log lacks title or cause: %q", out)
	}
	if strings.Contains(out, "synthetic-key") || strings.Contains(out, "apikey") {
		t.Errorf("log contains the request URL: %q", out)
	}
}

// A refused key or used-up quota stops the run at once, as each further
// request would be refused too.
func TestRefusalStopsRun(t *testing.T) {
	for _, body := range []string{
		`{"Response":"False","Error":"Request limit reached!"}`,
		`{"Response":"False","Error":"Invalid API key!"}`,
	} {
		calls := 0
		s, _ := backfillService(t, 6, func(w http.ResponseWriter, _ *http.Request) {
			calls++
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(body))
		})
		if err := s.RefreshMissing(context.Background()); err == nil || calls != 1 || s.backfillAfter != 0 {
			t.Errorf("%s: err=%v calls=%d cursor=%d, want an error after 1 call", body, err, calls, s.backfillAfter)
		}
	}
}
