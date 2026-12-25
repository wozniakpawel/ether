package adapters

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/pluginitems"
	"github.com/braedonsaunders/ether/internal/plugins"
)

func TestLiveSearchReportsNoPendingWithoutAnAvailableSlot(t *testing.T) {
	rec := pluginitems.KindRecord{PluginID: "fixture", KindKey: "music"}
	slots := make(chan struct{}, 1)
	slots <- struct{}{}
	c := &KindCatalog{mgr: &plugins.Manager{}, liveSems: map[string]chan struct{}{rec.PluginID: slots}}
	ctx, pending := core.WithSearchPending(t.Context())
	if refs := c.runLiveSearch(ctx, rec, pluginitems.SearchQuery{Query: "Lil Wayne", Limit: 12}); len(refs) != 0 {
		t.Fatalf("search with no slot returned %d items", len(refs))
	}
	if pending.Pending() || len(c.liveCalls) != 0 {
		t.Fatal("unadmitted live search reported pending work")
	}
}

// A detached live search never waits inside the plugin call: it answers
// from the local store at once and records the running lookup, so a client
// that cannot re-ask (WaitLive) may join it when its answer is empty, and a
// cancelled wait ends at once.
func TestDetachedLiveSearchRecordsTheLookupWithoutWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rec := pluginitems.KindRecord{PluginID: "fixture", KindKey: "adult"}
		plan := pluginitems.SearchQuery{Query: "367470", Limit: 25}
		key := liveSearchKey{pluginID: rec.PluginID, kindKey: rec.KindKey, query: "367470", limit: 25}
		inflight := func(after time.Duration) (*KindCatalog, *liveSearchCall) {
			call := &liveSearchCall{done: make(chan struct{}), running: make(chan struct{}), started: time.Now()}
			close(call.running)
			c := &KindCatalog{
				mgr:               &plugins.Manager{},
				liveSems:          map[string]chan struct{}{},
				liveCalls:         map[liveSearchKey]*liveSearchCall{key: call},
				liveSearchTimeout: 2 * time.Second,
			}
			go func() {
				time.Sleep(after)
				call.refs = []core.ItemRef{"scene_1"}
				close(call.done)
			}()
			return c, call
		}

		c, call := inflight(100 * time.Millisecond)
		ctx, pending := core.WithSearchPending(t.Context())
		start := time.Now()
		if refs := c.runLiveSearch(ctx, rec, plan); len(refs) != 0 || !pending.Pending() {
			t.Fatalf("detached search: refs=%v pending=%v", refs, pending.Pending())
		}
		if waited := time.Since(start); waited != 0 {
			t.Fatalf("detached search waited %v inside the plugin call", waited)
		}
		if !pending.WaitLive(t.Context(), time.Second) {
			t.Fatal("WaitLive did not join the running lookup")
		}
		<-call.done

		c, call = inflight(time.Second)
		ctx, pending = core.WithSearchPending(t.Context())
		c.runLiveSearch(ctx, rec, plan)
		cancelled, cancel := context.WithCancel(t.Context())
		cancel()
		start = time.Now()
		if pending.WaitLive(cancelled, time.Second) || time.Since(start) != 0 {
			t.Fatalf("cancelled wait took %v", time.Since(start))
		}
		<-call.done
	})
}
