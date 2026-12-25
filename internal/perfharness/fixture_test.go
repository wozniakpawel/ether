package perfharness

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/pluginitems"
	_ "github.com/braedonsaunders/ether/internal/state" // migrations
	"github.com/braedonsaunders/ether/internal/store"
)

func TestGenerateBuildsTheScale(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := SmallScale.Divide(50)
	s.Viewers, s.HistoryPerViewer = 2, 30
	if err := Generate(ctx, db, s, time.Now()); err != nil {
		t.Fatal(err)
	}
	var titles, history, fts, triggers int
	for q, dst := range map[string]*int{
		`SELECT COUNT(*) FROM catalog_titles`:                                                   &titles,
		`SELECT COUNT(*) FROM state_history`:                                                    &history,
		`SELECT COUNT(*) FROM catalog_titles_fts WHERE title LIKE '%Episode 1%'`:                &fts,
		`SELECT COUNT(*) FROM sqlite_master WHERE type='trigger' AND tbl_name='catalog_titles'`: &triggers,
	} {
		if err := db.QueryRowContext(ctx, q).Scan(dst); err != nil {
			t.Fatal(q, err)
		}
	}
	if titles != s.Rows() || history != 3*30 || fts == 0 || triggers == 0 {
		t.Fatalf("titles %d (want %d) history %d fts %d triggers %d", titles, s.Rows(), history, fts, triggers)
	}
}

func TestGenerateSeedsPluginLibraryBrowsable(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := SmallScale.Divide(50)
	s.Viewers, s.HistoryPerViewer = 0, 0
	s.PluginItems = 500
	if err := Generate(ctx, db, s, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := CheckPluginShelfFixture(ctx, db, s.PluginItems); err != nil {
		t.Fatal(err)
	}
	// Each stale copy has the expected number of items. Test the source
	// independently of the cached length rows and declaration receipt.
	for _, tc := range []struct{ name, change, want string }{
		{"legacy declaration", `UPDATE plugin_kinds SET decl_hash='fixture'`, "stale plugin fixture"},
		{"pending search", `UPDATE plugin_kinds SET fts_version=0`, "unfinished search index"},
		{"missing source", `UPDATE plugin_items SET fields='{"genre":"Adventure"}' WHERE seq=1`, "length"},
		{"missing rating", `UPDATE plugin_items SET fields='{"length":2}' WHERE seq=1`, "contentRating"},
		{"missing index", `DELETE FROM plugin_item_fields WHERE field='length' AND item_ref=(SELECT item_ref FROM plugin_items WHERE seq=1)`, "length"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err := tx.ExecContext(ctx, tc.change); err != nil {
				t.Fatal(err)
			}
			if err := CheckPluginShelfFixture(ctx, tx, s.PluginItems); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("stale fixture error = %v, want %q", err, tc.want)
			}
		})
	}
	items, err := pluginitems.New(ctx, db, pluginitems.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(items.Close)
	libs, err := libraries.New(ctx, db, libraries.Options{})
	if err != nil {
		t.Fatal(err)
	}
	lib, err := libs.Get(ctx, pluginFixtureLibraryID)
	if err != nil || lib.Source != core.LibraryPlugin || lib.KindKey != pluginFixtureKindKey {
		t.Fatalf("plugin library: %+v %v", lib, err)
	}
	if lib.Present.MediaBrowser == nil || lib.Present.MediaBrowser.CollectionType != "movies" || lib.Present.Stremio == nil {
		t.Fatalf("plugin library presentation: %+v", lib.Present)
	}
	tally, err := items.LibraryTally(ctx, pluginFixtureLibraryID)
	if err != nil || tally["clip"] != 500 {
		t.Fatalf("tally: %+v %v", tally, err)
	}
	page, err := items.Browse(ctx, pluginitems.BrowseQuery{LibraryID: pluginFixtureLibraryID, Level: "clip", Limit: 48})
	if err != nil || len(page.Items) != 48 || page.NextCursor == "" {
		t.Fatalf("browse: %d items, cursor %q, err %v", len(page.Items), page.NextCursor, err)
	}
}

