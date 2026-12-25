package debrid

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/braedonsaunders/ether/internal/core"
)

// When a player's most urgent request finds every connection taken, one that
// is there for nobody gives way, never the next piece of the same player.
func TestGateTakesConnectionFromTheRightRead(t *testing.T) {
	type read struct {
		file  string
		start int64
		ahead bool
	}
	reserve, own := read{"other", 1600, false}, read{"mine", 300, false}
	download := read{"saved", 500, false}
	next, later, viewer := read{"mine", 168, true}, read{"mine", 176, true}, read{"other", 40, true}
	for _, tc := range []struct {
		name   string
		active []read
		yields int
	}{
		{"another film's reserve before the next pieces", []read{next, reserve, later}, 1},
		{"another film's reserve before the own one", []read{own, reserve, next}, 1},
		{"the own reserve before the next pieces", []read{next, own, later}, 1},
		{"the farthest piece", []read{next, later}, 1},
		{"the own piece before another viewer's", []read{viewer, next}, 1},
		{"a download before the next pieces", []read{next, download, later}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for range 20 { // the running requests have no order of their own
				synctest.Test(t, func(t *testing.T) {
					gate := newHostGate(newConnCap(len(tc.active)))
					ask := func(r read, urgent bool, cancel context.CancelFunc) (func(), error) {
						ctx := context.WithValue(t.Context(), gateReadKey{}, gateRead{file: r.file, start: r.start, ahead: r.ahead})
						return gate.acquire(ctx, "cdn", func() bool { return urgent }, cancel)
					}
					yielded := -1
					for i, r := range tc.active {
						var release func()
						var err error
						release, err = ask(r, false, func() {
							if yielded >= 0 {
								t.Error("two gave way")
							}
							yielded = i
							go release()
						})
						if err != nil {
							t.Fatal(err)
						}
					}
					release, err := ask(read{"mine", 160, false}, true, nil)
					if err != nil {
						t.Fatal(err)
					}
					defer release()
					if yielded != tc.yields {
						t.Fatalf("%+v gave way", tc.active[yielded])
					}
				})
			}
		})
	}
}

// Nobody watches a download to a device, so it does not count as what a player
// needs next.
func TestDownloadIsNoPlayersPiece(t *testing.T) {
	ctx := context.WithValue(t.Context(), fetchModeKey{}, fetchReadAhead)
	if !gateReadOf(ctx, "film", 0).ahead {
		t.Error("a player's next piece is not known as one")
	}
	if gateReadOf(core.WithDownloadRange(ctx), "film", 0).ahead {
		t.Error("a download counts as a player's next piece")
	}
	if gateReadOf(context.WithValue(ctx, fetchModeKey{}, fetchPrefetch), "film", 0).ahead {
		t.Error("a reserve counts as a player's next piece")
	}
}
