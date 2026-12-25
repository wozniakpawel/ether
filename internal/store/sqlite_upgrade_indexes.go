package store

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
)

// SQLiteIndex is one independently buildable index in an online upgrade.
// Its name must differ from the original migration's name so an older binary
// can still apply its original DDL after a partial or complete online build.
type SQLiteIndex struct {
	Name string
	DDL  string
}

// Building an index on a table that holds rows.
//
// SQLite builds an index in one statement that holds the writer from start
// to commit, and the statement cannot be split. Beta 8 ran each build as a
// background turn that any queued foreground writer cancelled, and retried
// it: on a large catalogue the build never once reached its commit while
// clients wrote, and every writer queued behind each attempt.
//
// Each build is now a turn of the online work queue that nothing interrupts
// (buildIndexTurn):
//
//   - A table of at most analyzeCopyRows rows is built with its statistics
//     in one ordinary background turn.
//   - A larger table is read first, outside the writer, so the build finds
//     its pages in memory and holds the writer for CPU work only. The
//     statistics of all indexes the table is to get are taken before too, in
//     a private copy (indexStats). Its turn is admitted only while no foreground writer waits (withSQLiteIdleWriter):
//     a waiting foreground writer always goes before the next index.
//   - Only a table whose last build shows that the next would hold the writer
//     longer than longestIndexHold is rebuilt beside itself instead, in
//     short turns (sqlite_table_swap.go). That enters every row in every
//     index of the table again. Once these no longer fit in memory each entry
//     reads the disk: on a server with four million titles it ran for more
//     than twelve hours, to spare it a few waits of some seconds.
//
// One build is one turn, so the writer is never held for more than one
// index. The index and its statistics commit together (CreateIndexAnalyzed
// explains why), and the schema is the only cursor: a restart builds what is
// missing.

// RegisterSQLiteDeferredIndexes adds an online alternative to a version 1
// index-only migration. Only the original DDL may record the legacy version.
func RegisterSQLiteDeferredIndexes(component string, indexes []SQLiteIndex) {
	regMu.Lock()
	defer regMu.Unlock()
	for i := range migrations {
		m := &migrations[i]
		if m.component == component && m.version == 1 && len(m.sqliteIndexes) == 0 && len(indexes) != 0 {
			m.sqliteIndexes = append([]SQLiteIndex(nil), indexes...)
			return
		}
	}
	panic("store: invalid deferred SQLite index registration for " + component)
}

func sqliteIndexesReady(ctx context.Context, db Querier, indexes []SQLiteIndex) (bool, error) {
	names := make([]any, 0, len(indexes))
	for _, index := range indexes {
		names = append(names, index.Name)
	}
	var count int
	err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM main.sqlite_schema WHERE type='index' AND name IN (`+Placeholders(len(names))+`) AND tbl_name NOT LIKE '%\_swap' ESCAPE '\'`, names...).Scan(&count)
	return count == len(names), err
}

// DeferredSQLiteIndexesReady reports whether the complete online set is
// present. An index is only published together with its statistics.
func DeferredSQLiteIndexesReady(ctx context.Context, db *sql.DB, component string) (bool, error) {
	for _, m := range registered() {
		if m.component == component && m.version == 1 && len(m.sqliteIndexes) != 0 {
			return sqliteIndexesReady(ctx, db, m.sqliteIndexes)
		}
	}
	return false, fmt.Errorf("unknown deferred index component %q", component)
}

