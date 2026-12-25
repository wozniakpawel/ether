package playback

import (
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// An own file on a mount that hangs gives way to a copy of the same size that
// delivers. Over a slow line nothing hops: the file delivers what is asked for.
func TestHangingFileGivesWayToAnEqualCopy(t *testing.T) {
	for _, tc := range []struct {
		name      string
		direct    bool
		started   bool
		hangs     bool
		wantsCopy string
	}{
		{"converted, the file hangs", false, true, true, "COPY"},
		{"direct, the file hangs", true, true, true, "COPY"},
		{"converted, the file hangs at the start", false, false, true, "COPY"},
		{"direct, the file hangs at the start", true, false, true, "COPY"},
		{"converted, the line is slow", false, true, false, "local:film"},
		{"direct, the line is slow", true, true, false, "local:film"},
	} {
		for _, ids := range [][]string{{"local:film", "COPY"}, {"local:film", "COPY", "SMALL"}} {
			t.Run(tc.name+", "+strconv.Itoa(len(ids)-1)+" other", func(t *testing.T) {
				const dur = 100 * time.Second
				h := newHarness(t, []*fakeRelease{mkv("local:film", 100_000_000, dur), mkv("SMALL", 20_000_000, dur), mkv("COPY", 100_000_000, dur)}, ids, func(_ *harness, o *Options) { speedOpts(o) })
				for i := range h.resolver.candidates {
					h.resolver.candidates[i].Protocol = "direct"
				}
				ps := h.prepare(owner, movieKey, "hanging-file")
				s := h.m.lookup(ps.ID)
				film := s.current()
				s.mu.Lock()
				s.startupReady = tc.started
				s.mu.Unlock()
				if tc.direct {
					h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionDirectPlay})
					h.m.deps.HLSLookup = func(string) (core.HLSSession, bool) { return nil, false }
				} else {
					hls := &stallFailoverHLS{&fixedFormatHLS{fakeHLS: h.tr.addHLS(ps.ID)}}
					h.m.deps.HLSLookup = func(string) (core.HLSSession, bool) { return hls, true }
					h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionTranscode})
				}
				if tc.hangs {
					defer s.current().reads.beginRange(h.clock.Now(), 50_000_000, 1<<20, nil)()
				}
				for range 15 {
					h.clock.Advance(2 * time.Second)
					if !tc.hangs {
						feedFetches(s, 2, 1<<20, 10*time.Millisecond, h.clock.Now())
						s.speedMu.Lock()
						s.clientWrites.add(200_000, 2*time.Second, h.clock.Now())
						s.speedMu.Unlock()
					}
					h.m.checkSpeed(s, h.clock.Now())
					for deadline := time.Now().Add(5 * time.Second); s.current().backgroundFailover.Load() && time.Now().Before(deadline); {
						time.Sleep(time.Millisecond)
					}
				}
				if tc.hangs {
					eventually(t, "another copy", func() bool { return s.current().releaseID() != "local:film" })
					if tc.started {
						// The next Play reads the file there first, and a read that
						// succeeds clears it.
						if !h.m.releaseNeedsStallVerification(movieKey, "local:film") {
							t.Error("the next play would trust the file")
						}
						h.m.noteStalledRangeRead(film, 50_000_000, 1<<20)
						if h.m.releaseNeedsStallVerification(movieKey, "local:film") {
							t.Error("a file that answers again stays under suspicion")
						}
					}
				}
				if got := s.current().releaseID(); got != tc.wantsCopy {
					t.Fatalf("plays %q, want %q", got, tc.wantsCopy)
				}
			})
		}
	}
}

// The copy that takes over speaks the viewer's language if one does, whatever
// the order and the size. One in another language is better than none. As in
// direct play the search ends after two of those, or after 8 seconds.
func TestReplacementOfAHangingSourceKeepsTheLanguage(t *testing.T) {
	const dur = 100 * time.Second
	copies := func(id string, size int64, languages ...string) *fakeRelease {
		r := mkv(id, size, dur)
		r.AudioLanguages = languages
		return r
	}
	for _, source := range []string{"local:film", "usenet"} {
		for _, started := range []bool{true, false} {
			for name, tc := range map[string]struct {
				size int64
				ids  []string
				want string
			}{
				"as large":      {100_000_000, []string{"FR", "EN"}, "EN"},
				"smaller":       {60_000_000, []string{"FR", "EN"}, "EN"},
				"only a French": {100_000_000, []string{"FR"}, "FR"},
			} {
				if source == "usenet" && !started {
					continue // looks for a smaller copy, as before
				}
				t.Run(fmt.Sprintf("%s, started %v, %s", source, started, name), func(t *testing.T) {
					rels := []*fakeRelease{copies(source, 100_000_000, "eng")}
					ids := append([]string{source}, tc.ids...)
					for _, id := range tc.ids {
						rels = append(rels, copies(id, tc.size, map[bool]string{true: "eng", false: "fre"}[id == "EN"]))
					}
					h := newHarness(t, rels, ids, func(_ *harness, o *Options) { speedOpts(o) })
					if source != "usenet" {
						for i := range h.resolver.candidates {
							h.resolver.candidates[i].Protocol = "direct"
						}
					}
					ps := h.prepare(owner, movieKey, "hanging-language")
					s := h.m.lookup(ps.ID)
					s.mu.Lock()
					s.startupReady = started
					s.mu.Unlock()
					hls := &stallFailoverHLS{&fixedFormatHLS{fakeHLS: h.tr.addHLS(ps.ID)}}
					h.m.deps.HLSLookup = func(string) (core.HLSSession, bool) { return hls, true }
					h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionTranscode})
					defer s.current().reads.beginRange(h.clock.Now(), 50_000_000, 1<<20, nil)()
					for range 15 {
						h.clock.Advance(2 * time.Second)
						h.m.checkSpeed(s, h.clock.Now())
						if s.current().releaseID() != source {
							break
						}
					}
					eventually(t, "another copy", func() bool { return s.current().releaseID() != source })
					if got := s.current().releaseID(); got != tc.want {
						t.Fatalf("plays %q, want %q", got, tc.want)
					}
				})
			}
		}
	}
}
