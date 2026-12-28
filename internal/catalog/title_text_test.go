package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// textTMDB answers film and show details with a Polish translation for even
// ids and none for odd ones, and season 1 of any show in the asked language.
func textTMDB(t *testing.T) (*tmdb.Client, *atomic.Int64) {
	t.Helper()
	var requests atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/genre/") { // genre_text_test.go
			fmt.Fprint(w, `{"genres":[]}`)
			return
		}
		requests.Add(1)
		var id int64
		season := strings.Contains(r.URL.Path, "/season/")
		switch {
		case season:
			if r.URL.Query().Get("language") != "pl-PL" {
				t.Errorf("season asked in %q", r.URL.Query().Get("language"))
			}
			fmt.Fprint(w, `{"name":"Sezon 1","season_number":1,"overview":"Pierwszy sezon.","episodes":[
				{"name":"Początek","overview":"Zaczyna się.","season_number":1,"episode_number":1},
				{"name":"Odcinek 2","overview":"","season_number":1,"episode_number":2}]}`)
			return
		case strings.HasPrefix(r.URL.Path, "/movie/"):
			fmt.Sscanf(r.URL.Path, "/movie/%d", &id)
		default:
			fmt.Sscanf(r.URL.Path, "/tv/%d", &id)
		}
		if id == 404 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if id >= 7000 {
			fmt.Fprint(w, "<html>not for this title</html>")
			return
		}
		translations := []any{}
		if id%2 == 0 {
			translations = append(translations, map[string]any{"iso_639_1": "pl", "iso_3166_1": "PL", "data": map[string]string{
				"title": fmt.Sprintf("Zażółć %d", id), "overview": "Opis po polsku.", "tagline": "Hasło."}})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "title": fmt.Sprintf("Film %d", id), "name": fmt.Sprintf("Show %d", id),
			"overview": "In English.", "release_date": "2001-01-01", "translations": map[string]any{"translations": translations}})
	}))
	t.Cleanup(srv.Close)
	client := tmdb.New("key", slog.New(slog.NewTextHandler(io.Discard, nil)), tmdb.WithBaseURL(srv.URL), tmdb.WithCacheTTL(0))
	t.Cleanup(client.Close)
	return client, &requests
}

