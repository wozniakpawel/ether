package catalog

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"modernc.org/sqlite"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const storedLexiconComponent = "catalog_stored_search_lexicon"

// storedLexiconBatch is how many titles one online batch indexes: few
// enough that the writer is held for tens of milliseconds.
const storedLexiconBatch = 256

// storedLexiconBulkBatch is the batch of a fill that holds the writer from
// its first title to its last anyway: a restore and a bulk loader.
//
// The postings are stored in gram order and a fill walks the titles in key
// order, so each batch inserts its postings (sorted, storedPostingsChanges)
// across the whole of every gram-ordered index. A 256-title batch has about
// 5,000 postings, far fewer than a large library's index has leaf pages, so
// nearly every posting rewrote a page of its own: indexing 540,000 titles
// wrote 35.7 GiB of WAL in 2,110 batches to build 2.9 GiB of rows and
// indexes. A batch with more postings than the index has pages writes each
// page once per batch instead: 3.0 GiB of WAL in 9 batches, in under a third
// of the time. The price is sorting a batch's postings in memory, about
// 2.4 KB a title (160 MiB for a full batch).
//
// What bounds that memory is the batch, not the library: the sort holds
// one batch's postings and is freed before the next batch starts, so a
// 3.5M-title restore peaks at one batch, about 54 times over. With
// temp_store(MEMORY) a sort that outgrows the page cache spills to memory,
// not disk, so the peak is the whole batch. Its size follows the titles'
// names: the 2.4 KB is the synthetic fixture's, and a batch of titles with
// many alternate names costs proportionally more. Only a restore and the
// bulk loader use it; the online backfill and PostgreSQL keep
// storedLexiconBatch.
const storedLexiconBulkBatch = 1 << 16

const (
	storedLexemeTable        = "catalog_search_lexemes"
	storedLexiconProgress    = "catalog_search_lexicon_progress"
	storedLexiconPending     = "catalog_search_pending"
	storedLexiconProgressSet = `INSERT INTO catalog_search_lexicon_progress(id,last_key,pending) VALUES(1,?,?)
		ON CONFLICT(id) DO UPDATE SET last_key=excluded.last_key,pending=excluded.pending`
	storedLexiconProgressSeed = `INSERT INTO catalog_search_lexicon_progress(id,last_key,pending) VALUES(1,0,1) ON CONFLICT(id) DO NOTHING;`
)

const sqliteLexiconPendingSchema = `
CREATE TABLE IF NOT EXISTS catalog_search_pending (
	kind TEXT NOT NULL,
	key INTEGER NOT NULL,
	PRIMARY KEY(kind,key)
) WITHOUT ROWID;
`

const storedLexiconSchema = `
CREATE TABLE IF NOT EXISTS catalog_search_lexemes (
	id INTEGER PRIMARY KEY,
	key BIGINT NOT NULL,
	field INTEGER NOT NULL,
	name TEXT NOT NULL,
	words TEXT NOT NULL,
	UNIQUE(key,field,name)
);
CREATE TABLE IF NOT EXISTS catalog_search_lexicon_progress (
	id INTEGER PRIMARY KEY CHECK (id=1),
	last_key BIGINT NOT NULL,
	pending INTEGER NOT NULL
);
` + storedLexiconProgressSeed

// PostgreSQL also has catalog_lexeme_key_fields (postgresLexiconFinishIndexes);
// SQLite reads the few names of a title by its unique (key,field,name).
const storedLexiconCovering = `
CREATE INDEX IF NOT EXISTS catalog_lexeme_key_words ON catalog_search_lexemes(key,field,words);
`

// The lexicon's SQLite indexes as single statements, for a migration chunk
// to ask for by name.
var (
	sqliteStoredSearchIndexes = sqliteIndexStatements(storedLexiconCovering)
)

// sqliteIndexStatements splits a script of CREATE INDEX IF NOT EXISTS
// statements.
func sqliteIndexStatements(script string) []store.SQLiteIndex {
	var out []store.SQLiteIndex
	for _, statement := range strings.Split(script, ";") {
		fields := strings.Fields(statement)
		if len(fields) < 7 {
			continue
		}
		out = append(out, store.SQLiteIndex{Name: fields[5], DDL: strings.TrimSpace(statement)})
	}
	return out
}

