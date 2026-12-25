package pluginitems

import (
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/store"
)

// The shelf admission guardrails for the pages that are not a plain library
// shelf.
//
//   - TestShelfAdmissionCollectionFacetReadBound: a facet shelf of a
//     collection view reads its members' posting run and stops after a page,
//     at one size and at ten times that size.
//   - TestShelfAdmissionDeclaredShelvesMatchExactPredicate: a shelf the kind
//     declares, with its own filter and order, shows what the exact predicate
//     shows, in the library and in a collection view.
//   - TestShelfAdmissionLabelBandsMatchExactPredicate: a viewer limited to
//     labelled titles reads the cells of the labels in force.
//   - TestShelfAdmissionViewerHistoryMatchesExactPredicate: a policy that
//     admits only what the viewer has watched is read from the viewer's side.
//
// The fixture is in shelf_guardrail_test.go.

const (
	shelfGuardCollection = int64(97)
	shelfGuardView       = core.LibraryID(72)
)

// collect makes films the members of the fixture's collection view, through
// the collection writer. The view picks each film that member keeps, and each
// of that film's reels as a member of its own. It returns the film of every
// member.
func (g *shelfGuard) collect(member func(n int) bool) []int {
	g.t.Helper()
	var films, reeled []int
	for n := range g.items {
		if member(n) {
			films = append(films, n)
			if shelfGuardFilmOf(n).reels > 0 {
				reeled = append(reeled, n)
			}
		}
	}
	keys := make(map[int]core.RatingKey, len(reeled))
	for i, key := range g.keys(reeled) {
		keys[reeled[i]] = key
	}
	var members []int
	var picks []core.CollectionItemPick
	for _, n := range films {
		members = append(members, n)
		picks = append(picks, core.CollectionItemPick{Ref: shelfGuardRef(n)})
		for reel := range shelfGuardFilmOf(n).reels {
			key, ok := core.PluginPartKey(keys[n], reel)
			if !ok {
				g.t.Fatalf("film %d has no key for reel %d", n, reel+1)
			}
			members = append(members, n)
			picks = append(picks, core.CollectionItemPick{Ref: shelfGuardRef(n), Part: key, Title: shelfGuardReel(n, reel), Index: reel + 1})
		}
	}
	tx, err := g.db.BeginTx(g.ctx, nil)
	if err != nil {
		g.t.Fatal(err)
	}
	defer tx.Rollback()
	if err := g.s.ReplaceCollectionPicksTx(g.ctx, tx, shelfGuardCollection, picks); err != nil {
		g.t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		g.t.Fatal(err)
	}
	return members
}

// keys returns the rating keys of films.
func (g *shelfGuard) keys(numbers []int) []core.RatingKey {
	g.t.Helper()
	if len(numbers) == 0 {
		return nil
	}
	refs := make([]core.ItemRef, len(numbers))
	for i, n := range numbers {
		refs[i] = shelfGuardRef(n)
	}
	rows, err := g.s.GetByRefs(g.ctx, refs)
	if err != nil {
		g.t.Fatal(err)
	}
	keys := make([]core.RatingKey, len(refs))
	for i, ref := range refs {
		if keys[i] = rows[ref].Item.Key; keys[i] == 0 {
			g.t.Fatalf("film %d has no key", numbers[i])
		}
	}
	return keys
}

// publishView records the policy viewer reads the collection view through,
// and returns the number of statements that took.
func (g *shelfGuard) publishView(viewer int64, policy libraryfilter.PluginTitlePolicy) int64 {
	g.t.Helper()
	rank := g.rank(viewer, policy)
	rank.CollectionID = shelfGuardCollection
	ctx, stats := store.WithQueryStats(g.ctx)
	if err := g.s.PublishShelfAdmission(ctx, viewer, shelfGuardLibrary, shelfGuardView, rank); err != nil {
		g.t.Fatal(err)
	}
	return stats.Queries()
}

