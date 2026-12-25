package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Merging the pieces of search tables.
//
// An FTS5 table stores what each write adds as a piece of its own, and a search looks
// into every piece. Left to itself SQLite merges sixteen pieces of a kind into one
// inside whichever write comes next, however small that is. On a large library with a
// cold hard disk that write held the writer for three minutes, and every sign-in and
// setting behind it failed. KeepSearchMerged does it instead: a few pages at a time,
// each in a turn of its own behind everybody who saves.
//
// The settings are stored in each table. A release that doesn't merge by itself still
// does so in its writes, from searchPiecesMost pieces on.
const (
	// searchPiecesMost is how many pieces of a kind a table may have before a write
	// merges some of them again. It is the most SQLite takes.
	searchPiecesMost = 64
	// searchPiecesCrisis is when a write merges a whole kind at once. A table has room
	// for 2,000 pieces, and writes fail without it.
	searchPiecesCrisis = 1000
	// searchPiecesMerged is how many pieces of a kind are merged. It is SQLite's own
	// default for the 'merge' command.
	searchPiecesMerged = 4
	// searchPiecesPressing is from where on merging doesn't rest between its turns.
	searchPiecesPressing = 32
	// searchMergePages is the most pages one turn writes.
	searchMergePages = 256
	// searchMergeGiveWay is how long a turn waits for somebody who waits for a page.
	searchMergeGiveWay = time.Second
)

// searchMergeEvery is how long after a write the tables are looked at.
var searchMergeEvery = 5 * time.Second

// searchTable is a full-text table of the database.
type searchTable struct {
	name string
	// marks says that deleted entries stay in the pieces as marks until a merge.
	marks bool
}

func (t searchTable) quoted(suffix string) string { return quoteIdent(t.name + suffix) }

// automerge is the setting for the merging inside writes. A table with marks merges
// for their sake from the first one on, so there it is off altogether.
func (t searchTable) automerge() int {
	if t.marks {
		return 0
	}
	return searchPiecesMost
}

// KeepSearchMerged merges the pieces of db's search tables as they appear, until ctx
// ends. The merging, not the settings, waits for settled, which may be nil. On
// PostgreSQL it returns at once.
func KeepSearchMerged(ctx context.Context, db *sql.DB, settled <-chan struct{}) {
	gate := gateOfDB(ctx, db)
	if gate == nil {
		return
	}
	// Its own channel, and not one of the gate's for good: a test that holds the time still
	// has to see that nothing goes on here.
	written := make(chan struct{}, 1)
	gate.searchWritten.Store(&written)
	defer gate.searchWritten.CompareAndSwap(&written, nil)
	m := searchMerger{db: db}
	m.report(ctx, m.look(ctx))
	if settled != nil {
		select {
		case <-settled:
		case <-ctx.Done():
			return
		}
	}
	for ctx.Err() == nil {
		m.report(ctx, m.mergeAll(ctx))
		select {
		case <-written:
		case <-ctx.Done():
			return
		}
		select {
		case <-time.After(searchMergeEvery):
		case <-ctx.Done():
			return
		}
	}
}

type searchMerger struct {
	db      *sql.DB
	version int64 // of the schema the tables were read from
	tables  []searchTable
	query   string
	due     []searchPieces
	pace    chunkPace
	failed  map[string]bool   // tables that are left alone until the schema changes
	done    map[string]string // the list of pieces that a turn found nothing to do with
}

// searchPieces is what a table has to merge.
type searchPieces struct {
	table searchTable
	most  int           // pieces of the kind that has most
	next  []searchPiece // those the next turn reads
	list  string        // as it is stored
}

type searchPiece struct{ id, first, last int64 }

func (m *searchMerger) report(ctx context.Context, err error) {
	if err != nil && ctx.Err() == nil {
		storeLog().Debug("sqlite: merging the search tables", "err", err)
	}
}

