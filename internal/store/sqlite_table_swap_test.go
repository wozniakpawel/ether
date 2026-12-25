package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const swapRankRows = 25_000 // above analyzeCopyRows: swapped, not indexed in place

func TestSwapRoomUsesDatabaseDirectory(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "Library #100% 日本語")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", sqliteFileURI(filepath.Join(dir, "ether.db")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.ExecContext(ctx, `CREATE TABLE items (id INTEGER PRIMARY KEY); INSERT INTO items VALUES (1);`); err != nil {
		t.Fatal(err)
	}
	var pageSize int64
	if err := db.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&pageSize); err != nil {
		t.Fatal(err)
	}
	room, need, err := swapRoom(ctx, db, "items")
	if err != nil {
		t.Fatal(err)
	}
	if !room || need != swapDiskFactor*pageSize {
		t.Fatalf("swapRoom: room=%t, need=%d; want room for %d bytes", room, need, swapDiskFactor*pageSize)
	}
}

func TestSwapRoomCountsOnlyTableAndItsIndexes(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ether.db")
	defer AccountSQLiteWork(path)()
	db, err := OpenPath(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE plain(id INTEGER PRIMARY KEY);
		INSERT INTO plain VALUES(1);
		CREATE TABLE items(id INTEGER PRIMARY KEY, tag TEXT UNIQUE, score INTEGER, payload BLOB);
		CREATE INDEX items_score ON items(score);
		CREATE INDEX items_payload ON items(payload) WHERE score>0;
		INSERT INTO items VALUES (1,'one',1,zeroblob(24000)), (2,'two',2,zeroblob(48000));
		CREATE VIRTUAL TABLE docs_fts USING fts5(body);
		INSERT INTO docs_fts(body) VALUES (hex(zeroblob(16000)) || ' words');
		CREATE TABLE unrelated(id INTEGER PRIMARY KEY, payload BLOB);
	`); err != nil {
		t.Fatal(err)
	}
	var overflow int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM dbstat WHERE name IN ('items','items_payload','docs_fts_content') AND pagetype='overflow'`).Scan(&overflow); err != nil || overflow == 0 {
		t.Fatalf("fixture does not exercise overflow pages: count=%d err=%v", overflow, err)
	}
	const pageBytes = `SELECT COALESCE(SUM(pgsize),0) FROM dbstat('main') WHERE name=? OR name IN (
		SELECT name FROM main.sqlite_schema WHERE type='index' AND tbl_name=?)`
	for _, table := range []string{"plain", "items", "docs_fts", "docs_fts_data", "docs_fts_content", "docs_fts_idx", "docs_fts_docsize", "docs_fts_config"} {
		var want int64
		if err := db.QueryRowContext(ctx, pageBytes, table, table).Scan(&want); err != nil {
			t.Fatal(err)
		}
		if _, got, err := swapRoom(ctx, db, table); err != nil || got != swapDiskFactor*want {
			t.Fatalf("swapRoom(%q) needs %d bytes, want %d: %v", table, got, swapDiskFactor*want, err)
		}
	}

	measure := func() (int64, int64) {
		t.Helper()
		before := SQLiteWork(path)[swapRoomBytesSQL]
		_, need, err := swapRoom(ctx, db, "items")
		if err != nil {
			t.Fatal(err)
		}
		after := SQLiteWork(path)[swapRoomBytesSQL]
		if after.Runs-before.Runs != 1 || after.Pages <= before.Pages {
			t.Fatalf("missing size-query accounting: before %+v, after %+v", before, after)
		}
		return need, after.Pages - before.Pages
	}
	need, reads := measure()
	if _, err := db.ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<64)
		INSERT INTO unrelated(payload) SELECT zeroblob(65536) FROM n`); err != nil {
		t.Fatal(err)
	}
	if gotNeed, gotReads := measure(); gotNeed != need || gotReads > reads+8 {
		t.Fatalf("unrelated B-tree changed preflight: bytes %d -> %d, pages read %d -> %d", need, gotNeed, reads, gotReads)
	}
}

// swapRankRegistry registers a large derived WITHOUT ROWID table like
// catalog_person_title_rank: kept by a trigger on another table, read by a
// view, with one named index that the next migration replaces.
func swapRankRegistry(t *testing.T) string {
	t.Helper()
	onlineTestRegistry(t)
	Register("swaprank", 1, `
		CREATE TABLE swaprank(key INTEGER NOT NULL, person INTEGER NOT NULL, type TEXT NOT NULL, pop REAL NOT NULL, PRIMARY KEY(key, person)) WITHOUT ROWID;
		CREATE INDEX swaprank_top ON swaprank(person, pop DESC, key, type);
		CREATE TABLE swaprank_credits(id INTEGER PRIMARY KEY, key INTEGER NOT NULL, person INTEGER NOT NULL);
		CREATE TRIGGER swaprank_credit_insert AFTER INSERT ON swaprank_credits BEGIN
			INSERT INTO swaprank(key, person, type, pop) VALUES(new.key, new.person, 'movie', 1.5)
				ON CONFLICT(key, person) DO NOTHING;
		END;
		CREATE VIEW swaprank_view AS SELECT r.person, r.key AS canonical_key FROM swaprank r;
		CREATE TRIGGER swaprank_view_insert INSTEAD OF INSERT ON swaprank_view BEGIN
			INSERT INTO swaprank_credits(key, person) VALUES(new.canonical_key, new.person);
		END;
		CREATE TABLE swaprank_shadow(key INTEGER NOT NULL, person INTEGER NOT NULL, type TEXT NOT NULL, pop REAL NOT NULL, PRIMARY KEY(key, person));`)
	path := releasedDatabase(t, fmt.Sprintf(`
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%d)
		INSERT INTO swaprank(key, person, type, pop) SELECT i, i%%701, CASE i%%2 WHEN 0 THEN 'movie' ELSE 'show' END, (i*37)%%1000/10.0 FROM n;
		INSERT INTO swaprank_shadow SELECT * FROM swaprank;
		ANALYZE;`, swapRankRows))
	Register("swaprank", 2, `
		CREATE INDEX swaprank_order ON swaprank(person, type, pop DESC, key);
		DROP INDEX swaprank_top;`)
	return path
}

// swapRankWrite changes the table the way clients do, directly and through
// the trigger on the other table, and the shadow the same way.
func swapRankWrite(t *testing.T, db *sql.DB, n int) {
	t.Helper()
	ctx := context.Background()
	key := n*997%swapRankRows + 1
	statements := []string{
		fmt.Sprintf(`UPDATE %%s SET pop=pop+1, type='episode' WHERE key=%d`, key),
		fmt.Sprintf(`DELETE FROM %%s WHERE key=%d`, (key+5)%swapRankRows+1),
		fmt.Sprintf(`INSERT INTO %%s(key, person, type, pop) VALUES(%d, 9001, 'show', 2.5) ON CONFLICT(key, person) DO UPDATE SET pop=excluded.pop`, swapRankRows+n),
	}
	for _, statement := range statements {
		for _, table := range []string{"swaprank", "swaprank_shadow"} {
			if _, err := db.ExecContext(ctx, fmt.Sprintf(statement, table)); err != nil {
				t.Fatalf("client write: %v", err)
			}
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO swaprank_credits(key, person) VALUES(?, 4242)`, key); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO swaprank_shadow(key, person, type, pop) VALUES(?, 4242, 'movie', 1.5) ON CONFLICT DO NOTHING`, key); err != nil {
		t.Fatal(err)
	}
}

// wantSameRows requires that table and shadow hold the same rows.
func wantSameRows(t *testing.T, db *sql.DB, table, shadow, columns string) {
	t.Helper()
	for _, query := range []string{
		`SELECT COUNT(*) FROM (SELECT ` + columns + ` FROM ` + table + ` EXCEPT SELECT ` + columns + ` FROM ` + shadow + `)`,
		`SELECT COUNT(*) FROM (SELECT ` + columns + ` FROM ` + shadow + ` EXCEPT SELECT ` + columns + ` FROM ` + table + `)`,
	} {
		if n := onlineCount(t, db, query); n != 0 {
			t.Errorf("%s and what clients wrote differ by %d rows (%s)", table, n, query)
		}
	}
}

// drainOnline runs every turn of db's online work that is due, calling after
// once after each, and returns how many turns ran.
func drainOnline(t *testing.T, db *sql.DB, after func(turn int)) int {
	t.Helper()
	return drainOnlineContext(t, t.Context(), db, after)
}

func drainOnlineContext(t *testing.T, ctx context.Context, db *sql.DB, after func(turn int)) int {
	t.Helper()
	turns := 0
	for {
		key, err := onlineTurnContext(ctx, db, time.Now())
		if err != nil {
			t.Fatalf("%s: %v", key, errors.Join(err, context.Cause(ctx)))
		}
		if key == "" {
			return turns
		}
		turns++
		if after != nil {
			after(turns)
		}
	}
}

func resumeOnline(t *testing.T, db *sql.DB) {
	t.Helper()
	if !resumeOnlineSources(context.Background(), db, func(name string, err error) { t.Errorf("resume %s: %v", name, err) }) {
		t.Fatal("the upgrade was not resumed")
	}
}

// swapSchema is every object of db's schema but SQLite's own, by type and
// name, with its statement.
func swapSchema(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), `SELECT type, name, COALESCE(sql,'') FROM sqlite_schema WHERE name NOT LIKE 'sqlite\_%' ESCAPE '\'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var kind, name, statement string
		if err := rows.Scan(&kind, &name, &statement); err != nil {
			t.Fatal(err)
		}
		// Online work keeps its cursors there; an offline upgrade has none.
		if kind+" "+name != "table schema_migration_progress" {
			out[kind+" "+name] = statement
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// wantSchemaOfOffline requires that db's schema is what an offline upgrade
// of the same released database gives.
func wantSchemaOfOffline(t *testing.T, db *sql.DB, released string) {
	t.Helper()
	offline, err := openSQLiteWithOptions(context.Background(), released, Options{Logger: quietOnlineLog()})
	if err != nil {
		t.Fatalf("offline upgrade: %v", err)
	}
	defer offline.Close()
	online, want := swapSchema(t, db), swapSchema(t, offline)
	for _, name := range slices.Sorted(maps.Keys(want)) {
		if got, ok := online[name]; !ok {
			t.Errorf("the online upgrade did not create %s", name)
		} else if got != want[name] {
			t.Errorf("%s differs:\nonline  %s\noffline %s", name, got, want[name])
		}
	}
	for _, name := range slices.Sorted(maps.Keys(online)) {
		if _, ok := want[name]; !ok {
			t.Errorf("the online upgrade left %s behind", name)
		}
	}
}

// copyReleased copies a closed released database for an offline upgrade.
func copyReleased(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "offline.db")
	if err := os.WriteFile(out, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return out
}

func wantIntegrity(t *testing.T, db *sql.DB) {
	t.Helper()
	var result string
	if err := db.QueryRowContext(context.Background(), `PRAGMA integrity_check`).Scan(&result); err != nil || result != "ok" {
		t.Errorf("integrity check: %q %v", result, err)
	}
}

func wantNoSwapLeft(t *testing.T, db *sql.DB, table string) {
	t.Helper()
	w := newTableSwap(table)
	for _, name := range []string{w.swap, w.retired, w.state} {
		if tableExists(t, db, name) {
			t.Errorf("%s is left", name)
		}
	}
	if n := onlineCount(t, db, `SELECT COUNT(*) FROM sqlite_schema WHERE type='trigger' AND name IN (?,?,?)`, w.triggers[0], w.triggers[1], w.triggers[2]); n != 0 {
		t.Errorf("%d triggers of the swap are left", n)
	}
	if n := onlineCount(t, db, `SELECT COUNT(*) FROM sqlite_stat1 WHERE tbl IN (?,?)`, w.swap, w.retired); n != 0 {
		t.Errorf("%d statistics rows of the swap tables are left", n)
	}
}

func swapStatsOf(t *testing.T, db *sql.DB, table string) TableSwapStats {
	t.Helper()
	for _, st := range OnlineTableSwaps(context.Background(), db) {
		if st.Table == table {
			return st
		}
	}
	t.Fatalf("%s was not swapped", table)
	return TableSwapStats{}
}

func TestOnlineIndexSwapKeepsTempTriggerAfterRetirement(t *testing.T) {
	ctx := context.Background()
	// Reuse the connection for the exchange and later rename. Retire the old
	// table on another connection, which cannot see the first one's triggers.
	path := filepath.Join(t.TempDir(), "ether.db")
	db := rawSQLite(t, path)
	t.Cleanup(func() { db.Close() })
	t.Cleanup(func() { onlineWorks.Delete(db) })
	retireDB := rawSQLite(t, path)
	t.Cleanup(func() { retireDB.Close() })
	exec := func(statement string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	exec(`CREATE TABLE catalog_titles (id INTEGER PRIMARY KEY);
CREATE TABLE plugin_items (item_ref TEXT PRIMARY KEY, genre TEXT NOT NULL);
CREATE TABLE plugin_title_genres (item_ref TEXT NOT NULL, genre TEXT NOT NULL, genre_fold TEXT);
CREATE TRIGGER plugin_title_genres_insert AFTER INSERT ON plugin_items BEGIN
 INSERT INTO plugin_title_genres(item_ref, genre) VALUES (NEW.item_ref, NEW.genre);
END;
CREATE TEMP TRIGGER plugin_title_genres_fold_insert AFTER INSERT ON main.plugin_title_genres
WHEN NEW.genre GLOB '` + SQLiteNonASCIIGlob + `' BEGIN
 UPDATE plugin_title_genres SET genre_fold=unicode_lower(NEW.genre) WHERE rowid=NEW.rowid;
END;
INSERT INTO plugin_items VALUES ('before', 'Épopée');`)

	w := newTableSwap("plugin_title_genres")
	if err := w.begin(ctx, db, []SQLiteIndex{{
		Name: "plugin_title_genres_folded",
		DDL:  `CREATE INDEX plugin_title_genres_folded ON plugin_title_genres(genre_fold, item_ref) WHERE genre_fold IS NOT NULL`,
	}}, nil, 0); err != nil {
		t.Fatalf("begin swap: %v", err)
	}
	if err := w.continueSwap(ctx, db); err != nil {
		t.Fatalf("copy genres: %v", err)
	}
	if err := w.continueSwap(ctx, db); err != nil {
		t.Fatalf("exchange genres: %v", err)
	}
	if !tableExists(t, db, w.retired) {
		t.Fatal("the exchange did not leave a retired table to drain")
	}
	if done, err := w.retireUnit(ctx, retireDB); err != nil || !done {
		t.Fatalf("retire genres: done=%v, err=%v", done, err)
	}
	wantNoSwapLeft(t, db, w.table)

	exec(`ALTER TABLE catalog_titles RENAME TO catalog_titles_swap_retired`)
	exec(`INSERT INTO plugin_items VALUES ('after', 'Dráma'), ('ascii', 'Drama')`)
	if n := onlineCount(t, db, `SELECT COUNT(*) FROM plugin_title_genres WHERE
		(item_ref='before' AND genre_fold='épopée') OR (item_ref='after' AND genre_fold='dráma') OR
		(item_ref='ascii' AND genre_fold IS NULL)`); n != 3 {
		t.Errorf("got %d correctly folded genre rows, want 3", n)
	}
	if n := onlineCount(t, db, `SELECT COUNT(*) FROM temp.sqlite_schema
		WHERE type='trigger' AND name='plugin_title_genres_fold_insert' AND tbl_name='plugin_title_genres'`); n != 1 {
		t.Errorf("got %d TEMP fold triggers on the live table, want 1", n)
	}
}

func TestSmallIndexSwapAnalysesOutsideLiveDatabase(t *testing.T) {
	ctx := t.Context()
	path := releasedDatabase(t, `
		CREATE TABLE swap_stats(id INTEGER PRIMARY KEY, kind TEXT NOT NULL, score INTEGER NOT NULL);
		CREATE INDEX swap_stats_kind ON swap_stats(kind);
		INSERT INTO swap_stats VALUES(1,'movie',4),(7,'movie',5),(20,'show',6),(30,'show',7);`)
	db := mustOpenOnline(t, path)
	w := newTableSwap("swap_stats")
	if err := w.begin(ctx, db, []SQLiteIndex{{
		Name: "swap_stats_score",
		DDL:  `CREATE INDEX swap_stats_score ON swap_stats(score)`,
	}}, nil, 0); err != nil {
		t.Fatal(err)
	}
	if err := w.continueSwap(ctx, db); err != nil {
		t.Fatalf("copy rows: %v", err)
	}
	exchangeCtx, queries := WithQueryStats(ctx)
	queries.TrackAllStatements()
	if err := w.continueSwap(exchangeCtx, db); err != nil {
		t.Fatalf("exchange tables: %v", err)
	}
	reloaded := false
	for _, statement := range queries.Statements() {
		switch {
		case statement.SQL == "ANALYZE sqlite_schema":
			reloaded = true
		case strings.HasPrefix(statement.SQL, "ANALYZE "):
			t.Errorf("exchange analysed a live index: %s", statement.SQL)
		}
	}
	if !reloaded {
		t.Error("exchange did not reload live statistics")
	}
	if err := DrainOnlineWork(ctx, db); err != nil {
		t.Fatalf("retire the old table: %v", err)
	}
	for _, index := range []struct{ name, want string }{
		{"swap_stats_kind", "4 2"}, {"swap_stats_score", "4 1"},
	} {
		var stat string
		err := db.QueryRowContext(ctx, `SELECT stat FROM sqlite_stat1 WHERE tbl='swap_stats' AND idx=?`, index.name).Scan(&stat)
		if err != nil || stat != index.want {
			t.Errorf("%s statistics = %q, %v, want %q", index.name, stat, err, index.want)
		}
		if n := onlineCount(t, db, `SELECT COUNT(*) FROM sqlite_stat4 WHERE tbl='swap_stats' AND idx=?`, index.name); n == 0 {
			t.Errorf("%s has no sqlite_stat4 samples", index.name)
		}
	}
	wantNoSwapLeft(t, db, w.table)
}

// The table is rebuilt beside itself in bounded turns while clients write,
// across a restart, and ends with the migration's index, its statistics, its
// trigger and view still pointing at it, and nothing of the swap left.
func TestOnlineIndexSwapRebuildsLargeTable(t *testing.T) {
	ctx := context.Background()
	path := swapRankRegistry(t)
	released := copyReleased(t, path)

	db, err := openOnline(path)
	if err != nil {
		t.Fatal(err)
	}
	viewSQL := onlineSchemaSQL(t, db, "view", "swaprank_view")
	triggerSQL := onlineSchemaSQL(t, db, "trigger", "swaprank_credit_insert")
	if status := OnlineUpgrade(ctx, db); status.Steps != 1 {
		t.Fatalf("after the open the upgrade is %+v, want the index migration left", status)
	}
	SwapEveryTable(ctx, db)
	resumeOnline(t, db)
	// A few turns, a client write after each, then the server stops.
	writes := 0
	for turn := range 3 {
		if key, err := onlineTurn(db, time.Now()); key == "" || err != nil {
			t.Fatalf("turn %d ran %q: %v", turn, key, err)
		}
		writes++
		swapRankWrite(t, db, writes)
	}
	if !tableExists(t, db, "swaprank_swap") {
		t.Fatal("the swap did not begin")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db = mustOpenOnline(t, path)
	resumeOnline(t, db)
	drainOnline(t, db, func(int) {
		writes++
		swapRankWrite(t, db, writes)
	})
	if status := OnlineUpgrade(ctx, db); status.Pending() || status.Done != 1 {
		t.Fatalf("the upgrade ended at %+v", status)
	}
	wantApplied(t, db, "swaprank", 2, true)
	if begun(t, db, "swaprank", 2) {
		t.Error("the finished migration is still marked as begun")
	}
	// Copied and retired in bounded turns, never the table in one.
	st := swapStatsOf(t, db, "swaprank")
	if st.Over != 0 || st.MaxRows > swapBatch {
		t.Errorf("a turn moved %d rows (%d over their pace)", st.MaxRows, st.Over)
	}
	if min := swapRankRows / swapBatch; st.Turns < min {
		t.Errorf("the swap took %d turns after the restart, want at least %d", st.Turns, min)
	}
	if builds := OnlineIndexBuilds(ctx, db); builds.Interrupted != 0 || builds.Promoted != 0 {
		t.Errorf("the swapped table was also indexed in place: %+v", builds)
	}
	wantSameRows(t, db, "swaprank", "swaprank_shadow", "*")
	if got := indexSQL(t, db, "swaprank_order"); keptIndexShape(t, got) != "on swaprank ( person , type , pop desc , key )" {
		t.Errorf("swaprank_order is %q", got)
	}
	if got := indexSQL(t, db, "swaprank_top"); got != "" {
		t.Errorf("the dropped index is still there: %s", got)
	}
	wantNoSwapLeft(t, db, "swaprank")
	// The trigger on the other table and the view read the new table, as
	// they were written.
	if got := onlineSchemaSQL(t, db, "view", "swaprank_view"); got != viewSQL {
		t.Errorf("the view is now %q, was %q", got, viewSQL)
	}
	if got := onlineSchemaSQL(t, db, "trigger", "swaprank_credit_insert"); got != triggerSQL {
		t.Errorf("the trigger is now %q, was %q", got, triggerSQL)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO swaprank_credits(key, person) VALUES(7, 777)`); err != nil {
		t.Fatal(err)
	}
	if onlineCount(t, db, `SELECT COUNT(*) FROM swaprank WHERE key=7 AND person=777`) != 1 {
		t.Error("the trigger on the other table no longer writes the table")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO swaprank_view(canonical_key, person) VALUES(8, 778)`); err != nil {
		t.Fatal(err)
	}
	if onlineCount(t, db, `SELECT COUNT(*) FROM swaprank WHERE key=8 AND person=778`) != 1 {
		t.Error("the view lost its INSTEAD OF trigger during the swap")
	}
	if a, b := onlineCount(t, db, `SELECT COUNT(*) FROM swaprank_view`), onlineCount(t, db, `SELECT COUNT(*) FROM swaprank`); a != b {
		t.Errorf("the view reads %d rows of the table's %d", a, b)
	}
	// The new index has statistics from every row, filed under its table.
	var stat string
	if err := db.QueryRowContext(ctx, `SELECT stat FROM sqlite_stat1 WHERE tbl='swaprank' AND idx='swaprank_order'`).Scan(&stat); err != nil {
		t.Errorf("swaprank_order has no statistics: %v", err)
	} else if rows, _, _ := strings.Cut(stat, " "); rows == "" || rows == "0" {
		t.Errorf("swaprank_order has statistics %q", stat)
	}
	wantIntegrity(t, db)
	wantSchemaOfOffline(t, db, released)
}

// An offline upgrade finishes a swap the server left half done by dropping
// it and applying the migration as written.
func TestOnlineIndexSwapIsFinishedOffline(t *testing.T) {
	ctx := context.Background()
	path := swapRankRegistry(t)
	db, err := openOnline(path)
	if err != nil {
		t.Fatal(err)
	}
	SwapEveryTable(ctx, db)
	resumeOnline(t, db)
	for range 3 {
		if key, err := onlineTurn(db, time.Now()); key == "" || err != nil {
			t.Fatalf("turn ran %q: %v", key, err)
		}
	}
	swapRankWrite(t, db, 1)
	if !tableExists(t, db, "swaprank_swap") {
		t.Fatal("the swap did not begin")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = openSQLiteWithOptions(ctx, path, Options{Logger: quietOnlineLog()})
	if err != nil {
		t.Fatalf("finish the upgrade offline: %v", err)
	}
	defer db.Close()
	wantApplied(t, db, "swaprank", 2, true)
	wantSameRows(t, db, "swaprank", "swaprank_shadow", "*")
	if got := indexSQL(t, db, "swaprank_order"); !strings.Contains(got, " ON swaprank") {
		t.Errorf("swaprank_order is %q", got)
	}
	wantNoSwapLeft(t, db, "swaprank")
	wantIntegrity(t, db)
}

const swapSteadyRows = 30_000

// swapSteadyRegistry registers a large rowid table with what a swap has to
// carry over: AUTOINCREMENT, a UNIQUE constraint a REPLACE resolves, a kept
// named index, a trigger of its own and a view; and a migration that gives
// it a new index. The shadow is written the same way by every client write.
func swapSteadyRegistry(t *testing.T) string {
	t.Helper()
	onlineTestRegistry(t)
	Register("swapsteady", 1, `
		CREATE TABLE "swapsteady"(id INTEGER PRIMARY KEY AUTOINCREMENT, ext TEXT NOT NULL UNIQUE, grp INTEGER NOT NULL, score REAL NOT NULL, note TEXT);
		CREATE INDEX swapsteady_grp ON swapsteady(grp, score DESC);
		CREATE TABLE swapsteady_log(id INTEGER NOT NULL, score REAL NOT NULL);
		CREATE TRIGGER swapsteady_scored AFTER UPDATE OF score ON swapsteady BEGIN
			INSERT INTO swapsteady_log(id, score) VALUES(new.id, new.score);
		END;
		CREATE VIEW swapsteady_best AS SELECT grp, MAX(score) AS best, COUNT(*) AS n FROM swapsteady GROUP BY grp;
		CREATE TABLE swapsteady_shadow(id INTEGER PRIMARY KEY, ext TEXT NOT NULL UNIQUE, grp INTEGER NOT NULL, score REAL NOT NULL, note TEXT);`)
	path := releasedDatabase(t, fmt.Sprintf(`
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%d)
		INSERT INTO swapsteady(ext, grp, score, note) SELECT 'x'||i, i%%97, (i*37)%%1000/10.0, CASE i%%3 WHEN 0 THEN NULL ELSE 'n'||(i%%50) END FROM n;
		INSERT INTO swapsteady_shadow SELECT * FROM swapsteady;
		ANALYZE;`, swapSteadyRows))
	Register("swapsteady", 2, `CREATE INDEX swapsteady_note ON swapsteady(note, grp);`)
	return path
}

// swapSteadyWrite is one client transaction: an insert, a score update, a
// delete and a REPLACE that removes the row holding an ext, each written
// to the shadow the same way.
func swapSteadyWrite(ctx context.Context, db *sql.DB, n int) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `INSERT INTO swapsteady(ext, grp, score, note) VALUES(?, ?, 1.5, 'new')`, fmt.Sprintf("w%d", n), n%97)
	if err != nil {
		return err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return err
	}
	victim := n*7919%swapSteadyRows + 1
	replaced := fmt.Sprintf("x%d", (n*104729)%swapSteadyRows+1)
	for _, step := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO swapsteady_shadow(id, ext, grp, score, note) VALUES(?, ?, ?, 1.5, 'new')`, []any{id, fmt.Sprintf("w%d", n), n % 97}},
		{`UPDATE swapsteady SET score=score+1 WHERE id=?`, []any{victim}},
		{`UPDATE swapsteady_shadow SET score=score+1 WHERE id=?`, []any{victim}},
		{`DELETE FROM swapsteady WHERE id=?`, []any{victim + 11}},
		{`DELETE FROM swapsteady_shadow WHERE id=?`, []any{victim + 11}},
	} {
		if _, err := tx.ExecContext(ctx, step.query, step.args...); err != nil {
			return err
		}
	}
	res, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO swapsteady(ext, grp, score, note) VALUES(?, 5, 9.5, NULL)`, replaced)
	if err != nil {
		return err
	}
	if id, err = res.LastInsertId(); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO swapsteady_shadow(id, ext, grp, score, note) VALUES(?, ?, 5, 9.5, NULL)`, id, replaced); err != nil {
		return err
	}
	return tx.Commit()
}

// steadyWriter writes client transactions back to back within the WAL budget.
type steadyWriter struct {
	stop   func()
	writes atomic.Int64
	err    atomic.Pointer[error]
}

func startSteadyWriter(t *testing.T, ctx context.Context, fail context.CancelCauseFunc, db *sql.DB, wal string) *steadyWriter {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	w := &steadyWriter{stop: sync.OnceFunc(func() {
		cancel()
		<-done
	})}
	t.Cleanup(w.stop)
	go func() {
		defer close(done)
		for n := 1; ; n++ {
			select {
			case <-ctx.Done():
				return
			default:
			}
			// Keep the synthetic stream from filling the WAL while the
			// statistics copy pins a snapshot. Wait before opening the
			// foreground transaction, with no connection or writer turn.
			err := WaitWALBudget(ctx, db)
			if err == nil {
				err = swapSteadyWrite(ctx, db, n)
			}
			if err != nil && ctx.Err() != nil {
				return
			}
			if err == nil {
				err = checkFixtureWAL(wal)
			}
			if err != nil {
				w.err.Store(&err)
				fail(err)
				return
			}
			w.writes.Add(1)
		}
	}()
	return w
}

func (w *steadyWriter) checkError(t *testing.T) {
	t.Helper()
	if err := w.err.Load(); err != nil {
		t.Fatalf("client write: %v", *err)
	}
}

// swapCursor is the copy's cursor and whether the copy is complete; ok is
// false while no swap of table is under way.
func swapCursor(t *testing.T, db *sql.DB, table string) (cursor int64, copied, ok bool) {
	t.Helper()
	w := newTableSwap(table)
	if !tableExists(t, db, w.state) {
		return 0, false, false
	}
	var text string
	if err := db.QueryRowContext(context.Background(), `SELECT cursor, copied FROM `+quoteIdent(w.state)).Scan(&text, &copied); err != nil {
		t.Fatal(err)
	}
	if text != "" {
		var err error
		if cursor, err = strconv.ParseInt(text, 10, 64); err != nil {
			t.Fatalf("cursor %q: %v", text, err)
		}
	}
	return cursor, copied, true
}

// monotonicCursor follows a swap's cursor across turns: it never moves
// back, and it moves on every copy turn until the copy is complete.
type monotonicCursor struct {
	t       *testing.T
	db      *sql.DB
	table   string
	last    int64
	seen    bool
	copied  bool
	turns   int
	stalled int
}

func (m *monotonicCursor) check(int) {
	m.t.Helper()
	cursor, copied, ok := swapCursor(m.t, m.db, m.table)
	if !ok {
		return
	}
	if m.seen && cursor < m.last {
		m.t.Errorf("the copy's cursor moved back from %d to %d", m.last, cursor)
	}
	if m.seen && !m.copied && !copied && cursor == m.last {
		m.stalled++
	}
	m.last, m.seen, m.copied = cursor, true, copied
	m.turns++
}

// #1744: a steady writer never starves the swap. Every copy turn moves the
// cursor forward by at most its paced chunk while clients keep writing,
// the swap completes, and the table ends with the rows the clients
// wrote and the schema an offline upgrade gives.
func TestIndexSwapCompletesUnderSteadyWriter(t *testing.T) {
	ctx, fail := fixtureWriterContext(t)
	path := swapSteadyRegistry(t)
	released := copyReleased(t, path)
	db := mustOpenOnline(t, path)
	triggerSQL := onlineSchemaSQL(t, db, "trigger", "swapsteady_scored")
	viewSQL := onlineSchemaSQL(t, db, "view", "swapsteady_best")
	SwapEveryTable(ctx, db)
	resumeOnline(t, db)

	// The serving loop supplies checkpoint opportunities even when the
	// last writer or reader can't send a reclaim event.
	runFixtureCheckpointer(t, db)
	writer := startSteadyWriter(t, ctx, fail, db, path+"-wal")
	cursor := &monotonicCursor{t: t, db: db, table: "swapsteady"}
	var writesAtCopy []int64
	turns := drainOnlineContext(t, ctx, db, func(turn int) {
		writer.checkError(t)
		cursor.check(turn)
		writesAtCopy = append(writesAtCopy, writer.writes.Load())
	})
	writer.stop()
	writer.checkError(t)
	writes := writer.writes.Load()

	if status := OnlineUpgrade(ctx, db); status.Pending() || status.Done != 1 {
		t.Fatalf("the upgrade ended at %+v after %d turns", status, turns)
	}
	wantApplied(t, db, "swapsteady", 2, true)
	if !cursor.copied {
		t.Error("no turn saw the copy complete")
	}
	if cursor.stalled != 0 {
		t.Errorf("%d copy turns did not move the cursor", cursor.stalled)
	}
	// Clients wrote while the copy ran, not only before or after it.
	if len(writesAtCopy) < 2 || writesAtCopy[len(writesAtCopy)-1] == writesAtCopy[0] {
		t.Errorf("the writer wrote %v across the swap's turns", writesAtCopy)
	}
	st := swapStatsOf(t, db, "swapsteady")
	if st.Over != 0 || st.MaxRows > swapBatch || st.MaxLimit > swapBatch {
		t.Errorf("a turn moved %d rows of a pace of at most %d (%d over)", st.MaxRows, st.MaxLimit, st.Over)
	}
	if min := swapSteadyRows / swapBatch; st.Turns < min {
		t.Errorf("the swap took %d turns, want at least %d", st.Turns, min)
	}
	t.Logf("%d client transactions; %d swap turns of at most %d rows, longest hold %v", writes, st.Turns, st.MaxRows, st.MaxHold)

	const columns = "id, ext, grp, score, note"
	wantSameRows(t, db, "swapsteady", "swapsteady_shadow", columns)
	wantNoSwapLeft(t, db, "swapsteady")
	wantIntegrity(t, db)
	wantSchemaOfOffline(t, db, released)
	// AUTOINCREMENT carried its sequence: a new row's id is past every id
	// the table ever held.
	var seq, maxID int64
	if err := db.QueryRowContext(ctx, `SELECT seq FROM sqlite_sequence WHERE name='swapsteady'`).Scan(&seq); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `SELECT MAX(id) FROM swapsteady_shadow`).Scan(&maxID); err != nil {
		t.Fatal(err)
	}
	if seq < maxID {
		t.Errorf("sqlite_sequence is %d, below the largest id %d", seq, maxID)
	}
	if n := onlineCount(t, db, `SELECT COUNT(*) FROM sqlite_sequence WHERE name GLOB 'swapsteady_swap*'`); n != 0 {
		t.Errorf("%d sequences of the swap tables are left", n)
	}
	// Its own trigger, its view and the kept index came through as written.
	if got := onlineSchemaSQL(t, db, "trigger", "swapsteady_scored"); got != triggerSQL {
		t.Errorf("the trigger is now %q, was %q", got, triggerSQL)
	}
	if got := onlineSchemaSQL(t, db, "view", "swapsteady_best"); got != viewSQL {
		t.Errorf("the view is now %q, was %q", got, viewSQL)
	}
	before := onlineCount(t, db, `SELECT COUNT(*) FROM swapsteady_log`)
	if _, err := db.ExecContext(ctx, `UPDATE swapsteady SET score=score+1 WHERE id=(SELECT MIN(id) FROM swapsteady)`); err != nil {
		t.Fatal(err)
	}
	if after := onlineCount(t, db, `SELECT COUNT(*) FROM swapsteady_log`); after != before+1 {
		t.Errorf("the table's trigger logged %d rows for one update", after-before)
	}
	if a, b := onlineCount(t, db, `SELECT SUM(n) FROM swapsteady_best`), onlineCount(t, db, `SELECT COUNT(*) FROM swapsteady`); a != b {
		t.Errorf("the view reads %d rows of the table's %d", a, b)
	}
	for _, name := range []string{"swapsteady_grp", "swapsteady_note"} {
		var stat string
		if err := db.QueryRowContext(ctx, `SELECT stat FROM sqlite_stat1 WHERE tbl='swapsteady' AND idx=?`, name).Scan(&stat); err != nil {
			t.Errorf("%s has no statistics: %v", name, err)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO swapsteady(ext, grp, score) VALUES('x1', 1, 1)`); err == nil {
		t.Error("the UNIQUE constraint on ext did not come through")
	}
}

