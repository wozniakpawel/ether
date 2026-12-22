package mediabrowser

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

// The Polish viewer reads Polish names and descriptions in every kind of
// response. Another viewer reads the stored text. A page asks for its
// translations once, however many titles it holds.
func TestResponsesUseTheViewersLanguage(t *testing.T) {
	film := frontend.Title{Key: core.MovieKey(13), Type: core.TypeMovie, Title: "The Test Pilot", OriginalTitle: "The Test Pilot", Summary: "A pilot tests planes.", Tagline: "Up."}
	plain := frontend.Title{Key: core.MovieKey(14), Type: core.TypeMovie, Title: "Untranslated", OriginalTitle: "Untranslated", Summary: "Nobody translated this."}
	episode := frontend.Title{Key: core.EpisodeKey(20, 1, 2), Type: core.TypeEpisode, ShowKey: core.ShowKey(20), ShowTitle: "The Harbour", SeasonTitle: "Season 1", Title: "Low Tide", Summary: "The water leaves."}
	page := []frontend.Title{film, plain, episode}
	calls := 0
	translate := func(_ context.Context, viewer *frontend.Viewer, titles []frontend.Title) []frontend.Title {
		if viewer.ID != 1 {
			return titles
		}
		calls++
		out := append([]frontend.Title(nil), titles...)
		for i := range out {
			if out[i].SortTitle == "" { // as catalog.LocalizeTitles does
				out[i].SortTitle = out[i].Title
			}
			switch out[i].Key {
			case film.Key:
				out[i].Title, out[i].Summary, out[i].Tagline = "Oblatywacz", "Pilot sprawdza samoloty.", "W górę."
			case episode.Key:
				out[i].Title, out[i].Summary, out[i].ShowTitle, out[i].SeasonTitle = "Odpływ", "Woda odchodzi.", "Port", "Sezon 1"
			}
		}
		return out
	}
	type item struct {
		ID         string `json:"Id"`
		Name       string
		SortName   string
		Original   string `json:"OriginalTitle"`
		Overview   string
		Taglines   []string
		SeriesName string
		SeasonName string
	}
	for _, protocol := range []string{"jellyfin", "emby"} {
		t.Run(protocol, func(t *testing.T) {
			identity := frontendtest.Identity{ResolveFunc: func(_ context.Context, token string) (*frontend.Viewer, error) {
				if token == "polish" {
					return &frontend.Viewer{ID: 1}, nil
				}
				return &frontend.Viewer{ID: 2}, nil
			}}
			experience := frontendtest.Experience{
				ItemFunc: func(_ context.Context, r frontend.ItemRequest) (frontend.ItemDetail, error) {
					for _, title := range page {
						if title.Key == r.Key {
							return frontend.ItemDetail{Title: title}, nil
						}
					}
					return frontend.ItemDetail{}, core.ErrNotFound
				},
				SearchFunc: func(context.Context, *core.Viewer, core.Device, string, frontend.ItemQuery) (frontend.SearchPage, error) {
					return frontend.SearchPage{Page: core.Page{Items: page, Total: len(page), TotalExact: true}}, nil
				},
			}
			host := frontend.Host{Identity: identity, Experience: experience, ViewerTitles: translate, IDs: ids.Codecs{Allocator: embyFacetAllocator{}}}
			var inst frontend.Instance
			var err error
			if protocol == "emby" {
				inst, err = (Emby{MachineID: "test"}).Mount(context.Background(), host)
			} else {
				inst, err = (Jellyfin{MachineID: "test"}).Mount(context.Background(), host)
			}
			if err != nil {
				t.Fatal(err)
			}
			get := func(token, path string, out any) {
				t.Helper()
				r := httptest.NewRequest(http.MethodGet, path, nil)
				r.Header.Set("X-Emby-Token", token)
				w := httptest.NewRecorder()
				inst.Handler().ServeHTTP(w, r)
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), out) != nil {
					t.Fatalf("%s: %d %s", path, w.Code, w.Body)
				}
			}
			users := map[string]string{}
			for token, id := range map[string]int64{"polish": 1, "server": 2} {
				users[token], _ = ids.GUID(ids.User, id)
			}
			detail := func(token string, key frontend.RatingKey) (out item) {
				t.Helper()
				get(token, "/Users/"+users[token]+"/Items/"+ids.RatingKeyGUID(key), &out)
				return out
			}

			got, stored := detail("polish", film.Key), detail("server", film.Key)
			if got.Name != "Oblatywacz" || got.Overview != "Pilot sprawdza samoloty." || len(got.Taglines) != 1 || got.Taglines[0] != "W górę." {
				t.Errorf("Polish viewer's film = %+v", got)
			}
			if stored.Name != film.Title || stored.Overview != film.Summary {
				t.Errorf("other viewer's film = %+v", stored)
			}
			if got.SortName != stored.SortName || got.Original != stored.Original || got.ID != stored.ID {
				t.Errorf("sort name, original title or id changed: %+v, want as %+v", got, stored)
			}
			if got := detail("polish", episode.Key); got.Name != "Odpływ" || got.SeriesName != "Port" || got.SeasonName != "Sezon 1" || got.Overview != "Woda odchodzi." {
				t.Errorf("Polish viewer's episode = %+v", got)
			}
			if got := detail("server", episode.Key); got.Name != episode.Title || got.SeriesName != episode.ShowTitle {
				t.Errorf("other viewer's episode = %+v", got)
			}
			if got := detail("polish", plain.Key); got.Name != plain.Title || got.Overview != plain.Summary {
				t.Errorf("film without a translation = %+v", got)
			}

			for token, want := range map[string]string{"polish": "Oblatywacz", "server": film.Title} {
				for _, path := range []string{"/Items?Recursive=true&Fields=Overview&SearchTerm=pilot&UserId=" + users[token], "/Search/Hints?SearchTerm=pilot&UserId=" + users[token]} {
					var list struct{ Items, SearchHints []item }
					calls = 0
					get(token, path, &list)
					names := map[string]bool{}
					for _, item := range append(list.Items, list.SearchHints...) {
						names[item.Name] = true
					}
					if !names[want] || !names[plain.Title] {
						t.Errorf("%s for %s = %v, want %s and %s", path, token, names, want, plain.Title)
					}
					if token == "polish" && calls != 1 {
						t.Errorf("%s asked for translations %d times, want once for the page", path, calls)
					}
				}
			}
		})
	}
}

func TestCachedPagesFollowTranslations(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/Items", nil)
	if browseCacheKey(frontend.PageFreshness{TitleText: 1}, r) == browseCacheKey(frontend.PageFreshness{TitleText: 2}, r) {
		t.Fatal("a cached page outlives a new translation")
	}
}
