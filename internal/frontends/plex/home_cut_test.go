package plex

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// A stored Home with something cut out is what it would be without it.
func TestCutHomeIsLikeOneBuiltWithoutIt(t *testing.T) {
	card := func(id int64) model.Metadata {
		return model.Metadata{RatingKey: core.MovieKey(id).String(), Type: "movie", Title: fmt.Sprintf(`Film "%d" & <co> `+" ü", id), Genre: []model.Tag{{Tag: "Crime"}},
			Media: []model.Media{{ID: id, Part: []model.Part{{ID: id, Key: "/library/parts/1"}}}}}
	}
	page := func(rows ...model.Hub) *model.MediaContainer {
		return &model.MediaContainer{Size: len(rows), Identifier: "com.plexapp.plugins.library", Hub: rows}
	}
	row := func(id string, total int, cards ...model.Metadata) model.Hub {
		hub := model.Hub{HubIdentifier: id, Key: "/hubs/x?a=1&b=2", Title: "Row " + id, Type: "movie", Size: len(cards), Metadata: cards}
		if total > 0 {
			hub.TotalSize = model.Ptr(total)
		}
		return hub
	}
	cards := model.Hub{HubIdentifier: "collections", Type: "collection", Size: 1, Directory: []model.Directory{{Key: "/library/collections/77/children", Title: "Set", Extra: []model.Attr{model.A("ratingKey", core.MovieKey(77).String())}}}}
	full := page(row("a", 40, card(1), card(2), card(3)), row("tv.ondeck@2", 0, card(4)), cards, row("b", 0, card(2)))
	next := row("tv.ondeck@2", 0, card(5))
	key := func(ids ...int64) (keys []string) {
		for _, id := range ids {
			keys = append(keys, core.MovieKey(id).String())
		}
		return keys
	}
	going := row("movie.inprogress.1", 0, card(6))
	for name, tc := range map[string]struct {
		cards []string
		rows  func(string) bool
		fresh []model.Hub
		want  *model.MediaContainer
	}{
		"nothing":       {nil, nil, nil, full},
		"a card":        {key(3), nil, nil, page(row("a", 39, card(1), card(2)), full.Hub[1], cards, full.Hub[3])},
		"two rows":      {key(2), nil, nil, page(row("a", 39, card(1), card(3)), full.Hub[1], cards)},
		"a row by name": {nil, upNextRow, nil, page(full.Hub[0], cards, full.Hub[3])},
		"every card":    {key(1, 2, 3, 4), nil, nil, page(cards)},
		"a collection":  {key(77), nil, nil, page(full.Hub[0], full.Hub[1], full.Hub[3])},
		"a new row":     {nil, upNextRow, []model.Hub{next}, page(full.Hub[0], next, cards, full.Hub[3])},
		"a card that was only in a row that is new": {key(4), upNextRow, []model.Hub{next}, page(full.Hub[0], next, cards, full.Hub[3])},
		"a card that was only in a row that went":   {key(4), upNextRow, nil, page(full.Hub[0], cards, full.Hub[3])},
		"a row there was not":                       {nil, continueRow, []model.Hub{going}, page(append([]model.Hub{going}, full.Hub...)...)},
	} {
		for _, format := range []model.Format{model.JSON, model.XML} {
			body, err := model.Marshal(full, format)
			if err != nil {
				t.Fatal(err)
			}
			want, _ := model.Marshal(tc.want, format)
			fresh, err := model.Marshal(page(tc.fresh...), format)
			if err != nil {
				t.Fatal(err)
			}
			rows, err := encodedRows(fresh, format)
			if err != nil || len(rows) != len(tc.fresh) {
				t.Fatalf("%s, format %d: %d rows, %v", name, format, len(rows), err)
			}
			got, _, err := cutHome(body, format, homeCut{cards: tc.cards, rows: tc.rows, fresh: rows})
			if err != nil || string(got) != string(want) {
				t.Errorf("%s, format %d: %v\n%s\nwant\n%s", name, format, err, got, want)
			}
			if _, _, err := cutHome(body, format, homeCut{cards: key(9)}); err == nil {
				t.Errorf("format %d: a card that is not there was cut", format)
			}
		}
	}
	body, _ := model.Marshal(page(row("a", 0, card(1))), model.JSON)
	if got, _, err := cutHome(body, model.JSON, homeCut{cards: key(1)}); got != nil || err != nil {
		t.Errorf("nothing is left: %s, %v", got, err)
	}
}