// viewQuery is the request a shelf of the collection view makes for a page.
func (g *shelfGuard) viewQuery(viewer int64, policy libraryfilter.PluginTitlePolicy, sort string) BrowseQuery {
	rank := g.rank(viewer, policy)
	return BrowseQuery{
		LibraryID: shelfGuardLibrary, CollectionID: shelfGuardCollection, ViewerID: viewer, AnyLevel: true, Sort: sort,
		Limit: shelfGuardPage, NoTotal: true, MaxContentRating: policy.RatingCap, ShelfPolicy: &rank,
	}
}

// requireRows fails unless the index holds exactly the rows of these films:
// an entry and a posting per value for each film a library policy admits,
// and the same again for each member of the collection view, named by its
// film.
func (g *shelfGuard) requireRows(library, members []int) {
	g.t.Helper()
	var entries, postings int64
	for _, n := range slices.Concat(library, members) {
		entries++
		postings += int64(shelfGuardValues(n))
	}
	if rows := g.rows(); rows.entries != entries || rows.postings != postings {
		g.t.Fatalf("%+v, want %d entries and %d postings for %d films and %d members", rows, entries, postings, len(library), len(members))
	}
	if own := g.count("SELECT COUNT(*) FROM plugin_shelf_entry WHERE library_id=? AND collection_id=0", shelfGuardLibrary); own != int64(len(library)) {
		g.t.Fatalf("%d entries of the library itself, want %d", own, len(library))
	}
}

