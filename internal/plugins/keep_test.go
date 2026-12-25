package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins/wasm"
)

func TestKeepPluginHealth(t *testing.T) {
	for _, mode := range []string{"crash", "retry", "timeout", "recovery"} {
		t.Run(mode, func(t *testing.T) {
			e := newTestEnv(t)
			now := time.Unix(1800000000, 0)
			e.m.now = func() time.Time { return now }
			rec := e.installHello(t, "1.0.0")
			ctx := core.WithKeptBackground(t.Context())
			if mode == "recovery" {
				e.m.recordFailure(t.Context(), rec.ID, "prior", false)
				now = now.Add(time.Hour)
			}
			before, _ := e.m.HealthOf(ctx, rec.ID)
			seen := false
			e.fake.routes["/stream/"] = func(Request) (Response, error) {
				seen = true
				switch mode {
				case "crash":
					return Response{}, errors.New("failure")
				case "retry":
					return Response{Status: 503}, nil
				case "timeout":
					return Response{}, context.DeadlineExceeded
				}
				return Response{Status: 200}, nil
			}
			_, err := e.m.Call(ctx, rec.ID, Request{Method: "GET", Path: "/stream/movie/tt123.json"})
			after, _ := e.m.HealthOf(ctx, rec.ID)
			if !seen || before.Status != after.Status || before.Restarts != after.Restarts || len(after.Failures) != len(before.Failures) || before.Slow != after.Slow || !after.NextRetry.Equal(before.NextRetry) {
				t.Fatalf("called=%v err=%v before=%+v after=%+v", seen, err, before, after)
			}
		})
	}
}

func TestKeepFirstSettings(t *testing.T) {
	for _, first := range []string{"Keep", "Play"} {
		t.Run(first, func(t *testing.T) {
			e := newTestEnv(t)
			r := e.installHello(t, "1.0.0")
			if _, err := e.m.Configure(t.Context(), r.ID, map[string]any{"greeting": "ready"}); err != nil {
				t.Fatal(err)
			}
			e.m.closeRuntime(r.ID)
			eng := wasm.NewEngine(nil)
			defer eng.Close()
			e.m.RegisterRuntime("hosted", func(inst Installed) (Runtime, error) {
				inst.Files = func(string) ([]byte, bool) {
					return []byte(`let value="missing"; globalThis.handle = req => {
 if (req.path === "/ether/configure") { value=req.body.greeting; return {status:200,body:{}}; }
 return {status:200,body:value}; };`), true
				}
				return HostedRuntimeFactory(eng)(inst)
			})
			defer e.m.closeRuntime(r.ID)
			keep, play := core.WithKeptBackground(t.Context()), core.WithExplicitPlay(t.Context())
			if first == "Play" {
				keep, play = play, keep
			}
			for _, ctx := range []context.Context{keep, play, keep, play} {
				resp, err := e.m.Call(ctx, r.ID, Request{Method: "GET", Path: "/ether/health"})
				if err != nil || string(resp.Body) != `"ready"` {
					t.Fatalf("keep=%t: %s %v", core.KeepWork(ctx), resp.Body, err)
				}
			}
			if first == "Keep" {
				var observed bool
				read := func(ctx context.Context, want string) {
					t.Helper()
					resp, err := e.m.Call(ctx, r.ID, Request{Method: "GET", Path: "/ether/health"})
					if err != nil || string(resp.Body) != want {
						t.Fatalf("settings %s, want %s, err %v", resp.Body, want, err)
					}
				}
				e.m.mu.Lock()
				rt := e.m.runtimes[r.ID]
				e.m.runtimes[r.ID] = &acceptedEdit{Runtime: rt, beforeCommit: func() {
					e.m.mu.Lock()
					e.m.runtimes[r.ID] = rt
					e.m.mu.Unlock()
					observed = true
					read(keep, `"ready"`)
				}}
				e.m.mu.Unlock()
				if fields, err := e.m.Configure(t.Context(), r.ID, map[string]any{"greeting": "updated"}); err != nil || len(fields) > 0 || !observed {
					t.Fatal(fields, err, observed)
				}
				read(play, `"updated"`)
				read(keep, `"updated"`)
			}

		})
	}
}

func TestKeepTunnelAdmission(t *testing.T) {
	e := newTestEnv(t)
	rec := e.installHello(t, "1.0.0")
	e.m.closeRuntime(rec.ID)
	opened := false
	e.m.RegisterRuntime("hosted", func(inst Installed) (Runtime, error) { opened = true; return e.fake.open(inst) })
	e.m.SetSidecarState(func(Record) (bool, bool) { return true, true })
	ctx := core.WithKeptBackground(t.Context())
	req := Request{Method: "GET", Path: "/ether/health"}
	before, err := e.m.store.calls(t.Context(), rec.ID, 20)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.m.Call(ctx, rec.ID, req); !errors.Is(err, core.ErrSourceUnavailable) {
		t.Error(err)
	}
	if _, _, err = e.m.CallStream(ctx, rec.ID, req); !errors.Is(err, core.ErrSourceUnavailable) {
		t.Error(err)
	}
	after, err := e.m.store.calls(t.Context(), rec.ID, 20)
	if err != nil || len(after) != len(before) || opened {
		t.Fatal("opened or recorded a tunnel call", err)
	}
	resp, err := e.m.Call(core.WithExplicitPlay(t.Context()), rec.ID, req)
	if err != nil || resp.Status != 200 || !opened {
		t.Fatal("Play", resp.Status, err)
	}
}

