package adapters_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
)

// A plugin asked at search time is not asked again at Play, also when it
// declares debrid_cache_hints too; a plugin with only debrid_cache_hints is
// asked at Play as before.
func TestDebridCacheHintsPlaySkipsSearchPlugins(t *testing.T) {
	h := newListTestHarness(t)
	hints := adapters.AttachDebridCacheHints(h.mgr, debrid.NewService(config.Debrid{}, debrid.Options{}))
	installHintPluginWith(t, h, "community.hints.both", "debrid_cache_hints", "debrid_cache_hints_search")
	if hints.Enabled() {
		t.Fatal("Play enabled with only a plugin that is asked at search time")
	}
	installHintPluginWith(t, h, "community.hints.play", "debrid_cache_hints")
	reqs := &hintRequests{reqs: map[string]plugins.Request{}}
	h.rt.callContext = reqs.route
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	hints.CacheHints(ctx, hintCands, func(map[string][]string) {})
	if ids := sortedIDs(reqs.take()); !slices.Equal(ids, []string{"community.hints.play"}) {
		t.Fatalf("Play asked %v", ids)
	}
}
