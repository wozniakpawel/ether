package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/markers"
)

// The requests Infuse 8.5 sent when a viewer opened an episode's page and
// pressed Play. Only the opened episode is looked up, and only once.
func TestInfuseEpisodePageLooksUpTheOpenedEpisodeOnce(t *testing.T) {
	var asked atomic.Int32
	var episodes sync.Map
	answer := make(chan struct{})
	release := sync.OnceFunc(func() { close(answer) })
	defer release()
	introDB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		episodes.Store(r.URL.Query().Get("episode"), true)
		<-answer
		_, _ = io.WriteString(w, `{"group_duration_ms":2901000,"intro":[{"start_ms":314499,"end_ms":331126}]}`)
	}))
	defer introDB.Close()
	automaticSubtitleBrokerFlow(t, "jellyfin", automaticSubtitleFixture{mounted: func(ctx context.Context, a *App, viewer *core.Viewer, _ core.RatingKey, _ func() (int32, int32)) {
		a.markers = markers.New(markers.Options{DB: a.db, Enabled: true, BaseURL: introDB.URL, HTTPClient: &http.Client{Timeout: time.Minute}})
		defer a.markers.Close()
		defer release()
		aired := time.Date(2008, 1, 27, 0, 0, 0, 0, time.UTC)
		show := core.Title{Key: core.ShowKey(1396), Type: core.TypeShow, IDs: core.IDs{TMDB: 1396}, Title: "Fixture Show", Year: 2008, Released: aired, Popularity: 100, VoteCount: 10000}
		season := core.Title{Key: core.SeasonKey(1396, 1), Type: core.TypeSeason, ShowKey: show.Key, ParentKey: show.Key, ShowTitle: show.Title, ShowIDs: show.IDs, Title: "Season 1", Season: 1, Released: aired}
		titles := []core.Title{show, season}
		episodeID := func(n int) string { return ids.RatingKeyGUID(core.EpisodeKey(1396, 1, n)) }
		for n := 1; n <= 5; n++ {
			titles = append(titles, core.Title{Key: core.EpisodeKey(1396, 1, n), Type: core.TypeEpisode, ShowKey: show.Key, ParentKey: season.Key, ShowTitle: show.Title, ShowIDs: show.IDs, Title: fmt.Sprintf("Fixture Episode %d", n), Season: 1, Episode: n, Released: aired, Runtime: 47 * time.Minute})
		}
		for _, title := range titles {
			if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
				t.Fatal(err)
			}
		}
		c := newMountedClient(ctx, t, a, viewer, "jellyfin", "Infuse-Direct")
		showID, seasonID := ids.RatingKeyGUID(show.Key), ids.RatingKeyGUID(season.Key)
		segments := func(n int) []string {
			t.Helper()
			var doc struct{ Items []struct{ Type string } }
			if err := json.Unmarshal([]byte(c.call(http.MethodGet, "/MediaSegments/"+episodeID(n), "")), &doc); err != nil {
				t.Fatal(err)
			}
			kinds := []string{}
			for _, segment := range doc.Items {
				kinds = append(kinds, segment.Type)
			}
			return kinds
		}
		read := func(paths ...string) {
			var wg sync.WaitGroup
			for _, path := range paths {
				wg.Go(func() { c.call(http.MethodGet, path, "") })
			}
			wg.Wait()
		}
		const fields = "?fields=MediaSources,Overview"

		// Home, the show, its lists and the neighbours in the season strip.
		read("/Items/Latest", "/Shows/NextUp", "/Items?Ids="+episodeID(1), "/Items/"+showID+fields, "/Shows/"+showID+"/Seasons", "/Shows/"+showID+"/Episodes",
			"/Items/"+showID+"/LocalTrailers", "/Items/"+showID+"/SpecialFeatures", "/Items/"+seasonID+"/LocalTrailers", "/Items/"+seasonID+"/SpecialFeatures",
			"/Items/"+episodeID(2)+fields, "/Items/"+episodeID(3)+fields, "/Items/"+episodeID(4)+fields, "/Items/"+episodeID(5)+fields)
		time.Sleep(100 * time.Millisecond)
		if n := asked.Load(); n != 0 {
			t.Fatalf("TheIntroDB asked %d times before an episode was opened", n)
		}

		// The opened episode: nine item reads, its extras twice. TheIntroDB is
		// silent until release, so none of these answers waits for it.
		var opened []string
		for range 9 {
			opened = append(opened, "/Items/"+episodeID(1)+fields)
		}
		for range 2 {
			opened = append(opened, "/Items/"+episodeID(1)+"/LocalTrailers", "/Items/"+episodeID(1)+"/SpecialFeatures")
		}
		read(opened...)
		if got := segments(1); len(got) != 0 {
			t.Fatalf("segments before TheIntroDB answered: %v", got)
		}
		release()
		deadline := time.Now().Add(20 * time.Second)
		for len(segments(1)) == 0 && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		// Play reads the segments of the queued episodes too, before PlaybackInfo.
		if got := segments(1); len(got) != 1 || got[0] != "Intro" {
			t.Fatalf("segments %v, TheIntroDB asked %d times", got, asked.Load())
		}
		if got := segments(2); len(got) != 0 {
			t.Fatalf("segments of a neighbour: %v", got)
		}
		// Back on the page after the play; other parameters bypass the page cache.
		read("/Items/"+episodeID(1)+"/LocalTrailers?fields=Path", "/Items/"+episodeID(1)+"/SpecialFeatures?fields=Path")
		time.Sleep(100 * time.Millisecond)
		if _, ok := episodes.Load("1"); !ok || asked.Load() != 1 {
			t.Fatalf("TheIntroDB asked %d times, for the opened episode: %v", asked.Load(), ok)
		}
	}})
}
