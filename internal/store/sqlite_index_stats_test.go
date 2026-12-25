package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The statistics taken ahead for an index are the ones ANALYZE writes for it,
// and the planner of the connection that built the index has them.
func TestIndexStatisticsTakenAheadAreThoseOfTheIndex(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	must := func(q string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%.80s: %v", q, err)
		}
	}
	must(`CREATE TABLE stats_ahead(id INTEGER PRIMARY KEY, grp INTEGER NOT NULL, name TEXT NOT NULL)`)
	must(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<30000)
		INSERT INTO stats_ahead SELECT i, i%7, printf('name %d',i%900) FROM n`)
	indexes := []SQLiteIndex{
		{Name: "stats_ahead_grp", DDL: `CREATE INDEX stats_ahead_grp ON stats_ahead(grp, name)`},
		{Name: "stats_ahead_part", DDL: `CREATE INDEX stats_ahead_part ON stats_ahead(LOWER(name)) WHERE grp=3`},
		{Name: "stats_ahead_none", DDL: `CREATE INDEX stats_ahead_none ON stats_ahead(name) WHERE grp=99`},
	}
	ahead, err := scratchIndexStats(ctx, db, "stats_ahead", indexes)
	if err != nil {
		t.Fatal(err)
	}
	read := func(name string) (rows []string) {
		t.Helper()
		for _, q := range []string{`SELECT stat FROM sqlite_stat1 WHERE idx=?`, `SELECT neq||'|'||nlt||'|'||ndlt||'|'||hex(sample) FROM sqlite_stat4 WHERE idx=? ORDER BY 1`} {
			r, err := db.QueryContext(ctx, q, name)
			if err != nil {
				t.Fatal(err)
			}
			for r.Next() {
				var row string
				if err := r.Scan(&row); err != nil {
					t.Fatal(err)
				}
				rows = append(rows, row)
			}
			r.Close()
		}
		return rows
	}
	build := func(index SQLiteIndex, stats *statRows) {
		t.Helper()
		tx, err := db.BeginTx(ctx, &sql.TxOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := createIndexAnalyzedTx(ctx, tx, "stats_ahead", index, stats); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	for _, index := range indexes {
		build(index, nil)
		want := read(index.Name)
		must(`DROP INDEX ` + index.Name)
		if left := read(index.Name); len(left) != 0 {
			t.Fatalf("%s: dropped with %d statistics rows", index.Name, len(left))
		}
		stats := ahead[index.Name]
		if stats == nil {
			if len(want) != 0 {
				t.Errorf("%s has no statistics ahead, ANALYZE writes %d", index.Name, len(want))
			}
			continue
		}
		build(index, stats)
		if got := read(index.Name); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: statistics ahead %v\nANALYZE %v", index.Name, got, want)
		}
	}
}

// Every kind of table is copied in batches, whatever its key is, and gives the
// statistics it gives in place.
func TestPrivateCopyGoesByEveryKindOfKey(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for table, create := range map[string]string{
		"copy_id":    `CREATE TABLE copy_id(id INTEGER PRIMARY KEY, grp INTEGER, name TEXT)`,
		"copy_rowid": `CREATE TABLE copy_rowid(id INTEGER, grp INTEGER, name TEXT)`,
		"copy_text":  `CREATE TABLE copy_text(name TEXT COLLATE NOCASE, grp INTEGER, id INTEGER, PRIMARY KEY(name,grp)) WITHOUT ROWID`,
		"copy_exact": `CREATE TABLE copy_exact(id INTEGER PRIMARY KEY, grp INTEGER, name TEXT)`,
	} {
		rows := 9999
		if table == "copy_exact" {
			rows = 2 * 4096 // ends with a batch
		}
		for _, q := range []string{create, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%d)
			INSERT INTO %s(id,grp,name) SELECT i*3, i%%7, printf('Name %%d',i) FROM n`, rows, table),
			`CREATE INDEX ` + table + `_grp ON ` + table + `(grp,name)`} {
			if _, err := db.ExecContext(ctx, q); err != nil {
				t.Fatalf("%.80s: %v", q, err)
			}
		}
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		schema, err := copySchema(ctx, conn, table)
		path := databaseFile(ctx, db)
		conn.Close()
		if err != nil {
			t.Fatal(err)
		}
		stats, err := scratchAnalyze(ctx, path, table, schema)
		if err != nil {
			t.Fatalf("%s: %v", table, err)
		}
		var got string
		for _, r := range stats.stat1 {
			if r[0] == table+"_grp" {
				got = fmt.Sprint(r[1])
			}
		}
		if want := fmt.Sprintf("%d %d 1", rows, (rows+6)/7); !strings.HasPrefix(got, want) {
			t.Errorf("%s: %q, want %q", table, got, want)
		}
	}
}

