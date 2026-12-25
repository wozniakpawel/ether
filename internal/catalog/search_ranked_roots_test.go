package catalog

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestExactStoredRootOnlyAnswersForAdmittedViewer(t *testing.T) {
	c := newChunkTestCatalog(t)
	t.Cleanup(c.Close)
	ctx := t.Context()
	c.RunPostgresStoredLexicon(ctx)
	movie := core.Title{
		Key: core.MovieKey(6001), Type: core.TypeMovie, Title: "The Social Reckoning",
		Released: c.now().Add(-30 * 24 * time.Hour), ContentRating: "R",
	}
	if err := c.upsertMany(ctx, []core.Title{movie}, upsertOpts{browsable: true, detail: true}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, rating string
		keys         []core.RatingKey
		want         bool
	}{
		{name: "admitted", want: true},
		{name: "rating ceiling", rating: "PG-13"},
		{name: "library restriction", keys: []core.RatingKey{core.MovieKey(6002)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			viewer := &core.User{ID: 7, MaxContentRating: tc.rating}
			scope := core.Filter{Type: core.TypeMovie, MaxContentRating: tc.rating, IncludeKeys: tc.keys}
			found, err := c.hasExactStoredRoot(core.WithCatalogViewer(ctx, viewer), parseSearchQuery(movie.Title), []core.MediaType{core.TypeMovie}, []core.Filter{scope})
			if err != nil || found != tc.want {
				t.Fatalf("exact stored hit = %v, err = %v, want %v", found, err, tc.want)
			}
		})
	}
}

