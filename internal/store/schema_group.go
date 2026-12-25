package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Changing the schema beside viewers.
//
// After a commit that changed the schema, every SQLite connection reads the
// whole schema again at its next statement, about 80 ms for the 2,000 indexes
// an upgrade can meet. Sixteen of them do it at once and wait for each other
// at the driver's one allocator: 1.3 seconds for each, for one commit. An
// upgrade that built and dropped its indexes one by one made 700 such commits,
// and Homes took 15 seconds and more.
//
// What counts is the commits, not what they hold. So a turn that changes the
// schema takes as much as holds the writer for about schemaGroupHold, and a
// server's queue rests for schemaGroupGap after it (ServeOnlineWork).
const (
	schemaGroupHold = time.Second
	schemaGroupGap  = 2 * time.Second
	// schemaReadAhead is how long a turn that drops reads for, holding nothing.
	// What it has not read cannot be in its commit.
	schemaReadAhead = 10 * time.Second
)

// awaitSchemaGap waits until connections have had time to read the last change
// that background work made.
func (g *writeGate) awaitSchemaGap(ctx context.Context) {
	if g == nil {
		return
	}
	if wait := schemaGroupGap - time.Since(time.Unix(0, g.schemaChanged.Load())); wait > 0 {
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
}

// watchSchema notes whether what follows in tx changes the schema: changed
// is called before the commit and committed after it.
func (g *writeGate) watchSchema(ctx context.Context, tx *sql.Tx) (changed func() error, committed func()) {
	var before, after int64
	if g == nil {
		return func() error { return nil }, func() {}
	}
	err := tx.QueryRowContext(ctx, `PRAGMA main.schema_version`).Scan(&before)
	return func() error {
			if err == nil {
				err = tx.QueryRowContext(ctx, `PRAGMA main.schema_version`).Scan(&after)
			}
			return err
		}, func() {
			if after != before {
				g.schemaChanged.Store(time.Now().UnixNano())
				g.schemaCommits.Add(1)
			}
		}
}

// SchemaCommits is how many commits of background work changed db's schema
// since it was opened.
func SchemaCommits(ctx context.Context, db *sql.DB) int64 {
	if g := gateOfDB(ctx, db); g != nil {
		return g.schemaCommits.Load()
	}
	return 0
}

// droppedObject is a b-tree to drop: an index, or a table without any.
type droppedObject struct{ table, index string }

func (o droppedObject) statement() string {
	if o.index != "" {
		return `DROP INDEX IF EXISTS main.` + quoteIdent(o.index)
	}
	return `DROP TABLE IF EXISTS main.` + quoteIdent(o.table)
}

// droppedObjects lists tables' indexes and then the tables, in order.
func droppedObjects(ctx context.Context, q queryer, tables ...string) ([]droppedObject, error) {
	var out []droppedObject
	for _, table := range tables {
		exists, err := sqliteTableExists(ctx, q, table)
		if err != nil {
			return nil, err
		}
		if !exists {
			continue
		}
		indexes, err := ownIndexes(ctx, q, table)
		if err != nil {
			return nil, err
		}
		for _, index := range indexes {
			out = append(out, droppedObject{table: table, index: index.name})
		}
		out = append(out, droppedObject{table: table})
	}
	return out, nil
}

// dropTurn drops the first of objects in one turn, as many as fit in it, and
// reports how many. SQLite visits every page of a b-tree it drops, so each is
// read first, without the writer: from a cold disk that is what takes long, 4.2
// seconds for one index of 27 MB.
func dropTurn(ctx context.Context, db *sql.DB, objects []droppedObject) (dropped int, err error) {
	read := time.Now()
	ready := 0
	for _, o := range objects {
		if ready > 0 && time.Since(read) > schemaReadAhead {
			break
		}
		// Best effort: what stays unread is read by the drop.
		_ = readObject(ctx, db, o)
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		ready++
	}
	if ready == 0 {
		return 0, nil
	}
	_, err = runOnlineStep(ctx, db, func(ctx context.Context, tx *sql.Tx) (bool, error) {
		began := time.Now()
		// Writers that queue behind one large drop on a slow machine wait for
		// it rather than failing at the usual ten seconds.
		gateOfDB(ctx, db).extendHeld(began.Add(maintenanceHold))
		for _, o := range objects[:ready] {
			if dropped > 0 && time.Since(began) > schemaGroupHold {
				break
			}
			if _, err := tx.ExecContext(ctx, o.statement()); err != nil {
				return false, err
			}
			dropped++
		}
		return true, nil
	})
	if err != nil {
		return 0, err
	}
	return dropped, nil
}

// readObject reads the b-trees that dropping o visits into memory. It sums rather than counts:
// SQLite answers COUNT(*) from the smallest index of the table, whatever index
// the statement names.
func readObject(ctx context.Context, q queryer, o droppedObject) error {
	objects := []droppedObject{o}
	if o.index == "" {
		// The indexes that keep a table's PRIMARY KEY and UNIQUE go with it.
		keys, err := keyIndexes(ctx, q, o.table)
		if err != nil {
			return err
		}
		for _, key := range keys {
			objects = append(objects, droppedObject{table: o.table, index: key})
		}
	}
	for _, o := range objects {
		read, err := objectRead(ctx, q, o)
		if err != nil {
			return err
		}
		var rows sql.NullInt64
		if err := q.QueryRowContext(ctx, read).Scan(&rows); err != nil {
			return err
		}
	}
	return nil
}

// keyIndexes lists the indexes SQLite made for table's own constraints. They
// have no statement, and cannot be dropped alone.
func keyIndexes(ctx context.Context, q queryer, table string) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT name FROM main.sqlite_schema WHERE type='index' AND tbl_name=? AND sql IS NULL AND rootpage<>0 ORDER BY rowid`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

func objectRead(ctx context.Context, q queryer, o droppedObject) (string, error) {
	from := quoteIdent(o.table) + ` NOT INDEXED`
	if o.index != "" {
		var ddl sql.NullString
		if err := q.QueryRowContext(ctx, `SELECT sql FROM main.sqlite_schema WHERE type='index' AND name=? COLLATE NOCASE`, o.index).Scan(&ddl); err != nil {
			return "", err
		}
		// A partial index can only be read with its own terms.
		from = quoteIdent(o.table) + ` INDEXED BY ` + quoteIdent(o.index) + ` ` + indexCondition(ddl.String)
	}
	return `SELECT SUM(1) FROM main.` + from, nil
}

// indexCondition is what follows the columns in a CREATE INDEX: the WHERE of a
// partial index, or nothing.
func indexCondition(ddl string) string {
	depth, at := 0, 0
	for _, part := range splitSQL(ddl) {
		if part.code {
			for i := range len(part.text) {
				switch part.text[i] {
				case '(':
					depth++
				case ')':
					if depth--; depth == 0 {
						return strings.TrimSpace(ddl[at+i+1:])
					}
				}
			}
		}
		at += len(part.text)
	}
	return ""
}

// DropSQLiteTablesTurn takes a turn toward dropping tables (dropTurn) and
// reports whether none is left.
func DropSQLiteTablesTurn(ctx context.Context, db *sql.DB, tables ...string) (bool, error) {
	objects, err := droppedObjects(ctx, db, tables...)
	if err != nil || len(objects) == 0 {
		return err == nil, err
	}
	n, err := dropTurn(ctx, db, objects)
	return err == nil && n == len(objects), err
}

// DropSQLiteTables is a turn of it in the caller's transaction.
func DropSQLiteTables(ctx context.Context, tx *sql.Tx, tables ...string) (bool, error) {
	objects, err := droppedObjects(ctx, tx, tables...)
	if err != nil {
		return false, err
	}
	began := time.Now()
	for i, o := range objects {
		if i > 0 && time.Since(began) > schemaGroupHold {
			return false, nil
		}
		if _, err := tx.ExecContext(ctx, o.statement()); err != nil {
			return false, err
		}
	}
	return true, nil
}

// groupTurn runs, in one commit, what the index-only steps can do in one turn:
// drops, and the indexes whose build is known to be short, of whatever step.
// Each step finds its own done and records itself. It reports whether it ran
// anything. The first index of a large table is built alone and measured
// (noteIndexHold).
func (p *onlineUpgrade) groupTurn(ctx context.Context, db *sql.DB) (bool, error) {
	p.mu.Lock()
	if p.ungrouped {
		p.mu.Unlock()
		return false, nil
	}
	var steps []*onlineStep
	for _, s := range p.steps {
		if s.kind != onlineIndexes || s.finished || s.failed {
			continue
		}
		// What an index needs besides other indexes is there.
		early := true
		for _, need := range s.needs {
			early = early && (need.finished || need.kind == onlineIndexes && !need.failed)
		}
		if early {
			steps = append(steps, s)
		}
	}
	p.mu.Unlock()
	// The first steps of an upgrade that rests take none of the others along.
	work := onlineWorkOf(db)
	steps = slices.DeleteFunc(steps, func(s *onlineStep) bool { return work.rests(stepWorkKey(s)) })
	if len(steps) == 0 {
		return false, nil
	}
	var builds []onlineIndexOp
	var drops []droppedObject
	seen := map[string]bool{}
	sizes := map[string]int64{}
	left := schemaGroupHold
	for _, s := range steps {
		done, err := indexOpsDone(ctx, db, s.ops)
		if err != nil {
			return p.ungroup(ctx, err)
		}
		p.mu.Lock()
		runnable := s.runnable()
		p.mu.Unlock()
		built := true
		for i, op := range s.ops {
			if done[i] || op.drop {
				continue
			}
			built = false
			name := strings.ToLower(op.name)
			if seen[name] {
				continue
			}
			hold, known, err := p.gate.predictIndexHold(ctx, db, op.table, sizes)
			if err != nil {
				return p.ungroup(ctx, err)
			}
			if known && hold <= left {
				seen[name] = true
				left -= hold
				builds = append(builds, op)
			}
		}
		for i, op := range s.ops {
			if !done[i] && op.drop && built && runnable {
				var table string
				err := db.QueryRowContext(ctx, `SELECT tbl_name FROM main.sqlite_schema WHERE type='index' AND name=? COLLATE NOCASE`, op.name).Scan(&table)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return false, err
				}
				drops = append(drops, droppedObject{table: table, index: op.name})
			}
		}
	}
	if len(builds) > 1 {
		return p.buildGroup(ctx, db, builds, sizes)
	}
	if len(drops) == 0 {
		return false, nil
	}
	n, err := dropTurn(ctx, db, drops)
	return n != 0, err
}

// ungroup ends the grouping: one of the steps cannot be done, and some may have
// to wait for it. They go on one at a time, and its own turn reports it.
func (p *onlineUpgrade) ungroup(ctx context.Context, err error) (bool, error) {
	if ctx.Err() != nil || writeInterrupted(err) {
		return false, err
	}
	p.mu.Lock()
	p.ungrouped = true
	p.mu.Unlock()
	return false, nil
}

// predictIndexHold is how long building an index of table holds the writer.
// known is false for a large table that this process has built none on, or that
// is given its indexes by a swap.
func (g *writeGate) predictIndexHold(ctx context.Context, db *sql.DB, table string, sizes map[string]int64) (hold time.Duration, known bool, err error) {
	rows, ok := sizes[table]
	if !ok {
		if exists, err := sqliteTableExists(ctx, db, table); err != nil || !exists {
			return 0, false, errors.Join(err, fmt.Errorf("table %s is not there", table))
		}
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM `+quoteIdent(table)+` LIMIT ?)`, analyzeCopyRows+1).Scan(&rows); err != nil {
			return 0, false, fmt.Errorf("count %s: %w", table, err)
		}
		if rows > analyzeCopyRows {
			if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+quoteIdent(table)).Scan(&rows); err != nil {
				return 0, false, fmt.Errorf("count %s: %w", table, err)
			}
		}
		sizes[table] = rows
	}
	if g == nil || g.swaps.everyTable.Load() && rows > 0 {
		return 0, false, nil
	}
	if copying, err := sqliteTableExists(ctx, db, newTableSwap(table).swap); err != nil || copying {
		return 0, false, err
	}
	if rows <= analyzeCopyRows {
		return time.Duration(rows) * 5 * time.Microsecond, true, nil
	}
	g.swaps.mu.Lock()
	defer g.swaps.mu.Unlock()
	hold = time.Duration(g.swaps.holds[table] * float64(rows))
	return hold, hold != 0, nil
}