// Without room there is no private copy, nothing stays behind, and the index is
// built all the same. What was taken is still there after a restart.
func TestIndexStatisticsOutliveARestartAndAFullDisk(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	db, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { db.Close() }()
	if _, err := db.ExecContext(ctx, `CREATE TABLE stats_kept(id INTEGER PRIMARY KEY, name TEXT);
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<120000) INSERT INTO stats_kept SELECT i, printf('name %d',i%900) FROM n`); err != nil {
		t.Fatal(err)
	}
	index := SQLiteIndex{Name: "Stats_kept_name", DDL: `CREATE INDEX Stats_kept_name ON stats_kept(name)`}
	room := int64(0)
	defer func(was func(string) (int64, int64, error)) { scratchUsage = was }(scratchUsage)
	scratchUsage = func(string) (int64, int64, error) { return 1 << 40, room, nil }
	take := func() *statRows {
		t.Helper()
		stats, err := gateOfDB(ctx, db).indexStats(ctx, db, "stats_kept", index)
		if err != nil {
			t.Fatal(err)
		}
		if left, _ := filepath.Glob(filepath.Join(dir, "*.analyze-*")); len(left) != 0 {
			t.Fatalf("left behind: %v", left)
		}
		return stats
	}
	reopen := func() {
		t.Helper()
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		if db, err = Open(ctx, dir); err != nil {
			t.Fatal(err)
		}
		// One process has one gate for a file, also after it was closed.
		g := gateOfDB(ctx, db)
		g.swaps.mu.Lock()
		defer g.swaps.mu.Unlock()
		g.swaps.indexStats, g.swaps.kept, g.swaps.keptRead = nil, keptIndexStats{}, false
	}
	if take() != nil {
		t.Fatal("copied without room")
	}
	reopen()
	room = 1 << 40
	first := take()
	if first == nil {
		t.Fatal("no statistics although there is room")
	}
	reopen()
	room = 0 // a second copy would fail
	again := take()
	if !reflect.DeepEqual(first, again) {
		t.Fatalf("after a restart:\n%v\nwant\n%v", again, first)
	}
	kept, _ := filepath.Glob(filepath.Join(dir, "*"+keptIndexStatsSuffix))
	if len(kept) != 1 {
		t.Fatalf("kept in %v", kept)
	}
	// Another index of the same name takes its own.
	other := index
	other.DDL = `CREATE INDEX Stats_kept_name ON stats_kept(LOWER(name))`
	reopen()
	if stats, err := gateOfDB(ctx, db).indexStats(ctx, db, "stats_kept", other); err != nil || stats != nil {
		t.Fatalf("statistics of another index: %v, %v", stats, err)
	}
	gateOfDB(ctx, db).forgetIndexStats(ctx, db, index.Name)
	if kept, _ := filepath.Glob(filepath.Join(dir, "*"+keptIndexStatsSuffix)); len(kept) != 0 {
		t.Fatalf("still kept: %v", kept)
	}
}

