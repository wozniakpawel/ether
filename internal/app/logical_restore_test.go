package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/viewerpolicy"
)

func TestLogicalRestoreRebuildsUnairedEpisodeWeight(t *testing.T) {
	ctx := t.Context()
	source := store.OpenTest(t)
	target := store.OpenTest(t)
	now := time.Now().UTC()
	key := core.ShowKey(101)
	if _, err := source.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,title,sort_title,released_ts,browsable)
 VALUES(?,'show','Series','Series',?,1)`, key, now.Add(-48*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := source.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,title,sort_title,show_key,season,episode,released_ts,browsable)
 VALUES(?,'episode','Pilot','Pilot',?,1,1,?,1)`, core.EpisodeKey(101, 1, 1), key, now.Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	var dump bytes.Buffer
	if err := store.ExportLogical(ctx, source, &dump); err != nil {
		t.Fatal(err)
	}
	if err := store.ImportLogical(store.WithRestoreNow(ctx, now), target, &dump); err != nil {
		t.Fatal(err)
	}
	for _, db := range []*sql.DB{source, target} {
		var due, weight int64
		if err := db.QueryRowContext(ctx, `SELECT u.due, (SELECT COALESCE(SUM(n),0) FROM (
 SELECT n FROM catalog_browse_tally WHERE type='episode_unaired'
 UNION ALL SELECT d FROM catalog_browse_tally_delta WHERE type='episode_unaired') counts)
 FROM catalog_tally_unaired u WHERE u.key=?`, key).Scan(&due, &weight); err != nil || due != now.Add(time.Hour).Unix() || weight != 1 {
			t.Fatalf("series marker due=%d, episode weight=%d, err=%v", due, weight, err)
		}
	}
}