// A facet shelf of a collection view reads the posting run of its members,
// in the order of the page, and stops after a page. The rows it reads are
// bounded by the page, not by the members that have the value, at one size
// and at ten times that size. Only a member has rows for the view: one entry
// and a posting per value, whatever the library holds.
func TestShelfAdmissionCollectionFacetReadBound(t *testing.T) {
	for _, items := range []int{300, 3000} {
		t.Run(strconv.Itoa(items), func(t *testing.T) {
			g := newShelfGuard(t)
			g.picks = shelfGuardMaxPicks
			g.add(items)
			members := g.collect(func(n int) bool { return n%3 == 0 })
			viewers := []struct {
				name   string
				policy libraryfilter.PluginTitlePolicy
				cells  int
				id     int64
			}{
				{name: "every title", cells: 2},
				{name: "rating cap", policy: libraryfilter.PluginTitlePolicy{RatingCap: "PG-13"}, cells: 1},
			}
			// Nobody reads the library itself here, so only members have rows.
			for i := range viewers {
				viewers[i].id = g.viewer()
				g.publishView(viewers[i].id, viewers[i].policy)
			}
			g.pass()
			g.drain()
			g.requireBuilt()
			g.requireCurrent()
			g.requireLists("n:length:int:step:50", "v:genre")
			g.requireRows(nil, members)
			if rows := g.rows(); rows.policies != 2 || rows.cells != 2 {
				t.Fatalf("%+v, want 2 cells of 2 policies", rows)
			}

			filters := []struct {
				key    string
				values []string
				seeks  int
			}{
				{"genre", []string{"Documentary"}, 1},
				{"genre", []string{"Rare"}, 1},
				{"genre", []string{"Drama", "Comedy"}, 2},
				{"length", []string{"100..149"}, 1},
			}
			var shapes []shelfGuardShape
			for _, viewer := range viewers {
				var batch []BrowseQuery
				var want [][]string
				for _, filter := range filters {
					name := viewer.name + ", " + filter.key + "=" + strings.Join(filter.values, "|")
					q := g.facet(g.viewQuery(viewer.id, viewer.policy, "released"), filter.key, filter.values...)
					shapes = append(shapes, shelfGuardShape{name, q, true})
					plan, statements := g.statements(q)
					read := plan.shelfAdmission
					// Dated, dated before 1970, undated: three ranges of each run.
					if !read.served || len(read.seeks) != filter.seeks || len(read.cells) != viewer.cells || len(statements) != 3 {
						t.Fatalf("%s: served=%t with %d seeks over %d cells in %d statements; want %d seeks over %d cells in 3",
							name, read.served, len(read.seeks), len(read.cells), len(statements), filter.seeks, viewer.cells)
					}
					arms := len(read.cells) * len(read.seeks)
					bound := arms * (shelfGuardPage + 1)
					walked, size, matches := g.walked(read, g.admitted(plan))
					if walked > bound {
						t.Fatalf("%s: a range of release dates reads %d rows for a page of %d, want at most %d (the runs hold %d)",
							name, walked, shelfGuardPage, bound, size)
					}
					if matches == 0 && viewer.policy.RatingCap == "" {
						t.Fatalf("%s matches nothing, so it bounds nothing", name)
					}
					for _, statement := range statements {
						g.requireWalk(name, statement, shelfPostingIndex(0), "library_id=? AND cell=? AND list=? AND value=?", arms, bound, true)
					}

					ctx, stats := store.WithQueryStats(g.ctx)
					page, err := g.s.Browse(ctx, q)
					if err != nil {
						t.Fatal(err)
					}
					if !shelfGuardIndexed(stats) || stats.Writes() != 0 || stats.WriteTransactions() != 0 {
						t.Fatalf("%s: indexed=%t with %d writes", name, shelfGuardIndexed(stats), stats.Writes())
					}
					if stats.Queries() > shelfGuardBrowseStatements || stats.Rows() > shelfGuardBrowseRows {
						t.Fatalf("%s: %d statements and %d rows, want at most %d and %d",
							name, stats.Queries(), stats.Rows(), shelfGuardBrowseStatements, shelfGuardBrowseRows)
					}
					if filter.seeks == 1 && len(page.Items) != min(matches, shelfGuardPage) {
						t.Fatalf("%s: a page of %d items for %d matches", name, len(page.Items), matches)
					}
					batch, want = append(batch, q), append(want, shelfGuardIDs(page.Items))
					t.Logf("%s: %d matches in runs of %d rows; a range reads at most %d rows (bound %d); the page took %d statements and %d rows",
						name, matches, size, walked, bound, stats.Queries(), stats.Rows())
				}

				// The same shelves in one request. A collection shelf is read on
				// its own, so the request costs the sum of its shelves.
				ctx, stats := store.WithQueryStats(g.ctx)
				pages, err := g.s.BrowseBatch(ctx, batch)
				if err != nil {
					t.Fatal(err)
				}
				if !shelfGuardIndexed(stats) || stats.Writes() != 0 || stats.WriteTransactions() != 0 {
					t.Fatalf("%s: a batch of shelves: indexed=%t with %d writes", viewer.name, shelfGuardIndexed(stats), stats.Writes())
				}
				if ceiling := int64(shelfGuardBrowseStatements * len(batch)); stats.Queries() > ceiling {
					t.Fatalf("%s: a batch of %d shelves ran %d statements, want at most %d", viewer.name, len(batch), stats.Queries(), ceiling)
				}
				for i, page := range pages {
					if got := shelfGuardIDs(page.Items); !slices.Equal(got, want[i]) {
						t.Fatalf("%s in a batch\n got: %v\nwant: %v", shapes[len(shapes)-len(batch)+i].name, got, want[i])
					}
				}
				t.Logf("%s: a batch of %d shelves took %d statements and %d rows", viewer.name, len(batch), stats.Queries(), stats.Rows())

				// A shelf of one level of the view reads the same runs.
				level := g.facet(g.viewQuery(viewer.id, viewer.policy, "released"), "genre", "Documentary")
				level.AnyLevel, level.Level = false, "film"
				shapes = append(shapes, shelfGuardShape{viewer.name + ", genre=Documentary at one level", level, true})
			}
			g.requireSameAsExact(shapes, 3)

			// Other members: the rows follow the collection, through the
			// writer's own transaction or, past its budget, through online work.
			members = g.collect(func(n int) bool { return n%4 == 0 })
			g.s.submitShelfWork(shelfGuardLibrary)
			g.drain()
			g.requireBuilt()
			g.requireCurrent()
			g.requireRows(nil, members)
			g.requireSameAsExact(shapes, 3)
		})
	}
}

// shelfGuardShelf is a shelf the fixture's kind declares, with the request
// that reads it and the posting order that request reads in a library and in
// a collection view.
type shelfGuardShelf struct {
	shelf               plugins.KindLibraryShelf
	sort                string
	library, collection int
}