// A disk that is nearly full stops neither a swap nor the statistics of the other
// tables. What a table had stays.
func TestStatisticsOnAFullDisk(t *testing.T) {
	ctx := t.Context()
	defer func(rows int64, usage func(string) (int64, int64, error)) {
		analyzeCopyRows, scratchUsage = rows, usage
	}(analyzeCopyRows, scratchUsage)
	path := releasedDatabase(t, `
		CREATE TABLE full_swap(id INTEGER PRIMARY KEY, kind TEXT NOT NULL, score INTEGER NOT NULL);
		CREATE INDEX full_swap_kind ON full_swap(kind);
		INSERT INTO full_swap VALUES(1,'movie',4),(7,'movie',5),(20,'show',6),(30,'show',7);
		ANALYZE full_swap;`)
	db := mustOpenOnline(t, path)
	analyzeCopyRows = 2
	free := int64(100 << 20)
	scratchUsage = func(string) (int64, int64, error) { return 1 << 40, free, nil }
	w := newTableSwap("full_swap")
	if err := w.begin(ctx, db, []SQLiteIndex{{Name: "full_swap_score", DDL: `CREATE INDEX full_swap_score ON full_swap(score)`}}, nil, 0); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := w.continueSwap(ctx, db); err != nil {
			t.Fatalf("the swap does not get through: %v", err)
		}
	}
	if err := DrainOnlineWork(ctx, db); err != nil {
		t.Fatal(err)
	}
	wantNoSwapLeft(t, db, w.table)
	stat := func(index string) (stat string) {
		_ = db.QueryRowContext(ctx, `SELECT stat FROM sqlite_stat1 WHERE tbl='full_swap' AND idx=?`, index).Scan(&stat)
		return stat
	}
	if got := stat("full_swap_kind"); got != "4 2" {
		t.Errorf("the statistics from before are %q", got)
	}
	if _, err := RefreshStatistics(ctx, db); err != nil {
		t.Errorf("the nightly run fails: %v", err)
	}
	if got := stat("full_swap_score"); got != "" {
		t.Errorf("statistics %q without room", got)
	}
	// Small ones need little: they are taken with 500 MB free.
	free = 500 << 20
	if _, err := RefreshStatistics(ctx, db); err != nil || stat("full_swap_score") != "4 1" {
		t.Errorf("with some room: %q, %v", stat("full_swap_score"), err)
	}
}

// The space is watched while a statement runs, and the copy goes away.
func TestPrivateCopyEndsWhenTheDiskFills(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	db, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	defer func(look time.Duration, usage func(string) (int64, int64, error)) {
		scratchLook, scratchUsage = look, usage
	}(scratchLook, scratchUsage)
	scratchLook = time.Millisecond
	var looks atomic.Int64
	scratchUsage = func(string) (int64, int64, error) {
		if looks.Add(1) > 3 {
			return 1 << 40, 0, nil
		}
		return 1 << 40, 1 << 40, nil
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE fills(id INTEGER PRIMARY KEY);INSERT INTO fills VALUES(1)`); err != nil {
		t.Fatal(err)
	}
	// A statement without end stands for an index of many gigabytes.
	schema := tableSchema{create: `CREATE TABLE fills(id INTEGER PRIMARY KEY)`, columns: []string{`"id"`}, order: []string{`"id"`},
		indexes: []string{`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n) SELECT MAX(i) FROM n`}}
	if _, err := scratchAnalyze(ctx, databaseFile(ctx, db), "fills", schema); !errors.Is(err, errNoScratchRoom) {
		t.Fatalf("got %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*.analyze-*")); len(left) != 0 {
		t.Fatalf("left behind: %v", left)
	}
}

// A drive that cannot be asked, and a small temporary folder of its own, neither
// stop a large swap for good nor count as room.
func TestScratchRoomFromSQLite(t *testing.T) {
	defer func(usage func(string) (int64, int64, error)) { scratchUsage = usage }(scratchUsage)
	scratchUsage = func(string) (int64, int64, error) { return 0, 0, errors.New("not to be asked") }
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "small.db")+"?_pragma=max_page_count(4)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, ended, err := watchScratchRoom(t.Context(), "small.db")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(ctx, `CREATE TABLE a AS SELECT randomblob(100000) AS b`); err == nil {
		t.Fatal("the drive is not full")
	}
	if err = ended(err); !errors.Is(err, errNoScratchRoom) {
		t.Fatalf("a full drive is %v", err)
	}
}

// Without statistics to keep, how long a build has waited still outlives a restart.
func TestWaitOutlivesARestartWithoutStatistics(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ether.db")
	since := time.Now().Add(-5 * time.Hour).Truncate(time.Second)
	for name, taken := range map[string]time.Time{"none": {}, "too old": time.Now().Add(-2 * keptIndexStatsAge)} {
		writeKeptIndexStats(path, keptIndexStats{Taken: taken, PutOff: since, Indexes: map[string]keptIndexStatRow{"a": {}}})
		if got := readKeptIndexStats(path); !got.PutOff.Equal(since) || len(got.Indexes) != 0 {
			t.Errorf("%s: %+v", name, got)
		}
	}
}
