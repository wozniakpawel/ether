package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/datafs"
)

// Building indexes on a large table without holding the writer for the build.
//
// SQLite builds an index in one statement that cannot be split, and holds
// the writer from its start to its commit: about as long as the table is
// large. On a busy server every writer waits behind it (#1744). So an online
// upgrade gives a table whose builds would hold the writer longer than
// longestIndexHold its new indexes by rebuilding the table beside itself, in
// turns that each hold the writer for a bounded time whatever the table's
// size:
//
//  1. One turn creates <table>_swap, a copy of the table's definition, with
//     the indexes the table keeps (under temporary names) and every index the
//     upgrade is ready to build on it now, from every step and index set that
//     wants one (swapWants): one copy per table, not one per index. Triggers
//     on the table keep the copy equal to it from then on. <table>_swap_state
//     holds the plan and the copy's cursor.
//  2. Turns of ChunkRows rows copy the table into it in key order. They are
//     ordinary background turns: a foreground writer waits for at most one
//     of them, and none is ever passed over or thrown away. The cursor
//     commits with each turn, so a restart continues where it stopped.
//  3. The copy's statistics are taken from every row, outside the writer
//     (analyzeSwapTable). One short transaction then swaps the two tables: the
//     table becomes <table>_swap_retired and the copy takes its name, the
//     indexes swap names (writable_schema, so the copy's indexes keep the
//     names and the text an offline upgrade gives them), the table's own
//     triggers and the views and triggers that name it are put back as they
//     were written. Its work follows the size of the schema, not the table.
//  4. <table>_swap_retired is dropped, one index per turn and then the table.
//
// The schema says which of these comes next. If the table's definition or
// its indexes change under a swap, the copy is given up (retired) and a new
// swap begins with what is wanted then. An offline upgrade drops what an
// unfinished swap left and builds in place.
//
// A table the copy cannot reproduce exactly is indexed in place instead,
// with a warning: one that another table's definition names (a foreign key
// the renames would move), a WITHOUT ROWID table with a key that is not
// integer or text, one with a partial or expression unique index (the copy's
// triggers could not find the row a REPLACE removes), a virtual table's
// shadow, or one there is not disk space to copy.

// swapBatch is the most rows one copy or retire turn moves; ChunkRows
// paces it.
const swapBatch = 5000

// swapIndexSuffix ends the name an index of the table has on the copy.
const swapIndexSuffix = "__swap"

// retiredIndexSuffix ends the name an index of the old table gets when the
// copy takes its place.
const retiredIndexSuffix = "__retired"

// swapDiskFactor is how much free space a swap wants, in multiples of the
// table and its indexes: the copy, and the WAL that carries it.
const swapDiskFactor = 2

type tableSwap struct {
	table, swap, retired, state string
	triggers                    [3]string
}

func newTableSwap(table string) tableSwap {
	return tableSwap{
		table: table, swap: table + "_swap", retired: table + "_swap_retired", state: table + "_swap_state",
		triggers: [3]string{table + "_swap_insert", table + "_swap_update", table + "_swap_delete"},
	}
}

// IsTableSwapObject reports whether name is a table an online index swap
// creates beside the table it rebuilds. Such a table holds nothing of its
// own: backups and table inventories leave it out.
func IsTableSwapObject(name string) bool {
	name = strings.ToLower(name)
	return strings.HasSuffix(name, "_swap") || strings.HasSuffix(name, "_swap_retired") || strings.HasSuffix(name, "_swap_state")
}

// IsTableSwapTrigger reports whether name is one of the triggers that keep
// a table swap's copy equal to its table. Code that replaces a table and
// moves its triggers to the replacement leaves these behind: the swap then
// sees the table replaced and starts over from the new one.
func IsTableSwapTrigger(name string) bool {
	name = strings.ToLower(name)
	return strings.HasSuffix(name, "_swap_insert") || strings.HasSuffix(name, "_swap_update") || strings.HasSuffix(name, "_swap_delete")
}

// swapIndex is one index of a swap's copy: the name it has on the copy and
// the name and text it ends with.
type swapIndex struct {
	Temp string `json:"temp,omitempty"`
	Name string `json:"name"`
	SQL  string `json:"sql"`
}

// swapPlan is what a swap's first turn decided, kept in <table>_swap_state.
type swapPlan struct {
	// Create is the table's CREATE TABLE as the schema held it.
	Create string `json:"create"`
	// Columns are the stored columns, quoted; Rowid copies the rowid too
	// (a rowid table without an INTEGER PRIMARY KEY). Keys is the primary
	// key of a WITHOUT ROWID table, empty for a rowid table.
	Columns []string `json:"columns"`
	Rowid   bool     `json:"rowid"`
	Keys    []string `json:"keys,omitempty"`
	// Uniques are the column lists of the unique keys other than the
	// primary key.
	Uniques [][]string `json:"uniques,omitempty"`
	// Kept are the table's own indexes, built on the copy under Temp; Built
	// the indexes the swap adds; Dropped the names of indexes it leaves out.
	Kept    []swapIndex `json:"kept,omitempty"`
	Built   []swapIndex `json:"built"`
	Dropped []string    `json:"dropped,omitempty"`
	// Hold is how many nanoseconds per row an index build held the writer
	// (writeGate.noteIndexHold) when the swap was begun for it. A process that
	// finds the copy knows by it that the copy is worth finishing.
	Hold float64 `json:"hold,omitempty"`
	// Schema is the registered schema the swap was begun under
	// (registeredSchema). Only a process with the same one goes on with it.
	Schema string `json:"schema,omitempty"`
}

func (p swapPlan) withoutRowid() bool { return len(p.Keys) != 0 }

// names lists the indexes the table must hold while the swap runs.
func (p swapPlan) names() []string {
	var out []string
	for _, k := range p.Kept {
		out = append(out, strings.ToLower(k.Name))
	}
	for _, d := range p.Dropped {
		out = append(out, strings.ToLower(d))
	}
	slices.Sort(out)
	return out
}

// retired is an index the copy has and no release keeps any more, "" when it
// has none. A copy that an earlier release began is not worth finishing then:
// it writes every such index again, only for it to be dropped.
func (p swapPlan) retired() string {
	for _, index := range slices.Concat(p.Kept, p.Built) {
		if IndexRetired(SQLite, index.Name) {
			return index.Name
		}
	}
	return ""
}