// StoredSearchReady reports whether the stored search index answers for the
// whole catalogue. An upgrade fills it after the server listens. Until the
// fill and the rest of that upgrade are complete, a search is answered the
// way the previous release answered it, from the title index and the
// full-text tables that are still maintained. That search scores a bounded
// number of candidates (searchMaxCandidates) and counts the window it read,
// so its total is never marked exact; only the stored index counts every
// match. The stored index then takes over in one step, and yes is remembered.
func (c *Catalog) StoredSearchReady(ctx context.Context) (bool, error) {
	if c.storedSearchReady.Load() {
		return true, nil
	}
	// The searches of one response check at the same time on a fresh
	// server; the first read decides for those waiting behind it.
	c.storedSearchCheck.Lock()
	defer c.storedSearchCheck.Unlock()
	if c.storedSearchReady.Load() {
		return true, nil
	}
	const query = "SELECT pending FROM catalog_search_lexicon_progress WHERE id=1"
	reader := c.metadataReader(ctx)
	var pending int
	if err := reader.QueryRowContext(ctx, query).Scan(&pending); err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if err := reader.QueryRowContext(ctx, query).Scan(&pending); err != nil {
			return false, fmt.Errorf("check stored search readiness: %w", err)
		}
	}
	// The stored paths also read indexes and repaired rows that the same
	// upgrade supplies, so they wait for all of it.
	if pending != 0 || store.OnlineUpgrade(ctx, c.db).Pending() {
		return false, nil
	}
	c.storedSearchReady.Store(true)
	return true, nil
}

var storedLexiconProjectionTables = []string{
	"catalog_search_postings",
	"catalog_search_frequency",
	"catalog_search_spellings",
	"catalog_search_franchise_members",
}

const clearStoredLexiconProjections = `DELETE FROM catalog_search_postings;
	DELETE FROM catalog_search_spellings;
	DELETE FROM catalog_search_franchise_members;
	DELETE FROM catalog_search_frequency;`

// Franchise rows are themselves rebuilt on restore. If that chooses a
// different name, don't keep a lexeme for the discarded name.
const pruneRestoredFranchiseLexemes = `DELETE FROM catalog_search_lexemes AS n WHERE n.field=5 AND NOT EXISTS (
	SELECT 1 FROM catalog_franchises f WHERE f.collection_id=n.key AND f.member_count>=2 AND f.name=n.name
);`