// A server killed in the middle of the copy, its WAL and connections left
// as they were, gives the copy up when it starts again: no index of it has a
// name that the upgrade looks for, and the upgrade begins a new one.
func TestIndexSwapStartsOverAfterKillMidCopy(t *testing.T) {
	ctx := context.Background()
	path := swapSteadyRegistry(t)
	released := copyReleased(t, path)

	killed, err := openOnline(path)
	if err != nil {
		t.Fatal(err)
	}
	// The process dies, so nothing of this handle runs again; its
	// connections close at the end of the test as the kernel would.
	t.Cleanup(func() { killed.Close() })
	SwapEveryTable(ctx, killed)
	resumeOnline(t, killed)
	n := 0
	for {
		if key, err := onlineTurn(killed, time.Now()); key == "" || err != nil {
			t.Fatalf("the swap ended before the kill (%q, %v)", key, err)
		}
		n++
		if err := swapSteadyWrite(ctx, killed, n); err != nil {
			t.Fatal(err)
		}
		if cursor, copied, ok := swapCursor(t, killed, "swapsteady"); ok && cursor > 0 && !copied {
			break
		}
	}
	progress := OnlineUpgrade(ctx, killed).Step.Progress
	if progress == nil || progress.RowsDone <= 0 || progress.SinceOpen {
		t.Fatalf("the first committed copy turn did not report its progress: %+v", progress)
	}

	db := mustOpenOnline(t, path)
	if _, _, ok := swapCursor(t, db, "swapsteady"); ok {
		t.Fatal("the copy goes on after the restart")
	}
	if got := onlineCount(t, db, `SELECT COUNT(*) FROM sqlite_schema WHERE type='index' AND name='swapsteady_note'`); got != 0 {
		t.Fatal("the copy still has the name of the new index")
	}
	SwapEveryTable(ctx, db)
	resumeOnline(t, db)
	writes := n
	drainOnline(t, db, func(int) {
		writes++
		if err := swapSteadyWrite(ctx, db, writes); err != nil {
			t.Fatal(err)
		}
	})
	if status := OnlineUpgrade(ctx, db); status.Pending() || status.Done != 1 {
		t.Fatalf("the upgrade ended at %+v", status)
	}
	wantApplied(t, db, "swapsteady", 2, true)
	wantSameRows(t, db, "swapsteady", "swapsteady_shadow", "id, ext, grp, score, note")
	wantNoSwapLeft(t, db, "swapsteady")
	wantIntegrity(t, db)
	wantSchemaOfOffline(t, db, released)
}

