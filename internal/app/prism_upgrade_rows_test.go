package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

type upgradeTable struct {
	columns []string
	rows    []string
}

// Capture every delivered table, including empty tables and default seed rows.
// Compare its original columns after upgrade so additive columns cannot hide a
// changed credential, preference, cluster lease, or session payload.
func captureUpgradeTables(t *testing.T, db *sql.DB, dialect store.Dialect) map[string]upgradeTable {
	t.Helper()
	query := `SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' AND name<>'schema_migrations' ORDER BY name`
	if dialect == store.Postgres {
		query = `SELECT table_name FROM information_schema.tables WHERE table_schema=current_schema() AND table_type='BASE TABLE' AND table_name<>'schema_migrations' ORDER BY table_name`
	}
	rows, err := db.Query(query)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	result := make(map[string]upgradeTable)
	for _, name := range names {
		rows, err := db.Query(`SELECT * FROM ` + quoteUpgradeName(name) + ` WHERE 1=0`)
		if err != nil {
			t.Fatal(err)
		}
		columns, err := rows.Columns()
		rows.Close()
		if err != nil {
			t.Fatal(err)
		}
		result[name] = upgradeTable{columns: columns, rows: readUpgradeRows(t, db, name, columns)}
	}
	return result
}

func quoteUpgradeName(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }

