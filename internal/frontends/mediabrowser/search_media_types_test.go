package mediabrowser

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

func TestSearchMediaTypes(t *testing.T) {
	titles := []core.Title{
		{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Home film"},
		{Key: core.ShowKey(2), Type: core.TypeShow, Title: "Home series"},
		{Key: core.SeasonKey(2, 1), Type: core.TypeSeason, Title: "Home season"},
		{Key: core.EpisodeKey(2, 1, 1), Type: core.TypeEpisode, Title: "Home episode"},
	}
	var query frontend.ItemQuery
	list := func(q frontend.ItemQuery) frontend.Page {
		query = q
		page := frontend.Page{Items: []core.Title{}}
		for _, title := range titles {
			if q.MatchesItemTypes(title) {
				page.Items = append(page.Items, title)
			}
		}
		page.Total = len(page.Items)
		return page
	}
	inst := mountJellyfin(t, frontendtest.Experience{
		SearchFunc: func(_ context.Context, _ *frontend.Viewer, _ frontend.Device, _ string, q frontend.ItemQuery) (frontend.SearchPage, error) {
			return frontend.SearchPage{Page: list(q)}, nil
		},
		LibraryItemsFunc: func(_ context.Context, _ *frontend.Viewer, _ frontend.Device, _ string, q frontend.ItemQuery) (frontend.Page, error) {
			return list(q), nil
		},
	})
	get := func(path string) []string {
		t.Helper()
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("X-Emby-Token", "grant")
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		type item struct{ Type string }
		var body struct{ Items, SearchHints []item }
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil {
			t.Fatal(w.Code, w.Body.String())
		}
		var kinds []string
		for _, it := range append(body.Items, body.SearchHints...) {
			kinds = append(kinds, it.Type)
		}
		return kinds
	}
	for _, endpoint := range []string{"/Items", "/Search/Hints"} {
		for _, tc := range []struct {
			filter string
			want   []string
		}{
			{"", []string{"Movie", "Series", "Season", "Episode"}},
			{"&mediaTypes=Video", []string{"Movie", "Episode"}},
			{"&MediaTypes=audio,video", []string{"Movie", "Episode"}},
			{"&mediaTypes=Audio&mediaTypes=Video", []string{"Movie", "Episode"}},
			// The Videos row of Jellyfin for Android TV and Jellyfin Web.
			{"&mediaTypes=Video&excludeItemTypes=Movie,Episode,TvChannel", nil},
			{"&mediaTypes=Video&includeItemTypes=Series,Episode", []string{"Episode"}},
			{"&mediaTypes=Video&includeItemTypes=Series", nil},
			{"&mediaTypes=Audio", nil},
			{"&mediaTypes=", []string{"Movie", "Series", "Season", "Episode"}},
			{"&mediaTypes=Nonsense", []string{"Movie", "Series", "Season", "Episode"}},
		} {
			if got := get(endpoint + "?recursive=true&searchTerm=home" + tc.filter); !slices.Equal(got, tc.want) {
				t.Errorf("%s %s: %v, want %v", endpoint, tc.filter, got, tc.want)
			}
		}
	}
	// Plain listings keep ignoring the filter.
	if get("/Items?recursive=true&mediaTypes=Video"); len(query.Types) != 0 || len(query.UnservedTypes) != 0 || len(query.ExcludedTypes) != 0 {
		t.Errorf("a listing without a search term was narrowed: %+v", query)
	}
}
