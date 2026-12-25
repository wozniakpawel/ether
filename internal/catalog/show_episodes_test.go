package catalog

import (
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// What pages share about the episodes of a show is always what the episodes say,
// whatever is written in between, for everybody and at any time.
func TestSharedShowEpisodesFollowEveryChange(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := start
	c.SetNow(func() time.Time { return now })
	r := rand.New(rand.NewPCG(1, 2))
	shows := []core.RatingKey{core.ShowKey(11), core.ShowKey(12), core.ShowKey(13), core.ShowKey(14)}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := c.db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	date := func() int64 {
		if r.IntN(6) == 0 {
			return 0 // unknown
		}
		return start.Add(time.Duration(r.IntN(400)-200) * time.Hour).Unix()
	}
	for _, show := range shows {
		exec(`INSERT INTO catalog_titles(key,type,tmdb_id,title,browsable) VALUES(?,'show',?,'Show',1)`, int64(show), show.TMDB())
	}
	write := func() string {
		show := shows[r.IntN(len(shows))]
		season, episode := r.IntN(3), 1+r.IntN(5)
		seasonKey, episodeKey := core.SeasonKey(show.TMDB(), season), core.EpisodeKey(show.TMDB(), season, episode)
		switch n := r.IntN(18); n {
		case 0, 1, 2:
			exec(`INSERT INTO catalog_titles(key,type,show_key,season,episode,title,adult,released_ts) VALUES(?,'episode',?,?,?,'E',?,?)
				ON CONFLICT(key) DO UPDATE SET released_ts=excluded.released_ts`, int64(episodeKey), int64(show), season, episode, r.IntN(8)/7, date())
			return "episode"
		case 3:
			exec(`INSERT INTO catalog_titles(key,type,show_key,season,title,child_count,detail,released_ts) VALUES(?,'season',?,?,'S',?,?,?)
				ON CONFLICT(key) DO UPDATE SET released_ts=excluded.released_ts`, int64(seasonKey), int64(show), season, r.IntN(6), r.IntN(2), date())
			return "season"
		case 4:
			exec(`UPDATE catalog_titles SET child_count=? WHERE key=?`, r.IntN(6), int64(seasonKey))
			return "a season's own count"
		case 5:
			exec(`UPDATE catalog_titles SET detail=1-detail WHERE key=?`, int64(seasonKey))
			return "a season's details"
		case 6:
			exec(`DELETE FROM catalog_titles WHERE key=?`, int64(episodeKey))
			return "episode gone"
		case 7:
			exec(`UPDATE catalog_titles SET adult=1-adult WHERE key=?`, int64(episodeKey))
			return "adult"
		case 8:
			exec(`UPDATE catalog_titles SET season=? WHERE key=?`, r.IntN(3), int64(episodeKey))
			return "moved to another season"
		case 9:
			exec(`UPDATE catalog_titles SET show_key=? WHERE key=?`, int64(shows[r.IntN(len(shows))]), int64(episodeKey))
			return "moved to another show"
		case 11, 12:
			// Made by hand, or stored for another order: keys of their own.
			manual := []string{"", "episode"}[r.IntN(2)]
			exec(`INSERT INTO catalog_titles(key,type,show_key,season,episode,title,released_ts,manual_type) VALUES(?,'episode',?,?,?,'E',?,?)
				ON CONFLICT(key) DO UPDATE SET released_ts=excluded.released_ts,manual_type=excluded.manual_type`, int64(5000000000000000)+show.TMDB()*1000+int64(season*10+episode), int64(show), r.IntN(6), episode, date(), manual)
			return "an episode with a key of its own"
		case 13:
			// Of two seasons with one number, which one counts is left to chance.
			manual, season := []string{"", "season"}[r.IntN(2)], season+3
			exec(`INSERT INTO catalog_titles(key,type,show_key,season,title,child_count,released_ts,manual_type) VALUES(?,'season',?,?,'S',?,?,?)
				ON CONFLICT(key) DO UPDATE SET released_ts=excluded.released_ts,manual_type=excluded.manual_type`, int64(3900000000000000)+show.TMDB()*100+int64(season), int64(show), season, r.IntN(6), date(), manual)
			return "a season made by hand"
		case 14:
			exec(`UPDATE catalog_titles SET manual_type=? WHERE key=?`, []string{"", "episode"}[r.IntN(2)], int64(episodeKey))
			return "an episode taken over by hand"
		case 15:
			exec(`DELETE FROM catalog_titles WHERE key=?`, int64(show))
			return "the show's own row gone"
		case 16:
			exec(`INSERT INTO catalog_titles(key,type,tmdb_id,title,browsable,released_ts) VALUES(?,'show',?,'Show',1,?) ON CONFLICT(key) DO UPDATE SET released_ts=excluded.released_ts`, int64(show), show.TMDB(), date())
			return "the show's own row"
		case 10:
			now = now.Add(time.Duration(r.IntN(30)-10) * time.Hour)
			return "time"
		default:
			exec(`INSERT INTO state_watch(user_id,rating_key,view_count) VALUES(?,?,?) ON CONFLICT(user_id,rating_key) DO UPDATE SET view_count=excluded.view_count`, 1+r.IntN(2), int64(episodeKey), r.IntN(3))
			return "played"
		}
	}
	for step := range 900 {
		what := fmt.Sprintf("step %d, %s", step, write())
		shared, err := c.loadAiredCounts(ctx, now, shows)
		if err != nil {
			t.Fatal(err)
		}
		anew, err := c.queryAiredCounts(ctx, c.db, now, shows)
		if err != nil || !reflect.DeepEqual(shared, anew) {
			t.Fatalf("%s: counts\n%v\nwant\n%v, %v", what, shared, anew, err)
		}
		for user := int64(1); user <= 2; user++ {
			got, err := c.AiredEpisodeTallies(ctx, user, shows, now, nil)
			if err != nil {
				t.Fatal(err)
			}
			// An episode of no show to judge leaves the way through all episodes.
			want, err := c.AiredEpisodeTallies(ctx, user, shows, now, []core.RatingKey{core.EpisodeKey(999, 1, 1)})
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("%s: viewer %d\n%v\nwant\n%v, %v", what, user, got, want, err)
			}
		}
		items := make([]core.Title, len(shows))
		for i, show := range shows {
			items[i] = core.Title{Key: show, Type: core.TypeShow}
		}
		if err := c.applyAirAddedTimes(ctx, items, now); err != nil {
			t.Fatal(err)
		}
		want, err := queryAirAddedTimes(ctx, c.db, airAddedSQL, shows, now)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range items {
			if !item.AddedAt.Equal(want[item.Key]) {
				t.Fatalf("%s: %d was added %v, want %v", what, item.Key, item.AddedAt, want[item.Key])
			}
		}
	}
}