// nextDeferredIndex is the first index of component's online set that the
// schema does not hold yet. ok is false when nothing is left to build: every
// index is there, or the original migration is recorded.
func nextDeferredIndex(ctx context.Context, db *sql.DB, m migration) (index SQLiteIndex, ok bool, err error) {
	var legacy bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE component=? AND version=1)`, m.component).Scan(&legacy); err != nil || legacy {
		return SQLiteIndex{}, false, err
	}
	for _, index := range m.sqliteIndexes {
		exists, err := sqliteIndexExists(ctx, db, index.Name)
		if err != nil {
			return SQLiteIndex{}, false, err
		}
		if !exists {
			return index, true, nil
		}
	}
	return SQLiteIndex{}, false, nil
}

func deferredIndexMigration(component string) (migration, bool) {
	for _, m := range registered() {
		if m.component == component && m.version == 1 {
			return m, true
		}
	}
	return migration{}, false
}

// ApplyDeferredIndex builds every missing index of component's online set
// in the caller, one writer turn each. Tests and offline tools use it; a
// server queues the same turns as online work (SubmitDeferredIndexes).
func ApplyDeferredIndex(ctx context.Context, db *sql.DB, component string) error {
	m, ok := deferredIndexMigration(component)
	if !ok {
		return fmt.Errorf("unknown deferred index component %q", component)
	}
	if len(m.sqliteIndexes) == 0 {
		return migrateSQLiteSteps(ctx, db, nil, nil, []migration{m})
	}
	for {
		index, ok, err := nextDeferredIndex(ctx, db, m)
		if err != nil || !ok {
			return err
		}
		if _, err := buildIndexTurn(ctx, db, index); err != nil {
			return err
		}
	}
}

// SubmitDeferredIndexes queues the online index set of component as one unit
// of online work: one index per turn (buildIndexTurn), never interrupted.
// ready is asked before every turn; while it says no, the unit ends without
// building, and the caller submits it again once it would say yes. built runs
// once every index is there. It never blocks and never builds in the caller.
func SubmitDeferredIndexes(db *sql.DB, component string, ready func(context.Context) bool, built func(context.Context) error) {
	// A swap of one of the set's tables builds the set's other indexes on
	// it in the same copy (swapWants).
	if gate := gateOfDB(context.Background(), db); gate != nil {
		gate.noteDeferredSet(component, ready)
	}
	submitOnlineTurn(db, deferredIndexWork+component, func(ctx context.Context, db *sql.DB) (bool, error) {
		if ready != nil && !ready(ctx) {
			return true, nil
		}
		m, ok := deferredIndexMigration(component)
		if !ok || len(m.sqliteIndexes) == 0 {
			return true, fmt.Errorf("unknown deferred index component %q", component)
		}
		index, ok, err := nextDeferredIndex(ctx, db, m)
		if err != nil {
			return false, err
		}
		if !ok {
			if built != nil {
				return true, built(ctx)
			}
			return true, nil
		}
		_, err = buildIndexTurn(ctx, db, index)
		return false, err
	})
}

// IndexBuilds counts the index builds of this process's online work on one
// database: Built committed an index, Interrupted ended without one because
// something took the build's turn away (SQLite) or the build failed while
// the server ran (PostgreSQL). The design keeps Interrupted at zero; it is
// counted so that a test can say so.
type IndexBuilds struct {
	Built, Interrupted int64
	// Promoted counts the builds that waited for idlePromoteAfter foreground
	// writers and then went ahead of the next one.
	Promoted int64
	// PassedOver counts the times a waiting build gave way to a client: on
	// SQLite its turn went to a foreground writer that was waiting too, on
	// PostgreSQL a lock someone else held stopped it (a lock timeout or a
	// deadlock) and it was put off.
	PassedOver int64
	// Deferred counts, on PostgreSQL, the times the build was put off
	// because another session held the build lock: another node builds, or
	// an open waits for it. SQLite has no such wait.
	Deferred int64
}

type indexBuildCounts struct {
	built, interrupted, passedOver, promoted, deferred atomic.Int64
}

func (c *indexBuildCounts) counts() IndexBuilds {
	return IndexBuilds{
		Built:       c.built.Load(),
		Interrupted: c.interrupted.Load(),
		PassedOver:  c.passedOver.Load(),
		Promoted:    c.promoted.Load(),
		Deferred:    c.deferred.Load(),
	}
}

// OnlineIndexBuilds reports db's index builds since this process first
// opened it: its file's on SQLite, RunDeferredPostgresIndexes's on
// PostgreSQL. It is zero for in-memory databases.
func OnlineIndexBuilds(ctx context.Context, db *sql.DB) IndexBuilds {
	if DialectOf(db) == Postgres {
		return upgradeTallyOf(db).pgBuilds.counts()
	}
	gate := gateOfDB(ctx, db)
	if gate == nil {
		return IndexBuilds{}
	}
	return gate.indexBuilds.counts()
}

// buildableIndex is a CREATE INDEX an index build turn runs: a plain or a
// unique index, the same statement onlineCreateIndex reads otherwise.
var buildableIndex = regexp.MustCompile(`(?is)^CREATE\s+(?:UNIQUE\s+)?INDEX\s+(IF\s+NOT\s+EXISTS\s+)?"?([A-Za-z_][A-Za-z_0-9]*)"?\s+(ON\s.+)$`)

// indexBuildTarget is the table an index statement builds on and the shape
// of what it reads there (indexShape).
func indexBuildTarget(ddl string) (table, shape string, err error) {
	pieces := sqlStatements(ddl)
	if len(pieces) == 1 {
		if match := buildableIndex.FindStringSubmatch(pieces[0]); match != nil {
			shape = indexShape(match[3])
			if table = indexTable(shape); table != "" {
				return table, shape, nil
			}
		}
	}
	return "", "", fmt.Errorf("store: %.80q is not a single CREATE INDEX", ddl)
}

// buildIndexTurn takes one writer turn toward index and reports done once
// the index exists. Nothing interrupts a turn but the end of ctx.
//
// A table larger than analyzeCopyRows is read first, holding nothing, and
// built in one turn that waits until no foreground writer does, for at most
// idlePromoteAfter of them (write_gate.go). A table too large for that
// (longestIndexHold) gets its new indexes by being rebuilt beside itself
// (sqlite_table_swap.go), a bounded turn at a time; done stays false until
// the swap is in. Each index built in place logs one line.
func buildIndexTurn(ctx context.Context, db *sql.DB, index SQLiteIndex) (bool, error) {
	done, _, err := buildIndexTurnIf(ctx, db, index, nil)
	return done, err
}

// buildIndexTurnIf is buildIndexTurn for an index that is built only while
// wanted says so. wanted is asked before the table is read, with db, and
// again inside the writer turn that builds the index or begins the swap
// that will, with its transaction: nothing can change the schema between
// that answer and the build. done reports that the index is there or no
// longer wanted; built, that this turn built it in place (a swap logs its
// own exchange).
func buildIndexTurnIf(ctx context.Context, db *sql.DB, index SQLiteIndex, wanted func(context.Context, Querier) (bool, error)) (done, built bool, err error) {
	table, shape, err := indexBuildTarget(index.DDL)
	if err != nil {
		return false, false, err
	}
	exists, err := sqliteIndexExists(ctx, db, index.Name)
	if err != nil || exists {
		return exists, false, err
	}
	gate := gateOfDB(ctx, db)
	if gate != nil {
		// A swap under way is finished first, whatever it builds.
		copying, err := sqliteTableExists(ctx, db, newTableSwap(table).swap)
		if err != nil {
			return false, false, err
		}
		if copying {
			if uniqueIndexDDL(index.DDL) {
				// It is built in place once the swap is done.
				_, err := gate.swapTurn(ctx, db, table, nil)
				return false, false, err
			}
			done, err := gate.swapTurn(withIndexWanted(ctx, wanted), db, table, &index)
			return done, false, err
		}
	}
	if wanted != nil {
		if ok, err := wanted(ctx, db); err != nil || !ok {
			return err == nil, false, err
		}
	}
	var rows int64
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM `+quoteIdent(table)+` LIMIT ?)`, analyzeCopyRows+1).Scan(&rows); err != nil {
		return false, false, fmt.Errorf("count %s: %w", table, err)
	}
	turn := ctx
	var stats *statRows
	if rows > analyzeCopyRows || (gate != nil && gate.swaps.everyTable.Load() && rows > 0) {
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+quoteIdent(table)).Scan(&rows); err != nil {
			return false, false, fmt.Errorf("count %s: %w", table, err)
		}
		// A unique index is built in place (uniqueIndexDDL).
		if gate != nil && !uniqueIndexDDL(index.DDL) && gate.swapsForIndex(table, rows) {
			why, err := gate.swapRefusal(ctx, db, table)
			if err != nil {
				return false, false, err
			}
			if why == "" {
				// The swap counts the indexes it puts in.
				done, err := gate.swapTurn(withIndexWanted(ctx, wanted), db, table, &index)
				if err != nil {
					return false, false, fmt.Errorf("build index %s: %w", index.Name, err)
				}
				return done, false, nil
			}
			gate.warnInPlace(table, why)
		}
		if stats, err = gate.indexStats(ctx, db, table, index); err != nil {
			return false, false, fmt.Errorf("statistics before building %s: %w", index.Name, err)
		}
		if gate.putOffForViewers(databaseFile(ctx, db), table, index.Name, rows, time.Now()) {
			return false, false, errOnlinePutOff
		}
		if rows, err = preReadIndexTable(ctx, db, table, shape); err != nil {
			return false, false, fmt.Errorf("read %s before building %s: %w", table, index.Name, err)
		}
		turn = withSQLiteIdleWriter(ctx)
	}
	var held time.Duration
	var promoted int64
	if gate != nil {
		promoted = gate.indexBuilds.promoted.Load()
	}
	_, err = runOnlineStep(withSQLiteIndexBuild(turn), db, func(ctx context.Context, tx *sql.Tx) (bool, error) {
		began := time.Now()
		defer func() { held = time.Since(began) }()
		// The schema may have changed while the turn waited.
		if exists, err := sqliteIndexExists(ctx, tx, index.Name); err != nil || exists {
			return true, err
		}
		if wanted != nil {
			if ok, err := wanted(ctx, tx); err != nil || !ok {
				return true, err
			}
		}
		// Writers that queue behind the build wait for it rather than
		// failing at the usual ten seconds.
		gate.extendHeld(time.Now().Add(indexBuildQueue))
		holdCensusIndexBuild(ctx, index.Name)
		if err := createIndexAnalyzedTx(ctx, tx, table, index, stats); err != nil {
			return false, err
		}
		built = true
		return true, nil
	})
	if gate != nil {
		switch {
		case err == nil && built:
			gate.indexBuilds.built.Add(1)
		case err != nil && writeInterrupted(err) && ctx.Err() == nil:
			gate.indexBuilds.interrupted.Add(1)
		}
	}
	if err != nil {
		return false, false, fmt.Errorf("build index %s: %w", index.Name, err)
	}
	if built {
		if gate != nil {
			gate.noteIndexHold(table, rows, held)
			gate.forgetIndexStats(ctx, db, index.Name)
			gate.swaps.mu.Lock()
			if gate.swaps.built == nil {
				gate.swaps.built = map[string]bool{}
			}
			gate.swaps.built[index.Name] = true
			gate.swaps.mu.Unlock()
		}
		storeLog().Info("store: built an index", "table", table, "index", index.Name, "rows", rows, "held", held.Round(time.Millisecond))
		if gate != nil && gate.indexBuilds.promoted.Load() != promoted {
			storeLog().Warn("store: an index build waited for a quiet moment that did not come; it went ahead of the writers waiting",
				"table", table, "index", index.Name, "passed_over", idlePromoteAfter, "held", held.Round(time.Millisecond))
		}
	}
	return true, built, nil
}

