// Package store opens Ether's database and applies each component's
// migrations. Components own their tables: they register migrations under
// their own name (table names prefixed with it) and receive *sql.DB.
//
//	func init() {
//		store.Register("catalog", 1, `CREATE TABLE catalog_titles (...)`)
//	}
//
// A standalone server uses SQLite in its data directory. A clustered node
// uses an owner-supplied PostgreSQL database; component SQL is written once
// with `?` placeholders (rebound to $n by the "ether-pgx" driver) and
// migrations are translated from SQLite DDL (see TranslateDDL). DialectOf
// tells a component which engine it is talking to for the few constructs
// that differ.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/atomicfile"
	"github.com/braedonsaunders/ether/internal/datafs"
	"github.com/braedonsaunders/ether/internal/dburl"
	"github.com/braedonsaunders/ether/internal/debuggate"

	_ "modernc.org/sqlite"
)

type migration struct {
	component   string
	version     int
	sql         string
	registered  bool
	overrides   map[Dialect]string
	sqliteApply func(context.Context, *sql.Tx) error
	// sqliteSchema holds the statements Go code of the migration runs on
	// SQLite that create, drop or rename an index or a table by name
	// (RegisterSQLiteSchemaChanges). An online upgrade reads them as it
	// reads a script.
	sqliteSchema  string
	sqliteChunk   func(context.Context, *sql.Tx, string) (string, bool, error)
	sqliteRepair  *sqliteRepair
	sqliteIndexes []SQLiteIndex
	// sqliteFill does an online upgrade's share of sqliteChunk another way
	// (RegisterSQLiteFill).
	sqliteFill func(*sql.DB) SQLiteFill
	pgApply    func(context.Context, *sql.Tx) error
	pgChunk    func(context.Context, *sql.Tx, string) (string, bool, error)
	pgTrigram  *upgradeIndex
	// pgIndexDrops are the indexes a PostgreSQL migration drops
	// (RegisterPostgresIndexDrop).
	pgIndexDrops []string
	// retires marks the migration that drops retired indexes
	// (RetireIndexes): its script is the only one that still names them.
	retires bool
	// pgIndexReplacementReady recognises an index already in its new shape.
	pgIndexReplacementReady func(context.Context, Querier, string) (bool, error)
}

var (
	regMu               sync.Mutex
	migrations          []migration
	dependencies        = map[string]map[string]bool{}
	versionDependencies = map[migrationVersion][]migrationVersion{}
)

// RegisterAfter declares component-level migration dependencies. Every
// migration of a dependency is applied before any migration of component.
// Unrelated components retain their alphabetical order. Dependencies absent
// from a partial binary are ignored; cycles fail migration startup.
// A migration that installs a trigger or foreign key on another component's
// table must declare that component here, including when the SQL is generated
// or checks for the table at runtime. Scoped fixtures follow these edges in
// both directions to keep cross-component constraints and triggers intact.
func RegisterAfter(component string, dependsOn ...string) {
	regMu.Lock()
	defer regMu.Unlock()
	if dependencies[component] == nil {
		dependencies[component] = map[string]bool{}
	}
	for _, dependency := range dependsOn {
		dependencies[component][dependency] = true
	}
}

type migrationVersion struct {
	component string
	version   int
}

// RegisterAfterVersion orders components like RegisterAfter and excludes a
// migration from a capped schema if its prerequisite version is excluded.
func RegisterAfterVersion(component string, version int, dependency string, requiredVersion int) {
	RegisterAfter(component, dependency)
	regMu.Lock()
	defer regMu.Unlock()
	key := migrationVersion{component, version}
	versionDependencies[key] = append(versionDependencies[key], migrationVersion{dependency, requiredVersion})
}

// Register adds a migration written in SQLite's dialect. Versions are per
// component and start at 1. Call from init(); a migration must never change
// after release. On PostgreSQL the DDL is translated by TranslateDDL unless
// RegisterDialect supplied an override. Register panics if the base migration
// for a component/version was already registered.
func Register(component string, version int, sql string) {
	regMu.Lock()
	defer regMu.Unlock()
	for i := range migrations {
		if migrations[i].component == component && migrations[i].version == version {
			// RegisterDialect may reserve the version before its base SQL.
			if migrations[i].registered || migrations[i].sql != "" {
				panic("store: Register " + component + "/" + strconv.Itoa(version) + " already registered")
			}
			migrations[i].sql = sql
			migrations[i].registered = true
			return
		}
	}
	migrations = append(migrations, migration{component: component, version: version, sql: sql, registered: true})
}

// RegisterDialect overrides one registered migration for dialect d, for DDL
// the mechanical translation cannot express. It may be called before or
// after the matching Register (both from init()).
func RegisterDialect(component string, version int, d Dialect, sql string) {
	regMu.Lock()
	defer regMu.Unlock()
	for i := range migrations {
		if migrations[i].component == component && migrations[i].version == version {
			if migrations[i].overrides == nil {
				migrations[i].overrides = map[Dialect]string{}
			}
			migrations[i].overrides[d] = sql
			return
		}
	}
	migrations = append(migrations, migration{component: component, version: version, overrides: map[Dialect]string{d: sql}})
}

// RegisterSQLiteApply binds apply to a migration Register or RegisterDialect
// already recorded. It does not create a version. SQLite Migrate calls apply
// instead of that version's SQLite SQL. PostgreSQL never calls apply; it
// still runs the registered SQL or the RegisterDialect override. Success and
// failure use the same version bookkeeping as every other migration: the
// schema_migrations row is inserted only after apply returns nil, and an
// error rolls the version's transaction back with no row written. apply does
// not disable foreign keys. An apply that creates or drops an index, or drops
// or renames a table or a column, by name declares those statements with
// RegisterSQLiteSchemaChanges: an online upgrade cannot read them otherwise.
func RegisterSQLiteApply(component string, version int, apply func(context.Context, *sql.Tx) error) {
	if apply == nil {
		panic("store: RegisterSQLiteApply requires a function")
	}
	regMu.Lock()
	defer regMu.Unlock()
	for i := range migrations {
		if migrations[i].component == component && migrations[i].version == version {
			if migrations[i].sqliteApply != nil || migrations[i].sqliteChunk != nil {
				panic("store: RegisterSQLiteApply " + component + "/" + strconv.Itoa(version) + " already bound")
			}
			migrations[i].sqliteApply = apply
			return
		}
	}
	panic("store: RegisterSQLiteApply " + component + "/" + strconv.Itoa(version) + " is not registered")
}