// The episodes of a show are read once, for all pages and viewers, and again
// only for the show that changed or when an episode airs.
func TestShowEpisodesAreReadOnce(t *testing.T) {
	c := newChunkTestCatalog(t)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c.SetNow(func() time.Time { return now })
	shows := []core.RatingKey{core.ShowKey(1), core.ShowKey(2)}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := c.db.ExecContext(t.Context(), q, args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, show := range shows {
		exec(`INSERT INTO catalog_titles(key,type,tmdb_id,title) VALUES(?,'show',?,'Show')`, int64(show), show.TMDB())
		for episode := 1; episode <= 3; episode++ {
			exec(`INSERT INTO catalog_titles(key,type,show_key,season,episode,title,released_ts) VALUES(?,'episode',?,1,?,'E',?)`,
				int64(core.EpisodeKey(show.TMDB(), 1, episode)), int64(show), episode, now.Add(time.Duration(episode-3)*time.Hour+time.Hour).Unix())
		}
	}
	read := func() (queries int64, episodes int) {
		ctx, stats := store.WithQueryStats(context.Background())
		facts, err := c.showEpisodeFacts(ctx, now, shows)
		if err != nil || len(facts) != 2 {
			t.Fatalf("%v, %v", facts, err)
		}
		return stats.Queries(), slices.Max(slices.Collect(maps.Values(facts[shows[0]].tally)))
	}
	first, episodes := read()
	if first < 3 || episodes != 2 {
		t.Fatalf("first: %d queries, %d episodes", first, episodes)
	}
	if again, _ := read(); again != 1 {
		t.Errorf("again: %d queries", again)
	}
	exec(`UPDATE catalog_titles SET title='New name' WHERE show_key=?`, int64(shows[0]))
	if again, _ := read(); again != 1 {
		t.Errorf("after a new name: %d queries", again)
	}
	now = now.Add(2 * time.Hour)
	if again, episodes := read(); again == 1 || episodes != 3 {
		t.Errorf("after an episode aired: %d queries, %d episodes", again, episodes)
	}
	exec(`UPDATE catalog_titles SET adult=1 WHERE key=?`, int64(core.EpisodeKey(1, 1, 1)))
	if again, episodes := read(); again == 1 || episodes != 2 {
		t.Errorf("after a change: %d queries, %d episodes", again, episodes)
	}
	exec(`DELETE FROM catalog_show_version`)
	if facts, err := c.showEpisodeFacts(t.Context(), now, shows); facts != nil || err != nil {
		t.Errorf("without versions: %v, %v", facts, err)
	}
}