// A copy that is needed goes on after a restart where it stopped. One without a
// measurement, as beta 10 began them, or of another schema is given up, and the
// indexes are then built in place.
func TestIndexSwapGoesOnAfterARestartWhenItIsNeeded(t *testing.T) {
	for _, tc := range []struct {
		name, plan string // what the earlier start left in the plan
		goesOn     bool
	}{
		{"needed", `json_set(plan,'$.hold',1e12)`, true},
		{"not measured", `json_remove(plan,'$.hold','$.schema')`, false},
		{"fast enough in place", `json_set(plan,'$.hold',1)`, false},
		{"another schema", `json_set(plan,'$.hold',1e12,'$.schema','older')`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			path := swapSteadyRegistry(t)
			killed, err := openOnline(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { killed.Close() })
			SwapEveryTable(ctx, killed)
			resumeOnline(t, killed)
			var before int64
			for {
				if key, err := onlineTurn(killed, time.Now()); key == "" || err != nil {
					t.Fatalf("the swap ended before the kill (%q, %v)", key, err)
				}
				if cursor, copied, ok := swapCursor(t, killed, "swapsteady"); ok && cursor > 0 && !copied {
					before = int64(cursor)
					break
				}
			}
			if _, err := killed.ExecContext(ctx, `UPDATE swapsteady_swap_state SET plan=`+tc.plan); err != nil {
				t.Fatal(err)
			}

			// Both handles share the gate of the file. The new start knows
			// nothing of the first one but what the database says.
			gateOfDB(ctx, killed).swaps.everyTable.Store(false)
			db := mustOpenOnline(t, path)
			resumeOnline(t, db)
			if _, err := onlineTurn(db, time.Now()); err != nil {
				t.Fatal(err)
			}
			cursor, _, ok := swapCursor(t, db, "swapsteady")
			if ok != tc.goesOn || ok && int64(cursor) <= before {
				t.Fatalf("after the restart: copy there %t at %d, was at %d", ok, cursor, before)
			}
			drainOnline(t, db, nil)
			if status := OnlineUpgrade(ctx, db); status.Pending() {
				t.Fatalf("the upgrade ended at %+v", status)
			}
			wantApplied(t, db, "swapsteady", 2, true)
			wantNoSwapLeft(t, db, "swapsteady")
			wantIntegrity(t, db)
		})
	}
}

