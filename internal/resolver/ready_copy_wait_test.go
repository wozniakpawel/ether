package resolver

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// silentHealth is a news server on which the better copy answers after answer,
// or never when that is zero. Every other copy is ready after half a second.
func silentHealth(better string, hidden bool, answer time.Duration) windowHealth {
	if answer == 0 {
		answer = time.Hour
	}
	return func(ctx context.Context, id string) (bool, error) {
		if id != better {
			time.Sleep(500 * time.Millisecond)
			return true, nil
		}
		if hidden {
			if longer, cancel := core.ObfuscatedHealthContext(ctx); cancel != nil {
				defer cancel()
				ctx = longer
			}
		}
		select {
		case <-time.After(answer):
			return true, nil
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
}

// readyBehindSilent presses Play on two copies, of which only the second is
// ready soon, after a search as long as search. It reports who won and when,
// counted from Play.
func readyBehindSilent(t *testing.T, hidden bool, search, answer time.Duration, change func(lead, backup *candidate)) (string, time.Duration) {
	t.Helper()
	health := silentHealth("lead", hidden, answer)
	s := New(&fakeIndexer{}, health, nil, testCfg(), Options{})
	defer s.Close()
	cands, tr := windowCandidates("lead", "ready")
	for i := range cands {
		cands[i].langOK, cands[i].langRank = true, 1
	}
	change(&cands[0], &cands[1])
	ctx := core.WithIndexerPurpose(core.WithExplicitPlay(t.Context()), core.IndexerPurposePlayback)
	pressed := time.Now()
	ctx, _ = withUnverifiedPool(ctx)
	ctx = context.WithValue(ctx, autoPlayChecksKey{}, &autoPlayChecks{slots: make(chan struct{}, coldPlayCheckLimit)})
	time.Sleep(search)
	ctx = withEquivalentGrace(ctx, time.Now())
	winner, _, err := s.validateCandidates(ctx, cands, tr, 0)
	if err != nil || winner < 0 {
		t.Fatalf("nothing played: %d, %v", winner, err)
	}
	return cands[winner].rel.ID, time.Since(pressed)
}

func TestReadyCopyWaitsBrieflyForBetterOne(t *testing.T) {
	const ms = time.Millisecond
	equal := func(_, _ *candidate) {}
	points := func(l, _ *candidate) { l.cf, l.rel.Score = 5, l.rel.Score+5 }
	repack := func(l, _ *candidate) { l.keys.revision = 1 }
	hybrid := func(l, _ *candidate) { l.hybridDV = true }
	picture := func(_, b *candidate) { b.rel.Info.Height = 720 }
	debrid := func(_, b *candidate) { b.rel.Protocol = core.ProtocolTorrent }
	atmos := func(l, _ *candidate) { l.rel.Info.Atmos = true }
	converted := func(_, b *candidate) { b.autoVideo++ }
	wrongLanguage := func(_, b *candidate) { b.langOK = false }
	secondLanguage := func(_, b *candidate) { b.langRank = 2 }
	noLanguageRank := func(_, b *candidate) { b.langRank = 0 }
	otherTitle := func(_, b *candidate) { b.identityWeak = true }
	otherCut := func(_, b *candidate) { b.rel.Info.Edition = "extended" }
	for _, tc := range []struct {
		name           string
		hidden         bool
		search, answer time.Duration
		change         func(lead, backup *candidate)
		winner         string
		at             time.Duration
	}{
		{"equal", false, 0, 0, equal, "ready", 1100 * ms},
		{"format points", false, 0, 0, points, "ready", 2000 * ms},
		{"repack", false, 0, 0, repack, "ready", 2000 * ms},
		{"hybrid Dolby Vision", false, 0, 0, hybrid, "ready", 2000 * ms},
		{"picture", false, 0, 0, picture, "ready", 5000 * ms},
		{"hidden, equal", true, 0, 0, equal, "ready", 1100 * ms},
		{"hidden, equal on debrid", true, 0, 0, debrid, "ready", 1100 * ms},
		{"hidden, Atmos", true, 0, 0, atmos, "ready", 2000 * ms},
		{"hidden, format points", true, 0, 0, points, "ready", 2000 * ms},
		{"hidden, picture", true, 0, 0, picture, "ready", 5000 * ms},
		{"hidden, ready one is converted", true, 0, 0, converted, "ready", 5000 * ms},

		// The better copy still wins when it answers in its time.
		{"points in time", false, 0, 1500 * ms, points, "lead", 1500 * ms},
		{"picture in time", false, 0, 4500 * ms, picture, "lead", 4500 * ms},
		{"hidden picture in time", true, 0, 4500 * ms, picture, "lead", 4500 * ms},

		// After a slow search the better copy keeps the time any check gets.
		{"points after search", false, 3000 * ms, 0, points, "ready", 5000 * ms},
		{"picture after search", false, 4000 * ms, 0, picture, "ready", 7000 * ms},
		{"hidden picture after search", true, 4000 * ms, 0, picture, "ready", 7000 * ms},
		{"picture after search in time", false, 4000 * ms, 2500 * ms, picture, "lead", 6500 * ms},

		// The language, the title and the cut are worth the whole wait.
		{"wrong language", false, 0, 4900 * ms, wrongLanguage, "lead", 4900 * ms},
		{"hidden, wrong language", true, 0, 13 * time.Second, wrongLanguage, "lead", 13 * time.Second},
		{"hidden, second language", true, 0, 13 * time.Second, secondLanguage, "lead", 13 * time.Second},
		{"hidden, no asked language", true, 0, 13 * time.Second, noLanguageRank, "lead", 13 * time.Second},
		{"hidden, doubtful title", true, 0, 13 * time.Second, otherTitle, "lead", 13 * time.Second},
		{"hidden, other cut", true, 0, 13 * time.Second, otherCut, "lead", 13 * time.Second},
		{"hidden, never answers", true, 0, 0, wrongLanguage, "ready", 14 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				winner, at := readyBehindSilent(t, tc.hidden, tc.search, tc.answer, tc.change)
				if winner != tc.winner || at != tc.at {
					t.Fatalf("%s played %s after Play; want %s after %s", winner, at, tc.winner, tc.at)
				}
			})
		})
	}
}

