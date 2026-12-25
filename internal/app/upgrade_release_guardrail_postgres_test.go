package app

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The upgrade guardrail on PostgreSQL, from the releases users run.
//
// The same rule as TestUpgradeFromReleaseWorkBeforeListeningIsConstant:
// before the server listens an upgrade may change the schema and nothing
// else. A PostgreSQL server's open runs every pending migration in one
// transaction, and each lock a step takes is held until it commits, so
// writers wait for the whole of it. Starting from the schema each release's
// own code created (testdata/release-postgres), with every table filled at
// one size and at ten times that size, every step of that transaction must
// read and write the same number of rows at both sizes
// (store.AccountPostgresWork counts them, index builds and table rewrites
// included). How long each step ran is reported, never asserted.

// releaseListenDebtPostgres names, per release, the steps known to still do
// work before the server listens that follows the library's size on
// PostgreSQL. The guard fails on any other step, and on a listed step that
// no longer grows, so the list only shrinks.
var releaseListenDebtPostgres = map[string][]string{
	// Steps that still backfill rows, or build indexes that keep their place
	// (store/postgres_online_split.go), in the transaction before a
	// PostgreSQL server listens.
	"v0.4.1": {},
	"v0.4.0": {"arr_download/4", "auth/11", "availability/10", "catalog/93",
		"catalog_aired_counts/2", "catalog_bulk/3", "collections/33",
		"collections_removed_refs/1",
		"livetv/35", "livetv/37", "livetv/39", "livetv_dvr/9",
		"localmedia/12", "localmedia/15", "localmedia/16", "localmedia/24",
		"newznab/16", "onair/8", "plex/3", "plexwatch_pms/9",
		"pluginitems/55", "pluginitems/58", "pluginitems/61", "pluginitems/71",
		"problems/5",
		"state_history_projection/1", "stats/27", "stats/37", "stats_report_rollup/1", "watchlist/18",
	},
}

// postgresRowSlack is how many more rows a step may touch on the larger
// library without following its size: a step that reads a fixed number of
// rows (a settings row, a page of keys) reads the same number at both.
const postgresRowSlack = 64

// postgresSeedTimeout bounds one seed statement.
const postgresSeedTimeout = 60 * time.Second

func TestUpgradeFromReleaseWorkBeforeListeningIsConstantPostgres(t *testing.T) {
	dsn := os.Getenv(store.TestPostgresEnv)
	if dsn == "" {
		t.Skip("ETHER_TEST_POSTGRES is not set")
	}
	for _, release := range guardReleases {
		t.Run(release, func(t *testing.T) {
			small := releaseWorkBeforeListeningPostgres(t, dsn, release, 1)
			large := releaseWorkBeforeListeningPostgres(t, dsn, release, 10)
			if len(large) == 0 {
				t.Fatalf("upgrading a %s schema ran no migration before listening; the fixture no longer exercises the guard", release)
			}
			before := map[string]store.PostgresStepWork{}
			for _, step := range small {
				before[step.Step] = step
			}
			// The configuration label is enforced here too (guardConfigJoins).
			scaled := guardScaledTables(t, release)
			scripts := map[string]store.MigrationScript{}
			for _, script := range store.MigrationScripts(map[string]int{}) {
				scripts[fmt.Sprintf("%s/%d", script.Component, script.Version)] = script
			}
			for _, step := range large {
				script, ok := scripts[step.Step]
				if !ok || script.PostgresCoded {
					continue
				}
				for _, statement := range script.Postgres {
					if joined := guardConfigJoins(statement, scaled); joined != "" {
						t.Errorf("%s names a configuration table beside the library before listening (%s); "+
							"its work follows the library, not the configuration:\n\t%s", step.Step, joined, statement)
					}
				}
			}
			debt := map[string]bool{}
			for _, step := range releaseListenDebtPostgres[release] {
				debt[step] = true
			}
			var grown []string
			var smallRows, largeRows int64
			var smallHeld, largeHeld time.Duration
			for _, step := range small {
				smallRows += step.Rows
				smallHeld += step.Held
			}
			for _, step := range large {
				largeRows += step.Rows
				largeHeld += step.Held
				was, ok := before[step.Step]
				if !ok {
					t.Errorf("%s ran before listening on the larger library only", step.Step)
					continue
				}
				if step.Rows <= upgradeWorkFactor*was.Rows+postgresRowSlack {
					continue
				}
				if debt[step.Step] {
					t.Logf("known debt from %s: %s rows %d -> %d", release, step.Step, was.Rows, step.Rows)
					delete(debt, step.Step)
					continue
				}
				grown = append(grown, fmt.Sprintf("%s: rows %d -> %d, held %s -> %s", step.Step, was.Rows, step.Rows,
					was.Held.Round(time.Millisecond), step.Held.Round(time.Millisecond)))
			}
			for name := range debt {
				t.Errorf("%s no longer grows before listening from %s; remove it from releaseListenDebtPostgres", name, release)
			}
			t.Logf("before listening: %d steps; %d rows, held %s on the small library; %d rows, held %s on one ten times its size",
				len(large), smallRows, smallHeld.Round(time.Millisecond), largeRows, largeHeld.Round(time.Millisecond))
			longest := append([]store.PostgresStepWork(nil), large...)
			sort.Slice(longest, func(i, j int) bool { return longest[i].Held > longest[j].Held })
			for _, step := range longest[:min(len(longest), 12)] {
				t.Logf("| %s | %d rows | held %s |", step.Step, step.Rows, step.Held.Round(time.Millisecond))
			}
			if len(grown) != 0 {
				sort.Strings(grown)
				t.Fatalf("upgrading a %s schema did more work before the server listens on a larger library. Before the server listens an "+
					"upgrade may change the schema and nothing else; defer the index (deferredPostgresIndexes) or move the work to chunks "+
					"that run afterwards:\n%s", release, strings.Join(grown, "\n"))
			}
		})
	}
}

