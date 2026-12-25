package livetv

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

// genreGuide is a provider's lineup. Every channel shows "past" until an hour
// before at, "now" for the hour around it and "next" after that.
func genreGuide(at time.Time, stream string, channels map[string][3]string) Source {
	stamp := func(at time.Time) string { return at.UTC().Format("20060102150405 -0700") }
	playlist, guide := "#EXTM3U\n", "<tv>"
	for id, genres := range channels {
		playlist += fmt.Sprintf("#EXTINF:-1 tvg-id=%q catchup=\"default\" catchup-days=\"2\" catchup-source=\"%s/archive?utc={utc}\",%s\n%s/%s.m3u8\n", id, stream, id, stream, id)
		guide += fmt.Sprintf("<channel id=%q><display-name>%s</display-name></channel>", id, id)
		for i, genre := range genres {
			start := at.Add(time.Duration(i-1)*time.Hour - 30*time.Minute)
			if genre != "" {
				genre = "<category>Series</category><category>" + genre + "</category>"
			}
			guide += fmt.Sprintf("<programme channel=%q start=%q stop=%q><title>%s %d</title>%s</programme>", id, stamp(start), stamp(start.Add(time.Hour)), id, i, genre)
		}
	}
	return Source{ID: "provider", Name: "Provider", Playlist: playlist, Guide: guide + "</tv>"}
}

// A channel that is playing when a programme with a blocked genre begins ends
// for this viewer as it does when a programme above their age limit begins,
// and can be watched again after it. A viewer without limits goes on.
func TestBlockedGenreBeginsOnAPlayingChannel(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\nmedia.ts\n")
	}))
	defer upstream.Close()
	start := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	var clock atomic.Int64
	clock.Store(start.Unix())
	child := &core.User{ID: 3}
	s := testService(t, Options{HTTPClient: upstream.Client(), Now: func() time.Time { return time.Unix(clock.Load(), 0).UTC() },
		BlockedGenres: func(u *core.User) []string {
			if u.ID == child.ID {
				return []string{" horror "}
			}
			return nil
		}})
	ctx := t.Context()
	src := genreGuide(start, upstream.URL, map[string][3]string{"one": {"Drama", "Drama", "HORROR"}})
	if _, err := s.ImportSource(ctx, src); err != nil {
		t.Fatal(err)
	}
	channels, err := s.AllowedChannels(ctx, child)
	if err != nil || len(channels) != 1 {
		t.Fatalf("channels before: %v %v", channels, err)
	}
	parent := &core.User{ID: 2}
	watching := map[*core.User]string{}
	for _, u := range []*core.User{parent, child} {
		info, err := s.Tune(ctx, u, channels[0].ID, core.ClientCaps{})
		if err != nil {
			t.Fatal(u.ID, err)
		}
		if _, err := s.Session(ctx, info.ID, u); err != nil {
			t.Fatal(u.ID, err)
		}
		watching[u] = info.ID
	}
	clock.Store(start.Add(time.Hour).Unix())
	if _, err := s.Session(ctx, watching[child], child); !errors.Is(err, core.ErrUnauthorized) {
		t.Errorf("the blocked programme goes on: %v", err)
	}
	if _, err := s.Tune(ctx, child, channels[0].ID, core.ClientCaps{}); err == nil {
		t.Error("the blocked programme could be tuned")
	}
	if _, err := s.Session(ctx, watching[parent], parent); err != nil {
		t.Errorf("another viewer's channel ended: %v", err)
	}
	clock.Store(start.Add(2 * time.Hour).Unix()) // nothing is known of this hour
	if _, err := s.Tune(ctx, child, channels[0].ID, core.ClientCaps{}); err != nil {
		t.Errorf("the channel stays away afterwards: %v", err)
	}
}

// A blocked genre is decided from one read of the programmes on now, however
// many channels there are, and costs a viewer without limits nothing.
func TestBlockedGenreQueriesDoNotGrowWithChannels(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	const blocked, free, rated = 3, 2, 4
	look := func(channels int) map[int64]int64 {
		s := testService(t, Options{DB: store.OpenTest(t), Now: func() time.Time { return now }, BlockedGenres: func(u *core.User) []string {
			if u.ID == blocked {
				return []string{"horror"}
			}
			return nil
		}})
		lineup := map[string][3]string{}
		for i := range channels {
			genres := [3]string{"Drama", "Drama", "Drama"}
			if i%4 == 0 {
				genres = [3]string{"Horror", "Horror", "Drama"}
			}
			lineup[fmt.Sprintf("c%03d", i)] = genres
		}
		if _, err := s.ImportSource(ctx, genreGuide(now, "https://example.invalid", lineup)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Channels(ctx); err != nil {
			t.Fatal(err)
		}
		out := map[int64]int64{}
		for _, id := range []int64{free, blocked, rated} {
			u := &core.User{ID: id}
			if id == rated {
				u.MaxContentRating = "PG"
			}
			statsCtx, stats := store.WithQueryStats(ctx)
			seen, err := s.AllowedChannels(statsCtx, u)
			if err != nil {
				t.Fatal(err)
			}
			want := map[int64]int{free: channels, blocked: channels - channels/4, rated: 0}[id]
			if len(seen) != want {
				t.Errorf("viewer %d sees %d of %d channels, want %d", id, len(seen), channels, want)
			}
			out[id] = stats.Queries()
		}
		page, err := (liveTVHost{s: s}).CatchUpItems(ctx, &core.User{ID: blocked}, frontend.CatchUpQuery{Home: true, Recursive: true, Limit: 1000})
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Items) != channels-channels/4 {
			t.Errorf("catch-up row has %d titles, want %d", len(page.Items), channels-channels/4)
		}
		return out
	}
	few, many := look(8), look(600)
	t.Log("queries for 8 channels", few, "for 600", many)
	if many[free] != few[free] || many[blocked] > many[rated] {
		t.Errorf("queries for 8 channels %v, for 600 %v", few, many)
	}
}

// Nobody knows yet what an own channel shows while its schedule is built. The
// search leaves it out for a viewer whom that could concern.
func TestSearchLeavesOutAChannelWhoseProgrammeIsUnknown(t *testing.T) {
	ctx := t.Context()
	s := testService(t, Options{BlockedGenres: func(u *core.User) []string {
		if u.ID == 3 {
			return []string{"horror"}
		}
		return nil
	}})
	c, err := s.SaveChannel(ctx, testChannel())
	if err != nil {
		t.Fatal(err)
	}
	s.virtualGuide.mu.Lock()
	clear(s.virtualGuide.entries)
	s.virtualGuide.mu.Unlock()
	for id, want := range map[int64]int{2: 1, 3: 0} {
		found, err := s.searchAllowedChannels(ctx, &core.User{ID: id}, []string{c.ID})
		if err != nil || len(found) != want {
			t.Errorf("viewer %d finds %d channels, want %d: %v", id, len(found), want, err)
		}
	}
}
