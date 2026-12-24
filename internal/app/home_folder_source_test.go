package app

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/plextv"
)

// A Jellyfin or Emby Home folder pages its row's collection with these reads:
// a count, a page in the collection's own order, and the same titles without
// the ones the viewer finished.
func TestHomeFolderReadsItsCollectionInOrder(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := t.Context()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "owner-token"); err != nil {
		t.Fatal(err)
	}
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	// Members run against both key and title order.
	var movies, shows, all []core.RatingKey
	for n := range 60 {
		title := core.Title{Key: core.MovieKey(int64(900 - n)), Type: core.TypeMovie, ChildCount: 1, LeafCount: 1, Title: fmt.Sprintf("Title %d", 900-n), Released: now.AddDate(-1, 0, 0)}
		if n%2 == 1 {
			title.Key, title.Type = core.ShowKey(int64(900-n)), core.TypeShow
			shows = append(shows, title.Key)
		} else {
			movies = append(movies, title.Key)
		}
		title.IDs.TMDB = int64(900 - n)
		if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
		if title.Type == core.TypeShow {
			// A show is listed once an episode has aired.
			for _, child := range []core.Title{
				{Key: core.SeasonKey(title.IDs.TMDB, 1), ShowKey: title.Key, Type: core.TypeSeason, Season: 1, ChildCount: 1, Released: title.Released},
				{Key: core.EpisodeKey(title.IDs.TMDB, 1, 1), ShowKey: title.Key, Type: core.TypeEpisode, Season: 1, Episode: 1, Released: title.Released},
			} {
				if err := a.catalog.UpsertTitle(ctx, child, false); err != nil {
					t.Fatal(err)
				}
			}
		}
		all = append(all, title.Key)
	}
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	id, err := collections.ImportTitlesTx(ctx, tx, 0, owner.ID, "Mixed", all, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, key := range movies[:2] {
		if err := a.state.Scrobble(ctx, owner.ID, key); err != nil {
			t.Fatal(err)
		}
	}
	exp, err := a.newSurfaceExperience("jellyfin")
	if err != nil {
		t.Fatal(err)
	}
	unwatched := false
	left := slices.DeleteFunc(slices.Clone(all), func(key core.RatingKey) bool { return slices.Contains(movies[:2], key) })
	for name, test := range map[string]struct {
		ctx   context.Context
		q     frontend.ItemQuery
		want  []core.RatingKey
		total int
	}{
		"count":          {ctx, frontend.ItemQuery{Limit: 1}, all[:1], 60},
		"page":           {ctx, frontend.ItemQuery{Offset: 20, Limit: 30}, all[20:50], 60},
		"shows":          {ctx, frontend.ItemQuery{Limit: 50, Types: []core.MediaType{core.TypeShow}}, shows, 30},
		"unwatched page": {ctx, frontend.ItemQuery{Limit: 50, Watched: &unwatched}, left[:50], 58},
		"all unwatched":  {frontend.WithExportTitlesOnly(ctx), frontend.ItemQuery{Watched: &unwatched}, left, 58},
	} {
		t.Run(name, func(t *testing.T) {
			test.q.MediaBrowserTypes = true
			page, err := exp.Children(test.ctx, owner, core.Device{ID: "tv"}, core.SmartKey(id), test.q)
			if err != nil {
				t.Fatal(err)
			}
			got := make([]core.RatingKey, len(page.Items))
			for n, item := range page.Items {
				got[n] = item.Key
			}
			if page.Total != test.total || !slices.Equal(got, test.want) {
				t.Fatalf("total %d, want %d; titles %v, want %v", page.Total, test.total, got, test.want)
			}
		})
	}
}