// A table replaced while a swap copies it (the catalogue's tier swap moves
// catalog_titles' triggers to its replacement and leaves the mirror ones
// behind) is copied again from the replacement, not swapped back.
func TestIndexSwapStartsOverWhenTheTableIsReplaced(t *testing.T) {
	ctx := context.Background()
	path := swapSteadyRegistry(t)
	db := mustOpenOnline(t, path)
	SwapEveryTable(ctx, db)
	resumeOnline(t, db)
	for {
		if key, err := onlineTurn(db, time.Now()); key == "" || err != nil {
			t.Fatalf("the swap ended before the replacement (%q, %v)", key, err)
		}
		if cursor, _, ok := swapCursor(t, db, "swapsteady"); ok && cursor > 0 {
			break
		}
	}
	// Replace the table by a copy without a quarter of its rows, as a tier
	// swap does: the same definition (a rename writes the name quoted, as
	// the table's was) and indexes, the triggers moved but the swap's own.
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	create := onlineSchemaSQL(t, db, "table", "swapsteady")
	triggerSQL := onlineSchemaSQL(t, db, "trigger", "swapsteady_scored")
	indexes := []string{onlineSchemaSQL(t, db, "index", "swapsteady_grp")}
	for _, statement := range []string{
		`PRAGMA legacy_alter_table=ON`,
		`BEGIN IMMEDIATE`,
		strings.Replace(create, `"swapsteady"`, "swapsteady_keep", 1),
		`INSERT INTO swapsteady_keep SELECT * FROM swapsteady WHERE id%4<>1`,
		`DELETE FROM swapsteady_shadow WHERE id%4=1`,
		`ALTER TABLE swapsteady RENAME TO swapsteady_old`,
		`ALTER TABLE swapsteady_keep RENAME TO swapsteady`,
		`DROP TABLE swapsteady_old`,
		indexes[0],
		triggerSQL,
		`COMMIT`,
		`PRAGMA legacy_alter_table=OFF`,
	} {
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			t.Fatalf("%.60s: %v", statement, err)
		}
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if got := onlineSchemaSQL(t, db, "table", "swapsteady"); got != create {
		t.Fatalf("the replacement's definition is %q, the table's was %q", got, create)
	}
	drainOnline(t, db, nil)
	if status := OnlineUpgrade(ctx, db); status.Pending() {
		t.Fatalf("the upgrade ended at %+v", status)
	}
	wantSameRows(t, db, "swapsteady", "swapsteady_shadow", "id, ext, grp, score, note")
	if got := indexSQL(t, db, "swapsteady_note"); !strings.Contains(got, " ON swapsteady(") {
		t.Errorf("swapsteady_note is %q", got)
	}
	wantNoSwapLeft(t, db, "swapsteady")
	wantIntegrity(t, db)
}