func sqliteTableExists(ctx context.Context, q queryer, name string) (bool, error) {
	var exists bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM main.sqlite_schema WHERE type='table' AND name=?)`, name).Scan(&exists)
	return exists, err
}

// swapTurn is one turn of giving table the index requested (nil when the
// caller only drives a swap that is under way). It reports built once the
// requested index exists and no swap of the table is under way.
func (g *writeGate) swapTurn(ctx context.Context, db *sql.DB, table string, requested *SQLiteIndex) (built bool, err error) {
	w := newTableSwap(table)
	ctx = context.WithValue(withChunkPace(ctx, g.swapPace(table)), swapStatsKey{}, g.swapStats(table))
	copying, err := sqliteTableExists(ctx, db, w.swap)
	if err != nil {
		return false, err
	}
	if copying {
		g.noteSwapProgress()
		if !g.mustSwap(table) {
			// Another run began it. A copy is worth its time only for a table
			// whose own builds hold the writer for too long. None has here, so
			// what that run measured counts, by the rule of this release.
			needed, err := g.resumesSwap(ctx, db, w)
			if err != nil {
				return false, err
			}
			if !needed {
				return false, w.abandon(ctx, db, "its indexes are built in place first")
			}
			storeLog().Info("store: going on with the rebuild of a table that an earlier start began", "table", table)
		}
		return false, w.continueSwap(ctx, db)
	}
	if requested != nil {
		exists, err := sqliteIndexExists(ctx, db, requested.Name)
		if err != nil || exists {
			return exists, err
		}
	}
	retired, err := sqliteTableExists(ctx, db, w.retired)
	if err != nil {
		return false, err
	}
	if retired {
		// A new copy may want an index name the retired table still holds.
		g.noteSwapProgress()
		_, err := retireBatch(ctx, db, w.retired)
		return false, err
	}
	if requested == nil {
		return true, nil
	}
	creates, drops, err := g.swapWants(ctx, db, table, *requested)
	if err != nil {
		return false, err
	}
	g.noteSwapProgress()
	g.swaps.mu.Lock()
	hold := g.swaps.holds[table]
	g.swaps.mu.Unlock()
	return false, w.begin(ctx, db, creates, drops, hold)
}

// registeredSchema names the migrations this program knows.
func registeredSchema() string {
	hash := sha256.New()
	for _, m := range registered() {
		fmt.Fprintf(hash, "%s %d\n", m.component, m.version)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// resumable reports whether an earlier start with the same schema measured that
// the copy is needed.
func (p *swapPlan) resumable() bool {
	return p != nil && p.Hold > 0 && p.Schema == registeredSchema()
}

// resumesSwap reports whether a copy that an earlier start began is needed by the
// rule of this release, and then takes over what that start measured.
func (g *writeGate) resumesSwap(ctx context.Context, db *sql.DB, w tableSwap) (bool, error) {
	plan, _, _, err := w.load(ctx, db)
	if err != nil || !plan.resumable() {
		return false, err
	}
	var rows int64
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+quoteIdent(w.table)).Scan(&rows); err != nil {
		return false, err
	}
	if time.Duration(plan.Hold*float64(rows)) <= longestIndexHold {
		return false, nil
	}
	g.noteIndexHold(w.table, rows, time.Duration(plan.Hold*float64(rows)))
	return g.mustSwap(w.table), nil
}

type indexWantedKey struct{}

// withIndexWanted carries buildIndexTurnIf's wanted into the turn that
// begins a swap, which asks it with its transaction before it creates
// anything.
func withIndexWanted(ctx context.Context, wanted func(context.Context, Querier) (bool, error)) context.Context {
	if wanted == nil {
		return ctx
	}
	return context.WithValue(ctx, indexWantedKey{}, wanted)
}

// continueSwap runs the next turn of a swap under way: a copy turn, the
// exchange, or, when the table changed under it, giving the copy up.
func (w tableSwap) continueSwap(ctx context.Context, db *sql.DB) error {
	plan, cursor, copied, err := w.load(ctx, db)
	if err != nil {
		return err
	}
	if plan == nil {
		return w.abandon(ctx, db, "the swap has no plan")
	}
	if why, err := w.changed(ctx, db, *plan); err != nil || why != "" {
		if err != nil {
			return err
		}
		return w.abandon(ctx, db, why)
	}
	if retired := plan.retired(); retired != "" {
		return w.abandon(ctx, db, "it keeps index "+retired+", which this release retired")
	}
	if !copied {
		return w.copyTurn(ctx, db, *plan, cursor)
	}
	return w.exchange(ctx, db, *plan)
}

// load reads the swap's plan and cursor; plan is nil without a state row.
func (w tableSwap) load(ctx context.Context, q queryer) (plan *swapPlan, cursor string, copied bool, err error) {
	exists, err := sqliteTableExists(ctx, q, w.state)
	if err != nil || !exists {
		return nil, "", false, err
	}
	var text string
	err = q.QueryRowContext(ctx, `SELECT plan, cursor, copied FROM `+quoteIdent(w.state)+` WHERE id=1`).Scan(&text, &cursor, &copied)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", false, nil
	}
	if err != nil {
		return nil, "", false, err
	}
	plan = new(swapPlan)
	if err := json.Unmarshal([]byte(text), plan); err != nil {
		return nil, "", false, nil
	}
	return plan, cursor, copied, nil
}

// changed says why the table no longer matches the swap's plan, "" when it
// does: its definition, or the indexes it holds.
func (w tableSwap) changed(ctx context.Context, q queryer, plan swapPlan) (string, error) {
	var create string
	err := q.QueryRowContext(ctx, `SELECT sql FROM main.sqlite_schema WHERE type='table' AND name=?`, w.table).Scan(&create)
	if errors.Is(err, sql.ErrNoRows) {
		return "the table is gone", nil
	}
	if err != nil {
		return "", err
	}
	if create != plan.Create {
		return "the table's definition changed", nil
	}
	// A table replaced by one of the same definition (the catalogue's tier
	// swap) has lost the triggers that keep the copy equal to it.
	var mirrors int
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM main.sqlite_schema WHERE type='trigger' AND tbl_name=? AND name IN (?,?,?)`,
		w.table, w.triggers[0], w.triggers[1], w.triggers[2]).Scan(&mirrors); err != nil {
		return "", err
	}
	if mirrors != len(w.triggers) {
		return "the table lost the triggers that keep its copy", nil
	}
	names, err := ownIndexes(ctx, q, w.table)
	if err != nil {
		return "", err
	}
	have := make([]string, 0, len(names))
	for _, n := range names {
		have = append(have, strings.ToLower(n.name))
	}
	slices.Sort(have)
	if !slices.Equal(have, plan.names()) {
		return "the table's indexes changed", nil
	}
	for _, b := range plan.Built {
		taken, err := sqliteIndexExists(ctx, q, b.Name)
		if err != nil {
			return "", err
		}
		var on string
		if taken {
			if err := q.QueryRowContext(ctx, `SELECT tbl_name FROM main.sqlite_schema WHERE type='index' AND name=?`, b.Name).Scan(&on); err != nil {
				return "", err
			}
		}
		if taken && !strings.EqualFold(on, w.swap) {
			return "index " + b.Name + " was built elsewhere", nil
		}
	}
	return "", nil
}

type namedIndex struct{ name, sql string }