// Keep and a plugin's jobs never queue ahead of a viewer and never take an
// origin's last slot. With one slot there is none Keep may take, so it is
// refused at once; a job, which nothing repeats, takes its turn.
func TestBackgroundFetchReserve(t *testing.T) {
	for _, limit := range []int{0, 1, 2, 6} {
		testFetchReserve(t, "Keep", limit, core.WithKeptBackground)
		testFetchReserve(t, "a job", limit, wasm.WithBackgroundCall)
	}
}

func testFetchReserve(t *testing.T, who string, limit int, background func(context.Context) context.Context) {
	t.Helper()
	for _, direct := range []bool{false, true} {
		t.Run(fmt.Sprintf("%s/limit=%d/direct=%t", who, limit, direct), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := newFetchHostLimiter(limit)
				keep, play := background(t.Context()), core.WithExplicitPlay(t.Context())
				const target = "https://upstream.invalid/search"
				acquire := func(ctx context.Context) (func(), error) {
					if direct {
						return l.acquireKey(ctx, fetchHostKey(target))
					}
					return l.Acquire(ctx, target)
				}
				if l.limit == 1 {
					release, err := acquire(keep)
					if core.KeepWork(keep) != errors.Is(err, core.ErrWaitingForSlot) {
						t.Fatal(who, "with one slot:", err)
					}
					if err == nil {
						release()
					}
					viewer, err := acquire(play)
					if err != nil {
						t.Fatal(err)
					}
					viewer()
					return
				}
				var held []func()
				for range l.limit - 1 {
					release, err := acquire(keep)
					if err != nil {
						t.Fatal(err)
					}
					held = append(held, release)
				}
				defer func() {
					for _, release := range held {
						release()
					}
				}()
				waiting, cancel := context.WithCancel(keep)
				defer cancel()
				got := make(chan func(), 1)
				go func() {
					release, err := acquire(waiting)
					if err != nil {
						t.Error(err)
					}
					got <- release
				}()
				synctest.Wait()
				if len(got) != 0 {
					t.Fatal(who, "took the viewer slot")
				}
				viewer, err := acquire(play)
				if err != nil {
					t.Fatal(err)
				}
				viewer()
				synctest.Wait()
				if len(got) != 0 {
					t.Fatal(who, "took the last free slot")
				}
				held[0]()
				release := <-got
				if release == nil {
					t.Fatal(who, "did not recover")
				}
				release()
			})
		})
	}
}

func TestKeepDeniedHealth(t *testing.T) {
	e := newTestEnv(t)
	r := e.installHello(t, "1.0.0")
	if err := e.m.store.putHealth(t.Context(), r.ID, Health{Status: "ok"}); err != nil {
		t.Fatal(err)
	}
	h := e.m.HostFor(r.ID)
	for _, tc := range []struct {
		ctx  context.Context
		want string
	}{{core.WithKeptBackground(t.Context()), "ok"}, {core.WithExplicitPlay(t.Context()), "attention"}} {
		if _, err := h.SecretGet(tc.ctx, "undeclared"); !errors.Is(err, ErrPermissionDenied) {
			t.Fatal(err)
		}
		health, err := e.m.store.health(t.Context(), r.ID)
		if err != nil || health.Status != tc.want {
			t.Fatal(health.Status, err)
		}
	}
}

// Interleave a Keep call after the runtime accepts an edit and before it
// returns control to the manager to commit the new settings.
type acceptedEdit struct {
	Runtime
	beforeCommit func()
}

func (e *acceptedEdit) Call(ctx context.Context, req Request) (Response, error) {
	resp, err := e.Runtime.Call(ctx, req)
	if err == nil && req.Path == "/ether/configure" {
		e.beforeCommit()
	}
	return resp, err
}