// A table that an FTS5 table indexes as its external content is swapped
// like any other: the FTS table names it and its rowids, which the swap
// keeps, and its triggers come back. The full-text index still matches the
// table, and a search finds what the table holds.
func TestIndexSwapKeepsExternalContentFTS(t *testing.T) {
	ctx := context.Background()
	onlineTestRegistry(t)
	Register("swapfts", 1, `
		CREATE TABLE swapfts(id INTEGER PRIMARY KEY, title TEXT NOT NULL, year INTEGER NOT NULL);
		CREATE VIRTUAL TABLE swapfts_fts USING fts5(title, content='swapfts', content_rowid='id');
		CREATE TRIGGER swapfts_ai AFTER INSERT ON swapfts BEGIN
			INSERT INTO swapfts_fts(rowid, title) VALUES (new.id, new.title);
		END;
		CREATE TRIGGER swapfts_ad AFTER DELETE ON swapfts BEGIN
			INSERT INTO swapfts_fts(swapfts_fts, rowid, title) VALUES ('delete', old.id, old.title);
		END;
		CREATE TRIGGER swapfts_au AFTER UPDATE OF title ON swapfts BEGIN
			INSERT INTO swapfts_fts(swapfts_fts, rowid, title) VALUES ('delete', old.id, old.title);
			INSERT INTO swapfts_fts(rowid, title) VALUES (new.id, new.title);
		END;`)
	path := releasedDatabase(t, `
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<25000)
		INSERT INTO swapfts(id, title, year) SELECT i, 'title '||i||CASE i%7 WHEN 0 THEN ' harbour' ELSE ' meadow' END, 1950+i%70 FROM n;`)
	Register("swapfts", 2, `CREATE INDEX swapfts_year ON swapfts(year, title);`)
	released := copyReleased(t, path)

	db := mustOpenOnline(t, path)
	SwapEveryTable(ctx, db)
	resumeOnline(t, db)
	write := 0
	drainOnline(t, db, func(int) {
		write++
		for _, statement := range []string{
			fmt.Sprintf(`INSERT INTO swapfts(title, year) VALUES('late %d harbour', 2024)`, write),
			fmt.Sprintf(`UPDATE swapfts SET title='renamed %d harbour' WHERE id=%d`, write, write*311%25000+1),
			fmt.Sprintf(`DELETE FROM swapfts WHERE id=%d`, write*733%25000+1),
		} {
			if _, err := db.ExecContext(ctx, statement); err != nil {
				t.Fatalf("client write: %v", err)
			}
		}
	})
	if status := OnlineUpgrade(ctx, db); status.Pending() {
		t.Fatalf("the upgrade ended at %+v", status)
	}
	st := swapStatsOf(t, db, "swapfts")
	if st.Turns == 0 {
		t.Fatal("the table was not swapped")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO swapfts_fts(swapfts_fts, rank) VALUES('integrity-check', 1)`); err != nil {
		t.Errorf("the full-text index no longer matches the table: %v", err)
	}
	if a, b := onlineCount(t, db, `SELECT COUNT(*) FROM swapfts_fts WHERE swapfts_fts MATCH 'harbour'`), onlineCount(t, db, `SELECT COUNT(*) FROM swapfts WHERE title LIKE '%harbour%'`); a != b {
		t.Errorf("a search finds %d rows of the table's %d", a, b)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO swapfts(title, year) VALUES('after the swap', 2025)`); err != nil {
		t.Fatal(err)
	}
	if n := onlineCount(t, db, `SELECT COUNT(*) FROM swapfts_fts WHERE swapfts_fts MATCH 'after'`); n != 1 {
		t.Errorf("a row written after the swap is found %d times", n)
	}
	wantNoSwapLeft(t, db, "swapfts")
	wantIntegrity(t, db)
	wantSchemaOfOffline(t, db, released)
}

