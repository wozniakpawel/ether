package debrid

import (
	"net/http"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// TorBox locks a server's users out for an hour when they ask it too often. So
// no minute may hold more than 270 requests, however many want something at once.
func TestTorBoxServerNeverGetsTooManyRequestsInAMinute(t *testing.T) {
	// A single request comes first. Just before a minute later the budget looks
	// for servers it can forget, in the middle of the rush.
	for _, lead := range []time.Duration{0, 30 * time.Second, 59 * time.Second, 59980 * time.Millisecond} {
		t.Run(lead.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := &torBoxMediaBudget{}
				var mu sync.Mutex
				var sent []time.Time
				ask := func() {
					req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://nexus.example/film", nil)
					if _, err := b.admit(req, "nexus.example", "https://nexus.example", time.Now); err != nil {
						t.Error(err)
					}
					mu.Lock()
					sent = append(sent, time.Now())
					mu.Unlock()
				}
				ask()
				time.Sleep(lead)
				rush := time.Now()
				for range 4 {
					ask()
				}
				if took := time.Since(rush); took != 0 {
					t.Errorf("four requests at once to a quiet server took %v", took)
				}
				var all sync.WaitGroup
				for range 20 {
					all.Go(func() {
						for time.Since(rush) < 2*time.Minute {
							ask()
							time.Sleep(50 * time.Millisecond)
						}
					})
				}
				all.Wait()
				most, from := 0, 0
				for i, at := range sent {
					for at.Sub(sent[from]) >= time.Minute {
						from++
					}
					most = max(most, i-from+1)
				}
				t.Logf("%d requests in the busiest minute", most)
				if most > 270 {
					t.Errorf("%d requests in one minute, want at most 270", most)
				}
			})
		})
	}
}