// longestIndexHold is how long one index build may hold the writer before the
// table's next one is built by a copy. The copy writes a library's table a hundred
// times over and takes half a day where an index takes half a minute, so it is
// only for tables that nothing else can index. A viewer who saves something
// meanwhile waits, once per index at most; Play, watched and Home do not.
const longestIndexHold = 10 * time.Minute

// indexBuildQueue is how long writers queue behind a build that began. No build is
// broken off, so none of them fails while one runs.
const indexBuildQueue = 6 * longestIndexHold

// A build that holds the writer for longer than viewersHold waits while somebody
// is watching, since what they save would wait for it. It looks again every
// viewersPoll, and stops waiting viewersWait after the first time: on a server
// where somebody always watches it would never come.
const (
	viewersHold = 5 * time.Second
	viewersPoll = 30 * time.Second
	viewersWait = 6 * time.Hour
	// unmeasuredHold is what a build is taken to hold per row until one on the
	// table was measured.
	unmeasuredHold = 2 * time.Microsecond
)

// SetViewers tells db's online work how to find out whether somebody is
// watching something. PostgreSQL builds its indexes beside every writer.
func SetViewers(ctx context.Context, db *sql.DB, watching func() bool) {
	if g := gateOfDB(ctx, db); g != nil {
		g.watching.Store(&watching)
	}
}

