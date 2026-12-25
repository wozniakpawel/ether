package livetv

import (
	"context"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/livetv/livetvtest"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/testutil/perfbudget"
)

// A listing's roll-up reads the airings of the listed shows only: more
// archive (other shows' airings) adds no statements and no rows, and a
// listed show's airings older than the page's part of the window still count.
func TestCatchUpRollupQueryBudget(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	s, ch, h := catchUpWatchFixture(t, now) // News at -5h and -3h
	insertCatchUpProgramme(t, s, ch, "Alpha", now.Add(-1*time.Hour), 30*time.Minute)
	insertCatchUpProgramme(t, s, ch, "Alpha", now.Add(-40*time.Hour), 30*time.Minute)
	insertCatchUpProgramme(t, s, ch, "Bravo", now.Add(-2*time.Hour), 30*time.Minute)
	owner := &core.User{ID: 1, IsOwner: true}
	if err := h.CatchUpSetWatched(t.Context(), owner, frontend.CatchUpGroupID(frontend.TypeShow, "Alpha"), true); err != nil {
		t.Fatal(err)
	}
	measure := func(label string) (int64, int64) {
		t.Helper()
		ctx, stats := store.WithQueryStats(t.Context())
		page, err := h.CatchUpItems(ctx, owner, frontend.CatchUpQuery{Limit: 2, Rollup: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Items) != 2 || page.Items[0].Programme.Item.Title != "Alpha" || page.Items[1].Programme.Item.Title != "Bravo" {
			t.Fatalf("%s: page %+v", label, page.Items)
		}
		if w := page.Items[0].Watch; w.Episodes != 2 || w.Watched != 2 || !w.FullyWatched() {
			t.Fatalf("%s: Alpha roll-up %+v", label, w)
		}
		if w := page.Items[1].Watch; w.Episodes != 1 || w.Watched != 0 {
			t.Fatalf("%s: Bravo roll-up %+v", label, w)
		}
		t.Logf("%s: queries=%d rows=%d", label, stats.Queries(), stats.Rows())
		return stats.Queries(), stats.Rows()
	}
	queries, rows := measure("small archive")
	// 300 airings of other shows, all older than the page's 12-hour slice.
	for i := range 300 {
		insertCatchUpProgramme(t, s, ch, fmt.Sprintf("Filler %d", i), now.Add(-13*time.Hour-time.Duration(i)*5*time.Minute), 4*time.Minute) // -13h to -38h
	}
	if q, r := measure("large archive"); q != queries || r != rows {
		perfbudget.Exceeded(t, "roll-up work changed with the archive: queries %d -> %d, rows %d -> %d", queries, q, rows, r)
	}
}

// The guide import stores each airing's title key, and a changed title
// changes it.
func TestCatchUpTitleKeyImport(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	s, _, _ := catchUpWatchFixture(t, now)
	write := func(title string) {
		t.Helper()
		plan := planProgrammes([]Programme{{ChannelID: "g-import", Start: now, End: now.Add(time.Hour), Item: Item{Title: title}}})
		tx, err := s.o.DB.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := (guideImport{source: "src-import", form: guideForm{lean: true}, plan: plan, now: now}).apply(t.Context(), tx, inGuideImportTx(tx), fixedGuideBatch(150), 5000); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		var stored []byte
		if err := s.o.DB.QueryRowContext(context.Background(), `SELECT title_key FROM livetv_active_airings WHERE source_id='src-import'`).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		key := hex.EncodeToString(stored)
		if key != programmeTitleKey(title) || key != frontend.CatchUpGroupID(frontend.TypeShow, title)[len("catchup-show-"):] {
			t.Fatalf("%q stored key %q", title, key)
		}
	}
	write("Late Show")
	write("Later Show")
}

// Migration livetv 30 itself, from a livetv 29 database: every readable row
// gets its key across several backfill pages, an unreadable one keeps none.
func TestCatchUpTitleKeyMigration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := liveTVMigrationFixture(t)
	old, err := store.OpenPath(store.WithMigrationCeiling(ctx, map[string]int{"livetv": liveTVMigrationFixtureVersion}), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { old.Close() })
	tx, err := old.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	rows := 2*catchUpTitleKeyPage + 17
	for i := range rows {
		raw := fmt.Sprintf(`{"item":{"title":"Show %d"}}`, i%40)
		if _, err := tx.ExecContext(ctx, `INSERT INTO livetv_programmes(source_id,channel_id,start_ms,end_ms,data) VALUES(?,?,?,?,?)`, "src", fmt.Sprintf("g%d", i%7), int64(i)*60000, int64(i)*60000+30000, raw); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO livetv_programmes(source_id,channel_id,start_ms,end_ms,data) VALUES('src','bad',1,2,'[1]')`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	// The form after it moves the rows and empties the table.
	db, err := store.OpenPath(store.WithMigrationCeiling(ctx, map[string]int{programmesRetired: 0}), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var keyed, wrong, unkeyed int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(title_key), COUNT(*) FILTER (WHERE title_key IS NOT NULL AND channel_id='g0' AND start_ms=0 AND title_key<>?), COUNT(*) FILTER (WHERE title_key IS NULL) FROM livetv_programmes`,
		programmeTitleKey("Show 0")).Scan(&keyed, &wrong, &unkeyed); err != nil {
		t.Fatal(err)
	}
	if keyed != rows || wrong != 0 || unkeyed != 1 {
		t.Fatalf("after migration: %d of %d keyed, %d wrong, %d without a key", keyed, rows, wrong, unkeyed)
	}
}

// Both lookup forms stay on the title index on SQLite: a GUID's key prefix
// and a channel filter must not turn it into a per-channel window scan.
func TestCatchUpGroupAiringsPlan(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	s, _, _ := catchUpWatchFixture(t, now)
	if store.DialectOf(s.o.DB) != store.SQLite {
		t.Skip("SQLite plan")
	}
	for i := range 2000 {
		if _, err := livetvtest.InsertAiring(t.Context(), s.o.DB, "src", fmt.Sprintf("g%d", i%200), now.Add(-time.Duration(i)*time.Minute).UnixMilli(), now.Add(-time.Duration(i)*time.Minute+30*time.Second).UnixMilli(), fmt.Sprintf(`{"item":{"title":"%d"}}`, i%500)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.o.DB.ExecContext(t.Context(), `ANALYZE`); err != nil {
		t.Fatal(err)
	}
	guides := `AND (source_id||'', channel_id||'') IN ((?,?),(?,?),(?,?))`
	for name, filter := range map[string]string{
		"keys": `title_key IN (?,?) AND start_ms>=? AND start_ms<?`,
		"guid": `title_key>=? AND title_key<=? AND start_ms+0>=? AND start_ms+0<?`,
	} {
		for _, gf := range []string{"", " " + guides} {
			rows, err := s.o.DB.QueryContext(t.Context(), `EXPLAIN QUERY PLAN `+catchUpGroupAiringsSQL(guideForm{lean: true}, filter, gf), "a", "b", 1, 2, "s", "c", "s", "d", "s", "e", 3)
			if err != nil {
				t.Fatal(err)
			}
			var plan strings.Builder
			for rows.Next() {
				var id, parent, unused int
				var detail string
				if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
					t.Fatal(err)
				}
				plan.WriteString(detail + "; ")
			}
			rows.Close()
			if !strings.Contains(plan.String(), "livetv_airings_title") {
				t.Fatalf("%s %q: plan %s", name, gf, plan.String())
			}
		}
	}
}