func init() {
	sqlite.MustRegisterDeterministicScalarFunction("ether_lexeme_words", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		name, _ := args[0].(string)
		return strings.Join(searchWords(name), " "), nil
	})
	store.RegisterAfter(storedLexiconComponent, "catalog", "search_unicode")
	c := &Catalog{} // SQLite callbacks run on a transaction without a live catalog.
	// The dialect callbacks install the schema and seed the checkpoint. Register
	// the seed SQL as well so logical restore knows to replace the singleton.
	store.Register(storedLexiconComponent, 1, storedLexiconProgressSeed)
	store.RegisterSQLiteChunks(storedLexiconComponent, 1, c.installSQLiteStoredLexiconChunk)
	store.RegisterSQLiteFill(storedLexiconComponent, 1, c.beginStoredFill)
	store.RegisterPostgresApply(storedLexiconComponent, 1, installPostgresStoredLexicon)
	store.Register(storedLexiconComponent, 2, "")
	store.RegisterSQLiteApply(storedLexiconComponent, 2, ensureSQLiteStoredLexiconSchema)
	store.RegisterSQLiteRepair(storedLexiconComponent, 2,
		sqliteSearchPendingAny, repairSQLiteStoredLexiconBatch)
	// Version 3 replaces PostgreSQL's per-row frequency trigger with
	// statement deltas folded once at commit. SQLite keeps its triggers.
	store.Register(storedLexiconComponent, 3, "")
	store.RegisterPostgresApply(storedLexiconComponent, 3, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, postgresStoredPostingFunctions())
		return err
	})
	// Version 4 stops PostgreSQL compiling the two lexeme functions with JIT
	// on every call (postgresLexemeFunctionNoJIT).
	store.Register(storedLexiconComponent, 4, "")
	store.RegisterPostgresApply(storedLexiconComponent, 4, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, postgresLexemeFunctionsNoJIT)
		return err
	})
	// Version 5 (#1729) folds the deltas after the writer commits, in a
	// transaction of its own (foldSearchFrequency). Folding at commit
	// updated shared counter rows inside every writer, so a REPEATABLE READ
	// sync chunk failed with 40001 at COMMIT whenever another writer had
	// folded the same grams first. Readers add the committed deltas
	// (searchFrequencyFrom).
	store.Register(storedLexiconComponent, 5, "SELECT 1;")
	store.RegisterDialect(storedLexiconComponent, 5, store.Postgres, postgresSearchFrequencyFoldSQL)
	store.RegisterAfterVersion(storedLexiconComponent, 5, "catalog_browse_invalidation", 3)
	// Committed deltas wait for the fold. Restores rebuild the frequency
	// table from the postings and clear them; they are never replayed.
	store.RegisterLocalTable("catalog_search_frequency_delta")
	store.RegisterRestore("catalog_search_frequency_delta", func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return nil, nil
	}, "catalog_search_frequency_delta")
	// An older dump may still carry the commit marker table.
	store.RegisterLocalTable("catalog_search_frequency_fold")
	// Lexeme IDs order names within a field, including which alternate names
	// make the search name limit. Carry those IDs and their backfill checkpoint.
	// The queue and the projections built from the lexemes are local to the DB.
	store.RegisterLocalTable(storedLexiconPending)
	for _, table := range storedLexiconProjectionTables {
		store.RegisterLocalTable(table)
	}
	store.RegisterRestore(storedLexiconComponent, func(ctx context.Context, _ *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		if store.RestoreDialect(ctx) == store.Postgres {
			return rebuildPostgresStoredLexiconRestore, nil
		}
		return c.rebuildSQLiteStoredLexiconRestore, nil
	}, append([]string{storedLexemeTable, storedLexiconProgress, storedLexiconPending}, storedLexiconProjectionTables...)...)
}

func restoredStoredLexiconProgress(ctx context.Context, tx *sql.Tx) (last core.RatingKey, pending int, ok bool, err error) {
	if store.RestoreSourceDialect(ctx) != store.RestoreDialect(ctx) ||
		!store.RestoreImportedTable(ctx, storedLexemeTable) || !store.RestoreImportedTable(ctx, storedLexiconProgress) {
		return 0, 0, false, nil
	}
	err = tx.QueryRowContext(ctx, `SELECT last_key,pending FROM catalog_search_lexicon_progress WHERE id=1`).Scan(&last, &pending)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, false, nil
	}
	return last, pending, err == nil, err
}