func shelfGuardShelves() []shelfGuardShelf {
	return []shelfGuardShelf{
		{plugins.KindLibraryShelf{Key: "documentaries", Label: "New documentaries", Facet: "genre", Value: "Documentary", Sort: "added"}, "added:desc", 3, 2},
		{plugins.KindLibraryShelf{Key: "dramas", Label: "Best dramas", Facet: "genre", Value: "Drama", Sort: "rating"}, "rating:desc", 5, 4},
		{plugins.KindLibraryShelf{Key: "comedies", Label: "Comedies A to Z", Facet: "genre", Value: "Comedy", Sort: "title", Direction: "asc"}, "title:asc", 6, 6},
		{plugins.KindLibraryShelf{Key: "horror", Label: "Horror Z to A", Facet: "genre", Value: "Horror", Sort: "title"}, "title:desc", 7, 6},
		{plugins.KindLibraryShelf{Key: "action", Label: "Action through the years", Facet: "genre", Value: "Action", Sort: "year", Direction: "asc"}, "year:asc", 2, 2},
		{plugins.KindLibraryShelf{Key: "action-new", Label: "Latest action", Facet: "genre", Value: "Action", Sort: "year"}, "year:desc", 3, 2},
		{plugins.KindLibraryShelf{Key: "oldest", Label: "Oldest", Sort: "released", Direction: "asc"}, "released:asc", 1, 1},
		{plugins.KindLibraryShelf{Key: "long", Label: "Long films", Facet: "length", Value: "150..199"}, "released:desc", 0, 0},
		{plugins.KindLibraryShelf{Key: "rare", Label: "Rare finds", Facet: "genre", Value: "Rare"}, "released:desc", 0, 0},
	}
}

// A shelf the kind declares has a posting list of its own: its filter, in
// its order. The library and a collection view read it from the index and
// show what the exact predicate shows, in every order a shelf can declare,
// before and after the catalogue changes. A collection view breaks ties in
// the direction of its order, so its descending shelves read the ascending
// index backwards.
func TestShelfAdmissionDeclaredShelvesMatchExactPredicate(t *testing.T) {
	shelves := shelfGuardShelves()
	decl := shelfGuardDecl()
	for _, declared := range shelves {
		decl.Library.Shelves = append(decl.Library.Shelves, declared.shelf)
	}
	g := openShelfGuard(t, nil, decl)
	g.picks = shelfGuardMaxPicks
	g.add(600)
	g.collect(func(n int) bool { return n%3 == 0 })
	viewers := []struct {
		name   string
		policy libraryfilter.PluginTitlePolicy
		cells  int
		id     int64
	}{
		{name: "every title", cells: 2},
		{name: "rating cap", policy: libraryfilter.PluginTitlePolicy{RatingCap: "PG-13"}, cells: 1},
	}
	for i := range viewers {
		viewers[i].id = g.viewer()
		g.publish(viewers[i].id, viewers[i].policy)
		g.publishView(viewers[i].id, viewers[i].policy)
	}
	g.pass()
	g.drain()
	g.requireBuilt()
	g.requireCurrent()
	// The kind has shelves of its own, so it gets no automatic facet shelves:
	// every list is a declared one.
	lists := g.plan().Lists
	if len(lists) != len(shelves) || slices.ContainsFunc(lists, func(list shelfList) bool { return list.Source != "" }) {
		t.Fatalf("%d posting lists, want one for each of the %d declared shelves", len(lists), len(shelves))
	}

	var shapes []shelfGuardShape
	for _, viewer := range viewers {
		for _, declared := range shelves {
			for _, collection := range []bool{false, true} {
				name, q, ord := viewer.name+", "+declared.shelf.Label, g.query(viewer.id, viewer.policy, declared.sort), declared.library
				if collection {
					name, q, ord = name+" in a collection view", g.viewQuery(viewer.id, viewer.policy, declared.sort), declared.collection
				}
				q.Facets = declared.shelf.EffectiveFilters()
				shapes = append(shapes, shelfGuardShape{name, q, true})
				plan, statements := g.statements(q)
				read := plan.shelfAdmission
				if !read.served || len(read.seeks) != 1 || read.ord != ord || len(read.cells) != viewer.cells || len(statements) == 0 {
					t.Fatalf("%s: served=%t with %d seeks in order %d over %d cells in %d statements; want one seek in order %d over %d cells",
						name, read.served, len(read.seeks), read.ord, len(read.cells), len(statements), ord, viewer.cells)
				}
				for _, statement := range statements {
					g.requireWalk(name, statement, shelfPostingIndex(ord), "library_id=? AND cell=? AND list=? AND value=?",
						viewer.cells, 2*viewer.cells*(shelfGuardPage+1), collection)
				}
			}
		}
	}
	compare := func(stage string) {
		t.Helper()
		shown := g.requireSameAsExact(shapes, 3)
		for i, ids := range shown[:2*len(shelves)] {
			if len(ids) == 0 {
				t.Fatalf("%s: %s shows nothing, so it compares nothing", stage, shapes[i].name)
			}
		}
	}
	compare("first build")

	g.mutate()
	g.requireBuilt()
	g.requireCurrent()
	compare("after changes")
}

