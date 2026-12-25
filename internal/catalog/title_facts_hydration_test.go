package catalog

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestMixedTitleFactsHydration(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	now := time.Date(2025, 1, 10, 0, 0, 0, 0, time.UTC)
	c.SetNow(func() time.Time { return now })
	premiere, aired := now.AddDate(0, -1, 0), now.AddDate(0, 0, -2)
	movie, show := core.MovieKey(11), core.ShowKey(22)
	episode, empty := core.EpisodeKey(22, 1, 1), core.MovieKey(33)
	seed := []core.Title{
		{Key: movie, Type: core.TypeMovie, Title: "Film", Year: 2024, Released: premiere,
			Genres: []string{"Mystery", "Drama"}, Keywords: []string{"heist"}, Studios: []string{"Studio"},
			Countries: []string{"CA"}, AlternativeTitles: []string{"Another Film"}},
		{Key: show, Type: core.TypeShow, Title: "Series", Released: premiere},
		{Key: episode, Type: core.TypeEpisode, Title: "Pilot", ShowKey: show, Season: 1, Episode: 1, Released: aired},
		{Key: empty, Type: core.TypeMovie, Title: "No facts"},
	}
	if err := c.upsertMany(ctx, seed, upsertOpts{browsable: true, detail: true}); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := c.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	home, providerAir := premiere.AddDate(0, 0, 4), aired.Add(time.Hour)
	exec(`INSERT INTO catalog_home_release(key,checked,earliest_ts,fallback_admitted,theatrical)
		VALUES(?,1,?,1,-1) ON CONFLICT(key) DO UPDATE SET checked=1, earliest_ts=excluded.earliest_ts, fallback_admitted=1, theatrical=-1`,
		int64(movie), home.Unix())
	exec(`INSERT INTO catalog_episode_provider_air(key,air_ts) VALUES(?,?)`, int64(episode), providerAir.Unix())
	exec(`INSERT INTO catalog_remote_trailers(key,name,url) VALUES(?,'Trailer','https://example.invalid/trailer')`, int64(movie))
	exec(`INSERT INTO catalog_people(person_tmdb,imdb) VALUES(30,'nm0000030') ON CONFLICT(person_tmdb) DO UPDATE SET imdb=excluded.imdb`)
	for _, credit := range []struct {
		person int64
		order  int
	}{{30, 0}, {20, 1}, {10, 2}, {40, 3}, {60, 8}, {50, 8}, {70, 12}} {
		exec(`INSERT INTO catalog_credits(key,person_tmdb,name,kind,ord,role,thumb,provider_id)
			VALUES(?,?,'Actor','cast',?,'Role','/actor.jpg','actor')`,
			int64(movie), credit.person, credit.order)
	}

	for _, tc := range []struct {
		name string
		set  factSet
		cast []int64
	}{
		{"full", factsFull, []int64{30, 20, 10, 40, 50, 60, 70}},
		{"list", factsList, []int64{30, 20, 10}},
		{"ranking", factSet(core.FactGenres|core.FactHomeRelease) | factRankCredits, []int64{30, 20, 10, 40, 50, 60}},
		{"export", factSet(core.FactGenres|core.FactHomeRelease) | factRowCredits, []int64{30, 20, 10}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items := []core.Title{{Key: movie, Type: core.TypeMovie}, {Key: episode, Type: core.TypeEpisode},
				{Key: show, Type: core.TypeShow}, {Key: movie, Type: core.TypeMovie}, {Key: empty, Type: core.TypeMovie}}
			readCtx, stats := store.WithQueryStats(ctx)
			stats.TrackAllStatements()
			// Without the shared facts of shows, which a page has read before.
			c.showVersionsAbsent = time.Now()
			if err := c.hydrateStoredFacts(readCtx, items, tc.set|factAirAdded); err != nil {
				t.Fatal(err)
			}
			for _, i := range []int{0, 3} {
				got := items[i]
				var cast []int64
				for _, actor := range got.Cast {
					cast = append(cast, actor.TMDB)
				}
				if !slices.Equal(cast, tc.cast) {
					t.Fatalf("copy %d credit IDs = %v, want %v", i, cast, tc.cast)
				}
				imdb, personID := "nm0000030", "actor"
				if tc.set&factRowCredits != 0 {
					imdb, personID = "", ""
				}
				if got.Cast[0].IMDB != imdb || got.Cast[0].ID != personID {
					t.Fatalf("copy %d lead credit = %+v, want IMDb %q and provider ID %q", i, got.Cast[0], imdb, personID)
				}
				if !slices.Equal(got.Genres, []string{"Drama", "Mystery"}) || got.Year != 2024 ||
					!got.HomeReleaseChecked || !got.HomeReleaseFallbackAdmitted || !got.HomeReleased.Equal(home) ||
					!got.HomeVideoReleased.Equal(home) || got.TheatricalReleaseKnown {
					t.Fatalf("copy %d has incorrect stored facts: %+v", i, got)
				}
				if tc.set == factsFull && (!slices.Equal(got.AlternativeTitles, []string{"Another Film"}) ||
					!slices.Equal(got.Keywords, []string{"heist"}) || got.RemoteTrailerName != "Trailer") {
					t.Fatalf("copy %d has incorrect detail facts: %+v", i, got)
				}
			}
			if !items[1].EpisodeAirDate.Equal(providerAir) || !items[2].AddedAt.Equal(aired) ||
				items[4].HomeReleaseChecked || len(items[4].Genres)+len(items[4].Cast) != 0 {
				t.Fatalf("incorrect episode, show or empty title facts: %+v", items)
			}
			stmts := stats.Statements()
			if len(stmts) != 1 || stmts[0].Count != 1 {
				t.Fatalf("mixed batch issued %v statements", stmts)
			}
			if store.DialectOf(c.db) != store.SQLite {
				return
			}

			bind := append([]any{ratingKeyJSON([]core.RatingKey{movie, episode, show, empty})}, airAddedArgs(now)...)
			rows, err := c.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+stmts[0].SQL, bind...)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			for rows.Next() {
				var id, parent, unused int
				var step string
				if err := rows.Scan(&id, &parent, &unused, &step); err != nil {
					t.Fatal(err)
				}
				// A series' newest episode is picked among its own episodes.
				if strings.HasPrefix(step, "SCAN catalog_") {
					t.Errorf("unexpected mixed fact plan step: %s", step)
				}
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