// ownIndexes lists the indexes created on table by CREATE INDEX, in schema
// order. The keys its definition declares come with the definition.
func ownIndexes(ctx context.Context, q queryer, table string) ([]namedIndex, error) {
	rows, err := q.QueryContext(ctx, `SELECT name, sql FROM main.sqlite_schema WHERE type='index' AND tbl_name=? AND sql IS NOT NULL ORDER BY rowid`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []namedIndex
	for rows.Next() {
		var n namedIndex
		if err := rows.Scan(&n.name, &n.sql); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

var (
	createTableName = regexp.MustCompile(`(?is)^(CREATE\s+TABLE\s+)("[^"]+"|[A-Za-z_][A-Za-z_0-9]*)`)
	// storedIndex reads a CREATE INDEX as sqlite_schema keeps it: the name
	// (group 2) and the table after ON (group 3), each quoted or bare.
	storedIndex   = regexp.MustCompile(`(?is)^CREATE\s+(UNIQUE\s+)?INDEX\s+("(?:[^"]|"")+"|\[[^\]]+\]|` + "`[^`]+`" + `|[A-Za-z_][A-Za-z_0-9$]*)\s+ON\s+("(?:[^"]|"")+"|\[[^\]]+\]|` + "`[^`]+`" + `|[A-Za-z_][A-Za-z_0-9$]*)`)
	swapIndexHead = regexp.MustCompile(`(?is)^CREATE\s+(UNIQUE\s+)?INDEX\s+(IF\s+NOT\s+EXISTS\s+)?`)
)

// renameIndexSQL is an index's statement with name for its name and, when
// table is not empty, table for its table. The rest is kept as written.
func renameIndexSQL(statement, name, table string) (string, error) {
	m := storedIndex.FindStringSubmatchIndex(statement)
	if m == nil {
		return "", fmt.Errorf("%.60q is not a CREATE INDEX", statement)
	}
	out := statement[:m[4]] + quoteIdentIfNeeded(name) + statement[m[5]:m[6]]
	if table != "" {
		out += quoteIdentIfNeeded(table)
	} else {
		out += statement[m[6]:m[7]]
	}
	return out + statement[m[7]:], nil
}

// storedIndexSQL is the text SQLite keeps for a CREATE INDEX statement:
// without IF NOT EXISTS, from the index's name on as written.
func storedIndexSQL(statement string) (string, error) {
	m := swapIndexHead.FindStringSubmatchIndex(statement)
	if m == nil {
		return "", fmt.Errorf("%.60q is not a CREATE INDEX", statement)
	}
	unique := ""
	if m[2] >= 0 {
		unique = " UNIQUE"
	}
	return "CREATE" + unique + " INDEX " + statement[m[1]:], nil
}

func quoteIdentIfNeeded(name string) string {
	for i := 0; i < len(name); i++ {
		if !isIdentByte(name[i]) || (i == 0 && name[i] >= '0' && name[i] <= '9') {
			return quoteIdent(name)
		}
	}
	return name
}

// swapEligible reports why table cannot be rebuilt beside itself, "" when
// it can. It reads the schema only.
func swapEligible(ctx context.Context, q queryer, table string) (string, error) {
	if IsTableSwapObject(table) {
		return "it is a swap's own table", nil
	}
	var kind string
	var withoutRowid int
	err := q.QueryRowContext(ctx, `SELECT type, wr FROM pragma_table_list WHERE schema='main' AND name=?`, table).Scan(&kind, &withoutRowid)
	if errors.Is(err, sql.ErrNoRows) {
		return "there is no such table", nil
	}
	if err != nil {
		return "", err
	}
	if kind != "table" {
		return "it is a " + kind + " table", nil
	}
	var create string
	if err := q.QueryRowContext(ctx, `SELECT sql FROM main.sqlite_schema WHERE type='table' AND name=?`, table).Scan(&create); err != nil {
		return "", err
	}
	if createTableName.FindStringIndex(create) == nil {
		return "its definition is not a plain CREATE TABLE", nil
	}
	others, err := q.QueryContext(ctx, `SELECT name, COALESCE(sql,'') FROM main.sqlite_schema WHERE type='table' AND name<>?`, table)
	if err != nil {
		return "", err
	}
	lower := strings.ToLower(table)
	for others.Next() {
		var name, statement string
		if err := others.Scan(&name, &statement); err != nil {
			others.Close()
			return "", err
		}
		// A virtual table names it as its content (FTS external content),
		// by name and rowid: the swap keeps both.
		if withoutRowid == 0 && createVirtualTable.MatchString(statement) {
			continue
		}
		if mentionsIdentifier(strings.ToLower(statement), lower) {
			others.Close()
			return "table " + name + " refers to it", nil
		}
	}
	others.Close()
	if err := others.Err(); err != nil {
		return "", err
	}
	if withoutRowid != 0 {
		keys, err := swapKeys(ctx, q, table)
		if err != nil {
			return "", err
		}
		if keys == nil {
			return "its primary key is not integer or text", nil
		}
	}
	if _, why, err := uniqueKeys(ctx, q, table); err != nil || why != "" {
		return why, err
	}
	cols, err := q.QueryContext(ctx, `SELECT COUNT(*) FROM pragma_table_xinfo(?) WHERE hidden=1`, table)
	if err != nil {
		return "", err
	}
	var hidden int
	if cols.Next() {
		_ = cols.Scan(&hidden)
	}
	cols.Close()
	if hidden != 0 {
		return "it has hidden columns", nil
	}
	return "", nil
}

var createVirtualTable = regexp.MustCompile(`(?i)^\s*CREATE\s+VIRTUAL\s+TABLE\b`)

// swapKeys lists the quoted primary key columns of a WITHOUT ROWID table in
// key order, nil when one of them is not stored as an integer or text: the
// copy cursor holds their values as JSON, which keeps those exactly.
func swapKeys(ctx context.Context, q queryer, table string) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT name, upper(type) FROM pragma_table_info(?) WHERE pk>0 ORDER BY pk`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var name, typ string
		if err := rows.Scan(&name, &typ); err != nil {
			return nil, err
		}
		if !strings.Contains(typ, "INT") && !strings.Contains(typ, "TEXT") && !strings.Contains(typ, "CHAR") {
			return nil, rows.Err()
		}
		keys = append(keys, quoteIdent(name))
	}
	return keys, rows.Err()
}

// uniqueKeys lists the columns of every unique key of table other than its
// primary key. why says why the copy could not keep up with one.
func uniqueKeys(ctx context.Context, q queryer, table string) (keys [][]string, why string, err error) {
	rows, err := q.QueryContext(ctx, `SELECT name, origin, partial FROM pragma_index_list(?) WHERE "unique"=1 AND origin<>'pk'`, table)
	if err != nil {
		return nil, "", err
	}
	type unique struct {
		name    string
		partial bool
	}
	var list []unique
	for rows.Next() {
		var u unique
		var origin string
		if err := rows.Scan(&u.name, &origin, &u.partial); err != nil {
			rows.Close()
			return nil, "", err
		}
		list = append(list, u)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	for _, u := range list {
		if u.partial {
			return nil, "unique index " + u.name + " is partial", nil
		}
		cols, err := q.QueryContext(ctx, `SELECT cid, COALESCE(name,'') FROM pragma_index_xinfo(?) WHERE key=1 ORDER BY seqno`, u.name)
		if err != nil {
			return nil, "", err
		}
		var names []string
		expression := false
		for cols.Next() {
			var cid int
			var name string
			if err := cols.Scan(&cid, &name); err != nil {
				cols.Close()
				return nil, "", err
			}
			if cid < 0 {
				expression = true
			}
			names = append(names, quoteIdent(name))
		}
		cols.Close()
		if err := cols.Err(); err != nil {
			return nil, "", err
		}
		if expression {
			return nil, "unique index " + u.name + " has an expression", nil
		}
		keys = append(keys, names)
	}
	return keys, "", nil
}

// Keep the names on the outside of the CROSS JOIN so SQLite can pass one
// name equality at a time to dbstat. An OR with the index-name subquery
// makes dbstat walk unrelated B-trees, including their overflow chains.
const swapRoomBytesSQL = `WITH trees(name) AS (
	SELECT ?
	UNION ALL
	SELECT name FROM main.sqlite_schema WHERE type='index' AND tbl_name=?
)
SELECT SUM(btree.pgsize) FROM trees CROSS JOIN dbstat('main',1) AS btree WHERE btree.name=trees.name`

// swapRoom reports whether the disk holds swapDiskFactor times what table
// and its indexes take now, and how much that is. Reading the sizes reads
// the table's pages; it holds no writer.
func swapRoom(ctx context.Context, q queryer, table string) (ok bool, need int64, err error) {
	var size sql.NullInt64
	if err := q.QueryRowContext(ctx, swapRoomBytesSQL, table, table).Scan(&size); err != nil {
		return false, 0, err
	}
	var path string
	if err := q.QueryRowContext(ctx, `SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&path); err != nil {
		return false, 0, err
	}
	need = swapDiskFactor * size.Int64
	if path == "" {
		return true, need, nil
	}
	// The copy and WAL grow in the database directory. On Windows the
	// filesystem capacity API requires a directory path.
	_, free, err := datafs.Usage(filepath.Dir(path))
	if err != nil {
		return false, need, err
	}
	return free >= need, need, nil
}

// begin creates the copy, its indexes and the triggers that keep it current,
// and its state, in one turn. The copy is empty, so the turn is short.
// creates[0] is the index the caller asked for; any other that the copy
// cannot hold (a column a later migration adds, say) is left for a later
// swap.
func (w tableSwap) begin(ctx context.Context, db *sql.DB, creates []SQLiteIndex, drops []string, hold float64) error {
	_, err := runOnlineStep(ctx, db, func(ctx context.Context, tx *sql.Tx) (bool, error) {
		// The index the swap is begun for may no longer be wanted
		// (withIndexWanted): then nothing begins.
		if wanted, _ := ctx.Value(indexWantedKey{}).(func(context.Context, Querier) (bool, error)); wanted != nil {
			if ok, err := wanted(ctx, tx); err != nil || !ok {
				return true, err
			}
		}
		conn := tx
		plan := swapPlan{Hold: hold, Schema: registeredSchema()}
		if err := conn.QueryRowContext(ctx, `SELECT sql FROM main.sqlite_schema WHERE type='table' AND name=?`, w.table).Scan(&plan.Create); err != nil {
			return false, err
		}
		match := createTableName.FindStringSubmatchIndex(plan.Create)
		if match == nil {
			return false, fmt.Errorf("the definition of %s is not a CREATE TABLE", w.table)
		}
		var withoutRowid int
		if err := conn.QueryRowContext(ctx, `SELECT wr FROM pragma_table_list WHERE schema='main' AND name=?`, w.table).Scan(&withoutRowid); err != nil {
			return false, err
		}
		var err error
		if withoutRowid != 0 {
			if plan.Keys, err = swapKeys(ctx, conn, w.table); err != nil {
				return false, err
			}
			if plan.Keys == nil {
				return false, fmt.Errorf("the primary key of %s cannot be a swap cursor", w.table)
			}
		}
		if plan.Columns, plan.Rowid, err = swapColumns(ctx, conn, w.table, withoutRowid != 0); err != nil {
			return false, err
		}
		var why string
		if plan.Uniques, why, err = uniqueKeys(ctx, conn, w.table); err != nil {
			return false, err
		}
		if why != "" {
			return false, fmt.Errorf("%s cannot be swapped: %s", w.table, why)
		}
		dropped := map[string]bool{}
		for _, d := range drops {
			dropped[strings.ToLower(d)] = true
		}
		own, err := ownIndexes(ctx, conn, w.table)
		if err != nil {
			return false, err
		}
		statements := []string{plan.Create[:match[4]] + quoteIdent(w.swap) + plan.Create[match[5]:]}
		for _, idx := range own {
			if dropped[strings.ToLower(idx.name)] {
				plan.Dropped = append(plan.Dropped, idx.name)
				continue
			}
			temp := idx.name + swapIndexSuffix
			ddl, err := renameIndexSQL(idx.sql, temp, w.swap)
			if err != nil {
				return false, err
			}
			statements = append(statements, ddl)
			plan.Kept = append(plan.Kept, swapIndex{Temp: temp, Name: idx.name, SQL: idx.sql})
		}
		for _, statement := range statements {
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return false, fmt.Errorf("%.80s: %w", statement, err)
			}
		}
		for i, index := range creates {
			stored, err := storedIndexSQL(index.DDL)
			if err != nil {
				return false, err
			}
			ddl, err := renameIndexSQL(stored, index.Name, w.swap)
			if err != nil {
				return false, err
			}
			if _, err := tx.ExecContext(ctx, `SAVEPOINT swap_index`); err != nil {
				return false, err
			}
			if _, err := tx.ExecContext(ctx, ddl); err != nil {
				if _, rerr := tx.ExecContext(ctx, `ROLLBACK TO swap_index; RELEASE swap_index`); rerr != nil {
					return false, rerr
				}
				if i == 0 {
					return false, fmt.Errorf("index %s on the copy of %s: %w", index.Name, w.table, err)
				}
				continue
			}
			if _, err := tx.ExecContext(ctx, `RELEASE swap_index`); err != nil {
				return false, err
			}
			plan.Built = append(plan.Built, swapIndex{Name: index.Name, SQL: stored})
		}
		for _, trigger := range w.mirrorTriggers(plan) {
			if _, err := tx.ExecContext(ctx, trigger); err != nil {
				return false, fmt.Errorf("%.80s: %w", trigger, err)
			}
		}
		text, err := json.Marshal(plan)
		if err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, `CREATE TABLE `+quoteIdent(w.state)+`(id INTEGER PRIMARY KEY CHECK (id=1), cursor TEXT NOT NULL, copied INTEGER NOT NULL, plan TEXT NOT NULL)`); err != nil {
			return false, err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO `+quoteIdent(w.state)+`(id,cursor,copied,plan) VALUES(1,'',0,?)`, string(text))
		return true, err
	})
	if err == nil {
		resetSwapCopyProgress(ctx)
		names := make([]string, 0, len(creates))
		for _, c := range creates {
			names = append(names, c.Name)
		}
		storeLog().Info("store: rebuilding a table beside itself for its new indexes", "table", w.table, "indexes", names, "dropped", drops)
	}
	return err
}

// swapColumns lists the stored, insertable columns of table, quoted, and
// whether its rowid is copied besides them: a rowid table without an
// INTEGER PRIMARY KEY, whose rowids a full-text index or a reader may name.
func swapColumns(ctx context.Context, q queryer, table string, withoutRowid bool) ([]string, bool, error) {
	rows, err := q.QueryContext(ctx, `SELECT name, type, pk, hidden FROM pragma_table_xinfo(?)`, table)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var cols []string
	pks, integerPK := 0, false
	for rows.Next() {
		var name, typ string
		var pk, hidden int
		if err := rows.Scan(&name, &typ, &pk, &hidden); err != nil {
			return nil, false, err
		}
		if pk > 0 {
			pks++
			integerPK = strings.EqualFold(strings.TrimSpace(typ), "INTEGER")
		}
		if hidden == 0 {
			cols = append(cols, quoteIdent(name))
		}
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	return cols, !withoutRowid && !(pks == 1 && integerPK), nil
}

// copyKey is what the copy is walked by and its triggers find a row by.
func (p swapPlan) copyKey() string {
	if p.withoutRowid() {
		return "(" + strings.Join(p.Keys, ",") + ")"
	}
	return "rowid"
}

// insertColumns are the columns a copy writes, the rowid first if copied.
func (p swapPlan) insertColumns() []string {
	if p.Rowid {
		return append([]string{"rowid"}, p.Columns...)
	}
	return p.Columns
}

// mirrorTriggers keep the copy equal to the table while it is filled. A row
// is removed from the copy before it is written again, and so is any row
// that holds one of its unique values: SQLite fires no delete trigger for a
// row a REPLACE removes, so no conflict policy of the statement that fired
// them can leave an old row in the copy.
func (w tableSwap) mirrorTriggers(plan swapPlan) []string {
	row := func(prefix string, names []string) string {
		out := make([]string, len(names))
		for i, n := range names {
			out[i] = prefix + "." + n
		}
		return "(" + strings.Join(out, ",") + ")"
	}
	keyOf := func(prefix string) string {
		if plan.withoutRowid() {
			return row(prefix, plan.Keys)
		}
		return prefix + ".rowid"
	}
	into := quoteIdent(w.swap)
	write := `DELETE FROM ` + into + ` WHERE ` + plan.copyKey() + `=` + keyOf("new") + `;`
	for _, u := range plan.Uniques {
		write += `
	DELETE FROM ` + into + ` WHERE (` + strings.Join(u, ",") + `)=` + row("new", u) + `;`
	}
	cols := plan.insertColumns()
	values := make([]string, len(cols))
	for i, c := range cols {
		values[i] = "new." + c
	}
	write += `
	INSERT INTO ` + into + `(` + strings.Join(cols, ",") + `) VALUES (` + strings.Join(values, ",") + `);`
	return []string{
		`CREATE TRIGGER ` + quoteIdent(w.triggers[0]) + ` AFTER INSERT ON ` + quoteIdent(w.table) + ` BEGIN
	` + write + `
END`,
		`CREATE TRIGGER ` + quoteIdent(w.triggers[1]) + ` AFTER UPDATE ON ` + quoteIdent(w.table) + ` BEGIN
	DELETE FROM ` + into + ` WHERE ` + plan.copyKey() + `=` + keyOf("old") + `;
	` + write + `
END`,
		`CREATE TRIGGER ` + quoteIdent(w.triggers[2]) + ` AFTER DELETE ON ` + quoteIdent(w.table) + ` BEGIN
	DELETE FROM ` + into + ` WHERE ` + plan.copyKey() + `=` + keyOf("old") + `;
END`,
	}
}

// copyTurn copies the next ChunkRows rows in key order and moves the cursor
// in the same transaction. A row the triggers already copied is the same
// row: the table is what is true now, and the copy takes it again.
func (w tableSwap) copyTurn(ctx context.Context, db *sql.DB, plan swapPlan, cursor string) error {
	var sample upgradeRowSample
	stats, _ := ctx.Value(swapStatsKey{}).(*TableSwapStats)
	_, err := runOnlineStep(withSQLiteIndexBuild(ctx), db, func(ctx context.Context, tx *sql.Tx) (bool, error) {
		defer swapTurnHeld(ctx, time.Now())
		holdCensusIndexBuild(ctx, w.swap)
		from := quoteIdent(w.table)
		key := plan.copyKey()
		var after string
		var args []any
		width := 1
		if plan.withoutRowid() {
			width = len(plan.Keys)
		}
		if cursor != "" {
			if plan.withoutRowid() {
				after, args = ` WHERE `+key+`>`+jsonTuple(width), repeatArg(cursor, width)
			} else {
				after, args = ` WHERE rowid>?`, []any{cursor}
			}
		}
		selectKey := "json_array(" + strings.Join(plan.Keys, ",") + ")"
		if !plan.withoutRowid() {
			selectKey = "CAST(rowid AS TEXT)"
		}
		var last sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT `+selectKey+` FROM `+from+after+` ORDER BY `+strings.Trim(key, "()")+` LIMIT 1 OFFSET ?`,
			append(args, ChunkRows(ctx, swapBatch)-1)...).Scan(&last)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		upTo, bound := after, args
		if last.Valid {
			if upTo == "" {
				upTo = ` WHERE `
			} else {
				upTo += ` AND `
			}
			if plan.withoutRowid() {
				upTo += key + `<=` + jsonTuple(width)
				bound = append(append([]any(nil), args...), repeatArg(last.String, width)...)
			} else {
				upTo += `rowid<=?`
				bound = append(append([]any(nil), args...), last.String)
			}
		}
		names := strings.Join(plan.insertColumns(), ",")
		res, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO `+quoteIdent(w.swap)+`(`+names+`) SELECT `+names+` FROM `+from+upTo, bound...)
		if err != nil {
			return false, err
		}
		if n, err := res.RowsAffected(); err == nil {
			swapTurnRows(ctx, n, ChunkRows(ctx, swapBatch))
			if stats != nil {
				sample.measure(ctx, tx, w.table, n, cursor == "")
				sample.complete = !last.Valid
			}
		}
		if !last.Valid {
			_, err = tx.ExecContext(ctx, `UPDATE `+quoteIdent(w.state)+` SET copied=1 WHERE id=1`)
			return true, err
		}
		_, err = tx.ExecContext(ctx, `UPDATE `+quoteIdent(w.state)+` SET cursor=? WHERE id=1`, last.String)
		return true, err
	})
	if err == nil && sample.measured {
		swapStatsMu.Lock()
		stats.copyProgress.commit(sample, time.Now())
		swapStatsMu.Unlock()
	}
	return err
}

func jsonTuple(n int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = fmt.Sprintf("json_extract(?,'$[%d]')", i)
	}
	return "(" + strings.Join(parts, ",") + ")"
}

func repeatArg(v any, n int) []any {
	out := make([]any, n)
	for i := range out {
		out[i] = v
	}
	return out
}

// analyzeSwapTable analyses the copy in a private database even when it is
// small. ANALYZE of each index in the live database reloads statistics for
// the whole schema each time, so a small swap can still spend most of its
// time analysing when the schema has many indexes.
func (w tableSwap) analyzeSwapTable(ctx context.Context, db *sql.DB) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	path, large, err := copyCandidate(ctx, conn, w.swap)
	if err != nil {
		return err
	}
	if path != "" {
		_, err := analyzeCopy(ctx, conn, path, w.swap)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if large && errors.Is(err, errNoScratchRoom) {
			// With both tables stored the disk is as full as it gets, and the
			// swap is what frees it. The indexes the table had keep their
			// statistics (installSwapStats), and maintenance takes the others.
			storeLog().Warn("store: swapping a table without new statistics", "table", w.table, "err", err)
			return nil
		}
		// Preserve in-place analysis for small swaps if scratch analysis
		// cannot complete. Large swaps keep their existing error handling.
		if large && !errors.Is(err, errNotCopyable) {
			return fmt.Errorf("copy planner statistics for %s: %w", w.swap, err)
		}
	}
	_, _, err = analyzeFull(ctx, conn, w.swap)
	return err
}

// exchange gives the copy statistics from every row and swaps the tables
// in one short transaction.
func (w tableSwap) exchange(ctx context.Context, db *sql.DB, plan swapPlan) error {
	if err := w.analyzeSwapTable(ctx, db); err != nil {
		return fmt.Errorf("statistics of %s: %w", w.swap, err)
	}
	_, err := runOnlineStep(ctx, db, func(ctx context.Context, tx *sql.Tx) (bool, error) {
		// The schema may have changed while the statistics were read.
		if why, err := w.changed(ctx, tx, plan); err != nil || why != "" {
			if err == nil {
				err = fmt.Errorf("%s changed before its swap: %s", w.table, why)
			}
			return false, err
		}
		return true, w.exchangeTx(ctx, tx, plan)
	})
	if err == nil {
		if g := gateOfDB(ctx, db); g != nil {
			g.indexBuilds.built.Add(int64(len(plan.Built)))
		}
		storeLog().Info("store: swapped in a table rebuilt with its new indexes", "table", w.table)
		submitOnlineTurn(db, swapLeftovers+" "+w.table, w.retireUnit)
	}
	return err
}

type schemaObject struct{ schema, kind, name, sql string }

func (w tableSwap) exchangeTx(ctx context.Context, tx *sql.Tx, plan swapPlan) (err error) {
	stats, err := w.copyStats(ctx, tx)
	if err != nil {
		return err
	}
	// Every view and trigger that names the table, its own triggers among
	// them, is dropped before the renames and put back as it was written
	// after them: the renames move nothing but the tables (legacyAlterTable).
	// SQLite moves the owning table of even a TEMP trigger in legacy mode.
	// Save those on this connection too, before they can follow the retired table.
	rows, err := tx.QueryContext(ctx, `SELECT schema_name, type, name, tbl_name, sql FROM (
		SELECT 'main' AS schema_name, type, name, tbl_name, sql, rowid AS ordinal FROM main.sqlite_schema
		WHERE type IN ('view','trigger') AND sql IS NOT NULL AND name NOT IN (?,?,?)
		UNION ALL
		SELECT 'temp', type, name, tbl_name, sql, rowid FROM temp.sqlite_schema
		WHERE type='trigger' AND sql IS NOT NULL
	) ORDER BY type='trigger', schema_name, ordinal`,
		w.triggers[0], w.triggers[1], w.triggers[2])
	if err != nil {
		return err
	}
	var dependents []schemaObject
	// SQLite drops a view's INSTEAD OF triggers along with the view.
	// The query lists views first, so we can save even triggers whose
	// bodies never name the swapped table and restore them after the view.
	views := make(map[string]bool)
	lower := strings.ToLower(w.table)
	for rows.Next() {
		var o schemaObject
		var on string
		if err := rows.Scan(&o.schema, &o.kind, &o.name, &on, &o.sql); err != nil {
			rows.Close()
			return err
		}
		if strings.EqualFold(on, w.table) || views[strings.ToLower(on)] || mentionsIdentifier(strings.ToLower(o.sql), lower) {
			dependents = append(dependents, o)
			if o.kind == "view" {
				views[strings.ToLower(o.name)] = true
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var seq sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT seq FROM main.sqlite_sequence WHERE name=?`, w.table).Scan(&seq); err != nil &&
		!errors.Is(err, sql.ErrNoRows) && !strings.Contains(err.Error(), "no such table") {
		return err
	}
	restore, err := legacyAlterTable(ctx, tx)
	if err != nil {
		return err
	}
	defer func() {
		if rerr := restore(); err == nil {
			err = rerr
		}
	}()
	statements := make([]string, 0, 8+len(dependents))
	for _, trigger := range w.triggers {
		statements = append(statements, `DROP TRIGGER IF EXISTS main.`+quoteIdent(trigger))
	}
	for _, o := range dependents {
		statements = append(statements, `DROP `+strings.ToUpper(o.kind)+` IF EXISTS `+o.schema+`.`+quoteIdent(o.name))
	}
	statements = append(statements,
		`ALTER TABLE `+quoteIdent(w.table)+` RENAME TO `+quoteIdent(w.retired),
		`ALTER TABLE `+quoteIdent(w.swap)+` RENAME TO `+quoteIdent(w.table))
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("%.80s: %w", statement, err)
		}
	}
	if err := w.renameIndexes(ctx, tx, plan); err != nil {
		return err
	}
	for _, o := range dependents {
		ddl := o.sql
		if o.schema == "temp" {
			// SQLite stores TEMP trigger definitions with a CREATE TRIGGER prefix.
			ddl = reSQLiteCreate.ReplaceAllString(ddl, "CREATE TEMP TRIGGER")
		}
		if _, err := tx.ExecContext(ctx, ddl); err != nil {
			return fmt.Errorf("put back %s %s: %w", o.kind, o.name, err)
		}
	}
	if seq.Valid {
		if _, err := tx.ExecContext(ctx, `UPDATE main.sqlite_sequence SET seq=max(seq,?) WHERE name=?`, seq.Int64, w.table); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE `+quoteIdent(w.state)); err != nil {
		return err
	}
	return w.installSwapStats(ctx, tx, plan, stats)
}

// renameIndexes gives the retired table's indexes names of their own, and
// the copy's indexes and definition the names and the text an offline
// upgrade gives them. SQLite has no statement that renames an index, so
// this edits sqlite_schema (writable_schema): only names and the text that
// carries them change, never what a page holds, and the renames in the same
// transaction make every connection read the schema again.
func (w tableSwap) renameIndexes(ctx context.Context, tx *sql.Tx, plan swapPlan) (err error) {
	var edits []SQLiteIndexRename
	for _, k := range plan.Kept {
		// The table's index, on the retired table now, first: its name is
		// the copy's next.
		var current string
		if err := tx.QueryRowContext(ctx, `SELECT sql FROM main.sqlite_schema WHERE type='index' AND name=?`, k.Name).Scan(&current); err != nil {
			return fmt.Errorf("index %s: %w", k.Name, err)
		}
		retiredName := k.Name + retiredIndexSuffix
		retiredSQL, err := renameIndexSQL(current, retiredName, "")
		if err != nil {
			return err
		}
		edits = append(edits, SQLiteIndexRename{From: k.Name, To: retiredName, SQL: retiredSQL}, SQLiteIndexRename{From: k.Temp, To: k.Name, SQL: k.SQL})
	}
	for _, b := range plan.Built {
		edits = append(edits, SQLiteIndexRename{From: b.Name, To: b.Name, SQL: b.SQL})
	}
	return editSQLiteSchema(ctx, tx, edits, func() error {
		_, err := tx.ExecContext(ctx, `UPDATE main.sqlite_schema SET sql=? WHERE type='table' AND name=?`, plan.Create, w.table)
		return err
	})
}

// SQLiteIndexRename gives the index From the name To and the statement SQL,
// which must say of the index what is true: only names may differ.
type SQLiteIndexRename struct{ From, To, SQL string }

// RenameSQLiteIndexes renames indexes, in order. SQLite has no statement for
// it (tableSwap.renameIndexes). Every connection reads the schema again.
func RenameSQLiteIndexes(ctx context.Context, tx *sql.Tx, renames []SQLiteIndexRename) error {
	if len(renames) == 0 {
		return nil
	}
	return editSQLiteSchema(ctx, tx, renames, func() error { return nil })
}

func editSQLiteSchema(ctx context.Context, tx *sql.Tx, renames []SQLiteIndexRename, then func() error) (err error) {
	var version int64
	if err := tx.QueryRowContext(ctx, `PRAGMA main.schema_version`).Scan(&version); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `PRAGMA writable_schema=ON`); err != nil {
		return err
	}
	defer func() {
		if _, rerr := tx.ExecContext(context.WithoutCancel(ctx), `PRAGMA writable_schema=RESET`); err == nil {
			err = rerr
		}
	}()
	for _, r := range renames {
		res, err := tx.ExecContext(ctx, `UPDATE main.sqlite_schema SET name=?, sql=? WHERE type='index' AND name=?`, r.To, r.SQL, r.From)
		if err != nil {
			return fmt.Errorf("rename index %s: %w", r.From, err)
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			if err == nil {
				err = fmt.Errorf("index %s is not in the schema", r.From)
			}
			return err
		}
	}
	if err := then(); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA main.schema_version=%d`, version+1))
	return err
}