func textCatalog(t *testing.T, languages ...string) (*Catalog, *atomic.Int64) {
	t.Helper()
	client, requests := textTMDB(t)
	c, err := New(store.OpenTest(t), client, config.Catalog{Language: "en-GB", Region: "GB"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	c.titleText.gap = time.Microsecond
	c.SetViewerLanguages(func(context.Context) []string { return languages })
	return c, requests
}

func seedTextMovies(t *testing.T, c *Catalog, ids ...int64) {
	t.Helper()
	var titles []core.Title
	for n, id := range ids {
		titles = append(titles, core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, IDs: core.IDs{TMDB: id}, Title: fmt.Sprintf("Film %d", id),
			SortTitle: fmt.Sprintf("film %d", id), Summary: "In English.", Year: 2001, Released: time.Unix(1e9, 0), Popularity: float64(1000 - n)})
	}
	items := make([]upsertItem, len(titles))
	for i := range titles {
		items[i] = upsertItem{t: titles[i], o: upsertOpts{browsable: true}}
	}
	if err := c.upsertItems(context.Background(), items); err != nil {
		t.Fatal(err)
	}
}

func textRows(t *testing.T, c *Catalog) int {
	t.Helper()
	var n int
	if err := c.db.QueryRow(`SELECT COUNT(*) FROM title_text`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestTranslatedTextPrefersTheViewersCountry(t *testing.T) {
	entry := func(language, country, title, overview string) tmdb.Translation {
		tr := tmdb.Translation{Language: language, Country: country}
		tr.Data.Title, tr.Data.Overview = title, overview
		return tr
	}
	got := translatedText(&tmdb.Translations{Translations: []tmdb.Translation{
		entry("en", "US", "City", "x"), entry("pt", "PT", "Cidade", "De Portugal"), entry("pt", "BR", "A Cidade", ""),
	}}, "pt-BR")
	if got.Title != "A Cidade" || got.Summary != "De Portugal" {
		t.Fatalf("%+v", got)
	}
	if got := translatedText(&tmdb.Translations{}, "pl-PL"); got.Title != "" || got.Language != "pl-PL" {
		t.Fatalf("%+v", got)
	}
}

func TestNumberedNamesNeverHideARealName(t *testing.T) {
	for _, c := range []struct{ stored, translated, want string }{
		{"Pilot", "Odcinek 1", "Pilot"},
		{"Episode 1", "Odcinek 1", "Odcinek 1"},
		{"Season 1", "Sezon 1", "Sezon 1"},
		{"Book One: Water", "Sezon 1", "Book One: Water"},
		{"Pilot", "第 1 話", "Pilot"},
		{"Pilot", "Początek", "Początek"},
		{"Pilot", "", "Pilot"},
		{"", "Odcinek 1", "Odcinek 1"},
		{"Ozymandias", "Ulica Sezamkowa 5", "Ulica Sezamkowa 5"},
	} {
		if got := translatedPart(c.stored, c.translated); got != c.want {
			t.Errorf("%q + %q = %q, want %q", c.stored, c.translated, got, c.want)
		}
	}
}

func TestSyncedTitlesBringTheirTranslations(t *testing.T) {
	ctx := context.Background()
	c, requests := textCatalog(t, "pl-PL")
	for _, id := range []int64{2, 3} {
		title, err := c.fetchSummary(ctx, false, id)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.upsertItems(ctx, []upsertItem{{t: title, o: upsertOpts{browsable: true}}}); err != nil {
			t.Fatal(err)
		}
	}
	before := requests.Load()
	stored := []core.Title{{Key: core.MovieKey(2), Type: core.TypeMovie, Title: "Film 2", OriginalTitle: "Film 2", Summary: "In English."},
		{Key: core.MovieKey(3), Type: core.TypeMovie, Title: "Film 3", SortTitle: "film 3", Summary: "In English."}}
	got := c.LocalizeTitles(ctx, "pl-PL", stored)
	if got[0].Title != "Zażółć 2" || got[0].Summary != "Opis po polsku." || got[0].Tagline != "Hasło." ||
		got[0].SortTitle != "Film 2" || got[0].OriginalTitle != "Film 2" {
		t.Fatalf("%+v", got[0])
	}
	if got[1].Title != "Film 3" || got[1].Summary != "In English." {
		t.Fatalf("no translation must keep the server's text: %+v", got[1])
	}
	if stored[0].Title != "Film 2" {
		t.Fatal("the caller's titles were changed")
	}
	// The sync left no row for the film without a translation: the queue asks.
	if len(c.titleText.queue) != 1 || requests.Load() != before {
		t.Fatal("only the untranslated film is queued", len(c.titleText.queue))
	}
	if same := c.LocalizeTitles(ctx, "", stored); &same[0] != &stored[0] {
		t.Fatal("a viewer on the server's language should cost nothing")
	}
}

func titleTextOf(t *testing.T, c *Catalog, key core.RatingKey) (title string, found bool) {
	t.Helper()
	rows, err := c.titleTexts(context.Background(), "pl-PL", []core.RatingKey{key})
	if err != nil {
		t.Fatal(err)
	}
	text, found := rows[key]
	return text.Title, found
}

// A sync touches every title. It stores text for those somebody can browse
// and for rows that exist, and never a row that only says "no translation".
func TestSyncStoresTextOnlyForBrowsableTitles(t *testing.T) {
	ctx := context.Background()
	c, _ := textCatalog(t, "pl-PL")
	synced := func(id int64, browsable bool) {
		t.Helper()
		title, err := c.fetchSummary(ctx, false, id)
		if err != nil {
			t.Fatal(err)
		}
		if len(title.Texts) != 1 {
			t.Fatalf("film %d came with %d texts", id, len(title.Texts))
		}
		if err := c.upsertItems(ctx, []upsertItem{{t: title, o: upsertOpts{browsable: browsable}}}); err != nil {
			t.Fatal(err)
		}
	}
	synced(2, false)
	if n := textRows(t, c); n != 0 {
		t.Fatal("a title nobody can browse got a row", n)
	}
	synced(2, true)
	if name, ok := titleTextOf(t, c, core.MovieKey(2)); !ok || name != "Zażółć 2" {
		t.Fatalf("a browsable title: %q %v", name, ok)
	}

	// A row that exists is kept up to date, browsable or not.
	old := titleTextRow{core.MovieKey(4), core.TitleText{Language: "pl-PL", Title: "Stara nazwa"}}
	if err := c.storeTitleTexts(ctx, []titleTextRow{old}); err != nil {
		t.Fatal(err)
	}
	synced(4, false)
	if name, _ := titleTextOf(t, c, core.MovieKey(4)); name != "Zażółć 4" {
		t.Fatalf("the stored row was not updated: %q", name)
	}

	// No translation: nothing from the sync, a row from the fill.
	synced(3, true)
	if _, ok := titleTextOf(t, c, core.MovieKey(3)); ok || textRows(t, c) != 2 {
		t.Fatal("the sync stored a row without text", textRows(t, c))
	}
	if err := c.fetchTitleText(ctx, titleTextJob{key: core.MovieKey(3)}); err != nil {
		t.Fatal(err)
	}
	if name, ok := titleTextOf(t, c, core.MovieKey(3)); !ok || name != "" {
		t.Fatalf("the fill did not record the missing translation: %q %v", name, ok)
	}
	// The row is there now, so the sync refreshes it and the fill is not asked.
	synced(3, true)
	if keys, err := c.missingTitleTexts(ctx, "pl-PL", 10); err != nil || len(keys) != 0 {
		t.Fatal(keys, err)
	}
}

func TestNoViewerLanguageStoresNothing(t *testing.T) {
	ctx := context.Background()
	c, requests := textCatalog(t)
	title, err := c.fetchSummary(ctx, false, 2)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.upsertItems(ctx, []upsertItem{{t: title, o: upsertOpts{browsable: true}}}); err != nil {
		t.Fatal(err)
	}
	before := requests.Load()
	if n, err := c.backfillTitleTexts(ctx); n != 0 || err != nil || textRows(t, c) != 0 || requests.Load() != before {
		t.Fatal(n, err, textRows(t, c))
	}
}

func TestOwnerEditedTextWins(t *testing.T) {
	ctx := context.Background()
	c, _ := textCatalog(t, "pl-PL")
	seedTextMovies(t, c, 2)
	if err := c.fetchTitleText(ctx, titleTextJob{key: core.MovieKey(2)}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.Exec(`INSERT INTO catalog_title_overrides(key,field,source_value,value) VALUES(?,?,?,?)`, int64(core.MovieKey(2)), "title", "[]", "[]"); err != nil {
		t.Fatal(err)
	}
	got := c.LocalizeTitles(ctx, "pl-PL", []core.Title{{Key: core.MovieKey(2), Type: core.TypeMovie, Title: "The owner's name"}})
	if got[0].Title != "The owner's name" || got[0].Summary != "Opis po polsku." {
		t.Fatalf("%+v", got[0])
	}
}

func TestBackfillIsBoundedAndFinishes(t *testing.T) {
	ctx := context.Background()
	c, requests := textCatalog(t, "pl-PL")
	seedTextMovies(t, c, 2, 3, 404)
	keys, err := c.missingTitleTexts(ctx, "pl-PL", 2)
	if err != nil || len(keys) != 2 || keys[0] != core.MovieKey(2) {
		t.Fatal(keys, err)
	}
	if n, err := c.backfillTitleTexts(ctx); n != 3 || err != nil {
		t.Fatal(n, err)
	}
	if requests.Load() != 3 {
		t.Fatal("one request a title", requests.Load())
	}
	// Untranslated and unknown titles are remembered, so nothing is left.
	if n, err := c.backfillTitleTexts(ctx); n != 0 || err != nil || requests.Load() != 3 {
		t.Fatal(n, err, requests.Load())
	}
}

func TestShownTitlesQueueOnceAndTheQueueIsBounded(t *testing.T) {
	ctx := context.Background()
	c, _ := textCatalog(t, "pl-PL")
	var titles []core.Title
	for id := int64(1); id <= titleTextQueue+50; id++ {
		titles = append(titles, core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, Title: "Film"})
	}
	c.LocalizeTitles(ctx, "pl-PL", titles[:10])
	c.LocalizeTitles(ctx, "pl-PL", titles[:10])
	if got := len(c.titleText.queue); got != 10 {
		t.Fatal("queued twice", got)
	}
	c.LocalizeTitles(ctx, "pl-PL", titles)
	if got := len(c.titleText.queue); got != titleTextQueue {
		t.Fatal(got)
	}
}

func TestEpisodesArriveASeasonAtATime(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	c, requests := textCatalog(t, "pl-PL")
	episodes := []core.Title{
		{Key: core.EpisodeKey(20, 1, 1), Type: core.TypeEpisode, ShowKey: core.ShowKey(20), Title: "Pilot", ShowTitle: "Show 20", SeasonTitle: "Season 1", Season: 1, Episode: 1},
		{Key: core.EpisodeKey(20, 1, 2), Type: core.TypeEpisode, ShowKey: core.ShowKey(20), Title: "Second", Summary: "In English.", ShowTitle: "Show 20", SeasonTitle: "Season 1", Season: 1, Episode: 2},
	}
	if got := c.LocalizeTitles(ctx, "pl-PL", episodes); got[0].Title != "Pilot" {
		t.Fatal("the first view waits for nothing", got[0].Title)
	}
	if got := len(c.titleText.queue); got != 2 {
		t.Fatal("want the show and one season", got)
	}
	// Each job that stores text tells the cluster: the test listens there
	// instead of watching the clock.
	hub := clusterbus.NewHub()
	c.SetTitleTextBus(hub.Node("worker"))
	defer c.SetTitleTextBus(nil)
	stored := make(chan struct{}, 2)
	defer hub.Node("listener").Subscribe("invalidate:title_text", func([]byte) { stored <- struct{}{} })()
	go c.RunTitleTexts(ctx)
	for _, job := range []string{"the show", "the season with its episodes"} {
		select {
		case <-stored:
		case <-ctx.Done():
			t.Fatal("no text stored for", job)
		}
	}
	if got := textRows(t, c); got != 4 {
		t.Fatal("rows after both jobs:", got)
	}
	got := c.LocalizeTitles(ctx, "pl-PL", episodes)
	if got[0].Title != "Początek" || got[0].Summary != "Zaczyna się." || got[0].ShowTitle != "Zażółć 20" || got[0].SeasonTitle != "Sezon 1" {
		t.Fatalf("%+v", got[0])
	}
	if got[1].Title != "Second" || got[1].Summary != "In English." {
		t.Fatalf("a generated name replaced a real one: %+v", got[1])
	}
	if requests.Load() != 2 {
		t.Fatal(requests.Load())
	}
}

func TestLocalizingAPageIsOneStatement(t *testing.T) {
	ctx := context.Background()
	c, _ := textCatalog(t, "pl-PL")
	var titles []core.Title
	for id := int64(1); id <= 100; id++ {
		titles = append(titles, core.Title{Key: core.EpisodeKey(id, 1, 1), Type: core.TypeEpisode, ShowKey: core.ShowKey(id)})
	}
	ctx, stats := store.WithQueryStats(ctx)
	c.LocalizeTitles(ctx, "pl-PL", titles)
	if n := stats.Queries(); n != 1 {
		t.Fatal("statements for one page:", n)
	}
}

// namesRead reports whether a read of the translated names runs, and lets
// the next one start at once.
func namesRead(c *Catalog) <-chan struct{} {
	s := &c.titleText.names
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next = time.Time{}
	return s.reading
}

// Both searches find a film by its Polish name, read from title_text, for
// the viewer who reads Polish and nobody else. The alternative titles, which
// the resolver and the Usenet search also read, stay as they were.
func TestSearchFindsAFilmByItsTranslatedTitle(t *testing.T) {
	ctx := context.Background()
	languages := []string{"pl-PL", "de-DE"}
	reads := "pl-PL"
	c, _ := textCatalog(t)
	c.SetViewerLanguages(func(context.Context) []string { return languages })
	c.SetViewerLanguage(func(context.Context) string { return reads })
	seedTextMovies(t, c, 20, 21)
	// What the sync stores of a title fetched while a viewer reads Polish.
	synced := core.Title{Key: core.MovieKey(22), Type: core.TypeMovie, IDs: core.IDs{TMDB: 22}, Title: "Film 22", Released: time.Unix(1e9, 0)}
	polish := tmdb.Translation{Language: "pl", Country: "PL"}
	polish.Data.Title = "Zażółć 22"
	c.applyTranslatedNames(&synced, &tmdb.Translations{Translations: []tmdb.Translation{polish}}, nil)
	if len(synced.AlternativeTitles) != 0 {
		t.Fatalf("a viewer's language named alternative titles: %v", synced.AlternativeTitles)
	}
	if err := c.upsertItems(ctx, []upsertItem{{t: synced, o: upsertOpts{browsable: true}}}); err != nil {
		t.Fatal(err)
	}
	if err := c.fetchTitleText(ctx, titleTextJob{key: core.MovieKey(20)}); err != nil {
		t.Fatal(err)
	}
	var alternatives int
	if err := c.db.QueryRow(`SELECT COUNT(*) FROM catalog_alt_titles`).Scan(&alternatives); err != nil || alternatives != 0 {
		t.Fatalf("a viewer's language added %d alternative titles (%v)", alternatives, err)
	}
	if err := c.PrepareSearch(ctx); err != nil {
		t.Fatal(err)
	}
	stored := func(query string) []core.Title {
		return c.translatedSearchRoots(ctx, parseSearchQuery(query), true, true, 10)
	}
	for _, query := range []string{"Zażółć 20", "zazolc 20"} {
		if got := searchTitles(t, c, ctx, query); len(got) == 0 || got[0] != "Film 20" {
			t.Errorf("%q found %v", query, got)
		}
		// The stored search takes them as live rows.
		roots := stored(query)
		if len(roots) == 0 || roots[0].Title != "Film 20" {
			t.Errorf("stored search of %q: %d found", query, len(roots))
		} else if typed := query == "Zażółć 20"; typed != (roots[0].SearchExactName != "") {
			t.Errorf("stored search of %q: exact name %q", query, roots[0].SearchExactName)
		}
	}
	if got := searchTitles(t, c, ctx, "Film 20"); len(got) == 0 || got[0] != "Film 20" {
		t.Errorf("the stored title stopped matching: %v", got)
	}
	if roots := stored("Zażółć 22"); len(roots) != 1 || roots[0].Title != "Film 22" {
		t.Errorf("a synced title: %d found", len(roots))
	}
	// A viewer who reads German, or the server's language, is not shown a
	// film for a Polish name they cannot see.
	for _, reads = range []string{"de-DE", ""} {
		if got := searchTitles(t, c, ctx, "Zażółć 20"); len(got) != 0 {
			t.Errorf("a viewer who reads %q found %v by the Polish name", reads, got)
		}
		if roots := stored("Zażółć 20"); len(roots) != 0 {
			t.Errorf("the stored search of a viewer who reads %q found %d by the Polish name", reads, len(roots))
		}
	}
	reads = "pl-PL"
	// Nobody reads Polish any more: the names go with the next read.
	languages = []string{"de-DE"}
	c.awaitTranslatedNames(ctx)
	if roots := stored("Zażółć 20"); len(roots) != 0 {
		t.Errorf("a language nobody reads still matches: %d found", len(roots))
	}
}

// A search never reads the names itself: it answers from the index it has
// and a read in the background brings the next, also when the request that
// started it is already over. Only a new name of a film or show starts one.
func TestSearchNeverWaitsForTranslatedNames(t *testing.T) {
	ctx := context.Background()
	c, _ := textCatalog(t, "pl-PL")
	c.SetViewerLanguage(func(context.Context) string { return "pl-PL" })
	seedTextMovies(t, c, 20, 22)
	find := func(ctx context.Context, query string) int {
		return len(c.translatedSearchRoots(ctx, parseSearchQuery(query), true, true, 10))
	}
	// The first search has no index: it finds nothing and starts the read.
	if n := find(ctx, "Zażółć 20"); n != 0 || namesRead(c) == nil {
		t.Fatalf("the first search found %d, read running: %v", n, namesRead(c) != nil)
	}
	c.awaitTranslatedNames(ctx)
	namesRead(c)
	if err := c.fetchTitleText(ctx, titleTextJob{key: core.MovieKey(20)}); err != nil {
		t.Fatal(err)
	}
	// A request that is given up asks next. It gets the old answer, and
	// the read it started does not end with it.
	over, cancel := context.WithCancel(ctx)
	cancel()
	if n := find(over, "Zażółć 20"); n != 0 {
		t.Fatalf("a search read the names itself and found %d", n)
	}
	read := namesRead(c)
	if read == nil {
		t.Fatal("a new name started no read")
	}
	<-read
	if n := find(ctx, "Zażółć 20"); n != 1 {
		t.Fatalf("after the read the search finds %d", n)
	}

	// Text that is no film's or show's name starts no read: a description,
	// and the names of a season and its episodes.
	gen := c.TitleTextGeneration()
	described := core.Title{Key: core.MovieKey(20), Type: core.TypeMovie, IDs: core.IDs{TMDB: 20}, Title: "Film 20", Released: time.Unix(1e9, 0),
		Texts: []core.TitleText{{Language: "pl-PL", Title: "Zażółć 20", Summary: "Nowy opis.", Tagline: "Hasło."}}}
	if err := c.upsertItems(ctx, []upsertItem{{t: described, o: upsertOpts{browsable: true}}}); err != nil {
		t.Fatal(err)
	}
	if err := c.fetchTitleText(ctx, titleTextJob{language: "pl-PL", key: core.SeasonKey(20, 1)}); err != nil {
		t.Fatal(err)
	}
	if c.TitleTextGeneration() == gen {
		t.Fatal("the new description changed no page")
	}
	if n := find(ctx, "Zażółć 20"); n != 1 || namesRead(c) != nil {
		t.Fatalf("a description or an episode started a read of the names (found %d)", n)
	}

	// Right after a read the next one waits, however many names change
	// meanwhile: a long fill does not keep one running.
	if err := c.fetchTitleText(ctx, titleTextJob{key: core.MovieKey(22)}); err != nil {
		t.Fatal(err)
	}
	c.titleText.names.mu.Lock()
	c.titleText.names.next = c.now().Add(time.Hour)
	c.titleText.names.mu.Unlock()
	find(ctx, "Zażółć 22")
	c.titleText.names.mu.Lock()
	running := c.titleText.names.reading != nil
	c.titleText.names.mu.Unlock()
	if running {
		t.Fatal("a read started during the pause after the last one")
	}

	// A read that fails leaves the search without translated titles; the
	// search itself answers.
	if read := namesRead(c); read != nil {
		<-read
	}
	if _, err := c.db.Exec(`ALTER TABLE title_text RENAME TO title_text_away`); err != nil {
		t.Fatal(err)
	}
	find(ctx, "Zażółć 22")
	if read := namesRead(c); read != nil {
		<-read
	}
	if n := find(ctx, "Zażółć 20"); n != 1 {
		t.Fatalf("a failed read lost the index: %d found", n)
	}
	if got := searchTitles(t, c, ctx, "Film 22"); len(got) == 0 || got[0] != "Film 22" {
		t.Fatalf("the search failed with the read: %v", got)
	}
	if _, err := c.db.Exec(`ALTER TABLE title_text_away RENAME TO title_text`); err != nil {
		t.Fatal(err)
	}
}

// How much memory the index of translated names takes a name.
func TestTranslatedNameIndexSize(t *testing.T) {
	const names = 200_000
	syllables := []string{"za", "żół", "ć", "gę", "ślą", "ja", "źń", "mi", "ko", "ra", "ne", "ti", "so", "lu", "pa", "wy", "dro", "bie", "czy", "szo"}
	word := func(n int) string {
		var b strings.Builder
		for range 2 + n%3 {
			b.WriteString(syllables[n%len(syllables)])
			n = n/len(syllables) + 7
		}
		return b.String()
	}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	records := make([]*searchRecord, names)
	for i := range records {
		// Two to four words out of some 8,000, as titles have.
		name := word(i*31%8000) + " " + word(i*17%8000)
		for extra := range i % 3 {
			name += " " + word((i*13+extra*101)%8000)
		}
		records[i] = &searchRecord{key: int64(core.MovieKey(int64(i + 1))), pop: float64(i % 1000), votes: i % 5000, year: 1950 + i%75, names: []string{name}}
	}
	ix, err := buildTitleSnapshot(t.Context(), records, true)
	if err != nil {
		t.Fatal(err)
	}
	records = nil
	runtime.GC()
	runtime.ReadMemStats(&after)
	perName := float64(after.HeapAlloc-before.HeapAlloc) / names
	t.Logf("index of %d translated names: %.0f bytes a name kept", names, perName)
	if len(ix.keys) != names {
		t.Fatal(len(ix.keys))
	}
	runtime.KeepAlive(ix)
}

// refusingCatalog is a catalogue whose TMDB refuses the key until answers is
// set, and whose clock the test moves.
func refusingCatalog(t *testing.T) (c *Catalog, requests *atomic.Int64, answers *atomic.Bool, forward func(time.Duration)) {
	t.Helper()
	requests, answers = new(atomic.Int64), new(atomic.Bool)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if !answers.Load() {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var id int64
		fmt.Sscanf(r.URL.Path, "/movie/%d", &id)
		fmt.Fprintf(w, `{"id":%d,"title":"Film","release_date":"2001-01-01","translations":{"translations":[]}}`, id)
	}))
	t.Cleanup(srv.Close)
	client := tmdb.New("key", slog.New(slog.NewTextHandler(io.Discard, nil)), tmdb.WithBaseURL(srv.URL), tmdb.WithCacheTTL(0))
	t.Cleanup(client.Close)
	c, err := New(store.OpenTest(t), client, config.Catalog{Language: "en-GB", Region: "GB"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	c.titleText.gap = time.Microsecond
	c.SetViewerLanguages(func(context.Context) []string { return []string{"pl-PL"} })
	var mu sync.Mutex
	now := time.Now()
	c.clock.Store(func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	})
	return c, requests, answers, func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}
}

// A key TMDB refuses is tried again after a minute, then after twice as long
// each time, up to an hour, with one request a try.
func TestRefusedFillRestsLongerEachTime(t *testing.T) {
	ctx := context.Background()
	c, requests, answers, forward := refusingCatalog(t)
	seedTextMovies(t, c, 2, 4, 6)
	want := []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 32 * time.Minute, time.Hour, time.Hour}
	for try, rest := range want {
		if got := c.titleTextBackfillWait(ctx); got != rest {
			t.Fatalf("try %d rests %v, want %v", try+1, got, rest)
		}
		if got := requests.Load(); got != int64(try+1) {
			t.Fatalf("try %d made %d requests in all", try+1, got)
		}
		// Woken early, for a language somebody chose: it still rests.
		forward(rest / 2)
		if got := c.titleTextBackfillWait(ctx); got != rest-rest/2 || requests.Load() != int64(try+1) {
			t.Fatalf("woken halfway through try %d: waits %v after %d requests", try+1, got, requests.Load())
		}
		forward(rest - rest/2)
	}
	// TMDB answers again: the fill goes on, and the next failure starts small.
	answers.Store(true)
	if got := c.titleTextBackfillWait(ctx); got != 0 || textRows(t, c) != 3 {
		t.Fatalf("after the key was put right: waits %v with %d rows", got, textRows(t, c))
	}
	answers.Store(false)
	seedTextMovies(t, c, 8)
	if got := c.titleTextBackfillWait(ctx); got != time.Minute {
		t.Fatalf("the first failure after an answer rests %v", got)
	}
}

