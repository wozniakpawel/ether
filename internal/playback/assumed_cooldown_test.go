package playback

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type refusingResolver struct {
	core.Resolver
	wait  *time.Duration
	now   func() time.Time
	asked *int
}

func (r refusingResolver) Resolve(ctx context.Context, req core.ResolveRequest) (*core.Resolution, error) {
	*r.asked++
	if *r.wait == 0 {
		return r.Resolver.Resolve(ctx, req)
	}
	var earliest core.EarliestSourceCooldown
	earliest.Add(&core.DebridThrottleError{Provider: "fixture", Until: r.now().Add(*r.wait), Assumed: true})
	return nil, earliest.Failure()
}

// A provider refused without a time. Play pressed again before the next try asks
// nobody, after it the film plays. The long wait of background work holds no Play.
func TestAssumedCooldownLetsPlayAskSoon(t *testing.T) {
	for _, tc := range []struct {
		name      string
		wait      time.Duration
		heldAsked int
	}{
		{"what a viewer is told", 30 * time.Second, 1},
		{"what background work is told", 67 * time.Minute, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, []*fakeRelease{mkv("A", 100_000, time.Minute)}, []string{"A"})
			wait, asked := tc.wait, 0
			h.m.deps.Resolver = refusingResolver{h.resolver, &wait, h.clock.Now, &asked}
			for range 2 {
				if _, err := h.m.Prepare(t.Context(), owner, movieKey, defaultCaps("c1")); core.SourceRetryAt(err).IsZero() {
					t.Fatalf("a refused Play: %v", err)
				}
			}
			if asked != tc.heldAsked {
				t.Fatalf("two Plays asked %d times, want %d", asked, tc.heldAsked)
			}
			wait = 0
			h.clock.Advance(31 * time.Second)
			if _, err := h.m.Prepare(t.Context(), owner, movieKey, defaultCaps("c1")); err != nil {
				t.Fatalf("Play half a minute later: %v", err)
			}
		})
	}
}
