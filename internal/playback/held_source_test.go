package playback

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type storedTitleCatalog struct{ core.Catalog }

func (storedTitleCatalog) StoredTitle(_ context.Context, key core.RatingKey) (*core.Title, error) {
	return &core.Title{Key: key, Type: core.TypeMovie, Title: "The Signal"}, nil
}

// HoldsSource is true only for a source a Play could start from without a
// search, and asking never searches.
func TestHoldsSource(t *testing.T) {
	caps := defaultCaps("infuse")
	rel := mkv("remote", 4<<30, 120*time.Minute)
	h := newHarness(t, []*fakeRelease{rel}, []string{rel.ID})
	res := &localPresenceResolver{fakeResolver: h.resolver}
	h.m.deps.Resolver = res
	h.m.deps.Catalog = storedTitleCatalog{h.m.deps.Catalog}
	if h.m.HoldsSource(t.Context(), owner, movieKey, caps) {
		t.Fatal("a title nobody prepared is held")
	}
	res.mayHaveLocal = true
	if !h.m.HoldsSource(t.Context(), owner, movieKey, caps) {
		t.Fatal("a title with a local file is not held")
	}
	res.mayHaveLocal = false
	h.m.mu.Lock()
	warm := len(h.m.warm) + len(h.m.flights) + len(h.m.sessions)
	h.m.mu.Unlock()
	if warm != 0 {
		t.Fatalf("asking started %d preparations", warm)
	}
	if !h.m.Prewarm(t.Context(), owner, movieKey, caps, core.PrewarmOptions{Reason: core.PrewarmDetail}) {
		t.Fatal("warm-up refused")
	}
	if _, ok := h.m.WaitWarmProbe(t.Context(), owner, caps, movieKey, 10*time.Second); !ok {
		t.Fatal("warm-up did not finish")
	}
	if !h.m.HoldsSource(t.Context(), owner, movieKey, caps) {
		t.Fatal("a warmed title is not held")
	}
}