// label gives films the owner's label, or takes it from them, the way the
// catalogue does: in one transaction with the shelf upkeep of those films.
func (g *shelfGuard) label(numbers []int, labelled bool) {
	g.t.Helper()
	keys := g.keys(numbers)
	tx, err := g.db.BeginTx(g.ctx, nil)
	if err != nil {
		g.t.Fatal(err)
	}
	defer tx.Rollback()
	statement := "DELETE FROM catalog_owner_tags WHERE key=? AND tag=?"
	if labelled {
		statement = "INSERT INTO catalog_owner_tags(key,tag) VALUES(?,?)"
	}
	for _, key := range keys {
		if _, err := tx.ExecContext(g.ctx, statement, int64(key), "shared"); err != nil {
			g.t.Fatal(err)
		}
	}
	if err := store.MaintainPluginShelves(g.ctx, tx, g.d, keys...); err != nil {
		g.t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		g.t.Fatal(err)
	}
}

// cells returns the cell of each film's own entry.
func (g *shelfGuard) cells() map[string]int64 {
	g.t.Helper()
	rows, err := g.db.QueryContext(g.ctx, "SELECT source_ref,cell FROM plugin_shelf_entry WHERE library_id=? AND collection_id=0", shelfGuardLibrary)
	if err != nil {
		g.t.Fatal(err)
	}
	cells := make(map[string]int64)
	for rows.Next() {
		var ref string
		var cell int64
		if err := rows.Scan(&ref, &cell); err != nil {
			rows.Close()
			g.t.Fatal(err)
		}
		cells[ref] = cell
	}
	if err := closeRows(rows); err != nil {
		g.t.Fatal(err)
	}
	return cells
}

// moved counts the films whose entry is in another cell than before.
func (g *shelfGuard) moved(before map[string]int64) (moved int) {
	g.t.Helper()
	now := g.cells()
	if len(now) != len(before) {
		g.t.Fatalf("%d entries, were %d", len(now), len(before))
	}
	for ref, cell := range now {
		if before[ref] != cell {
			moved++
		}
	}
	return moved
}