// Somebody opens Home a day later, on a server that takes longer to build one than
// the app waits. They get the last one, as far as it is still right.
func TestHomeOfYesterdayIsShownAsFarAsItIsRight(t *testing.T) {
	film := func(id int64) core.Title {
		return core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, Title: fmt.Sprint("Film ", id), ContentRating: "G", Year: 2001, Released: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)}
	}
	owner, kid := ownerUser, frontend.User{ID: 3, Username: "kid", MaxContentRating: "PG"}
	const all = "Film 1. Film 2. News. No guide. Next. "
	type change func(rev *experience.HomeRevision, fresh *frontend.PageFreshness, titles map[core.RatingKey]core.Title, lineup *onNowLineup)
	watched := func(rev *experience.HomeRevision, _ *frontend.PageFreshness, _ map[core.RatingKey]core.Title, _ *onNowLineup) {
		rev.Viewer = "2.1.1.1.1.1.1.0"
	}
	const nowhere = "nowhere"
	for _, tc := range []struct {
		name     string
		user     *frontend.User
		progress string        // where Continue Watching is on it
		slow     time.Duration // to build new rows
		change   change
		want     string // "": they wait
	}{
		{"nothing to say", &owner, nowhere, 0, nil, all},
		{"a title is gone", &owner, nowhere, 0, func(_ *experience.HomeRevision, _ *frontend.PageFreshness, titles map[core.RatingKey]core.Title, _ *onNowLineup) {
			delete(titles, core.MovieKey(2))
		}, "Film 1. News. No guide. Next. "},
		{"a title that was only next is gone", &owner, nowhere, 0, func(rev *experience.HomeRevision, fresh *frontend.PageFreshness, titles map[core.RatingKey]core.Title, lineup *onNowLineup) {
			watched(rev, fresh, titles, lineup)
			delete(titles, core.MovieKey(3))
		}, "Film 1. Film 2. News. No guide. New next. "},
		{"a programme is over", &owner, nowhere, 0, func(_ *experience.HomeRevision, _ *frontend.PageFreshness, _ map[core.RatingKey]core.Title, lineup *onNowLineup) {
			lineup.start = lineup.start.Add(time.Hour)
		}, "Film 1. Film 2. No guide. Next. New news. "},
		{"a programme is over, a very slow disk", &owner, nowhere, time.Minute, func(_ *experience.HomeRevision, _ *frontend.PageFreshness, _ map[core.RatingKey]core.Title, lineup *onNowLineup) {
			lineup.start = lineup.start.Add(time.Hour)
		}, "Film 1. Film 2. No guide. Next. "},
		{"no guide", &owner, nowhere, 0, func(_ *experience.HomeRevision, _ *frontend.PageFreshness, _ map[core.RatingKey]core.Title, lineup *onNowLineup) {
			lineup.err = context.DeadlineExceeded
		}, "Film 1. Film 2. Next. "},
		{"watched something", &owner, nowhere, 0, watched, "Film 1. Film 2. News. No guide. New next. "},
		{"Continue Watching", &owner, "home.continue", 0, nil, all + "Half. "},
		{"Continue Watching, watched something", &owner, "home.continue", 0, watched, "Film 1. Film 2. News. No guide. New next. New half. "},
		{"Continue Watching further down, watched something", &owner, movedContinueHubID, 0, watched, "Film 1. Film 2. News. No guide. New next. New half. "},
		{"Continue Watching of a library, watched something", &owner, "tv.inprogress.2", 0, watched, "Film 1. Film 2. News. No guide. New next. New half. "},
		{"watched something, a very slow disk", &owner, "tv.inprogress.2", time.Minute, watched, all + "Half. "},
		{"watched something, a slow disk", &owner, "tv.inprogress.2", time.Second, watched, "Film 1. Film 2. News. No guide. New next. New half. "},
		{"a library was taken away", &owner, nowhere, 0, func(_ *experience.HomeRevision, fresh *frontend.PageFreshness, _ map[core.RatingKey]core.Title, _ *onNowLineup) {
			fresh.LibraryRights++
		}, ""},
		{"titles changed", &kid, "home.continue", 0, func(rev *experience.HomeRevision, fresh *frontend.PageFreshness, titles map[core.RatingKey]core.Title, lineup *onNowLineup) {
			rev.Policy++
			watched(rev, fresh, titles, lineup)
		}, "Film 1. Film 2. News. No guide. New next. New half. "},
		{"a title is not for them now", &kid, nowhere, 0, func(rev *experience.HomeRevision, _ *frontend.PageFreshness, titles map[core.RatingKey]core.Title, _ *onNowLineup) {
			rev.Policy++
			adult := film(2)
			adult.ContentRating = "R"
			titles[adult.Key] = adult
		}, "Film 1. News. No guide. Next. "},
		{"their age limit", &kid, nowhere, 0, func(rev *experience.HomeRevision, fresh *frontend.PageFreshness, _ map[core.RatingKey]core.Title, _ *onNowLineup) {
			fresh.Safety++
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var mu sync.Mutex
				rev, fresh := experience.HomeRevision{ScopedSectionHubs: true, Viewer: "1.1.1.1.1.1.1.0", Ranking: "a"}, frontend.PageFreshness{}
				lineup := &onNowLineup{channels: []string{"one", "two"}, start: fixedNow.Add(-time.Hour)}
				var catalog batchCatalog
				f := newFixture(func(d *testServerDeps) {
					catalog = batchCatalog{d.Catalog.(*fakeCatalog), nil, nil}
					d.Catalog = catalog
					d.HomeCache = &testHomeCache{Revision: func(context.Context, *core.User) (experience.HomeRevision, error) {
						mu.Lock()
						defer mu.Unlock()
						return rev, nil
					}}
				})
				defer f.srv.Close()
				f.srv.mutateHost(func(host *frontend.Host) {
					host.PageFreshness = func() frontend.PageFreshness {
						mu.Lock()
						defer mu.Unlock()
						return fresh
					}
				})
				f.srv.setLiveTV(lineup)
				f.srv.setTestSubscription(true)
				for id := range int64(4) {
					catalog.titles[core.MovieKey(id)] = film(id)
				}
				card := func(id int64, title string) model.Metadata {
					return model.Metadata{RatingKey: core.MovieKey(id).String(), Title: title}
				}
				takes, tried := time.Duration(0), 0
				get := func() (string, time.Duration) {
					ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
					defer cancel()
					ctx = withRequest(ctx, &Request{User: tc.user, Format: model.JSON, Product: "Plex for iOS", Platform: "iOS"})
					w, start := httptest.NewRecorder(), time.Now()
					f.srv.serveHome(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/hubs/promoted", nil), "hubs/promoted", func(ctx context.Context, _ *http.Request) homeBuild {
						takes, next, half := takes, "Next.", "Half."
						news := "News."
						if !wholeHome(ctx) {
							takes, next, half, news = tc.slow, "New next.", "New half.", "New news."
						}
						if homeWants(ctx, liveRowsID) && !wholeHome(ctx) {
							tried++
							if tried == 1 {
								return homeBuild{mc: &model.MediaContainer{}, partial: true}
							}
						}
						select {
						case <-time.After(takes):
						case <-ctx.Done():
							return homeBuild{err: ctx.Err()}
						}
						rows := []model.Hub{
							{HubIdentifier: "a", Size: 2, Metadata: []model.Metadata{card(1, "Film 1."), card(2, "Film 2.")}},
							{HubIdentifier: "live", Context: "hub.livetv.onnow", Size: 2, Metadata: []model.Metadata{
								{RatingKey: "p", Title: news, LiveChannel: "one", LiveStart: fixedNow.Add(-time.Hour).Unix()}, {RatingKey: "c", Title: "No guide.", LiveChannel: "two"}}},
							{HubIdentifier: "tv.ondeck@2", Size: 1, Metadata: []model.Metadata{card(3, next)}},
						}
						if tc.progress != nowhere {
							rows = append(rows, model.Hub{HubIdentifier: tc.progress, Size: 1, Metadata: []model.Metadata{card(3, half)}})
						}
						return homeBuild{mc: &model.MediaContainer{Size: len(rows), Hub: rows}}
					})
					took := time.Since(start)
					synctest.Wait()
					var shown strings.Builder
					for _, title := range []string{"Film 1.", "Film 2.", "News.", "No guide.", "Next.", "Half.", "New next.", "New half.", "New news."} {
						if strings.Contains(w.Body.String(), title) {
							shown.WriteString(title + " ")
						}
					}
					return shown.String(), took
				}
				if got, _ := get(); !strings.HasPrefix(got, all) {
					t.Fatalf("no Home to begin with: %s", got)
				}
				time.Sleep(24 * time.Hour)
				mu.Lock()
				rev.Ranking = "b"
				if tc.change != nil {
					catalog.mu.Lock()
					tc.change(&rev, &fresh, catalog.titles, lineup)
					catalog.mu.Unlock()
				}
				mu.Unlock()
				takes = 20 * time.Second
				got, took := get()
				wait := homeOwnPatience
				switch {
				case tc.slow > homeStoredTime:
					wait = homeStoredTime
				case tc.slow > 0:
					wait = homeOwnPatience - homeCheckPatience + tc.slow
				}
				if got != tc.want || tc.want != "" && took != wait {
					t.Errorf("after %s: %q, want %q after %s", took, got, tc.want, wait)
				}
			})
		})
	}
}

