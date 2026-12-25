package app

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// interruptedRestoreDump is a small real dump, its import into a new
// database, and a new target with a changed migration seed.
func interruptedRestoreDump(t *testing.T, ctx context.Context) (dump []byte, clean, dst *sql.DB) {
	t.Helper()
	src := store.OpenTest(t)
	if store.DialectOf(src) != store.Postgres {
		t.Skip("set ETHER_TEST_POSTGRES: only PostgreSQL restores commit in steps")
	}
	for _, q := range []string{
		`INSERT INTO catalog_titles(key,type,title,released_ts) VALUES(10,'show','Series',1600000000)`,
		`INSERT INTO catalog_titles(key,type,title,show_key,season,episode,released_ts) VALUES(11,'episode','Pilot',10,1,1,1600000000)`,
		`INSERT INTO catalog_titles(key,type,title,released_ts,browsable,collection_id,collection_name) VALUES(20,'movie','Film',1500000000,1,500,'Galactic Saga')`,
		`INSERT INTO catalog_credits(key,person_tmdb,name,role) VALUES(20,7,'Ada Actor','Hero')`,
		`INSERT INTO catalog_studios(key,studio) VALUES(20,'Nebula Pictures')`,
		`INSERT INTO state_history(user_id,rating_key,viewed_at,completed) VALUES(7,1000000000000020,1600000000000000000,1)`,
	} {
		if _, err := src.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	var out bytes.Buffer
	if err := store.ExportLogical(ctx, src, &out); err != nil {
		t.Fatal(err)
	}
	seed := func(db *sql.DB) {
		if _, err := db.ExecContext(ctx, `UPDATE plugin_catalogue_revision SET revision=42 WHERE id=1`); err != nil {
			t.Fatal(err)
		}
	}
	clean = store.OpenTest(t)
	seed(clean)
	if err := store.ImportLogical(ctx, clean, bytes.NewReader(out.Bytes())); err != nil {
		t.Fatal(err)
	}
	dst = store.OpenTest(t)
	seed(dst)
	return out.Bytes(), clean, dst
}

// schemaShape is a PostgreSQL database's rows, indexes and trigger states,
// without the restore's own records.
func schemaShape(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	shape := map[string]string{}
	for table, rows := range tableContents(t, db) {
		switch table {
		case "logical_restore_state", "logical_restore_indexes",
			// Each restore publishes its own revisions and queues its own
			// commit markers.
			"plugin_catalogue_revision", "plugin_catalogue_schema_revision", "catalog_stats_revision",
			"catalog_commit_revision", "catalog_commit_pending", "viewer_policy_pending",
			"viewer_policy_epoch", "livetv_channel_epoch", "vault_search_gen",
			// Its numbers are random.
			"catalog_show_version":
			continue
		}
		shape["rows "+table] = rows
	}
	for name, query := range map[string]string{
		"indexes": `SELECT indexname||' '||replace(indexdef, current_schema()||'.', '') FROM pg_indexes WHERE schemaname=current_schema()
			AND tablename NOT IN ('logical_restore_state','logical_restore_indexes') ORDER BY 1`,
		"triggers": `SELECT c.relname||'.'||t.tgname||' '||t.tgenabled::text FROM pg_trigger t JOIN pg_class c ON c.oid=t.tgrelid
			WHERE c.relnamespace=current_schema()::regnamespace AND NOT t.tgisinternal ORDER BY 1`,
	} {
		rows, err := db.Query(query)
		if err != nil {
			t.Fatal(err)
		}
		var lines []string
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			lines = append(lines, line)
		}
		rows.Close()
		shape[name] = strings.Join(lines, "\n")
	}
	return shape
}

func compareShapes(t *testing.T, what string, got, want map[string]string) {
	t.Helper()
	if maps.Equal(got, want) {
		return
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: %s differs:\n got %q\nwant %q", what, k, got[k], v)
		}
	}
	for k, v := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("%s: unexpected %s: %q", what, k, v)
		}
	}
}

