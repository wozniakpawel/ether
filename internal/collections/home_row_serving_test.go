package collections_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

func TestMaterializedLayoutRowPreservesViewerMembership(t *testing.T) {
	e := newEnv(t)
	sp := spec("Saved movies", "movie", []core.CollectionSource{{
		Kind: "titles", Keys: []string{core.MovieKey(102).String(), core.MovieKey(101).String()},
	}})
	sp.Refresh = collections.RefreshWeekly
	sp.Sort, sp.SortDesc = "source", false
	created, err := e.svc.CreateSpec(e.ctx, sp)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		library core.LibraryID
		want    []core.RatingKey
	}{
		{"movies visible", core.LibraryMovies, []core.RatingKey{core.MovieKey(102), core.MovieKey(101)}},
		{"movies hidden", core.LibraryShows, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			viewer := &core.User{ID: 7, AllowedLibraries: []core.LibraryID{tc.library}}
			row, complete := e.svc.LayoutMaterializedRow(e.ctx, viewer, created.ID)
			var keys []core.RatingKey
			if row != nil {
				for _, title := range row.Hub.Items {
					keys = append(keys, title.Key)
				}
			}
			if !complete || !slices.Equal(keys, tc.want) {
				t.Fatalf("materialized collection complete=%t keys=%v, want %v", complete, keys, tc.want)
			}
		})
	}
	for _, refresh := range []string{collections.RefreshWeekly, collections.RefreshLive} {
		sp.Refresh = refresh
		saved, err := e.svc.CreateSpecDeferred(e.ctx, sp)
		if err != nil {
			t.Fatal(err)
		}
		if _, complete := e.svc.LayoutMaterializedRow(e.ctx, owner, saved.ID); complete {
			t.Fatalf("unbuilt %s source must still use the refresh path", refresh)
		}
	}
}

type toggleTMDB struct {
	base    collections.TMDB
	failing atomic.Bool
	calls   atomic.Int32
}

func (t *toggleTMDB) GetJSON(ctx context.Context, path string, q url.Values, out any) error {
	t.calls.Add(1)
	if t.failing.Load() {
		return errors.New("upstream unavailable")
	}
	return t.base.GetJSON(ctx, path, q, out)
}

func newToggleTMDB(t *testing.T, baseURL string) *toggleTMDB {
	t.Helper()
	client := tmdb.New("test-key", nil, tmdb.WithBaseURL(baseURL), tmdb.WithRateLimit(100000, 100000), tmdb.WithMaxRetries(0))
	t.Cleanup(client.Close)
	return &toggleTMDB{base: client}
}

// A built RefreshLive collection whose in-memory cache is cold (e.g. after a
// restart or invalidation) must fall back to its persisted collections_members
// rows when a live refresh fails, instead of disappearing from Home rows.
func TestLiveCollectionColdRestartServesPersistedMembersOnRefreshError(t *testing.T) {
	base := newEnv(t)
	sqlDB := base.db.(*sql.DB)
	tmdbProxy := newToggleTMDB(t, base.tmdb.srv.URL)
	svc, err := collections.New(sqlDB, base.cat, nil,
		collections.WithTMDB(tmdbProxy),
		collections.WithLiveTTL(0),
	)
	if err != nil {
		t.Fatal(err)
	}
	sp := spec("Live Trending", "movie", []core.CollectionSource{{Kind: "tmdbList", List: "trending_week", MediaType: "movie"}})
	sp.Refresh = collections.RefreshLive
	sp.BrowseInApps = true
	created, err := svc.CreateSpec(base.ctx, sp)
	if err != nil {
		t.Fatal(err)
	}
	if created.ItemCount == 0 {
		t.Fatal("expected initial build to populate members")
	}

	// Simulate a cold restart where s.members is empty and the remote source errors.
	tmdbProxy.failing.Store(true)
	cold, err := collections.New(sqlDB, base.cat, nil,
		collections.WithTMDB(tmdbProxy),
		collections.WithLiveTTL(0),
	)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := collections.PageRowsForTest(base.ctx, cold, owner)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range rows {
		if r.CollectionID == created.ID && len(r.Hub.Items) > 0 {
			found = true
		}
	}
	if !found {
		t.Fatalf("cold RefreshLive collection did not fall back to persisted members; got %d rows", len(rows))
	}
}

