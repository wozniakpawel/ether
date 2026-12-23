package admin_test

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

type namesakeHelper struct {
	fakeHelper
	titles, episodes []core.Title
}

func (n *namesakeHelper) SearchAllTitles(context.Context, string, core.MediaType, int) ([]core.Title, error) {
	return slices.Clone(n.titles), nil
}

func (n *namesakeHelper) SearchEpisodeTitles(context.Context, string, int) ([]core.Title, error) {
	return slices.Clone(n.episodes), nil
}

// Six cards are few: films and episodes that few people know and that are
// called "Home" leave room for Home Alone.
func TestCommandSearchKeepsKnownTitles(t *testing.T) {
	helper := &namesakeHelper{titles: []core.Title{
		{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Home", Year: 2015, VoteCount: 3900},
		{Key: core.MovieKey(2), Type: core.TypeMovie, Title: "Home", Year: 2009, VoteCount: 700},
		{Key: core.MovieKey(3), Type: core.TypeMovie, Title: "Home", Year: 2008, VoteCount: 90},
		{Key: core.ShowKey(4), Type: core.TypeShow, Title: "Home", Year: 2020, VoteCount: 60},
		{Key: core.MovieKey(5), Type: core.TypeMovie, Title: "Home Alone", Year: 1990, VoteCount: 11500},
		{Key: core.MovieKey(6), Type: core.TypeMovie, Title: "Home Alone 2: Lost in New York", Year: 1992, VoteCount: 9800},
		{Key: core.MovieKey(7), Type: core.TypeMovie, Title: "Hope", Year: 2013, VoteCount: 5000},
	}}
	for i := range int64(6) {
		helper.episodes = append(helper.episodes, core.Title{Key: core.EpisodeKey(100+i, 1, 1), Type: core.TypeEpisode, Title: "Home", ShowTitle: string(rune('A' + i)), Season: 1, Episode: 1})
	}
	store := newStore(t, func(c *config.Config) { seededConfig(c); c.SetupComplete = true })
	h := admin.NewHandler(admin.Deps{Config: store, IsOwnerToken: storedOwner(store), CatalogHelper: helper})
	rec := serve(h, authed(req(http.MethodPost, "/ether/api/catalog/search?q=home&limit=6&all=1&includeEpisodes=1", "")))
	var body struct{ Items []admin.TitleCard }
	if err := json.Unmarshal(rec.Body.Bytes(), &body); rec.Code != http.StatusOK || err != nil {
		t.Fatalf("status %d, %v: %s", rec.Code, err, rec.Body)
	}
	var got []string
	for _, item := range body.Items {
		got = append(got, item.Title)
	}
	want := []string{"Home", "Home", "Home", "Home", "Home Alone", "Home Alone 2: Lost in New York"}
	if !slices.Equal(got, want) || body.Items[0].Year != 2015 {
		t.Fatalf("cards %q, want %q with the 2015 film first", got, want)
	}
}
