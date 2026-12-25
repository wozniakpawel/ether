package app

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// On a server with at most 2 GB a list that takes a while still comes whole:
// three are read at once, the others wait for a place in the order they came.
// One that never comes is an error, never an empty list.
func TestSmallHostListsAreNeverEmpty(t *testing.T) {
	old := smallCatalogueHost
	defer func() { smallCatalogueHost = old }()
	smallCatalogueHost = func() bool { return true }
	for _, tc := range []struct{ surface, path string }{
		{"plex", "/library/sections"}, {"plex", "/library/sections/all"}, {"plex", "/search"}, {"plex", "/library/search"},
		{"plex", "/hubs/search"}, {"plex", "/hubs/search/voice"},
		{"jellyfin", "/jellyfin/UserViews"}, {"jellyfin", "/jellyfin/Users/1/Views"}, {"jellyfin", "/jellyfin/Items/Latest"}, {"jellyfin", "/jellyfin/Users/1/Items/Latest"},
		{"emby", "/emby/Users/1/Views"}, {"emby", "/emby/Users/1/Items/Latest"},
	} {
		// ask sends n requests a moment apart, each of which takes work, and
		// returns their answers, the order they were read in, and the most
		// that were read at once.
		ask := func(t *testing.T, n int, work time.Duration) (answers []*httptest.ResponseRecorder, order []string, most int) {
			var mu sync.Mutex
			reading := 0
			h := catalogueDeadline(tc.surface, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				order = append(order, r.URL.Query().Get("n"))
				reading++
				most = max(most, reading)
				mu.Unlock()
				time.Sleep(work)
				mu.Lock()
				reading--
				mu.Unlock()
				_, _ = w.Write([]byte("whole"))
			}), nil, nil, nil, nil)
			var wg sync.WaitGroup
			for i := range n {
				rec := httptest.NewRecorder()
				answers = append(answers, rec)
				wg.Go(func() {
					h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path+"?n="+string(rune('a'+i)), nil))
				})
				time.Sleep(time.Millisecond)
			}
			wg.Wait()
			time.Sleep(time.Minute) // what the answers did not wait for
			mu.Lock()
			defer mu.Unlock()
			return answers, order, most
		}
		t.Run(tc.surface+strings.ReplaceAll(tc.path, "/", "_"), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				answers, order, most := ask(t, 9, 4*time.Second)
				for i, rec := range answers {
					if rec.Code != http.StatusOK || rec.Body.String() != "whole" {
						t.Errorf("request %d: %d %.80q", i+1, rec.Code, rec.Body)
					}
				}
				if want := strings.Split("abcdefghi", ""); !slices.Equal(order, want) || most != 3 {
					t.Errorf("read in the order %v, %d at once", order, most)
				}
			})
			synctest.Test(t, func(t *testing.T) {
				answers, _, most := ask(t, 5, 40*time.Second)
				for i, rec := range answers {
					if rec.Code < 500 {
						t.Errorf("request %d without an answer in time: %d %.80q", i+1, rec.Code, rec.Body)
					}
				}
				if most > 3 {
					t.Errorf("%d read at once", most)
				}
			})
		})
	}
}
