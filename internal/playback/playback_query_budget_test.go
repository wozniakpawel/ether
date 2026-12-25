package playback

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/testutil/perfbudget"
)

type queryBudgetCatalog struct {
	*fakeCatalog
	titlesDB *catalog.Catalog
}

func (c queryBudgetCatalog) StoredEpisodeTitles(ctx context.Context, show core.RatingKey) (map[core.RatingKey][]string, error) {
	return c.titlesDB.StoredEpisodeTitles(ctx, show)
}

type queryBudgetResolver struct {
	copySelectionResolver
	blocks *resolver.Service
}

func (r queryBudgetResolver) ReleaseBlocked(ctx context.Context, id string) (bool, error) {
	return r.blocks.ReleaseBlocked(ctx, id)
}

func (r queryBudgetResolver) ReleasesBlocked(ctx context.Context, ids []string) (map[string]bool, error) {
	return r.blocks.ReleasesBlocked(ctx, ids)
}

func TestEpisodePreparationQueryBudget(t *testing.T) {
	for _, tc := range []struct {
		name         string
		count        int
		switchSource bool
	}{
		{"start", 116, false},
		{"switch", 6, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db, err := store.OpenMemory(ctx)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Close() })
			cat, err := catalog.New(db, nil, config.Catalog{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(cat.Close)
			show := core.ShowKey(1396)
			for season := 1; season <= 6; season++ {
				for episode := 1; episode <= 20; episode++ {
					err := cat.UpsertTitle(ctx, core.Title{Key: core.EpisodeKey(1396, season, episode), Type: core.TypeEpisode,
						ShowKey: show, ShowTitle: "Boundary Bay", Season: season, Episode: episode,
						Title: fmt.Sprintf("Story %d %d", season, episode), Runtime: time.Minute}, true)
					if err != nil {
						t.Fatal(err)
					}
				}
			}
			primary, picked := mkv("primary", 100000, time.Minute), mkv("picked", 100000, time.Minute)
			primary.Codec, picked.Codec = "hevc", "hevc"
			ids := []string{"primary", "picked"}
			for i := range tc.count {
				ids = append(ids, fmt.Sprintf("alt-%d", i))
			}
			h := newHarness(t, []*fakeRelease{primary, picked}, ids, func(h *harness, _ *Options) {
				h.db = db
				h.testTranscode = copySelectionTranscoder{realDecideTranscoder: realDecideTranscoder{fakeTranscoder: h.tr}, occupiedVideoSlots: 2}
			})
			blocks := resolver.New(nil, nil, db, h.cfg, resolver.Options{})
			t.Cleanup(func() { blocks.Close() })
			h.m.deps.Resolver = queryBudgetResolver{copySelectionResolver{h.resolver}, blocks}
			h.m.deps.FetchNZB = func(_ context.Context, r core.Release) ([]byte, error) {
				return []byte("nzb-" + r.ID), nil
			}
			key := core.EpisodeKey(1396, 2, 18)
			h.catalog.titles[key] = &core.Title{Key: key, Type: core.TypeEpisode,
				ShowKey: show, ShowTitle: "Boundary Bay", Season: 2, Episode: 18, Title: "Story 2 18", Runtime: time.Minute}
			h.m.deps.Catalog = queryBudgetCatalog{h.catalog, cat}
			if _, err := db.ExecContext(ctx, `INSERT INTO resolver_bad(release_id, content_id, manual, created_at) VALUES('other-indexer', 'nzb:blocked', 1, 1)`); err != nil {
				t.Fatal(err)
			}

			for i := range h.resolver.candidates {
				r := &h.resolver.candidates[i]
				codec := "H264"
				if i < 2 {
					codec = "HEVC"
				}
				r.Name = fmt.Sprintf("Boundary.Bay.S02E18.Other.Subtitle.1080p.WEB-DL.%s-G%d", codec, i)
				r.Info = releaseparse.Parse(r.Name)
				if i >= 2 {
					if _, err := db.ExecContext(ctx, `INSERT INTO resolver_content_links(release_id, content_id, updated_at) VALUES(?, 'nzb:blocked', 1)`, r.ID); err != nil {
						t.Fatal(err)
					}
				}
			}
			caps := defaultCaps("query-budget")
			caps.Protocol = "vela"
			var previous string
			if tc.switchSource {
				first, err := h.m.PrepareWithin(ctx, 0, owner, key, caps, "primary", true)
				if err != nil {
					t.Fatal(err)
				}
				previous = first.ID
				h.m.waitResumeSaves()
			}
			opens := h.engine.openCount()
			measured, stats := store.WithQueryStats(ctx)
			measured = core.WithSourceDecision(measured, core.SourceDecision{
				Options: core.DecideOptions{DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: -1},
				Decide: func(info core.MediaInfo, _ *core.Resolution) core.Decision {
					if info.Video().Codec == "h264" {
						return core.Decision{Kind: core.DecisionDirectPlay}
					}
					return core.Decision{Kind: core.DecisionTranscode}
				},
			})
			want := "primary"
			var play *core.PlaySession
			if tc.switchSource {
				want = "picked"
				play, err = h.m.PrepareVersionSwitch(measured, 0, owner, key, caps, want, true, previous)
			} else {
				play, err = h.m.PrepareWithin(measured, 0, owner, key, caps, "", false)
			}
			if err != nil {
				t.Fatal(err)
			}
			if play.Resolution.Release.ID != want {
				t.Fatalf("release = %s, want %s", play.Resolution.Release.ID, want)
			}
			if opened := h.engine.openCount() - opens; opened != 1 {
				t.Fatalf("opened %d sources, want only the selected release", opened)
			}
			t.Logf("queries=%d rows=%d", stats.Queries(), stats.Rows())
			for _, stmt := range stats.Statements() {
				if stmt.Count > 2 || strings.Contains(stmt.SQL, "WITH episodes AS") {
					t.Logf("%d x %s", stmt.Count, strings.SplitN(stmt.SQL, "\n", 2)[0])
				}
			}
			if stats.Queries() > 30 {
				perfbudget.Exceeded(t, "preparation used %d queries, exceeding the 30-query ceiling", stats.Queries())
			}
		})
	}
}