// RegisterSQLiteSchemaChanges declares what Go code of a migration
// (RegisterSQLiteApply, RegisterSQLiteChunks) does to SQLite's schema by
// name: the statements it runs that create or drop an index, or drop or
// rename a table or one of its columns. They are never run from here.
//
// An online upgrade defers a migration that only builds indexes until after
// the server listens, unless a migration the upgrade applies after it was
// written to run after it (keepsItsPlace). It finds those by reading their
// scripts, and Go code has no script to read: an index-only migration whose
// index a later migration drops in Go would be built after that migration
// instead of before it, and the drop would fail, or the index would survive
// it. Every such statement of a Go-applied migration must be declared here,
// in its own migration's init, next to the code that runs it. Statements on
// a table the migration creates itself, and on virtual tables, need not be.
func RegisterSQLiteSchemaChanges(component string, version int, statements string) {
	regMu.Lock()
	defer regMu.Unlock()
	for i := range migrations {
		if migrations[i].component == component && migrations[i].version == version {
			if migrations[i].sqliteSchema != "" {
				panic("store: RegisterSQLiteSchemaChanges " + component + "/" + strconv.Itoa(version) + " already declared")
			}
			migrations[i].sqliteSchema = statements
			return
		}
	}
	panic("store: RegisterSQLiteSchemaChanges " + component + "/" + strconv.Itoa(version) + " is not registered")
}

// RegisterPostgresApply binds apply to a migration Register or
// RegisterDialect already recorded, for PostgreSQL. It is the counterpart of
// RegisterSQLiteApply, for data migrations that need Go (for example label
// normalisation) rather than SQL. PostgreSQL Migrate calls apply inside the
// migration transaction instead of that version's PostgreSQL SQL; `?`
// placeholders are rebound as for every other statement. SQLite never calls
// it. Version bookkeeping is unchanged.
func RegisterPostgresApply(component string, version int, apply func(context.Context, *sql.Tx) error) {
	if apply == nil {
		panic("store: RegisterPostgresApply requires a function")
	}
	regMu.Lock()
	defer regMu.Unlock()
	for i := range migrations {
		if migrations[i].component == component && migrations[i].version == version {
			if migrations[i].pgApply != nil || migrations[i].pgChunk != nil {
				panic("store: RegisterPostgresApply " + component + "/" + strconv.Itoa(version) + " already bound")
			}
			migrations[i].pgApply = apply
			return
		}
	}
	panic("store: RegisterPostgresApply " + component + "/" + strconv.Itoa(version) + " is not registered")
}

// RegisterPostgresIndexDrop registers a migration that drops indexes on
// PostgreSQL and changes nothing on SQLite. A server that upgrades a
// populated database drops them after it listens, with DROP INDEX
// CONCURRENTLY in the index-build session (RunDeferredPostgresIndexes), so
// no request waits on the drop; a fresh schema drops them while it is
// created. Only an index nothing pins by name, such as a duplicate of
// another, may be dropped this way.
func RegisterPostgresIndexDrop(component string, version int, names ...string) {
	if len(names) == 0 {
		panic("store: RegisterPostgresIndexDrop requires an index")
	}
	drops := make([]string, len(names))
	for i, name := range names {
		if !postgresIndexIdent.MatchString(name) {
			panic("store: RegisterPostgresIndexDrop: invalid index name " + name)
		}
		drops[i] = "DROP INDEX IF EXISTS " + name + ";"
	}
	Register(component, version, `SELECT 1;`)
	RegisterDialect(component, version, Postgres, strings.Join(drops, "\n"))
	regMu.Lock()
	defer regMu.Unlock()
	for i := range migrations {
		if migrations[i].component == component && migrations[i].version == version {
			migrations[i].pgIndexDrops = slices.Clone(names)
			return
		}
	}
}

var postgresIndexIdent = regexp.MustCompile(`^[a-z_][a-z_0-9]*$`)

// RegisterPostgresConcurrentTrigramIndex builds an optional pg_trgm index
// after schema and data migrations, with a qualified operator class.
func RegisterPostgresConcurrentTrigramIndex(component string, version int, name, definition string) {
	regMu.Lock()
	defer regMu.Unlock()
	for i := range migrations {
		m := &migrations[i]
		if m.component == component && m.version == version && m.pgTrigram == nil {
			m.pgTrigram = &upgradeIndex{name: name, definition: definition, optional: true}
			return
		}
	}
	panic("store: invalid concurrent trigram migration registration")
}

// RegisterSQLiteChunks binds a backfill whose cursor commits with each data page.
func RegisterSQLiteChunks(component string, version int, chunk func(context.Context, *sql.Tx, string) (string, bool, error)) {
	regMu.Lock()
	defer regMu.Unlock()
	for i := range migrations {
		m := &migrations[i]
		if m.component == component && m.version == version {
			if chunk == nil || m.sqliteChunk != nil || m.sqliteApply != nil {
				panic("store: invalid SQLite chunk registration")
			}
			m.sqliteChunk = chunk
			return
		}
	}
	panic("store: RegisterSQLiteChunks migration is not registered")
}

// sqliteSettles end work on the schema that a release left half done.
var sqliteSettles []func(context.Context, *sql.DB) error