func onlineSchemaSQL(t *testing.T, db *sql.DB, kind, name string) string {
	t.Helper()
	var statement string
	if err := db.QueryRowContext(context.Background(), `SELECT sql FROM sqlite_schema WHERE type=? AND name=?`, kind, name).Scan(&statement); err != nil {
		t.Fatalf("%s %s: %v", kind, name, err)
	}
	return statement
}

// A new unique index on a large table is built in place, never by a swap:
// the copy would keep one row of each duplicate the index refuses. With
// duplicates the build fails and every row stays.
func TestUniqueIndexIsBuiltInPlace(t *testing.T) {
	ctx := context.Background()
	onlineTestRegistry(t)
	Register("swapuniq", 1, `CREATE TABLE swapuniq(id INTEGER PRIMARY KEY, code TEXT NOT NULL, year INTEGER NOT NULL);`)
	path := releasedDatabase(t, `
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<25000)
		INSERT INTO swapuniq(id, code, year) SELECT i, 'c'||(CASE WHEN i%5000=0 THEN 1 ELSE i END), 1950+i%70 FROM n;`)
	db := mustOpenOnline(t, path)
	SwapEveryTable(ctx, db)
	index := SQLiteIndex{Name: "swapuniq_code", DDL: `CREATE UNIQUE INDEX swapuniq_code ON swapuniq(code)`}
	build := func() error {
		for range 100 {
			done, _, err := buildIndexTurnIf(ctx, db, index, nil)
			if err != nil || done {
				return err
			}
		}
		t.Fatal("the build did not finish in 100 turns")
		return nil
	}
	if err := build(); err == nil {
		t.Fatal("a unique index over duplicates was built")
	}
	if n := onlineCount(t, db, `SELECT COUNT(*) FROM swapuniq`); n != 25000 {
		t.Fatalf("the failed build left %d of 25000 rows", n)
	}
	if _, err := db.ExecContext(ctx, `UPDATE swapuniq SET code='c'||id WHERE id%5000=0`); err != nil {
		t.Fatal(err)
	}
	if err := build(); err != nil {
		t.Fatalf("build the unique index: %v", err)
	}
	if indexSQL(t, db, "swapuniq_code") == "" {
		t.Fatal("the unique index is not there")
	}
	for _, st := range OnlineTableSwaps(ctx, db) {
		if st.Table == "swapuniq" {
			t.Errorf("the unique index was built by a swap of %d turns", st.Turns)
		}
	}
	wantNoSwapLeft(t, db, "swapuniq")
	wantIntegrity(t, db)
}