// look reads which tables have pieces to merge, and gives new tables their settings.
func (m *searchMerger) look(ctx context.Context) error {
	m.due = m.due[:0]
	var version int64
	if err := m.db.QueryRowContext(ctx, `PRAGMA schema_version`).Scan(&version); err != nil {
		return err
	}
	if version != m.version || m.query == "" {
		if err := m.readTables(ctx); err != nil {
			return err
		}
		m.version = version
	}
	if len(m.tables) == 0 {
		return nil
	}
	rows, err := m.db.QueryContext(ctx, m.query)
	if err != nil {
		m.query = "" // a table has gone meanwhile
		return err
	}
	defer rows.Close()
	var unset []searchTable
	for rows.Next() {
		var i, automerge int
		var structure []byte
		if err := rows.Scan(&i, &automerge, &structure); err != nil {
			return err
		}
		table := m.tables[i]
		if m.failed[table.name] {
			continue
		}
		if automerge != table.automerge() {
			unset = append(unset, table)
		}
		if pieces, ok := piecesToMerge(structure); ok {
			if pieces.table, pieces.list = table, string(structure); m.done[table.name] == pieces.list {
				continue
			}
			m.due = append(m.due, pieces)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, table := range unset {
		err = errors.Join(err, m.run(ctx, table, func(tx *sql.Tx) error {
			for _, setting := range []struct {
				name  string
				value int
			}{{"crisismerge", searchPiecesCrisis}, {"automerge", table.automerge()}} {
				if _, err := tx.ExecContext(ctx, `INSERT INTO `+table.quoted("")+`(`+table.quoted("")+`,rank) VALUES(?,?)`, setting.name, setting.value); err != nil {
					return err
				}
			}
			return nil
		}))
	}
	return err
}

func (m *searchMerger) readTables(ctx context.Context) error {
	rows, err := m.db.QueryContext(ctx, `SELECT name,lower(sql) FROM sqlite_master WHERE type='table' AND sql LIKE 'CREATE VIRTUAL TABLE%USING fts5%' ORDER BY name`)
	if err != nil {
		return err
	}
	defer rows.Close()
	m.tables, m.query = nil, ""
	m.failed, m.done = map[string]bool{}, map[string]string{}
	var parts []string
	for rows.Next() {
		var table searchTable
		var definition string
		if err := rows.Scan(&table.name, &definition); err != nil {
			return err
		}
		table.marks = strings.Contains(definition, "contentless_delete")
		// Row 10 is where FTS5 keeps the list of the pieces.
		parts = append(parts, fmt.Sprintf(`SELECT %d,COALESCE((SELECT v FROM %s WHERE k='automerge'),-1),block FROM %s WHERE id=10`,
			len(m.tables), table.quoted("_config"), table.quoted("_data")))
		m.tables = append(m.tables, table)
	}
	m.query = strings.Join(parts, " UNION ALL ")
	return rows.Err()
}

// mergeAll merges until nothing is left to do.
func (m *searchMerger) mergeAll(ctx context.Context) error {
	for {
		if err := m.look(ctx); err != nil || len(m.due) == 0 {
			return err
		}
		merged := false
		for _, pieces := range m.due {
			some, err := m.merge(ctx, pieces)
			if err != nil {
				return err
			}
			if !some {
				m.done[pieces.table.name] = pieces.list
			}
			merged = merged || some
		}
		if !merged {
			return nil
		}
	}
}

// merge is one turn. It reports whether there was anything to do.
func (m *searchMerger) merge(ctx context.Context, pieces searchPieces) (bool, error) {
	if err := GiveWay(ctx, m.db, searchMergeGiveWay); err != nil {
		return false, err
	}
	pages := ChunkRows(withChunkPace(ctx, &m.pace), searchMergePages)
	reading := time.Now()
	m.readAhead(ctx, pieces, pages)
	read := time.Since(reading)
	var before, after int64
	var held time.Duration
	err := m.run(ctx, pieces.table, func(tx *sql.Tx) error {
		start := time.Now()
		defer func() { held = time.Since(start) }()
		if err := tx.QueryRowContext(ctx, `SELECT total_changes()`).Scan(&before); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO `+pieces.table.quoted("")+`(`+pieces.table.quoted("")+`,rank) VALUES('merge',?)`, pages); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT total_changes()`).Scan(&after)
	})
	m.pace.observe(held)
	if err != nil || pieces.most >= searchPiecesPressing {
		return after-before > 1, err
	}
	// The disk is somebody else's for as long. On a cold one the reading takes longest.
	select {
	case <-time.After(read + held):
	case <-ctx.Done():
	}
	return after-before > 1, ctx.Err() // the statement itself counts as one
}

// run is one turn of the writer for table. A table that fails is left alone
// for now.
func (m *searchMerger) run(ctx context.Context, table searchTable, write func(*sql.Tx) error) error {
	err := RunChunkTx(ctx, m.db, write)
	if err == nil || ctx.Err() != nil || IsDatabaseWriteContention(err) {
		return err
	}
	m.query = "" // it may have been dropped
	m.failed[table.name] = true
	storeLog().Warn("sqlite: the pieces of a search table can't be merged", "table", table.name, "err", err)
	return nil
}

// readAhead reads the pages the next turn merges, so that it finds them in memory: on
// a cold disk the reading takes longest, and nobody has to wait for that.
func (m *searchMerger) readAhead(ctx context.Context, pieces searchPieces, pages int) {
	each := int64(max(2*pages/len(pieces.next), 2))
	for _, piece := range pieces.next {
		// FTS5 numbers a page by its piece and its place there.
		first := piece.id<<37 + piece.first
		var size sql.NullInt64
		if err := m.db.QueryRowContext(ctx, `SELECT SUM(length(block)) FROM `+pieces.table.quoted("_data")+` WHERE id BETWEEN ? AND ?`,
			first, first+min(each, piece.last-piece.first+1)-1).Scan(&size); err != nil {
			return
		}
	}
}

// piecesToMerge reads the list of a table's pieces as FTS5 stores it, and chooses as
// its 'merge' command does. ok is false with nothing to merge.
func piecesToMerge(structure []byte) (pieces searchPieces, ok bool) {
	r := structureReader{rest: structure}
	r.skip(4)
	// Tables with marks have a longer list.
	marks := len(r.rest) >= 4 && string(r.rest[:4]) == "\xff\x00\x00\x01"
	if marks {
		r.skip(4)
	}
	kinds := r.number()
	r.number() // pieces in all
	r.number() // pages written so far
	most, marked, found := int64(searchPiecesMerged-1), int64(9), false
	for ; kinds > 0 && !r.failed; kinds-- {
		merging, count := r.number(), r.number()
		var here []searchPiece
		var entries, gone int64
		for ; count > 0 && !r.failed; count-- {
			here = append(here, searchPiece{r.number(), r.number(), r.number()})
			if marks {
				r.number()
				r.number()
				r.number()
				gone += r.number()
				entries += r.number()
			}
		}
		n := int64(len(here))
		pieces.most = max(pieces.most, len(here))
		switch {
		case found: // one that has begun is ended first
		case merging > 0:
			found = true
			if merging > most || len(pieces.next) == 0 {
				pieces.next = here[:min(merging, n)]
			}
		case n > most:
			most, pieces.next = n, here
		case most < searchPiecesMerged && entries > 0 && gone*100/entries > marked:
			marked, pieces.next = gone*100/entries, here
		}
	}
	return pieces, len(pieces.next) > 0 && !r.failed
}

// structureReader reads the numbers of an FTS5 record: seven bits a byte, the highest
// first, and a ninth byte in full.
type structureReader struct {
	rest   []byte
	failed bool
}

func (r *structureReader) skip(n int) {
	if r.failed = r.failed || len(r.rest) < n; !r.failed {
		r.rest = r.rest[n:]
	}
}

func (r *structureReader) number() (n int64) {
	for i := range 9 {
		if r.failed = r.failed || len(r.rest) == 0; r.failed {
			return 0
		}
		b := r.rest[0]
		r.rest = r.rest[1:]
		if i == 8 {
			return n<<8 | int64(b)
		}
		n = n<<7 | int64(b&0x7f)
		if b < 0x80 {
			return n
		}
	}
	return n
}