// releaseWorkBeforeListeningPostgres upgrades the release's schema, holding
// scale units of library, as a server opens it, and returns what each step
// of the migration transaction did.
func releaseWorkBeforeListeningPostgres(t *testing.T, dsn, release string, scale int) []store.PostgresStepWork {
	t.Helper()
	url := postgresSchemaURL(t, dsn)
	began := time.Now()
	releaseSchemaPostgres(t, url, release)
	created := time.Now()
	seedEveryTablePostgres(t, url, scale)
	seeded := time.Now()
	ctx, steps := store.AccountPostgresWork(context.Background())
	options := serverStoreOptions(true)
	options.URL, options.Logger = url, quietLog()
	db, _, err := store.OpenWith(ctx, options)
	if err != nil {
		t.Fatalf("size %d: upgrade: %v", scale, err)
	}
	defer db.Close()
	t.Logf("size %d: schema %s, seed %s, upgrade %s", scale, created.Sub(began).Round(time.Millisecond),
		seeded.Sub(created).Round(time.Millisecond), time.Since(seeded).Round(time.Millisecond))
	return steps()
}

// releaseSchemaPostgres creates, in the empty schema url selects, the schema
// the release's own code created.
func releaseSchemaPostgres(t *testing.T, url, release string) {
	t.Helper()
	ctx := context.Background()
	db := openPostgresURL(t, url)
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	// The dump names pg_trgm's operator classes unqualified; the test
	// installs the extension in a schema of its own.
	if _, err := tx.ExecContext(ctx, `SELECT set_config('search_path', current_schema()||',ether_test_extensions', true)`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, releaseDump(t, tx, release)); err != nil {
		t.Fatalf("create the %s schema: %v", release, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// guardPostgresColumn is a column the PostgreSQL seed writes.
type guardPostgresColumn struct {
	name, typ string
	category  byte // pg_type.typcategory
	key       bool // in the primary key or a unique index
	fallback  bool // has a default (or is an identity) the seed can leave to the table
}

// guardOverridesPostgres are guardOverrides in PostgreSQL's dialect.
var guardOverridesPostgres = map[string]map[string]string{
	"catalog_titles": {
		"type":     `(CASE i%4 WHEN 0 THEN 'movie' WHEN 1 THEN 'show' WHEN 2 THEN 'season' ELSE 'episode' END)`,
		"show_key": `(CASE WHEN i%4=0 THEN 0 ELSE 2000000000000000+i END)`,
		"adult":    "0",
	},
	"vault_releases":   {"kind": `(CASE i%2 WHEN 0 THEN 'usenet' ELSE 'torrent' END)`},
	"resolver_history": {"release_id": `'k'||lpad(i::text,7,'0')`},
	"state_history":    {"completed": "1"},
	"state_watch":      {"view_count": "1"},
	"stats_plays": {
		"started":    "i*3600",
		"attempt_ms": "(CASE WHEN i%10=0 THEN i END)",
		"id":         `(CASE WHEN i%10=0 THEN 'refusal-' ELSE 'k' END)||lpad(i::text,7,'0')`,
	},
	// The PostgreSQL shared settings are a document a migration reads.
	"clusterconfig_shared": {"doc": "'{}'"},
	"vela_skins":           {"kind": `(CASE i%2 WHEN 0 THEN 'pack' ELSE 'document' END)`},
	// A kind declares a numeric field its items' facets read.
	"plugin_kinds": {"decl": `'{"fields":[{"key":"n","type":"number"}]}'`},
	"sessions_source_offers": {
		"id": "2147483647+i", "namespace": "'sessions.source-offer'", "item_id": "i",
		"kind": `(CASE i%2 WHEN 0 THEN 'version' ELSE 'detail' END)`, "revision": `(CASE i%2 WHEN 0 THEN '' ELSE 'r'||i END)`,
	},
}

// seedEveryTablePostgres is seedEveryTable on PostgreSQL: rowsFor(table)
// times scale rows in every table of the schema url selects, values a
// function of the row's number. Unlike the SQLite seed it writes with the
// release's triggers and foreign keys off (session_replication_role): the
// release's PostgreSQL triggers write a few rows per row seeded, slowly
// (1,500 catalog_genres rows took 11 s), which would take hours at ten times
// the size, and every table they would fill is seeded directly. A table a
// statement cannot fill within postgresSeedTimeout is left empty and listed.
// Planner statistics are taken at the end.
func seedEveryTablePostgres(t *testing.T, url string, scale int) {
	t.Helper()
	ctx := context.Background()
	db := openPostgresURL(t, url)
	defer db.Close()
	tables := guardPostgresStrings(t, db, `SELECT c.relname FROM pg_class c WHERE c.relnamespace=to_regnamespace(current_schema())
		AND c.relkind IN ('r','p') AND NOT c.relispartition AND c.relname NOT IN ('schema_migrations','schema_migration_progress') ORDER BY c.relname`)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
		t.Fatalf("seed without triggers: %v", err)
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`SET LOCAL statement_timeout = %d`, postgresSeedTimeout.Milliseconds())); err != nil {
		t.Fatal(err)
	}
	left := map[string]error{}
	for _, table := range tables {
		left[table] = nil
	}
	for round := 0; round < 4 && len(left) != 0; round++ {
		wrote := false
		for _, table := range tables {
			if _, ok := left[table]; !ok {
				continue
			}
			columns := guardPostgresColumns(t, tx, table)
			tableBegan := time.Now()
			written, err := guardSeedTablePostgres(t, tx, table, columns, guardRows(table, scale))
			if took := time.Since(tableBegan); took > 2*time.Second && os.Getenv("ETHER_GUARD_SEED_TIMES") != "" {
				t.Logf("seed %s: %d rows in %s", table, written, took.Round(time.Millisecond))
			}
			// No error and no row: a one-row table that already has its
			// row (guardSeedTablePostgres).
			if err == nil || len(columns) == 0 {
				delete(left, table)
				wrote = wrote || written > 0
				continue
			}
			left[table] = err
		}
		if !wrote {
			break
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if scale == 1 && testing.Verbose() && len(left) != 0 {
		var empty []string
		for table, err := range left {
			empty = append(empty, fmt.Sprintf("%s (%v)", table, err))
		}
		sort.Strings(empty)
		t.Logf("the seed could not write %d tables: %s", len(empty), strings.Join(empty, "; "))
	}
	// Only this schema's tables: ANALYZE alone takes every schema's.
	for _, table := range guardPostgresStrings(t, db, `SELECT tablename FROM pg_tables WHERE schemaname=current_schema() ORDER BY tablename`) {
		if _, err := db.ExecContext(ctx, fmt.Sprintf(`ANALYZE %q`, table)); err != nil {
			t.Fatalf("analyse %s: %v", table, err)
		}
	}
}

func guardPostgresColumns(t *testing.T, tx *sql.Tx, table string) []guardPostgresColumn {
	t.Helper()
	rows, err := tx.Query(`SELECT a.attname, format_type(a.atttypid, a.atttypmod), ty.typcategory,
			(a.atthasdef OR a.attidentity<>''),
			EXISTS(SELECT 1 FROM pg_index i WHERE i.indrelid=a.attrelid AND (i.indisunique OR i.indisprimary) AND a.attnum=ANY(i.indkey))
		FROM pg_attribute a JOIN pg_type ty ON ty.oid=a.atttypid
		WHERE a.attrelid=to_regclass(quote_ident(current_schema())||'.'||quote_ident($1)) AND a.attnum>0 AND NOT a.attisdropped AND a.attgenerated=''
		ORDER BY a.attnum`, table)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var columns []guardPostgresColumn
	for rows.Next() {
		var c guardPostgresColumn
		var category string
		if err := rows.Scan(&c.name, &c.typ, &category, &c.fallback, &c.key); err != nil {
			t.Fatal(err)
		}
		c.category = category[0]
		columns = append(columns, c)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return columns
}

// guardSeedTablePostgres writes rows rows into table and reports how many it
// kept, trying plainer values when the table refuses the first ones.
func guardSeedTablePostgres(t *testing.T, tx *sql.Tx, table string, columns []guardPostgresColumn, rows int) (int, error) {
	t.Helper()
	ctx := context.Background()
	var failed error
	// A table that refuses every row but one (a CHECK (id=1) settings row)
	// takes that one, as SQLite's INSERT OR IGNORE keeps it.
	for attempt, plain := range []bool{false, true, true} {
		if attempt == 2 {
			rows = 1
		}
		var names, values []string
		for _, c := range columns {
			override, overridden := guardOverridesPostgres[table][c.name]
			if c.fallback && !c.key && !overridden {
				continue
			}
			value := guardSeedValuePostgres(c, plain)
			if overridden {
				value = override
			}
			names = append(names, `"`+c.name+`"`)
			values = append(values, "("+value+")::"+c.typ)
		}
		// OVERRIDING SYSTEM VALUE writes a GENERATED ALWAYS identity.
		query := fmt.Sprintf(`INSERT INTO %q(%s) OVERRIDING SYSTEM VALUE SELECT %s FROM generate_series(1::bigint, %d) AS g(i) ON CONFLICT DO NOTHING`,
			table, strings.Join(names, ","), strings.Join(values, ","), rows)
		if len(names) == 0 {
			query = fmt.Sprintf(`INSERT INTO %q DEFAULT VALUES ON CONFLICT DO NOTHING`, table)
		}
		if _, err := tx.ExecContext(ctx, `SAVEPOINT seed`); err != nil {
			t.Fatal(err)
		}
		var written int64
		result, err := tx.ExecContext(ctx, query)
		if err == nil {
			written, err = result.RowsAffected()
		}
		// A one-row table the release's migrations filled already keeps
		// its row.
		if err == nil && (written > 0 || attempt == 2) {
			if _, err := tx.ExecContext(ctx, `RELEASE SAVEPOINT seed`); err != nil {
				t.Fatal(err)
			}
			return int(written), nil
		}
		failed = err
		if _, err := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT seed`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `RELEASE SAVEPOINT seed`); err != nil {
			t.Fatal(err)
		}
	}
	return 0, failed
}

// guardSeedValuePostgres is the SQL for column c's value in row i, cast to
// the column's type by the caller.
func guardSeedValuePostgres(c guardPostgresColumn, plain bool) string {
	switch c.category {
	case 'N': // numeric
		switch {
		case c.typ == "bigint" && guardKeyColumn.MatchString(c.name):
			return guardRatingKey
		case plain && !c.key:
			return "i%2"
		case strings.Contains(c.typ, "double") || strings.Contains(c.typ, "real") || strings.Contains(c.typ, "numeric"):
			return "i*1.0"
		case c.typ == "smallint":
			return "i%32000"
		}
		return "i"
	case 'B':
		if plain {
			return "false"
		}
		return "i%2=0"
	case 'D':
		return "now()-(i||' seconds')::interval"
	case 'A':
		return "'{}'"
	case 'U':
		if strings.Contains(c.typ, "json") {
			return "'{}'"
		}
		if c.typ == "bytea" {
			return "convert_to('b'||lpad(i::text,7,'0'),'UTF8')"
		}
		if c.typ == "uuid" {
			return "md5(i::text)"
		}
		if c.typ == "tsvector" {
			return "''"
		}
		if c.typ == "xid8" {
			return "i::text"
		}
	}
	if !c.key && guardJSONColumn.MatchString(c.name) {
		return "'{}'"
	}
	if plain && !c.key {
		return "''"
	}
	return "'k'||lpad(i::text,7,'0')"
}

func guardPostgresStrings(t *testing.T, db *sql.DB, query string, args ...any) []string {
	t.Helper()
	rows, err := db.Query(query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// A server coming from 0.4.1 answers a search as soon as it listens, and its writers do
// not fold the search counters once the rest of the update is through.
func TestPostgresSearchAnswersWhileTheUpdateRuns(t *testing.T) {
	dsn := os.Getenv(store.TestPostgresEnv)
	if dsn == "" {
		t.Skipf("set %s", store.TestPostgresEnv)
	}
	ctx := t.Context()
	url := postgresSchemaURL(t, dsn)
	releaseSchemaPostgres(t, url, "v0.4.1")
	options := serverStoreOptions(true)
	options.URL, options.Logger = url, quietLog()
	db, _, err := store.OpenWith(ctx, options)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	search := func(when string) {
		t.Helper()
		if _, err := c.StoredSearchReady(ctx); err != nil { // what every search asks first
			t.Fatalf("%s: %v", when, err)
		}
		found, err := c.Search(core.WithSearchLocalOnly(ctx), "orchid", []core.MediaType{core.TypeMovie}, 5)
		if err != nil || len(found) != 1 {
			t.Fatalf("%s: %d titles, %v", when, len(found), err)
		}
	}
	if err := c.UpsertTitle(ctx, core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Orchid", Released: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)}, true); err != nil {
		t.Fatal(err)
	}
	left := func() (left bool) {
		if err := db.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM schema_migrations WHERE component='catalog_search_writer_fold')`).Scan(&left); err != nil {
			t.Fatal(err)
		}
		return left
	}
	if !left() {
		t.Fatal("nothing of the update is left")
	}
	search("right after listening")
	// The writers are never without the cure, not even until the last step.
	watched, stop := context.WithCancel(ctx)
	folding := make(chan bool, 1)
	go func() {
		seen := false
		for watched.Err() == nil {
			var ranked, folds bool
			_ = db.QueryRowContext(watched, `SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE component='catalog_search_rank' AND version=1),
				EXISTS(SELECT 1 FROM pg_trigger WHERE tgrelid=to_regclass('catalog_search_frequency_fold') AND NOT tgisinternal)`).Scan(&ranked, &folds)
			seen = seen || ranked && folds
		}
		folding <- seen
	}()
	store.RunDeferredPostgresIndexes(ctx, db, nil, quietLog())
	stop()
	if <-folding {
		t.Error("writers folded the counters between two steps of the update")
	}
	if err := store.DrainOnlineWork(ctx, db); err != nil || left() {
		t.Fatalf("the update is not through: %v", err)
	}
	search("after the update")
	var folds int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_trigger WHERE tgrelid=to_regclass('catalog_search_frequency_fold') AND NOT tgisinternal`).Scan(&folds); err != nil || folds != 0 {
		t.Fatalf("%d triggers fold in the writer, %v", folds, err)
	}
}

// People save titles and open Home while the steps that are left for after the start of
// 0.4.1's update run, and somebody reads the titles for a long time. No step and no
// writer waits for the other in a circle, and nobody stands behind a step that waits.
func TestPostgresStepsAfterListeningDoNotDeadlockWithWriters(t *testing.T) {
	dsn := os.Getenv(store.TestPostgresEnv)
	if dsn == "" {
		t.Skipf("set %s", store.TestPostgresEnv)
	}
	ctx := t.Context()
	url := postgresSchemaURL(t, dsn)
	releaseSchemaPostgres(t, url, "v0.4.1")
	var said lockedLines
	log := slog.New(slog.NewTextHandler(&said, &slog.HandlerOptions{Level: slog.LevelDebug}))
	options := serverStoreOptions(true)
	options.URL, options.Logger = url, log
	db, _, err := store.OpenWith(ctx, options)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c, err := catalog.New(db, nil, config.Catalog{}, log)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	writing, stop := context.WithCancel(ctx)
	var writers sync.WaitGroup
	var saved, longest atomic.Int64
	for w := range int64(4) {
		writers.Go(func() {
			for n := int64(1); writing.Err() == nil; n++ {
				key, began := core.MovieKey(1+(w*97+n)%60), time.Now()
				err := c.UpsertTitle(writing, core.Title{Key: key, Type: core.TypeMovie, Title: fmt.Sprint("Orchid ", w, n), OriginalTitle: fmt.Sprint("Orchidée ", n),
					Genres: []string{"Drama", fmt.Sprint("Genre ", n%7)}, Popularity: float64(n % 90), VoteCount: int(n % 700), CollectionID: 1 + n%5, CollectionName: "Orchid Collection",
					Released: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)}, true)
				if err != nil && writing.Err() == nil {
					t.Errorf("save: %v", err)
					return
				}
				saved.Add(1)
				if took := int64(time.Since(began)); took > longest.Load() {
					longest.Store(took)
				}
			}
		})
	}
	var opened, longestHome atomic.Int64
	for range 2 {
		writers.Go(func() {
			for writing.Err() == nil {
				began := time.Now()
				for range 30 { // about the questions of one Home
					var n int
					if err := db.QueryRowContext(writing, `SELECT COUNT(title) FROM catalog_titles WHERE type='movie' AND popularity>=?`, 10).Scan(&n); err != nil && writing.Err() == nil {
						t.Errorf("read: %v", err)
						return
					}
				}
				opened.Add(1)
				if took := int64(time.Since(began)); took > longestHome.Load() {
					longestHome.Store(took)
				}
			}
		})
	}
	writers.Go(func() {
		for range 2 {
			if _, err := db.ExecContext(writing, `SELECT pg_sleep(20) FROM (SELECT key FROM catalog_titles LIMIT 1) t`); err != nil && writing.Err() == nil {
				t.Errorf("long read: %v", err)
			}
		}
	})
	store.RunDeferredPostgresIndexes(ctx, db, nil, log)
	stop()
	writers.Wait()
	if longest := time.Duration(longestHome.Load()); opened.Load() < 10 || longest > 3*time.Second {
		t.Errorf("%d times Home, the longest took %v", opened.Load(), longest)
	}
	if saved.Load() < 100 {
		t.Errorf("only %d titles were saved beside the update", saved.Load())
	}
	if lines := said.with("40P01"); len(lines) != 0 {
		t.Errorf("%d deadlocks, the first: %s", len(lines), lines[0])
	}
	t.Logf("%d titles saved, the longest in %v, Home %d times, the longest in %v", saved.Load(), time.Duration(longest.Load()).Round(time.Millisecond),
		opened.Load(), time.Duration(longestHome.Load()).Round(time.Millisecond))
}

type lockedLines struct {
	mu    sync.Mutex
	lines []string
}

func (l *lockedLines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, string(p))
	return len(p), nil
}

func (l *lockedLines) with(text string) (found []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, line := range l.lines {
		if strings.Contains(line, text) {
			found = append(found, line)
		}
	}
	return found
}