func (c *Catalog) rebuildSQLiteStoredLexiconRestore(ctx context.Context, tx *sql.Tx) error {
	last, pending, _, err := restoredStoredLexiconProgress(ctx, tx)
	if err != nil {
		return err
	}
	// SQLite completes the backfill here, including when a dump comes from
	// PostgreSQL mid-backfill. Only keep a cursor from a completed SQLite backfill.
	if pending != 0 {
		last = 0
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM catalog_search_pending;`+clearStoredLexiconProjections+pruneRestoredFranchiseLexemes); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, storedLexiconProgressSet, 0, 1); err != nil {
		return err
	}
	if err := c.finishStoredLexicon(ctx, tx, store.SQLite); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, storedLexiconProgressSet, last, 0)
	return err
}

func rebuildPostgresStoredLexiconRestore(ctx context.Context, tx *sql.Tx) error {
	last, pending, carriedProgress, err := restoredStoredLexiconProgress(ctx, tx)
	if err != nil {
		return err
	}
	membersSQL := `INSERT INTO catalog_search_franchise_members(key,collection_id)
		SELECT t.key,t.collection_id FROM catalog_titles t
		WHERE t.type COLLATE "C"='movie' AND t.adult=0 AND t.collection_id>0
		ON CONFLICT(key) DO UPDATE SET collection_id=excluded.collection_id`
	// Insert in primary key order: millions of postings in hash order touch
	// random leaves of the key index, which no longer fit in memory.
	titlePostingsSQL := "INSERT INTO catalog_search_postings(gram,key,tier,kind,year,undated,band,impact) " +
		storedPostingsProjectedSQL("", false, true) + " ORDER BY 1,2 ON CONFLICT(gram,key) DO NOTHING"
	franchisePostingsSQL := "INSERT INTO catalog_search_postings(gram,key,tier,kind,year,undated,band,impact) " +
		storedPostingsProjectedSQL("", true, true) + " ORDER BY 1,2 ON CONFLICT(gram,key) DO NOTHING"
	frequencySQL := `INSERT INTO catalog_search_frequency(gram,documents,movies,shows,seasons,episodes,undated_movies,undated_shows)
		SELECT gram,COUNT(*),
		 COALESCE(SUM(CASE WHEN kind COLLATE "C"='movie' THEN 1 ELSE 0 END),0),
		 COALESCE(SUM(CASE WHEN kind COLLATE "C"='show' THEN 1 ELSE 0 END),0),
		 COALESCE(SUM(CASE WHEN kind COLLATE "C"='season' THEN 1 ELSE 0 END),0),
		 COALESCE(SUM(CASE WHEN kind COLLATE "C"='episode' THEN 1 ELSE 0 END),0),
		 COALESCE(SUM(CASE WHEN kind COLLATE "C"='movie' THEN undated ELSE 0 END),0),
		 COALESCE(SUM(CASE WHEN kind COLLATE "C"='show' THEN undated ELSE 0 END),0)
		FROM catalog_search_postings GROUP BY gram`
	spellingsSQL := `INSERT INTO catalog_search_spellings(signature,word)
		SELECT DISTINCT signatures.term,substr(f.gram,3)
		FROM catalog_search_frequency f
		CROSS JOIN LATERAL ether_lexeme_signatures(substr(f.gram,3)) AS signatures(term)
		WHERE f.documents>0 AND substr(f.gram,1,2) COLLATE "C"='v:' AND length(f.gram) BETWEEN 5 AND 22
		ON CONFLICT(signature,word) DO NOTHING`
	// Deltas the fold had not moved belong to the replaced catalogue.
	statements := []string{clearStoredLexiconProjections + "\n\tDELETE FROM catalog_search_frequency_delta;", pruneRestoredFranchiseLexemes}
	if !carriedProgress {
		// Fill old dumps and SQLite dumps (which may have had repairs queued).
		// Existing names keep their IDs through ON CONFLICT DO NOTHING.
		statements = append(statements, insertMissingLexemeRows(lexemeRows("1=1", "1=1"), postgresLexemeCollation))
	} else {
		statements = append(statements, insertLexemeRows(franchiseLexemeRows("1=1"), postgresLexemeCollation))
	}
	if err := store.RebuildPostgresRestoreTables(ctx, tx, storedLexiconProjectionTables, append(statements,
		membersSQL,
		titlePostingsSQL,
		franchisePostingsSQL,
		frequencySQL,
		spellingsSQL,
	)...); err != nil {
		return err
	}
	if pending == 0 {
		if _, err := tx.ExecContext(ctx, storedLexiconCovering+
			"CREATE INDEX IF NOT EXISTS catalog_search_title_admission ON "+postgresStoredSearchAdmissionIndexDef+";"); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, storedLexiconProgressSet, last, pending)
	return err
}

func (c *Catalog) installSQLiteStoredLexiconChunk(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
	if cursor == "" {
		// The tables are empty here, so every index they need is created
		// now and kept current by each batch of the fill. Building them
		// over the filled tables at the end held the writer for as long as
		// the catalogue is large.
		if _, err := tx.ExecContext(ctx, storedLexiconSchema+storedSearchPostingTable(store.SQLite)+storedSearchPostingSchema(store.SQLite)+
			storedSearchPostingIndexes+storedLexiconCovering); err != nil {
			return "", false, err
		}
		return "ready", false, ensureSQLiteStoredLexiconSchema(ctx, tx)
	}
	// An interrupted r10 backfill may already have the old schema and
	// cursor. Replace its triggers before resuming the first unfilled batch.
	if err := ensureSQLiteStoredLexiconSchema(ctx, tx); err != nil {
		return "", false, err
	}
	// A posting table created before the stored rank lacks its column; the
	// fill writes it (catalog_search_rank adds it as well, in its turn).
	if err := addStoredSearchRankColumn(ctx, tx, store.SQLite); err != nil {
		return "", false, err
	}
	// A fill begun by a build that left these indexes for its end resumes
	// without them. Ask before this batch writes.
	for _, index := range sqliteStoredSearchIndexes {
		if err := store.BuildSQLiteMigrationIndex(ctx, tx, index); err != nil {
			return "", false, err
		}
	}
	done, err := c.fillStoredLexiconBatch(ctx, tx, store.SQLite, store.ChunkRows(ctx, storedLexiconBatch))
	if err != nil || done {
		return "", done, err
	}
	var last string
	err = tx.QueryRowContext(ctx, "SELECT last_key FROM catalog_search_lexicon_progress WHERE id=1").Scan(&last)
	return last, false, err
}

const sqliteStoredLexiconInstalled = `SELECT EXISTS(
	SELECT 1 FROM main.sqlite_schema WHERE type='table' AND name='catalog_search_pending')`

func ensureSQLiteStoredLexiconSchema(ctx context.Context, tx *sql.Tx) error {
	var installed bool
	if err := tx.QueryRowContext(ctx, sqliteStoredLexiconInstalled).Scan(&installed); err != nil || installed {
		return err
	}
	_, err := tx.ExecContext(ctx, sqliteLexiconLegacyTriggerDrops+sqliteLexiconPendingSchema+sqliteStoredPostingTriggers+sqliteLexiconTriggers())
	return err
}

func installSQLiteStoredLexiconSession(ctx context.Context, session store.SQLiteSession) (bool, error) {
	ready, err := session.QueryBoolContext(ctx, sqliteStoredLexiconInstalled)
	if err != nil || !ready {
		return ready, err
	}
	err = session.ExecContext(ctx, sqliteTempSpellingTrigger+sqliteSearchQueueSession)
	return err == nil, err
}

// The queue is the repair checkpoint: deleting each key and rebuilding its
// search rows commit together. The catalogue backfill cursor is independent.
// These are keys another program queued, or a connection that could not
// rebuild them; a write rebuilds its own before it commits.
func repairSQLiteStoredLexiconBatch(ctx context.Context, tx *sql.Tx) (bool, error) {
	// A connection without the spelling trigger would rebuild postings
	// without their spellings. Never acknowledge work on one.
	var ready bool
	if err := tx.QueryRowContext(ctx, sqliteSearchQueueInstalled).Scan(&ready); err != nil {
		return false, err
	}
	if !ready {
		return false, errors.New("catalog: stored search repair is not installed on this SQLite connection")
	}
	result, err := tx.ExecContext(ctx, sqliteSearchQueueTake, storedLexiconBatch)
	if err != nil {
		return false, err
	}
	taken, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return taken < storedLexiconBatch, drainSQLiteSearchQueue(ctx, sqliteTxWork{tx})
}

func installPostgresStoredLexicon(ctx context.Context, tx *sql.Tx) error {
	schema := strings.NewReplacer(
		"id INTEGER PRIMARY KEY,\n\tkey", "id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,\n\tkey",
		"gram TEXT", `gram TEXT COLLATE "C"`,
		"signature TEXT", `signature TEXT COLLATE "C"`,
		"word TEXT", `word TEXT COLLATE "C"`,
		"words TEXT", `words TEXT COLLATE "C"`,
		"name TEXT", `name TEXT COLLATE "C"`,
	).Replace(storedLexiconSchema + postgresSearchPostingTable + storedSearchPostingSchema(store.Postgres))
	_, err := tx.ExecContext(ctx, schema+storedSearchPostingIndexes+storedSearchPostingKeyIndex+storedSearchPostingRankIndex+postgresLexiconFunctions()+postgresStoredSearchScorer()+postgresStoredPostingFunctions()+postgresLexiconTriggers())
	return err
}

// finishStoredLexicon fills the rest of the library in the caller's
// transaction, which holds the writer until it is done.
func (c *Catalog) finishStoredLexicon(ctx context.Context, tx *sql.Tx, dialect store.Dialect) error {
	for {
		done, err := c.fillStoredLexiconBatch(ctx, tx, dialect, storedLexiconBulkBatch)
		if err != nil || done {
			return err
		}
	}
}

// StoredSearchWrite is one row a bulk loader wrote while the catalogue
// triggers were suspended: a catalog_titles row, or, with Alternate set,
// the catalog_alt_titles row (Key, Title).
type StoredSearchWrite struct {
	Key       core.RatingKey
	Alternate bool
	Title     string
}

// BackfillSQLiteStoredSearch indexes titles inserted by a bulk loader
// that temporarily disabled the catalogue triggers. Replaying existing
// titles is safe: postings retain their counters unless membership changes.
//
// writes lists the loader's rows in the order it wrote them. The live
// triggers number names in write order, and those IDs order a field's
// names (which alternate titles make the search name limit), so the names
// are numbered from writes first. Rows missing from writes are numbered
// afterwards in key order. The checkpoint is left as the backfill found
// it: the triggers it stands in for never move it.
func BackfillSQLiteStoredSearch(ctx context.Context, db *sql.DB, writes []StoredSearchWrite) error {
	c := &Catalog{db: db}
	var last core.RatingKey
	var pending int
	if err := db.QueryRowContext(ctx, "SELECT last_key,pending FROM catalog_search_lexicon_progress WHERE id=1").Scan(&last, &pending); err != nil {
		return err
	}
	if err := replaySQLiteLexemeWrites(ctx, db, writes); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, "UPDATE catalog_search_lexicon_progress SET last_key=0,pending=1 WHERE id=1"); err != nil {
		return err
	}
	for {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		done, err := c.fillStoredLexiconBatch(ctx, tx, store.SQLite, storedLexiconBulkBatch)
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		if err := store.CheckpointBulkWrite(ctx, db); err != nil {
			return err
		}
		if done {
			break
		}
	}
	if pending != 0 {
		// An unfinished migration is now complete through the last key.
		return nil
	}
	_, err := db.ExecContext(ctx, "UPDATE catalog_search_lexicon_progress SET last_key=? WHERE id=1", last)
	return err
}

// replaySQLiteLexemeWrites inserts the names the live triggers would have
// inserted for writes, in the same order, so they receive the same IDs.
func replaySQLiteLexemeWrites(ctx context.Context, db *sql.DB, writes []StoredSearchWrite) error {
	if len(writes) == 0 {
		return nil
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `CREATE TEMP TABLE catalog_lexeme_replay(seq INTEGER PRIMARY KEY, key INTEGER NOT NULL, alternate TEXT)`); err != nil {
		return err
	}
	const chunk = 300
	for start := 0; start < len(writes); start += chunk {
		part := writes[start:min(start+chunk, len(writes))]
		args := make([]any, 0, 3*len(part))
		for i, w := range part {
			var alternate any
			if w.Alternate {
				alternate = w.Title
			}
			args = append(args, start+i+1, int64(w.Key), alternate)
		}
		q := "INSERT INTO temp.catalog_lexeme_replay(seq,key,alternate) VALUES " + strings.TrimSuffix(strings.Repeat("(?,?,?),", len(part)), ",")
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, sqliteReplayLexemeInsert); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE temp.catalog_lexeme_replay`); err != nil {
		return err
	}
	return tx.Commit()
}

