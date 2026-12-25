package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/datafs"

	sqlite3 "modernc.org/sqlite/lib"
)

// Analysing a large table off the writer.
//
// ANALYZE holds SQLite's write lock (and this process's write gate) while it
// scans the index it analyses: about two seconds for the 1.4M-row
// catalog_credits index on a loaded host, during which every playback and
// session write queues. Its result depends only on the rows in the table, so
// a large table is analysed in a private scratch database instead: its rows
// are copied there through a read-only connection, ANALYZE runs on the copy,
// and the statistics rows it produced (sqlite_stat1 and sqlite_stat4) are
// installed in one short write. The scratch table is created from the
// table's own CREATE statements, so its indexes, their collations and its
// automatic indexes carry the same names and order the same rows: the
// statistics are the ones ANALYZE would have written in place.

// analyzeCopyRows is the row count from which a table is analysed in a
// scratch copy rather than in place. In place, ANALYZE of one index costs up
// to about 2µs per row under load, so below this a statement holds the
// writer for well under 50 ms.
var analyzeCopyRows int64 = 20_000

// errNotCopyable marks a table the scratch copy cannot reproduce (a virtual
// table); it is analysed in place.
var errNotCopyable = errors.New("store: table cannot be analysed in a copy")

// ErrPlannerStatisticsSchemaChanged indicates that statistics from a copy
// could not be installed because the live schema changed during analysis.
var ErrPlannerStatisticsSchemaChanged = errors.New("schema changed while copying planner statistics")

// analyzeScratchMaxAge is how old a scratch database left by a crashed pass
// must be before a later pass removes it.
const analyzeScratchMaxAge = time.Hour

// analyzeTable gives one table complete statistics: in a scratch copy when
// it is large and the database is a file, in place otherwise. It returns the
// longest write statement and the number of statements that changed
// statistics.
func analyzeTable(ctx context.Context, conn *sql.Conn, name string) (time.Duration, int, error) {
	path, large, err := copyCandidate(ctx, conn, name)
	if err != nil {
		return 0, 0, err
	}
	if !large {
		return analyzeFull(ctx, conn, name)
	}
	took, err := analyzeCopy(ctx, conn, path, name)
	if err == nil {
		return took, 1, nil
	}
	if ctx.Err() != nil {
		return 0, 0, ctx.Err()
	}
	if errors.Is(err, errNoScratchRoom) {
		// It keeps the statistics it has, and the other tables have their turn.
		// In place this would hold the writer for each index in full.
		storeLog().Warn("store: the statistics of a table stay as they are for now", "table", name, "err", err)
		return 0, 0, nil
	}
	if !errors.Is(err, errNotCopyable) {
		return 0, 0, fmt.Errorf("copy planner statistics for %s: %w", name, err)
	}
	return analyzeFull(ctx, conn, name)
}