// waitingForViewers is the index whose build waits until nobody is watching, and
// when it stops waiting. It is "" when none does.
func (g *writeGate) waitingForViewers(now time.Time) (index string, until time.Time) {
	g.swaps.mu.Lock()
	defer g.swaps.mu.Unlock()
	if g.swaps.putOffIndex == "" || g.swaps.built[g.swaps.putOffIndex] || now.Sub(g.swaps.putOffSeen) > 3*viewersPoll {
		return "", time.Time{}
	}
	return g.swaps.putOffIndex, g.swaps.putOff.Add(viewersWait)
}

// putOffForViewers reports whether a build on table, which has rows rows, waits
// for people to finish watching.
func (g *writeGate) putOffForViewers(path, table, index string, rows int64, now time.Time) bool {
	if g == nil {
		return false
	}
	watching := g.watching.Load()
	if watching == nil || !(*watching)() {
		return false
	}
	g.swaps.mu.Lock()
	defer g.swaps.mu.Unlock()
	hold := g.swaps.holds[table]
	if hold == 0 {
		hold = float64(unmeasuredHold)
	}
	if time.Duration(hold*float64(rows)) <= viewersHold {
		return false
	}
	if g.swaps.putOff.IsZero() {
		if g.swaps.putOff = g.swaps.kept.PutOff; g.swaps.putOff.IsZero() {
			g.swaps.putOff = now
		}
		if path != "" {
			g.swaps.kept.PutOff = g.swaps.putOff
			writeKeptIndexStats(path, g.swaps.kept)
		}
		storeLog().Info("store: index builds wait until nobody is watching", "index", index, "table", table, "rows", rows, "at_most", viewersWait)
	}
	if now.Sub(g.swaps.putOff) >= viewersWait {
		return false
	}
	g.swaps.putOffIndex, g.swaps.putOffSeen = index, now
	return true
}

