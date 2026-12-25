package app

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plextv"
)

// A running download is no reason for the checks of new releases, the training
// of recommendations and the plugins to wait. A film is. A node that is drained
// waits for both.
func TestDownloadIsNoViewer(t *testing.T) {
	media := &operabilityMedia{tmdb: 999, relID: "film", body: make([]byte, 1<<20)}
	a := setupTestAppConfigured(t, true, Options{FixtureMedia: media, FixtureTranscoder: &operabilityTranscoder{max: 1}}, func(c *config.Config) {
		c.Catalog.TMDBDisabled = true
		for i := range c.Quality.Profiles {
			c.Quality.Profiles[i].MinSizeMBPerMin, c.Quality.Profiles[i].MaxSizeMBPerMin = 0, 0
		}
	})
	ctx := t.Context()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	viewer, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	title := core.Title{Key: core.MovieKey(999), Type: core.TypeMovie, IDs: core.IDs{TMDB: 999}, Title: "Fixture", Year: 2000, Released: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), Popularity: 100, VoteCount: 10000}
	if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
		t.Fatal(err)
	}
	for _, download := range []bool{true, false} {
		caps := core.ClientCaps{ClientID: "phone", Containers: []string{"mp4"}, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}, Download: download}
		ps, err := a.playback.Prepare(ctx, viewer, title.Key, caps)
		if err != nil {
			t.Fatal(err)
		}
		if a.somebodyWatches() == download || a.nodeLoad() != 1 {
			t.Errorf("download %v: somebody watches %v, %d sessions", download, a.somebodyWatches(), a.nodeLoad())
		}
		a.playback.Stop(ps.ID)
	}
}
