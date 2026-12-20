package app

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/plextv"
)

// infuseSearchFields is the Fields list Infuse-Direct 8.5 sends with its
// search (internal/conform/profiles/jellyfin/infuse-jellyfin.json).
const infuseSearchFields = "DateCreated,Etag,Genres,MediaSources,AlternateMediaSources,Overview,ParentId,Path,ProviderIds,SortName,RecursiveItemCount,ChildCount"

// Infuse's search on 20 Dec 2026 lists what it gets sorted by name and
// opens each result. The search lists every title whose name holds
// "Matrix", little-known ones included, the best known first, and listing,
// opening a result's detail and reading its artwork must start no
// playback: only a stream request prepares one.
func TestInfuseSearchListsTitlesNamedAndPreparesNothing(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := context.Background()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "owner-token"); err != nil {
		t.Fatal(err)
	}
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	if err = local.Create(ctx, owner.ID, "viewer", "password-1234"); err != nil {
		t.Fatal(err)
	}
	released := func(year int) time.Time { return time.Date(year, 3, 1, 0, 0, 0, 0, time.UTC) }
	known := []core.Title{
		{Key: core.MovieKey(603), Type: core.TypeMovie, Title: "The Matrix", Year: 1999, Popularity: 49.8, VoteCount: 29534},
		{Key: core.MovieKey(604), Type: core.TypeMovie, Title: "The Matrix Reloaded", Year: 2003, Popularity: 15.2, VoteCount: 12681},
		{Key: core.MovieKey(605), Type: core.TypeMovie, Title: "The Matrix Revolutions", Year: 2003, Popularity: 10.9, VoteCount: 11451},
	}
	obscure := []core.Title{
		{Key: core.MovieKey(555879), Type: core.TypeMovie, Title: "Matrix", Year: 1998, Popularity: 0.5, VoteCount: 51},
		{Key: core.MovieKey(775293), Type: core.TypeMovie, Title: "Matrix", Year: 1973, Popularity: 0.2, VoteCount: 25},
		{Key: core.MovieKey(217056), Type: core.TypeMovie, Title: "Matrix of Evil", Year: 2003, Popularity: 0.1, VoteCount: 6},
		{Key: core.MovieKey(21769), Type: core.TypeMovie, Title: "Armitage: Dual Matrix", Year: 2002, Popularity: 2.5, VoteCount: 62},
	}
	for _, list := range []struct {
		titles    []core.Title
		browsable bool
	}{{known, true}, {obscure, false}} {
		for _, title := range list.titles {
			title.Released = released(title.Year)
			if err := a.catalog.UpsertTitle(ctx, title, list.browsable); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := a.catalog.PrepareSearch(ctx); err != nil {
		t.Fatal(err)
	}
	inst, err := a.frontends.registry.Mount(ctx, core.Protocol("jellyfin"))
	if err != nil {
		t.Fatal(err)
	}
	defer a.frontends.registry.Unmount(ctx, core.Protocol("jellyfin"))
	token := ""
	call := func(path, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		method := "GET"
		if body != "" {
			method = "POST"
		}
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.RemoteAddr = "192.0.2.20:1234"
		auth := `MediaBrowser Client="Infuse-Direct", Device="iPhone", DeviceId="infuse-phone", Version="8.5.9"`
		if token != "" {
			auth += `, Token="` + token + `"`
		}
		r.Header.Set("Authorization", auth)
		r.Header.Set("User-Agent", "Infuse-Direct/8.5.9")
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	login := call("/Users/AuthenticateByName", `{"Username":"viewer","Pw":"password-1234"}`)
	var signed struct {
		AccessToken string
		User        struct {
			ID string `json:"Id"`
		}
	}
	if login.Code != 200 || json.Unmarshal(login.Body.Bytes(), &signed) != nil {
		t.Fatalf("login %d %s", login.Code, login.Body)
	}
	token = signed.AccessToken
	lazyStreams := func() int {
		var n int
		if err := a.db.QueryRow(`SELECT COUNT(*) FROM sessions_lazy_streams`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := lazyStreams()

	type item struct {
		ID        string `json:"Id"`
		Name      string
		Year      int `json:"ProductionYear"`
		ImageTags map[string]string
	}
	search := func(term string) []item {
		q := url.Values{"excludeLocationTypes": {"Virtual"}, "fields": {infuseSearchFields}, "limit": {"24"}, "recursive": {"true"}, "searchTerm": {term}, "userId": {signed.User.ID}}
		w := call("/Items?"+q.Encode(), "")
		var page struct{ Items []item }
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil {
			t.Fatalf("search %q: %d %s", term, w.Code, w.Body)
		}
		return page.Items
	}
	items := search("Matrix")
	var names []string
	for _, it := range items {
		names = append(names, it.Name)
	}
	if want := []string{"The Matrix", "Matrix", "Matrix", "The Matrix Reloaded", "The Matrix Revolutions", "Matrix of Evil", "Armitage: Dual Matrix"}; !slices.Equal(names, want) {
		t.Fatalf("Infuse search Matrix = %v, want %v", names, want)
	}
	// Typed exactly, an obscure title is still found.
	if evil := search("matrix of evil"); len(evil) == 0 || evil[0].Name != "Matrix of Evil" {
		t.Fatalf("Infuse search matrix of evil = %+v, want Matrix of Evil first", evil)
	}
	items = append(items, search("matrix of evil")...)

	// Listing, detail and artwork for every result: no playback.
	for _, it := range items {
		if w := call("/Items/"+it.ID+"?fields="+url.QueryEscape(infuseSearchFields)+"&userId="+signed.User.ID, ""); w.Code != 200 {
			t.Fatalf("detail %s: %d %s", it.Name, w.Code, w.Body)
		}
		for kind, tag := range it.ImageTags {
			call("/Items/"+it.ID+"/Images/"+kind+"?tag="+tag+"&userId="+signed.User.ID, "")
		}
	}
	if after := lazyStreams(); after != before {
		t.Fatalf("search, detail and artwork opened %d lazy playback streams", after-before)
	}
	// The stream request is the one that prepares playback.
	evil := search("matrix of evil")[0]
	stream := call("/Videos/"+evil.ID+"/stream?MediaSourceId="+evil.ID+"&Static=true&UserId="+signed.User.ID, "")
	for deadline := time.Now().Add(5 * time.Second); lazyStreams() == before && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	if lazyStreams() == before {
		t.Fatalf("the stream request (%d %s) opened no lazy playback stream: the check above proves nothing", stream.Code, stream.Body)
	}
	// Writes land in order and asynchronously: once the stream's has, any
	// the listing had queued would have too.
	time.Sleep(200 * time.Millisecond)
	if got := lazyStreams() - before; got != 1 {
		t.Fatalf("lazy playback streams opened = %d, want 1 (the stream request alone)", got)
	}
}