// RegisterSQLiteSettle adds one of them. It runs whenever a database has
// migrations to apply, before the first, and must cost nothing when there is
// nothing to end. Call it from init.
func RegisterSQLiteSettle(settle func(context.Context, *sql.DB) error) {
	sqliteSettles = append(sqliteSettles, settle)
}

// SQLiteFill is one run of a fill (RegisterSQLiteFill). Next takes the next
// slice of the work, so that other online work has its turn between two of
// them, and reports whether any is left. Close releases what the run holds; a
// run that was not finished is over then.
type SQLiteFill interface {
	Next(ctx context.Context) (done bool, err error)
	Close() error
}

// RegisterSQLiteFill registers what does the work of a chunked migration after
// its first chunk, which installs the schema: after the server listens, or at
// once in an offline upgrade. begin starts a run. The chunks follow it and find
// nothing left. They do the work only in a database that has no file.
//
// A run that ends early, at any point and for any reason, is started over by a
// new run. So the first thing a run commits is that nothing is stored yet.
func RegisterSQLiteFill(component string, version int, begin func(*sql.DB) SQLiteFill) {
	regMu.Lock()
	defer regMu.Unlock()
	for i := range migrations {
		m := &migrations[i]
		if m.component == component && m.version == version && m.sqliteChunk != nil && m.sqliteFill == nil && begin != nil {
			m.sqliteFill = begin
			return
		}
	}
	panic("store: invalid SQLite fill registration")
}

// RegisterSQLiteRepair binds durable repair work to the migration that
// installs its queue. After schema migration, including when that version
// was already applied, pendingSQL probes for work before taking a write
// transaction. Each batch records progress in the same transaction as its
// repairs and reports whether the queue is drained. The runner commits it.
func RegisterSQLiteRepair(component string, version int, pendingSQL string, batch func(context.Context, *sql.Tx) (bool, error)) {
	regMu.Lock()
	defer regMu.Unlock()
	for i := range migrations {
		m := &migrations[i]
		if m.component == component && m.version == version && m.registered && m.sqliteRepair == nil && pendingSQL != "" && batch != nil {
			m.sqliteRepair = &sqliteRepair{pendingSQL: pendingSQL, batch: batch}
			return
		}
	}
	panic("store: invalid SQLite repair registration")
}

// RegisterPostgresChunks binds a resumable backfill. Each call advances from
// the persisted cursor in its own transaction. The receipt is published only
// when the callback reports completion.
func RegisterPostgresChunks(component string, version int, chunk func(context.Context, *sql.Tx, string) (string, bool, error)) {
	if chunk == nil {
		panic("store: RegisterPostgresChunks requires a function")
	}
	regMu.Lock()
	defer regMu.Unlock()
	for i := range migrations {
		if migrations[i].component == component && migrations[i].version == version {
			if migrations[i].pgChunk != nil || migrations[i].pgApply != nil {
				panic("store: RegisterPostgresChunks already bound")
			}
			migrations[i].pgChunk = chunk
			return
		}
	}
	panic("store: RegisterPostgresChunks migration is not registered")
}

// RegisterApply binds one Go data migration to both dialects. The function
// must use portable SQL with `?` placeholders.
func RegisterApply(component string, version int, apply func(context.Context, *sql.Tx) error) {
	RegisterSQLiteApply(component, version, apply)
	RegisterPostgresApply(component, version, apply)
}

// sqlFor returns the migration text to run on dialect d, without what it
// does to indexes retired since (retired_indexes.go).
func (m migration) sqlFor(d Dialect) string {
	script, ok := m.overrides[d]
	if !ok {
		script = m.sql
	}
	if !m.retires {
		script = WithoutRetired(d, script)
	}
	if !ok && d == Postgres {
		return TranslateDDL(script)
	}
	return script
}

// Options selects and configures the database backend.
type Options struct {
	// DataDir holds ether.db for SQLite.
	DataDir string
	// Driver is "sqlite" (default) or "postgres".
	Driver string
	// URL is the PostgreSQL connection URL (postgres://...). A postgres://
	// or postgresql:// URL implies Driver "postgres".
	URL string
	// Logger receives open-time warnings; nil uses slog.Default().
	Logger *slog.Logger
	// MigrationGate, when set, decides on PostgreSQL whether this node may
	// apply its pending migrations now (see MigrationGate).
	MigrationGate MigrationGate
	// SnapshotFiles are stored with a SQLite pre-migrate snapshot (the
	// settings and credential key matching the database), if one is taken.
	SnapshotFiles []SnapshotFile
	// Progress, when set, hears what opening is doing: the pre-migrate
	// snapshot and each pending migration (for a startup status page).
	Progress func(Progress)
	// DeferPlannerStats leaves missing SQLite statistics to scheduled
	// maintenance. Schema migrations still analyze indexes they create
	// when subsequent migrations may rely on the new query plans.
	DeferPlannerStats bool
	// DeferMigrationScan requires a server running CheckUpgrade. Check the
	// migration ledger at startup and protect the rollback snapshot until
	// the background reader verifies every page.
	DeferMigrationScan bool
	// DeferredSQLiteIndex identifies an optional, index-only component
	// the server can apply after opening. Only WAL databases can build it
	// alongside live readers. New databases still use the complete image.
	DeferredSQLiteIndex string
	// DeferPostgresIndexes lets optional query indexes build after readiness.
	DeferPostgresIndexes bool
	// OnlineUpgrade requires a server that serves online work and builds
	// upgrade indexes after it listens. Opening an existing WAL database
	// then applies only the schema of its pending migrations; backfills,
	// index builds and the snapshot copy finish in the background (see
	// online_upgrade.go). New databases, rollback-journal databases and
	// every caller that leaves this unset migrate completely before the
	// open returns.
	OnlineUpgrade bool
}

// Progress is reported while a database opens. Stage is StageSnapshot
// (copying a SQLite database before migrating it) or StageMigrate, where
// Done of Total pending migrations have been applied.
type Progress struct {
	Name        string
	Stage       string
	Done, Total int
}