// A viewer limited to the owner's labelled titles reads the cells of the
// label. A film enters them when it gets the label and leaves them when it
// loses it, without rewriting any other item.
func TestShelfAdmissionLabelBandsMatchExactPredicate(t *testing.T) {
	g := newShelfGuard(t)
	const items = 400
	g.add(items)
	labelled := libraryfilter.PluginTitlePolicy{UseOwnerTags: true}
	labelled.Movie.IncludeCollectionNames = []string{"shared"}
	everyone, limited := g.viewer(), g.viewer()
	g.publish(everyone, libraryfilter.PluginTitlePolicy{})
	g.publish(limited, labelled)
	g.pass()
	g.drain()
	g.requireBuilt()
	shapes := append(g.shapes("labelled titles", limited, labelled), g.shapes("every title", everyone, libraryfilter.PluginTitlePolicy{})...)
	per := len(shapes) / 2
	newest := func() []string {
		t.Helper()
		ids, indexed, pages := g.read(shapes[0].q, 50)
		if indexed != pages {
			t.Fatalf("%s: %d of %d pages came from the index", shapes[0].name, indexed, pages)
		}
		return ids
	}
	films := func(keep func(n int) bool) (numbers []int, ids []string) {
		for n := range items {
			if keep(n) {
				numbers = append(numbers, n)
				ids = append(ids, shelfGuardID(n))
			}
		}
		return numbers, ids
	}
	requireShown := func(stage string, want []string) {
		t.Helper()
		got := newest()
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("%s: the labelled viewer sees %d films, want %d\n got: %v\nwant: %v", stage, len(got), len(want), got, want)
		}
		shown := g.requireSameAsExact(shapes, 3)
		if (len(shown[0]) == 0) != (len(want) == 0) || len(shown[per]) == 0 {
			t.Fatalf("%s: the labelled viewer's first page has %d films, the other's %d", stage, len(shown[0]), len(shown[per]))
		}
	}

	// No title has the label, so the viewer sees none.
	requireShown("no labelled title", nil)
	unlabelled := g.cells()

	// Only the films that get the label move to another cell.
	first, firstIDs := films(func(n int) bool { return n%7 == 0 })
	g.label(first, true)
	g.requireBuilt()
	g.requireCurrent()
	requireShown("the first labelled titles", firstIDs)
	if moved := g.moved(unlabelled); moved != len(first) {
		t.Fatalf("labelling %d films moved %d entries to another cell", len(first), moved)
	}

	// Some lose the label and others gain it.
	before := g.cells()
	lost, _ := films(func(n int) bool { return n%14 == 0 })
	gained, _ := films(func(n int) bool { return n%7 == 3 })
	g.label(lost, false)
	g.label(gained, true)
	g.requireBuilt()
	g.requireCurrent()
	rest, now := films(func(n int) bool { return n%14 == 7 || n%7 == 3 })
	requireShown("other labelled titles", now)
	if moved := g.moved(before); moved != len(lost)+len(gained) {
		t.Fatalf("changing the label of %d films moved %d entries to another cell", len(lost)+len(gained), moved)
	}

	// The last labelled title goes: the viewer sees none, and every film is
	// back in the cell it started in.
	g.label(rest, false)
	g.requireBuilt()
	g.requireCurrent()
	requireShown("no labelled title again", nil)
	if moved := g.moved(unlabelled); moved != 0 {
		t.Fatalf("%d films are in another cell than before any was labelled", moved)
	}
}

// watch records that viewer has watched films.
func (g *shelfGuard) watch(viewer int64, numbers []int) {
	g.t.Helper()
	for _, key := range g.keys(numbers) {
		g.exec("INSERT INTO state_watch(user_id,rating_key,view_count,last_viewed_at) VALUES(?,?,1,?)", viewer, int64(key), g.clock.Load())
	}
}