// copyStats is what ANALYZE recorded for the copy.
func (w tableSwap) copyStats(ctx context.Context, tx *sql.Tx) (statRows, error) {
	var out statRows
	var has1, has4 int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FILTER (WHERE name='sqlite_stat1'), COUNT(*) FILTER (WHERE name='sqlite_stat4') FROM main.sqlite_schema WHERE name IN ('sqlite_stat1','sqlite_stat4')`).Scan(&has1, &has4); err != nil || has1 == 0 {
		return out, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT idx, stat FROM sqlite_stat1 WHERE tbl=?`, w.swap)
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
	if err := rows.Err(); err != nil || has4 == 0 {
		return out, err
	}
	rows, err = tx.QueryContext(ctx, `SELECT idx, neq, nlt, ndlt, sample FROM sqlite_stat4 WHERE tbl=?`, w.swap)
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

// installSwapStats files the copy's statistics under the table's name and
// the names its indexes have now, drops the retired table's, and reloads
// them on this connection; the others load them with the schema change.
func (w tableSwap) installSwapStats(ctx context.Context, tx *sql.Tx, plan swapPlan, stats statRows) error {
	if len(stats.stat1) == 0 {
		return nil
	}
	final := map[string]string{}
	for _, k := range plan.Kept {
		final[k.Temp] = k.Name
	}
	rename := func(idx any) any {
		name, ok := idx.(string)
		if !ok {
			return idx
		}
		if to, ok := final[name]; ok {
			return to
		}
		if rest, ok := strings.CutPrefix(name, "sqlite_autoindex_"+w.swap+"_"); ok {
			return "sqlite_autoindex_" + w.table + "_" + rest
		}
		if name == w.swap {
			return w.table
		}
		return name
	}
	tables := []any{w.table, w.swap, w.retired}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sqlite_stat1 WHERE tbl IN (?,?,?)`, tables...); err != nil {
		return err
	}
	for _, r := range stats.stat1 {
		if _, err := tx.ExecContext(ctx, `INSERT INTO sqlite_stat1(tbl, idx, stat) VALUES(?,?,?)`, w.table, rename(r[0]), r[1]); err != nil {
			return err
		}
	}
	if len(stats.stat4) != 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM sqlite_stat4 WHERE tbl IN (?,?,?)`, tables...); err != nil {
			return err
		}
		for _, r := range stats.stat4 {
			if _, err := tx.ExecContext(ctx, `INSERT INTO sqlite_stat4(tbl, idx, neq, nlt, ndlt, sample) VALUES(?,?,?,?,?,?)`, w.table, rename(r[0]), r[1], r[2], r[3], r[4]); err != nil {
				return err
			}
		}
	}
	_, err := tx.ExecContext(ctx, `ANALYZE sqlite_schema`)
	return err
}

