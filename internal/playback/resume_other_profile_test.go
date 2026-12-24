package playback

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// tvAndPhone returns a harness whose "tv" and "phone" clients select different
// quality profiles, after the TV played A and the phone then played B.
func tvAndPhone(t *testing.T, opts ...harnessOpt) (*harness, map[string]*core.QualityProfile) {
	t.Helper()
	h := newHarness(t, []*fakeRelease{mkv("A", 10_000, time.Minute), mkv("B", 10_000, time.Minute), mkv("C", 10_000, time.Minute)}, []string{"C"}, opts...)
	profiles := map[string]*core.QualityProfile{
		"tv":    {Name: "TV", MaxHeight: 2160, MinHeight: 720},
		"phone": {Name: "Phone", MaxHeight: 1080, MinHeight: 720},
	}
	h.m.deps.SelectProfile = func(caps core.ClientCaps, _ *core.User, _ string) core.QualityProfile {
		return *profiles[caps.ClientID]
	}
	playFrom(h, owner, "tv", "A")
	playFrom(h, owner, "phone", "B")
	return h, profiles
}

// playFrom makes id the resolver's first answer, plays the title and returns
// what played and how often the resolver was asked.
func playFrom(h *harness, user *core.User, client, id string) (string, int) {
	h.t.Helper()
	h.resolver.mu.Lock()
	h.resolver.candidates = []core.Release{{ID: id, Name: "Release." + id}}
	h.resolver.mu.Unlock()
	before := h.resolver.callCount()
	ps := h.prepare(user, movieKey, client)
	h.m.Stop(ps.ID)
	h.m.waitResumeSaves()
	return ps.Resolution.Release.ID, h.resolver.callCount() - before
}

func wantPlay(t *testing.T, h *harness, client, answer, want string, wantCalls int) {
	t.Helper()
	if got, calls := playFrom(h, owner, client, answer); got != want || calls != wantCalls {
		t.Fatalf("%s played %s with %d resolver calls, want %s with %d", client, got, calls, want, wantCalls)
	}
}

func TestSwitchingProfilesReusesEachProfilesCopy(t *testing.T) {
	for _, resuming := range []bool{false, true} {
		t.Run(fmt.Sprintf("resuming=%t", resuming), func(t *testing.T) {
			h, _ := tvAndPhone(t)
			if resuming {
				h.state.set(owner.ID, movieKey, 30*time.Second)
			}
			newest := func(want string) {
				t.Helper()
				if rp, err := h.m.ResumePoint(t.Context(), owner.ID, movieKey); err != nil || rp == nil || rp.ReleaseID() != want {
					t.Fatalf("last played = %+v, %v; want %s", rp, err, want)
				}
			}
			newest("B")
			wantPlay(t, h, "tv", "C", "A", 0)
			newest("A")
			wantPlay(t, h, "phone", "C", "B", 0)
			newest("B")
			wantPlay(t, h, "tv", "C", "A", 0)
			if st, err := h.state.Get(t.Context(), owner.ID, movieKey); err != nil || resuming && st.ViewOffset != 30*time.Second {
				t.Fatalf("watch position changed: %+v, %v", st, err)
			}
		})
	}
}

func TestOtherProfileCopyIsNotReusedOnceUnusable(t *testing.T) {
	for name, spoil := range map[string]func(*testing.T, *harness, map[string]*core.QualityProfile){
		"blocked": func(t *testing.T, h *harness, _ map[string]*core.QualityProfile) {
			if err := h.resolver.MarkBad(t.Context(), "A", "owner"); err != nil {
				t.Fatal(err)
			}
		},
		"title invalidated": func(_ *testing.T, h *harness, _ map[string]*core.QualityProfile) {
			h.m.InvalidateTitle(movieKey)
		},
		"cluster resync": func(t *testing.T, h *harness, _ map[string]*core.QualityProfile) {
			h.m.applyTitleInvalidation(t.Context(), nil, true)
		},
		"forgotten by another node": func(t *testing.T, h *harness, _ map[string]*core.QualityProfile) {
			if _, err := h.m.resume.db.ExecContext(t.Context(), `DELETE FROM playback_resume`); err != nil {
				t.Fatal(err)
			}
		},
		"failed": func(_ *testing.T, h *harness, _ map[string]*core.QualityProfile) {
			h.m.noteStaleRelease(movieKey, "A", nil, "B", "failed to open")
		},
		"stalled": func(_ *testing.T, h *harness, _ map[string]*core.QualityProfile) {
			h.m.stalledMu.Lock()
			defer h.m.stalledMu.Unlock()
			h.m.stalledRanges = map[stalledReleaseKey]map[stalledFileRange]uint64{{movieKey, "A"}: {{"A", 1, 0, 1}: 1}}
		},
		"source removed from preference": func(_ *testing.T, h *harness, _ map[string]*core.QualityProfile) {
			h.cfg.Resolver.SourcePreference = "iptv"
			h.m.SetConfig(h.cfg)
		},
		"profile changed": func(_ *testing.T, _ *harness, profiles map[string]*core.QualityProfile) {
			profiles["tv"].MaxHeight = 1440
		},
		"replaced by a stream": func(_ *testing.T, h *harness, _ map[string]*core.QualityProfile) {
			h.m.forgetOtherResume(context.Background(), owner.ID, movieKey, "B")
			h.m.waitResumeSaves()
		},
	} {
		for _, resuming := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/resuming=%t", name, resuming), func(t *testing.T) {
				h, profiles := tvAndPhone(t)
				if resuming {
					h.state.set(owner.ID, movieKey, 30*time.Second)
				}
				spoil(t, h, profiles)
				wantPlay(t, h, "tv", "C", "C", 1)
			})
		}
	}
}

