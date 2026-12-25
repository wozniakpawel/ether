package experience

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	_ "github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestRecursiveRootTitleUnion(t *testing.T) {
	for _, typ := range []core.MediaType{core.TypeMovie, core.TypeShow} {
		t.Run(string(typ), func(t *testing.T) {
			ctx := context.Background()
			db := store.OpenTest(t)
			now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
			c, err := catalog.New(db, nil, config.Catalog{}, nil, catalog.WithNow(func() time.Time { return now }))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(c.Close)

			builtinID, key := core.LibraryMovies, core.MovieKey
			if typ == core.TypeShow {
				builtinID, key = core.LibraryShows, core.ShowKey
			}
			const arrID, localA, localB, hiddenID core.LibraryID = 31, 32, 33, 34
			const rootA, rootB, hiddenRoot = 101, 102, 103
			arrSource := "arr:test"
			libs := &fakePluginLibraries{libs: []core.Library{
				{ID: builtinID, Source: core.LibraryBuiltin, MediaType: typ},
				{ID: arrID, Source: core.LibraryCatalog, MediaType: typ, Sources: []string{arrSource}},
				{ID: localA, Source: core.LibraryCatalog, Sources: []string{core.FolderSource(rootA)}},
				{ID: localB, Source: core.LibraryCatalog, Sources: []string{core.FolderSource(rootB)}},
				{ID: hiddenID, Source: core.LibraryCatalog, Sources: []string{core.FolderSource(hiddenRoot)}, Hidden: true},
			}}
			owner := &core.User{ID: 1, IsOwner: true}
			limited := &core.User{ID: 2, AllowedLibraries: []core.LibraryID{localB}}
			svc := &Service{d: ServiceDeps{
				Active: func(_ context.Context, id int64) (*core.User, error) {
					if id == limited.ID {
						return limited, nil
					}
					return owner, nil
				},
				PluginLibraries: libs,
				LibraryPresentation: func(_ core.Presentations, typ core.MediaType) (core.MediaType, string, bool) {
					return typ, string(typ), true
				},
				Browse:           c.Browse,
				BrowseTitleUnion: c.BrowseTitleUnion,
				MatchTitleKeys:   c.MatchTitleKeys,
				PageExclusions: func(context.Context, *core.User, core.MediaType) LibraryPageExclusions {
					return LibraryPageExclusions{AvailabilityInSQL: true}
				},
			}}

			put := func(id int64, browsable bool, sources ...string) {
				t.Helper()
				title := core.Title{Key: key(id), Type: typ, Title: fmt.Sprintf("Title %04d", id), Released: now.AddDate(-1, 0, 0)}
				if err := c.UpsertTitle(ctx, title, browsable); err != nil {
					t.Fatal(err)
				}
				for _, source := range sources {
					if _, err := db.ExecContext(ctx, "INSERT INTO libraries_catalogue_members(source_id,key) VALUES(?,?)", source, title.Key); err != nil {
						t.Fatal(err)
					}
					if source == arrSource {
						if _, err := db.ExecContext(ctx, "INSERT INTO arr_downloaded_titles(source_id,arr_id,key,kind) VALUES(?,?,?,?)", source, id, title.Key, typ); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			sourceA, sourceB := core.LocalCatalogueSource(localA), core.LocalCatalogueSource(localB)
			put(1, true, arrSource, sourceA, sourceB)
			put(2, true)
			put(3, false, sourceA, sourceB)
			put(4, false, arrSource)
			put(5, false, core.LocalCatalogueSource(hiddenID))

			readSorted := func(ctx context.Context, v *core.User, parent string, sort core.SortOrder, offset, limit, total int, want ...core.RatingKey) {
				t.Helper()
				q := frontend.ItemQuery{MediaBrowserTypes: true, Recursive: true, Types: []core.MediaType{typ}, Sort: sort, Offset: offset, Limit: limit}
				page, err := svc.LibraryItems(ctx, v, core.Device{}, parent, q)
				if err != nil {
					t.Fatal(err)
				}
				got := make([]core.RatingKey, 0, len(page.Items))
				for _, title := range page.Items {
					got = append(got, title.Key)
				}
				if !page.TotalExact || page.Total != total || !slices.Equal(got, want) {
					t.Fatalf("parent %q offset %d limit %d: keys=%v total=%d exact=%t, want %v and exact total %d",
						parent, offset, limit, got, page.Total, page.TotalExact, want, total)
				}
			}
			read := func(ctx context.Context, v *core.User, parent string, offset, limit, total int, want ...core.RatingKey) {
				t.Helper()
				readSorted(ctx, v, parent, core.SortTitle, offset, limit, total, want...)
			}
			checkBudget := func(total int) int64 {
				t.Helper()
				c.ClearTitleSnapshots()
				req, stats := store.WithQueryStats(ctx)
				read(req, owner, "", 0, 2, total, key(1), key(2))
				if n := stats.Queries(); n > 12 {
					t.Fatalf("title union used %d SQL statements for %d matching titles, ceiling 12", n, total)
				}
				// The versions of the shows come with that of their table.
				if n := stats.MaxRows(); n > 3 {
					t.Fatalf("title union read %d rows in one query for a two-item page", n)
				}
				return stats.Queries()
			}
			smallQueries := checkBudget(4)
			read(ctx, owner, "", 1, 2, 4, key(2), key(3))
			read(ctx, owner, "", 3, 2, 4, key(4))
			read(ctx, owner, "", 4, 2, 4)
			read(ctx, owner, "31", 0, 10, 2, key(1), key(4))
			read(ctx, owner, "32", 0, 10, 2, key(1), key(3))
			read(ctx, limited, "", 0, 10, 2, key(1), key(3))
			bounded := core.WithBoundedItemTotals(ctx)
			readSorted(bounded, owner, "", core.SortReleased, 0, 2, 4, key(4), key(3))
			readSorted(bounded, limited, "", core.SortReleased, 0, 10, 2, key(3), key(1))

			for id := int64(6); id <= 550; id++ {
				put(id, true, sourceA, sourceB)
			}
			if largeQueries := checkBudget(549); largeQueries > smallQueries {
				t.Fatalf("growing the catalogue increased queries for the same page from %d to %d", smallQueries, largeQueries)
			}
			read(ctx, owner, "", 547, 2, 549, key(549), key(550))
		})
	}
}