// abandon gives up a copy that no longer matches its table: the triggers
// and the state go in one turn, and the copy is retired a batch at a time
// like a swapped-out table.
func (w tableSwap) abandon(ctx context.Context, db *sql.DB, why string) error {
	restarts := 0
	if st, _ := ctx.Value(swapStatsKey{}).(*TableSwapStats); st != nil {
		swapStatsMu.Lock()
		st.Restarts++
		restarts = st.Restarts
		swapStatsMu.Unlock()
	}
	storeLog().Warn("store: giving up the rebuild of a table; a new one begins", "table", w.table, "reason", why, "restarts", restarts)
	_, err := runOnlineStep(ctx, db, func(ctx context.Context, tx *sql.Tx) (bool, error) {
		return true, w.dropCopy(ctx, tx, true)
	})
	if err == nil {
		resetSwapCopyProgress(ctx)
		submitOnlineTurn(db, swapLeftovers+" "+w.table, w.retireUnit)
	}
	return err
}

// dropCopy removes the copy's triggers and state in tx. retire renames the
// copy to the retired table, for retireBatch to empty; otherwise it is
// dropped whole (offline, where nothing waits).
func (w tableSwap) dropCopy(ctx context.Context, tx *sql.Tx, retire bool) error {
	for _, trigger := range w.triggers {
		if _, err := tx.ExecContext(ctx, `DROP TRIGGER IF EXISTS `+quoteIdent(trigger)); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS `+quoteIdent(w.state)); err != nil {
		return err
	}
	copying, err := sqliteTableExists(ctx, tx, w.swap)
	if err != nil || !copying {
		return err
	}
	retired, err := sqliteTableExists(ctx, tx, w.retired)
	if err != nil {
		return err
	}
	if !retire || retired {
		_, err := tx.ExecContext(ctx, `DROP TABLE `+quoteIdent(w.swap))
		return err
	}
	if err := freeIndexNames(ctx, tx, w.swap); err != nil {
		return err
	}
	restore, err := legacyAlterTable(ctx, tx)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `ALTER TABLE `+quoteIdent(w.swap)+` RENAME TO `+quoteIdent(w.retired))
	if rerr := restore(); err == nil {
		err = rerr
	}
	return err
}

// legacyAlterTable makes the renames of tx's connection rename the table
// alone, and returns what puts the setting back. A swap drops and puts back
// every trigger and view that names the table itself, so SQLite has nothing
// of the rest of the schema to rewrite. Without it SQLite parses every
// trigger and view of the schema for each rename and fails on any that names
// a table not there yet (an older release's schema has such triggers).
func legacyAlterTable(ctx context.Context, tx *sql.Tx) (restore func() error, err error) {
	var legacy int
	if err := tx.QueryRowContext(ctx, `PRAGMA legacy_alter_table`).Scan(&legacy); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `PRAGMA legacy_alter_table=ON`); err != nil {
		return nil, err
	}
	return func() error {
		_, err := tx.ExecContext(context.WithoutCancel(ctx), fmt.Sprintf(`PRAGMA legacy_alter_table=%d`, legacy))
		return err
	}, nil
}

// freeIndexNames gives every index of a table on its way out a name that no
// other wants. The indexes a copy adds have their final names, and a migration
// takes the name for the index. Nothing is read or built for it.
func freeIndexNames(ctx context.Context, tx *sql.Tx, table string) error {
	indexes, err := ownIndexes(ctx, tx, table)
	if err != nil {
		return err
	}
	var renames []SQLiteIndexRename
	for _, index := range indexes {
		if strings.HasSuffix(index.name, swapIndexSuffix) || strings.HasSuffix(index.name, retiredIndexSuffix) {
			continue
		}
		name := index.name + swapIndexSuffix
		statement, err := renameIndexSQL(index.sql, name, "")
		if err != nil {
			return err
		}
		renames = append(renames, SQLiteIndexRename{From: index.name, To: name, SQL: statement})
	}
	return RenameSQLiteIndexes(ctx, tx, renames)
}

// settleTableSwaps gives up every swap that a release before this one left,
// whatever it had come to, before the first migration of this one: no migration
// finds an index on a table that is going away. A copy this release began
// before a restart is left for swapTurn to go on with. What is left of each is a
// retired table, which online work drops (resumeSwaps).
func settleTableSwaps(ctx context.Context, db *sql.DB) error {
	tables, err := swapTables(ctx, db)
	if err != nil || len(tables) == 0 {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, table := range tables {
		w := newTableSwap(table)
		// No migration of this program is new to a copy it began itself.
		if plan, _, _, err := w.load(ctx, tx); err != nil {
			return err
		} else if plan.resumable() {
			continue
		}
		if err := w.dropCopy(ctx, tx, true); err != nil {
			return fmt.Errorf("give up the rebuild of %s: %w", table, err)
		}
		if err := freeIndexNames(ctx, tx, w.retired); err != nil {
			return fmt.Errorf("give up the rebuild of %s: %w", table, err)
		}
	}
	return tx.Commit()
}

// retireUnit is the unit of online work that empties and drops the retired
// table after a swap.
func (w tableSwap) retireUnit(ctx context.Context, db *sql.DB) (bool, error) {
	exists, err := sqliteTableExists(ctx, db, w.retired)
	if err != nil || !exists {
		return true, err
	}
	if g := gateOfDB(ctx, db); g != nil {
		ctx = context.WithValue(withChunkPace(ctx, g.swapPace(w.table)), swapStatsKey{}, g.swapStats(w.table))
	}
	return retireBatch(ctx, db, w.retired)
}

// retireBatch takes the next turn toward dropping a table being retired, which
// has no triggers, and reports whether it is gone.
func retireBatch(ctx context.Context, db *sql.DB, table string) (bool, error) {
	return DropSQLiteTablesTurn(ctx, db, table)
}

// swapTables lists the tables a swap is under way for or has retired a
// copy of.
func swapTables(ctx context.Context, q queryer) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT name FROM main.sqlite_schema WHERE type='table' AND (name LIKE '%\_swap\_state' ESCAPE '\' OR name LIKE '%\_swap\_retired' ESCAPE '\') ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := map[string]bool{}
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		table := strings.TrimSuffix(strings.TrimSuffix(name, "_swap_state"), "_swap_retired")
		if !seen[table] {
			seen[table] = true
			out = append(out, table)
		}
	}
	return out, rows.Err()
}

const swapLeftovers = "table swap"

// UpgradeCopiesPending reports copies and retired tables that still own
// pages. It reads the schema only, including copies left by an earlier run.
func UpgradeCopiesPending(ctx context.Context, db *sql.DB) (bool, error) {
	tables, err := swapTables(ctx, db)
	return len(tables) != 0, err
}

func init() {
	RegisterOnlineSource(swapLeftovers, resumeSwaps)
}

// resumeSwaps queues every swap a previous run left unfinished. A swap is
// always finished, whether or not what asked for it still runs: until then
// its triggers write every change to the table twice.
func resumeSwaps(ctx context.Context, db *sql.DB) error {
	if DialectOf(db) != SQLite {
		return nil
	}
	tables, err := swapTables(ctx, db)
	if err != nil {
		return err
	}
	gate := gateOfDB(ctx, db)
	for _, table := range tables {
		w := newTableSwap(table)
		submitOnlineTurn(db, swapLeftovers+" "+table, func(ctx context.Context, db *sql.DB) (bool, error) {
			if gate == nil {
				return true, nil
			}
			done, err := gate.swapTurn(ctx, db, w.table, nil)
			if err != nil || !done {
				return false, err
			}
			return w.retireUnit(ctx, db)
		})
	}
	return nil
}

// swapWants is what a swap of table that begins now builds and leaves out:
// the requested index first, then every index the upgrade is ready to build
// on the table (the steps that can run now and the index sets submitted to
// it), and the indexes those steps drop from it. An index whose name is
// taken is left out.
func (g *writeGate) swapWants(ctx context.Context, db *sql.DB, table string, requested SQLiteIndex) ([]SQLiteIndex, []string, error) {
	creates := []SQLiteIndex{requested}
	seen := map[string]bool{strings.ToLower(requested.Name): true}
	var dropNames []string
	add := func(index SQLiteIndex) {
		key := strings.ToLower(index.Name)
		if seen[key] {
			return
		}
		on, _, err := indexBuildTarget(index.DDL)
		if err != nil || !strings.EqualFold(on, table) || uniqueIndexDDL(index.DDL) {
			return
		}
		seen[key] = true
		creates = append(creates, index)
	}
	if p := g.online.Load(); p != nil {
		p.mu.Lock()
		for _, s := range p.steps {
			if !s.runnable() {
				continue
			}
			if s.want != nil {
				add(*s.want)
			}
			for _, op := range s.ops {
				if op.drop {
					dropNames = append(dropNames, op.name)
				} else {
					add(SQLiteIndex{Name: op.name, DDL: op.sql})
				}
			}
		}
		p.mu.Unlock()
	}
	for _, set := range g.deferredSets() {
		if set.ready != nil && !set.ready(ctx) {
			continue
		}
		m, ok := deferredIndexMigration(set.component)
		if !ok {
			continue
		}
		var legacy bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE component=? AND version=1)`, m.component).Scan(&legacy); err != nil {
			return nil, nil, err
		}
		if legacy {
			continue
		}
		for _, index := range m.sqliteIndexes {
			add(index)
		}
	}
	own, err := ownIndexes(ctx, db, table)
	if err != nil {
		return nil, nil, err
	}
	for _, index := range own {
		if IndexRetired(SQLite, index.name) && !slices.Contains(dropNames, index.name) {
			dropNames = append(dropNames, index.name)
		}
	}
	// Only names nothing holds yet are built, and only indexes of this
	// table are dropped.
	kept := creates[:1]
	for _, c := range creates[1:] {
		exists, err := sqliteIndexExists(ctx, db, c.Name)
		if err != nil {
			return nil, nil, err
		}
		if !exists {
			kept = append(kept, c)
		}
	}
	var drops []string
	for _, name := range dropNames {
		var on string
		err := db.QueryRowContext(ctx, `SELECT tbl_name FROM main.sqlite_schema WHERE type='index' AND name=?`, name).Scan(&on)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		if strings.EqualFold(on, table) {
			drops = append(drops, name)
		}
	}
	return kept, drops, nil
}

