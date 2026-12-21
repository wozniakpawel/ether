package app

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/favorites"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/watchlist"
)

func TestHeartIsWatchlistOnMediaBrowserClients(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := context.Background()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "owner-token"); err != nil {
		t.Fatal(err)
	}
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	aliceID, err := local.CreateViewer(ctx, "alice", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	bobID, err := local.CreateViewer(ctx, "bob", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	if err = a.users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	alice, bob := &core.User{ID: aliceID}, &core.User{ID: bobID}

	released := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	film := core.Title{Key: core.MovieKey(701), Type: core.TypeMovie, IDs: core.IDs{TMDB: 701}, Title: "Heart Film", Runtime: time.Hour, Released: released}
	liked := core.Title{Key: core.MovieKey(702), Type: core.TypeMovie, IDs: core.IDs{TMDB: 702}, Title: "Liked Film", Runtime: time.Hour, Released: released}
	series := core.Title{Key: core.ShowKey(703), Type: core.TypeShow, IDs: core.IDs{TMDB: 703}, Title: "Heart Series", ContentRating: "TV-14", Released: released, Popularity: 50}
	season := core.Title{Key: core.SeasonKey(703, 1), ShowKey: series.Key, Type: core.TypeSeason, Season: 1, Title: "Season 1", ShowTitle: series.Title, Released: released, ChildCount: 2}
	episode := core.Title{Key: core.EpisodeKey(703, 1, 1), ShowKey: series.Key, Type: core.TypeEpisode, Season: 1, Episode: 1, Title: "Heart Pilot", ShowTitle: series.Title, Released: released}
	episode2 := episode
	episode2.Key, episode2.Episode, episode2.Title = core.EpisodeKey(703, 1, 2), 2, "Heart Second"
	for _, title := range []core.Title{film, liked, series} {
		if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	for _, child := range []core.Title{season, episode, episode2} {
		if err := a.catalog.UpsertTitle(ctx, child, false); err != nil {
			t.Fatal(err)
		}
	}
	// A favourite from before the switch: it must outlive the switch both ways.
	if _, err := a.favorites.Set(ctx, alice, favorites.Subject{Kind: favorites.KindTitle, ID: liked.Key.String()}, true); err != nil {
		t.Fatal(err)
	}

	for _, surface := range []string{"jellyfin", "emby"} {
		t.Run(surface, func(t *testing.T) {
			inst, err := a.frontends.registry.Mount(ctx, core.Protocol(surface))
			if err != nil {
				t.Fatal(err)
			}
			defer a.frontends.registry.Unmount(ctx, core.Protocol(surface))
			devices := map[string]string{}
			call := func(method, path, token string) *httptest.ResponseRecorder {
				w := httptest.NewRecorder()
				r := httptest.NewRequest(method, path, strings.NewReader(""))
				r.RemoteAddr = "192.0.2.20:1234"
				r.Header.Set("Authorization", `MediaBrowser Client="Infuse-Direct", DeviceId="`+devices[token]+`", Device="iPhone", Version="8.0", Token="`+token+`"`)
				inst.Handler().ServeHTTP(w, r)
				return w
			}
			login := func(name string) (token, uid string) {
				w := httptest.NewRecorder()
				r := httptest.NewRequest("POST", "/Users/AuthenticateByName", strings.NewReader(`{"Username":"`+name+`","Pw":"password-1234"}`))
				r.RemoteAddr = "192.0.2.20:1234"
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("Authorization", `MediaBrowser Client="Infuse-Direct", DeviceId="heart-`+surface+`-`+name+`", Device="iPhone", Version="8.0"`)
				inst.Handler().ServeHTTP(w, r)
				var body struct {
					AccessToken string
					User        struct {
						ID string `json:"Id"`
					}
				}
				if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil {
					t.Fatalf("login %s %d %s", name, w.Code, w.Body)
				}
				devices[body.AccessToken] = "heart-" + surface + "-" + name
				return body.AccessToken, body.User.ID
			}
			aliceToken, aliceUID := login("alice")
			bobToken, bobUID := login("bob")
			favourite := func(token, uid string, key core.RatingKey) bool {
				t.Helper()
				res := call("GET", "/Users/"+uid+"/Items/"+ids.RatingKeyGUID(key), token)
				var item struct{ UserData struct{ IsFavorite bool } }
				if res.Code != 200 || json.Unmarshal(res.Body.Bytes(), &item) != nil {
					t.Fatalf("item %s %d %s", key, res.Code, res.Body)
				}
				return item.UserData.IsFavorite
			}
			heart := func(method string, key core.RatingKey) {
				t.Helper()
				res := call(method, "/Users/"+aliceUID+"/FavoriteItems/"+ids.RatingKeyGUID(key), aliceToken)
				if res.Code != 200 {
					t.Fatalf("%s heart %s = %d %s", method, key, res.Code, res.Body)
				}
			}
			favouritesList := func(token, uid string) string {
				t.Helper()
				res := call("GET", "/Users/"+uid+"/Items?Recursive=true&Filters=IsFavorite&IncludeItemTypes=Movie,Series", token)
				if res.Code != 200 {
					t.Fatalf("favourites list %d %s", res.Code, res.Body)
				}
				return res.Body.String()
			}

			if err := a.favorites.SetHeartIsWatchlist(ctx, alice, true); err != nil {
				t.Fatal(err)
			}
			if favourite(aliceToken, aliceUID, liked.Key) {
				t.Fatal("a real favourite film shows as hearted while the heart is the watchlist")
			}
			heart("POST", film.Key)
			if on, _ := a.watchlist.Contains(ctx, aliceID, film.Key); !on {
				t.Fatal("heart on a film did not reach the watchlist")
			}
			if yes, _ := a.favorites.Has(ctx, alice, favorites.Subject{Kind: favorites.KindTitle, ID: film.Key.String()}); yes {
				t.Fatal("heart on a film also wrote a favourite")
			}
			if !favourite(aliceToken, aliceUID, film.Key) {
				t.Fatal("hearted film is not IsFavorite")
			}
			// The heart on an episode, then on a second one, lands the series once.
			heart("POST", episode.Key)
			heart("POST", episode2.Key)
			keys, _, err := a.watchlist.TitleKeys(ctx, aliceID, 10)
			if err != nil || len(keys) != 2 || !slices.Contains(keys, series.Key) || !slices.Contains(keys, film.Key) {
				t.Fatalf("watchlist after episode hearts = %v %v", keys, err)
			}
			if !favourite(aliceToken, aliceUID, series.Key) || !favourite(aliceToken, aliceUID, episode2.Key) || !favourite(aliceToken, aliceUID, season.Key) {
				t.Fatal("series, season and episode do not follow the series' watchlist state")
			}
			list := favouritesList(aliceToken, aliceUID)
			if !strings.Contains(list, "Heart Film") || !strings.Contains(list, "Heart Series") || strings.Contains(list, "Liked Film") {
				t.Fatalf("favourites filter does not show the watchlist: %s", list)
			}
			if !strings.Contains(list, `"IsFavorite":true`) {
				t.Fatalf("list items are not IsFavorite: %s", list)
			}

			// Bob is unaffected.
			if favourite(bobToken, bobUID, film.Key) {
				t.Fatal("alice's heart reached bob")
			}
			res := call("POST", "/Users/"+bobUID+"/FavoriteItems/"+ids.RatingKeyGUID(film.Key), bobToken)
			if res.Code != 200 {
				t.Fatalf("bob heart %d %s", res.Code, res.Body)
			}
			if on, _ := a.watchlist.Contains(ctx, bobID, film.Key); on {
				t.Fatal("bob's heart reached his watchlist with the switch off")
			}
			if yes, _ := a.favorites.Has(ctx, bob, favorites.Subject{Kind: favorites.KindTitle, ID: film.Key.String()}); !yes {
				t.Fatal("bob's heart is not a real favourite")
			}

			heart("DELETE", episode.Key)
			heart("DELETE", film.Key)
			if on, _ := a.watchlist.Contains(ctx, aliceID, film.Key); on {
				t.Fatal("un-heart did not remove the film from the watchlist")
			}
			if favourite(aliceToken, aliceUID, series.Key) {
				t.Fatal("un-hearted series is still IsFavorite")
			}

			// Off again: real favourites are back, untouched.
			heart("POST", film.Key)
			if err := a.favorites.SetHeartIsWatchlist(ctx, alice, false); err != nil {
				t.Fatal(err)
			}
			if !favourite(aliceToken, aliceUID, liked.Key) || favourite(aliceToken, aliceUID, film.Key) {
				t.Fatal("switch off did not restore real favourites")
			}
			if on, _ := a.watchlist.Contains(ctx, aliceID, film.Key); !on {
				t.Fatal("switch off removed a watchlist item")
			}
			if _, err := a.watchlist.Mutate(ctx, alice, film.Key, false, watchlist.MembershipWrite); err != nil {
				t.Fatal(err)
			}
			if _, err := a.favorites.Set(ctx, bob, favorites.Subject{Kind: favorites.KindTitle, ID: film.Key.String()}, false); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestHeartWatchlistMapsSeasonsAndEpisodesToTheirSeries(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := context.Background()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "owner-token"); err != nil {
		t.Fatal(err)
	}
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	released := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	series := core.Title{Key: core.ShowKey(801), Type: core.TypeShow, IDs: core.IDs{TMDB: 801}, Title: "Mapped Series", Released: released}
	if err := a.catalog.UpsertTitle(ctx, series, true); err != nil {
		t.Fatal(err)
	}
	if err := a.favorites.SetHeartIsWatchlist(ctx, owner, true); err != nil {
		t.Fatal(err)
	}
	h := heartWatchlist{a: a, protocol: "jellyfin"}
	episode, season := core.EpisodeKey(801, 1, 2), core.SeasonKey(801, 1)
	for _, key := range []core.RatingKey{episode, season} {
		if handled, err := h.set(ctx, owner, key, true); !handled || err != nil {
			t.Fatalf("heart %s handled=%v err=%v", key, handled, err)
		}
	}
	keys, all, err := a.watchlist.TitleKeys(ctx, owner.ID, 10)
	if err != nil || !all || len(keys) != 1 || keys[0] != series.Key {
		t.Fatalf("watchlist after episode and season hearts = %v %v %v", keys, all, err)
	}
	got, err := h.hasMany(ctx, owner, []core.RatingKey{episode, season, series.Key, core.MovieKey(9)}, func(keys []core.RatingKey) (map[core.RatingKey]bool, error) {
		if len(keys) != 1 || keys[0] != core.MovieKey(9) {
			t.Fatalf("favourites asked for %v", keys)
		}
		return map[core.RatingKey]bool{core.MovieKey(9): false}, nil
	})
	if err != nil || !got[episode] || !got[season] || !got[series.Key] {
		t.Fatalf("hasMany = %v %v", got, err)
	}
	if handled, yes, err := h.has(ctx, owner, episode); !handled || !yes || err != nil {
		t.Fatalf("episode state follows the series: %v %v %v", handled, yes, err)
	}
	if handled, err := h.set(ctx, owner, episode, false); !handled || err != nil {
		t.Fatal(handled, err)
	}
	if on, _ := a.watchlist.Contains(ctx, owner.ID, series.Key); on {
		t.Fatal("un-heart on an episode did not remove the series")
	}

	// Plugin items, collections and other surfaces keep favourites.
	for _, key := range []core.RatingKey{core.RatingKey(int64(core.KindCollection)*1_000_000_000_000_000 + 5)} {
		if handled, _ := h.set(ctx, owner, key, true); handled {
			t.Fatalf("%s went to the watchlist", key)
		}
	}
	if handled, _ := (heartWatchlist{a: a, protocol: "plex"}).set(ctx, owner, series.Key, true); handled {
		t.Fatal("Plex heart went to the watchlist")
	}
	// The episodes-only favourites listing is empty while the series stands in.
	d := h.episodes(experienceFavoriteEpisodesStub())
	if titles, _ := d.Page(ctx, core.Filter{}, owner.ID, 0, 0, 10); len(titles) != 0 {
		t.Fatalf("favourite episodes listed: %v", titles)
	}
}

func experienceFavoriteEpisodesStub() experience.FavoriteEpisodeDeps {
	episode := core.Title{Key: core.EpisodeKey(801, 1, 2), Type: core.TypeEpisode}
	return experience.FavoriteEpisodeDeps{
		Page: func(context.Context, core.Filter, int64, core.RatingKey, int, int) ([]core.Title, error) {
			return []core.Title{episode}, nil
		},
		Count: func(context.Context, core.Filter, int64, core.RatingKey) (int, error) { return 1, nil },
	}
}