// Every programme on a Live TV row is over. The new row is waited for as long as for a
// whole screen: a Home without it stays like that until it is opened again. If it does
// not come, the screen says that it is unfinished.
func TestLiveTVRowThatIsOverIsWaitedFor(t *testing.T) {
	for _, tc := range []struct {
		takes   time.Duration // the new row
		want    string
		partial bool
		took    time.Duration
	}{
		{4 * time.Second, "Film. New news. ", false, 4 * time.Second},
		{time.Minute, "Film. ", true, homeCutAfter},
	} {
		synctest.Test(t, func(t *testing.T) {
			lineup := &onNowLineup{channels: []string{"one"}, start: fixedNow.Add(-time.Hour)}
			f := newFixture(func(d *testServerDeps) {
				d.Catalog = batchCatalog{d.Catalog.(*fakeCatalog), nil, nil}
				d.HomeCache = &testHomeCache{Revision: func(context.Context, *core.User) (experience.HomeRevision, error) {
					return experience.HomeRevision{ScopedSectionHubs: true, Viewer: "1.1.1.1.1.1.1.0", Ranking: "a"}, nil
				}}
			})
			defer f.srv.Close()
			f.srv.setLiveTV(lineup)
			f.srv.setTestSubscription(true)
			whole := time.Duration(0)
			get := func() (string, bool, time.Duration) {
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				defer cancel()
				ctx = withRequest(ctx, &Request{User: &ownerUser, Format: model.JSON, Product: "Plex for iOS", Platform: "iOS"})
				w, start := httptest.NewRecorder(), time.Now()
				f.srv.serveHome(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/hubs/promoted", nil), "hubs/promoted", func(ctx context.Context, _ *http.Request) homeBuild {
					takes, news := whole, "News."
					if !wholeHome(ctx) {
						takes, news = tc.takes, "New news."
					}
					select {
					case <-time.After(takes):
					case <-ctx.Done():
						return homeBuild{err: ctx.Err()}
					}
					rows := []model.Hub{
						{HubIdentifier: "a", Size: 1, Metadata: []model.Metadata{{RatingKey: core.MovieKey(1).String(), Title: "Film."}}},
						{HubIdentifier: "live", Context: "hub.livetv.onnow", Size: 1, Metadata: []model.Metadata{
							{RatingKey: "p", Title: news, LiveChannel: "one", LiveStart: lineup.start.Unix(), LiveEnd: fixedNow.Unix()}}},
					}
					return homeBuild{mc: &model.MediaContainer{Size: len(rows), Hub: rows}}
				})
				took := time.Since(start)
				synctest.Wait()
				var shown strings.Builder
				for _, title := range []string{"Film.", "News.", "New news."} {
					if strings.Contains(w.Body.String(), `"`+title+`"`) {
						shown.WriteString(title + " ")
					}
				}
				return shown.String(), w.Header().Get("X-Ether-Home-Partial") != "", took
			}
			if got, _, _ := get(); got != "Film. News. " {
				t.Fatalf("no Home to begin with: %s", got)
			}
			time.Sleep(24 * time.Hour)
			lineup.start = lineup.start.Add(time.Hour)
			whole = time.Minute
			if got, partial, took := get(); got != tc.want || partial != tc.partial || took < tc.took || took > tc.took+homeOwnPatience {
				t.Errorf("a new row after %v: %q after %v, unfinished %t", tc.takes, got, took, partial)
			}
		})
	}
}