// deferredSet is an index set SubmitDeferredIndexes queued, and when it may
// be built.
type deferredSet struct {
	component string
	ready     func(context.Context) bool
}

type swapRegistry struct {
	mu   sync.Mutex
	sets map[string]deferredSet
	// warned names the tables a warning said are built in place, and
	// refused why each table that cannot be swapped is not.
	warned  map[string]bool
	refused map[string]string
	// paces paces each table's copy and retire turns; stats counts them.
	paces map[string]*chunkPace
	stats map[string]*TableSwapStats
	// everyTable swaps tables of any size (SwapEveryTable).
	everyTable atomic.Bool
	// holds is how many nanoseconds per row the last index build on each
	// table held the writer (noteIndexHold).
	holds map[string]float64
	// indexStats are the statistics taken ahead for indexes still to be
	// built, by name in lower case; nil for one that has to take its own.
	indexStats map[string]*statRows
	// kept is what of them is on disk; keptRead that it was looked for.
	kept     keptIndexStats
	keptRead bool
	// putOff is when a build first waited for viewers (putOffForViewers), and
	// putOffIndex and putOffSeen which one did last, and when.
	putOff, putOffSeen time.Time
	putOffIndex        string
	// built are the indexes this process built one by one.
	built map[string]bool
	// progress is when a swap last took a turn.
	progress time.Time
}