// Progress stages.
const (
	StageSnapshot = "snapshot"
	StageMigrate  = "migrate"
)

// report calls fn when it is set.
func report(fn func(Progress), p Progress) {
	if fn != nil {
		fn(p)
	}
}

// Querier is the read side of *sql.DB and *sql.Tx.
type Querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// MigrationGate is consulted while the cluster-wide migration lock is held
// and before any of pending ("component/version", in apply order) is
// applied. Returning an error wrapping ErrMigrationDeferred makes
// OpenWithRetry wait and try again; any other error fails the open. q
// reads inside the migration transaction.
type MigrationGate func(ctx context.Context, q Querier, pending []string) error

// ErrMigrationDeferred means this node must not migrate the shared schema
// yet (another live node runs a binary that does not know the pending
// migrations and the owner asked to wait for it).
var ErrMigrationDeferred = errors.New("store: schema migration deferred")

// KnownMigrations is the highest migration version this binary registers
// for each component.
func KnownMigrations() map[string]int {
	out := map[string]int{}
	for _, m := range registered() {
		if m.version > out[m.component] {
			out[m.component] = m.version
		}
	}
	return out
}

// UnknownApplied lists migrations ("component/version") recorded in db that
// this binary does not register: the database was migrated by a newer
// version of Ether.
func UnknownApplied(ctx context.Context, db *sql.DB) ([]string, error) {
	known := map[string]bool{}
	for _, m := range registered() {
		known[m.component+"/"+strconv.Itoa(m.version)] = true
	}
	rows, err := db.QueryContext(ctx, `SELECT component, version FROM schema_migrations ORDER BY component, version`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		var v int
		if err := rows.Scan(&c, &v); err != nil {
			return nil, err
		}
		if k := c + "/" + strconv.Itoa(v); !known[k] {
			out = append(out, k)
		}
	}
	return out, rows.Err()
}

// Dialect is the backend these options select.
func (o Options) Dialect() Dialect {
	if dburl.IsPostgres(o.URL) {
		return Postgres
	}
	return ParseDialect(o.Driver)
}

// OpenWith opens and migrates the database the options select and reports
// its dialect.
func OpenWith(ctx context.Context, o Options) (*sql.DB, Dialect, error) {
	log := o.Logger
	if log == nil {
		log = slog.Default()
	}
	switch d := o.Dialect(); d {
	case Postgres:
		if o.URL == "" {
			return nil, d, errors.New("store: postgres requires a database URL")
		}
		if o.DeferPostgresIndexes {
			ctx = context.WithValue(ctx, deferPostgresIndexesKey{}, true)
		}
		db, err := openPostgres(ctx, o.URL, log, o.MigrationGate, o.Progress)
		return db, d, err
	default:
		if o.DataDir == "" {
			return nil, d, errors.New("store: sqlite requires a data directory")
		}
		db, err := openSQLiteWithOptions(ctx, filepath.Join(o.DataDir, "ether.db"), o)
		return db, d, err
	}
}

// Open opens (creating if needed) ether.db in dataDir and migrates it.
func Open(ctx context.Context, dataDir string) (*sql.DB, error) {
	return openSQLite(ctx, filepath.Join(dataDir, "ether.db"), nil, nil)
}

// OpenPath opens a database file; ":memory:" works for tests (single conn).
// Like OpenMemory, ":memory:" is a fresh PostgreSQL schema instead when
// TestPostgresEnv is set.
func OpenPath(ctx context.Context, path string) (*sql.DB, error) {
	if path == ":memory:" {
		return OpenMemory(ctx)
	}
	return openSQLite(ctx, path, nil, nil)
}

func openSQLite(ctx context.Context, path string, files []SnapshotFile, progress func(Progress)) (*sql.DB, error) {
	return openSQLiteWithLog(ctx, path, nil, files, progress)
}

func openSQLiteWithLog(ctx context.Context, path string, log *slog.Logger, files []SnapshotFile, progress func(Progress)) (*sql.DB, error) {
	return openSQLiteWithOptions(ctx, path, Options{Logger: log, SnapshotFiles: files, Progress: progress})
}

