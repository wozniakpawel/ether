package debrid

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// refusedOnce opens a film whose server refuses the first request after the
// film has started, with those sent beside it, and names retryAfter as the time
// to wait when it is not empty. asked collects when the requests since then came.
func refusedOnce(t *testing.T, provider, retryAfter string, read func(ctx context.Context, src *httpSource) error) (took time.Duration, asked []time.Duration, err error) {
	t.Helper()
	svc, raw := laneRig(t, provider)
	var from time.Time
	cdn := &laneCDN{rate: 60e6 / 8, pieces: map[int64]bool{}}
	cdn.refuse = func(int) *http.Response {
		cdn.mu.Lock()
		defer cdn.mu.Unlock()
		if from.IsZero() {
			return nil
		}
		asked = append(asked, time.Since(from))
		if asked[len(asked)-1]-asked[0] >= laneAnswers {
			return nil
		}
		resp := &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{}}
		if retryAfter != "" {
			resp.Header.Set("Retry-After", retryAfter)
		}
		return resp
	}
	engine := newFixtureEngine(svc, EngineOptions{Inner: &fakeInner{}, Cache: newLaneCache(t), HedgeDelay: -1, HTTPClient: &http.Client{Transport: cdn}})
	ctx, cancel := context.WithCancel(core.WithExplicitPlay(t.Context()))
	defer func() {
		cancel()
		engine.Close()
		time.Sleep(10 * time.Second)
	}()
	opened, err := engine.Open(ctx, "film", raw)
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	src := opened.(*httpSource)
	if _, err := src.ReadAtContext(ctx, make([]byte, 1024), 0); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Minute) // what is read ahead has arrived
	cdn.mu.Lock()
	from = time.Now()
	cdn.mu.Unlock()
	err = read(ctx, src)
	cdn.mu.Lock()
	defer cdn.mu.Unlock()
	return time.Since(from), asked, err
}

const refusedAt = 1 << 30

func readFilm(ctx context.Context, src *httpSource) error {
	rctx, done := src.WithDirectRange(ctx, refusedAt, 32<<20)
	defer done()
	buf := make([]byte, 512<<10)
	for off := int64(refusedAt); off < refusedAt+32<<20; off += int64(len(buf)) {
		if n, err := src.ReadAtContext(rctx, buf, off); n != len(buf) {
			return err
		}
		if buf[0] != laneByte(off) || buf[len(buf)-1] != laneByte(off+int64(len(buf))-1) {
			return errors.New("wrong bytes")
		}
	}
	return nil
}

// A running film waits out a short refusal and goes on, whichever service
// sends it. A longer one goes to the search for another copy at once.
func TestFilmWaitsOutShortRefusal(t *testing.T) {
	for _, tc := range []struct {
		provider, retryAfter string
		goesOn               bool
	}{
		{"torbox", "1", true},
		{"torbox", "2", true},
		{"torbox", "3", true},
		{"torbox", "5", false},
		{"torbox", "", false}, // TorBox locks a host for about an hour
		{"realdebrid", "2", true},
		{"realdebrid", "", true},
		{"realdebrid", "5", false},
	} {
		t.Run(tc.provider+", "+tc.retryAfter, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				took, asked, err := refusedOnce(t, tc.provider, tc.retryAfter, readFilm)
				if !tc.goesOn {
					if !errors.Is(err, ErrRateLimited) || took >= maxDemandMediaPause {
						t.Fatalf("read ended after %s with %v; want the refusal without a wait", took, err)
					}
					return
				}
				if err != nil {
					t.Fatalf("the film ended after %s: %v", took, err)
				}
				wait, _ := time.ParseDuration(tc.retryAfter + "s")
				next := slices.IndexFunc(asked, func(at time.Duration) bool { return at-asked[0] >= laneAnswers })
				if tc.provider == "torbox" && (next < 0 || asked[next] < asked[0]+wait || asked[next] > asked[0]+wait+time.Second) {
					t.Fatalf("asked at %v; want nothing before %s are over, and then at once", asked[:min(len(asked), 8)], wait)
				}
			})
		})
	}
}

// Only somebody who watches waits. Reading ahead and background work leave the
// host alone, and closing the player ends the wait.
func TestOnlyViewerWaitsOutRefusal(t *testing.T) {
	for name, tc := range map[string]struct {
		read func(ctx context.Context, src *httpSource) error
		want error
	}{
		"reading ahead": {func(ctx context.Context, src *httpSource) error {
			window := new(core.WarmReadWindow)
			window.Observe(refusedAt)
			_, err := src.PrefetchPlaybackRange(ctx, window, refusedAt, 32<<20)
			return err
		}, ErrRateLimited},
		"background": {func(ctx context.Context, src *httpSource) error {
			_, err := src.ReadAtContext(core.WithUnattendedMedia(ctx), make([]byte, 1024), refusedAt)
			return err
		}, ErrRateLimited},
		"closed player": {func(ctx context.Context, src *httpSource) error {
			ctx, stop := context.WithCancel(ctx)
			time.AfterFunc(700*time.Millisecond, stop)
			_, err := src.ReadAtContext(ctx, make([]byte, 1024), refusedAt)
			return err
		}, context.Canceled},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				if took, _, err := refusedOnce(t, "torbox", "3", tc.read); !errors.Is(err, tc.want) || took > time.Second {
					t.Fatalf("ended after %s with %v; want %v within a second", took, err, tc.want)
				}
			})
		})
	}
}
