package mediabrowser

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

type genreExperience struct{ frontendtest.Experience }

func (genreExperience) LookupNamedFacet(_ context.Context, _ *frontend.Viewer, _, kind, name string) (frontend.FacetValue, error) {
	if kind != "genre" || (name != "Adventure" && name != "Punk Rock") {
		return frontend.FacetValue{}, core.ErrNotFound
	}
	return frontend.FacetValue{ID: frontend.FacetID(kind, name), Key: name, Title: name}, nil
}

// A Polish viewer reads Polish genres on pages, in lists and in filter menus.
// The ids stay those of the stored names, and a name the app sends back
// filters by the stored one.
func TestGenresUseTheViewersLanguage(t *testing.T) {
	film := frontend.Title{Key: core.MovieKey(13), Type: core.TypeMovie, Title: "The Test Pilot", Genres: []string{"Adventure", "Punk Rock"}}
	values := []frontend.FacetValue{}
	for _, name := range film.Genres {
		values = append(values, frontend.FacetValue{ID: frontend.FacetID("genre", name), Key: name, Title: name})
	}
	type genre struct {
		ID   any `json:"Id"`
		Name string
	}
	type item struct {
		Genres     []string
		GenreItems []genre
	}
	for _, protocol := range []string{"jellyfin", "emby"} {
		t.Run(protocol, func(t *testing.T) {
			var filtered []string
			experience := genreExperience{frontendtest.Experience{
				ItemFunc: func(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error) {
					return frontend.ItemDetail{Title: film}, nil
				},
				FacetsFunc: func(_ context.Context, _ *core.Viewer, _ core.Device, _, kind string) ([]frontend.FacetValue, error) {
					if kind != "genre" {
						return nil, nil
					}
					return values, nil
				},
				NamedFacetIDsFunc: func(_ context.Context, _ *core.Viewer, _ core.Device, _ frontend.RatingKey, kind string, names []string) (map[string]string, error) {
					out := map[string]string{}
					for _, name := range names {
						out[name] = frontend.FacetID(kind, name)
					}
					return out, nil
				},
				LibraryItemsFunc: func(_ context.Context, _ *core.Viewer, _ core.Device, _ string, q frontend.ItemQuery) (frontend.Page, error) {
					filtered = q.Filter.Genres
					return frontend.Page{Items: []frontend.Title{film}, Total: 1, TotalExact: true}, nil
				},
			}}
			host := frontend.Host{
				Identity: frontendtest.Identity{ResolveFunc: func(_ context.Context, token string) (*frontend.Viewer, error) {
					if token == "polish" {
						return &frontend.Viewer{ID: 1}, nil
					}
					return &frontend.Viewer{ID: 2}, nil
				}},
				Experience: experience, IDs: ids.Codecs{Allocator: embyFacetAllocator{}},
				ViewerGenres: func(_ context.Context, viewer *frontend.Viewer) map[string]string {
					if viewer.ID != 1 {
						return nil
					}
					return map[string]string{"Adventure": "Przygodowy", "Abenteuer": "Przygodowy"}
				},
			}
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
			names := func(list []genre) (out []string) {
				for _, g := range list {
					out = append(out, g.Name)
				}
				return out
			}
			polish, stored := []string{"Przygodowy", "Punk Rock"}, film.Genres
			itemIDs := map[string][]genre{}
			for token, want := range map[string][]string{"polish": polish, "server": stored} {
				var page item
				get(token, "/Items/"+ids.RatingKeyGUID(film.Key), &page)
				if !slices.Equal(page.Genres, want) || !slices.Equal(names(page.GenreItems), want) {
					t.Errorf("%s page = %v, %v, want %v", token, page.Genres, page.GenreItems, want)
				}
				itemIDs[token] = page.GenreItems

				var list struct{ Items []item }
				get(token, "/Items?Recursive=true&IncludeItemTypes=Movie&Fields=Genres", &list)
				if len(list.Items) != 1 || !slices.Equal(list.Items[0].Genres, want) ||
					(protocol == "jellyfin" && !slices.Equal(names(list.Items[0].GenreItems), want)) {
					t.Errorf("%s list = %+v, want %v", token, list.Items, want)
				}

				var menu struct{ Genres []string }
				get(token, "/Items/Filters", &menu)
				if !slices.Equal(menu.Genres, want) {
					t.Errorf("%s filter menu = %v, want %v", token, menu.Genres, want)
				}
				var all struct{ Items []genre }
				get(token, "/Genres", &all)
				if !slices.Equal(names(all.Items), want) {
					t.Errorf("%s genres = %v, want %v", token, all.Items, want)
				}

				// The menu's own name, and the stored one an app remembered.
				for _, name := range []string{want[0], "Adventure"} {
					filtered = nil
					get(token, "/Items?Recursive=true&IncludeItemTypes=Movie&Genres="+url.QueryEscape(name), &list)
					if !slices.Contains(filtered, "Adventure") || slices.Contains(filtered, "Przygodowy") {
						t.Errorf("%s filtered %q by %v, want the stored name", token, name, filtered)
					}
					if protocol != "emby" { // only Emby opens a genre by name
						continue
					}
					var one genre
					get(token, "/Genres/"+url.PathEscape(name), &one)
					if one.Name != want[0] {
						t.Errorf("%s opened %q and got %+v", token, name, one)
					}
				}
			}
			for n := range itemIDs["server"] {
				if n >= len(itemIDs["polish"]) || itemIDs["polish"][n].ID != itemIDs["server"][n].ID {
					t.Fatalf("genre ids depend on the language: %v and %v", itemIDs["polish"], itemIDs["server"])
				}
			}
		})
	}
}