func (g *writeGate) noteDeferredSet(component string, ready func(context.Context) bool) {
	g.swaps.mu.Lock()
	defer g.swaps.mu.Unlock()
	if g.swaps.sets == nil {
		g.swaps.sets = map[string]deferredSet{}
	}
	g.swaps.sets[component] = deferredSet{component: component, ready: ready}
}

func (g *writeGate) deferredSets() []deferredSet {
	g.swaps.mu.Lock()
	defer g.swaps.mu.Unlock()
	out := make([]deferredSet, 0, len(g.swaps.sets))
	for _, s := range g.swaps.sets {
		out = append(out, s)
	}
	slices.SortFunc(out, func(a, b deferredSet) int { return strings.Compare(a.component, b.component) })
	return out
}

func (g *writeGate) noteSwapProgress() {
	g.swaps.mu.Lock()
	g.swaps.progress = time.Now()
	g.swaps.mu.Unlock()
}

// warnInPlace logs, once per table, why its indexes are built in place.
func (g *writeGate) warnInPlace(table, why string) {
	g.swaps.mu.Lock()
	if g.swaps.warned == nil {
		g.swaps.warned = map[string]bool{}
	}
	first := !g.swaps.warned[table]
	g.swaps.warned[table] = true
	g.swaps.mu.Unlock()
	if first {
		storeLog().Warn("store: building indexes in place; writers wait behind each build", "table", table, "reason", why)
	}
}