func readUpgradeRows(t *testing.T, db *sql.DB, table string, columns []string) []string {
	t.Helper()
	quoted := make([]string, len(columns))
	for i, col := range columns {
		quoted[i] = quoteUpgradeName(col)
	}
	rows, err := db.Query(`SELECT ` + strings.Join(quoted, ",") + ` FROM ` + quoteUpgradeName(table))
	if err != nil {
		t.Fatalf("table %s: %v", table, err)
	}
	defer rows.Close()
	var result []string
	for rows.Next() {
		values, dest := make([]any, len(columns)), make([]any, len(columns))
		for i := range values {
			dest[i] = &values[i]
		}
		if err := rows.Scan(dest...); err != nil {
			t.Fatal(err)
		}
		for i, value := range values {
			if b, ok := value.([]byte); ok {
				values[i] = string(b)
			}
		}
		encoded, err := json.Marshal(values)
		if err != nil {
			t.Fatal(err)
		}
		result = append(result, string(encoded))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	sort.Strings(result)
	return result
}

// upgradeSeededMeta are the catalog_meta keys a migration newer than the
// delivered schema seeds (catalog/53: the rank tables' live side and rebuild
// flag). They are new rows, not changed delivered ones; every delivered row
// must still compare exactly.
var upgradeSeededMeta = map[string]bool{"rank_side": true, "rank_building": true}

func withoutSeededMeta(t *testing.T, name string, rows []string) []string {
	t.Helper()
	if name != "catalog_meta" {
		return rows
	}
	var kept []string
	for _, row := range rows {
		var values []any
		if err := json.Unmarshal([]byte(row), &values); err != nil {
			t.Fatal(err)
		}
		if k, ok := values[0].(string); ok && upgradeSeededMeta[k] {
			continue
		}
		kept = append(kept, row)
	}
	return kept
}

type upgradeColumnRename struct {
	to        string
	component string
	version   int
}

// Each table must disappear when its drop migration commits. Until then,
// the row comparison still checks any copy present in the delivered fixture.
var upgradeDroppedTables = map[string]struct {
	component string
	version   int
}{
	"collections_defaults":               {"collections", 29},
	"collections_legacy_plugin_sections": {"collections", 29},
	"invites_claims":                     {"invites", 3},
	"invites_links":                      {"invites", 3},
	"invites_pins":                       {"invites", 3},
	"newznab_feed_modes":                 {"newznab", 10},
	"onair_copy":                         {"onair", 6},
	"personalize_home_layout":            {"personalize", 6},
	"plugin_collection_anchor_state":     {"pluginitems", 50},
	"plugin_collection_anchors":          {"pluginitems", 50},
	"plugins_catalogue_entries":          {"plugins_catalogue", 3},
}

// upgradeRenamedColumns are delivered columns a later migration renamed;
// their values must survive under the new name once that migration applies
// (and under the original name when a PostgreSQL transaction rolls back).
var upgradeRenamedColumns = map[string]map[string]upgradeColumnRename{
	"auth_users": {"allowed_sections": {to: "allowed_libraries", component: "auth", version: 9}}, // auth/9 (v0.3.8 libraries)
}

// Compare the complete collection document after applying the expected
// visibility change, and keep comparing every surviving delivered column.
func migratedCollectionRows(t *testing.T, columns []string, rows []string, dropEnabled, scope bool) []string {
	t.Helper()
	enabled := slices.Index(columns, "enabled")
	specJSON := slices.Index(columns, "spec_json")
	var expected []string
	for _, row := range rows {
		var values []json.RawMessage
		if err := json.Unmarshal([]byte(row), &values); err != nil {
			t.Fatal(err)
		}
		var raw string
		if err := json.Unmarshal(values[specJSON], &raw); err != nil {
			t.Fatal(err)
		}
		var spec map[string]json.RawMessage
		if err := json.Unmarshal([]byte(raw), &spec); err != nil {
			t.Fatal(err)
		}
		if scope {
			switch string(spec["mediaType"]) {
			case `"mixed"`:
				spec["contentScope"] = json.RawMessage(`["movie","show"]`)
			case `"show"`:
				spec["contentScope"] = json.RawMessage(`["show"]`)
			default:
				spec["contentScope"] = json.RawMessage(`["movie"]`)
			}
		}
		delete(spec, "enabled")
		if string(values[enabled]) == "0" {
			spec["browseInApps"] = json.RawMessage("false")
			delete(spec, "targets")
		}
		doc, err := json.Marshal(spec)
		if err != nil {
			t.Fatal(err)
		}
		values[specJSON], err = json.Marshal(string(doc))
		if err != nil {
			t.Fatal(err)
		}
		if dropEnabled {
			values = slices.Delete(values, enabled, enabled+1)
		}
		encoded, err := json.Marshal(values)
		if err != nil {
			t.Fatal(err)
		}
		expected = append(expected, string(encoded))
	}
	sort.Strings(expected)
	return expected
}

func assertUpgradeTables(t *testing.T, db *sql.DB, before map[string]upgradeTable) {
	t.Helper()
	applied, err := store.AppliedMigrations(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	dialect := store.DialectOf(db)
	for name, drop := range upgradeDroppedTables {
		if applied[drop.component] >= drop.version && upgradeTableExists(t, db, dialect, name) {
			t.Errorf("retired table %s remains after %s/%d", name, drop.component, drop.version)
		}
	}
	for name, table := range before {
		if drop, ok := upgradeDroppedTables[name]; ok && applied[drop.component] >= drop.version {
			continue
		}
		columns := append([]string(nil), table.columns...)
		for i, col := range columns {
			if rename, ok := upgradeRenamedColumns[name][col]; ok && applied[rename.component] >= rename.version {
				columns[i] = rename.to
			}
		}
		want := withoutSeededMeta(t, name, table.rows)
		if name == "collections_meta" && applied["collections"] >= 28 {
			want = append(slices.Clone(want), `["tab_order","existing"]`)
			if applied["collections"] >= 32 {
				want = append(want, `["tab_revision","0"]`)
			}
			sort.Strings(want)
		}
		if name == "variants_ids" && applied["variants"] >= 5 {
			want = append(slices.Clone(want), `[0,0,""]`) // keeps the time of the update
			sort.Strings(want)
		}
		if name == "collections_specs" && applied["collections"] >= 19 {
			dropEnabled := applied["collections"] >= 20
			want = migratedCollectionRows(t, columns, want, dropEnabled, applied["collections"] >= 22)
			if dropEnabled {
				columns = slices.DeleteFunc(columns, func(col string) bool { return col == "enabled" })
			}
		}
		if got := withoutSeededMeta(t, name, readUpgradeRows(t, db, name, columns)); !reflect.DeepEqual(got, want) {
			// Fixture credentials are synthetic; include the whole row to identify the lost field.
			t.Errorf("delivered table %s columns %v: got %v want %v", name, columns, got, want)
		}
	}
}

func assertUpgradeInventory(t *testing.T, db *sql.DB) {
	t.Helper()
	assertPrismCandidateBoundary(t)
	known := store.KnownMigrations()
	applied, err := store.AppliedMigrations(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(applied, known) {
		t.Fatalf("migration inventory got %v want %v", applied, known)
	}
	for _, step := range loadDelivered9503(t) {
		var count int
		if err := db.QueryRow(`SELECT count(*) FROM schema_migrations WHERE component=? AND version=?`, step.Component, step.Version).Scan(&count); err != nil || count != 1 {
			t.Fatalf("delivered migration record %s/%d: %d %v", step.Component, step.Version, count, err)
		}
	}
}

func TestPrismUpgradeSQLiteLateFailureRecovery(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	buildDeliveredDB(t, dir, func(q sqlQuery) {
		if _, err := q.ExecContext(ctx, `CREATE INDEX catalog_titles_episode_global_aired ON catalog_titles(key)`); err != nil {
			t.Fatal(err)
		}
	})
	path := filepath.Join(dir, "ether.db")
	original := openSQLiteRO(t, path)
	before := captureUpgradeTables(t, original, store.SQLite)
	original.Close()
	db, _, err := store.OpenWith(ctx, store.Options{DataDir: dir})
	if err == nil {
		db.Close()
		t.Fatal("index collision did not fail catalog/10")
	}
	if !strings.Contains(err.Error(), "catalog/10") {
		t.Fatal(err)
	}
	raw := openSQLiteRW(t, path)
	assertUpgradeTables(t, raw, before)
	if got, want := maxMigration(t, raw, "auth"), store.KnownMigrations()["auth"]; got != want {
		t.Fatalf("completed auth steps lost: got %d, want %d", got, want)
	}
	if got := maxMigration(t, raw, "catalog"); got != 9 {
		t.Fatalf("failed catalog step was recorded: %d", got)
	}
	// The second index in catalog/10 must not exist after the first fails.
	var indexes int
	if err := raw.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name='catalog_titles_season_episode_aired'`).Scan(&indexes); err != nil || indexes != 0 {
		t.Fatalf("failed step retained index: %d %v", indexes, err)
	}
	if _, err := raw.Exec(`DROP INDEX catalog_titles_episode_global_aired`); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	db, _, err = store.OpenWith(ctx, store.Options{DataDir: dir})
	if err != nil {
		t.Fatalf("repaired upgrade: %v", err)
	}
	defer db.Close()
	assertUpgradeTables(t, db, before)
	assertUpgradeInventory(t, db)
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatalf("idempotent rerun: %v", err)
	}
	assertUpgradeTables(t, db, before)
}

// The migration TestPrismUpgradeSQLiteLateFailureRecovery fails is applied
// before the server listens when a server opens the delivered database too.
// It only builds indexes, which an online upgrade leaves for afterwards, but
// migrations after it name those indexes, so it keeps its place in the order
// (store/online_upgrade.go). Its failure belongs where that test has it.
// Were the migration ever finished after the server listens, what that test
// promises would have to hold there, as
// TestPrismUpgradeSQLiteFailureAfterListening has it for one that is.
func TestPrismUpgradeLateFailureStepRunsBeforeListening(t *testing.T) {
	delivered := map[string]int{}
	for _, step := range loadDelivered9503(t) {
		delivered[step.Component] = max(delivered[step.Component], step.Version)
	}
	for _, script := range store.MigrationScripts(delivered) {
		if script.Component != "catalog" || script.Version != 10 {
			continue
		}
		if script.Released {
			t.Fatal("the delivered database already holds catalog/10, so its upgrade cannot fail there")
		}
		if script.IndexOnly || script.Chunked {
			t.Fatal("a server finishes catalog/10 after it listens. TestPrismUpgradeSQLiteLateFailureRecovery fails it " +
				"while the database opens; fail it where it now runs as well, and hold it to the same promises there")
		}
		return
	}
	t.Fatal("catalog/10 is not a registered migration")
}

// A CREATE INDEX written without IF NOT EXISTS, which fails when an index
// has its name already: the index and its table.
var upgradeStrictIndex = regexp.MustCompile(`(?is)^CREATE\s+INDEX\s+"?([A-Za-z_][A-Za-z_0-9]*)"?\s+ON\s+"?([A-Za-z_][A-Za-z_0-9]*)"?`)

// A migration fails after the server listens. The upgrade from the previous
// release has migrations that only build indexes, and a server builds those
// once it is listening. The first of them with more than one statement finds
// an index that is not its own under the name of the index it creates, which
// is what TestPrismUpgradeSQLiteLateFailureRecovery does to a migration that
// is applied while the database opens. The same promises hold here: the
// migration is not recorded, none of its other statements ran, what was
// recorded before stays recorded, and the upgrade finishes once the name is
// free. A server that is already listening cannot refuse to start, so it
// reports the failure instead and keeps the migration for another attempt.
//
// The store's own tests (store/online_upgrade_test.go) hold the rest: how
// long each further attempt waits, and that the migrations which wait for the
// failed one do not run while the others carry on.
func TestPrismUpgradeSQLiteFailureAfterListening(t *testing.T) {
	ctx := context.Background()
	var target store.MigrationScript
	var taken, table string // the index whose name is taken, and its table
	for _, script := range store.MigrationScripts(beta7Ceiling(t)) {
		if script.Released || !script.IndexOnly || len(script.Statements) < 2 {
			continue
		}
		for _, statement := range script.Statements {
			if match := upgradeStrictIndex.FindStringSubmatch(statement); match != nil {
				target, taken, table = script, match[1], match[2]
				break
			}
		}
		if taken != "" {
			break
		}
	}
	if taken == "" {
		t.Fatal("no migration since the baseline builds more than one index after the server listens; " +
			"the fixture no longer exercises a failure there")
	}
	name := fmt.Sprintf("%s/%d", target.Component, target.Version)
	// Every index the migration creates or drops.
	var indexes []string
	for _, statement := range target.Statements {
		if match := scriptCreateIndex.FindStringSubmatch(statement); match != nil {
			indexes = append(indexes, "'"+match[1]+"'")
		} else if match := scriptDrop.FindStringSubmatch(statement); match != nil {
			indexes = append(indexes, "'"+match[1]+"'")
		} else {
			t.Fatalf("%s does more than build indexes: %s", name, statement)
		}
	}
	stepIndexes := `SELECT name,tbl_name,COALESCE(sql,'') FROM sqlite_schema WHERE type='index' AND name IN (` +
		strings.Join(indexes, ",") + `) ORDER BY name`
	const receipts = `SELECT component||'/'||version FROM schema_migrations ORDER BY component,version`

	db := openAsServer(t, beta7Library(t, 1))
	defer db.Close()
	// The server listens. The copy of the database from before the upgrade
	// is the first thing it finishes.
	if err := store.FinishUpgradeSnapshot(ctx, db); err != nil {
		t.Fatal(err)
	}
	applied := func() bool {
		t.Helper()
		applied, err := store.Applied(ctx, db, target.Component, target.Version)
		if err != nil {
			t.Fatal(err)
		}
		var recorded int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE component=? AND version=?`,
			target.Component, target.Version).Scan(&recorded); err != nil {
			t.Fatal(err)
		}
		if applied != (recorded == 1) {
			t.Errorf("%s reads as applied: %v, with %d receipts", name, applied, recorded)
		}
		return applied
	}
	begun := func() bool {
		t.Helper()
		var rows int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migration_progress WHERE component=? AND version=?`,
			target.Component, target.Version).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		return rows == 1
	}
	if applied() || !begun() {
		t.Fatalf("%s was not left for after the server listens; the fixture no longer exercises a failure there", name)
	}
	if _, err := db.ExecContext(ctx, `CREATE INDEX `+taken+` ON schema_migrations(version)`); err != nil {
		t.Fatal(err)
	}
	before := queryLines(t, db, stepIndexes)
	recorded := strings.Fields(queryLines(t, db, receipts))

	const cause = "already exists and is not the index this migration creates"
	failure := name + ": index " + taken + " " + cause
	for attempt := 1; attempt <= 2; attempt++ {
		err := store.FinishOnlineUpgrade(ctx, db)
		if err == nil {
			t.Fatalf("attempt %d: the upgrade finished with an index that is not its own under the name %s", attempt, taken)
		}
		if !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), cause) {
			t.Fatalf("attempt %d: %v", attempt, err)
		}
		// The failed migration is not recorded, so nothing reads what it
		// builds, and it is still begun, so a restart continues it.
		if applied() {
			t.Fatalf("attempt %d: the failed migration %s was recorded", attempt, name)
		}
		if !begun() {
			t.Errorf("attempt %d: %s is no longer marked as begun; a restart would not continue it", attempt, name)
		}
		// None of its statements ran beside the index that is not its own.
		if after := queryLines(t, db, stepIndexes); after != before {
			t.Errorf("attempt %d: the failed migration changed its indexes. They are\n%sand were\n%s", attempt, after, before)
		}
		// What was recorded before the failure is still recorded.
		now := strings.Fields(queryLines(t, db, receipts))
		for _, receipt := range recorded {
			if !slices.Contains(now, receipt) {
				t.Errorf("attempt %d: the receipt %s was lost", attempt, strings.TrimSuffix(receipt, "|"))
			}
		}
		recorded = now
		// The failure is what the upgrade reports, to the console as well,
		// and the migration is still waiting to be built.
		status := store.OnlineUpgrade(ctx, db)
		if !status.Pending() || !slices.Equal(status.Failed, []string{failure}) {
			t.Errorf("attempt %d: the upgrade reports %+v, want it unfinished with %q failed", attempt, status, failure)
		}
		health := (&App{db: db}).databaseUpgrade()
		if health == nil || health.Done >= health.Steps || !slices.Equal(health.Failed, []string{failure}) {
			t.Errorf("attempt %d: the health check reports %+v, want an unfinished update with %q failed", attempt, health, failure)
		}
		if !store.OnlineIndexPending(ctx, db) {
			t.Errorf("attempt %d: the failed index build is no longer waiting for another attempt", attempt)
		}
	}

	// The name is free again. The upgrade finishes, and the index is the
	// migration's own.
	if _, err := db.ExecContext(ctx, `DROP INDEX `+taken); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishOnlineUpgrade(ctx, db); err != nil {
		t.Fatalf("finish the upgrade: %v", err)
	}
	if !applied() {
		t.Errorf("%s is not recorded after the upgrade finished", name)
	}
	var on string
	if err := db.QueryRowContext(ctx, `SELECT tbl_name FROM sqlite_schema WHERE type='index' AND name=?`, taken).Scan(&on); err != nil || !strings.EqualFold(on, table) {
		t.Errorf("%s is an index on %q (%v), want the migration's index on %s", taken, on, err, table)
	}
	now := strings.Fields(queryLines(t, db, receipts))
	for _, receipt := range recorded {
		if !slices.Contains(now, receipt) {
			t.Errorf("the receipt %s was lost", strings.TrimSuffix(receipt, "|"))
		}
	}
	if status := store.OnlineUpgrade(ctx, db); status.Pending() || len(status.Failed) != 0 {
		t.Errorf("the finished upgrade reports %+v", status)
	}
	if health := (&App{db: db}).databaseUpgrade(); health != nil {
		t.Errorf("the health check still reports an update: %+v", health)
	}
	if cursors := queryLines(t, db, `SELECT component||'/'||version FROM schema_migration_progress ORDER BY component,version`); cursors != "" {
		t.Errorf("the finished upgrade left cursors behind:\n%s", cursors)
	}
}

// Fail bookkeeping for the final pending migration, after all preceding
// Prism components have run. This covers more than an early auth/catalog
// failure and automatically follows newly integrated component versions.
func TestPrismUpgradeFinalStepFailure(t *testing.T) {
	for _, dialect := range []store.Dialect{store.SQLite, store.Postgres} {
		t.Run(string(dialect), func(t *testing.T) { verifyPrismMigrationFailure(t, dialect, "", 0) })
	}
}

func verifyPrismMigrationFailure(t *testing.T, dialect store.Dialect, target string, targetVersion int) {
	t.Helper()
	ctx := t.Context()
	var db *sql.DB
	if dialect == store.Postgres {
		dsn := os.Getenv(store.TestPostgresEnv)
		if dsn == "" {
			t.Skip("ETHER_TEST_POSTGRES is not configured")
		}
		db = newPostgresSchema(t, dsn)
		applyDelivered9503(t, db, dialect)
		seedDeliveredRows(t, db)
	} else {
		// Replay the delivered schema and data on a single SQLite
		// connection. This test checks statement rollback and retry;
		// the file-backed Prism tests cover restart and recovery.
		var err error
		db, err = sql.Open("sqlite", "file::memory:?_pragma=foreign_keys(1)")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		db.SetMaxOpenConns(1)
		populateDeliveredSQLite(t, db, nil)
	}
	before := captureUpgradeTables(t, db, dialect)
	applied, err := store.AppliedMigrations(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	known := store.KnownMigrations()
	last := ""
	for _, component := range store.ComponentOrder() {
		if known[component] > applied[component] {
			last = component
		}
	}
	if last == "" {
		t.Fatal("fixture has no pending migrations")
	}
	version := known[last]
	if target != "" {
		last = target
		version = targetVersion
	}
	t.Logf("inject bookkeeping failure for migration %s/%d", last, version)
	trigger := fmt.Sprintf(`CREATE TRIGGER reject_final_migration BEFORE INSERT ON schema_migrations WHEN NEW.component='%s' AND NEW.version=%d BEGIN SELECT RAISE(ABORT,'acceptance final-step failure'); END`, last, version)
	if dialect == store.Postgres {
		trigger = fmt.Sprintf(`CREATE FUNCTION reject_final_migration() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.component='%s' AND NEW.version=%d THEN RAISE EXCEPTION 'acceptance final-step failure'; END IF; RETURN NEW; END; $$; CREATE TRIGGER reject_final_migration BEFORE INSERT ON schema_migrations FOR EACH ROW EXECUTE FUNCTION reject_final_migration()`, last, version)
	}
	if _, err := db.Exec(trigger); err != nil {
		t.Fatal(err)
	}
	err = store.Migrate(ctx, db)
	if err == nil || !strings.Contains(err.Error(), "acceptance final-step failure") {
		t.Fatalf("injected failure: %v", err)
	}
	assertUpgradeTables(t, db, before)
	got, err := store.AppliedMigrations(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if dialect == store.Postgres {
		if !reflect.DeepEqual(got, applied) || !reflect.DeepEqual(captureUpgradeTables(t, db, dialect), before) {
			t.Fatal("final failure retained pending migrations or changed delivered schema")
		}
	} else {
		beforeFailure := true
		for _, component := range store.ComponentOrder() {
			v := applied[component]
			if component == last {
				v = version - 1
				beforeFailure = false
			} else if beforeFailure {
				v = known[component]
			}
			if got[component] != v {
				t.Fatalf("SQLite completed prefix %s=%d want %d", component, got[component], v)
			}
		}
	}
	drop := `DROP TRIGGER reject_final_migration`
	if dialect == store.Postgres {
		drop += ` ON schema_migrations`
	}
	if _, err := db.Exec(drop); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatalf("final-step recovery: %v", err)
	}
	assertUpgradeTables(t, db, before)
	assertUpgradeInventory(t, db)
}