func TestRankedRootsApplyEligibilityBeforeCut(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	titles := []core.Title{
		{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Future", Released: c.now().Add(24 * time.Hour), SearchScore: 0.99},
		{Key: core.MovieKey(2), Type: core.TypeMovie, Title: "Less popular", Released: c.now().Add(-24 * time.Hour), SearchScore: 0.90, Popularity: 10},
		{Key: core.MovieKey(3), Type: core.TypeMovie, Title: "More popular", Released: c.now().Add(-24 * time.Hour), SearchScore: 0.90, Popularity: 25},
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{browsable: true, detail: true}); err != nil {
		t.Fatal(err)
	}
	keys := make([]core.RatingKey, len(titles))
	scores := make(map[core.RatingKey]float64, len(titles))
	for i, title := range titles {
		keys[i] = title.Key
		scores[title.Key] = title.SearchScore
	}
	got, err := c.readRankedRoots(ctx, keys, scores, 1)
	if err != nil || len(got) != 1 || got[0].Key != titles[2].Key || got[0].SearchScore != titles[2].SearchScore {
		t.Fatalf("wanted the most popular eligible result, got %v, error %v", got, err)
	}
}

func TestStoredSearchPageCountsAdmittedAndLiveKeys(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	first := core.Title{Key: core.MovieKey(21), Type: core.TypeMovie, Title: "Tagged", Released: c.now().Add(-time.Hour)}
	hidden := core.Title{Key: core.MovieKey(22), Type: core.TypeMovie, Title: "Tagged", Released: first.Released}
	tail := core.Title{Key: core.MovieKey(23), Type: core.TypeMovie, Title: "Tagged Too", Released: first.Released, SearchScore: 0.75}
	duplicate := first
	duplicate.SearchScore = 0.85
	if err := c.upsertMany(ctx, []core.Title{first, hidden}, upsertOpts{browsable: true, detail: true}); err != nil {
		t.Fatal(err)
	}
	keys := []core.TitleSearchKey{
		{Key: first.Key, Score: 1.0, NameRank: core.ExactTitleName},
		{Key: hidden.Key, Score: 1.0, NameRank: core.ExactTitleName},
	}
	filter := core.Filter{Type: core.TypeMovie, ExcludeKeys: []core.RatingKey{hidden.Key}}
	page, err := c.readSearchRootPage(ctx, "Tagged", keys, []core.Title{duplicate, tail}, []core.Filter{filter}, nil, core.SearchPageOrder{}, 1, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 2 || page.ExactTitlePrefix != 1 || len(page.Items) != 1 || page.Items[0].Key != tail.Key {
		t.Fatalf("page = %+v, want only the live-only key at the second position", page)
	}
	count, err := c.readSearchRootPage(ctx, "Tagged", keys, []core.Title{duplicate, tail}, []core.Filter{filter}, nil, core.SearchPageOrder{}, 0, 0, nil)
	if err != nil || count.Total != page.Total || count.ExactTitlePrefix != page.ExactTitlePrefix || count.Named != page.Named || len(count.Items) != 0 {
		t.Fatalf("count-only page = %+v, %v; expected the same total and name evidence as %+v", count, err, page)
	}
}

func TestCanonicalSearchCountsInBatchExternalIDsAndClampsLimit(t *testing.T) {
	c := newChunkTestCatalog(t)
	candidates := []core.Title{
		{Key: core.PluginKey(31), Type: core.TypeMovie, IDs: core.IDs{IMDB: "tt9999999"}},
		{Key: core.PluginKey(32), Type: core.TypeMovie, IDs: core.IDs{IMDB: "tt9999999"}},
	}
	page, err := c.readSearchRootPage(t.Context(), "name", nil, candidates, nil, nil, core.SearchPageOrder{}, 0, -1, nil)
	if err != nil || page.Total != 1 || len(page.Items) != 0 {
		t.Fatalf("page = %+v, error = %v, want one identity and no returned rows", page, err)
	}
}

func TestStoredChildSearchSharesParentAdmissionAndSpecials(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	at := c.now().Add(-72 * time.Hour)
	show := core.ShowKey(98)
	episode := core.EpisodeKey(98, 1, 1)
	special := core.EpisodeKey(98, 0, 1)
	if err := c.upsertMany(ctx, []core.Title{
		{Key: show, Type: core.TypeShow, Title: "Test Series", Released: at},
		{Key: episode, ShowKey: show, Type: core.TypeEpisode, Title: "Original", EnglishTitle: "Fixture English", Season: 1, Episode: 1, Released: at},
		{Key: special, ShowKey: show, Type: core.TypeEpisode, Title: "Special", Season: 0, Episode: 1, Released: at},
	}, upsertOpts{browsable: true, detail: true}); err != nil {
		t.Fatal(err)
	}
	keys := []core.TitleSearchKey{{Key: episode, Score: 1, NameRank: core.ExactTitleName}, {Key: special, Score: 1}}
	filter := core.Filter{Type: core.TypeEpisode, SearchRegularEpisodes: true}
	page, err := c.readSearchRootPage(ctx, "Fixture English", keys, nil, []core.Filter{filter}, nil, core.SearchPageOrder{}, 0, 0, nil)
	if err != nil || page.Total != 1 {
		t.Fatalf("regular episodes = %+v, %v; want one", page, err)
	}
	filter.ExcludeKeys = []core.RatingKey{show}
	page, err = c.readSearchRootPage(ctx, "Fixture English", keys, nil, []core.Filter{filter}, nil, core.SearchPageOrder{}, 0, 0, nil)
	if err != nil || page.Total != 0 {
		t.Fatalf("episodes of excluded show = %+v, %v; want zero", page, err)
	}
}

func TestStoredPluginSearchCountsAnItemOnceAcrossLibraries(t *testing.T) {
	c := newChunkTestCatalog(t)
	key := core.PluginKey(30)
	source := func(score float64) core.StoredPluginSearchRank {
		return core.StoredPluginSearchRank{
			SQL:  "SELECT CAST(? AS BIGINT) AS key,2 AS name_rank,CAST(? AS DOUBLE PRECISION) AS score,0.0 AS popularity",
			Args: []any{key, score},
		}
	}
	page, err := c.readSearchRootPage(t.Context(), "Fixture", nil, nil, nil,
		[]core.StoredPluginSearchRank{source(0.6), source(0.8)}, core.SearchPageOrder{}, 0, 2, nil)
	if err != nil || page.Total != 1 || len(page.Items) != 1 || page.Items[0].Key != key || page.Items[0].SearchScore != 0.8 {
		t.Fatalf("page = %+v, error = %v, want the plugin key once at its higher rank", page, err)
	}
}

func TestStoredLexicalKeysFindOwnedSubstrings(t *testing.T) {
	c := newChunkTestCatalog(t)
	key := core.MovieKey(121)
	if err := c.upsertMany(t.Context(), []core.Title{{Key: key, Title: "機動戦士ガンダム", Type: core.TypeMovie}},
		upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	types := []core.MediaType{core.TypeMovie}
	unscoped, err := c.readStoredLexemeRanks(t.Context(), "戦士", types, UnmatchedTitleName, 20)
	if err != nil || len(unscoped) != 0 {
		t.Fatalf("unscoped search returned %v, error %v", unscoped, err)
	}
	scoped, err := c.readStoredLexemeRanks(core.WithScopedSearch(t.Context()), "戦士", types, UnmatchedTitleName, 20)
	if err != nil || len(scoped) != 1 || scoped[0].Key != key {
		t.Fatalf("scoped substring returned %v, error %v; want %v", scoped, err, key)
	}
}

func TestStoredSearchSortsBeforePaging(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	var titles []core.Title
	var keys []core.TitleSearchKey
	for i, rating := range []string{"", "R", "G", "PG-13", "PG"} {
		key := core.MovieKey(int64(i + 135))
		titles = append(titles, core.Title{
			Key: key, Type: core.TypeMovie, Title: "Fixture", ContentRating: rating, Released: c.now().Add(-time.Hour),
		})
		keys = append(keys, core.TitleSearchKey{Key: key, Score: 1})
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	filter := []core.Filter{{Type: core.TypeMovie}}
	read := func(sort core.SortOrder, offset, limit int) core.CanonicalSearchPage {
		t.Helper()
		page, err := c.readSearchRootPage(ctx, "Fixture", keys, nil, filter, nil, core.SearchPageOrder{Sort: sort}, offset, limit, nil)
		if err != nil || page.Total != len(keys) || len(page.Items) != limit {
			t.Fatalf("%s page = %+v, error = %v", sort, page, err)
		}
		return page
	}
	youngest := read(core.SortContentRating, 0, 1)
	if youngest.Items[0].Key != titles[2].Key {
		t.Fatalf("youngest rating = %v, want %v", youngest.Items[0].Key, titles[2].Key)
	}
	all := read(core.SortRandom, 0, len(keys))
	for i, expected := range all.Items {
		page := read(core.SortRandom, i, 1)
		if page.Items[0].Key != expected.Key {
			t.Fatalf("random page %d = %v, want %v", i, page.Items[0].Key, expected.Key)
		}
	}
}

func TestStoredSearchAnchorUsesAdmittedOrderIncludingLiveHits(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	released := c.now().Add(-time.Hour)
	first := core.Title{Key: core.MovieKey(161), Type: core.TypeMovie, Title: "Fixture A", Released: released}
	hidden := core.Title{Key: core.MovieKey(162), Type: core.TypeMovie, Title: "Fixture B", Released: released}
	last := core.Title{Key: core.MovieKey(164), Type: core.TypeMovie, Title: "Fixture D", Released: released}
	if err := c.upsertMany(ctx, []core.Title{first, hidden, last}, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	keys := []core.TitleSearchKey{{Key: first.Key, Score: 0.9}, {Key: hidden.Key, Score: 0.9}, {Key: last.Key, Score: 0.9}}
	live := []core.Title{{Key: core.MovieKey(163), Type: core.TypeMovie, Title: "Fixture C", Released: released, SearchScore: 0.9}}
	filters := []core.Filter{{Type: core.TypeMovie, ExcludeKeys: []core.RatingKey{hidden.Key}}}
	order := core.SearchPageOrder{Sort: core.SortKey, AdjacentTo: live[0].Key}
	page, err := c.readSearchRootPage(ctx, "Fixture", keys, live, filters, nil, order, 0, 3, nil)
	if err != nil || page.Total != 3 || len(page.Items) != 3 ||
		page.Items[0].Key != first.Key || page.Items[1].Key != live[0].Key || page.Items[2].Key != last.Key {
		t.Fatalf("anchored page = %+v, %v; want the live anchor between the two admitted titles", page, err)
	}
	order.AdjacentTo = 0
	order.StartAt = hidden.Key
	_, err = c.readSearchRootPage(ctx, "Fixture", keys, live, filters, nil, order, 0, 1, nil)
	if !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("hidden anchor error = %v, want %v", err, core.ErrNotFound)
	}
}

func TestStoredSearchKeepsLeadingResultsAcrossPagesAndCount(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	stored := core.Title{Key: core.MovieKey(181), Type: core.TypeMovie, Title: "First", Released: c.now().Add(-time.Hour)}
	other := core.Title{Key: core.MovieKey(182), Type: core.TypeMovie, Title: "Second", Released: stored.Released}
	if err := c.upsertMany(ctx, []core.Title{stored, other}, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	keys := []core.TitleSearchKey{{Key: stored.Key, Score: 0.4}, {Key: other.Key, Score: 0.3}}
	leading := func(_ context.Context, named bool, total int) ([]core.Title, error) {
		if named || total != 2 {
			t.Fatalf("keyword confidence = %v, total = %d", named, total)
		}
		return []core.Title{other}, nil
	}
	for i, expected := range []core.RatingKey{other.Key, stored.Key} {
		page, err := c.readSearchRootPage(ctx, "a descriptive phrase", keys, nil, []core.Filter{{Type: core.TypeMovie}},
			nil, core.SearchPageOrder{}, i, 1, leading)
		if err != nil || page.Total != 2 || len(page.Items) != 1 || page.Items[0].Key != expected {
			t.Fatalf("page %d = %+v, %v; want key %v and total 2", i, page, err, expected)
		}
	}
	page, err := c.readSearchRootPage(ctx, "a descriptive phrase", keys, nil, []core.Filter{{Type: core.TypeMovie}},
		nil, core.SearchPageOrder{}, 0, 0, leading)
	if err != nil || page.Total != 2 || len(page.Items) != 0 {
		t.Fatalf("count = %+v, %v; want total 2 without items", page, err)
	}
}

func TestStoredPostingShortQueriesAndRename(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	alphabet := core.MovieKey(12300)
	matrix := core.MovieKey(12301)
	banana := core.MovieKey(12302)
	put := func(titles ...core.Title) {
		t.Helper()
		if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
			t.Fatal(err)
		}
	}
	put(
		core.Title{Key: alphabet, Type: core.TypeMovie, Title: "Alphabet"},
		core.Title{Key: matrix, Type: core.TypeMovie, Title: "The Matrix"},
		core.Title{Key: banana, Type: core.TypeMovie, Title: "Banana"},
	)
	types := []core.MediaType{core.TypeMovie}
	hits, err := c.readStoredLexemeRanks(ctx, "a", types, UnmatchedTitleName, 10)
	if err != nil || len(hits) != 1 || hits[0].Key != alphabet {
		t.Fatalf("short prefix returned %v, error %v", hits, err)
	}
	hits, err = c.readStoredLexemeRanks(ctx, "the matrix", types, ExactTitleName, 10)
	if err != nil || len(hits) != 1 || hits[0].Key != matrix {
		t.Fatalf("exact name returned %v, error %v", hits, err)
	}
	put(core.Title{Key: alphabet, Type: core.TypeMovie, Title: "Primer"})
	counts, err := c.storedPostingFrequencies(ctx, []string{"w:a", "w:p"})
	if err != nil || counts["w:a"] != 0 || counts["w:p"] != 1 {
		t.Fatalf("posting frequencies after rename = %v, error %v", counts, err)
	}
}

func TestStoredSearchUsesFrequencyOnlyWhenTheScopeAdmitsEveryPosting(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	first, second := core.MovieKey(12310), core.MovieKey(12311)
	released := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := c.upsertMany(ctx, []core.Title{
		{Key: first, Title: "Alpha", Type: core.TypeMovie, Released: released},
		{Key: second, Title: "Project Alpha", Type: core.TypeMovie, Released: released},
		{Key: core.MovieKey(12312), Title: "Zeta", Type: core.TypeMovie, Released: released},
	}, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	types := []core.MediaType{core.TypeMovie}
	parsed := parseSearchQuery("alpha")
	arms, err := c.storedPostingArms(ctx, parsed, types, false, false)
	if err != nil {
		t.Fatal(err)
	}
	countArms := consolidateSingleTermPostings(parsed, arms)
	scope := []core.Filter{{Type: core.TypeMovie}}
	var count core.CanonicalSearchPage
	frequency, err := c.readStoredFrequencyTotal(ctx, countArms, nil, scope, &count)
	if err != nil || frequency.coverage != "v:alpha" || count.Total != 2 || count.ExactTitlePrefix != 1 {
		t.Fatalf("unrestricted scope: frequency = %+v, count = %+v, error = %v", frequency, count, err)
	}
	scope[0].ExcludeKeys = []core.RatingKey{first}
	frequency, err = c.readStoredFrequencyTotal(ctx, countArms, nil, scope, &count)
	if err != nil || frequency.coverage != "" {
		t.Fatalf("restricted scope should count admitted postings: frequency = %+v, error = %v", frequency, err)
	}
	page, _, err := c.StoredRootSearchPage(core.WithSearchLocalOnly(ctx), "alpha", types, scope, core.SearchPageOrder{}, 0, 10, nil, nil, nil, nil)
	if err != nil || page.Total != 1 || len(page.Items) != 1 || page.Items[0].Key != second {
		t.Fatalf("restricted page = %+v, error = %v", page, err)
	}
}

func TestStoredFrequencyAppliesAliasAndReleaseTransitions(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c.SetNow(func() time.Time { return now })
	released, future, undated := core.MovieKey(12320), core.MovieKey(12321), core.MovieKey(12322)
	if err := c.upsertMany(ctx, []core.Title{
		{Key: released, Title: "Orchid", Type: core.TypeMovie, Released: now.Add(-time.Hour)},
		{Key: future, Title: "Orchid", Type: core.TypeMovie, Released: now.Add(time.Hour)},
		{Key: undated, Title: "Orchid", Type: core.TypeMovie},
	}, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	types := []core.MediaType{core.TypeMovie}
	query := parseSearchQuery("orchid")
	arms, err := c.storedPostingArms(ctx, query, types, false, false)
	if err != nil {
		t.Fatal(err)
	}
	arms = consolidateSingleTermPostings(query, arms)
	check := func(want int) {
		t.Helper()
		var page core.CanonicalSearchPage
		frequency, err := c.readStoredFrequencyTotal(ctx, arms, nil, []core.Filter{{Type: core.TypeMovie}}, &page)
		if err != nil || frequency.coverage == "" || page.Total != want || page.ExactTitlePrefix != want {
			t.Fatalf("frequency = %+v, page = %+v, error = %v; want %d admitted titles", frequency, page, err, want)
		}
	}
	check(1)
	c.SetNow(func() time.Time { return now.Add(2 * time.Hour) })
	check(2)
	if _, err := c.db.ExecContext(ctx, "INSERT INTO catalog_identity_alias(old_key,canonical_key) VALUES(?,?)", released, future); err != nil {
		t.Fatal(err)
	}
	check(1)
}

func TestStoredPostingsCompactFootprintAndDistinctSpellings(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	released := c.now().Add(-24 * time.Hour)
	triple := core.MovieKey(12400)
	peer := core.MovieKey(12401)
	if err := c.upsertMany(ctx, []core.Title{
		{
			Key:           triple,
			Type:          core.TypeMovie,
			Title:         "The Big Bang Theory",
			OriginalTitle: "Big Bang Chronicles",
			EnglishTitle:  "The Big Bang International",
			Released:      released,
		},
		{
			Key:      peer,
			Type:     core.TypeMovie,
			Title:    "Bang",
			Released: released,
		},
	}, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	var postings, longPrefixes int
	if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*), COUNT(CASE WHEN substr(gram,1,2) IN ('w:','h:') AND length(gram)>5 THEN 1 END) FROM catalog_search_postings WHERE key=?`, triple).Scan(&postings, &longPrefixes); err != nil {
		t.Fatal(err)
	}
	if postings == 0 || postings > 40 || longPrefixes != 0 {
		t.Fatalf("3-name movie postings = %d (long prefixes = %d), want compact set <= 40 with zero >3-char edge prefixes", postings, longPrefixes)
	}
	var badSpellings int
	if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_search_spellings s WHERE NOT EXISTS (SELECT 1 FROM catalog_search_frequency f WHERE f.gram='v:'||s.word)`).Scan(&badSpellings); err != nil {
		t.Fatal(err)
	}
	if badSpellings != 0 {
		t.Fatalf("spellings contain %d non-vocabulary entries", badSpellings)
	}
	// A word that leaves the vocabulary takes its spellings with it.
	if err := c.upsertMany(ctx, []core.Title{{
		Key:           triple,
		Type:          core.TypeMovie,
		Title:         "The Big Bang Theory",
		OriginalTitle: "Big Bang Saga",
		EnglishTitle:  "The Big Bang International",
		Released:      released,
	}}, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	var gone, kept int
	if err := c.db.QueryRowContext(ctx, `SELECT COUNT(CASE WHEN word='chronicles' THEN 1 END), COUNT(CASE WHEN word='international' THEN 1 END) FROM catalog_search_spellings`).Scan(&gone, &kept); err != nil {
		t.Fatal(err)
	}
	if gone != 0 || kept == 0 {
		t.Fatalf("spellings of a removed word = %d, of a kept word = %d; want 0 and some", gone, kept)
	}
}

func TestStoredPostingsSkipWithinRankPopularityUpdatesAndCrossRanks(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	released := c.now().Add(-24 * time.Hour)
	first, second := core.MovieKey(12501), core.MovieKey(12502)
	if quantizeSearchImpactRank(10, 100) != quantizeSearchImpactRank(10.3, 100) || quantizeSearchImpactRank(10, 100) != quantizeSearchImpactRank(12, 100) {
		t.Fatal("expected popularity 10, 10.3 and 12 at 100 votes to share a stored rank")
	}
	if err := c.upsertMany(ctx, []core.Title{
		{Key: first, Type: core.TypeMovie, Title: "Supernova", Released: released, Popularity: 10, VoteCount: 100},
		{Key: second, Type: core.TypeMovie, Title: "Supernova", Released: released, Popularity: 12, VoteCount: 100},
	}, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	// Count every posting row update with a row-level trigger on both engines.
	tallySQL := `
		CREATE TEMP TABLE posting_write_tally(updates INTEGER NOT NULL);
		INSERT INTO posting_write_tally(updates) VALUES (0);
		CREATE TEMP TRIGGER tally_posting_updates AFTER UPDATE ON catalog_search_postings BEGIN
			UPDATE posting_write_tally SET updates = updates + 1;
		END;
	`
	if store.DialectOf(c.db) == store.Postgres {
		// PostgreSQL temp tables are per session and the pool spans sessions,
		// so the tally is a regular table in the test database.
		tallySQL = `
		CREATE TABLE posting_write_tally(updates INTEGER NOT NULL);
		INSERT INTO posting_write_tally(updates) VALUES (0);
		CREATE FUNCTION tally_posting_update() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			UPDATE posting_write_tally SET updates = updates + 1;
			RETURN NULL;
		END;
		$$;
		CREATE TRIGGER tally_posting_updates AFTER UPDATE ON catalog_search_postings
			FOR EACH ROW EXECUTE FUNCTION tally_posting_update();
	`
	}
	if _, err := c.db.ExecContext(ctx, tallySQL); err != nil {
		t.Fatal(err)
	}
	// A daily popularity update within the stored rank performs zero
	// posting writes. Titles of one rank are in key order.
	if _, err := c.db.ExecContext(ctx, `UPDATE catalog_titles SET popularity=10.3 WHERE key=?`, first); err != nil {
		t.Fatal(err)
	}
	var updates int
	if err := c.db.QueryRowContext(ctx, `SELECT updates FROM posting_write_tally`).Scan(&updates); err != nil {
		t.Fatal(err)
	}
	if updates != 0 {
		t.Fatalf("within-rank popularity update rewrote %d posting rows, want 0", updates)
	}
	types := []core.MediaType{core.TypeMovie}
	scope := []core.Filter{{Type: core.TypeMovie}}
	page, _, err := c.StoredRootSearchPage(core.WithSearchLocalOnly(ctx), "supernova", types, scope, core.SearchPageOrder{}, 0, 10, nil, nil, nil, nil)
	if err != nil || len(page.Items) != 2 || page.Items[0].Key != first || page.Items[1].Key != second {
		t.Fatalf("key order within one rank = %+v, error = %v", page, err)
	}
	// Crossing a rank (and a band) updates the stored rank and band.
	if _, err := c.db.ExecContext(ctx, `UPDATE catalog_titles SET vote_count=50000, popularity=250 WHERE key=?`, second); err != nil {
		t.Fatal(err)
	}
	var band, rank int64
	if err := c.db.QueryRowContext(ctx, `SELECT band,impact FROM catalog_search_postings WHERE key=? AND gram='v:supernova'`, second).Scan(&band, &rank); err != nil {
		t.Fatal(err)
	}
	if band != quantizeSearchImpactBand(250, 50000) || rank != quantizeSearchImpactRank(250, 50000) {
		t.Fatalf("band, rank after crossing = %d, %d, want %d, %d", band, rank, quantizeSearchImpactBand(250, 50000), quantizeSearchImpactRank(250, 50000))
	}
}

func TestStoredSearchBTreePrefixAndRestrictedBigBangAdmission(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	released := c.now().Add(-72 * time.Hour)
	interstellar := core.MovieKey(12600)
	pgMovie := core.MovieKey(12601)
	rMovie := core.MovieKey(12602)
	show := core.ShowKey(12610)
	season := core.SeasonKey(12610, 1)
	episode := core.EpisodeKey(12610, 1, 1)
	if err := c.upsertMany(ctx, []core.Title{
		{Key: interstellar, Type: core.TypeMovie, Title: "Interstellar", ContentRating: "PG-13", Released: released, Popularity: 80, VoteCount: 20000},
		{Key: pgMovie, Type: core.TypeMovie, Title: "Big Bang Adventure", ContentRating: "PG", Released: released, Popularity: 30, VoteCount: 500},
		{Key: rMovie, Type: core.TypeMovie, Title: "Big Bang Noir", ContentRating: "R", Released: released, Popularity: 90, VoteCount: 5000},
		{Key: show, Type: core.TypeShow, Title: "The Big Bang Theory", ContentRating: "TV-PG", Released: released, Popularity: 120, VoteCount: 15000},
		{Key: season, ShowKey: show, Type: core.TypeSeason, Title: "Big Bang Season 1", Season: 1, ChildCount: 1, ContentRating: "TV-PG", Released: released},
		{Key: episode, ShowKey: show, Type: core.TypeEpisode, Title: "The Big Bang Hypothesis", Season: 1, Episode: 1, ContentRating: "TV-PG", Released: released},
	}, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}

	movieTypes := []core.MediaType{core.TypeMovie}
	prefixPage, _, err := c.StoredRootSearchPage(core.WithSearchLocalOnly(ctx), "interstel", movieTypes, []core.Filter{{Type: core.TypeMovie}}, core.SearchPageOrder{}, 0, 10, nil, nil, nil, nil)
	if err != nil || prefixPage.Total != 1 || len(prefixPage.Items) != 1 || prefixPage.Items[0].Key != interstellar {
		t.Fatalf("4+ rune B-tree prefix page = %+v, error = %v", prefixPage, err)
	}

	viewerCtx := core.WithSearchLocalOnly(core.WithCatalogViewer(ctx, &core.User{ID: 7, MaxContentRating: "PG-13"}))
	types := []core.MediaType{core.TypeMovie, core.TypeShow, core.TypeSeason, core.TypeEpisode}
	filters := []core.Filter{
		{Type: core.TypeMovie, MaxContentRating: "PG-13", ExcludeGenres: []string{"Horror"}},
		{Type: core.TypeShow, MaxContentRating: "PG-13", ExcludeGenres: []string{"Horror"}},
		{Type: core.TypeSeason, MaxContentRating: "PG-13", ExcludeGenres: []string{"Horror"}},
		{Type: core.TypeEpisode, MaxContentRating: "PG-13", ExcludeGenres: []string{"Horror"}, SearchRegularEpisodes: true},
	}
	page, _, err := c.StoredRootSearchPage(viewerCtx, "big bang", types, filters, core.SearchPageOrder{}, 0, 10, nil, nil, nil, nil)
	if err != nil || page.Total != 4 || len(page.Items) != 4 {
		t.Fatalf("restricted 'big bang' page = %+v, error = %v; want 4 admitted items (movie, show, season, episode)", page, err)
	}
	for _, item := range page.Items {
		if item.Key == rMovie {
			t.Fatalf("restricted viewer admitted R-rated movie %v", rMovie)
		}
	}
}

// Posting lists longer than one complete read are walked in their stored
// impact order. The page still holds the most popular matches and the
// total stays exact.
func TestStoredSearchWalksLongPostingListsInImpactOrder(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	released := c.now().Add(-72 * time.Hour)
	var titles []core.Title
	var popular []core.RatingKey
	// Every list and range is longer than a complete read: v:star,
	// v:starlight..v:stardust and n:star.. are all walked.
	for i := range 3*storedPostingCompleteRead + 3 {
		key := core.MovieKey(int64(20000 + i))
		name := [...]string{"Star Over", "Starlight", "Stardust"}[i%3]
		title := core.Title{Key: key, Type: core.TypeMovie, Title: fmt.Sprintf("%s %d", name, i), Released: released, Popularity: 0.5, VoteCount: 1}
		if i%97 == 3 {
			title.Popularity, title.VoteCount = 300+float64(i), 40000
			popular = append(popular, key)
		}
		titles = append(titles, title)
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	// Stored rank first, then key (renderRankedPostingRanks).
	rank := map[core.RatingKey]int64{}
	for _, title := range titles {
		rank[title.Key] = quantizeSearchImpactRank(title.Popularity, title.VoteCount)
	}
	slices.SortStableFunc(popular, func(a, b core.RatingKey) int {
		if rank[a] != rank[b] {
			return cmp.Compare(rank[b], rank[a])
		}
		return cmp.Compare(a, b)
	})
	movies := []core.MediaType{core.TypeMovie}
	page, _, err := c.StoredRootSearchPage(core.WithSearchLocalOnly(ctx), "star", movies, []core.Filter{{Type: core.TypeMovie}}, core.SearchPageOrder{}, 0, len(popular), nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != len(titles) {
		t.Fatalf("total = %d, want %d", page.Total, len(titles))
	}
	var got []core.RatingKey
	for _, item := range page.Items {
		got = append(got, item.Key)
	}
	if !slices.Equal(got, popular) {
		t.Fatalf("page = %v, want the popular matches %v in order", got, popular)
	}
}

// A page is exact against the stored rank. A title whose name starts with the
// word ranks above every title that only contains it, whatever its rank. The
// best of the titles that contain the word reaches page 1 from behind more
// than a window of titles in its popularity band with lower keys, and titles
// of one rank follow in key order.
func TestStoredSearchRanksBetterTierFromLowerRankBeyondWindow(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	released := c.now().Add(-72 * time.Hour)
	var titles []core.Title
	for i := range 3*storedPostingCompleteRead + 3 {
		titles = append(titles, core.Title{Key: core.MovieKey(int64(30000 + i)), Type: core.TypeMovie,
			Title: fmt.Sprintf("Over Star %d", i), Released: released, Popularity: 19.5, VoteCount: 40000})
	}
	best := core.MovieKey(39998)
	titles = append(titles, core.Title{Key: best, Type: core.TypeMovie, Title: "Over Star Best", Released: released, Popularity: 273, VoteCount: 40000})
	unknown := core.MovieKey(39999)
	titles = append(titles, core.Title{Key: unknown, Type: core.TypeMovie, Title: "Star Gazer", Released: released})
	// The best title shares the others' band (the previous ranking's
	// order) with a higher stored rank.
	if quantizeSearchImpactBand(19.5, 40000) != 9 || quantizeSearchImpactBand(273, 40000) != 9 ||
		quantizeSearchImpactRank(19.5, 40000) != 90 || quantizeSearchImpactRank(273, 40000) != 99 {
		t.Fatal("fixture popularity does not give bands 9/9 and ranks 90/99")
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	if !c.storedRankReady(ctx) {
		t.Fatal("a new catalogue ranks by stored rank")
	}
	movies := []core.MediaType{core.TypeMovie}
	page, _, err := c.StoredRootSearchPage(core.WithSearchLocalOnly(ctx), "star", movies, []core.Filter{{Type: core.TypeMovie}}, core.SearchPageOrder{}, 0, 4, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != len(titles) {
		t.Fatalf("total = %d, want %d", page.Total, len(titles))
	}
	var got []core.RatingKey
	for _, item := range page.Items {
		got = append(got, item.Key)
	}
	want := []core.RatingKey{unknown, best, core.MovieKey(30000), core.MovieKey(30001)}
	if !slices.Equal(got, want) {
		t.Fatalf("page = %v, want %v", got, want)
	}
}

// Writers only queue what they add to the shared counters. With the fold in their
// commit, two of them locked the counters and the collections in opposite order.
func TestPostgresWritersDoNotFoldTheSearchCounters(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.Postgres {
		t.Skip("PostgreSQL only")
	}
	folds := func() (n int) {
		if err := c.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM pg_trigger WHERE tgrelid=to_regclass('catalog_search_frequency_fold') AND NOT tgisinternal`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// As a server from before the rank has it after beta 9 or 10.
	if _, err := c.db.ExecContext(t.Context(), postgresStoredPostingFunctions()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.ExecContext(t.Context(), `DELETE FROM schema_migrations WHERE component=?`, storedSearchFoldComponent); err != nil || folds() != 1 {
		t.Fatalf("%d triggers fold in the writer before, %v", folds(), err)
	}
	if err := store.Migrate(t.Context(), c.db); err != nil || folds() != 0 {
		t.Fatalf("%d triggers fold in the writer, %v", folds(), err)
	}
}