// The first index of a large table is built in place and times it; the next
// is built by a swap only when that says it would hold the writer too long.
func TestSwapOnlyWhenABuildWouldHoldTheWriter(t *testing.T) {
	g := &writeGate{}
	const rows = 1_000_000
	if g.swapsForIndex("titles", rows) {
		t.Fatal("a table nothing was built on yet is swapped")
	}
	// 3.4 million titles took 25 s on a fast machine. A disk ten times slower still
	// builds in place: the copy would take it days.
	g.noteIndexHold("titles", rows, 75*time.Second)
	if g.swapsForIndex("titles", 4*rows) {
		t.Fatal("a build that would hold the writer for five minutes is swapped")
	}
	if !g.swapsForIndex("titles", 20*rows) {
		t.Fatal("a build that would hold the writer for 25 minutes is not swapped")
	}
	if g.swapsForIndex("credits", 20*rows) {
		t.Fatal("one table's build decides for another")
	}
}

// A long build waits while somebody is watching, but not for ever, and a short
// one does not.
func TestLongIndexBuildsWaitForViewers(t *testing.T) {
	g := &writeGate{}
	start := time.Now()
	if g.putOffForViewers("", "titles", "an_index", 4_000_000, start) {
		t.Fatal("waits although nobody can tell who is watching")
	}
	watching := true
	hook := func() bool { return watching }
	g.watching.Store(&hook)
	if g.putOffForViewers("", "titles", "an_index", 100_000, start) {
		t.Error("a short build waits")
	}
	g.noteIndexHold("titles", 1_000_000, 2*time.Second)
	for after, want := range map[time.Duration]bool{0: true, viewersWait - time.Minute: true, viewersWait: false, 2 * viewersWait: false} {
		if after == 0 && !g.putOffForViewers("", "titles", "an_index", 4_000_000, start) {
			t.Error("a long build does not wait for viewers")
		}
		g.swaps.putOff = start
		if got := g.putOffForViewers("", "titles", "an_index", 4_000_000, start.Add(after)); got != want {
			t.Errorf("after %s: waits %t", after, got)
		}
	}
	watching = false
	if g.putOffForViewers("", "titles", "an_index", 4_000_000, start) {
		t.Error("waits although nobody is watching")
	}
}