// A logical restore must leave exactly the state the source reached through
// ordinary row-by-row writes, whose triggers maintain derived tables (series
// episode counts and added dates, person search names, not-interested
// revisions). PostgreSQL restores with those triggers suspended, so this
// pins that the verbatim copy, the replay of triggers whose derived table a
// dump lacks, and the single policy-epoch advance add up to the same thing.
// Set ETHER_TEST_POSTGRES to run it on PostgreSQL.
func TestLogicalRestoreMatchesRowByRowWrites(t *testing.T) {
	ctx := context.Background()
	src := store.OpenTest(t)
	for _, q := range []string{
		`INSERT INTO catalog_titles(key,type,title,released_ts) VALUES(10,'show','Series',1600000000)`,
		`INSERT INTO catalog_titles(key,type,title,show_key,season,episode,released_ts) VALUES(11,'episode','Pilot',10,1,1,1600000000)`,
		`INSERT INTO catalog_titles(key,type,title,show_key,season,episode,released_ts) VALUES(12,'episode','Second',10,1,2,1600600000)`,
		`INSERT INTO catalog_titles(key,type,title,show_key,season,episode,released_ts,adult) VALUES(13,'episode','Hidden',10,1,3,1601200000,1)`,
		`INSERT INTO catalog_titles(key,type,title,released_ts,browsable,collection_id,collection_name) VALUES(20,'movie','Film',1500000000,1,500,'Galactic Saga')`,
		`INSERT INTO catalog_titles(key,type,title,released_ts,browsable,collection_id,collection_name) VALUES(21,'movie','Sequel',1550000000,1,500,'Galactic Saga')`,
		`INSERT INTO state_history(user_id,rating_key,viewed_at,completed) VALUES
			(7,1000000000000020,1600000000000000000,1),(7,1000000000000020,1600000000000000001,1),
			(7,4000000100000001,1600000000000000002,1)`,
		`INSERT INTO collections_specs(id,owner_user_id,spec_json,browse_mode,browse_type,last_built_at,build_hash)
			VALUES(700,7,'{"name":"Galactic films","mediaType":"movie","refresh":"daily","browseInApps":true}',1,'movie',1,'built')`,
		`INSERT INTO collections_members(spec_id,pos,key) VALUES(700,0,20),(700,1,21)`,
		`INSERT INTO catalog_alt_titles(key,title) VALUES(20,'Zeta Alias')`,
		`INSERT INTO catalog_alt_titles(key,title) VALUES(10,'Alpha Alias')`,
		`INSERT INTO catalog_studios(key,studio) VALUES(20,'Nebula Pictures')`,
		`INSERT INTO catalog_studios(key,studio) VALUES(10,'Aurora Studios')`,
		`INSERT INTO catalog_credits(key,person_tmdb,name,role) VALUES(10,7,'','Lead')`,
		`INSERT INTO catalog_credits(key,person_tmdb,name,role) VALUES(20,7,'Ada Actor','Hero')`,
		`INSERT INTO catalog_credits(key,person_tmdb,name,role) VALUES(20,8,'Bo Builder','Villain')`,
		`INSERT INTO livetv_search_virtual(docid,id,viewer_id,channel_id,start_ms,end_ms,data,body) VALUES(17,'v-17',0,'ch-1',1000,2000,'{}','Midnight Documentary')`,
		`INSERT INTO notinterested_titles(viewer_id,title_key,added_at,handle) VALUES(1,'20',1,'h1')`,
		`INSERT INTO notinterested_titles(viewer_id,title_key,added_at,handle) VALUES(1,'10',2,'h2')`,
		`DELETE FROM notinterested_titles WHERE handle='h2'`,
	} {
		if _, err := src.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	foldCommittedTestCounters(t, src)
	// Restore recomputes time-dependent projections at its own clock.
	// Compare both paths at the source's horizon, including the horizon
	// row itself, even if opening the destination takes several seconds.
	var horizon int64
	if err := src.QueryRowContext(ctx, "SELECT ts FROM catalog_tally_horizon WHERE id=1").Scan(&horizon); err != nil {
		t.Fatal(err)
	}
	restoreCtx := store.WithRestoreNow(ctx, time.Unix(horizon, 0).UTC())
	var dump bytes.Buffer
	if err := store.ExportLogical(ctx, src, &dump); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(dump.Bytes(), []byte(`{"table":"plugin_catalogue_revision"`)) {
		t.Fatal("logical backup exported a local plugin catalogue revision")
	}
	if bytes.Contains(dump.Bytes(), []byte(`{"table":"catalog_stats_revision"`)) {
		t.Fatal("logical backup exported a local catalogue stats revision")
	}
	want := rowByRowRestoreContents(t, src)
	for _, table := range []string{
		"state_completed_year_event", "state_completed_year_title", "state_completed_year_count",
		"collections_release_lock", "collections_release_projection", "collections_release_totals",
		"collections_scope_projection", "collections_scope_totals",
	} {
		if want[table] == "" {
			t.Fatalf("fixture did not exercise %s", table)
		}
		if bytes.Contains(dump.Bytes(), []byte(`{"table":"`+table+`"`)) {
			t.Fatalf("logical backup exported the local table %s", table)
		}
	}
	if !strings.Contains(want["catalog_show_episodes"], "10|2") || !strings.Contains(want["catalog_person_names"], "7|Ada Actor|2") {
		t.Fatalf("fixture did not exercise the derived tables: %q %q", want["catalog_show_episodes"], want["catalog_person_names"])
	}

	restore := func(name string, dump []byte) {
		t.Run(name, func(t *testing.T) {
			dst := store.OpenTest(t)
			before := policyEpoch(t, dst)
			beforeChannel := channelEpoch(t, dst)
			beforeVault := vaultSearchGen(t, dst)
			if _, err := dst.ExecContext(ctx, `UPDATE plugin_catalogue_revision SET revision=42 WHERE id=1`); err != nil {
				t.Fatal(err)
			}
			sqlite := store.DialectOf(dst) == store.SQLite
			var beforePending int
			if !sqlite {
				if err := dst.QueryRowContext(ctx, "SELECT COUNT(*) FROM catalog_commit_pending").Scan(&beforePending); err != nil {
					t.Fatal(err)
				}
			}
			if sqlite {
				if _, err := dst.ExecContext(ctx, `UPDATE catalog_stats_revision SET revision=42 WHERE id=1`); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.ImportLogical(restoreCtx, dst, bytes.NewReader(dump)); err != nil {
				t.Fatal(err)
			}
			if !sqlite {
				// The restore commits in steps, and each step that writes the
				// catalogue queues its own marker; at least one must publish
				// the restored rows, whose triggers the bulk load suspended.
				var pending int
				if err := dst.QueryRowContext(ctx, "SELECT COUNT(*) FROM catalog_commit_pending").Scan(&pending); err != nil || pending <= beforePending {
					t.Fatalf("restore changed queued catalogue commits from %d to %d, want an addition: %v", beforePending, pending, err)
				}
			}
			foldCommittedTestCounters(t, dst)
			got := rowByRowRestoreContents(t, dst)
			for table, rows := range want {
				// The source's new people wait in the facet identifier
				// queue for the fold loop; a restore names them at once.
				if table == "plugin_catalogue_revision" || table == "plugin_catalogue_schema_revision" {
					continue
				}
				if table == "catalog_show_version" {
					continue // random numbers, new after a restore
				}
				if table == "catalog_facet_ids" || table == "catalog_facet_id_queue" {
					continue
				}
				if table == "catalog_stats_revision" || table == "catalog_commit_revision" || table == "catalog_commit_pending" || table == "viewer_policy_pending" {
					continue
				}
				if table != "viewer_policy_epoch" && table != "livetv_channel_epoch" && table != "vault_search_gen" && got[table] != rows {
					t.Errorf("%s:\n got %q\nwant %q", table, got[table], rows)
				}
			}
			if ids := got["catalog_facet_ids"]; !strings.Contains(ids, "|person|7") || !strings.Contains(ids, "|person|8") || got["catalog_facet_id_queue"] != "" {
				t.Errorf("facet identifiers after restore: %q, queued %q", ids, got["catalog_facet_id_queue"])
			}
			if after := policyEpoch(t, dst); after <= before || after <= policyEpoch(t, src) {
				t.Errorf("policy epoch %d after restore; target was %d, source %d", after, before, policyEpoch(t, src))
			}
			if after := channelEpoch(t, dst); after <= beforeChannel || after <= channelEpoch(t, src) {
				t.Errorf("channel epoch %d after restore; target was %d, source %d", after, beforeChannel, channelEpoch(t, src))
			}
			if after := vaultSearchGen(t, dst); after <= beforeVault {
				t.Errorf("vault search gen %d after restore; target was %d", after, beforeVault)
			}
			if revision := got["plugin_catalogue_revision"]; revision == "" || revision == "1|42" || revision == want["plugin_catalogue_revision"] {
				t.Errorf("restore did not publish a fresh plugin catalogue revision: %q", revision)
			}
			if sqlite {
				if revision := got["catalog_stats_revision"]; revision != "1|43" {
					t.Errorf("catalogue stats revision after restore = %q, want 1|43", revision)
				}
				// Full-text indexes are not in dumps; the restore rebuilds them.
				var title, alt, person, studio, franchise, virt, collection int
				if err := dst.QueryRowContext(ctx, `SELECT
					(SELECT COUNT(*) FROM catalog_titles_fts WHERE title LIKE '%Second%'),
					(SELECT COUNT(*) FROM catalog_alt_titles_fts f JOIN catalog_alt_titles a ON a.rowid=f.rowid WHERE catalog_alt_titles_fts MATCH '"Alpha"' AND a.key=10),
					(SELECT COUNT(*) FROM catalog_person_names_fts WHERE catalog_person_names_fts MATCH 'Ada'),
					(SELECT COUNT(*) FROM catalog_studio_names_fts f JOIN catalog_studio_names s ON s.rowid=f.rowid WHERE catalog_studio_names_fts MATCH '"Aurora"' AND s.studio='Aurora Studios'),
					(SELECT COUNT(*) FROM catalog_franchises_fts f JOIN catalog_franchises fr ON fr.collection_id=f.rowid WHERE catalog_franchises_fts MATCH '"Galactic"' AND fr.collection_id=500),
					(SELECT COUNT(*) FROM livetv_search_virtual_fts f JOIN livetv_search_virtual v ON v.docid=f.rowid WHERE livetv_search_virtual_fts MATCH 'Documentary' AND v.docid=17),
					(SELECT COUNT(*) FROM collections_search_ascii WHERE collections_search_ascii MATCH 'Galactic' AND rowid=700)`).Scan(&title, &alt, &person, &studio, &franchise, &virt, &collection); err != nil || title != 1 || alt != 1 || person != 1 || studio != 1 || franchise != 1 || virt != 1 || collection != 1 {
					t.Errorf("search indexes after restore: title=%d alt=%d person=%d studio=%d franchise=%d virt=%d collection=%d, %v", title, alt, person, studio, franchise, virt, collection, err)
				}
				for _, fts := range []string{"catalog_titles_fts", "catalog_alt_titles_fts", "catalog_person_names_fts", "catalog_studio_names_fts", "catalog_franchises_fts"} {
					if _, err := dst.ExecContext(ctx, `INSERT INTO `+fts+`(`+fts+`) VALUES('integrity-check')`); err != nil {
						t.Errorf("%s integrity-check after restore: %v", fts, err)
					}
				}
			}
			// Triggers are live again once the restore commits.
			if _, err := dst.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,title,show_key,season,episode,released_ts) VALUES(14,'episode','Third',10,1,4,1601800000)`); err != nil {
				t.Fatal(err)
			}
			var known int
			if err := dst.QueryRowContext(ctx, `SELECT known FROM catalog_show_episodes WHERE show_key=10`).Scan(&known); err != nil || known != 3 {
				t.Fatalf("episode count after a new write = %d, %v; want 3", known, err)
			}
		})
	}
	restore("current dump", dump.Bytes())
	// A dump from a release before these derived tables existed.
	restore("dump without derived tables", withoutTables(t, dump.Bytes(),
		"catalog_show_episodes", "catalog_person_names", "catalog_studio_names",
		"catalog_stats_tally", "catalog_stats_tally_delta",
		"catalog_franchises", "catalog_franchise_counts", "catalog_franchise_counts_delta",
	))
}

func rowByRowRestoreContents(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	contents := tableContents(t, db)
	if store.DialectOf(db) == store.SQLite {
		// Each database can hold a different set of pending rows. Check its
		// summary against those rows before comparing the folded counts.
		assertSQLiteJumpSummary(t, db)
		contents["catalog_jump_delta"] = queryLines(t, db, sqliteFoldedJumpCounts)
	}
	return contents
}

// Compare settled tables on both sides without ignoring pending counters.
// The separate pending-backup case below exercises collection restore before
// the source has settled.
func foldCommittedTestCounters(t *testing.T, db *sql.DB) {
	t.Helper()
	if store.DialectOf(db) != store.Postgres {
		return
	}
	c, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.FoldCommittedCounters(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestLogicalRestoreCollectionReleasesWithPendingWork(t *testing.T) {
	ctx := t.Context()
	projections := []string{
		"collections_release_projection", "collections_release_totals",
		"collections_scope_projection", "collections_scope_totals",
	}
	localTables := append(append([]string(nil), projections...), "collections_release_spec_pending", "collections_release_pending")
	for _, table := range localTables {
		if hooks := store.RestoreMaintainers(table); len(hooks) != 1 || hooks[0] != "collections_release_counts" {
			t.Fatalf("%s restore hooks = %v, want one ordered release and scope rebuild", table, hooks)
		}
	}
	var src, writer *sql.DB
	if os.Getenv(store.TestPostgresEnv) != "" {
		src = store.OpenTest(t)
		writer = src
	} else {
		dir := t.TempDir()
		var err error
		src, err = store.Open(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { src.Close() })
		// A writer outside Ether does not run SQLite's commit work. Its
		// committed queue exercises a backup taken before orphan repair.
		writer, err = sql.Open("sqlite", filepath.Join(dir, "ether.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { writer.Close() })
	}
	pg := store.DialectOf(src) == store.Postgres
	exec := func(t *testing.T, db *sql.DB, query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	queued := func(t *testing.T, db *sql.DB) int {
		t.Helper()
		query := `SELECT COUNT(*) FROM collections_release_spec_pending`
		if pg {
			query = `SELECT (SELECT COUNT(*) FROM collections_release_spec_pending)
				+ (SELECT COUNT(*) FROM collections_release_pending)`
		}
		var n int
		if err := db.QueryRowContext(ctx, query).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	assertVisible := func(t *testing.T, db *sql.DB) {
		t.Helper()
		byRelease := catalog.NewMirror(db, func() time.Time { return time.Unix(500, 0) }).
			OwnedCollectionSelection(7, core.TypeMovie)
		ids, total, err := byRelease.Page(ctx, nil, 0, 10)
		if err != nil || total != 1 || len(ids) != 1 || ids[0] != 700 {
			t.Fatalf("released collections = %v, total %d, error %v; want [700], total 1", ids, total, err)
		}
	}
	export := func() []byte {
		t.Helper()
		var dump bytes.Buffer
		if err := store.ExportLogical(ctx, src, &dump); err != nil {
			t.Fatal(err)
		}
		for _, table := range localTables {
			if bytes.Contains(dump.Bytes(), []byte(`{"table":"`+table+`"`)) {
				t.Fatalf("logical backup exported %s", table)
			}
		}
		return dump.Bytes()
	}

	exec(t, src, `INSERT INTO catalog_titles(key,type,title,released_ts,browsable) VALUES(?,'movie','Film',900,1)`, int64(core.MovieKey(20)))
	exec(t, src, `INSERT INTO collections_specs(id,owner_user_id,spec_json,browse_mode,browse_type,last_built_at,build_hash)
		VALUES(700,7,'{"name":"Films","mediaType":"movie","browseInApps":true}',1,'movie',1,'built')`)
	exec(t, writer, `INSERT INTO collections_members(spec_id,pos,key,shared) VALUES(700,0,?,1)`, int64(core.MovieKey(20)))
	exec(t, writer, `UPDATE catalog_titles SET released_ts=100 WHERE key=?`, int64(core.MovieKey(20)))
	if n := queued(t, src); n == 0 {
		t.Fatal("source must have committed, pending release work")
	}
	var stale bool
	if err := src.QueryRowContext(ctx, `SELECT release_at IS NULL FROM collections_release_projection WHERE id=700`).Scan(&stale); err != nil || !stale {
		t.Fatalf("source projection already reflects pending work (stale %v, error %v)", stale, err)
	}
	if pg {
		// The PostgreSQL reader applies the pending work before the fold.
		assertVisible(t, src)
	}
	pending := export()
	if pg {
		foldCommittedTestCounters(t, src)
	} else {
		// Ether's next write of this membership claims and folds the
		// queued work in the same transaction.
		exec(t, src, `UPDATE collections_members SET key=key WHERE spec_id=700`)
	}
	if n := queued(t, src); n != 0 {
		t.Fatalf("source still has %d queued release entries after folding", n)
	}
	assertVisible(t, src)
	want := tableContents(t, src)
	folded := export()

	for _, backup := range []struct {
		name string
		data []byte
	}{{"pending", pending}, {"folded", folded}} {
		t.Run(backup.name, func(t *testing.T) {
			dst := store.OpenTest(t)
			// A restore target can already contain local queue entries.
			// This work is superseded once the restore rebuilds the projection.
			if pg {
				exec(t, dst, `INSERT INTO collections_release_spec_pending(spec_id,xid) VALUES(700,txid_current())`)
				exec(t, dst, `INSERT INTO collections_release_pending(key) VALUES(?)`, int64(core.MovieKey(20)))
			} else {
				exec(t, dst, `INSERT INTO collections_release_spec_pending(spec_id) VALUES(700)`)
			}
			if n := queued(t, dst); n == 0 {
				t.Fatal("restore target must start with local release work")
			}
			if err := store.ImportLogical(ctx, dst, bytes.NewReader(backup.data)); err != nil {
				t.Fatal(err)
			}
			if n := queued(t, dst); n != 0 {
				t.Errorf("restored target has %d queued release entries, want none", n)
			}
			assertVisible(t, dst)
			got := tableContents(t, dst)
			for _, table := range projections {
				if want[table] == "" || got[table] != want[table] {
					t.Errorf("%s after restore = %q, want exercised folded state %q", table, got[table], want[table])
				}
			}
		})
	}
}

func policyEpoch(t *testing.T, db *sql.DB) int64 {
	t.Helper()
	g, err := viewerpolicy.Read(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// foldedTallies are the catalogue's delta-kept count tables and their keys.
var foldedTallies = map[string]string{
	"catalog_browse_tally":     "type,genre,rating_rank",
	"catalog_stats_tally":      "kind,browsable,home,year_pending",
	"catalog_facet_tally":      "type,facet,value,rating_rank",
	"catalog_franchise_counts": "id",
}

// tableContents renders every non-empty table as sorted "a|b|c" lines.
func tableContents(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	query := `SELECT name FROM pragma_table_list WHERE schema='main' AND type='table' AND name NOT LIKE 'sqlite\_%' ESCAPE '\'`
	if store.DialectOf(db) == store.Postgres {
		query = `SELECT table_name FROM information_schema.tables WHERE table_schema=current_schema() AND table_type='BASE TABLE'`
	}
	rows, err := db.Query(query)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		if name != "schema_migrations" {
			tables = append(tables, name)
		}
	}
	rows.Close()
	out := map[string]string{}
	for _, table := range tables {
		query := `SELECT * FROM "` + table + `"`
		if dims, ok := foldedTallies[strings.TrimSuffix(table, "_delta")]; ok {
			// A restore rebuilds a tally folded; the source may hold
			// deltas. Both read as the same sums.
			if strings.HasSuffix(table, "_delta") {
				continue
			}
			query = `SELECT ` + dims + `,SUM(n) FROM (SELECT ` + dims + `,n FROM ` + table + ` UNION ALL SELECT ` + dims + `,d FROM ` + table + `_delta) s GROUP BY ` + dims + ` HAVING SUM(n)<>0`
		}
		if table == "catalog_browsable_counts" {
			// PostgreSQL writers each claim a free shard, so which shard holds
			// a delta depends on the writer. Readers only use the per-type sum.
			query = `SELECT type,SUM(n) FROM catalog_browsable_counts GROUP BY type HAVING SUM(n)<>0 ORDER BY type`
		}
		rows, err := db.Query(query)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		var lines []string
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			parts := make([]string, len(vals))
			for i, v := range vals {
				if b, ok := v.([]byte); ok {
					v = string(b)
				}
				parts[i] = fmt.Sprint(v)
			}
			lines = append(lines, strings.Join(parts, "|"))
		}
		rows.Close()
		if len(lines) > 0 {
			sort.Strings(lines)
			out[table] = strings.Join(lines, "\n")
		}
	}
	return out
}

// withoutTables drops whole table sections from a logical dump and fixes
// its trailer, as a dump written before those tables existed would read.
func withoutTables(t *testing.T, dump []byte, drop ...string) []byte {
	t.Helper()
	skip := map[string]bool{}
	for _, d := range drop {
		skip[d] = true
	}
	var out bytes.Buffer
	var tables, rows int64
	dropping := false
	for _, line := range bytes.Split(bytes.TrimSpace(dump), []byte("\n")) {
		switch {
		case bytes.HasPrefix(line, []byte(`{"table"`)):
			var h struct{ Table string }
			if err := json.Unmarshal(line, &h); err != nil {
				t.Fatal(err)
			}
			if dropping = skip[h.Table]; !dropping {
				tables++
			}
		case bytes.HasPrefix(line, []byte(`{"end"`)):
			fmt.Fprintf(&out, `{"end":true,"tables":%d,"rows":%d}`+"\n", tables, rows)
			continue
		case bytes.HasPrefix(line, []byte(`[`)):
			if !dropping {
				rows++
			}
		}
		if !dropping {
			out.Write(line)
			out.WriteByte('\n')
		}
	}
	return out.Bytes()
}

func channelEpoch(t *testing.T, db *sql.DB) int64 {
	t.Helper()
	var g int64
	if err := db.QueryRow(`SELECT generation FROM livetv_channel_epoch WHERE id=1`).Scan(&g); err != nil {
		t.Fatal(err)
	}
	return g
}

func vaultSearchGen(t *testing.T, db *sql.DB) int64 {
	t.Helper()
	var g int64
	if err := db.QueryRow(`SELECT gen FROM vault_search_gen WHERE id=1`).Scan(&g); err != nil {
		t.Fatal(err)
	}
	return g
}