// A policy that admits only what the viewer has watched keeps nothing of
// that in the index: watching writes no shelf row. Its cells hold every item
// the rest of the policy admits, so the page is read from the viewer's side,
// one key lookup for each title the viewer has watched, and shows the next
// title the moment it is watched. A filter of the page that asks for the
// same is read the same way, in a library and in a collection view.
func TestShelfAdmissionViewerHistoryMatchesExactPredicate(t *testing.T) {
	g := newShelfGuard(t)
	const items = 600
	g.add(items)
	rules, err := libraryfilter.CompilePolicy([]core.LibraryExclusion{{
		MediaType: "movie", Action: "show", Match: "all",
		Rules: []core.CollectionRule{{Field: "viewer", Op: "is", Value: json.RawMessage(`{"history":true}`)}},
	}}, "hide")
	if err != nil {
		t.Fatal(err)
	}
	watched := libraryfilter.PluginTitlePolicy{Rules: rules}
	everyone, viewer := g.viewer(), g.viewer()
	g.publish(everyone, libraryfilter.PluginTitlePolicy{})
	g.publish(viewer, watched)
	g.pass()
	g.drain()
	g.requireBuilt()
	written := g.rows()

	var seen []int
	for n := 0; n < items; n += 11 {
		seen = append(seen, n)
	}
	g.watch(viewer, seen)
	shapes := append(g.shapes("watched titles", viewer, watched), g.shapes("every title", everyone, libraryfilter.PluginTitlePolicy{})...)
	per := len(shapes) / 2

	scan := regexp.MustCompile(`\bSCAN a\b`)
	seek := regexp.MustCompile(`SEARCH a USING (COVERING )?INDEX (sqlite_autoindex_plugin_shelf_entry_1|plugin_shelf_posting_source) \(library_id=\? AND source_ref=\?`)
	requireLed := func(stage string, shapes []shelfGuardShape) {
		t.Helper()
		for _, shape := range shapes {
			if !shape.indexed {
				continue
			}
			plan, statements := g.statements(shape.q)
			read := plan.shelfAdmission
			if !read.served || !read.viewerLed("film") || len(statements) == 0 {
				t.Fatalf("%s: %s: served=%t, read from the viewer's side=%t", stage, shape.name, read.served, read.viewerLed("film"))
			}
			if g.d != store.SQLite {
				continue
			}
			for _, statement := range statements {
				if explained := g.explain(statement); scan.MatchString(explained) || !seek.MatchString(explained) {
					t.Fatalf("%s: %s: want a key lookup of the index for each watched title:\n%s\n%s", stage, shape.name, explained, statement.query)
				}
			}
		}
	}
	compare := func(stage string, want int) {
		t.Helper()
		requireLed(stage, shapes[:per])
		shown := g.requireSameAsExact(shapes, 50)
		if len(shown[0]) != want || len(shown[per]) != items {
			t.Fatalf("%s: the viewer sees %d films and everyone %d, want %d and %d", stage, len(shown[0]), len(shown[per]), want, items)
		}
	}
	compare("the first watched titles", len(seen))

	// Watching more shows more at once, and writes nothing to the index.
	var more []int
	for n := 5; n < items; n += 11 {
		more = append(more, n)
	}
	g.watch(viewer, more)
	g.requireBuilt()
	compare("more watched titles", len(seen)+len(more))
	if rows := g.rows(); rows != written {
		t.Fatalf("watching changed the index: %+v, was %+v", rows, written)
	}

	// The same limit as a filter of the page, for a viewer whose own policy
	// admits everything. Every cell is then read from the viewer's side: the
	// library's and a collection view's, entries and posting runs alike.
	g.picks = shelfGuardMaxPicks
	members := g.collect(func(n int) bool { return n%3 == 0 })
	g.publishView(everyone, libraryfilter.PluginTitlePolicy{})
	g.pass()
	g.drain()
	g.requireBuilt()
	g.requireCurrent()
	g.watch(everyone, seen)
	var filtered []shelfGuardShape
	for _, shape := range g.shapes("watched only", everyone, libraryfilter.PluginTitlePolicy{}) {
		shape.q.Policy = rules
		filtered = append(filtered, shape)
	}
	view := func(sort string) BrowseQuery {
		q := g.viewQuery(everyone, libraryfilter.PluginTitlePolicy{}, sort)
		q.Policy = rules
		return q
	}
	library := len(filtered)
	filtered = append(filtered,
		shelfGuardShape{"watched only, a collection view: recently added", view("added"), true},
		shelfGuardShape{"watched only, a collection view: best rated", view("rating"), true},
		shelfGuardShape{"watched only, a collection view: newest releases", view("released"), true},
		shelfGuardShape{"watched only, a collection view: a genre", g.facet(view("released"), "genre", "Drama"), true},
		shelfGuardShape{"watched only, a collection view: either of two genres", g.facet(view("released"), "genre", "Drama", "Comedy"), true},
	)
	requireLed("a filter of the page", filtered)
	shown := g.requireSameAsExact(filtered, 50)
	// A member shows when its film was watched, whether the view picked the
	// film or one of its reels.
	watchedMembers := 0
	for _, n := range members {
		if slices.Contains(seen, n) {
			watchedMembers++
		}
	}
	if len(shown[0]) != len(seen) || len(shown[library]) != watchedMembers || watchedMembers == 0 ||
		!slices.ContainsFunc(shown[library], func(id string) bool { return strings.Contains(id, " reel ") }) {
		t.Fatalf("a filter of the page: the library shows %d films and the view %d members; want %d and %d, reels among them",
			len(shown[0]), len(shown[library]), len(seen), watchedMembers)
	}
}