// Rows built on their own stand in a page as they are: Home, the promoted pages and
// the page of a library.
func TestRowsBuiltAloneAreThoseOfThePage(t *testing.T) {
	show := core.Title{Key: core.ShowKey(1), Type: core.TypeShow, Title: "Show", Year: 2001, Released: time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)}
	episode := core.Title{Key: core.EpisodeKey(1, 1, 2), ShowKey: show.Key, Type: core.TypeEpisode, Title: "Second", ShowTitle: "Show", Season: 1, Episode: 2, Released: show.Released}
	rows := &fakeRecommender{section: map[core.MediaType][]core.Hub{
		core.TypeShow: {
			{ID: "tv.trending", Title: "Trending", Type: core.TypeShow, Context: "hub.tv.trending", Promoted: true, Items: []core.Title{show}},
			{ID: "tv.ondeck", Title: "Up Next", Type: core.TypeEpisode, Context: "hub.tv.ondeck", Promoted: true, Items: []core.Title{episode}},
		},
		core.TypeMovie: {{ID: "movie.trending", Title: "Trending", Type: core.TypeMovie, Context: "hub.movie.trending", Promoted: true, Items: []core.Title{fightClub}}},
	}}
	f := newFixture(func(d *testServerDeps) {
		d.Recommender = rows
		d.HomeCache = &testHomeCache{Revision: func(context.Context, *core.User) (experience.HomeRevision, error) {
			return experience.HomeRevision{ScopedSectionHubs: true, Viewer: "1.1.1.1.1.1.1.0"}, nil
		}}
	})
	defer f.srv.Close()
	f.catalog.titles[show.Key], f.catalog.titles[episode.Key] = show, episode
	f.state.set(ownerUser.ID, core.WatchStatus{Key: fightClub.Key, ViewOffset: time.Hour, Duration: 2 * time.Hour, LastViewedAt: fixedNow})
	seen := map[string]bool{}
	for _, target := range []string{"/hubs?count=12", "/hubs/promoted?count=12&contentDirectoryID=1,2&pinnedContentDirectoryID=1,2", "/hubs/sections/1?count=12", "/hubs/sections/2?count=12"} {
		for _, format := range []model.Format{model.JSON, model.XML} {
			clear(f.srv.homeCache().entries)
			accept := []string{"Accept", "text/xml"}
			if format == model.JSON {
				accept = jsonAccept
			}
			if w := f.get(t, target, accept...); w.Code != http.StatusOK {
				t.Fatalf("%s: %d", target, w.Code)
			}
			if len(f.srv.homeCache().entries) != 1 {
				t.Fatalf("%s: %d pages kept", target, len(f.srv.homeCache().entries))
			}
			for _, e := range f.srv.homeCache().entries {
				whole, err := encodedRows(e.body, format)
				if err != nil || len(whole) == 0 {
					t.Fatalf("%s: %d rows, %v", target, len(whole), err)
				}
				for name, want := range map[string]func(string) bool{"continue": continueRow, "next": upNextRow} {
					pr := e.pr
					alone, err := f.srv.freshRows(e.tmpl.WithContext(withRequest(t.Context(), &pr)), e, want)
					if err != nil {
						t.Fatal(err)
					}
					on := slices.DeleteFunc(slices.Clone(whole), func(row encodedRow) bool { return !want(row.id) })
					if len(alone)+len(on) > 0 && !reflect.DeepEqual(alone, on) {
						t.Errorf("%s, format %d, %s: built alone\n%s\non the page\n%s", target, format, name, alone, on)
					}
					for _, row := range on {
						seen[row.id] = true
					}
				}
			}
		}
	}
	t.Log(slices.Sorted(maps.Keys(seen)))
	for _, id := range []string{"home.continue", "movie.inprogress.1", "tv.ondeck", "tv.ondeck@2"} {
		if !seen[id] {
			t.Errorf("no page with the row %s: %v", id, seen)
		}
	}
}