// A restore into PostgreSQL commits in steps. A damaged dump must leave the
// target as it was; a crash part way must keep the server off the database
// until a retry, which must then end exactly where a clean restore does.
func TestInterruptedPostgresRestoreRetry(t *testing.T) {
	// The restore rebuilds the tally horizon from its clock. Use the same
	// instant for the clean restore and retry, however long recovery takes.
	restoreNow := time.Date(2024, time.January, 1, 0, 0, 0, 0, time.UTC)
	ctx := store.WithRestoreNow(t.Context(), restoreNow)
	dump, clean, dst := interruptedRestoreDump(t, ctx)
	truncated := dump[:len(dump)*2/3]
	before := schemaShape(t, dst)

	if err := store.ImportLogical(ctx, dst, bytes.NewReader(truncated)); err == nil {
		t.Fatal("a truncated dump imported")
	}
	if err := store.CheckRestoreFinished(ctx, dst); err != nil {
		t.Fatalf("after a failed import: %v; want the restore undone", err)
	}
	compareShapes(t, "after a failed import", schemaShape(t, dst), before)
	// Moving to PostgreSQL may be retried on a database a failed copy left.
	if empty, err := store.EmptyEtherSchema(ctx, dst); err != nil || !empty {
		t.Fatalf("after a failed import the target reads as empty=%v, %v; want reusable", empty, err)
	}
	if empty, err := store.EmptyEtherSchema(ctx, clean); err != nil || empty {
		t.Fatalf("a restored database reads as empty=%v, %v", empty, err)
	}

	stop := store.SimulateRestoreCrash(t)
	if err := store.ImportLogical(ctx, dst, bytes.NewReader(truncated)); err == nil {
		t.Fatal("a truncated dump imported")
	}
	stop()
	if err := store.CheckRestoreFinished(ctx, dst); !errors.Is(err, store.ErrRestoreUnfinished) {
		t.Fatalf("after a crashed import: %v; want ErrRestoreUnfinished", err)
	}
	if err := store.ImportLogical(ctx, dst, bytes.NewReader(dump)); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if err := store.CheckRestoreFinished(ctx, dst); err != nil {
		t.Fatalf("after the retry: %v", err)
	}
	compareShapes(t, "retry against a clean restore", schemaShape(t, dst), schemaShape(t, clean))
	var horizon int64
	if err := dst.QueryRowContext(ctx, "SELECT ts FROM catalog_tally_horizon WHERE id=1").Scan(&horizon); err != nil {
		t.Fatal(err)
	}
	if horizon != restoreNow.Unix() {
		t.Fatalf("after the retry: tally horizon = %d, want %d", horizon, restoreNow.Unix())
	}
}

// The record of an unfinished restore keeps the rows of the schema it
// began under. After an update of Ether, the reset is refused, untouched.
func TestInterruptedPostgresRestoreRefusedAfterUpdate(t *testing.T) {
	ctx := context.Background()
	dump, _, dst := interruptedRestoreDump(t, ctx)
	stop := store.SimulateRestoreCrash(t)
	if err := store.ImportLogical(ctx, dst, bytes.NewReader(dump[:len(dump)*2/3])); err == nil {
		t.Fatal("a truncated dump imported")
	}
	stop()
	// What a later release's migration records.
	if _, err := dst.ExecContext(ctx, `INSERT INTO schema_migrations(component,version) VALUES('zz_later_release',1)`); err != nil {
		t.Fatal(err)
	}
	partial := schemaShape(t, dst)
	if err := store.CheckRestoreFinished(ctx, dst); !errors.Is(err, store.ErrRestoreSchemaChanged) {
		t.Fatalf("check after an update: %v; want ErrRestoreSchemaChanged", err)
	}
	if code := unfinishedRestoreCode(store.CheckRestoreFinished(ctx, dst)); code != "restore_unfinished_updated" {
		t.Fatalf("startup failure code %q", code)
	}
	if err := store.ImportLogical(ctx, dst, bytes.NewReader(dump)); !errors.Is(err, store.ErrRestoreSchemaChanged) {
		t.Fatalf("retry after an update: %v; want ErrRestoreSchemaChanged", err)
	}
	compareShapes(t, "refused retry", schemaShape(t, dst), partial)
}

// A database updated by a build whose migration component the code later
// retired (title_match, split into per-package components) still restores
// and moves; one with a component no release has is refused as coming from
// a different build, not a newer Ether.
func TestLogicalRestoreRetiredAndForeignComponents(t *testing.T) {
	ctx := context.Background()
	dump := func(component string) []byte {
		src := store.OpenTest(t)
		if _, err := src.ExecContext(ctx, `INSERT INTO schema_migrations(component,version) VALUES(?,1)`, component); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := store.ExportLogical(ctx, src, &out); err != nil {
			t.Fatal(err)
		}
		return out.Bytes()
	}
	if err := store.ImportLogical(ctx, store.OpenTest(t), bytes.NewReader(dump("title_match"))); err != nil {
		t.Fatalf("backup with the retired title_match component: %v", err)
	}
	err := store.ImportLogical(ctx, store.OpenTest(t), bytes.NewReader(dump("zz_other_build")))
	if err == nil || !strings.Contains(err.Error(), "different build of Ether") || strings.Contains(err.Error(), "newer Ether") {
		t.Fatalf("backup with an unknown component: %v", err)
	}
}