// A whole Play: a copy with a few format points never answers, neither do the last sources. A
// ready copy of the same quality starts after the usual two seconds.
func TestPlayStartsReadyCopyBehindSilentFormat(t *testing.T) {
	liked, err := ImportCustomFormats([]byte(`{"trash_id":"liked","name":"liked","trash_scores":{"default":5},"specifications":[{"implementation":"ReleaseTitleSpecification","fields":{"value":"LIKED"}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	cfg := testCfg()
	cfg.Resolver.CustomFormats = liked
	for i := range cfg.Quality.Profiles {
		cfg.Quality.Profiles[i].CustomFormatScores[liked[0].ID] = 5
	}
	for _, hidden := range []bool{false, true} {
		for _, searching := range []bool{false, true} {
			t.Run(fmt.Sprintf("hidden=%v,searching=%v", hidden, searching), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					releases := continuationReleases(2)
					releases[0].Name = "The.Signal.1999.LIKED.1080p.WEB-DL.H.264.AAC-GRP"
					releases[1].Size = releases[1].Size * 7 / 8 // an upload of its own
					var sources core.Indexer = &fakeIndexer{releases: releases}
					if searching {
						sources = &slowTailIndexer{fakeIndexer: fakeIndexer{releases: releases}}
					}
					s := New(sources, silentHealth("source00", hidden, 0), nil, cfg, Options{HealthTTL: -1})
					defer s.Close()
					ctx := core.WithIndexerPurpose(core.WithExplicitPlay(t.Context()), core.IndexerPurposePlayback)
					pressed := time.Now()
					res, err := s.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
					if took := time.Since(pressed); err != nil || res.Release.ID != "source01" || took != rankedSourceGrace {
						t.Fatalf("Play = %s, %v after %s; want source01 after %s", played(res), err, took, rankedSourceGrace)
					}
				})
			})
		}
	}
}

// Looking up torrents behind a better one does not hold a ready copy longer.
func TestTorrentLookupHoldsReadyCopyBriefly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := testCfg()
		cfg.Resolver.SourcePreference, cfg.Resolver.SourceAlwaysFirst = PreferDebrid, true
		idx := &overlappingIndexer{fakeIndexer: fakeIndexer{}, fetches: map[string]int{}, prepare: func(ctx context.Context) { <-ctx.Done() }}
		s := New(idx, fakeHealth{}, nil, cfg, Options{})
		defer s.Close()
		cands, tr := windowCandidates("torrent", "usenet")
		cands[0].rel.Protocol, cands[0].cf = core.ProtocolTorrent, 5
		ctx, cancel := context.WithTimeout(core.WithIndexerPurpose(core.WithExplicitPlay(t.Context()), core.IndexerPurposePlayback), 8*time.Second)
		defer cancel()
		scope := &candidateChecks{}
		defer scope.close()
		started := time.Now()
		s.prepareSources(withEquivalentGrace(ctx, started), cands, nil, tr, scope)
		if held := time.Since(started); held > rankedSourceGrace {
			t.Fatalf("held for %s, want at most %s", held, rankedSourceGrace)
		}
	})
}
