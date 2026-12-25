package debrid

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// fakeSearchHinter answers both asks: Play through the embedded fakeHinter
// (off unless playOn), search-time asks through searchAnswer.
type fakeSearchHinter struct {
	fakeHinter
	searchMu     sync.Mutex
	searchOff    bool
	ready        []string
	keys         []string
	searchAsked  [][]CacheHintCandidate
	searchAnswer func(ctx context.Context, cands []CacheHintCandidate, found func(map[string][]string))
}

func (f *fakeSearchHinter) SearchReady(key string) bool {
	f.searchMu.Lock()
	defer f.searchMu.Unlock()
	f.ready = append(f.ready, key)
	return !f.searchOff
}

func (f *fakeSearchHinter) SearchCacheHints(ctx context.Context, key string, cands []CacheHintCandidate, found func(map[string][]string)) {
	f.searchMu.Lock()
	f.keys = append(f.keys, key)
	f.searchAsked = append(f.searchAsked, slices.Clone(cands))
	answer := f.searchAnswer
	f.searchMu.Unlock()
	if answer != nil {
		answer(ctx, cands, found)
	}
}

func (f *fakeSearchHinter) searchCalls() [][]CacheHintCandidate {
	f.searchMu.Lock()
	defer f.searchMu.Unlock()
	return slices.Clone(f.searchAsked)
}

func searchOnlyHinter() *fakeSearchHinter {
	return &fakeSearchHinter{fakeHinter: fakeHinter{off: true}}
}

func askedHashes(cands []CacheHintCandidate) []string {
	out := make([]string, len(cands))
	for i, c := range cands {
		out[i] = c.InfoHash
	}
	return out
}

func privateCopy(id string, n int) core.Release {
	r := hintRelease(id, n)
	r.InfoHash = strings.ToUpper(r.InfoHash)
	r.Private = true
	return r
}

// A hash with a private copy anywhere in the completed results is never
// sent: a later duplicate, or a fallback of another release, and nothing
// is sent with a private flag set.
func TestSearchCacheHintsNeverSendPrivateCopy(t *testing.T) {
	h := newHarness(t, 1<<20, config.DebridRealDebrid)
	hinter := searchOnlyHinter()
	h.svc.SetCacheHinter(hinter)
	withFallback := hintRelease("r3", 3)
	withFallback.Fallbacks = []core.Release{privateCopy("r2-private", 2)}
	rels := []core.Release{hintRelease("r1", 1), hintRelease("r2", 2), withFallback, privateCopy("r1-private", 1), hintRelease("r4", 4)}
	h.svc.AskSearchCacheHints(t.Context(), rels, "movie:1")
	h.svc.WaitSearchCacheHints()
	calls := hinter.searchCalls()
	if len(calls) != 1 || !slices.Equal(askedHashes(calls[0]), []string{hintHash(3), hintHash(4)}) {
		t.Fatalf("asked %v, want only the hashes without a private copy", calls)
	}
	for _, c := range calls[0] {
		if c.Private {
			t.Fatalf("sent with a private flag: %+v", c)
		}
	}
	if n := len(hinter.calls()); n != 0 {
		t.Fatalf("the Play ask ran %d times", n)
	}
}

// Privacy is folded over every copy before the 100-hash cap: a private
// fallback on a release past the cap still keeps an early public copy of
// its hash out, and the cap is filled with the next public hashes.
func TestSearchCacheHintsPrivateFallbackAfterCapSuppressesPublic(t *testing.T) {
	h := newHarness(t, 1<<20, config.DebridRealDebrid)
	hinter := searchOnlyHinter()
	h.svc.SetCacheHinter(hinter)
	var rels []core.Release
	for i := 1; i <= 120; i++ {
		rels = append(rels, hintRelease(fmt.Sprint("r", i), i))
	}
	rels[110].Fallbacks = []core.Release{privateCopy("r1-private", 1)}
	h.svc.AskSearchCacheHints(t.Context(), rels, "movie:1")
	h.svc.WaitSearchCacheHints()
	calls := hinter.searchCalls()
	if len(calls) != 1 || len(calls[0]) != maxSearchCacheHintTorrents {
		t.Fatalf("asked %+v, want one ask of %d", calls, maxSearchCacheHintTorrents)
	}
	if got := askedHashes(calls[0]); slices.Contains(got, hintHash(1)) || got[0] != hintHash(2) || got[99] != hintHash(101) {
		t.Fatalf("asked %v, want hashes 2..101", got)
	}
}