// While TMDB refuses, a page view queues nothing and the queue asks nothing.
func TestRefusedQueueWaitsInsteadOfAskingPerPageView(t *testing.T) {
	ctx := context.Background()
	c, requests, _, forward := refusingCatalog(t)
	page := []core.Title{{Key: core.MovieKey(2), Type: core.TypeMovie, Title: "Film 2"}, {Key: core.MovieKey(4), Type: core.TypeMovie, Title: "Film 4"}}
	c.LocalizeTitles(ctx, "pl-PL", page)
	if got := len(c.titleText.queue); got != 2 {
		t.Fatal("queued", got)
	}
	if wait := c.titleTextStep(ctx, <-c.titleText.queue); wait != time.Minute || requests.Load() != 1 {
		t.Fatalf("the refused job waits %v after %d requests", wait, requests.Load())
	}
	for range 5 {
		c.LocalizeTitles(ctx, "pl-PL", page)
	}
	if got := len(c.titleText.queue); got != 1 {
		t.Fatalf("page views during the rest left %d jobs queued, want the one from before", got)
	}
	forward(time.Minute)
	c.LocalizeTitles(ctx, "pl-PL", page)
	if got := len(c.titleText.queue); got != 2 {
		t.Fatalf("after the rest %d jobs are queued, want both", got)
	}
	if wait := c.titleTextStep(ctx, <-c.titleText.queue); wait != 2*time.Minute || requests.Load() != 2 {
		t.Fatalf("the second refusal waits %v after %d requests", wait, requests.Load())
	}
}

