package wasm

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

const cacheHintSearchJS = `function handle(req) {
	if (req.path === "/block") {
		ether.http.fetch({ url: "https://block.test" });
	} else {
		ether.http.fetch({ url: "https://limits.test" });
	}
	return { status: 200, body: { cached: {} } };
}`

// limitsProbe records the limits in force when the guest makes a host call
// and holds calls to block.test until release closes.
type limitsProbe struct {
	mu      sync.Mutex
	got     Limits
	entered chan struct{}
	release chan struct{}
}

func (l *limitsProbe) host() Host {
	return HostFunc(func(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
		if name != "http.fetch" {
			return json.RawMessage(`null`), nil
		}
		if strings.Contains(string(args), "block.test") {
			l.entered <- struct{}{}
			select {
			case <-l.release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return json.RawMessage(`{"status":200}`), nil
		}
		lim, _ := CallLimits(ctx)
		l.mu.Lock()
		l.got = lim
		l.mu.Unlock()
		return json.RawMessage(`{"status":200}`), nil
	})
}

// The search mode of /ether/debrid/hints raises the call's deadline and its
// unit budget together, to the deadline the manager gives (up to 2 s), but
// never past the owner-granted deadline or unit budget. Play's ask, and any
// other route carrying the mark, keep their limits.
func TestCacheHintSearchLimits(t *testing.T) {
	eng := NewEngine(slog.New(slog.NewTextHandler(&lockedBuffer{}, nil)))
	defer eng.Close()
	for _, tc := range []struct {
		name     string
		granted  Limits
		req      Request
		deadline time.Duration
		units    int64
	}{
		{"play", Limits{}, Request{Path: "/ether/debrid/hints", Deadline: 500 * time.Millisecond}, 500 * time.Millisecond, 5000},
		{"play asking for more", Limits{}, Request{Path: "/ether/debrid/hints", Deadline: 2 * time.Second}, 500 * time.Millisecond, 5000},
		{"search", Limits{}, Request{Path: "/ether/debrid/hints", Deadline: CacheHintSearchDeadline, CacheHintSearch: true}, 2 * time.Second, 20000},
		{"search, remaining budget", Limits{}, Request{Path: "/ether/debrid/hints", Deadline: 1200 * time.Millisecond, CacheHintSearch: true}, 1200 * time.Millisecond, 12000},
		{"search past the granted deadline", Limits{Deadline: time.Second}, Request{Path: "/ether/debrid/hints", Deadline: 2 * time.Second, CacheHintSearch: true}, 500 * time.Millisecond, 5000},
		{"search within the granted deadline", Limits{Deadline: time.Second}, Request{Path: "/ether/debrid/hints", Deadline: time.Second, CacheHintSearch: true}, time.Second, 10000},
		{"search, granted units", Limits{UnitBudget: 8000}, Request{Path: "/ether/debrid/hints", Deadline: 2 * time.Second, CacheHintSearch: true}, 2 * time.Second, 8000},
		{"mark on another route", Limits{}, Request{Path: "/meta/movie/tt1.json", Deadline: 20 * time.Second, CacheHintSearch: true}, 10 * time.Second, 100000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := &limitsProbe{}
			p, err := eng.LoadJS("hints.limits", "1.0.0", cacheHintSearchJS, probe.host(), tc.granted)
			if err != nil {
				t.Fatalf("LoadJS: %v", err)
			}
			defer p.Close()
			tc.req.Method = "POST"
			if _, err := p.Call(t.Context(), tc.req); err != nil {
				t.Fatalf("call: %v", err)
			}
			probe.mu.Lock()
			got := probe.got
			probe.mu.Unlock()
			if got.Deadline != tc.deadline || got.UnitBudget != tc.units {
				t.Fatalf("limits deadline=%v units=%d, want %v and %d", got.Deadline, got.UnitBudget, tc.deadline, tc.units)
			}
		})
	}
}

// A search-mode ask is never queued: with the plugin's instances or its
// non-playback lane all taken it is refused as busy at once, where Play's
// ask waits for its context.
func TestCacheHintSearchNeverQueues(t *testing.T) {
	eng := NewEngine(slog.New(slog.NewTextHandler(&lockedBuffer{}, nil)))
	defer eng.Close()
	for _, tc := range []struct {
		name    string
		pool    int
		holders int
	}{
		{"instance pool full", 1, 1},
		{"lane full", 3, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := &limitsProbe{entered: make(chan struct{}, tc.holders), release: make(chan struct{})}
			p, err := eng.LoadJS("hints.busy", "1.0.0", cacheHintSearchJS, probe.host(), Limits{PoolSize: tc.pool, Deadline: 5 * time.Second})
			if err != nil {
				t.Fatalf("LoadJS: %v", err)
			}
			defer p.Close()
			var held sync.WaitGroup
			for range tc.holders {
				held.Go(func() { _, _ = p.Call(context.Background(), Request{Method: "GET", Path: "/block"}) })
				<-probe.entered
			}
			defer func() {
				close(probe.release)
				held.Wait()
			}()
			// The holders stay, so an ask that waits does so for its whole 2 seconds.
			start := time.Now()
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			_, err = p.Call(ctx, Request{Method: "POST", Path: "/ether/debrid/hints", Deadline: 2 * time.Second, CacheHintSearch: true})
			if took := time.Since(start); took >= 2*time.Second {
				t.Fatalf("search ask waited %v", took)
			}
			if !errors.Is(err, ErrPoolBusy) {
				t.Fatalf("err %v, want ErrPoolBusy", err)
			}
			if st := p.PoolStats(); st.Waiting != 0 {
				t.Fatalf("pool %+v has a waiter", st)
			}
			playCtx, playCancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
			defer playCancel()
			start = time.Now()
			_, err = p.Call(playCtx, Request{Method: "POST", Path: "/ether/debrid/hints", Deadline: 500 * time.Millisecond})
			if took := time.Since(start); err == nil || took < 100*time.Millisecond {
				t.Fatalf("Play's ask returned after %v with %v, want it to wait as before", took, err)
			}
		})
	}
}