// Presentation and publication edits (such as enabling Targets.HomeRow) must
// preserve build_hash and existing built members without forcing a rebuild.
func TestUpdateSpecNonMembershipEditPreservesBuild(t *testing.T) {
	base := newEnv(t)
	sqlDB := base.db.(*sql.DB)
	tmdbProxy := newToggleTMDB(t, base.tmdb.srv.URL)
	svc, err := collections.New(sqlDB, base.cat, nil,
		collections.WithTMDB(tmdbProxy),
	)
	if err != nil {
		t.Fatal(err)
	}
	sp := spec("Trending Toggle", "movie", []core.CollectionSource{{Kind: "tmdbList", List: "trending_week", MediaType: "movie"}})
	sp.Refresh = collections.RefreshDaily
	sp.BrowseInApps = false
	created, err := svc.CreateSpec(base.ctx, sp)
	if err != nil {
		t.Fatal(err)
	}
	if created.ItemCount == 0 || created.LastBuiltAt == nil {
		t.Fatalf("expected completed initial build, got %+v", created)
	}
	callsBefore := tmdbProxy.calls.Load()

	// Make TMDB fail so any unnecessary rebuild would fail or alter state.
	tmdbProxy.failing.Store(true)
	updatedSpec := *created
	updatedSpec.BrowseInApps = true
	updated, err := svc.UpdateSpec(base.ctx, created.ID, updatedSpec)
	if err != nil {
		t.Fatal(err)
	}
	if updated.ItemCount != created.ItemCount || updated.LastBuiltAt == nil {
		t.Fatalf("non-membership UpdateSpec lost build metadata: before=%+v after=%+v", created, updated)
	}
	if tmdbProxy.calls.Load() != callsBefore {
		t.Fatalf("non-membership UpdateSpec triggered unexpected remote fetch")
	}

	rows, err := collections.PageRowsForTest(base.ctx, svc, owner)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range rows {
		if r.CollectionID == created.ID && len(r.Hub.Items) > 0 {
			found = true
		}
	}
	if !found {
		t.Fatalf("HomeRowsFor missing collection after enabling HomeRow")
	}
}

// A non-owner viewer restricted to a custom movie library (ID > 2) must still
// see movie collection items when WithLibrarySections maps that ID to TypeMovie,
// while remaining blocked from show items.
func TestCustomAllowedLibraryViewerSeesMatchingCollectionItems(t *testing.T) {
	e := newEnv(t, withOpts(collections.WithLibrarySections(func(context.Context) map[int]core.MediaType {
		return map[int]core.MediaType{1: core.TypeMovie, 2: core.TypeShow, 3: core.TypeMovie}
	})))
	sp := spec("Mixed Picks", "mixed", []core.CollectionSource{{Kind: "catalog"}})
	sp.LocalOnly = true
	sp.BrowseInApps = true
	created, err := e.svc.CreateSpec(e.ctx, sp)
	if err != nil {
		t.Fatal(err)
	}

	viewer := &core.User{ID: 7, Username: "custom-movies", AllowedLibraries: []core.LibraryID{3}}
	rows, err := collections.PageRowsForTest(e.ctx, e.svc, viewer)
	if err != nil {
		t.Fatal(err)
	}
	var got *core.CollectionRow
	for i := range rows {
		if rows[i].CollectionID == created.ID {
			got = &rows[i]
			break
		}
	}
	if got == nil || len(got.Hub.Items) == 0 {
		t.Fatalf("viewer allowed custom movie library 3 saw no collection items")
	}
	for _, item := range got.Hub.Items {
		if item.Type != core.TypeMovie {
			t.Fatalf("viewer restricted to custom movie library 3 saw non-movie item %+v", item.Type)
		}
	}
}

// Refilling a row past watched titles reads a plain collection's keys and the
// batches it walks, not every member, and picks the same titles as the full read.
func TestUnwatchedHomeRowReadsOnlyTheTitlesItNeeds(t *testing.T) {
	e := newEnv(t)
	const size, seen = 600, 30
	films := make([]core.Title, size)
	keys := make([]string, size)
	for n := range films {
		id := int64(10001 + n)
		films[n] = core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, IDs: core.IDs{TMDB: id}, Title: fmt.Sprintf("Film %d", id), Released: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)}
		keys[n] = films[n].Key.String()
	}
	if err := e.cat.UpsertDetailedTitles(e.ctx, films); err != nil {
		t.Fatal(err)
	}
	sp := spec("Films", "movie", []core.CollectionSource{{Kind: "titles", Keys: keys}})
	sp.Sort, sp.SortDesc = "source", false
	created, err := e.svc.CreateSpec(e.ctx, sp)
	if err != nil {
		t.Fatal(err)
	}
	watched := func(_ context.Context, _ *core.User, titles []core.Title) (map[core.RatingKey]bool, error) {
		out := map[core.RatingKey]bool{}
		for _, title := range titles {
			out[title.Key] = title.Key < films[seen].Key
		}
		return out, nil
	}
	for name, viewer := range map[string]*core.User{
		"plain":      {ID: 7},
		"restricted": {ID: 8, AllowedLibraries: []core.LibraryID{core.LibraryMovies}}, // reads the whole list
	} {
		ctx, stats := store.WithQueryStats(e.ctx)
		row, served, err := e.svc.LayoutUnwatchedHomeRow(ctx, viewer, created.ID, watched)
		if err != nil || !served || row == nil {
			t.Fatalf("%s: row=%v served=%t: %v", name, row, served, err)
		}
		if !slices.EqualFunc(row.Hub.Items, films[seen:seen+24], func(a, b core.Title) bool { return a.Key == b.Key }) || !row.Hub.More {
			t.Errorf("%s: more=%t items=%v", name, row.Hub.More, row.Hub.Items)
		}
		if rows := stats.Rows(); name == "plain" && rows >= size/2 {
			t.Errorf("read %d rows for a row of 24", rows)
		}
	}
}