// fillStoredLexiconBatch indexes up to batch more titles and advances the
// progress row in the same transaction as the lexical rows it published.
// The PostgreSQL worker commits between calls, keeping a restart from
// discarding earlier work.
func (c *Catalog) fillStoredLexiconBatch(ctx context.Context, tx *sql.Tx, dialect store.Dialect, batch int) (bool, error) {
	var last core.RatingKey
	var pending int
	if err := tx.QueryRowContext(ctx, "SELECT last_key,pending FROM catalog_search_lexicon_progress WHERE id=1").Scan(&last, &pending); err != nil {
		return false, err
	}
	if pending != 1 {
		return true, nil
	}
	var high core.RatingKey
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(key),0) FROM (
		SELECT t.key FROM catalog_titles t WHERE t.key>? ORDER BY t.key LIMIT ?
	) AS next_keys`, last, batch).Scan(&high)
	if err != nil {
		return false, err
	}
	if high == 0 {
		if dialect == store.Postgres {
			_, err := tx.ExecContext(ctx, "UPDATE catalog_search_lexicon_progress SET pending=2 WHERE id=1")
			return err == nil, err
		}
		// An online upgrade builds a missing index as a writer turn of its
		// own and runs this last batch again; nothing has been written in
		// it yet.
		for _, index := range sqliteStoredSearchIndexes {
			if err := store.BuildSQLiteMigrationIndex(ctx, tx, index); err != nil {
				return false, err
			}
		}
		_, err := tx.ExecContext(ctx, "UPDATE catalog_search_lexicon_progress SET pending=0 WHERE id=1")
		return err == nil, err
	}
	if dialect == store.SQLite {
		return false, c.fillSQLiteStoredLexiconRange(ctx, tx, last, high)
	}
	locked, collation := "", ""
	if dialect == store.Postgres {
		locked, collation = " FOR NO KEY UPDATE", postgresLexemeCollation
	}
	wanted := "WITH wanted AS MATERIALIZED (SELECT t.key FROM catalog_titles t WHERE t.key>? AND t.key<=? ORDER BY t.key" + locked + ") "
	if _, err := tx.ExecContext(ctx, wanted+lexemeInsertSQL("t.key IN (SELECT key FROM wanted)", "a.key IN (SELECT key FROM wanted)", collation), last, high); err != nil {
		return false, err
	}
	// The same rows are locked until this transaction publishes their
	// lexemes, postings, and progress together.
	bound := fmt.Sprintf("t.key>%d AND t.key<=%d", last, high)
	titleKeys := " IN (SELECT t.key FROM catalog_titles t WHERE " + bound + ")"
	franchiseKeys := " IN (SELECT t.collection_id FROM catalog_titles t WHERE " + bound + " AND t.collection_id>0)"
	pg := dialect == store.Postgres
	members := "INSERT INTO catalog_search_franchise_members(key,collection_id) SELECT t.key,t.collection_id FROM catalog_titles t WHERE " +
		bound + " AND t.type='movie' AND t.adult=0 AND t.collection_id>0 ON CONFLICT(key) DO UPDATE SET collection_id=excluded.collection_id;\n"
	if _, err := tx.ExecContext(ctx, members+rebuildStoredPostings(titleKeys, false, pg)+rebuildStoredPostings(franchiseKeys, true, pg)); err != nil {
		return false, err
	}
	_, err = tx.ExecContext(ctx, "UPDATE catalog_search_lexicon_progress SET last_key=? WHERE id=1", high)
	return false, err
}

// storedFranchiseMembers stores the franchise of the movies in a key range.
const storedFranchiseMembers = "INSERT INTO catalog_search_franchise_members(key,collection_id) SELECT t.key,t.collection_id FROM catalog_titles t NOT INDEXED WHERE " +
	"t.key>? AND t.key<=? AND t.type='movie' AND t.adult=0 AND t.collection_id>0 ON CONFLICT(key) DO UPDATE SET collection_id=excluded.collection_id"

func (c *Catalog) fillSQLiteStoredLexiconRange(ctx context.Context, tx *sql.Tx, last, high core.RatingKey) error {
	// This is also used by the bulk loader and by an interrupted r10
	// migration that may have installed the new schema in this transaction.
	if _, err := tx.ExecContext(ctx, sqliteTempSpellingTrigger); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, c.sqliteBatchLexemeInsert(), last, high); err != nil {
		return err
	}
	const bound = "t.key>? AND t.key<=?"
	const titleKeys = ">? AND n.key<=?"
	const franchiseKeys = " IN (SELECT t.collection_id FROM catalog_titles t NOT INDEXED WHERE " + bound + " AND t.collection_id>0)"
	if _, err := tx.ExecContext(ctx, storedFranchiseMembers, last, high); err != nil {
		return err
	}
	for _, scope := range []struct {
		postingKeys, lexemeKeys string
		franchise               bool
	}{
		{">? AND key<=?", titleKeys, false},
		{franchiseKeys, franchiseKeys, true},
	} {
		projected := c.sqliteBoundedPostingsSQL(scope.lexemeKeys, scope.franchise)
		remove, upsert := storedPostingsChanges("", scope.postingKeys, projected, scope.franchise, false)
		if _, err := tx.ExecContext(ctx, remove, last, high, last, high); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, upsert, last, high); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, "UPDATE catalog_search_lexicon_progress SET last_key=? WHERE id=1", high)
	return err
}

func (c *Catalog) RunPostgresStoredLexicon(ctx context.Context) {
	if store.DialectOf(c.db) != store.Postgres {
		return
	}
	// A fill that has rows left is part of an upgrade the console counts.
	var complete func()
	defer func() {
		if complete != nil {
			complete()
		}
	}()
	paced, held := store.PaceChunks(ctx)
	for ctx.Err() == nil {
		start := time.Now()
		filled, err := c.fillPostgresStoredLexicon(paced)
		took := time.Since(start)
		held(took)
		if filled && err == nil {
			var ready bool
			ready, err = c.finishPostgresStoredLexicon(ctx)
			if ready {
				return
			}
		}
		if err == nil && complete == nil {
			complete = store.TrackUpgradeWork(c.db)
		}
		// Each batch writes a lot of log, and every commit waits until the log
		// before it is on the disk. Rest as long as the batch took, so a Play's
		// commits find the disk free at least half of the time.
		delay := max(took, 25*time.Millisecond)
		if err != nil && ctx.Err() == nil {
			c.log.Warn("catalog: retry stored search lexicon backfill", "err", err)
			delay = 15 * time.Second
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (c *Catalog) fillPostgresStoredLexicon(ctx context.Context) (bool, error) {
	db := store.BackgroundDB(c.db)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if err := store.LockKey(ctx, store.Postgres, tx, storedLexiconComponent); err != nil {
		return false, err
	}
	done, err := c.fillStoredLexiconBatch(ctx, tx, store.Postgres, store.ChunkRows(ctx, storedLexiconBatch))
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return done, nil
}

func (c *Catalog) finishPostgresStoredLexicon(ctx context.Context) (bool, error) {
	db := store.BackgroundDB(c.db)
	var pending int
	if err := db.QueryRowContext(ctx, "SELECT pending FROM catalog_search_lexicon_progress WHERE id=1").Scan(&pending); err != nil || pending == 0 {
		return pending == 0 && err == nil, err
	}
	return store.TryPostgresIndexBuild(ctx, db, func(conn *sql.Conn) error {
		for _, ix := range postgresLexiconFinishIndexes {
			if err := store.BuildPostgresIndex(ctx, conn, ix.name, ix.def); err != nil {
				return err
			}
		}
		_, err := conn.ExecContext(ctx, "UPDATE catalog_search_lexicon_progress SET pending=0 WHERE id=1 AND pending=2")
		return err
	})
}

// postgresLexiconFinishIndexes are the indexes finishPostgresStoredLexicon
// builds once the backfill is done: a name, and the definition after ON.
// index_rules.go registers them for store.RepairMissingIndexes.
var postgresLexiconFinishIndexes = []struct{ name, def string }{
	{"catalog_lexeme_key_fields", "catalog_search_lexemes(key,field,id)"},
	{"catalog_lexeme_key_words", "catalog_search_lexemes(key,field,words)"},
	{"catalog_search_title_admission", postgresStoredSearchAdmissionIndexDef},
}

// postgresLexemeAlphabet spells out Unicode classes because PostgreSQL's
// character classes depend on the database collation.
func postgresLexemeAlphabet(class *unicode.RangeTable) string {
	var out strings.Builder
	add := func(lo, hi, step uint32) {
		if step == 1 && lo != hi && class != unicode.Mn {
			out.WriteRune(rune(lo))
			out.WriteByte('-')
			out.WriteRune(rune(hi))
			return
		}
		for point := lo; point <= hi; point += step {
			out.WriteRune(rune(point))
		}
	}
	for _, span := range class.R16 {
		add(uint32(span.Lo), uint32(span.Hi), uint32(span.Stride))
	}
	for _, span := range class.R32 {
		add(span.Lo, span.Hi, span.Stride)
	}
	return out.String()
}