// copyCandidate reports the database file and whether name is a table large
// enough to analyse in a copy. The count is a read: it never waits for or
// holds the writer.
func copyCandidate(ctx context.Context, conn *sql.Conn, name string) (string, bool, error) {
	var path string
	if err := conn.QueryRowContext(ctx, `SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&path); err != nil {
		return "", false, err
	}
	if path == "" {
		return "", false, nil
	}
	var isTable int
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_schema WHERE type='table' AND name=?`, name).Scan(&isTable); err != nil {
		return "", false, err
	}
	if isTable == 0 {
		return "", false, nil
	}
	var rows int64
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM `+quoteIdent(name)+` LIMIT ?)`, analyzeCopyRows).Scan(&rows); err != nil {
		return "", false, err
	}
	return path, rows >= analyzeCopyRows, nil
}

// statRows is what ANALYZE recorded for one table.
type statRows struct {
	stat1 [][2]any // idx, stat
	stat4 [][5]any // idx, neq, nlt, ndlt, sample
}

// analyzeCopy analyses table in a scratch copy of its rows and installs the
// statistics in one write on conn, returning how long that write took.
func analyzeCopy(ctx context.Context, conn *sql.Conn, path, table string) (time.Duration, error) {
	var schemaVersion int64
	if err := conn.QueryRowContext(ctx, `PRAGMA schema_version`).Scan(&schemaVersion); err != nil {
		return 0, err
	}
	schema, err := copySchema(ctx, conn, table)
	if err != nil {
		return 0, err
	}
	stats, err := scratchAnalyze(ctx, path, table, schema)
	// The copy read the source on a connection of its own, which closes
	// without a word: a WAL it held may be truncated now (see wal_hold.go).
	connGate(conn).kickReclaim()
	if err != nil {
		return 0, err
	}
	return installStats(ctx, conn, table, stats, schemaVersion)
}

// tableSchema is what the scratch database needs to rebuild one table.
type tableSchema struct {
	create  string   // CREATE TABLE
	indexes []string // CREATE INDEX, in sqlite_schema order
	columns []string // stored, insertable columns, quoted
	rowid   bool     // copy the rowid explicitly (no INTEGER PRIMARY KEY alias)
	order   []string // what the copy goes by, a batch at a time: the rowid or the key
}

func copySchema(ctx context.Context, conn *sql.Conn, table string) (tableSchema, error) {
	var s tableSchema
	rows, err := conn.QueryContext(ctx, `SELECT type, sql FROM sqlite_schema WHERE tbl_name=? AND type IN ('table','index') AND sql IS NOT NULL ORDER BY type='index', rowid`, table)
	if err != nil {
		return s, err
	}
	for rows.Next() {
		var typ, stmt string
		if err := rows.Scan(&typ, &stmt); err != nil {
			rows.Close()
			return s, err
		}
		if typ == "table" {
			s.create = stmt
		} else {
			s.indexes = append(s.indexes, stmt)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return s, err
	}
	if !strings.HasPrefix(s.create, "CREATE TABLE ") {
		return s, errNotCopyable
	}
	var withoutRowid int
	if err := conn.QueryRowContext(ctx, `SELECT wr FROM pragma_table_list WHERE schema='main' AND name=?`, table).Scan(&withoutRowid); err != nil {
		return s, err
	}
	cols, err := conn.QueryContext(ctx, `SELECT name, type, pk, hidden FROM pragma_table_xinfo(?)`, table)
	if err != nil {
		return s, err
	}
	var pks int
	var integerPK bool
	keys := map[int]string{}
	for cols.Next() {
		var name, typ string
		var pk, hidden int
		if err := cols.Scan(&name, &typ, &pk, &hidden); err != nil {
			cols.Close()
			return s, err
		}
		if hidden == 1 {
			cols.Close()
			return s, errNotCopyable
		}
		if pk > 0 {
			pks++
			integerPK = strings.EqualFold(typ, "INTEGER")
			keys[pk] = quoteIdent(name)
		}
		if hidden == 0 {
			s.columns = append(s.columns, quoteIdent(name))
		}
	}
	cols.Close()
	if err := cols.Err(); err != nil {
		return s, err
	}
	// An INTEGER PRIMARY KEY column is the rowid; otherwise the rowid is
	// copied so the index records sqlite_stat4 samples hold match.
	s.rowid = withoutRowid == 0 && !(pks == 1 && integerPK)
	if s.rowid {
		s.order = []string{"rowid"}
		return s, nil
	}
	for i := 1; i <= pks; i++ {
		s.order = append(s.order, keys[i])
	}
	return s, nil
}

const (
	// scratchReserve is what a private copy leaves free on the disk it shares with
	// the database, which could not write any more on a full one.
	scratchReserve = 1 << 30
	// scratchSmall may be copied with less, down to scratchLeast: most tables
	// need no more, and their statistics are not to depend on a tidy disk.
	scratchSmall = 64 << 20
	scratchLeast = 256 << 20
)

var scratchLook = time.Second

var errNoScratchRoom = errors.New("store: too little free space for a private copy")

// scratchUsage is datafs.Usage; tests replace it.
var scratchUsage = datafs.Usage

// scratchRoom reports whether the copy at scratch may go on growing. Its size is
// not known before it is done, and to add up that of the table in the database
// would read all of it.
func scratchRoom(scratch string) error {
	_, free, err := scratchUsage(filepath.Dir(scratch))
	if err != nil {
		return err
	}
	var size int64
	if info, err := os.Stat(scratch); err == nil {
		size = info.Size()
	}
	if free >= scratchReserve || free >= scratchLeast && size <= scratchSmall {
		return nil
	}
	return fmt.Errorf("%w: %d MB are free", errNoScratchRoom, free>>20)
}

// watchScratchRoom ends ctx when there is no room any more. One statement can
// write gigabytes, an index and what is sorted for it, so it looks while they run.
func watchScratchRoom(ctx context.Context, scratch string) (context.Context, func(error) error, error) {
	// A drive that cannot be asked is tried: SQLite says when it is full.
	if err := scratchRoom(scratch); errors.Is(err, errNoScratchRoom) {
		return nil, nil, err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		look := time.NewTicker(scratchLook)
		defer look.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-look.C:
				if err := scratchRoom(scratch); errors.Is(err, errNoScratchRoom) {
					cancel(err)
					return
				}
			}
		}
	}()
	// The error of a statement that was ended for this says only that it was.
	return ctx, func(err error) error {
		cancel(nil)
		<-done
		if cause := context.Cause(ctx); err != nil && errors.Is(cause, errNoScratchRoom) {
			return cause
		}
		// What is sorted for an index goes to the temporary folder, which can be
		// another and smaller drive.
		var full interface{ Code() int }
		if errors.As(err, &full) && full.Code()&0xff == sqlite3.SQLITE_FULL {
			return fmt.Errorf("%w: %w", errNoScratchRoom, err)
		}
		return err
	}, nil
}

// copyScratchRows copies the rows of src.table in batches, going by order. The
// read snapshot of the source ends with each, so imports and PASSIVE checkpoints
// can recycle the WAL during the copy.
func copyScratchRows(ctx context.Context, c *sql.Conn, table, cols string, order []string) error {
	const batch = 4096
	by := strings.Join(order, ",")
	last := `SELECT ` + by + ` FROM main.` + quoteIdent(table) + ` ORDER BY ` + strings.Join(order, " DESC,") + ` DESC LIMIT 1`
	// REPLACE: a value that has to be unique may move to a later row meanwhile.
	first := `INSERT OR REPLACE INTO main.` + quoteIdent(table) + `(` + cols + `) SELECT ` + cols + ` FROM src.` + quoteIdent(table)
	next := first + ` WHERE (` + by + `)>(` + strings.TrimSuffix(strings.Repeat("?,", len(order)), ",") + `) ORDER BY ` + by + ` LIMIT ` + strconv.Itoa(batch)
	first += ` ORDER BY ` + by + ` LIMIT ` + strconv.Itoa(batch)
	after := make([]any, len(order))
	for query, args := first, []any(nil); ; query, args = next, after {
		res, err := c.ExecContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("copy %s for planner statistics: %w", table, err)
		}
		count, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if count < batch {
			return nil
		}
		dest := make([]any, len(order))
		for i := range after {
			dest[i] = &after[i]
		}
		if err := c.QueryRowContext(ctx, last).Scan(dest...); err != nil {
			return err
		}
	}
}

// scratchAnalyze copies table's rows into a new scratch database beside path,
// analyses it there and returns the statistics rows. The source is attached
// read-only: the copy never takes the database's write lock.
func scratchAnalyze(ctx context.Context, path, table string, s tableSchema) (out statRows, err error) {
	dir, base := filepath.Dir(path), filepath.Base(path)
	sweepAnalyzeScratch(dir, base, time.Now())
	f, err := os.CreateTemp(dir, base+".analyze-*")
	if err != nil {
		return out, err
	}
	scratch := f.Name()
	f.Close()
	defer func() {
		for _, p := range []string{scratch, scratch + "-journal"} {
			_ = os.Remove(p)
		}
	}()
	ctx, ended, err := watchScratchRoom(ctx, scratch)
	if err != nil {
		return out, err
	}
	defer func() { err = ended(err) }()
	sdb, err := sql.Open("sqlite", sqliteFileURI(scratch)+"?_pragma=journal_mode(OFF)&_pragma=synchronous(OFF)&_pragma=foreign_keys(0)")
	if err != nil {
		return out, err
	}
	defer sdb.Close()
	sdb.SetMaxOpenConns(1)
	c, err := sdb.Conn(ctx)
	if err != nil {
		return out, err
	}
	defer c.Close()
	cols := strings.Join(s.columns, ",")
	if s.rowid {
		cols = "rowid," + cols
	}
	steps := []string{
		`ATTACH '` + strings.ReplaceAll(sqliteFileURI(path)+"?mode=ro", "'", "''") + `' AS src`,
		`PRAGMA ignore_check_constraints=1`,
		`PRAGMA analysis_limit=0`,
		s.create,
	}
	for _, q := range steps {
		if _, err := c.ExecContext(ctx, q); err != nil {
			return out, fmt.Errorf("%.60s: %w", q, err)
		}
	}
	if err := copyScratchRows(ctx, c, table, cols, s.order); err != nil {
		return out, err
	}
	steps = []string{`DETACH src`}
	steps = append(steps, s.indexes...)
	steps = append(steps, `ANALYZE main.`+quoteIdent(table))
	for _, q := range steps {
		if _, err := c.ExecContext(ctx, q); err != nil {
			return out, fmt.Errorf("%.60s: %w", q, err)
		}
	}
	rows, err := c.QueryContext(ctx, `SELECT idx, stat FROM sqlite_stat1 WHERE tbl=?`, table)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var r [2]any
		if err := rows.Scan(&r[0], &r[1]); err != nil {
			rows.Close()
			return out, err
		}
		out.stat1 = append(out.stat1, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}
	var stat4 int
	if err := c.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_schema WHERE name='sqlite_stat4'`).Scan(&stat4); err != nil || stat4 == 0 {
		return out, err
	}
	rows, err = c.QueryContext(ctx, `SELECT idx, neq, nlt, ndlt, sample FROM sqlite_stat4 WHERE tbl=?`, table)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var r [5]any
		if err := rows.Scan(&r[0], &r[1], &r[2], &r[3], &r[4]); err != nil {
			rows.Close()
			return out, err
		}
		out.stat4 = append(out.stat4, r)
	}
	rows.Close()
	return out, rows.Err()
}

// sweepAnalyzeScratch removes scratch databases a crashed pass left behind.
func sweepAnalyzeScratch(dir, base string, now time.Time) {
	matches, _ := filepath.Glob(filepath.Join(dir, base+".analyze-*"))
	for _, m := range matches {
		if fi, err := os.Stat(m); err == nil && now.Sub(fi.ModTime()) > analyzeScratchMaxAge {
			_ = os.Remove(m)
		}
	}
}

// installStats replaces table's statistics rows with stats in one write
// transaction: a delete and a few dozen inserts.
func installStats(ctx context.Context, conn *sql.Conn, table string, stats statRows, schemaVersion int64) (time.Duration, error) {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	began := time.Now()
	defer tx.Rollback()
	var current int64
	if err := tx.QueryRowContext(ctx, `PRAGMA schema_version`).Scan(&current); err != nil {
		return 0, err
	}
	if current != schemaVersion {
		return 0, fmt.Errorf("%w for %s", ErrPlannerStatisticsSchemaChanged, table)
	}
	var has1, has4 int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FILTER (WHERE name='sqlite_stat1'), COUNT(*) FILTER (WHERE name='sqlite_stat4') FROM sqlite_schema WHERE name IN ('sqlite_stat1','sqlite_stat4')`).Scan(&has1, &has4); err != nil {
		return 0, err
	}
	if has1 == 0 || has4 == 0 && len(stats.stat4) > 0 {
		// ANALYZE of the index-less schema table creates the statistics
		// tables.
		if _, err := tx.ExecContext(ctx, `ANALYZE sqlite_schema`); err != nil {
			return 0, err
		}
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_schema WHERE name='sqlite_stat4'`).Scan(&has4); err != nil {
			return 0, err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sqlite_stat1 WHERE tbl=?`, table); err != nil {
		return 0, err
	}
	for _, r := range stats.stat1 {
		if _, err := tx.ExecContext(ctx, `INSERT INTO sqlite_stat1(tbl, idx, stat) VALUES(?,?,?)`, table, r[0], r[1]); err != nil {
			return 0, err
		}
	}
	if has4 > 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM sqlite_stat4 WHERE tbl=?`, table); err != nil {
			return 0, err
		}
		for _, r := range stats.stat4 {
			if _, err := tx.ExecContext(ctx, `INSERT INTO sqlite_stat4(tbl, idx, neq, nlt, ndlt, sample) VALUES(?,?,?,?,?,?)`, table, r[0], r[1], r[2], r[3], r[4]); err != nil {
				return 0, err
			}
		}
	}
	// Other connections load the new rows with the schema change that
	// reloadStatistics makes; this one made that change itself and would
	// keep what it loaded before. ANALYZE of the index-less schema table
	// reloads them here, at the cost of counting the schema.
	if _, err := tx.ExecContext(ctx, `ANALYZE sqlite_schema`); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return time.Since(began), nil
}

// scratchIndexStats takes the statistics the wanted indexes will have on table,
// by their names in lower case, from a private copy. An index without rows has
// none and is left out.
func scratchIndexStats(ctx context.Context, db *sql.DB, table string, wanted []SQLiteIndex) (map[string]*statRows, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	path, large, err := copyCandidate(ctx, conn, table)
	var schema tableSchema
	if err == nil && large {
		schema, err = copySchema(ctx, conn, table)
	}
	_ = conn.Close() // the copy takes its time and needs no connection of the pool
	if err != nil || path == "" || !large {
		return nil, err
	}
	schema.indexes = nil
	for _, index := range wanted {
		schema.indexes = append(schema.indexes, index.DDL)
	}
	stats, err := scratchAnalyze(ctx, path, table, schema)
	gateOfDB(ctx, db).kickReclaim()
	if err != nil {
		return nil, err
	}
	out := map[string]*statRows{}
	of := func(name any) *statRows {
		key := strings.ToLower(fmt.Sprint(name))
		if out[key] == nil {
			out[key] = &statRows{}
		}
		return out[key]
	}
	for _, row := range stats.stat1 {
		if row[0] != nil {
			s := of(row[0])
			s.stat1 = append(s.stat1, row)
		}
	}
	for _, row := range stats.stat4 {
		s := of(row[0])
		s.stat4 = append(s.stat4, row)
	}
	return out, nil
}

// insertIndexStats records the statistics of one new index of table. ANALYZE of
// the index-less schema table creates what is missing for them, and makes this
// connection load them. The others do so with the index itself.
func insertIndexStats(ctx context.Context, tx *sql.Tx, table string, stats statRows) error {
	const reload = `ANALYZE sqlite_schema`
	var tables int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_schema WHERE name IN ('sqlite_stat1','sqlite_stat4')`).Scan(&tables); err != nil {
		return err
	}
	if tables != 2 {
		if _, err := tx.ExecContext(ctx, reload); err != nil {
			return err
		}
	}
	for _, r := range stats.stat1 {
		if _, err := tx.ExecContext(ctx, `INSERT INTO sqlite_stat1(tbl, idx, stat) VALUES(?,?,?)`, table, r[0], r[1]); err != nil {
			return err
		}
	}
	for _, r := range stats.stat4 {
		if _, err := tx.ExecContext(ctx, `INSERT INTO sqlite_stat4(tbl, idx, neq, nlt, ndlt, sample) VALUES(?,?,?,?,?,?)`, table, r[0], r[1], r[2], r[3], r[4]); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, reload)
	return err
}
