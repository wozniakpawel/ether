package debrid

import (
	"context"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Somebody downloads the file as it is. One connection after the other brings a
// quarter of what the server gives.
func TestDownloadUsesItsConnections(t *testing.T) {
	const mbit = 1e6 / 8
	for _, tc := range []struct {
		conn, want float64 // Mbit/s
		requests   int     // at most, for each GB
	}{
		{14, 45, 170},
		{40, 110, 170},
		{100, 280, 170},
	} {
		for _, provider := range []string{"realdebrid", "torbox"} {
			synctest.Test(t, func(t *testing.T) {
				svc, raw := laneRig(t, provider)
				cdn := &laneCDN{rate: tc.conn * mbit, pieces: map[int64]bool{}}
				engine := newFixtureEngine(svc, EngineOptions{Inner: &fakeInner{}, Cache: newLaneCache(t), HedgeDelay: -1, HTTPClient: &http.Client{Transport: cdn}})
				ctx, cancel := context.WithCancel(core.WithDownloadRange(t.Context()))
				defer func() {
					cancel()
					engine.Close()
					time.Sleep(10 * time.Second)
				}()
				opened, err := engine.Open(ctx, "lanes", raw)
				if err != nil {
					t.Fatal(err)
				}
				defer opened.Close()
				src := opened.(*httpSource)
				buf := make([]byte, 256<<10)
				began, pos := time.Now(), int64(0)
				for ; time.Since(began) < time.Minute && pos < laneFileSize; pos += int64(len(buf)) {
					if n, err := src.ReadAtContext(ctx, buf, pos); err != nil || n != len(buf) || buf[0] != laneByte(pos) {
						t.Fatalf("read %d bytes at %d: %v", n, pos, err)
					}
				}
				speed := float64(pos) / mbit / time.Since(began).Seconds()
				cdn.mu.Lock()
				defer cdn.mu.Unlock()
				each := int(float64(cdn.requests) * (1 << 30) / float64(pos))
				t.Logf("%s, connections of %.0f: %.0f Mbit/s, %d requests, %d for each GB, at most %d connections", provider, tc.conn, speed, cdn.requests, each, cdn.mostOpen)
				if speed < tc.want || each > tc.requests {
					t.Errorf("want at least %.0f Mbit/s and at most %d requests for each GB", tc.want, tc.requests)
				}
			})
		}
	}
}
