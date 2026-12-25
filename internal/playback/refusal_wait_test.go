package playback

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
)

// refusingSource is a file whose server refuses reads from an offset on, a
// number of times, and names when to come back.
type refusingSource struct {
	core.MediaSource
	from    int64
	left    *atomic.Int32
	refused *atomic.Int32
	until   func() time.Time
}

func (refusingSource) RetryDirectPlay() bool { return false } // its host is paused

func (s refusingSource) ReadAt(p []byte, off int64) (int, error) {
	return s.ReadAtContext(context.Background(), p, off)
}

func (s refusingSource) ReadAtContext(_ context.Context, p []byte, off int64) (int, error) {
	if off+int64(len(p)) > s.from && s.left.Add(-1) >= 0 {
		s.refused.Add(1)
		return 0, &core.SourceCooldownError{Account: "fixture", Until: s.until(), Cause: errRefusedFixture}
	}
	return s.MediaSource.ReadAt(p, off)
}

var errRefusedFixture = joined{core.ErrSourceUnavailable, debrid.ErrRateLimited}

type joined []error

func (joined) Error() string     { return "refused" }
func (j joined) Unwrap() []error { return j }

type refusalCase struct {
	h       *harness
	s       *session
	g       *generation
	refused *atomic.Int32
}

func newRefusal(t *testing.T, copies int, times int32, wait time.Duration) refusalCase {
	t.Helper()
	releases, ids := []*fakeRelease{mkv("A", 200_000, 100*time.Second)}, []string{"A"}
	if copies > 1 {
		releases, ids = append(releases, mkv("B", 200_000, 100*time.Second)), append(ids, "B")
	}
	h := newHarness(t, releases, ids)
	ps := h.prepare(owner, movieKey, "refused")
	s := h.m.lookup(ps.ID)
	g := s.current()
	<-g.indexReady
	c := refusalCase{h: h, s: s, g: g, refused: new(atomic.Int32)}
	left := new(atomic.Int32)
	left.Store(times)
	g.src = refusingSource{MediaSource: g.src, from: 120_000, left: left, refused: c.refused,
		until: func() time.Time { return h.clock.Now().Add(wait) }}
	return c
}

func (c refusalCase) alive() bool {
	_, ok := c.h.m.Session(c.s.id)
	return ok
}

// The only copy of a film: its server refuses one read for a moment. The film
// goes on, and the player gets every byte.
func TestOnlyCopyOutlastsRefusal(t *testing.T) {
	c := newRefusal(t, 1, 2, 100*time.Millisecond)
	c.h.m.SetDecision(c.s.id, core.Decision{Kind: core.DecisionDirectPlay})
	var told []bool
	ctx := core.WithSourceWait(t.Context(), func(waiting bool) { told = append(told, waiting) })
	var body bytes.Buffer
	if err := c.h.m.streamClient(ctx, &body, c.s, 0, 200_000); err != nil {
		t.Fatalf("the film stopped after %d bytes: %v", body.Len(), err)
	}
	if !slices.Equal(told, []bool{true, false, true, false}) {
		t.Errorf("the app was told %v", told)
	}
	if !bytes.Equal(body.Bytes(), expected("A", 0, 200_000)) || !c.alive() || c.refused.Load() != 2 {
		t.Fatalf("%d bytes, alive=%v, refused %d times", body.Len(), c.alive(), c.refused.Load())
	}
	if err := c.g.sourceFailure(); err != nil {
		t.Fatalf("the refusal still counts after it is over: %v", err)
	}
}

func TestRefusalThatIsNotWaitedOut(t *testing.T) {
	for _, tc := range []struct {
		name   string
		copies int
		times  int32
		wait   time.Duration
	}{
		{"another copy", 2, 1, 5 * time.Second},
		{"too long", 1, 1, time.Minute},
		{"no end", 1, 1000, time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newRefusal(t, tc.copies, tc.times, tc.wait)
			c.h.m.SetDecision(c.s.id, core.Decision{Kind: core.DecisionDirectPlay})
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			var body bytes.Buffer
			err := c.h.m.streamClient(ctx, &body, c.s, 0, 200_000)
			if err == nil || ctx.Err() != nil || body.Len() != 120_000 && body.Len() > 120_000 {
				t.Fatalf("%d bytes, %v, still waiting: %v", body.Len(), err, ctx.Err())
			}
			if c.alive() != (tc.copies > 1) {
				t.Fatalf("session alive=%v", c.alive())
			}
			if tries := c.refused.Load(); tries > maxRefusalTries+1 {
				t.Fatalf("asked %d times", tries)
			}
		})
	}
}

// Closing the player ends the wait.
func TestClosedPlayerEndsRefusalWait(t *testing.T) {
	c := newRefusal(t, 1, 1, 20*time.Second)
	c.h.m.SetDecision(c.s.id, core.Decision{Kind: core.DecisionDirectPlay})
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(200*time.Millisecond, cancel)
	done := make(chan error, 1)
	go func() { done <- c.h.m.streamClient(ctx, io.Discard, c.s, 0, 200_000) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a closed player got its film")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the wait goes on for a closed player")
	}
}

// A converted film: the encoder's input goes on after the refusal, and nothing
// says that playback failed.
func TestEncoderInputOutlastsRefusal(t *testing.T) {
	for _, tc := range []struct {
		name  string
		times int32
		whole bool
	}{{"short", 2, true}, {"no end", 1000, false}} {
		t.Run(tc.name, func(t *testing.T) {
			c := newRefusal(t, 1, tc.times, 100*time.Millisecond)
			c.h.m.SetDecision(c.s.id, core.Decision{Kind: core.DecisionTranscode})
			r := httptest.NewRequest(http.MethodGet, c.h.m.urlFor(c.g), nil)
			r.SetPathValue("session", c.s.id)
			r.SetPathValue("token", c.g.token)
			w := httptest.NewRecorder()
			c.h.m.serveLoopback(w, r)
			state, ok := c.h.m.Session(c.s.id)
			if whole := bytes.Equal(w.Body.Bytes(), expected("A", 0, 200_000)); whole != tc.whole {
				t.Fatalf("the encoder got %d bytes, whole=%v", w.Body.Len(), whole)
			}
			if tc.whole && (!ok || state.InputFailure != "") || !tc.whole && ok && state.InputFailure == "" {
				t.Fatalf("session %v, failure %q", ok, state.InputFailure)
			}
		})
	}
}