func TestOtherProfileCopyExpires(t *testing.T) {
	h, _ := tvAndPhone(t, func(_ *harness, o *Options) { o.ResumeRetention = 24 * time.Hour })
	h.clock.Advance(20 * time.Hour)
	playFrom(h, owner, "phone", "B") // B is recent, A is not
	h.clock.Advance(5 * time.Hour)
	if err := h.m.ReconcilePins(t.Context()); err != nil {
		t.Fatal(err)
	}
	if rp, err := h.m.ResumePoint(t.Context(), owner.ID, movieKey); err != nil || rp == nil || rp.ReleaseID() != "B" {
		t.Fatalf("newest copy = %+v, %v; want B kept", rp, err)
	}
	wantPlay(t, h, "tv", "C", "C", 1)
}

func TestOtherProfileCopyStaysWithItsViewer(t *testing.T) {
	h, _ := tvAndPhone(t)
	playFrom(h, friend, "phone", "B")
	if got, calls := playFrom(h, friend, "tv", "C"); got != "C" || calls != 1 {
		t.Fatalf("second viewer played %s with %d resolver calls, want a fresh C", got, calls)
	}
}

func TestOtherProfileCopiesAreBounded(t *testing.T) {
	s := &resumeStore{}
	at := time.Unix(1_800_000_000, 0)
	put := func(movie int, profile string, nzb []byte) {
		at = at.Add(time.Second)
		s.noteLive(resumeRecord{userID: 1, key: core.MovieKey(int64(movie)), profile: profile, release: core.Release{ID: profile}, updatedAt: at}, nzb)
	}
	for i := 1; i <= maxOtherProfileCopies+10; i++ {
		put(i, "tv", []byte("nzb"))
		put(i, "phone", []byte("nzb"))
	}
	if n := len(s.otherProfiles); n != maxOtherProfileCopies || s.otherProfiles[0].key.key != core.MovieKey(11) {
		t.Fatalf("%d copies kept, first %v; want the newest %d", n, s.otherProfiles[0].key, maxOtherProfileCopies)
	}
	// Going back and forth keeps one copy per profile.
	s = &resumeStore{}
	for range 5 {
		put(1, "tv", []byte("nzb"))
		put(1, "phone", []byte("nzb"))
	}
	if n := len(s.otherProfiles); n != 1 || s.otherProfiles[0].profile != "tv" {
		t.Fatalf("%d copies kept for one title with two profiles, want the TV one", n)
	}
	big := make([]byte, maxOtherProfileBytes/4)
	for i := 2; i <= 9; i++ {
		put(i, "tv", big)
		put(i, "phone", []byte("nzb"))
	}
	size := 0
	for _, c := range s.otherProfiles {
		size += len(c.res.NZB)
	}
	if size > maxOtherProfileBytes || len(s.otherProfiles) != 4 {
		t.Fatalf("%d copies with %d payload bytes kept, limit %d", len(s.otherProfiles), size, maxOtherProfileBytes)
	}
	put(20, "tv", make([]byte, maxOtherProfileBytes+1))
	put(20, "phone", []byte("nzb"))
	if len(s.otherProfiles) != 4 {
		t.Fatal("an oversized payload was kept or pushed out the others")
	}
}