func TestMeasureSortTitleFold540k(t *testing.T) {
	if os.Getenv("ETHER_PERF_SORT_FOLD") == "" {
		t.Skip("set ETHER_PERF_SORT_FOLD=1 to measure 540k sort_title fold startup cost")
	}
	ctx := context.Background()
	dir := t.TempDir()
	db, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	genStart := time.Now()
	if err := Generate(ctx, db, LargeScale, time.Now()); err != nil {
		t.Fatal(err)
	}
	t.Logf("generated %d rows in %s", LargeScale.Rows(), time.Since(genStart).Round(time.Millisecond))

	// 1. Measure cold startup scan over all 540,000 rows (270 keyset pages of 2,000 rows).
	coldStart := time.Now()
	if _, err := catalog.New(db, nil, config.Catalog{}, nil); err != nil {
		t.Fatal(err)
	}
	coldScanDur := time.Since(coldStart)
	t.Logf("1. cold 540k scan (0 unfolded rows, 270 keyset pages of 2,000): %s", coldScanDur.Round(time.Millisecond))

	// 2. Measure warm startup (meta marker already set).
	warmStart := time.Now()
	if _, err := catalog.New(db, nil, config.Catalog{}, nil); err != nil {
		t.Fatal(err)
	}
	warmDur := time.Since(warmStart)
	t.Logf("2. warm 540k startup (sort_title_folded=1 marker present): %s", warmDur.Round(time.Microsecond))

	// 3. Seed unfolded accented titles across the 540k table (5,000 spread across
	// movie keys + a full 2,000-row contiguous page) with triggers suspended during
	// fixture mutation, then clear the meta marker to measure keyset-paged migration with writes.
	restore, err := suspendTriggers(ctx, db, "catalog_titles")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= LargeScale.Movies; i += 50 {
		key := int64(core.MovieKey(int64(i)))
		title := fmt.Sprintf("Léon %d", i)
		rawSort := fmt.Sprintf("léon %d", i)
		if _, err := tx.ExecContext(ctx, `UPDATE catalog_titles SET title=?, sort_title=? WHERE key=?`, title, rawSort, key); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i <= 2000; i++ {
		key := int64(core.MovieKey(int64(i)))
		title := fmt.Sprintf("Été %d", i)
		rawSort := fmt.Sprintf("été %d", i)
		if _, err := tx.ExecContext(ctx, `UPDATE catalog_titles SET title=?, sort_title=? WHERE key=?`, title, rawSort, key); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM catalog_meta WHERE k='sort_title_folded'`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := restore(); err != nil {
		t.Fatal(err)
	}

	writeStart := time.Now()
	if _, err := catalog.New(db, nil, config.Catalog{}, nil); err != nil {
		t.Fatal(err)
	}
	writeDur := time.Since(writeStart)
	t.Logf("3. cold 540k scan + folding 6,960 accented rows across keyset batches: %s", writeDur.Round(time.Millisecond))
}

// TestGenerateMatchesLiveTriggers proves the fixture's rebuild of what its
// suspended triggers maintain (show dates and episode counts, genre pairs,
// person names, search indexes, library tallies) writes exactly what the
// triggers write when every row goes in with them on, as production does.
// A new trigger-kept table the rebuild misses fails it.
func TestGenerateMatchesLiveTriggers(t *testing.T) {
	ctx := context.Background()
	s := SmallScale.Divide(50)
	s.PluginItems = 300
	s.Viewers, s.HistoryPerViewer, s.InProgressPerViewer = 2, 30, 5
	now := time.Now()
	open := func(live bool) *sql.DB {
		db, err := store.Open(ctx, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		if live {
			// The migration starts the live horizon from SQLite's clock.
			// Use the rebuild's clock before inserting any titles.
			if _, err := db.ExecContext(ctx, `UPDATE catalog_tally_horizon SET ts=? WHERE id=1`, now.Unix()); err != nil {
				t.Fatalf("set live tally horizon: %v", err)
			}
		}
		if err := generate(ctx, db, s, now, live, false); err != nil {
			t.Fatal(err)
		}
		return db
	}
	rebuilt, live := open(false), open(true)
	tables := map[string]string{}
	rows, err := rebuilt.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite%' AND name NOT LIKE '%fts%'`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables[name] = `SELECT * FROM "` + name + `"`
	}
	rows.Close()
	// The generation and the Step Aside series versions count writes, and
	// the cursor holds the migration's clock.
	for _, skip := range []string{"viewer_policy_epoch", "catalog_show_added_cursor", "catalog_step_aside_versions"} {
		delete(tables, skip)
	}
	// The SQLite tally revision invalidates cached stats. Its value counts
	// writes, which differ between the bulk rebuild and live triggers.
	delete(tables, "catalog_stats_revision")
	// Live tallies sit in their delta tables until the catalogue folds
	// them; compare the sums a read takes.
	for name, dims := range map[string]string{"catalog_browse_tally": "type,genre,rating_rank", "catalog_stats_tally": "kind,browsable,home,year_pending", "catalog_facet_tally": "type,facet,value,rating_rank", "catalog_franchise_counts": "id"} {
		delete(tables, name+"_delta")
		tables[name] = `SELECT ` + dims + `,SUM(n) FROM (SELECT ` + dims + `,n FROM ` + name + ` UNION ALL SELECT ` + dims + `,d FROM ` + name + `_delta) GROUP BY ` + dims + ` HAVING SUM(n)<>0`
	}
	// The rebuild backfills the tally and groups its staged corrections.
	// Live writes can leave a different set of raw deltas.
	// Compare each folded jump bucket, including empty and unaired buckets.
	tables["catalog_jump_delta"] = `SELECT type,value,SUM(n) FROM (
 SELECT type,value,n FROM catalog_facet_tally WHERE facet='first'
 UNION ALL SELECT type,value,d FROM catalog_jump_delta
 ) counts GROUP BY type,value`
	// The facet presence mirrors the folded tally, compared above as the
	// sums a read takes; the live tally is not folded. Live vocabulary rows
	// wait in the queue for the catalogue's fold loop to name them.
	for _, skip := range []string{"catalog_facet_presence", "catalog_facet_counts", "catalog_facet_ids", "catalog_facet_id_queue"} {
		delete(tables, skip)
	}
	// Literal-search work waits for the catalogue's catch-up loop: live
	// writes queue each row, the rebuild queues one full pass.
	for _, skip := range []string{"catalog_title_short_pending", "catalog_alt_short_pending", "catalog_short_bootstrap"} {
		delete(tables, skip)
	}
	// Its numbers are random, and a series without one has not changed since.
	delete(tables, "catalog_show_version")
	// A series' rating that no episode carries any more keeps a zero row.
	tables["catalog_show_episode_ratings"] = `SELECT * FROM catalog_show_episode_ratings WHERE known<>0`
	// A search name's ID only orders it among its title's names (which
	// alternate titles make the search name limit). The rebuild numbers
	// names as their rows were written and a live write numbers its names
	// when it commits, so compare the order each gives a title's names.
	tables["catalog_search_lexemes"] = `SELECT key,field,name,words,ROW_NUMBER() OVER (PARTITION BY key ORDER BY field,id)
		FROM catalog_search_lexemes`
	// The search indexes hold the same terms.
	for name, q := range map[string]string{
		"catalog_titles_fts":       `SELECT rowid FROM catalog_titles_fts WHERE title LIKE '%pisode%'`,
		"catalog_alt_titles_fts":   `SELECT rowid FROM catalog_alt_titles_fts WHERE catalog_alt_titles_fts MATCH 'ren'`,
		"catalog_person_names_fts": `SELECT rowid FROM catalog_person_names_fts WHERE catalog_person_names_fts MATCH 'ka*'`,
		"catalog_studio_names_fts": `SELECT n.studio FROM catalog_studio_names_fts f JOIN catalog_studio_names n ON n.rowid=f.rowid WHERE f.studio LIKE '%ren%'`,
		"catalog_franchises_fts":   `SELECT n.name FROM catalog_franchises_fts f JOIN catalog_franchises n ON n.collection_id=f.rowid WHERE f.name LIKE '%Col%'`,
	} {
		tables[name] = q
		if _, err := rebuilt.ExecContext(ctx, `INSERT INTO `+name+`(`+name+`) VALUES('integrity-check')`); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	dump := func(db *sql.DB, q string) []string {
		t.Helper()
		rows, err := db.QueryContext(ctx, q)
		if err != nil {
			t.Fatal(q, err)
		}
		defer rows.Close()
		cols, _ := rows.Columns()
		var out []string
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			out = append(out, fmt.Sprint(vals...))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(q, err)
		}
		slices.Sort(out)
		return out
	}
	// Like logical restore, validate each local summary before comparing the
	// folded counts. Every raw row counts toward the budget, including when
	// signed changes cancel. Empty buckets must exist for future writes.
	const jumpSummaryMismatch = `WITH RECURSIVE positions(i) AS (
 SELECT 1 UNION ALL SELECT i+1 FROM positions WHERE i<28
 ), types(type) AS (VALUES ('movie'),('show'),('show_unaired')),
 buckets AS (
  SELECT type,substr('#ABCDEFGHIJKLMNOPQRSTUVWXYZ~',i,1) AS value FROM types CROSS JOIN positions
 ), raw AS (
  SELECT type,value,COUNT(*) AS pending,SUM(d) AS d
  FROM catalog_facet_tally_delta WHERE facet='first' GROUP BY type,value
 )
 SELECT COALESCE(b.type,j.type,r.type),COALESCE(b.value,j.value,r.value),
        COALESCE(r.pending,0),j.pending,COALESCE(r.d,0),j.d
 FROM buckets b FULL JOIN catalog_jump_delta j USING(type,value)
 FULL JOIN raw r USING(type,value)
 WHERE b.type IS NULL OR j.pending IS NOT COALESCE(r.pending,0) OR j.d IS NOT COALESCE(r.d,0)`
	if diff := dump(rebuilt, jumpSummaryMismatch); len(diff) != 0 {
		t.Errorf("rebuilt jump summary mismatch (type, bucket, expected pending, actual pending, expected delta, actual delta): %q", diff)
	}
	if diff := dump(live, jumpSummaryMismatch); len(diff) != 0 {
		t.Errorf("live jump summary mismatch (type, bucket, expected pending, actual pending, expected delta, actual delta): %q", diff)
	}
	nonEmpty := 0
	for name, q := range tables {
		a, b := dump(rebuilt, q), dump(live, q)
		if len(a) > 0 {
			nonEmpty++
		}
		if !slices.Equal(a, b) {
			t.Errorf("%s: rebuilt %d rows, live triggers %d rows, or contents differ", name, len(a), len(b))
		}
	}
	for _, name := range []string{"catalog_genre_pairs", "catalog_person_names", "catalog_credits", "catalog_crowd", "catalog_collections", "catalog_plex_part_anchors", "state_history_events"} {
		if len(dump(rebuilt, tables[name])) == 0 {
			t.Errorf("%s is empty", name)
		}
	}
	t.Logf("compared %d tables, %d with rows", len(tables), nonEmpty)
}

// TestGenerateIgnoresWhenItRuns: a scale is one library whenever it is
// generated. Only its dates follow the generation time; its titles' shapes
// and credits must not, or the gate's page bounds (DetailCaps) and every
// row it compares move from run to run.
func TestGenerateIgnoresWhenItRuns(t *testing.T) {
	ctx := context.Background()
	shape := func(now time.Time) string {
		db, err := store.Open(ctx, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		s := SmallScale.Divide(50)
		s.Viewers, s.HistoryPerViewer = 2, 30
		if err := Generate(ctx, db, s, now); err != nil {
			t.Fatal(err)
		}
		var out string
		if err := db.QueryRowContext(ctx, `SELECT COALESCE(group_concat(r, ';'), '') FROM (
 SELECT key || ':' || title || ':' || vote_count || ':' || popularity AS r FROM catalog_titles
 UNION ALL SELECT key || '/' || kind || '/' || ord || '/' || person_tmdb FROM catalog_credits
 ORDER BY 1)`).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	a := shape(time.Date(2026, 11, 8, 23, 10, 0, 0, time.UTC))
	b := shape(time.Date(2026, 12, 19, 4, 32, 17, 0, time.UTC))
	if a == "" || a != b {
		t.Fatalf("the same scale generated at two times built different libraries (%d vs %d bytes of shape)", len(a), len(b))
	}
}