// Putting work off is no failure, and it comes back.
func TestWorkPutOffIsNoFailure(t *testing.T) {
	db := mustOpenOnline(t, swapSteadyRegistry(t))
	w := onlineWorkOf(db)
	key := "store_test put off"
	queueOnlineUnit(db, key, func(context.Context, *sql.DB) (bool, error) { return true, nil }, false)
	w.finish(key, false, fmt.Errorf("build: %w", errOnlinePutOff))
	w.mu.Lock()
	defer w.mu.Unlock()
	if wait := time.Until(w.retryAt[key]); w.failed[key] != 0 || w.failure[key] != nil || wait <= 0 || wait > viewersPoll || !slices.Contains(w.order, key) {
		t.Errorf("failed %d (%v), next try in %s", w.failed[key], w.failure[key], wait)
	}
}

// A copy an earlier release began with an index this one retired is given up,
// not finished, and what it held is dropped; the table itself is untouched.
func TestIndexSwapGivesUpACopyWithARetiredIndex(t *testing.T) {
	ctx := context.Background()
	db := mustOpenOnline(t, swapSteadyRegistry(t))
	SwapEveryTable(ctx, db)
	resumeOnline(t, db)
	for range 3 {
		if _, err := onlineTurn(db, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if !tableExists(t, db, "swapsteady_swap") {
		t.Fatal("the swap did not begin")
	}
	rows := swapRows(t, db, "swapsteady")
	retiredIndexMu.Lock()
	retiredIndexes[SQLite]["swapsteady_grp"] = true
	retiredIndexMu.Unlock()
	t.Cleanup(func() {
		retiredIndexMu.Lock()
		delete(retiredIndexes[SQLite], "swapsteady_grp")
		retiredIndexMu.Unlock()
	})
	if _, err := onlineTurn(db, time.Now()); err != nil {
		t.Fatal(err)
	}
	if tableExists(t, db, "swapsteady_swap") {
		t.Fatal("the outdated copy is still being filled")
	}
	drainOnline(t, db, nil)
	if status := OnlineUpgrade(ctx, db); status.Pending() {
		t.Fatalf("the upgrade ended at %+v", status)
	}
	if got := swapRows(t, db, "swapsteady"); got != rows {
		t.Fatalf("the table has %d rows, had %d", got, rows)
	}
	wantNoSwapLeft(t, db, "swapsteady")
	wantIntegrity(t, db)
}

func swapRows(t *testing.T, db *sql.DB, table string) (n int) {
	t.Helper()
	if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM `+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