func openSQLiteWithOptions(ctx context.Context, path string, opts Options) (*sql.DB, error) {
	log, files, progress := opts.Logger, opts.SnapshotFiles, opts.Progress
	if log == nil {
		log = storeLog()
	}
	// journal_size_limit trims retained WAL on writer reuse after a full
	// checkpoint. It does not cap pinned/active frames or bound truncate I/O.
	// Without it a large transaction can leave its allocation indefinitely.
	// auto_vacuum=INCREMENTAL is part of a new database's image (below): as
	// a DSN pragma every new pool connection ran it, and it waits on the
	// write lock, so a held writer stalled fresh reads for busy_timeout.
	// wal_autocheckpoint=0 keeps a commit from running a checkpoint. Under
	// WAL + synchronous=NORMAL the checkpoint is the fsync; a request must
	// not wait on it. RunCheckpointer does that work in the background.
	cacheKiB, mmapBytes := sqliteCachePragmas(path)
	if sqliteWorkAccounts.Load() != 0 {
		// Pages read through a memory map bypass the counters.
		mmapBytes = 0
	}
	journalMode, synchronous := "WAL", "NORMAL"
	if path != ":memory:" {
		info, err := sqliteFilesystem(path)
		if err != nil {
			return nil, err
		}
		if datafs.SQLiteNeedsRollbackJournal(info) {
			journalMode, synchronous, mmapBytes = "DELETE", "EXTRA", 0
			log.Warn("store: using a rollback journal and disabling SQLite memory mapping on a shared folder",
				"path", path, "filesystem", info.Type)
		}
	}
	log.Info("store: sqlite page cache sized from host memory",
		"cache_kib_per_conn", cacheKiB, "warm_conns", sqliteIdleConns, "mmap_bytes", mmapBytes)
	open := func() (*sql.DB, error) {
		if path == ":memory:" {
			// Set auto_vacuum before the migrated image creates its first table.
			db, err := sql.Open("sqlite-cached", memoryDSN+"&_pragma=auto_vacuum(INCREMENTAL)")
			if err == nil {
				db.SetMaxOpenConns(1)
			}
			return db, err
		}
		dsn := sqliteFileURI(path) + "?mode=rw&cache=private&_txlock=immediate"
		return openSQLitePool(dsn, sqliteIdleConns, false,
			"busy_timeout(10000)",
			fmt.Sprintf("cache_size(%d)", -cacheKiB),
			"foreign_keys(1)",
			fmt.Sprintf("journal_size_limit(%d)", retainedWAL),
			fmt.Sprintf("mmap_size(%d)", mmapBytes),
			"synchronous("+synchronous+")",
			"temp_store(MEMORY)",
			"wal_autocheckpoint(0)",
		), nil
	}
	if path != ":memory:" {
		if err := protectDBFiles(path); err != nil {
			return nil, err
		}
	}
	existing := false
	if path != ":memory:" {
		newDB, err := checkSQLiteStartupFile(path)
		if err != nil {
			return nil, err
		}
		existing = !newDB
		if newDB {
			// A new database is written whole from the migrated image, so a
			// crash leaves either no database or a complete one.
			image, err := migratedImage(ctx, progress)
			if err != nil {
				return nil, err
			}
			if err := atomicfile.Write(path, image, 0o600); err != nil {
				return nil, fmt.Errorf("store: create database: %w", err)
			}
		}
	}
	// An online upgrade finishes its snapshot after the server listens, which
	// takes a server that also defers the integrity scan to its own loop.
	backgroundSnapshot := opts.OnlineUpgrade && opts.DeferMigrationScan && existing && journalMode == "WAL"
	if existing {
		// A start that did not finish copying its snapshot left the main
		// file fenced. Fence it again before any connection can write to it.
		if gate := fenceInterruptedSnapshot(path); gate != nil && !backgroundSnapshot {
			if err := finishFencedSnapshot(ctx, gate, nil, nil, &snapshotYield{}); err != nil {
				return nil, err
			}
		}
	}
	db, err := open()
	if err != nil {
		return nil, err
	}
	if path != ":memory:" {
		// WAL persists in the database. Switch modes before any readers or
		// writers start. SQLite checkpoints an existing WAL when leaving
		// WAL mode, preserving committed writes from the previous run.
		// DELETE is the default for new connections to a rollback database.
		var mode string
		if err := db.QueryRowContext(ctx, "PRAGMA journal_mode="+journalMode).Scan(&mode); err != nil {
			db.Close()
			return nil, fmt.Errorf("store: set SQLite journal mode to %s: %w", journalMode, err)
		}
		if !strings.EqualFold(mode, journalMode) {
			db.Close()
			return nil, fmt.Errorf("store: could not enable %s journal mode (got %q)", journalMode, mode)
		}
	}
	// A move that was running when the server stopped records changes
	// again before anything writes (armCaptureAtOpen). Only a database
	// that has the record pays for the receipt count.
	var resumedCapture *moveCapture
	var receipts int64
	if path != ":memory:" && existing {
		resumedCapture, receipts = pendingMoveCapture(ctx, db, log)
	}
	if path != ":memory:" {
		var background *writeGate
		if backgroundSnapshot {
			background = gateOfDB(ctx, db)
		}
		ok, err := snapshotBeforeUpgrade(ctx, db, path, registered(), files, progress, background)
		if fenced := gateOfDB(ctx, db); fenced.snapshotFenced() {
			if holdErr := fenced.snapshot.Load().holdOpen(ctx); holdErr != nil {
				log.Warn("store: could not hold the database open for the snapshot copy", "err", holdErr)
			}
		}
		if err != nil {
			// Best effort: a full disk or read-only directory must not stop
			// the server from starting.
			log.Warn("store: could not snapshot the database before migrating", "path", path+PreMigrateSuffix, "err", err)
		} else if ok {
			log.Info("store: snapshot taken before applying database migrations", "path", path+PreMigrateSuffix)
		}
	}
	steps := pendingFor(ctx)
	if component := opts.DeferredSQLiteIndex; component != "" && journalMode == "WAL" && path != ":memory:" {
		for i, m := range steps {
			if m.component == component && m.version == 1 {
				steps = append(steps[:i], steps[i+1:]...)
				break
			}
		}
	}
	var plan *onlineUpgrade
	if opts.OnlineUpgrade && existing && journalMode == "WAL" {
		if gate := gateOfDB(ctx, db); gate != nil {
			plan = &onlineUpgrade{gate: gate, log: log}
		}
	}
	if err := migrateSQLitePlan(ctx, db, log, progress, steps, plan); err != nil {
		db.Close()
		return nil, err
	}
	if path != ":memory:" {
		db, err = reopenAfterMigrationCheckpoint(ctx, db, path, open)
		if err != nil {
			return nil, err
		}
		verify := verifyPreMigrate
		if opts.DeferMigrationScan {
			verify = deferMigrationScan
		}
		if err := verify(ctx, db, path); err != nil {
			db.Close()
			return nil, err
		}
		warnSchemaAhead(ctx, db, log, path+PreMigrateSuffix)
		if resumedCapture != nil {
			var after int64
			err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&after)
			if err == nil {
				pending := plan != nil && (len(plan.steps) != 0 || len(plan.repairs) != 0)
				err = armCaptureAtOpen(ctx, db, resumedCapture, after != receipts || pending, plan != nil)
			}
			if err != nil {
				db.Close()
				return nil, fmt.Errorf("store: record changes for the earlier database move: %w", err)
			}
		}
		if err := forgetOnlineProgress(ctx, db, path, plan == nil); err != nil {
			db.Close()
			return nil, err
		}
		if plan != nil && len(plan.steps) == 0 && len(plan.repairs) == 0 {
			// Nothing will use a side file any more: delete one that could not
			// be deleted when its fill ended.
			if err := removeSideFiles(ctx, db, path); err != nil {
				log.Warn("store: could not look for scratch files of an upgrade", "err", err)
			}
		}
		// Finish the transition from the old numbered snapshot format.
		// Retiring the current recovery snapshot by age is scheduled upkeep.
		removeOlderPreMigrate(path + PreMigrateSuffix)
	}
	// Seed missing statistics before requests can use new indexes.
	// Routine refreshes of existing statistics wait for maintenance.
	if !opts.DeferPlannerStats {
		WorkProgress(ctx, "optimizing", 0, 0)
		_, restoreStep := accountStep(ctx, db, "statistics")
		if _, err := refreshStatistics(ctx, db, true); err != nil {
			log.Warn("store: could not refresh planner statistics", "err", err)
		}
		restoreStep()
	}
	if path != ":memory:" {
		if err := db.PingContext(ctx); err != nil {
			db.Close()
			return nil, err
		}
		// The plan belongs to the file: every open replaces the one before.
		// So does the pool that repairs commit work left queued by a
		// connection without it.
		if gate := gateOfDB(ctx, db); gate != nil {
			gate.serveOrphans(db)
			if plan != nil && len(plan.steps) == 0 && len(plan.repairs) == 0 {
				plan = nil
			}
			gate.online.Store(plan)
			if plan != nil {
				names := make([]string, 0, len(plan.steps))
				for _, step := range plan.steps {
					names = append(names, migrationName(step.m))
				}
				log.Info("store: the rest of this upgrade finishes in the background",
					"migrations", names, "repairs", len(plan.repairs))
			}
		}
	}
	return db, nil
}