// Keep's private instance sees every committed settings document Play's
// runtime is given, an emptied one too. A fresh runtime with no settings is
// configured by neither.
func TestKeepSettingsCleared(t *testing.T) {
	for _, tc := range []struct {
		name       string
		set, clear map[string]any
		want       string
	}{
		{"public", map[string]any{"greeting": "ready"}, map[string]any{}, `{}`},
		{"secret", map[string]any{"api_token": "token"}, map[string]any{"api_token": ""}, `{}`},
		{"mixed", map[string]any{"greeting": "ready", "api_token": "token"}, map[string]any{"api_token": ""}, `{}`},
		{"never set", nil, nil, `none`},
	} {
		for _, first := range []string{"Keep", "Play"} {
			t.Run(tc.name+"/"+first, func(t *testing.T) {
				e := newTestEnv(t)
				r := e.installHello(t, "1.0.0")
				e.m.closeRuntime(r.ID)
				eng := wasm.NewEngine(nil)
				defer eng.Close()
				e.m.RegisterRuntime("hosted", func(inst Installed) (Runtime, error) {
					inst.Files = func(string) ([]byte, bool) {
						return []byte(`let seen="none"; globalThis.handle = req => {
 if (req.path === "/ether/configure") { seen = JSON.stringify(req.body); return {status:200,body:{}}; }
 return {status:200,body:seen}; };`), true
					}
					return HostedRuntimeFactory(eng)(inst)
				})
				defer e.m.closeRuntime(r.ID)
				keep, play := core.WithKeptBackground(t.Context()), core.WithExplicitPlay(t.Context())
				order := []context.Context{keep, play}
				if first == "Play" {
					order = []context.Context{play, keep}
				}
				read := func(ctx context.Context) string {
					t.Helper()
					resp, err := e.m.Call(ctx, r.ID, Request{Method: "GET", Path: "/ether/health"})
					var got string
					if err != nil || json.Unmarshal(resp.Body, &got) != nil {
						t.Fatalf("keep=%t: %s %v", core.KeepWork(ctx), resp.Body, err)
					}
					return got
				}
				if tc.set != nil {
					if fields, err := e.m.Configure(t.Context(), r.ID, tc.set); err != nil || len(fields) > 0 {
						t.Fatal(fields, err)
					}
				}
				for _, ctx := range order {
					if got := read(ctx); tc.set != nil && got == "none" {
						t.Fatalf("keep=%t not configured", core.KeepWork(ctx))
					}
				}
				if tc.clear != nil {
					if fields, err := e.m.Configure(t.Context(), r.ID, tc.clear); err != nil || len(fields) > 0 {
						t.Fatal(fields, err)
					}
				}
				for _, ctx := range order {
					if got := read(ctx); got != tc.want {
						t.Errorf("keep=%t sees %s, want %s", core.KeepWork(ctx), got, tc.want)
					}
				}
				if tc.set == nil {
					return
				}
				// Settings saved again after the clear reach both.
				if fields, err := e.m.Configure(t.Context(), r.ID, map[string]any{"greeting": "again"}); err != nil || len(fields) > 0 {
					t.Fatal(fields, err)
				}
				for _, ctx := range order {
					if got := read(ctx); got != `{"greeting":"again"}` {
						t.Errorf("after the clear keep=%t sees %s", core.KeepWork(ctx), got)
					}
				}
			})
		}
	}
}

// A configure answer naming field errors refuses the document on Keep's
// instance as on any delivery of stored settings: the instance is dropped and
// the next one is configured again, never left with the old document.
func TestKeepSettingsRejected(t *testing.T) {
	e := newTestEnv(t)
	r := e.installHello(t, "1.0.0")
	e.m.closeRuntime(r.ID)
	eng := wasm.NewEngine(nil)
	defer eng.Close()
	// An instance that has answered three calls refuses a strict document,
	// so Play's instances accept it and Keep's busier one does not.
	e.m.RegisterRuntime("hosted", func(inst Installed) (Runtime, error) {
		inst.Files = func(string) ([]byte, bool) {
			return []byte(`let seen="none", calls=0; globalThis.handle = req => {
 if (req.path === "/ether/configure") {
  if (req.body.strict && calls >= 3) return {status:200,body:{errors:{strict:"not now"}}};
  seen = JSON.stringify(req.body); return {status:200,body:{}}; }
 calls++; return {status:200,body:seen}; };`), true
		}
		return HostedRuntimeFactory(eng)(inst)
	})
	defer e.m.closeRuntime(r.ID)
	keep := core.WithKeptBackground(t.Context())
	read := func() (string, error) {
		resp, err := e.m.Call(keep, r.ID, Request{Method: "GET", Path: "/ether/health"})
		var got string
		if err == nil {
			err = json.Unmarshal(resp.Body, &got)
		}
		return got, err
	}
	if fields, err := e.m.Configure(t.Context(), r.ID, map[string]any{"greeting": "ready"}); err != nil || len(fields) > 0 {
		t.Fatal(fields, err)
	}
	for range 3 {
		if got, err := read(); err != nil || got != `{"greeting":"ready"}` {
			t.Fatal(got, err)
		}
	}
	if fields, err := e.m.Configure(t.Context(), r.ID, map[string]any{"greeting": "new", "strict": true}); err != nil || len(fields) > 0 {
		t.Fatal("Play refused the edit:", fields, err)
	}
	const want = `{"greeting":"new","strict":true}`
	if got, err := read(); err == nil {
		t.Fatalf("Keep accepted a refused document and answered with %s", got)
	}
	if got, err := read(); err != nil || got != want {
		t.Fatalf("next Keep instance sees %s (%v), want %s", got, err, want)
	}
}