func (p *onlineUpgrade) buildGroup(ctx context.Context, db *sql.DB, builds []onlineIndexOp, sizes map[string]int64) (bool, error) {
	for _, op := range builds {
		if sizes[op.table] > analyzeCopyRows {
			if _, err := preReadIndexTable(ctx, db, op.table, op.shape); err != nil {
				return false, fmt.Errorf("read %s before building %s: %w", op.table, op.name, err)
			}
		}
	}
	var names []string
	var held time.Duration
	_, err := runOnlineStep(withSQLiteIndexBuild(withSQLiteIdleWriter(ctx)), db, func(ctx context.Context, tx *sql.Tx) (bool, error) {
		began := time.Now()
		defer func() { held = time.Since(began) }()
		p.gate.extendHeld(time.Now().Add(maintenanceHold))
		for _, op := range builds {
			if len(names) > 0 && time.Since(began) > 2*schemaGroupHold {
				break
			}
			if exists, err := sqliteIndexExists(ctx, tx, op.name); err != nil {
				return false, err
			} else if exists {
				continue
			}
			holdCensusIndexBuild(ctx, op.name)
			if err := createIndexAnalyzedTx(ctx, tx, op.table, SQLiteIndex{Name: op.name, DDL: op.sql}, nil); err != nil {
				return false, err
			}
			names = append(names, op.name)
		}
		return true, nil
	})
	if err != nil {
		return p.ungroup(ctx, fmt.Errorf("build %d indexes: %w", len(builds), err))
	}
	if len(names) == 0 {
		return false, nil
	}
	p.gate.indexBuilds.built.Add(int64(len(names)))
	storeLog().Info("store: built indexes together", "count", len(names), "indexes", strings.Join(names, " "), "held", held.Round(time.Millisecond))
	return true, nil
}