// protectDBFiles keeps a database file and its SQLite sidecars owner-only,
// since ether.db holds tokens and credentials. SQLite creates -wal, -shm
// and -journal with the database file's mode. The initial image is written
// with mode 0600; existing files lose group and other access.
// Files owned by another user are left alone. On Windows the data
// directory's ACL protects them instead.
func protectDBFiles(path string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	for _, p := range []string{path, path + "-wal", path + "-shm", path + "-journal"} {
		fi, err := os.Stat(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if m := fi.Mode().Perm(); m&0o077 != 0 {
			if err := os.Chmod(p, m&^0o077); err != nil && !errors.Is(err, fs.ErrPermission) {
				return err
			}
		}
	}
	return nil
}

// registered returns components in stable dependency order, versions ascending.
func registered() []migration {
	regMu.Lock()
	ms := append([]migration(nil), migrations...)
	deps := make(map[string][]string, len(dependencies))
	for component, requirements := range dependencies {
		for requirement := range requirements {
			deps[component] = append(deps[component], requirement)
		}
		sort.Strings(deps[component])
	}
	regMu.Unlock()
	sort.Slice(ms, func(i, j int) bool {
		if ms[i].component != ms[j].component {
			return ms[i].component < ms[j].component
		}
		return ms[i].version < ms[j].version
	})
	groups := make(map[string][]migration)
	var components []string
	for _, m := range ms {
		if _, ok := groups[m.component]; !ok {
			components = append(components, m.component)
		}
		groups[m.component] = append(groups[m.component], m)
	}
	done := make(map[string]bool, len(groups))
	ordered := make([]migration, 0, len(ms))
	for len(done) < len(components) {
		chosen := ""
		for _, component := range components {
			if done[component] {
				continue
			}
			ready := true
			for _, requirement := range deps[component] {
				if _, present := groups[requirement]; present && !done[requirement] {
					ready = false
					break
				}
			}
			if ready {
				chosen = component
				break
			}
		}
		if chosen == "" {
			panic("store: cyclic migration dependency")
		}
		done[chosen] = true
		ordered = append(ordered, groups[chosen]...)
	}
	return ordered
}

// ceilingKey carries MigrateThrough's per-component version ceiling.
type ceilingKey struct{}

// WithMigrationCeiling makes opening or migrating with ctx apply only
// migrations at or below ceiling[component] (components absent from ceiling
// apply in full). Upgrade tests use it to build an older release's schema
// through the real migrations, then open again without it to upgrade.
func WithMigrationCeiling(ctx context.Context, ceiling map[string]int) context.Context {
	return context.WithValue(ctx, ceilingKey{}, ceiling)
}

// pendingFor is registered() limited to ctx's migration ceiling, if any.
func pendingFor(ctx context.Context) []migration {
	ms := registered()
	ceiling, _ := ctx.Value(ceilingKey{}).(map[string]int)
	if ceiling == nil {
		return ms
	}
	regMu.Lock()
	defer regMu.Unlock()
	out := ms[:0]
	excluded := make(map[migrationVersion]bool)
	for _, m := range ms {
		key := migrationVersion{m.component, m.version}
		if top, capped := ceiling[m.component]; capped && m.version > top {
			excluded[key] = true
		}
		for _, prerequisite := range versionDependencies[key] {
			if excluded[prerequisite] {
				excluded[key] = true
				break
			}
		}
		if !excluded[key] {
			out = append(out, m)
		}
	}
	return out
}

const createMigrationsTable = `CREATE TABLE IF NOT EXISTS schema_migrations (
		component TEXT NOT NULL, version INTEGER NOT NULL, PRIMARY KEY (component, version))`

// Migrate applies every registered migration db has not yet recorded.
func Migrate(ctx context.Context, db *sql.DB) error {
	if DialectOf(db) == Postgres {
		return migratePostgres(ctx, db, nil, nil)
	}
	return migrateSQLite(ctx, db, nil)
}

func migrateSQLite(ctx context.Context, db *sql.DB, progress func(Progress)) error {
	return migrateSQLiteWithLog(ctx, db, nil, progress)
}

func migrateSQLiteWithLog(ctx context.Context, db *sql.DB, log *slog.Logger, progress func(Progress)) error {
	return migrateSQLiteSteps(ctx, db, log, progress, pendingFor(ctx))
}

func migrateSQLiteSteps(ctx context.Context, db *sql.DB, log *slog.Logger, progress func(Progress), steps []migration) error {
	return migrateSQLitePlan(ctx, db, log, progress, steps, nil)
}

// migrateSQLitePlan applies steps. With a plan, work that follows the size
// of the data is left in it for after the server listens.
func migrateSQLitePlan(ctx context.Context, db *sql.DB, log *slog.Logger, progress func(Progress), steps []migration, plan *onlineUpgrade) error {
	ctx = WithSQLiteBackgroundWriter(ctx)
	if log == nil {
		log = storeLog()
	}
	// Migration steps are startup's longest writers (a full ANALYZE, a
	// table rebuild). Hold the write gate in maintenance mode for the
	// whole run, refreshed per step, so any writer already running
	// beside startup queues instead of failing at 10 s (#407).
	gate := gateOfDB(ctx, db)
	gate.beginMaintenance(time.Now().Add(maintenanceHold))
	defer gate.endMaintenance()
	if _, err := db.ExecContext(ctx, createMigrationsTable); err != nil {
		return err
	}
	// Asking what is recorded writes nothing, and until the schema is
	// complete a connection prepares for title writes at every checkout.
	read := withoutSQLiteSession(ctx)
	applied := func(m migration) (bool, error) {
		var n int
		err := db.QueryRowContext(read, `SELECT COUNT(*) FROM schema_migrations WHERE component=? AND version=?`,
			m.component, m.version).Scan(&n)
		if err != nil || n > 0 || len(m.sqliteIndexes) == 0 {
			return n > 0, err
		}
		return sqliteIndexesReady(read, db, m.sqliteIndexes)
	}
	recorded, err := recordedMigrations(read, db)
	if err != nil {
		return err
	}
	// Counted up front for progress; each is checked again right before it
	// runs, because a migration may record another as applied.
	var pending []migration
	for _, m := range steps {
		if recorded[migrationVersion{m.component, m.version}] {
			continue
		}
		if len(m.sqliteIndexes) != 0 {
			if ready, err := sqliteIndexesReady(read, db, m.sqliteIndexes); err != nil {
				return err
			} else if ready {
				continue
			}
		}
		pending = append(pending, m)
	}
	if len(pending) != 0 {
		for _, settle := range append([]func(context.Context, *sql.DB) error{settleTableSwaps}, sqliteSettles...) {
			if err := settle(ctx, db); err != nil {
				return err
			}
		}
	}
	for i, m := range pending {
		if done, err := applied(m); err != nil {
			return err
		} else if done {
			continue
		}
		stepCtx, restoreStep := accountStep(ctx, db, migrationName(m))
		if err := applySQLiteStep(stepCtx, db, log, progress, gate, plan, m, i, pending); err != nil {
			restoreStep()
			return err
		}
		restoreStep()
	}
	for _, m := range steps {
		if m.sqliteRepair == nil {
			continue
		}
		if plan != nil {
			// Only the probe runs before the server listens. A queue that
			// holds rows, or whose migration is itself deferred, drains
			// with the online work.
			after := plan.stepFor(m)
			queued := after != nil
			if !queued {
				_, restoreStep := accountStep(ctx, db, migrationName(m)+" repair")
				err := db.QueryRowContext(ctx, m.sqliteRepair.pendingSQL).Scan(&queued)
				restoreStep()
				if err != nil {
					return fmt.Errorf("migration %s/%d repair: %w", m.component, m.version, err)
				}
			}
			if queued {
				plan.repairs = append(plan.repairs, &onlineRepair{m: m, after: after})
			}
			continue
		}
		if err := migrateSQLiteRepair(ctx, db, m.sqliteRepair); err != nil {
			return fmt.Errorf("migration %s/%d repair: %w", m.component, m.version, err)
		}
	}
	return nil
}

// applySQLiteStep applies pending[i], or leaves it to plan.
func applySQLiteStep(ctx context.Context, db *sql.DB, log *slog.Logger, progress func(Progress), gate *writeGate, plan *onlineUpgrade, m migration, i int, pending []migration) error {
	if plan != nil {
		handled, err := plan.admit(ctx, db, m, pending[i+1:])
		if err != nil {
			return fmt.Errorf("migration %s/%d: %w", m.component, m.version, err)
		}
		if handled {
			return nil
		}
	}
	report(progress, Progress{Stage: StageMigrate, Name: fmt.Sprintf("%s/%d", m.component, m.version), Done: i, Total: len(pending)})
	debug := debuggate.Enabled(ctx, log)
	var stepStart time.Time
	if debug {
		log.Debug("store: applying migration", "dialect", "sqlite", "component", m.component, "version", m.version, "step", i+1, "total", len(pending))
		stepStart = time.Now()
	}
	gate.extendMaintenance(time.Now().Add(maintenanceHold))
	if m.sqliteChunk != nil {
		if err := migrateSQLiteChunks(ctx, db, m); err != nil {
			return fmt.Errorf("migration %s/%d: %w", m.component, m.version, err)
		}
		return nil
	}
	if schemaOnly(m) {
		ctx = withoutSQLiteSession(ctx)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := applySQLiteMigration(ctx, tx, m); err != nil {
		tx.Rollback()
		return fmt.Errorf("migration %s/%d: %w", m.component, m.version, err)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if debug {
		log.Debug("store: applied migration", "dialect", "sqlite", "component", m.component, "version", m.version, "duration", time.Since(stepStart))
	}
	return nil
}

// analyseNewIndexes gives planner statistics to indexes a migration just
// created on tables that already have them. Without statistics such an
// index carries SQLite's default estimates beside analysed siblings and can
// look far more selective than it is: catalog/26's type-prefixed index drew
// a later per-show backfill into scanning every episode for each show (ten
// minutes on a 270k-title library). Only those indexes are analysed. Use
// complete statistics: a 1000-row sample estimated just 1001 rows per media
// type on a 285k-title catalogue, making the planner scan all seasons instead
// of using its per-show index. A fresh database has no statistics; every index is then
// estimated alike and nothing is analysed. Statistics that count no rows
// are no statistics either, nor is a targeted ANALYZE of a partial index
// alone (such as catalog_unicode_fold) whole-table statistics.
func analyseNewIndexes(ctx context.Context, tx *sql.Tx) error {
	var stats int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_schema WHERE name='sqlite_stat1'`).Scan(&stats); err != nil || stats == 0 {
		return err
	}
	// Only look up whole-table statistics on tables with a missing index.
	rows, err := tx.QueryContext(ctx, `WITH missing AS MATERIALIZED (
		SELECT tbl_name, name FROM main.sqlite_schema WHERE type='index'
		AND name NOT IN (SELECT idx FROM main.sqlite_stat1 WHERE idx IS NOT NULL)
	)
	SELECT m.tbl_name, m.name, i.partial FROM missing m
	CROSS JOIN pragma_index_list(m.tbl_name, 'main') i
	WHERE i.name = m.name
		AND m.tbl_name IN (
			SELECT s.tbl FROM main.sqlite_stat1 s
			WHERE s.tbl IN (SELECT tbl_name FROM missing)
			  AND CAST(s.stat AS INTEGER) > 0
			  AND (s.idx IS NULL OR s.idx = s.tbl OR EXISTS (
				SELECT 1 FROM pragma_index_list(s.tbl, 'main') existing
				WHERE existing.partial = 0 AND existing.name = s.idx
			  ))
		)`)
	if err != nil {
		return err
	}
	type index struct {
		table, name string
		partial     bool
	}
	var missing []index
	for rows.Next() {
		var idx index
		if err := rows.Scan(&idx.table, &idx.name, &idx.partial); err != nil {
			rows.Close()
			return err
		}
		missing = append(missing, idx)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	// An earlier migration can empty a table while its existing statistics
	// still claim it has rows. ANALYZE writes no entry for an empty full
	// index but still reloads the database's statistics on this connection.
	// Check each affected table once in this transaction. A partial index
	// can record zero, so let SQLite analyse it even on an empty table.
	hasRows := make(map[string]bool)
	var names []string
	for _, idx := range missing {
		if !idx.partial {
			populated, checked := hasRows[idx.table]
			if !checked {
				query := `SELECT EXISTS(SELECT 1 FROM main.` + quoteIdent(idx.table) + ` NOT INDEXED)`
				if err := tx.QueryRowContext(ctx, query).Scan(&populated); err != nil {
					return err
				}
				hasRows[idx.table] = populated
			}
			if !populated {
				continue
			}
		}
		names = append(names, idx.name)
	}
	if len(names) == 0 {
		return nil
	}
	var limit int
	if err := tx.QueryRowContext(ctx, `PRAGMA analysis_limit`).Scan(&limit); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `PRAGMA analysis_limit=0`); err != nil {
		return err
	}
	for _, n := range names {
		if _, err := tx.ExecContext(ctx, `ANALYZE `+quoteIdent(n)); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `PRAGMA analysis_limit=`+strconv.Itoa(limit))
	return err
}

// AppliedMigrations returns the recorded (component -> highest version).
func AppliedMigrations(ctx context.Context, db *sql.DB) (map[string]int, error) {
	return appliedMigrations(ctx, db)
}

func appliedMigrations(ctx context.Context, q queryer) (map[string]int, error) {
	rows, err := q.QueryContext(ctx, `SELECT component, MAX(version) FROM schema_migrations GROUP BY component`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var c string
		var v int
		if err := rows.Scan(&c, &v); err != nil {
			return nil, err
		}
		out[c] = v
	}
	return out, rows.Err()
}

// RetryOptions configure OpenWithRetry. Zero durations take the defaults
// in parentheses.
type RetryOptions struct {
	MinBackoff time.Duration // first wait (1s), doubling
	MaxBackoff time.Duration // longest wait (30s)
	// OnRetry is called before every wait with the failed attempt's error
	// (attempt counts from 1).
	OnRetry func(attempt int, wait time.Duration, err error)
}

// OpenWithRetry is OpenWith that keeps retrying a PostgreSQL database that
// cannot be reached (refused, timed out, shutting down), with backoff,
// until it opens or ctx ends. It gives up at once on errors retrying cannot
// fix: an invalid URL, failed authentication, a database that does not
// exist, an unsupported server or a failing migration. A deadlock (40P01)
// is retried too: PostgreSQL rolled the open's transaction back, and the
// work it deadlocked with (an index build of another node, say) ends. SQLite
// is opened once, as by OpenWith.
func OpenWithRetry(ctx context.Context, o Options, r RetryOptions) (*sql.DB, Dialect, error) {
	if r.MinBackoff <= 0 {
		r.MinBackoff = time.Second
	}
	if r.MaxBackoff < r.MinBackoff {
		r.MaxBackoff = max(30*time.Second, r.MinBackoff)
	}
	wait := r.MinBackoff
	for attempt := 1; ; attempt++ {
		db, d, err := OpenWith(ctx, o)
		retry := IsUnavailable(err) || errors.Is(err, ErrMigrationDeferred) || postgresDeadlock(err)
		if err == nil || d != Postgres || IsPermanent(err) || !retry {
			return db, d, err
		}
		if ctx.Err() != nil {
			return nil, d, err
		}
		if r.OnRetry != nil {
			r.OnRetry(attempt, wait, err)
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, d, fmt.Errorf("%w (gave up waiting for the database: %v)", err, ctx.Err())
		case <-t.C:
		}
		wait = min(wait*2, r.MaxBackoff)
	}
}