// noteIndexHold records how long a build on table held the writer per row, on
// this server's disk and processor.
func (g *writeGate) noteIndexHold(table string, rows int64, held time.Duration) {
	if rows <= analyzeCopyRows {
		return
	}
	g.swaps.mu.Lock()
	defer g.swaps.mu.Unlock()
	if g.swaps.holds == nil {
		g.swaps.holds = map[string]float64{}
	}
	g.swaps.holds[table] = float64(held) / float64(rows)
}

// swapsForIndex reports whether table's next index is built by a swap: when
// its last build says that one in place would hold the writer longer than
// longestIndexHold. The first index of a table is built in place, and measures.
func (g *writeGate) swapsForIndex(table string, rows int64) bool {
	if g.swaps.everyTable.Load() {
		return true
	}
	g.swaps.mu.Lock()
	defer g.swaps.mu.Unlock()
	return time.Duration(g.swaps.holds[table]*float64(rows)) > longestIndexHold
}

// mustSwap reports whether this process has measured a build on table, without
// which it begins no swap of it.
func (g *writeGate) mustSwap(table string) bool {
	if g.swaps.everyTable.Load() {
		return true
	}
	g.swaps.mu.Lock()
	defer g.swaps.mu.Unlock()
	return g.swaps.holds[table] != 0
}

// createIndexAnalyzedTx is CreateIndexAnalyzed inside the caller's
// transaction: the index and statistics from every one of its rows, which are
// taken here unless stats has them. The connection's analysis limit is put back
// before the transaction ends.
func createIndexAnalyzedTx(ctx context.Context, tx *sql.Tx, table string, index SQLiteIndex, stats *statRows) (err error) {
	if stats != nil {
		if _, err := tx.ExecContext(ctx, index.DDL); err != nil {
			return err
		}
		if err := insertIndexStats(ctx, tx, table, *stats); err != nil {
			return fmt.Errorf("statistics of %s: %w", index.Name, err)
		}
		return nil
	}
	var limit int
	if err := tx.QueryRowContext(ctx, `PRAGMA analysis_limit`).Scan(&limit); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `PRAGMA analysis_limit=0`); err != nil {
		return err
	}
	defer func() {
		if _, rerr := tx.ExecContext(context.WithoutCancel(ctx), fmt.Sprintf(`PRAGMA analysis_limit=%d`, limit)); err == nil {
			err = rerr
		}
	}()
	if _, err := tx.ExecContext(ctx, index.DDL); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `ANALYZE `+quoteIdent(index.Name)); err != nil {
		return fmt.Errorf("analyze %s: %w", index.Name, err)
	}
	return nil
}