// Text the leader stores changes the generation of the other nodes, which
// drops the pages they cached, and their search reads the new name.
func TestStoredTextReachesTheOtherNodes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	leader, _ := textCatalog(t, "pl-PL")
	seedTextMovies(t, leader, 20)
	other, err := New(leader.db, nil, config.Catalog{Language: "en-GB", Region: "GB"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	other.SetViewerLanguages(func(context.Context) []string { return []string{"pl-PL"} })
	other.SetViewerLanguage(func(context.Context) string { return "pl-PL" })
	hub := clusterbus.NewHub()
	leader.SetTitleTextBus(hub.Node("leader"))
	defer leader.SetTitleTextBus(nil)
	other.SetTitleTextBus(hub.Node("other"))
	defer other.SetTitleTextBus(nil)
	find := func() int {
		return len(other.translatedSearchRoots(ctx, parseSearchQuery("Zażółć 20"), true, true, 10))
	}
	// The other node has searched before: it holds an index without the name.
	other.awaitTranslatedNames(ctx)
	namesRead(other)
	if n := find(); n != 0 {
		t.Fatal(n)
	}
	gen := other.TitleTextGeneration()
	if err := leader.fetchTitleText(ctx, titleTextJob{key: core.MovieKey(20)}); err != nil {
		t.Fatal(err)
	}
	for other.titleText.bus.Applied() == 0 {
		if ctx.Err() != nil {
			t.Fatal("the other node never heard of the stored text")
		}
		runtime.Gosched()
	}
	if other.TitleTextGeneration() == gen {
		t.Fatal("the other node kept its generation, and with it its cached pages")
	}
	// Its next search starts the read of the names.
	find()
	if read := namesRead(other); read != nil {
		<-read
	}
	if n := find(); n != 1 {
		t.Fatalf("the other node's search finds %d", n)
	}
	if got := other.LocalizeTitles(ctx, "pl-PL", []core.Title{{Key: core.MovieKey(20), Type: core.TypeMovie, Title: "Film 20"}}); got[0].Title != "Zażółć 20" {
		t.Fatalf("the other node shows %q", got[0].Title)
	}
}

// The fill and the queue take their requests from one row of slots.
func TestFillAndQueueShareOneRequestLimit(t *testing.T) {
	var s titleTextState
	now := time.Unix(1_800_000_000, 0)
	const gap = 250 * time.Millisecond
	// Four requests asked for at the same moment, by either worker.
	for n, want := range []time.Duration{0, gap, 2 * gap, 3 * gap} {
		if got := s.reserve(now, gap); got != want {
			t.Fatalf("request %d waits %v, want %v", n+1, got, want)
		}
	}
	// Half a second later two of those slots are still ahead.
	if got := s.reserve(now.Add(2*gap), gap); got != 2*gap {
		t.Fatalf("a request half a second later waits %v", got)
	}
	// After a pause the first request goes at once.
	if got := s.reserve(now.Add(time.Minute), gap); got != 0 {
		t.Fatalf("a request after a pause waits %v", got)
	}

	// Both workers come through it. A queued job takes the slot, and the
	// request the fill makes next has to wait for the one after: with a
	// context that is already over it gives up instead of asking.
	ctx := context.Background()
	c, requests := textCatalog(t, "pl-PL")
	seedTextMovies(t, c, 2, 4)
	c.titleText.gap = time.Hour
	if wait := c.titleTextStep(ctx, titleTextJob{key: core.MovieKey(2)}); wait != 0 || requests.Load() != 1 {
		t.Fatal(wait, requests.Load())
	}
	over, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := c.readTitleText(over, titleTextJob{key: core.MovieKey(4)}); err == nil || requests.Load() != 1 {
		t.Fatalf("the fill asked without waiting for its slot: %d requests, %v", requests.Load(), err)
	}
}

// The fill asks for nothing while somebody watches, also when they begin in
// the middle of a pass. What it had fetched is stored.
func TestFillRestsWhileSomebodyWatches(t *testing.T) {
	ctx := context.Background()
	c, requests := textCatalog(t, "pl-PL")
	seedTextMovies(t, c, 2, 4, 6, 8)
	watching := true
	asked := 0
	c.SetTitleTextYield(func() bool {
		asked++
		return watching
	})
	if wait := c.titleTextBackfillWait(ctx); wait != titleTextQuiet || requests.Load() != 0 {
		t.Fatalf("with somebody watching: waits %v after %d requests", wait, requests.Load())
	}
	// Nobody watches until two titles are fetched.
	watching, asked = false, 0
	c.SetTitleTextYield(func() bool {
		asked++
		return asked > 3 // once before the pass, once before each of two titles
	})
	if wait := c.titleTextBackfillWait(ctx); wait != titleTextQuiet || requests.Load() != 2 || textRows(t, c) != 2 {
		t.Fatalf("somebody began to watch: waits %v after %d requests with %d rows", wait, requests.Load(), textRows(t, c))
	}
	c.SetTitleTextYield(func() bool { return false })
	if wait := c.titleTextBackfillWait(ctx); wait != 0 || requests.Load() != 4 || textRows(t, c) != 4 {
		t.Fatalf("after they stopped: waits %v after %d requests with %d rows", wait, requests.Load(), textRows(t, c))
	}
}

// A page's text is read through the reader of the other page reads, not the
// pool that also writes.
func TestPageTextIsReadThroughThePageReader(t *testing.T) {
	ctx := context.Background()
	c, _ := textCatalog(t, "pl-PL")
	seedTextMovies(t, c, 2)
	if err := c.fetchTitleText(ctx, titleTextJob{key: core.MovieKey(2)}); err != nil {
		t.Fatal(err)
	}
	page := []core.Title{{Key: core.MovieKey(2), Type: core.TypeMovie, Title: "Film 2"}}
	if got := c.LocalizeTitles(ctx, "pl-PL", page); got[0].Title != "Zażółć 2" {
		t.Fatal(got[0].Title)
	}
	// A reader without the text stands in for the page reader.
	c.catalogueReadDB = store.OpenTest(t)
	if got := c.LocalizeTitles(store.WithCatalogueRead(ctx), "pl-PL", page); got[0].Title != "Film 2" {
		t.Fatalf("a page read went past the page reader and found %q", got[0].Title)
	}
}

// The most popular titles of one type come out of the index in order: no
// sort of the catalogue for each pass.
func TestPopularTitlesAreReadInIndexOrder(t *testing.T) {
	ctx := context.Background()
	c, _ := textCatalog(t, "pl-PL")
	if store.DialectOf(c.db) != store.SQLite {
		t.Skip("reads SQLite's plan")
	}
	seedTextMovies(t, c, 2, 4, 6)
	for _, kind := range []core.MediaType{core.TypeMovie, core.TypeShow} {
		rows, err := c.db.QueryContext(ctx, `EXPLAIN QUERY PLAN `+c.titleTextPopularSQL(kind), titleTextPopular)
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		rows.Close()
		if got := strings.Join(plan, "\n"); !strings.Contains(got, "USING INDEX "+titlePopularIndex) || strings.Contains(got, "TEMP B-TREE") {
			t.Fatalf("the plan for %s sorts or leaves the index:\n%s", kind, got)
		}
	}
}

// Keys that can have no TMDB text are left out before the pass is cut, so
// they cannot fill it and keep the titles behind them from ever being asked.
func TestKeysWithoutTextDoNotFillAPass(t *testing.T) {
	ctx := context.Background()
	c, _ := textCatalog(t, "pl-PL")
	if _, err := c.db.Exec(`CREATE TABLE IF NOT EXISTS collections_members (key BIGINT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	var items []upsertItem
	for seq := int64(1); seq <= 3; seq++ {
		key, ok := core.AllocatedKey(core.KindMovie, seq)
		if !ok {
			t.Fatal(seq)
		}
		// More popular than every title TMDB has text for.
		items = append(items, upsertItem{t: core.Title{Key: key, Type: core.TypeMovie, IDs: core.IDs{TMDB: 900 + seq}, Title: "Allocated",
			Released: time.Unix(1e9, 0), Popularity: 5000}, o: upsertOpts{browsable: true}})
		if _, err := c.db.Exec(`INSERT INTO collections_members(key) VALUES(?)`, int64(key)); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.upsertItems(ctx, items); err != nil {
		t.Fatal(err)
	}
	seedTextMovies(t, c, 2, 4)
	if _, err := c.db.Exec(`INSERT INTO collections_members(key) VALUES(?)`, int64(core.MovieKey(4))); err != nil {
		t.Fatal(err)
	}
	// One from the collection, then the most popular of the rest.
	keys, err := c.missingTitleTexts(ctx, "pl-PL", 2)
	if err != nil || len(keys) != 2 || keys[0] != core.MovieKey(4) || keys[1] != core.MovieKey(2) {
		t.Fatal(keys, err)
	}
	if n, err := c.backfillTitleTexts(ctx); n != 2 || err != nil {
		t.Fatal(n, err)
	}
	if keys, err := c.missingTitleTexts(ctx, "pl-PL", 2); err != nil || len(keys) != 0 {
		t.Fatal(keys, err)
	}
}

// A reply that is unusable for one title does not stop the fill: the title
// is passed over for a day and the ones behind it are asked. Three in a row
// are taken for TMDB itself.
func TestOneTitlesBadReplyDoesNotRestTheFill(t *testing.T) {
	ctx := context.Background()
	c, requests := textCatalog(t, "pl-PL")
	var mu sync.Mutex
	now := time.Now()
	c.clock.Store(func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	})
	forward := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}
	// The most popular title is the one TMDB cannot answer for.
	seedTextMovies(t, c, 7000, 2, 4)
	if wait := c.titleTextBackfillWait(ctx); wait != 0 || requests.Load() != 3 || textRows(t, c) != 2 || c.titleTextRest() != 0 {
		t.Fatalf("waits %v after %d requests with %d rows, resting %v", wait, requests.Load(), textRows(t, c), c.titleTextRest())
	}
	// It is not asked again by the next pass, nor by a page that shows it.
	if wait := c.titleTextBackfillWait(ctx); wait != titleTextIdle || requests.Load() != 3 {
		t.Fatalf("the next pass waits %v after %d requests", wait, requests.Load())
	}
	c.LocalizeTitles(ctx, "pl-PL", []core.Title{{Key: core.MovieKey(7000), Type: core.TypeMovie, Title: "Film 7000"}})
	if got := len(c.titleText.queue); got != 0 {
		t.Fatal("a page view queued the title again:", got)
	}
	// A day later it gets another try.
	forward(titleTextSkip)
	if wait := c.titleTextBackfillWait(ctx); wait != 0 || requests.Load() != 4 {
		t.Fatalf("a day later: waits %v after %d requests", wait, requests.Load())
	}

	// Three such replies in a row, with no answer between them, are TMDB's
	// failure: the fill rests.
	seedTextMovies(t, c, 7001, 7002, 7003, 6)
	forward(titleTextSkip)
	if wait := c.titleTextBackfillWait(ctx); wait != time.Minute || textRows(t, c) != 2 {
		t.Fatalf("with every reply unusable: waits %v with %d rows", wait, textRows(t, c))
	}

	for err, want := range map[error]bool{
		&tmdb.HTTPError{StatusCode: http.StatusInternalServerError}: true,
		&tmdb.HTTPError{StatusCode: http.StatusUnprocessableEntity}: true,
		&tmdb.HTTPError{StatusCode: http.StatusUnauthorized}:        false,
		&tmdb.HTTPError{StatusCode: http.StatusTooManyRequests}:     false,
		tmdb.ErrNoKey:               false,
		tmdb.ErrUnavailable:         false,
		tmdb.ErrInvalidResponse:     true,
		context.DeadlineExceeded:    false,
		fmt.Errorf("dial: refused"): false,
	} {
		if got := titleTextUnusableReply(err); got != want {
			t.Errorf("%v: about one title = %v, want %v", err, got, want)
		}
	}
}
