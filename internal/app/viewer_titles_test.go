package app

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/plextv"
)

// Two people sign in to one server from a Jellyfin app. The one who chose
// Polish finds a film by its Polish title and reads it in Polish; the other
// reads the server's text.
func TestViewerReadsAndSearchesTitlesInTheirLanguage(t *testing.T) {
	a := setupTestAppWith(t, true, Options{fixtureDisableAvailability: true})
	ctx := context.Background()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "owner-token"); err != nil {
		t.Fatal(err)
	}
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	viewers := map[string]int64{}
	for _, name := range []string{"polish", "english"} {
		if viewers[name], err = local.CreateViewer(ctx, name, "password-1234"); err != nil {
			t.Fatal(err)
		}
	}
	if err = a.users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = a.viewerLanguages.Set(ctx, viewers["polish"], "pl-PL"); err != nil {
		t.Fatal(err)
	}
	// The Polish name is stored as text only, not as an alternative title.
	film := core.Title{Key: core.MovieKey(913), Type: core.TypeMovie, Title: "The Test Pilot", Summary: "A pilot tests planes.",
		Popularity: 20, VoteCount: 900, Released: time.Date(2003, 3, 1, 0, 0, 0, 0, time.UTC),
		Texts: []core.TitleText{{Language: "pl-PL", Title: "Oblatywacz prototypu", Summary: "Pilot sprawdza samoloty."}}}
	// Its own name begins with the first word of the film's Polish name.
	other := core.Title{Key: core.MovieKey(914), Type: core.TypeMovie, Title: "Oblatywacze", Popularity: 1,
		Released: time.Date(2004, 3, 1, 0, 0, 0, 0, time.UTC)}
	for _, title := range []core.Title{film, other} {
		if err = a.catalog.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	if err = a.catalog.PrepareSearch(ctx); err != nil {
		t.Fatal(err)
	}
	inst, err := a.frontends.registry.Mount(ctx, core.Protocol("jellyfin"))
	if err != nil {
		t.Fatal(err)
	}
	defer a.frontends.registry.Unmount(ctx, core.Protocol("jellyfin"))

	search := func(name, term string) (title, overview, sortName string) {
		t.Helper()
		call := func(path, token, body string, out any) {
			t.Helper()
			method := "GET"
			if body != "" {
				method = "POST"
			}
			r := httptest.NewRequest(method, path, strings.NewReader(body))
			r.RemoteAddr = "192.0.2.20:1234"
			r.Header.Set("Authorization", `MediaBrowser Client="Jellyfin Web", Device="Browser", DeviceId="`+name+`", Version="10.10.0"`+token)
			w := httptest.NewRecorder()
			inst.Handler().ServeHTTP(w, r)
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), out) != nil {
				t.Fatalf("%s: %d %s", path, w.Code, w.Body)
			}
		}
		var signed struct {
			AccessToken string
			User        struct {
				ID string `json:"Id"`
			}
		}
		call("/Users/AuthenticateByName", "", `{"Username":"`+name+`","Pw":"password-1234"}`, &signed)
		q := url.Values{"searchTerm": {term}, "recursive": {"true"}, "limit": {"24"}, "fields": {"Overview,SortName"}, "userId": {signed.User.ID}}
		var page struct {
			Items []struct{ Name, Overview, SortName string }
		}
		call("/Items?"+q.Encode(), `, Token="`+signed.AccessToken+`"`, "", &page)
		if len(page.Items) == 0 {
			return "", "", ""
		}
		return page.Items[0].Name, page.Items[0].Overview, page.Items[0].SortName
	}
	// The viewer who reads English is not shown the film for its Polish
	// name, which they never see.
	for _, term := range []string{"Oblatywacz prototypu", "oblatywacz"} {
		if name, _, _ := search("english", term); name == film.Title {
			t.Errorf("English viewer found %q by the Polish name %q", name, term)
		}
	}
	name, overview, sortName := search("english", "The Test Pilot")
	if name != film.Title || overview != film.Summary {
		t.Errorf("English viewer reads %q, %q", name, overview)
	}
	for _, term := range []string{"Oblatywacz prototypu", "oblatywacz", "The Test Pilot"} {
		if name, overview, sorted := search("polish", term); name != "Oblatywacz prototypu" || overview != "Pilot sprawdza samoloty." || sorted != sortName {
			t.Errorf("Polish viewer searched %q and reads %q, %q, sorted as %q instead of %q", term, name, overview, sorted, sortName)
		}
	}
}