// indexStats returns the statistics index will have on table, taken without the
// writer. The first call takes them for every index the table is to get, in one
// private copy. It returns nil when they cannot be taken there: then the build
// takes them in its own turn.
func (g *writeGate) indexStats(ctx context.Context, db *sql.DB, table string, index SQLiteIndex) (*statRows, error) {
	if g == nil {
		return nil, nil
	}
	name := strings.ToLower(index.Name)
	path := databaseFile(ctx, db)
	g.swaps.mu.Lock()
	if !g.swaps.keptRead {
		g.swaps.keptRead, g.swaps.kept = true, readKeptIndexStats(path)
	}
	stats, taken := g.swaps.indexStats[name]
	if kept, ok := g.swaps.kept.Indexes[name]; !taken && ok && kept.DDL == index.DDL {
		stats, taken = kept.rows(), true
	}
	g.swaps.mu.Unlock()
	if taken {
		return stats, nil
	}
	wanted, _, err := g.swapWants(ctx, db, table, index)
	if err != nil {
		return nil, err
	}
	began := time.Now()
	all, err := scratchIndexStats(ctx, db, table, wanted)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		storeLog().Info("store: index statistics are taken with the writer held", "table", table, "err", err)
	} else if len(all) != 0 {
		storeLog().Info("store: took the statistics of the indexes to build", "table", table, "indexes", len(wanted), "took", time.Since(began).Round(time.Millisecond))
	}
	g.swaps.mu.Lock()
	defer g.swaps.mu.Unlock()
	if g.swaps.indexStats == nil {
		g.swaps.indexStats = map[string]*statRows{}
	}
	if g.swaps.kept.Indexes == nil {
		g.swaps.kept.Indexes = map[string]keptIndexStatRow{}
	}
	for _, w := range wanted {
		of := strings.ToLower(w.Name)
		g.swaps.indexStats[of] = all[of]
		if all[of] != nil {
			g.swaps.kept.Taken, g.swaps.kept.Indexes[of] = began, keepStatRows(w.DDL, all[of])
		}
	}
	writeKeptIndexStats(path, g.swaps.kept)
	return g.swaps.indexStats[name], nil
}

// preReadBatch is how many rows one read of preReadIndexTable covers. Each
// batch is a read transaction of its own, so a long read never keeps the WAL
// from being checkpointed.
const preReadBatch = 4096

// preReadIndexTable reads every row of table that an index of shape reads,
// with the columns it reads, holding no writer: the pages are in memory when
// the build takes its turn. It returns the number of rows in table.
func preReadIndexTable(ctx context.Context, db *sql.DB, table, shape string) (int64, error) {
	var withoutRowid int
	if err := db.QueryRowContext(ctx, `SELECT wr FROM pragma_table_list WHERE schema='main' AND name=?`, table).Scan(&withoutRowid); err != nil {
		return 0, err
	}
	rows, err := db.QueryContext(ctx, `SELECT name FROM pragma_table_xinfo(?) WHERE hidden IN (0,2,3)`, table)
	if err != nil {
		return 0, err
	}
	var read []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return 0, err
		}
		if mentionsIdentifier(shape, strings.ToLower(name)) {
			read = append(read, "max("+quoteIdent(name)+")")
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	columns := ""
	if len(read) != 0 {
		columns = "," + strings.Join(read, ",")
	}
	from := quoteIdent(table)
	if withoutRowid != 0 {
		// Without a rowid there is no cheap position to resume from: one
		// read covers the table.
		var count int64
		err := db.QueryRowContext(ctx, `SELECT COUNT(*)`+columns+` FROM `+from+` NOT INDEXED`).Scan(scanCount(&count, len(read))...)
		return count, err
	}
	var total int64
	var after any
	for {
		var count int64
		var last sql.NullInt64
		where := ""
		args := []any{preReadBatch}
		if after != nil {
			where = ` WHERE rowid>?`
			args = []any{after, preReadBatch}
		}
		dest := append([]any{&count, &last}, scanCount(new(int64), len(read))[1:]...)
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*),MAX(rowid)`+columns+` FROM (SELECT rowid,* FROM `+from+` NOT INDEXED`+where+` ORDER BY rowid LIMIT ?)`, args...).Scan(dest...); err != nil {
			return 0, err
		}
		total += count
		if count < preReadBatch || !last.Valid {
			return total, nil
		}
		after = last.Int64
	}
}

// scanCount is a destination for a COUNT(*) followed by n values to discard.
func scanCount(count *int64, n int) []any {
	dest := []any{count}
	for range n {
		dest = append(dest, new(any))
	}
	return dest
}

// SwapEveryTable makes db's online upgrade give every table that has rows
// its new indexes by a table swap, whatever its size: tests prove the swap
// reproduces the offline upgrade on databases too small to need one. It
// changes what turns db's own online work takes, and nothing else.
func SwapEveryTable(ctx context.Context, db *sql.DB) {
	if g := gateOfDB(ctx, db); g != nil {
		g.swaps.everyTable.Store(true)
	}
}
