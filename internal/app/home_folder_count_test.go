package app

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/store"
)

func saveToWatchlist(t *testing.T, a *App, viewer int64, titles []core.Title) {
	t.Helper()
	tx, err := a.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for n, title := range titles {
		raw, err := json.Marshal(title)
		if err != nil {
			t.Fatal(err)
		}
		// A title saved by two sources is one title.
		for _, source := range []string{"manual", "plex"}[:1+n%2] {
			if _, err := tx.ExecContext(t.Context(), `INSERT INTO watchlist_items(user_id,item_key,source,title,added) VALUES(?,?,?,?,?)`, viewer, title.Key, source, string(raw), 1000+n); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func importFolderCollection(t *testing.T, a *App, owner int64, titles []core.Title) core.RatingKey {
	t.Helper()
	keys := make([]core.RatingKey, len(titles))
	for n, title := range titles {
		keys[n] = title.Key
	}
	tx, err := a.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	id, err := collections.ImportTitlesTx(t.Context(), tx, 0, owner, "Folder", keys, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return core.SmartKey(id)
}

func folderExperienceOf(t *testing.T, a *App) frontend.Experience {
	t.Helper()
	exp, err := a.newSurfaceExperience("jellyfin")
	if err != nil {
		t.Fatal(err)
	}
	return exp
}

// folderCounts reads the counts a Home folder list shows.
func folderCounts(ctx context.Context, t *testing.T, exp frontend.Experience, viewer *core.User, key core.RatingKey, unwatched bool) (collection, watchlist int) {
	t.Helper()
	q := frontend.ItemQuery{MediaBrowserTypes: true, Limit: 1}
	if unwatched {
		q.Watched = new(bool)
	}
	page, err := exp.Children(ctx, viewer, core.Device{ID: "tv"}, key, q)
	if err != nil {
		t.Fatal(err)
	}
	total, err := exp.(frontend.WatchlistCounter).WatchlistCount(ctx, viewer, unwatched)
	if err != nil {
		t.Fatal(err)
	}
	return page.Total, total.Movies + total.Shows
}

func TestHomeFolderCountsStayBoundedOnLargeLists(t *testing.T) {
	a := setupTestAppConfigured(t, true, Options{}, func(cfg *config.Config) { cfg.Catalog.TMDBDisabled = true })
	ctx := t.Context()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	const size, seen = 5000, 30 // a collection holds at most 5000 titles
	films := make([]core.Title, size)
	var watched []core.RatingKey
	for n := range films {
		films[n] = folderFilm(int64(n + 1))
		if n < seen {
			watched = append(watched, films[n].Key)
		}
	}
	for batch := range slices.Chunk(films, 500) {
		if err := a.catalog.UpsertDetailedTitles(ctx, batch); err != nil {
			t.Fatal(err)
		}
	}
	key := importFolderCollection(t, a, owner.ID, films)
	saveToWatchlist(t, a, owner.ID, films)
	watchFolderTitles(t, a, owner.ID, watched...)
	exp := folderExperienceOf(t, a)
	for _, unwatched := range []bool{false, true} {
		want := size
		if unwatched {
			want -= seen
		}
		read, stats := store.WithQueryStats(ctx)
		collection, watchlist := folderCounts(read, t, exp, owner, key, unwatched)
		if collection != want || watchlist != want {
			t.Errorf("unwatched=%v: collection %d, watchlist %d, want %d", unwatched, collection, watchlist, want)
		}
		if rows := stats.Rows(); rows > 100 {
			t.Errorf("unwatched=%v: counting read %d rows", unwatched, rows)
		}
	}
}

// The counts match what the folders page, for viewers who may not see it all.
func TestHomeFolderCountsKeepViewerAccess(t *testing.T) {
	for _, mode := range []string{config.ModeImmediate, config.ModeDigital} {
		t.Run(mode, func(t *testing.T) { testHomeFolderCountsKeepViewerAccess(t, mode) })
	}
}

func testHomeFolderCountsKeepViewerAccess(t *testing.T, mode string) {
	a := setupTestAppConfigured(t, true, Options{}, func(cfg *config.Config) {
		cfg.Catalog.TMDBDisabled = true
		cfg.Availability.MovieMode = mode
	})
	ctx := t.Context()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var titles []core.Title
	ratings, genres := []string{"G", "PG", "R", ""}, []string{"Horror", "Comedy", "Drama"}
	for n := range int64(36) {
		film := folderFilm(n + 1)
		film.ContentRating, film.Genres = ratings[n%4], genres[n%3:n%3+1]
		titles = append(titles, film)
	}
	titles[30].Released, titles[30].Year = time.Now().AddDate(1, 0, 0), time.Now().Year()+1
	titles[31].Released, titles[31].Year = time.Now().AddDate(0, 0, -3), time.Now().Year()
	titles[32].Adult = true
	if err := a.catalog.UpsertDetailedTitles(ctx, titles); err != nil {
		t.Fatal(err)
	}
	watched := []core.RatingKey{titles[0].Key, titles[1].Key, titles[2].Key}
	for n := range int64(12) {
		show, episode := storeFolderShow(t, a, 200+n)
		show.ContentRating, show.Genres = ratings[n%4], genres[n%3:n%3+1]
		if err := a.catalog.UpsertDetailedTitles(ctx, []core.Title{show}); err != nil {
			t.Fatal(err)
		}
		if n < 2 {
			watched = append(watched, episode)
		}
		titles = append(titles, show)
	}
	// Saved titles the catalogue does not hold, and a saved season.
	absent, blocked := folderFilm(901), folderFilm(902)
	absent.ContentRating, blocked.ContentRating, blocked.Genres = "PG", "R", []string{"Horror"}
	season := core.Title{Key: core.SeasonKey(200, 1), ShowKey: core.ShowKey(200), Type: core.TypeSeason, Season: 1, Title: "Season 1", ContentRating: "G", Released: titles[0].Released}
	saved := append(slices.Clone(titles), absent, blocked, season)

	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	hide := core.LibraryExclusion{Action: "hide", MediaType: "mixed", Match: "all", Rules: []core.CollectionRule{{Field: "genre", Op: "in", Value: json.RawMessage(`["Comedy"]`)}}}
	viewers := map[string]func(*core.User) error{
		"plain":  func(*core.User) error { return nil },
		"rating": func(u *core.User) error { u.MaxContentRating = "PG"; return a.users.UpdateUser(ctx, *u) },
		"libraries": func(u *core.User) error {
			u.AllowedLibraries = []core.LibraryID{core.LibraryMovies}
			return a.users.UpdateUser(ctx, *u)
		},
		"genre": func(u *core.User) error {
			return a.safety.Put(ctx, u.ID, safety.Policy{BlockedGenres: []string{"Horror"}})
		},
		"rules": func(u *core.User) error {
			return a.catalog.PutViewerRules(ctx, u.ID, catalog.ViewerRules{Mode: "custom", VisibilityDefault: "show", Exclusions: []core.LibraryExclusion{hide}})
		},
		"rating and rules": func(u *core.User) error {
			u.MaxContentRating = "PG"
			if err := a.users.UpdateUser(ctx, *u); err != nil {
				return err
			}
			return a.catalog.PutViewerRules(ctx, u.ID, catalog.ViewerRules{Mode: "custom", VisibilityDefault: "show", Exclusions: []core.LibraryExclusion{hide}})
		},
	}
	exp := folderExperienceOf(t, a)
	check := func(t *testing.T, viewer *core.User) {
		key := importFolderCollection(t, a, viewer.ID, titles)
		saveToWatchlist(t, a, viewer.ID, saved)
		watchFolderTitles(t, a, viewer.ID, watched...)
		list, err := exp.(frontend.PersonalListReader).PersonalList(ctx, viewer, core.Device{ID: "tv"}, frontend.WatchlistList, frontend.PageQuery{Limit: 200})
		if err != nil {
			t.Fatal(err)
		}
		listed := make([]core.Title, 0, len(list.Keys))
		for _, key := range list.Keys {
			listed = append(listed, list.Titles[key])
		}
		seen, err := exp.(frontend.TitlesWatchedReader).TitlesWatched(ctx, viewer, listed)
		if err != nil {
			t.Fatal(err)
		}
		for _, unwatched := range []bool{false, true} {
			wantList := len(listed)
			q := frontend.ItemQuery{MediaBrowserTypes: true}
			if unwatched {
				wantList -= len(seen)
				q.Watched = new(bool)
			}
			// A query without a limit is judged title by title.
			all, err := exp.Children(ctx, viewer, core.Device{ID: "tv"}, key, q)
			if err != nil {
				t.Fatal(err)
			}
			collection, watchlist := folderCounts(ctx, t, exp, viewer, key, unwatched)
			t.Logf("unwatched=%v: collection %d, watchlist %d", unwatched, collection, watchlist)
			if collection != len(all.Items) || watchlist != wantList || wantList == 0 || collection == 0 {
				t.Errorf("unwatched=%v: collection counts %d of %d, watchlist %d of %d", unwatched, collection, len(all.Items), watchlist, wantList)
			}
		}
	}
	t.Run("owner", func(t *testing.T) { check(t, owner) })
	for name, limit := range viewers {
		t.Run(name, func(t *testing.T) {
			id, err := local.CreateViewer(ctx, "viewer-"+strings.ReplaceAll(name, " ", "-"), "password-1234")
			if err != nil {
				t.Fatal(err)
			}
			if err := a.users.RefreshViewers(ctx); err != nil {
				t.Fatal(err)
			}
			viewer, err := a.users.ActiveUser(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if err := limit(viewer); err != nil {
				t.Fatal(err)
			}
			if viewer, err = a.users.ActiveUser(ctx, id); err != nil {
				t.Fatal(err)
			}
			check(t, viewer)
		})
	}
}
