package app

import (
	"bufio"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// An online upgrade is the offline upgrade, from any release.
//
// The online plan (store/online_upgrade.go, and RunDeferredPostgresIndexes on
// PostgreSQL) applies to every older database, not only to the previous
// release that TestOnlineUpgradeMatchesOfflineUpgrade starts from. From an
// older release far more is pending, and migrations meet that never met from
// beta 7: an index-only migration that the online plan leaves for after the
// server listens, followed by a migration that drops its index or its table
// before the server listens. These tests upgrade each older release we hold a
// fixture of both ways and require the same database: every table, index
// (with its statement), trigger and view, every receipt, and on SQLite the
// rows the backfills write.
//
// The releases:
//
//   - v0.2.48: testdata/prism-upgrade, that release's own migration SQL.
//   - v0.2.51 (released main 4588b989, the base the v0.3 line upgraded
//     from): testdata/main-upgrade, likewise.
//   - v0.3.0 and v0.3.5: on SQLite, the migration level each release
//     recorded in the header of its logical backup (testdata/logical), built
//     through this build's migrations up to that level, as beta7Library
//     builds beta 7. On PostgreSQL, the schema the release's own code created
//     (testdata/release-postgres): PostgreSQL checks what a migration names
//     when it runs, and a migration edited since the release names what the
//     release did not have yet (viewer_policy/1 names allowed_libraries,
//     which auth/9 renamed from allowed_sections after v0.3.5).
//   - v0.4.1, on SQLite: the database the release's own code created
//     (testdata/release-sqlite).
//   - v0.4.2-beta.7, on PostgreSQL (SQLite has its own test).

type olderRelease struct {
	name string
	// sqlite returns a data directory holding only the release's closed
	// database, with a library in it.
	sqlite func(t *testing.T) string
	// postgres builds the release's schema, with a library in it, in the
	// empty schema url selects.
	postgres func(t *testing.T, url string)
}

func olderReleases() []olderRelease {
	ceilingRelease := func(name string, ceiling func(t *testing.T) map[string]int) olderRelease {
		return olderRelease{
			name: name,
			sqlite: func(t *testing.T) string {
				return ceilingLibrary(t, ceiling(t))
			},
			postgres: func(t *testing.T, url string) {
				db := openPostgresURL(t, url)
				defer db.Close()
				seedInTx(t, db, func(q sqlQuery) {
					applyReleasePostgres(t, q, name)
					seedOlderLibrary(t, q, true)
				})
			},
		}
	}
	return []olderRelease{
		{
			name: "v0.2.48",
			sqlite: func(t *testing.T) string {
				dir := t.TempDir()
				buildDeliveredDB(t, dir, func(q sqlQuery) { seedOlderLibrary(t, q, true) })
				return dir
			},
			postgres: func(t *testing.T, url string) {
				db := openPostgresURL(t, url)
				defer db.Close()
				seedInTx(t, db, func(q sqlQuery) {
					applyDelivered9503(t, q, store.Postgres)
					seedDeliveredRows(t, q)
					seedOlderLibrary(t, q, true)
				})
			},
		},
		{
			name: "v0.2.51",
			sqlite: func(t *testing.T) string {
				dir := t.TempDir()
				db := openSQLiteRW(t, filepath.Join(dir, "ether.db"))
				seedInTx(t, db, func(q sqlQuery) {
					applyReleasedMain(t, q, store.SQLite)
					seedOlderLibrary(t, q, true)
				})
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
				return dir
			},
			postgres: func(t *testing.T, url string) {
				db := openPostgresURL(t, url)
				defer db.Close()
				seedInTx(t, db, func(q sqlQuery) {
					applyReleasedMain(t, q, store.Postgres)
					seedOlderLibrary(t, q, true)
				})
			},
		},
		ceilingRelease("v0.3.0", func(t *testing.T) map[string]int { return logicalBackupCeiling(t, "v0.3.0") }),
		ceilingRelease("v0.3.5", func(t *testing.T) map[string]int { return logicalBackupCeiling(t, "v0.3.5") }),
		{
			name: "v0.4.1",
			sqlite: func(t *testing.T) string {
				dir := releaseDatabase(t, "v0.4.1")
				db := openSQLiteRW(t, filepath.Join(dir, "ether.db"))
				seedInTx(t, db, func(q sqlQuery) { seedOlderLibrary(t, q, false) })
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
				return dir
			},
		},
		{
			name: "v0.4.2-beta.7",
			postgres: func(t *testing.T, url string) {
				ctx := store.WithMigrationCeiling(context.Background(), beta7Ceiling(t))
				db, _, err := store.OpenWith(ctx, store.Options{URL: url, Logger: quietLog()})
				if err != nil {
					t.Fatalf("create the beta 7 schema: %v", err)
				}
				defer db.Close()
				// collections/20 dropped collections_specs.enabled.
				seedInTx(t, db, func(q sqlQuery) { seedOlderLibrary(t, q, false) })
			},
		},
	}
}

func TestOnlineUpgradeFromOlderReleasesMatchesOffline(t *testing.T) {
	olderReleasesMatchOffline(t, false)
}

// The same, with every index the online upgrade builds on a table that has
// rows given to it by a table swap (store.SwapEveryTable): the swapped
// tables, catalog_titles among them, end with the offline upgrade's
// definition, indexes, triggers and the views that read them, and its rows.
func TestOnlineUpgradeFromOlderReleasesBySwapsMatchesOffline(t *testing.T) {
	olderReleasesMatchOffline(t, true)
}

// An upgrade that is stopped again and again, wherever it is, and goes on from
// what is on disk then, online or offline, ends as one that was never stopped.
// The first run stops after its first turn, the next a few turns later, and so
// on: every kind of step is stopped before, between and after its turns, and a
// step that starts over has the turns to finish in the end. Every stop leaves
// the files as a killed process does: the database with its log, and whatever
// lies beside it. After every restart, and between turns that follow it, a new
// title and a changed one are saved, and a search finds both.
func TestUpgradeFromOlderReleasesStoppedAnywhereMatchesOffline(t *testing.T) {
	stopped := errors.New("stopped")
	releases := map[string]olderRelease{}
	for _, release := range olderReleases() {
		releases[release.name] = release
	}
	for _, start := range []struct {
		name, release string
		// left puts the database, closed, in a state that something
		// unfinished left it in before the upgrade.
		left func(t *testing.T, dir string, upgraded *sql.DB)
		// step is how many turns more each run has than the one before.
		step int
	}{
		// The oldest and the newest: their upgrades have every step between.
		{name: "v0.2.48", release: "v0.2.48", step: 5},
		{name: "v0.4.1", release: "v0.4.1", step: 3},
		{name: "search begun by an earlier beta", release: "v0.4.1", step: 5, left: searchBegunByBeta},
		{name: "tier migration paused while it copies", release: "v0.4.1", step: 11, left: func(t *testing.T, dir string, _ *sql.DB) { pauseTierMigration(t, dir, false) }},
		{name: "tier migration paused after the exchange", release: "v0.4.1", step: 11, left: func(t *testing.T, dir string, _ *sql.DB) { pauseTierMigration(t, dir, true) }},
		{name: "table rebuild given up by an earlier beta", release: "v0.4.1", step: 11, left: abandonTableSwap},
	} {
		t.Run(start.name, func(t *testing.T) {
			t.Parallel()
			dir := releases[start.release].sqlite(t)
			reference := copyDatabase(t, dir)
			offline := func(dir string) *sql.DB {
				options := serverStoreOptions(false)
				options.DataDir, options.Logger = dir, quietLog()
				db, _, err := store.OpenWith(t.Context(), options)
				if err != nil {
					t.Fatalf("offline upgrade: %v", err)
				}
				return db
			}
			want := offline(reference)
			defer want.Close()
			if start.left != nil {
				start.left(t, dir, want)
			}
			saveDuringUpgrade(t, want)(true)
			same := func(how string, db *sql.DB) {
				t.Helper()
				defer db.Close()
				t.Run(how, func(t *testing.T) {
					assertSameReceipts(t, db, want)
					assertSameSchema(t, upgradedSchema(t, db), upgradedSchema(t, want))
					assertSameBackfilledRows(t, db, want)
					if left := queryLines(t, db, `SELECT name FROM sqlite_schema WHERE name='store_side_files' UNION ALL SELECT component||'/'||version FROM schema_migration_progress`); left != "" {
						t.Errorf("left behind: %s", left)
					}
				})
			}
			// An offline tool may be the first to open it.
			atOnce := offline(killedDatabase(t, dir))
			saveDuringUpgrade(t, atOnce)(true)
			same("offline at once", atOnce)
			for stops, turns := 0, 1; ; stops, turns = stops+1, turns+start.step {
				if stops%2 == 1 {
					// A start that ends before anything runs.
					openAsServer(t, dir).Close()
				}
				db := openAsServer(t, dir)
				save := saveDuringUpgrade(t, db)
				save(true)
				var image string
				left := turns
				err := store.FinishOnlineUpgrade(store.WithOnlineTurn(t.Context(), func() error {
					// The turns after a restart have what it found to put right.
					if turns-left < 6 || left%5 == 0 {
						save(false)
					}
					if left--; left > 0 {
						return nil
					}
					image = killedDatabase(t, dir)
					return stopped
				}), db)
				if err == nil {
					same(fmt.Sprintf("after %d stops", stops), db)
					break
				}
				// The system closes what a killed process had open.
				store.AbandonOnlineUpgrade(t.Context(), db)
				db.Close()
				if !errors.Is(err, stopped) {
					t.Fatalf("after %d stops: %v", stops, err)
				}
				dir = image
				if stops%2 == 0 {
					// An offline tool finds the same files.
					same(fmt.Sprintf("offline after %d stops", stops+1), offline(killedDatabase(t, dir)))
				}
			}
		})
	}
}

// searchBegunByBeta leaves the database in dir as a beta did that was stopped
// after the first batch of its own fill of stored search: with 256 titles
// stored, both cursors at the last of them, and the rest owed. One of the 256
// is the title saveDuringUpgrade adds: a fill that starts over comes to the
// very same cursor.
func searchBegunByBeta(t *testing.T, dir string, _ *sql.DB) {
	t.Helper()
	ctx := t.Context()
	db := openAsServer(t, dir)
	defer db.Close()
	// This fixture represents work after the server finishes its safety copy.
	// Without a reflink, that copy also keeps checkpoints fenced until done.
	if err := store.FinishUpgradeSnapshot(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := catalog.BackfillSQLiteStoredSearch(ctx, db, nil); err != nil {
		t.Fatal(err)
	}
	const last = `(SELECT MAX(key) FROM (SELECT key FROM catalog_titles ORDER BY key LIMIT 255))`
	for _, statement := range []string{
		`DELETE FROM catalog_search_postings WHERE key>` + last,
		`DELETE FROM catalog_search_lexemes WHERE key>` + last,
		`UPDATE catalog_search_lexicon_progress SET last_key=` + last + `,pending=1`,
		`UPDATE schema_migration_progress SET cursor=CAST(` + last + ` AS TEXT) WHERE component='catalog_stored_search_lexicon' AND version=1`,
	} {
		res, err := db.ExecContext(ctx, statement)
		if err != nil {
			t.Fatal(err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			t.Fatalf("%q changed nothing", statement)
		}
	}
	if err := store.CheckpointFull(ctx, db); err != nil {
		t.Fatal(err)
	}
}

// abandonTableSwap leaves the database in dir as a beta did that was stopped
// right after it gave up rebuilding catalog_titles: the copy is on its way out,
// and its indexes, under their final names, are those the upgrade still has to
// build.
func abandonTableSwap(t *testing.T, dir string, upgraded *sql.DB) {
	t.Helper()
	db := openSQLiteRW(t, filepath.Join(dir, "ether.db"))
	defer db.Close()
	exec := func(statement string) {
		t.Helper()
		if _, err := db.Exec(statement); err != nil {
			t.Fatalf("%.80s: %v", statement, err)
		}
	}
	var table string
	if err := upgraded.QueryRow(`SELECT sql FROM sqlite_schema WHERE type='table' AND name='catalog_titles'`).Scan(&table); err != nil {
		t.Fatal(err)
	}
	exec(strings.Replace(table, "catalog_titles", "catalog_titles_swap_retired", 1))
	exec(`INSERT INTO catalog_titles_swap_retired(key,type,title,sort_title) SELECT key,type,title,sort_title FROM catalog_titles`)
	rows, err := upgraded.Query(`SELECT name,sql FROM sqlite_schema WHERE type='index' AND tbl_name='catalog_titles' AND sql IS NOT NULL`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	held := 0
	for rows.Next() {
		var name, statement string
		if err := rows.Scan(&name, &statement); err != nil {
			t.Fatal(err)
		}
		var there bool
		if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name=?)`, name).Scan(&there); err != nil {
			t.Fatal(err)
		}
		if !there {
			exec(regexp.MustCompile(`(?i)\bON\s+"?catalog_titles"?(\s|\()`).ReplaceAllString(statement, "ON catalog_titles_swap_retired$1"))
			held++
		}
	}
	if err := rows.Err(); err != nil || held < 5 {
		t.Fatalf("the copy holds %d names of new indexes, %v", held, err)
	}
}

// pauseTierMigration leaves the database in dir as the owner's pause of a tier
// migration does (catalog/tier_swap.go): with the copy of catalog_titles filled
// beside it, or, exchanged, in its place. Then its indexes have temporary names
// and the old table, still there, has the real ones.
func pauseTierMigration(t *testing.T, dir string, exchanged bool) {
	t.Helper()
	db := openSQLiteRW(t, filepath.Join(dir, "ether.db"))
	defer db.Close()
	db.SetMaxOpenConns(1)
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := db.Exec(statement, args...); err != nil {
			t.Fatalf("%.80s: %v", statement, err)
		}
	}
	type object struct{ Name, SQL string }
	objects := func(where string) (out []object) {
		t.Helper()
		rows, err := db.Query(`SELECT name,sql FROM sqlite_schema WHERE sql IS NOT NULL AND ` + where + ` ORDER BY name`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var o object
			if err := rows.Scan(&o.Name, &o.SQL); err != nil {
				t.Fatal(err)
			}
			out = append(out, o)
		}
		return out
	}
	beside := func(sql, name string) string {
		// The copy's statement: another name for the object, the copy for the table.
		sql = strings.Replace(sql, name, "tierkeep_"+name, 1)
		return regexp.MustCompile(`(?i)\bON\s+"?catalog_titles"?(\s|\()`).ReplaceAllString(sql, "ON catalog_titles_keep$1")
	}
	// One index is newer than the copy: only the old table has it.
	indexes := objects(`type='index' AND tbl_name='catalog_titles' AND name<>'catalog_titles_shuffle_order'`)
	triggers := objects(`type='trigger' AND tbl_name='catalog_titles'`)
	exec(strings.Replace(objects(`name='catalog_titles'`)[0].SQL, "catalog_titles", "catalog_titles_keep", 1))
	exec(strings.Replace(objects(`name='catalog_titles_fts'`)[0].SQL, "catalog_titles_fts", "catalog_titles_fts_keep", 1))
	for _, trigger := range triggers {
		if strings.Contains(trigger.SQL, "catalog_titles_fts") {
			exec(strings.ReplaceAll(beside(trigger.SQL, trigger.Name), "catalog_titles_fts", "catalog_titles_fts_keep"))
		}
	}
	for _, index := range indexes {
		exec(beside(index.SQL, index.Name))
	}
	var columns string
	if err := db.QueryRow(`SELECT group_concat(name) FROM pragma_table_info('catalog_titles')`).Scan(&columns); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO catalog_titles_keep(` + columns + `) SELECT ` + columns + ` FROM catalog_titles`)
	exec(`CREATE TRIGGER catalog_tier_capture_delete AFTER DELETE ON catalog_titles BEGIN DELETE FROM catalog_titles_keep WHERE key=old.key; END`)
	raw, err := json.Marshal(indexes)
	if err != nil {
		t.Fatal(err)
	}
	meta := map[string]string{"tier_migrate_armed": "1", "tier_migrate_paused": "1", "tier_migrate_indexes": string(raw),
		"tier_migrate_phase": "copy", "tier_migrate_cursor": "0"}
	if exchanged {
		meta["tier_migrate_phase"], meta["tier_migrate_unpinned"] = "cleanup", "1"
		exec(`PRAGMA legacy_alter_table=ON`)
		for _, trigger := range objects(`type='trigger' AND tbl_name IN ('catalog_titles','catalog_titles_keep')`) {
			exec(`DROP TRIGGER ` + trigger.Name)
		}
		for _, names := range [][2]string{{"catalog_titles", "catalog_titles_tierold"}, {"catalog_titles_keep", "catalog_titles"},
			{"catalog_titles_fts", "catalog_titles_fts_tierold"}, {"catalog_titles_fts_keep", "catalog_titles_fts"}} {
			exec(`ALTER TABLE ` + names[0] + ` RENAME TO ` + names[1])
		}
		for _, trigger := range triggers {
			exec(trigger.SQL)
		}
		exec(`PRAGMA legacy_alter_table=OFF`)
	}
	for k, v := range meta {
		exec(`INSERT INTO catalog_meta(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, k, v)
	}
}

// saveDuringUpgrade returns a function that saves a new movie and a changed one,
// each time the same, and with search set requires a search to find both.
func saveDuringUpgrade(t *testing.T, db *sql.DB) func(search bool) {
	t.Helper()
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	c, err := catalog.New(db, nil, config.Catalog{}, quietLog())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	c.SetNow(func() time.Time { return now })
	var changed int64
	if err := db.QueryRow(`SELECT MIN(key) FROM catalog_titles WHERE type='movie'`).Scan(&changed); err != nil {
		t.Fatal(err)
	}
	titles := []core.Title{
		{Key: core.MovieKey(990001), Title: "Quokka Lighthouse"},
		{Key: core.RatingKey(changed), Title: "Zephyr Marmalade"},
	}
	for i := range titles {
		titles[i].Type, titles[i].Released, titles[i].Popularity = core.TypeMovie, now.AddDate(-1, 0, 0), 3
	}
	turn := 0
	return func(search bool) {
		t.Helper()
		for i, title := range titles {
			// A name of its own each time, and the lasting one after it.
			turn++
			passing := title
			passing.Title = fmt.Sprintf("Passing %d", turn%7+i)
			for _, title := range []core.Title{passing, title} {
				if err := c.UpsertTitle(t.Context(), title, true); err != nil {
					t.Fatalf("save %q during the upgrade: %v", title.Title, err)
				}
			}
			if !search {
				continue
			}
			found, err := c.Search(t.Context(), title.Title, []core.MediaType{core.TypeMovie}, 10)
			if err != nil || !slices.ContainsFunc(found, func(got core.Title) bool { return got.Key == title.Key }) {
				t.Fatalf("a search during the upgrade does not find %q: %v, %v", title.Title, found, err)
			}
		}
	}
}

// killedDatabase copies the files of the open database in dir.
func killedDatabase(t *testing.T, dir string) string {
	t.Helper()
	to := t.TempDir()
	files, err := filepath.Glob(filepath.Join(dir, "ether.db*"))
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if strings.HasSuffix(file, "-shm") || strings.HasSuffix(file, ".bak") {
			continue
		}
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(to, filepath.Base(file)), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return to
}

// A server that stops in the middle of the search fill, which has the database
// open through a file of its own, lets go of both, so that a restore or an
// installer can replace the files.
func TestServerStoppedDuringTheSearchFillClosesTheDatabase(t *testing.T) {
	var release olderRelease
	for _, r := range olderReleases() {
		if r.name == "v0.4.1" {
			release = r
		}
	}
	dir := release.sqlite(t)
	sideFiles := func() []string {
		t.Helper()
		files, err := filepath.Glob(filepath.Join(dir, "ether.db.side-*"))
		if err != nil {
			t.Fatal(err)
		}
		return files
	}
	// Stopped by its context as at a shutdown; the next start then ends it.
	for _, how := range []string{"served", "drained"} {
		db := openAsServer(t, dir)
		ctx, stop := context.WithCancel(t.Context())
		var err error
		if how == "served" {
			// Without a filesystem clone the server's other upgrade worker
			// finishes the safety copy before the search fill can start.
			if err := store.FinishUpgradeSnapshot(ctx, db); err != nil {
				stop()
				db.Close()
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() { defer close(done); store.ServeOnlineWork(ctx, db, nil) }()
			for len(sideFiles()) == 0 {
				if !store.OnlineUpgrade(ctx, db).Pending() {
					t.Fatal("the upgrade ended before its fill was seen")
				}
				time.Sleep(time.Millisecond)
			}
			stop()
			<-done
		} else {
			err = store.FinishOnlineUpgrade(ctx, db)
			stop()
		}
		if err := errors.Join(err, db.Close()); err != nil {
			t.Fatalf("%s: %v", how, err)
		}
		if left := sideFiles(); len(left) != 0 {
			t.Errorf("%s: scratch files left: %v", how, left)
		}
		if open := openFilesIn(t, dir); len(open) != 0 {
			t.Errorf("%s: still open: %v", how, open)
		}
		// Windows moves no file that is open.
		if err := os.Rename(filepath.Join(dir, "ether.db"), filepath.Join(dir, "moved.db")); err != nil {
			t.Fatalf("%s: %v", how, err)
		}
		if err := os.Rename(filepath.Join(dir, "moved.db"), filepath.Join(dir, "ether.db")); err != nil {
			t.Fatal(err)
		}
	}
}

// openFilesIn lists the files of dir this process has open, where the system
// tells: Linux does. Windows refuses to move them instead.
func openFilesIn(t *testing.T, dir string) (open []string) {
	t.Helper()
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return nil
	}
	for _, fd := range fds {
		if file, err := os.Readlink(filepath.Join("/proc/self/fd", fd.Name())); err == nil && strings.HasPrefix(file, dir+string(filepath.Separator)) {
			open = append(open, filepath.Base(file))
		}
	}
	// The one that only syncs the database file stays (store: syncedFile).
	if i := slices.Index(open, "ether.db"); i >= 0 {
		open = slices.Delete(open, i, i+1)
	}
	return open
}

func olderReleasesMatchOffline(t *testing.T, swapped bool) {
	for _, release := range olderReleases() {
		if release.sqlite == nil {
			continue
		}
		t.Run(release.name, func(t *testing.T) {
			// Each release upgrades databases of its own, in directories of
			// its own: the releases run side by side.
			t.Parallel()
			ctx := context.Background()
			onlineDir := release.sqlite(t)
			offlineDir := copyDatabase(t, onlineDir)

			// Opening as a server applies before listening only what does
			// not follow the size of the data. It must open at all: a
			// migration that runs before listening and expects what a
			// deferred one builds fails here.
			online := openAsServer(t, onlineDir)
			defer online.Close()
			if !store.OnlineUpgrade(ctx, online).Pending() {
				t.Fatal("the upgrade left nothing for after listening; the fixture no longer exercises the online plan")
			}
			if swapped {
				store.SwapEveryTable(ctx, online)
			}
			if err := store.FinishOnlineUpgrade(ctx, online); err != nil {
				t.Fatalf("finish the online upgrade: %v", err)
			}
			if status := store.OnlineUpgrade(ctx, online); status.Pending() {
				t.Fatalf("the online upgrade stopped with %d of %d steps done: %v", status.Done, status.Steps, status.Failed)
			}
			if swapped {
				wantTablesSwapped(t, online, "catalog_titles")
			} else if n := store.SchemaCommits(ctx, online); n == 0 || n > 70 {
				// Every connection of a server reads the schema again after
				// each (store/schema_group.go). One commit for each index would
				// be hundreds. Drops are cut by time, so a slow machine makes a
				// few more.
				t.Errorf("the upgrade changed the schema in %d commits, want at most 70", n)
			} else {
				t.Logf("the upgrade changed the schema in %d commits", n)
			}

			options := serverStoreOptions(false)
			options.DataDir, options.Logger = offlineDir, quietLog()
			offline, _, err := store.OpenWith(ctx, options)
			if err != nil {
				t.Fatalf("offline upgrade: %v", err)
			}
			defer offline.Close()

			assertSameReceipts(t, online, offline)
			if cursors := queryLines(t, online, `SELECT component||'/'||version FROM schema_migration_progress ORDER BY component,version`); cursors != "" {
				t.Errorf("the finished online upgrade left cursors behind:\n%s", cursors)
			}
			assertSameSchema(t, upgradedSchema(t, online), upgradedSchema(t, offline))
			assertSameBackfilledRows(t, online, offline)
			if swapped {
				assertRepairBuildsBySwap(t, online)
			}
			assertIndexRepairCompletes(t, online)
			assertIndexRepairCompletes(t, offline)
		})
	}
}

// assertRepairBuildsBySwap drops an index of catalog_titles and requires
// the missing-index repair to give it back by a table swap. (A unique index
// is built in place instead: store TestUniqueIndexIsBuiltInPlace.)
func assertRepairBuildsBySwap(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := context.Background()
	// queryLines ends each value with "|".
	plain := strings.TrimSuffix(strings.TrimSpace(queryLines(t, db, `SELECT name FROM sqlite_schema WHERE type='index' AND tbl_name='catalog_titles' AND sql IS NOT NULL AND sql NOT LIKE 'CREATE UNIQUE%' ORDER BY name LIMIT 1`)), "|")
	if plain == "" {
		t.Fatal("catalog_titles has no index to drop")
	}
	turns := 0
	for _, swap := range store.OnlineTableSwaps(ctx, db) {
		if swap.Table == "catalog_titles" {
			turns = swap.Turns
		}
	}
	if _, err := db.ExecContext(ctx, `DROP INDEX "`+plain+`"`); err != nil {
		t.Fatal(err)
	}
	assertIndexRepairCompletes(t, db)
	for _, swap := range store.OnlineTableSwaps(ctx, db) {
		if swap.Table == "catalog_titles" && swap.Turns > turns {
			return
		}
	}
	t.Errorf("the repair built %s without swapping catalog_titles", plain)
}

func TestOnlineUpgradeFromOlderReleasesMatchesOfflinePostgres(t *testing.T) {
	dsn := os.Getenv(store.TestPostgresEnv)
	if dsn == "" {
		t.Skip("ETHER_TEST_POSTGRES is not set")
	}
	for _, release := range olderReleases() {
		if release.postgres == nil {
			continue
		}
		t.Run(release.name, func(t *testing.T) {
			ctx := context.Background()
			onlineURL, offlineURL, resumedURL := postgresSchemaURL(t, dsn), postgresSchemaURL(t, dsn), postgresSchemaURL(t, dsn)
			release.postgres(t, onlineURL)
			release.postgres(t, offlineURL)
			release.postgres(t, resumedURL)

			// A server opens with the optional indexes and the chunked
			// migrations left out, and finishes them after it listens.
			// Duplicate indexes are dropped concurrently then too
			// (store.RegisterPostgresIndexDrop): the open keeps them.
			old := openPostgresURL(t, onlineURL)
			duplicates := queryLines(t, old, duplicateIndexesQuery)
			old.Close()
			online, _, err := store.OpenWith(ctx, store.Options{URL: onlineURL, Logger: quietLog(), DeferPostgresIndexes: true})
			if err != nil {
				t.Fatalf("online upgrade: %v", err)
			}
			defer online.Close()
			listening := queryLines(t, online, duplicateIndexesQuery)
			for _, name := range strings.Fields(duplicates) {
				if !strings.Contains(listening, name) {
					t.Fatalf("the open dropped %s before listening; has\n%s", name, listening)
				}
			}
			runDeferredPostgres(t, online)
			if left := queryLines(t, online, duplicateIndexesQuery); left != "" {
				t.Fatalf("the upgrade kept duplicate indexes:\n%s", left)
			}

			offline, _, err := store.OpenWith(ctx, store.Options{URL: offlineURL, Logger: quietLog()})
			if err != nil {
				t.Fatalf("offline upgrade: %v", err)
			}
			defer offline.Close()

			// A server that stops before it finishes leaves the split
			// migrations begun (store/postgres_online_split.go); an offline
			// open finishes them.
			begun, _, err := store.OpenWith(ctx, store.Options{URL: resumedURL, Logger: quietLog(), DeferPostgresIndexes: true})
			if err != nil {
				t.Fatalf("online open: %v", err)
			}
			begun.Close()
			resumed, _, err := store.OpenWith(ctx, store.Options{URL: resumedURL, Logger: quietLog()})
			if err != nil {
				t.Fatalf("offline open after an online one: %v", err)
			}
			defer resumed.Close()

			assertSameReceipts(t, online, offline)
			assertSameReceipts(t, resumed, offline)
			for _, db := range []*sql.DB{online, offline, resumed} {
				var progress sql.NullString
				if err := db.QueryRowContext(ctx, `SELECT to_regclass('schema_migration_progress')::text`).Scan(&progress); err != nil {
					t.Fatal(err)
				}
				if !progress.Valid {
					continue
				}
				if cursors := queryLines(t, db, `SELECT component||'/'||version FROM schema_migration_progress ORDER BY component,version`); cursors != "" {
					t.Errorf("a finished upgrade left cursors behind:\n%s", cursors)
				}
			}
			assertSameSchema(t, postgresUpgradedSchema(t, online), postgresUpgradedSchema(t, offline))
			assertSameSchema(t, postgresUpgradedSchema(t, resumed), postgresUpgradedSchema(t, offline))
			assertIndexRepairCompletes(t, online)
			assertIndexRepairCompletes(t, offline)
		})
	}
}

// duplicateIndexesQuery lists the indexes a PostgreSQL upgrade drops because
// another index is the same.
const duplicateIndexesQuery = `SELECT indexname FROM pg_indexes WHERE schemaname=current_schema() AND indexname IN (
	'availability_gate_title_match','collections_members_title_match','watchlist_items_title_match',
	'catalog_genres_snapshot_fold','catalog_episode_seek_sequence_by_season','state_playlists_viewer_order',
	'state_watch_played','flows_run_steps_run','plugin_item_parts_seq') ORDER BY indexname`

// runDeferredPostgres finishes what a PostgreSQL server finishes after it
// listens. The first failure ends it: RunDeferredPostgresIndexes would try a
// failed migration again for as long as it runs.
func runDeferredPostgres(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	failures := &warnings{cancel: cancel}
	store.RunDeferredPostgresIndexes(ctx, db, nil, slog.New(failures))
	if len(failures.lines) != 0 {
		t.Fatalf("a migration deferred past listening failed:\n%s", strings.Join(failures.lines, "\n"))
	}
}

// warnings collects every warning and stops the run at the first.
type warnings struct {
	cancel context.CancelFunc
	mu     sync.Mutex
	lines  []string
}

func (w *warnings) Enabled(_ context.Context, level slog.Level) bool { return level >= slog.LevelWarn }

func (w *warnings) Handle(_ context.Context, r slog.Record) error {
	line := r.Message
	r.Attrs(func(a slog.Attr) bool {
		line += fmt.Sprintf(" %s=%v", a.Key, a.Value)
		return true
	})
	w.mu.Lock()
	w.lines = append(w.lines, line)
	w.mu.Unlock()
	w.cancel()
	return nil
}

func (w *warnings) WithAttrs([]slog.Attr) slog.Handler { return w }
func (w *warnings) WithGroup(string) slog.Handler      { return w }

// assertSameReceipts requires both upgrades to have recorded the same
// migrations.
func assertSameReceipts(t *testing.T, online, offline *sql.DB) {
	t.Helper()
	const receipts = `SELECT component||'/'||version FROM schema_migrations ORDER BY component,version`
	onlineApplied, offlineApplied := strings.Fields(queryLines(t, online, receipts)), strings.Fields(queryLines(t, offline, receipts))
	for _, receipt := range offlineApplied {
		if !slices.Contains(onlineApplied, receipt) {
			t.Errorf("the online upgrade did not record %s", strings.TrimSuffix(receipt, "|"))
		}
	}
	for _, receipt := range onlineApplied {
		if !slices.Contains(offlineApplied, receipt) {
			t.Errorf("only the online upgrade recorded %s", strings.TrimSuffix(receipt, "|"))
		}
	}
}

func assertSameSchema(t *testing.T, online, offline map[string]string) {
	t.Helper()
	for _, name := range sortedKeys(offline) {
		if got, ok := online[name]; !ok {
			t.Errorf("the online upgrade did not create %s", name)
		} else if got != offline[name] {
			t.Errorf("%s differs:\nonline  %s\noffline %s", name, got, offline[name])
		}
	}
	for _, name := range sortedKeys(online) {
		if _, ok := offline[name]; !ok {
			t.Errorf("the online upgrade left %s behind", name)
		}
	}
}

// assertSameBackfilledRows compares what the upgrade's backfills and Go
// migrations write: every derived catalogue table, the catalogue's ranks and
// folds, and the browse order and card names collections/15 and /33 give
// each collection. They are functions of the library alone.
func assertSameBackfilledRows(t *testing.T, online, offline *sql.DB) {
	t.Helper()
	onlineRows, offlineRows := tableContents(t, online), tableContents(t, offline)
	tables := map[string]bool{
		"catalog_genres":                   true,
		"catalog_studios":                  true,
		"catalog_countries":                true,
		"catalog_keywords":                 true,
		"catalog_credits":                  true,
		"catalog_genre_pairs":              true,
		"catalog_person_names":             true,
		"catalog_studio_names":             false,
		"catalog_search_postings":          true,
		"catalog_search_frequency":         true,
		"catalog_search_spellings":         false,
		"catalog_search_franchise_members": false,
		"catalog_facet_ids":                false,
		"catalog_browse_tally":             false,
		"catalog_facet_tally":              false,
		"catalog_stats_tally":              false,
	}
	for _, table := range sortedKeys(tables) {
		if tables[table] && offlineRows[table] == "" {
			t.Errorf("the fixture gives %s nothing to build", table)
		}
		if onlineRows[table] != offlineRows[table] {
			t.Errorf("%s differs: %d rows after the online upgrade, %d after the offline one", table,
				lineCount(onlineRows[table]), lineCount(offlineRows[table]))
		}
	}
	for what, query := range map[string]string{
		"the ranks and folded titles of catalog_titles": `SELECT key,content_rating_rank,COALESCE(title_fold,''),COALESCE(original_title_fold,'') FROM catalog_titles ORDER BY key`,
		"the browse order and card names of collections_specs": `SELECT id,slug,spec_json,browse_group,browse_anchor,browse_rank,browse_type,browse_mode,card_name_folded,owner_user_id
			FROM collections_specs ORDER BY id`,
	} {
		got, want := queryLines(t, online, query), queryLines(t, offline, query)
		if want == "" {
			t.Errorf("the fixture gives %s nothing to build", what)
		}
		if got != want {
			t.Errorf("%s differ between the online and the offline upgrade", what)
		}
	}
}

// postgresUpgradedSchema is every column, index, constraint, trigger, view
// and function of the current schema by name, as PostgreSQL describes it,
// with the schema's own name taken out.
func postgresUpgradedSchema(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	var schema string
	if err := db.QueryRow(`SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	queries := map[string]string{
		"column": `SELECT table_name||'.'||column_name, data_type||' '||is_nullable||' '||COALESCE(column_default,'')||' '||
			COALESCE(collation_name,'')||' '||is_generated||' '||COALESCE(generation_expression,'')||' '||is_identity
			FROM information_schema.columns WHERE table_schema=current_schema()`,
		"index": `SELECT indexname, tablename||': '||indexdef FROM pg_indexes WHERE schemaname=current_schema()`,
		"constraint": `SELECT conrelid::regclass::text||'.'||conname, pg_get_constraintdef(oid)
			FROM pg_constraint WHERE connamespace=current_schema()::regnamespace`,
		"trigger": `SELECT tgrelid::regclass::text||'.'||tgname, pg_get_triggerdef(oid) FROM pg_trigger
			WHERE NOT tgisinternal AND tgrelid IN (SELECT oid FROM pg_class WHERE relnamespace=current_schema()::regnamespace)`,
		"view": `SELECT viewname, definition FROM pg_views WHERE schemaname=current_schema()`,
		// An extension's functions are the extension's, not the upgrade's.
		"function": `SELECT oid::regprocedure::text, pg_get_functiondef(oid) FROM pg_proc p WHERE pronamespace=current_schema()::regnamespace AND prokind IN ('f','p')
			AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid='pg_proc'::regclass AND d.objid=p.oid AND d.deptype='e')`,
	}
	out := map[string]string{}
	for kind, query := range queries {
		rows, err := db.Query(query)
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		for rows.Next() {
			var name, definition string
			if err := rows.Scan(&name, &definition); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			unqualified := func(s string) string {
				s = strings.ReplaceAll(s, schema+".", "")
				return strings.ReplaceAll(s, schema, "<schema>")
			}
			out[kind+" "+unqualified(name)] = schemaSpace.ReplaceAllString(unqualified(definition), " ")
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
	}
	return out
}

// logicalBackupCeiling is the migration level a release recorded in the
// header of its logical backup, as a ceiling for every component this build
// knows. A component the release did not have is new to its database.
func logicalBackupCeiling(t *testing.T, release string) map[string]int {
	t.Helper()
	released := logicalBackupLevels(t, release)
	known := store.KnownMigrations()
	ceiling := make(map[string]int, len(known))
	for component, version := range known {
		if released[component] > version {
			t.Fatalf("%s was at version %d in %s and stops at %d in this build", component, released[component], release, version)
		}
		ceiling[component] = released[component]
	}
	return ceiling
}

// logicalBackupLevels is the migration level of every component a release
// recorded in the header of its logical backup.
func logicalBackupLevels(t *testing.T, release string) map[string]int {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", "logical", release+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	lines := bufio.NewScanner(f)
	lines.Buffer(make([]byte, 0, 64<<10), 1<<20)
	if !lines.Scan() {
		t.Fatalf("%s backup has no header: %v", release, lines.Err())
	}
	var header struct {
		Format     string         `json:"format"`
		Migrations map[string]int `json:"migrations"`
	}
	if err := json.Unmarshal(lines.Bytes(), &header); err != nil {
		t.Fatal(err)
	}
	if header.Format != "ether-logical" || len(header.Migrations) == 0 {
		t.Fatalf("%s backup header is %q with %d components", release, header.Format, len(header.Migrations))
	}
	return header.Migrations
}

// releaseDump is the PostgreSQL dump of release for the schema q creates in.
// Functions that index expressions call name their schema, as the release
// wrote them; the dump has @schema@ there (generate.sh).
func releaseDump(t *testing.T, q sqlQuery, release string) string {
	t.Helper()
	dump, err := os.ReadFile(filepath.Join("testdata", "release-postgres", release+".sql"))
	if err != nil {
		t.Fatal(err)
	}
	var schema string
	if err := q.QueryRowContext(context.Background(), `SELECT quote_ident(current_schema())`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(dump), "@schema@", schema)
}

// applyReleasePostgres writes the PostgreSQL schema release created through
// its own migrations, receipts and seeded rows included, into the schema q's
// search_path selects. testdata/release-postgres/generate.sh dumped it from
// the release's tag. Its receipts must be the levels the release recorded in
// its logical backup.
func applyReleasePostgres(t *testing.T, q sqlQuery, release string) {
	t.Helper()
	ctx := context.Background()
	if _, err := q.ExecContext(ctx, releaseDump(t, q, release)); err != nil {
		t.Fatalf("create the %s schema: %v", release, err)
	}
	// Byte order, as sortedKeys sorts the backup's components, whatever the
	// database's collation: under en_US "playbackcontinuity" sorts before
	// "playback_index".
	var levels string
	if err := q.QueryRowContext(ctx, `SELECT COALESCE(string_agg(component||'='||version, ' ' ORDER BY component COLLATE "C"),'')
		FROM (SELECT component, MAX(version) AS version FROM schema_migrations GROUP BY component) AS applied`).Scan(&levels); err != nil {
		t.Fatal(err)
	}
	header := logicalBackupLevels(t, release)
	want := make([]string, 0, len(header))
	for _, component := range sortedKeys(header) {
		want = append(want, fmt.Sprintf("%s=%d", component, header[component]))
	}
	if got := strings.Fields(levels); !slices.Equal(got, want) {
		t.Fatalf("the %s dump's migrations are not the release's:\ndump   %v\nbackup %v", release, got, want)
	}
}

// ceilingLibrary creates a database through this build's migrations up to
// ceiling, with a library in it, and returns a data directory with nothing
// else in it.
func ceilingLibrary(t *testing.T, ceiling map[string]int) string {
	t.Helper()
	built := t.TempDir()
	ctx := context.Background()
	db, _, err := store.OpenWith(store.WithMigrationCeiling(ctx, ceiling),
		store.Options{DataDir: built, Logger: quietLog(), DeferPlannerStats: true})
	if err != nil {
		t.Fatalf("create the database: %v", err)
	}
	seedInTx(t, db, func(q sqlQuery) { seedOlderLibrary(t, q, true) })
	if err := store.CheckpointFull(ctx, db); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return copyDatabase(t, built)
}

func seedInTx(t *testing.T, db *sql.DB, seed func(sqlQuery)) {
	t.Helper()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	seed(tx)
	if err := tx.Commit(); err != nil {
		t.Fatalf("seed: %v", err)
	}
}

// seedOlderLibrary writes a small library through the columns every release
// since v0.2.48 has: titles with accented names, their genres, studios,
// countries, keywords and cast, and collections. That is what catalog/47
// rebuilds, what the fold, rating, search and facet backfills read, and what
// collections/15 and /33 order and fold. enabled says whether
// collections_specs still has its enabled column (before collections/20).
func seedOlderLibrary(t *testing.T, q sqlQuery, enabled bool) {
	t.Helper()
	ctx := context.Background()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := q.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("seed: %v\n%s %v", err, query, args)
		}
	}
	words := []string{"Harbor", "Lantern", "Meridian", "Orchard", "Quarry", "Sable", "Tundra", "Vesper", "Cinder", "Marrow", "Thistle"}
	ratings := []string{"", "G", "PG", "PG-13", "R", "TV-14", "TV-MA"}
	genres := []string{"Drama", "Comédie", "Mystery", "Western", "Noir", "Ciencia ficción", "Romance", "Thriller"}
	keywords := []string{"heist", "café", "small town", "über", "lighthouse", "naïve", "storm"}
	studios := []string{"Studio Nord", "Société Lumière", "Harbor Pictures", "Estudios Peña"}
	countries := []string{"US", "FR", "ES", "JP", "DE"}
	people := []string{"Zoë Ångström", "Ana Peña", "John Harbor", "Mirela Ćosić", "Lee Vesper", "Søren Kirk"}
	name := func(n int) (title, original string) {
		title = fmt.Sprintf("%s %s %d", words[n%len(words)], words[(n/len(words))%len(words)], n)
		original = title
		if n%7 == 0 {
			title = "Señor " + title
		}
		if n%9 == 0 {
			original = fmt.Sprintf("Élan %s Ærø %d", words[n%len(words)], n)
		}
		return title, original
	}
	add := func(key core.RatingKey, kind string, tmdb int64, show core.RatingKey, showTMDB int64, season, episode, n int, rating string, browsable int) {
		text, original := name(n)
		exec(`INSERT INTO catalog_titles
			(key,type,tmdb_id,show_key,show_tmdb,season,episode,title,original_title,sort_title,summary,year,released_ts,content_rating,browsable,added_at,popularity,vote_count)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			int64(key), kind, tmdb, int64(show), showTMDB, season, episode, text, original, strings.ToLower(text),
			"A "+kind+" called "+original+".", 1950+n%75, int64(315532800+n*86400), rating, browsable, int64(1700000000+n),
			float64(n%97), n%500)
	}
	facets := func(key core.RatingKey, n int) {
		k := int64(key)
		exec(`INSERT INTO catalog_genres(key,genre) VALUES (?,?),(?,?)`, k, genres[n%len(genres)], k, genres[(n+3)%len(genres)])
		exec(`INSERT INTO catalog_studios(key,studio) VALUES (?,?)`, k, studios[n%len(studios)])
		exec(`INSERT INTO catalog_countries(key,country) VALUES (?,?)`, k, countries[n%len(countries)])
		exec(`INSERT INTO catalog_keywords(key,keyword) VALUES (?,?),(?,?)`, k, keywords[n%len(keywords)], k, keywords[(n+1)%len(keywords)])
		for c := 0; c < 3; c++ {
			person := (n+c)%len(people) + 1
			exec(`INSERT INTO catalog_credits(key,person_tmdb,name,role,kind,ord) VALUES (?,?,?,?,?,?)`,
				k, int64(person), people[person-1], fmt.Sprintf("Role %d", c), "cast", c)
		}
	}
	// 280 titles: more than one chunk of the chunked backfills (the stored
	// search lexicon fills 256 titles a chunk), so the online upgrade
	// resumes one from its cursor.
	const movies, shows = 120, 40
	for i := 1; i <= movies; i++ {
		key := core.MovieKey(int64(i))
		add(key, "movie", int64(i), 0, 0, 0, 0, i, ratings[i%len(ratings)], 1)
		facets(key, i)
	}
	for i := 1; i <= shows; i++ {
		show := core.ShowKey(int64(i))
		add(show, "show", int64(i), 0, 0, 0, 0, i, ratings[i%len(ratings)], 1)
		facets(show, i)
		// A season and its episodes carry no rating of their own; the
		// rating projection gives them their show's.
		add(core.SeasonKey(int64(i), 1), "season", 0, show, int64(i), 1, 0, i, "", 0)
		for e := 1; e <= 2; e++ {
			add(core.EpisodeKey(int64(i), 1, e), "episode", 0, show, int64(i), 1, e, i*10+e, "", 0)
		}
	}
	for i, spec := range []struct {
		name    string
		enabled int
	}{{"Éclat du soir", 1}, {"Weekend picks", 1}, {"Ölmez klassiker", 0}, {"Señor Westerns", 1}} {
		doc, err := json.Marshal(map[string]any{"name": spec.name, "enabled": spec.enabled == 1, "browseInApps": true})
		if err != nil {
			t.Fatal(err)
		}
		if enabled {
			exec(`INSERT INTO collections_specs(id,slug,spec_json,enabled) VALUES (?,?,?,?)`,
				801+i, fmt.Sprintf("older-release-%d", i), string(doc), spec.enabled)
		} else {
			exec(`INSERT INTO collections_specs(id,slug,spec_json) VALUES (?,?,?)`, 801+i, fmt.Sprintf("older-release-%d", i), string(doc))
		}
	}
}

func openPostgresURL(t *testing.T, url string) *sql.DB {
	t.Helper()
	db, err := sql.Open(store.PostgresDriverName, url)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

// postgresSchemaURL creates an empty schema and returns the URL that selects
// it. The schema is dropped when the test ends.
//
// pg_trgm belongs to the database, not to a schema, and a server's own
// migrations create it in the first schema that needs it (CREATE EXTENSION
// without a schema, store.PostgresTrigramDDL). Left to them, the online
// schema would hold it: the offline schema's trigram indexes would name that
// schema's operator class, its functions would look like objects the online
// upgrade left behind, and dropping it would drop the other's indexes. So the
// extension is installed first, outside every test schema, as
// OpenTestPostgres does.
func postgresSchemaURL(t *testing.T, dsn string) string {
	t.Helper()
	if err := store.InstallTestPostgresExtensions(context.Background(), dsn); err != nil {
		t.Fatalf("install pg_trgm: %v", err)
	}
	var rnd [6]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		t.Fatal(err)
	}
	schema := "ether_older_up_" + hex.EncodeToString(rnd[:])
	admin, err := sql.Open(store.PostgresDriverName, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	if _, err := admin.ExecContext(context.Background(), `CREATE SCHEMA `+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.ExecContext(context.Background(), `DROP SCHEMA IF EXISTS `+schema+` CASCADE`)
	})
	url, err := postgresSearchPath(dsn, schema)
	if err != nil {
		t.Fatal(err)
	}
	return url
}

// assertIndexRepairCompletes checks that an upgraded database is the schema
// the index manifest describes, so the missing-index repair compares it at
// all, and that one repair pass leaves no expected index missing. (The
// PostgreSQL release fixtures were made without pg_trgm, so their search
// indexes are among what it builds, as on a server that gained pg_trgm
// after its upgrade.)
func assertIndexRepairCompletes(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := context.Background()
	if current, err := store.IndexSchemaCurrent(ctx, db); err != nil || !current {
		t.Fatalf("the upgraded schema is not current (%v): the missing-index repair would never run on it", err)
	}
	if _, err := store.RepairMissingIndexes(ctx, db, quietLog()); err != nil {
		t.Fatalf("repair missing indexes: %v", err)
	}
	if err := store.DrainOnlineWork(ctx, db); err != nil {
		t.Fatal(err)
	}
	missing, err := store.MissingIndexes(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	for _, ix := range missing {
		t.Errorf("after a repair the upgraded schema still lacks %s (%s)", ix.Name, ix.Def)
	}
	if status := store.IndexRepair(db); status.Pending() || status.Failed != "" {
		t.Errorf("repair status %+v", status)
	}
}

// wantTablesSwapped requires that db's online upgrade swapped each of want,
// and logs every table it swapped.
func wantTablesSwapped(t *testing.T, db *sql.DB, want ...string) {
	t.Helper()
	var names []string
	for _, swap := range store.OnlineTableSwaps(context.Background(), db) {
		names = append(names, swap.Table)
		if swap.Over > 0 {
			t.Errorf("%d turns of the %s swap moved more rows than their pace allowed", swap.Over, swap.Table)
		}
	}
	t.Logf("swapped: %s", strings.Join(names, " "))
	for _, table := range want {
		if !slices.Contains(names, table) {
			t.Errorf("the online upgrade did not swap %s", table)
		}
	}
}