// When no source would be asked about the title now (each asked about it
// recently, or busy), the ask returns at once without reading any
// account: a read here would wait on the held lock until the deadline.
func TestSearchCacheHintsNotReadyReadsNothing(t *testing.T) {
	h := newHarness(t, 1<<20, config.DebridRealDebrid)
	hinter := searchOnlyHinter()
	hinter.searchOff = true
	h.svc.SetCacheHinter(hinter)
	h.svc.knownMu.Lock()
	held := time.AfterFunc(time.Second, h.svc.knownMu.Unlock)
	h.svc.AskSearchCacheHints(t.Context(), []core.Release{hintRelease("r1", 1)}, "movie:1")
	h.svc.WaitSearchCacheHints()
	if !held.Stop() {
		t.Fatal("waited for the held lock: read accounts with no source ready")
	}
	h.svc.knownMu.Unlock()
	hinter.searchMu.Lock()
	defer hinter.searchMu.Unlock()
	if !slices.Equal(hinter.ready, []string{"movie:1"}) || len(hinter.searchAsked) != 0 {
		t.Fatalf("checked %v, asked %d times", hinter.ready, len(hinter.searchAsked))
	}
}

// The search-time ask sends distinct lower-cased hashes in gathered order,
// non-torrent results and torrents without a hash left out, at most 100.
func TestSearchCacheHintsCapAndOrder(t *testing.T) {
	h := newHarness(t, 1<<20, config.DebridRealDebrid)
	hinter := searchOnlyHinter()
	h.svc.SetCacheHinter(hinter)
	rels := []core.Release{{ID: "u1", Protocol: core.ProtocolUsenet}, {ID: "nohash", Protocol: core.ProtocolTorrent}}
	for i := 120; i >= 1; i-- {
		r := hintRelease(fmt.Sprint("r", i), i)
		if i%2 == 0 {
			r.InfoHash = strings.ToUpper(r.InfoHash)
		}
		rels = append(rels, r, r) // every result twice
	}
	h.svc.AskSearchCacheHints(t.Context(), rels, "movie:1")
	h.svc.WaitSearchCacheHints()
	calls := hinter.searchCalls()
	if len(calls) != 1 || len(calls[0]) != 100 {
		t.Fatalf("asked %+v", calls)
	}
	for i, c := range calls[0] {
		if c.InfoHash != hintHash(120-i) {
			t.Fatalf("candidate %d is %s, want %s", i, c.InfoHash, hintHash(120-i))
		}
		if fmt.Sprint(c.ProviderKinds) != "[realdebrid]" {
			t.Fatalf("candidate %d kinds %v", i, c.ProviderKinds)
		}
	}
}

