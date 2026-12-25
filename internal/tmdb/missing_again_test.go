package tmdb

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// TMDB can add a title a moment after it said "not found". A sync believes the
// old answer for hours, somebody who opens the title only for a short time, and
// "Refresh metadata" not at all.
func TestMissingTitleIsAskedForAgain(t *testing.T) {
	background := func(ctx context.Context) context.Context { return Background(ctx) }
	opened := func(ctx context.Context) context.Context { return ctx }
	for _, tc := range []struct {
		name  string
		ctx   func(context.Context) context.Context
		fresh bool
		age   time.Duration
		asks  bool
	}{
		{"opened at once", opened, false, 0, false},
		{"opened later", opened, false, openedNegativeTTL, true},
		{"sync later", background, false, openedNegativeTTL, false},
		{"sync much later", background, false, negativeTTL, true},
		{"refresh at once", opened, true, 0, true},
		{"refresh in the background", background, true, 0, true},
		{"refresh requested", core.WithMetadataRefresh, false, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var added atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !added.Load() {
					http.Error(w, `{"status_code":34}`, http.StatusNotFound)
					return
				}
				_, _ = w.Write([]byte(`{"id":5,"name":"There"}`))
			}))
			defer srv.Close()
			c := testClient(t, srv, "k")
			if _, err := c.TVDetails(t.Context(), 5); !errors.Is(err, core.ErrNotFound) {
				t.Fatal(err)
			}
			added.Store(true)
			// The remembered answer gets older, not the clock.
			c.mu.Lock()
			missed := map[string]cacheEntry{}
			c.cache.lru.RemoveFunc(func(key string, entry cacheEntry) bool {
				if entry.miss != nil {
					missed[key] = entry
				}
				return entry.miss != nil
			})
			for key, entry := range missed {
				entry.expires = entry.expires.Add(-tc.age)
				c.cache.lru.Add(key, entry)
			}
			c.mu.Unlock()
			if len(missed) != 1 {
				t.Fatalf("%d answers are remembered", len(missed))
			}
			read := c.TVDetails
			if tc.fresh {
				read = c.TVDetailsFresh
			}
			d, err := read(tc.ctx(t.Context()), 5)
			if found := err == nil && d.ID == 5; found != tc.asks {
				t.Errorf("found %v (%v), want %v", found, err, tc.asks)
			}
		})
	}
}