// swapRefusal says why table's indexes are built in place, "" when the
// table is rebuilt beside itself. A table refused stays refused for the
// life of the process; one that can be swapped is looked at again before
// each swap begins, its free space included.
func (g *writeGate) swapRefusal(ctx context.Context, db *sql.DB, table string) (string, error) {
	g.swaps.mu.Lock()
	why, refused := g.swaps.refused[table]
	g.swaps.mu.Unlock()
	if refused {
		return why, nil
	}
	why, err := swapEligible(ctx, db, table)
	if err != nil {
		return "", err
	}
	if why == "" {
		room, need, err := swapRoom(ctx, db, table)
		if err != nil {
			return "", err
		}
		if !room {
			why = fmt.Sprintf("the disk has less than the %d MB free that a copy of it needs", need>>20)
		}
	}
	if why != "" {
		g.swaps.mu.Lock()
		if g.swaps.refused == nil {
			g.swaps.refused = map[string]string{}
		}
		g.swaps.refused[table] = why
		g.swaps.mu.Unlock()
	}
	return why, nil
}

// TableSwapStats is what the swaps of one table did since the database
// opened: turns that copied or retired rows, the most rows one of them
// moved against the most its pace allowed, and the longest one held on.
type TableSwapStats struct {
	Table    string
	Turns    int
	MaxRows  int64
	MaxLimit int
	MaxHold  time.Duration
	// Over counts the turns that moved more rows than their pace allowed.
	Over int
	// Restarts counts the copies given up because the table changed under
	// them (SwapRestartsProblem).
	Restarts     int
	copyProgress upgradeRowProgress
}

// SwapRestartsProblem is how many times a table's swap may start over before
// the server reports a problem: something keeps changing the table's
// definition or indexes, and the upgrade cannot finish until it stops.
const SwapRestartsProblem = 3

type swapStatsKey struct{}

func (g *writeGate) swapPace(table string) *chunkPace {
	g.swaps.mu.Lock()
	defer g.swaps.mu.Unlock()
	if g.swaps.paces == nil {
		g.swaps.paces = map[string]*chunkPace{}
	}
	p := g.swaps.paces[table]
	if p == nil {
		p = &chunkPace{}
		g.swaps.paces[table] = p
	}
	return p
}

func (g *writeGate) swapStats(table string) *TableSwapStats {
	g.swaps.mu.Lock()
	defer g.swaps.mu.Unlock()
	if g.swaps.stats == nil {
		g.swaps.stats = map[string]*TableSwapStats{}
	}
	st := g.swaps.stats[table]
	if st == nil {
		st = &TableSwapStats{Table: table}
		g.swaps.stats[table] = st
	}
	return st
}

var swapStatsMu sync.Mutex

func resetSwapCopyProgress(ctx context.Context) {
	if stats, _ := ctx.Value(swapStatsKey{}).(*TableSwapStats); stats != nil {
		swapStatsMu.Lock()
		stats.copyProgress = upgradeRowProgress{}
		swapStatsMu.Unlock()
	}
}

func (g *writeGate) swapCopyProgress(table string) *UpgradeStepProgress {
	g.swaps.mu.Lock()
	stats := g.swaps.stats[table]
	g.swaps.mu.Unlock()
	if stats == nil {
		return nil
	}
	swapStatsMu.Lock()
	defer swapStatsMu.Unlock()
	return stats.copyProgress.view(time.Now())
}

// swapTurnHeld paces the next copy or retire turn by how long this one held
// on, and counts it.
func swapTurnHeld(ctx context.Context, began time.Time) {
	held := time.Since(began)
	if pace, _ := ctx.Value(chunkPaceKey{}).(*chunkPace); pace != nil {
		pace.observe(held)
	}
	if st, _ := ctx.Value(swapStatsKey{}).(*TableSwapStats); st != nil {
		swapStatsMu.Lock()
		st.Turns++
		st.MaxHold = max(st.MaxHold, held)
		swapStatsMu.Unlock()
	}
}

// swapTurnRows records the rows one copy turn moved and its pace's limit.
func swapTurnRows(ctx context.Context, rows int64, limit int) {
	if st, _ := ctx.Value(swapStatsKey{}).(*TableSwapStats); st != nil {
		swapStatsMu.Lock()
		st.MaxRows = max(st.MaxRows, rows)
		st.MaxLimit = max(st.MaxLimit, limit)
		if rows > int64(limit) {
			st.Over++
		}
		swapStatsMu.Unlock()
	}
}

// OnlineTableSwaps lists what the table swaps of db's online work did since
// the database opened, by table.
func OnlineTableSwaps(ctx context.Context, db *sql.DB) []TableSwapStats {
	g := gateOfDB(ctx, db)
	if g == nil {
		return nil
	}
	g.swaps.mu.Lock()
	defer g.swaps.mu.Unlock()
	swapStatsMu.Lock()
	defer swapStatsMu.Unlock()
	out := make([]TableSwapStats, 0, len(g.swaps.stats))
	for _, st := range g.swaps.stats {
		out = append(out, *st)
	}
	slices.SortFunc(out, func(a, b TableSwapStats) int { return strings.Compare(a.Table, b.Table) })
	return out
}

// createdIndexNames lists the indexes m's SQLite script creates.
func createdIndexNames(m migration) []string {
	var out []string
	for _, statement := range sqlStatements(m.sqlFor(SQLite)) {
		if match := onlineCreateIndex.FindStringSubmatch(statement); match != nil {
			out = append(out, match[2])
		}
	}
	return out
}

// dropSwapsHolding removes, in tx, every unfinished swap whose copy or
// retired table holds one of names: an offline upgrade then creates the
// index as written. A swap that holds none of them is left to finish.
func dropSwapsHolding(ctx context.Context, tx *sql.Tx, names []string) error {
	for _, name := range names {
		var on string
		err := tx.QueryRowContext(ctx, `SELECT tbl_name FROM main.sqlite_schema WHERE type='index' AND name=?`, name).Scan(&on)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		var table string
		switch {
		case strings.HasSuffix(on, "_swap_retired"):
			table = strings.TrimSuffix(on, "_swap_retired")
		case strings.HasSuffix(on, "_swap"):
			table = strings.TrimSuffix(on, "_swap")
		default:
			continue
		}
		w := newTableSwap(table)
		if err := w.dropCopy(ctx, tx, false); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS `+quoteIdent(w.retired)); err != nil {
			return err
		}
	}
	return nil
}

// TableSwapRefusal is a table an online upgrade gives its new indexes in
// place rather than by a swap, and why (swapEligible).
type TableSwapRefusal struct {
	Table, Reason string
	Rows          int64
}

// TableSwapRefusals lists every table of db that an online upgrade would
// index in place, with its rows: reports use it to size what such a build
// would hold.
func TableSwapRefusals(ctx context.Context, db *sql.DB) ([]TableSwapRefusal, error) {
	tables, err := sqliteStrings(ctx, db, `SELECT name FROM pragma_table_list WHERE schema='main' AND type='table'
		AND name NOT LIKE 'sqlite\_%' ESCAPE '\' ORDER BY name`)
	if err != nil {
		return nil, err
	}
	var out []TableSwapRefusal
	for _, table := range tables {
		if IsTableSwapObject(table) {
			continue
		}
		why, err := swapEligible(ctx, db, table)
		if err != nil {
			return nil, err
		}
		if why == "" {
			continue
		}
		r := TableSwapRefusal{Table: table, Reason: why}
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+quoteIdent(table)).Scan(&r.Rows); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

func sqliteStrings(ctx context.Context, q queryer, query string, args ...any) ([]string, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

var uniqueIndexStatement = regexp.MustCompile(`(?is)^\s*CREATE\s+UNIQUE\s+INDEX\b`)

// uniqueIndexDDL reports whether ddl creates a unique index. A swap never
// builds one: its copy takes the table's rows with INSERT OR REPLACE, which
// would drop a duplicate the index refuses where a build in place fails and
// says so.
func uniqueIndexDDL(ddl string) bool {
	return uniqueIndexStatement.MatchString(ddl)
}