// Unlike Play, a lead known cached does not end the round: each hash is
// asked about for the accounts with no answer of their own, so a provider's
// own verdict, in memory or remembered, always wins and a hint for that pair
// is dropped. A positive for a pair asked about becomes a 30-minute hint.
func TestSearchCacheHintsAskEveryEligibleHash(t *testing.T) {
	h := newHarness(t, 1<<20, config.DebridRealDebrid, config.DebridTorBox)
	tb := h.provs["torbox-1"]
	tb.bulk = true
	tb.cached[hintHash(1)] = true
	h.svc.CheckCached(t.Context(), []string{hintHash(1), hintHash(2)}) // TorBox answers for itself
	rememberAnswer(t, h, "realdebrid-0", hintHash(3), answerCold)
	hinter := searchOnlyHinter()
	hinter.searchAnswer = func(_ context.Context, _ []CacheHintCandidate, found func(map[string][]string)) {
		found(map[string][]string{
			hintHash(1):  {config.DebridRealDebrid, config.DebridTorBox},
			hintHash(2):  {config.DebridTorBox}, // TorBox said not cached itself
			hintHash(3):  {config.DebridRealDebrid},
			hintHash(99): {config.DebridRealDebrid},
		})
	}
	h.svc.SetCacheHinter(hinter)
	h.svc.AskSearchCacheHints(t.Context(), []core.Release{hintRelease("r1", 1), hintRelease("r2", 2), hintRelease("r3", 3)}, "movie:1")
	h.svc.WaitSearchCacheHints()
	calls := hinter.searchCalls()
	want := []CacheHintCandidate{
		{InfoHash: hintHash(1), ProviderKinds: []string{config.DebridRealDebrid}},
		{InfoHash: hintHash(2), ProviderKinds: []string{config.DebridRealDebrid}},
		{InfoHash: hintHash(3), ProviderKinds: []string{config.DebridTorBox}},
	}
	if len(calls) != 1 || fmt.Sprint(calls[0]) != fmt.Sprint(want) {
		t.Fatalf("asked %+v, want %+v", calls, want)
	}
	if refs := h.svc.KnownCachedBy(hintHash(1), nil); len(refs) != 2 {
		t.Fatalf("hash 1: cached by %+v, want TorBox (own answer) and the hinted Real-Debrid", refs)
	}
	if refs := h.svc.KnownCachedBy(hintHash(2), nil); len(refs) != 0 {
		t.Fatalf("hash 2: cached by %+v, a hint replaced TorBox's own answer", refs)
	}
	if refs := h.svc.KnownCachedBy(hintHash(3), nil); len(refs) != 0 {
		t.Fatalf("hash 3: cached by %+v, a hint replaced Real-Debrid's remembered answer", refs)
	}
	if h.svc.KnownCached(hintHash(99)) {
		t.Fatal("a hash Ether did not ask about was recorded")
	}
	h.svc.knownMu.Lock()
	k := h.svc.known[knownKey("realdebrid-0", hintHash(1))]
	h.svc.knownMu.Unlock()
	if !k.hint || !k.cached || time.Until(k.until) > hintTTL || time.Until(k.until) < hintTTL-time.Minute {
		t.Fatalf("hint state %+v, want a cached hint for 30 minutes", k)
	}
	for id, p := range h.provs {
		if p.callCount("acquire") != 0 || p.callCount("find") != 0 {
			t.Fatalf("%s: the ask spent an add: %+v", id, p.calls)
		}
	}
}

// One 2 s budget, from the service's own context, covers the ask in the
// background: an answer in time counts, what a source that outlives the
// deadline says late writes nothing, and the caller's own cancellation or
// deadline does not end the ask.
func TestSearchCacheHintsDeadline(t *testing.T) {
	t.Run("own budget", func(t *testing.T) {
		h := newHarness(t, 1<<20, config.DebridRealDebrid)
		var deadline time.Duration
		hinter := searchOnlyHinter()
		hinter.searchAnswer = func(ctx context.Context, _ []CacheHintCandidate, found func(map[string][]string)) {
			if dl, ok := ctx.Deadline(); ok {
				deadline = time.Until(dl)
			}
			found(map[string][]string{hintHash(1): {config.DebridRealDebrid}})
			<-ctx.Done()
			found(map[string][]string{hintHash(2): {config.DebridRealDebrid}})
		}
		h.svc.SetCacheHinter(hinter)
		h.svc.AskSearchCacheHints(t.Context(), []core.Release{hintRelease("r1", 1), hintRelease("r2", 2)}, "movie:1")
		h.svc.WaitSearchCacheHints()
		if deadline <= 1500*time.Millisecond || deadline > searchCacheHintDeadline {
			t.Fatalf("source got %v, want close to %v", deadline, searchCacheHintDeadline)
		}
		if !h.svc.KnownCached(hintHash(1)) {
			t.Fatal("a timely hint was dropped")
		}
		if h.svc.KnownCached(hintHash(2)) {
			t.Fatal("a late hint was recorded")
		}
	})
	t.Run("caller's deadline", func(t *testing.T) {
		h := newHarness(t, 1<<20, config.DebridRealDebrid)
		hinter := searchOnlyHinter()
		release := make(chan struct{})
		hinter.searchAnswer = func(ctx context.Context, _ []CacheHintCandidate, found func(map[string][]string)) {
			select {
			case <-release:
				found(map[string][]string{hintHash(1): {config.DebridRealDebrid}})
			case <-ctx.Done():
			}
		}
		h.svc.SetCacheHinter(hinter)
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		h.svc.AskSearchCacheHints(ctx, []core.Release{hintRelease("r1", 1)}, "movie:1")
		cancel()
		close(release)
		h.svc.WaitSearchCacheHints()
		if !h.svc.KnownCached(hintHash(1)) {
			t.Fatal("the caller's cancellation ended the ask")
		}
	})
}

