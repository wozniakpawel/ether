package playback

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// slowOpen is how a copy opens: it arrives for so long and then opens, or falls
// silent when it never does.
type slowOpen struct {
	arrives time.Duration
	silent  bool
}

type slowOpenEngine struct {
	core.Engine
	copies map[string]slowOpen
}

func (e slowOpenEngine) Open(ctx context.Context, id string, nzb []byte) (core.MediaSource, error) {
	how := e.copies[id]
	for range int(how.arrives / time.Second) {
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if p := core.SourceProgressFrom(ctx); p != nil {
			p.Received(1000)
		}
	}
	if how.silent {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return e.Engine.Open(ctx, id, nzb)
}

// Play is pressed and the copies come slowly. One that still arrives goes on for
// as long as no other is ready, one that brings nothing gives way at once.
func TestSlowCopyThatArrivesStillPlays(t *testing.T) {
	const s = time.Second
	for _, tc := range []struct {
		name      string
		copies    map[string]slowOpen
		unchecked bool // the checks of the first copy ran out of time
		want      string
		from, to  time.Duration
	}{
		{name: "the only copy", copies: map[string]slowOpen{"A": {arrives: 40 * s}}, want: "A", from: 40 * s, to: 41 * s},
		{name: "the next is ready", copies: map[string]slowOpen{"A": {arrives: 40 * s}, "B": {}}, want: "B", from: 12 * s, to: 13 * s},
		{name: "the next is slower", copies: map[string]slowOpen{"A": {arrives: 25 * s}, "B": {arrives: 30 * s}}, want: "A", from: 25 * s, to: 26 * s},
		{name: "the next brings nothing", copies: map[string]slowOpen{"A": {arrives: 40 * s}, "B": {silent: true}}, want: "A", from: 40 * s, to: 41 * s},
		{name: "it falls silent while the next arrives", copies: map[string]slowOpen{"A": {arrives: 14 * s, silent: true}, "B": {arrives: 9 * s}}, want: "B", from: 20 * s, to: 22 * s},
		{name: "it brings nothing", copies: map[string]slowOpen{"A": {silent: true}, "B": {}}, want: "B", from: 4 * s, to: 5 * s},
		{name: "nobody brings anything", copies: map[string]slowOpen{"A": {silent: true}, "B": {silent: true}}, from: 4 * s, to: 18 * s},
		{name: "not checked, the next is slower", unchecked: true, copies: map[string]slowOpen{"A": {arrives: 15 * s}, "B": {arrives: 20 * s}}, want: "A", from: 15 * s, to: 16 * s},
		{name: "not checked, the next is ready", unchecked: true, copies: map[string]slowOpen{"A": {arrives: 15 * s}, "B": {}}, want: "B", from: 8 * s, to: 9 * s},
		{name: "not checked, it brings nothing", unchecked: true, copies: map[string]slowOpen{"A": {silent: true}, "B": {}}, want: "B", from: 4 * s, to: 5 * s},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var releases []*fakeRelease
				var ids []string
				for _, id := range []string{"A", "B"} {
					if _, ok := tc.copies[id]; ok {
						releases, ids = append(releases, mkv(id, 20_000, time.Minute)), append(ids, id)
					}
				}
				h := newBubbleHarness(t, releases, ids, func(h *harness, _ *Options) {
					h.testEngine = &contextEngine{slowOpenEngine{h.engine, tc.copies}}
					if tc.unchecked {
						h.testResolver = uncheckedLeadResolver{&deferredHealthResolver{fakeResolver: h.resolver}}
					}
				})
				h.m.deps.FetchNZB = func(_ context.Context, r core.Release) ([]byte, error) { return []byte("nzb-" + r.ID), nil }
				caps := defaultCaps("slow-start")
				caps.Protocol = "vela"
				began := time.Now()
				ps, err := h.m.PrepareSurfaceWithin(core.WithExplicitPlay(t.Context()), 2*time.Minute, owner, movieKey, caps, "", false)
				took := time.Since(began)
				if tc.want == "" {
					if !errors.Is(err, core.ErrPlaybackSourceTimeout) {
						t.Errorf("Play = %+v, %v; want the time limit", ps, err)
					}
				} else if err != nil || ps.Resolution.Release.ID != tc.want {
					t.Errorf("Play = %+v, %v; want %s", ps, err, tc.want)
				}
				if took < tc.from || took > tc.to {
					t.Errorf("it took %s, want %s to %s", took, tc.from, tc.to)
				}
				h.m.mu.Lock()
				defer h.m.mu.Unlock()
				for k := range h.m.stalePrefers {
					if how := tc.copies[k.release]; !how.silent {
						t.Errorf("%s is marked although it only came slowly", k.release)
					}
				}
			})
		})
	}
}
