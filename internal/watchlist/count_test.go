package watchlist

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	_ "github.com/braedonsaunders/ether/internal/localmedia" // the count reads local_files
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/store"
)

// The SQL count and the titles it hands back add up to the page, whichever
// limit the viewer has.
func TestWatchlistCountMatchesMembershipPage(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	cat, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cat.Close)
	policies, err := safety.New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	policies.SetContextCatalogPolicy(cat.VisibleForViewerContext, cat.DiscoveryVisibleForViewerContext, cat.PrepareVisibilityEvidence)
	policies.SetOwnerTags(cat)
	policies.SetPlexShare(func(u *core.User) safety.PlexShare {
		if u.ID == 5 {
			return safety.PlexShare{FilterMovies: "contentRating!=PG"}
		}
		return safety.PlexShare{}
	})
	s := New(db, Options{Catalog: cat, Allowed: policies.ScheduledAllowedInContext, PreparePolicy: policies.PrepareVisibilityEvidence})

	released := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	film := func(id int64, rating, genre string) core.Title {
		return core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, Title: "Film", ContentRating: rating, Genres: []string{genre}, Released: released}
	}
	show := core.Title{Key: core.ShowKey(20), Type: core.TypeShow, Title: "Show", ContentRating: "TV-G", Genres: []string{"Drama"}, Released: released}
	seen, tagged := film(1, "G", "Drama"), film(2, "G", "Drama")
	stored := []core.Title{seen, tagged, film(3, "R", "Drama"), film(4, "PG", "Horror"), film(5, "PG", "Drama"), show}
	if err := cat.UpsertDetailedTitles(ctx, stored); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO catalog_owner_tags(key,tag) VALUES(?,'private')`, tagged.Key); err != nil {
		t.Fatal(err)
	}
	// The catalogue does not hold the last title, so SQL cannot judge it.
	absent := film(90, "G", "Drama")
	saved := append(stored, absent)

	for _, test := range []struct {
		name            string
		viewer          core.User
		policy          safety.Policy
		listed, watched int
	}{
		{"no limit", core.User{ID: 1}, safety.Policy{}, 7, 1},
		{"library", core.User{ID: 2, AllowedLibraries: []core.LibraryID{core.LibraryMovies}}, safety.Policy{}, 6, 1},
		{"rating", core.User{ID: 3, MaxContentRating: "PG"}, safety.Policy{}, 6, 1},
		{"blocked genre", core.User{ID: 4}, safety.Policy{BlockedGenres: []string{"Horror"}}, 6, 1},
		{"share", core.User{ID: 5}, safety.Policy{}, 5, 1},
		{"tag", core.User{ID: 6}, safety.Policy{ExcludedTags: []string{"private"}}, 6, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			viewer := &test.viewer
			if err := policies.Put(ctx, viewer.ID, test.policy); err != nil {
				t.Fatal(err)
			}
			for _, title := range saved {
				raw, err := json.Marshal(title)
				if err != nil {
					t.Fatal(err)
				}
				// A title saved by two sources is one title.
				if _, err := db.ExecContext(ctx, `INSERT INTO watchlist_items(user_id,item_key,source,title,added) VALUES(?,?,'manual',?,1),(?,?,'plex',?,2)`,
					viewer.ID, title.Key, string(raw), viewer.ID, title.Key, string(raw)); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO state_watch(user_id,rating_key,view_count) VALUES(?,?,1)`, viewer.ID, seen.Key); err != nil {
				t.Fatal(err)
			}
			var filters []core.Filter
			for _, typ := range []core.MediaType{core.TypeMovie, core.TypeShow} {
				if typ == core.TypeShow && len(viewer.AllowedLibraries) > 0 {
					continue
				}
				filter := core.Filter{Type: typ, MaxContentRating: viewer.MaxContentRating}
				filter.ExcludeGenres, filter.ExcludeKeywords = policies.BrowseBlocks(viewer)
				filter, none := experience.MergeShareFilter(filter, policies.BrowseShareFilter(viewer, typ))
				if !none {
					filters = append(filters, filter)
				}
			}
			page, err := s.MembershipPage(ctx, viewer, 0, 100, "")
			if err != nil {
				t.Fatal(err)
			}
			watched, err := cat.WatchedTitles(ctx, viewer.ID, page.Keys)
			if err != nil {
				t.Fatal(err)
			}
			if len(page.Keys) != test.listed || len(watched) != test.watched {
				t.Fatalf("page lists %v, %d watched, want %d and %d", page.Keys, len(watched), test.listed, test.watched)
			}
			for _, unwatched := range []bool{false, true} {
				want := len(page.Keys)
				if unwatched {
					want -= len(watched)
				}
				counts, rest, err := cat.CountWatchlist(ctx, viewer, filters, unwatched, 10)
				if err != nil {
					t.Fatal(err)
				}
				if len(rest) != 1 || rest[0] != absent.Key {
					t.Errorf("unwatched=%t: left to check %v, want %v", unwatched, rest, absent.Key)
				}
				checked, err := s.MembershipTitles(ctx, viewer, rest)
				if err != nil {
					t.Fatal(err)
				}
				if got := counts[core.TypeMovie] + counts[core.TypeShow] + len(checked.Keys); got != want {
					t.Errorf("unwatched=%t: counted %d (%v and %v), page has %d", unwatched, got, counts, checked.Keys, want)
				}
			}
		})
	}
}