// Only a source that took the search capability is asked at search time,
// and only with a title key. A source with the search capability alone is
// never asked at Play, and Play keeps asking the Play-only kind as before.
func TestSearchCacheHintsNeedSearchConsent(t *testing.T) {
	rels := []core.Release{hintRelease("r1", 1), hintRelease("r2", 2)}
	t.Run("play-only source", func(t *testing.T) {
		h := newHarness(t, 1<<20, config.DebridRealDebrid)
		hinter := &fakeHinter{}
		h.svc.SetCacheHinter(hinter)
		h.svc.AskSearchCacheHints(t.Context(), rels, "movie:1")
		h.svc.WaitSearchCacheHints()
		if n := len(hinter.calls()); n != 0 {
			t.Fatalf("a Play-only source was asked %d times at search", n)
		}
	})
	t.Run("search source off", func(t *testing.T) {
		h := newHarness(t, 1<<20, config.DebridRealDebrid)
		hinter := searchOnlyHinter()
		hinter.searchOff = true
		h.svc.SetCacheHinter(hinter)
		h.svc.AskSearchCacheHints(t.Context(), rels, "movie:1")
		h.svc.WaitSearchCacheHints()
		if n := len(hinter.searchCalls()); n != 0 {
			t.Fatalf("asked %d times with no search source enabled", n)
		}
	})
	t.Run("no title key", func(t *testing.T) {
		h := newHarness(t, 1<<20, config.DebridRealDebrid)
		hinter := searchOnlyHinter()
		h.svc.SetCacheHinter(hinter)
		h.svc.AskSearchCacheHints(t.Context(), rels, "")
		h.svc.WaitSearchCacheHints()
		if n := len(hinter.searchCalls()); n != 0 {
			t.Fatalf("asked %d times without a title key", n)
		}
	})
	t.Run("search-only source on Play", func(t *testing.T) {
		h := newHarness(t, 1<<20, config.DebridRealDebrid)
		hinter := searchOnlyHinter()
		h.svc.SetCacheHinter(hinter)
		NewIndexer(&fakeInner{}, h.svc).PrepareSources(playCtx(t), rels)
		if n, m := len(hinter.calls()), len(hinter.searchCalls()); n != 0 || m != 0 {
			t.Fatalf("Play asked %d/%d times with only a search source", n, m)
		}
	})
	t.Run("both on Play", func(t *testing.T) {
		h := newHarness(t, 1<<20, config.DebridRealDebrid)
		hinter := &fakeSearchHinter{}
		h.svc.SetCacheHinter(hinter)
		NewIndexer(&fakeInner{}, h.svc).PrepareSources(playCtx(t), rels)
		if n, m := len(hinter.calls()), len(hinter.searchCalls()); n != 1 || m != 0 {
			t.Fatalf("Play asked %d times, search asked %d, want 1 and 0", n, m)
		}
	})
	t.Run("key passed on", func(t *testing.T) {
		h := newHarness(t, 1<<20, config.DebridRealDebrid)
		hinter := searchOnlyHinter()
		h.svc.SetCacheHinter(hinter)
		h.svc.AskSearchCacheHints(t.Context(), rels, "episode:1:2:3")
		h.svc.WaitSearchCacheHints()
		hinter.searchMu.Lock()
		keys := slices.Clone(hinter.keys)
		hinter.searchMu.Unlock()
		if fmt.Sprint(keys) != "[episode:1:2:3]" {
			t.Fatalf("keys %v", keys)
		}
	})
}
