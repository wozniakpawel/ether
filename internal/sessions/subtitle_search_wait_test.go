package sessions

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// The source opens after 0.2 s. A search that began late gets two seconds, up to
// 5.5 s after the request. A worker that only reads whether this viewer wants a
// subtitle at all holds the Play no longer than before.
func TestStartupSubtitleWaitsLongerOnlyForASearch(t *testing.T) {
	const second = time.Second
	for _, tc := range []struct {
		name           string
		search, answer time.Duration // after the request; 0 is never
		leaves         time.Duration
		listed         bool
	}{
		{"no search, the reads hang", 0, 0, 3 * second, false},
		{"search at 2.5 s, answer at 4 s", 2500 * time.Millisecond, 4 * second, 4 * second, true},
		{"search at 2.5 s, no answer", 2500 * time.Millisecond, 0, 4500 * time.Millisecond, false},
		{"search at 0.5 s, no answer", 500 * time.Millisecond, 0, 3 * second, false},
		{"search at 2.9 s, answer at 4.8 s", 2900 * time.Millisecond, 4800 * time.Millisecond, 4800 * time.Millisecond, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				requested := time.Now()
				until := func(at time.Duration) time.Duration { return at - time.Since(requested) }
				hold := make(chan struct{})
				f := newStartupFixture(t, &startupSubtitleWorker{lookupHold: hold, searchAt: requested.Add(tc.search), searches: tc.search > 0}, 0)
				if tc.answer > 0 {
					time.AfterFunc(until(tc.answer), func() { close(hold) })
				}
				revision := f.open(t, "play", nil)
				time.Sleep(200 * time.Millisecond)
				opened := time.Now()
				ctx := frontend.WithStartupTrackDeadline(context.Background(), requested, opened)
				if !f.b.StartPreferredSubtitle(ctx, f.access, "play", revision, requested) {
					t.Fatal("early start refused")
				}
				f.startStream("play")
				_, listed := f.b.PreferredSubtitleAtStart(ctx, f.access, "play", revision)
				if took := time.Since(requested); took != tc.leaves || listed != tc.listed {
					t.Fatalf("left after %v, listed %v; want %v, %v", took, listed, tc.leaves, tc.listed)
				}
				f.b.Close(context.Background())
			})
		})
	}
}

// A Play that names its subtitle track leaves at once, as it always did, also
// while its worker still looks for the missing languages or has not started.
func TestNamedTrackPlayLeavesAtOnce(t *testing.T) {
	for _, early := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			requested := time.Now()
			hold := make(chan struct{})
			f := newStartupFixture(t, &startupSubtitleWorker{lookupHold: hold}, 0)
			revision := f.open(t, "play", func(s *brokerSession) { s.manualSubtitle, s.opts.SubtitleStream = true, 2 })
			time.Sleep(200 * time.Millisecond)
			opened := time.Now()
			ctx := frontend.WithStartupTrackDeadline(context.Background(), requested, opened)
			if early && !f.b.StartPreferredSubtitle(ctx, f.access, "play", revision, requested) {
				t.Fatal("early start refused")
			}
			f.startStream("play")
			_, listed := f.b.PreferredSubtitleAtStart(ctx, f.access, "play", revision)
			if took := time.Since(opened); took != 0 || listed {
				t.Fatalf("early %t: left after %v, listed %t; want at once, with the named track", early, took, listed)
			}
			close(hold)
			f.b.Close(context.Background())
		})
	}
}
