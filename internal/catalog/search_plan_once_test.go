package catalog

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A search statement planned once must rank and admit exactly what the same
// statement does as written, by the same plan, whoever is searching.
func TestSearchPlannedOnceKeepsEveryViewersPage(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := core.WithSearchLocalOnly(t.Context())
	released := c.now().Add(-72 * time.Hour)
	var titles []core.Title
	ratings := [...]string{"PG", "R", "PG-13", ""}
	genres := [...][]string{{"Horror"}, {"Drama"}, {"Comedy", "Horror"}, nil, {"Drama"}}
	// Longer than one complete read, so the ordered walks run as well.
	for i := range 2*storedPostingCompleteRead + 7 {
		title := core.Title{
			Key: core.MovieKey(int64(30000 + i)), Type: core.TypeMovie, Title: fmt.Sprintf("%s %d", [...]string{"Star Over", "Starlight", "The Star"}[i%3], i),
			ContentRating: ratings[i%len(ratings)], Genres: genres[i%len(genres)], Released: released, Popularity: float64(i % 50), VoteCount: i,
		}
		if i%11 == 0 {
			title.Released = c.now().Add(90 * 24 * time.Hour)
		}
		titles = append(titles, title)
	}
	for i := range 40 {
		show := core.ShowKey(int64(40000 + i))
		id := int64(40000 + i)
		rating := [...]string{"TV-PG", "TV-MA"}[i%2]
		titles = append(titles,
			core.Title{Key: show, Type: core.TypeShow, Title: fmt.Sprintf("Star Show %d", i), ContentRating: rating, Genres: genres[i%len(genres)], Released: released, Popularity: float64(i)},
			core.Title{Key: core.SeasonKey(id, 1), ShowKey: show, Type: core.TypeSeason, Title: "Star Season", Season: 1, ChildCount: 1, ContentRating: rating, Released: released},
			core.Title{Key: core.EpisodeKey(id, 1, 1), ShowKey: show, Type: core.TypeEpisode, Title: fmt.Sprintf("Star Episode %d", i), Season: 1, Episode: 1, ContentRating: rating, Released: released})
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	local := core.LocalCatalogueSource(37)
	var hidden []core.RatingKey
	for i, title := range titles {
		if i%3 != 0 {
			continue
		}
		hidden = append(hidden, title.Key)
		if _, err := c.db.ExecContext(ctx, "INSERT INTO libraries_catalogue_members(source_id,key) VALUES(?,?)", local, title.Key); err != nil {
			t.Fatal(err)
		}
		if _, err := c.db.ExecContext(ctx, "INSERT INTO catalog_credits(key,person_tmdb,kind,role) VALUES(?,7,'cast','Lead')", title.Key); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.PutViewerRules(ctx, 13, ViewerRules{Mode: "custom", Exclusions: []core.LibraryExclusion{{
		Action: "hide", MediaType: "mixed", Match: "all", Rules: []core.CollectionRule{{Field: "genre", Op: "in", Value: json.RawMessage(`["Horror"]`)}},
	}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.ExecContext(ctx, "ANALYZE"); err != nil {
		t.Fatal(err)
	}
	read := func(query string, args []any) (rows []core.TitleSearchKey) {
		t.Helper()
		result, err := c.db.QueryContext(ctx, query, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer result.Close()
		for result.Next() {
			var row core.TitleSearchKey
			if err := result.Scan(&row.Key, &row.NameRank, &row.Score); err != nil {
				t.Fatal(err)
			}
			rows = append(rows, row)
		}
		if err := result.Err(); err != nil {
			t.Fatal(err)
		}
		return rows
	}
	// Planned once, a lookup may use another index, but nothing that was
	// looked up may turn into a scan.
	scans := func(query string, args []any) (tables []string) {
		t.Helper()
		result, err := c.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer result.Close()
		for result.Next() {
			var id, parent, unused int
			var detail string
			if err := result.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(detail, "SCAN ") {
				tables = append(tables, detail)
			}
		}
		return tables
	}
	// More titles than a first read takes from a list, all above the rest.
	ranked := slices.Clone(titles)
	slices.SortStableFunc(ranked, func(a, b core.Title) int { return cmp.Compare(b.Popularity, a.Popularity) })
	var best []core.RatingKey
	for _, title := range ranked[:len(ranked)*4/5] {
		best = append(best, title.Key)
	}
	// The last of a long list, so a first read of it finds none of them.
	var few []core.RatingKey
	for _, title := range slices.Backward(ranked) {
		if title.Type == core.TypeMovie && len(few) < 40 {
			few = append(few, title.Key)
		}
	}
	viewers := []struct {
		name   string
		user   *core.User
		filter core.Filter
		short  bool // too few admitted titles in a first read
	}{
		{name: "owner", user: &core.User{ID: 1, IsOwner: true}},
		{name: "rating limit", user: &core.User{ID: 7, MaxContentRating: "PG-13"}, filter: core.Filter{MaxContentRating: "PG-13"}},
		{name: "blocked genre", user: &core.User{ID: 8}, filter: core.Filter{ExcludeGenres: []string{"Horror"}}},
		{name: "both", user: &core.User{ID: 9, MaxContentRating: "PG"}, filter: core.Filter{MaxContentRating: "PG", ExcludeGenres: []string{"Horror"}, ExcludeKeywords: []string{"gore"}}},
		{name: "hidden titles", user: &core.User{ID: 10}, filter: core.Filter{ExcludeKeys: hidden}},
		{name: "allowed titles", user: &core.User{ID: 11}, filter: core.Filter{IncludeKeys: hidden}},
		{name: "best titles hidden", user: &core.User{ID: 15}, filter: core.Filter{ExcludeKeys: best}, short: true},
		{name: "almost nothing allowed", user: &core.User{ID: 16}, filter: core.Filter{IncludeKeys: few}, short: true},
		{name: "person", user: &core.User{ID: 12}, filter: core.Filter{Person: 7}},
		{name: "own rules", user: &core.User{ID: 13}},
		{name: "local folder", user: &core.User{ID: 14}, filter: core.Filter{CatalogueSources: []string{local}}},
	}
	for _, viewer := range viewers {
		compared, short := 0, 0
		for _, types := range [][]core.MediaType{{core.TypeMovie}, {core.TypeShow}, {core.TypeSeason}, {core.TypeEpisode},
			{core.TypeMovie, core.TypeShow, core.TypeSeason, core.TypeEpisode}} {
			if len(types) > 1 && len(viewer.filter.ExcludeKeys)+len(viewer.filter.IncludeKeys) > 0 {
				continue // the ranked statement binds these keys for every list, more than SQLite takes
			}
			t.Run(fmt.Sprint(viewer.name, "/", types), func(t *testing.T) {
				viewerCtx := core.WithCatalogViewer(ctx, viewer.user)
				var filters []core.Filter
				for _, typ := range types {
					filter := viewer.filter
					filter.Type, filter.CatalogViewerID = typ, viewer.user.ID
					filters = append(filters, filter)
				}
				visible, visibleArgs, err := c.searchRootAdmission(viewerCtx, filters, "t.key")
				if err != nil {
					t.Fatal(err)
				}
				for _, text := range []string{"star", "sta", "starlight", "star 12"} {
					arms, err := c.titlePostingArms(viewerCtx, parseSearchQuery(text), types, false, false, false)
					if err != nil {
						t.Fatal(err)
					}
					arms = childArmsBelowRoots(arms)
					source := c.renderStoredPostingRanks(viewerCtx, arms, visible, visibleArgs, 24, false)
					if source.sql == "" {
						continue
					}
					written := "SELECT key,name_rank,score FROM (" + source.sql + ") AS ranked ORDER BY score DESC,name_rank DESC,key"
					once := store.PlanOnce(c.db, written)
					want, got := read(written, source.args), read(once, source.args)
					if !slices.Equal(got, want) {
						t.Fatalf("%q planned once = %v, as written %v", text, got, want)
					}
					compared += len(want)
					if store.DialectOf(c.db) == store.SQLite {
						if want, got := scans(written, source.args), scans(once, source.args); !slices.Equal(got, want) {
							t.Fatalf("%q planned once scans %q, as written %q", text, got, want)
						}
					}
					if store.DialectOf(c.db) != store.SQLite {
						continue
					}
					// The candidates-first read gives the rows of the ranked
					// statement, whatever the page and the titles above it.
					for _, prefix := range []int{1, 24, 200, storedPostingCompleteRead + 40} {
						source := c.renderStoredPostingRanks(viewerCtx, arms, visible, visibleArgs, prefix, false).groupTitles()
						want := read("SELECT key,name_rank,score FROM ("+source.sql+") AS ranked ORDER BY key", source.args)
						_, complete, err := c.readAdmittedPostingRanks(viewerCtx, arms, visible, visibleArgs, prefix)
						if err != nil {
							t.Fatal(err)
						}
						if !complete {
							short++
						}
						page, err := c.admittedPostingRanks(viewerCtx, arms, visible, visibleArgs, prefix)
						if err != nil {
							t.Fatal(err)
						}
						page = page.groupTitles()
						got := read("SELECT key,name_rank,score FROM ("+page.sql+") AS ranked ORDER BY key", page.args)
						if !slices.Equal(got, want) {
							t.Fatalf("%q for %d: candidates first gives %d titles %v, the ranked statement %d %v", text, prefix, len(got), got, len(want), want)
						}
					}
				}
			})
		}
		if compared == 0 {
			t.Errorf("the fixture gives %q nothing to compare", viewer.name)
		}
		if viewer.short && short == 0 && store.DialectOf(c.db) == store.SQLite {
			t.Errorf("%q never ran short of admitted titles in a first read", viewer.name)
		}
		t.Logf("%s: %d rows, %d pages by the ranked statement", viewer.name, compared, short)
	}
}
