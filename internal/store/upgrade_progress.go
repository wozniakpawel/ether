package store

import (
	"context"
	"database/sql"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"weak"
)

// upgradeTally counts the parts of a PostgreSQL upgrade that finish after
// the server listens: the migrations RunDeferredPostgresIndexes found
// unrecorded when it started, and the fills a component reports with
// TrackUpgradeWork. SQLite keeps no tally. The steps of its online upgrade
// are the parts.
type upgradeTally struct {
	steps, done atomic.Int64
	// failed is what the migration RunDeferredPostgresIndexes is finishing
	// failed with at its last attempt, "component/version: cause". It is nil
	// while that migration has not failed.
	failed atomic.Pointer[string]
	// step is what RunDeferredPostgresIndexes is working on now, nil
	// between migrations.
	step atomic.Pointer[UpgradeStep]
	// pgBuilds counts RunDeferredPostgresIndexes's index builds
	// (OnlineIndexBuilds): PostgreSQL has no writer gate to count them.
	pgBuilds indexBuildCounts
}

// The kinds of work an UpgradeStep does.
const (
	// UpgradeIndex builds an index, Index when known, or waits for it.
	UpgradeIndex = "index"
	// UpgradeIndexDrop removes an index the upgrade no longer uses.
	UpgradeIndexDrop = "index_drop"
	// UpgradeBackfill rewrites stored rows a chunk at a time.
	UpgradeBackfill = "backfill"
	// UpgradeMigration changes the schema or rows in one go.
	UpgradeMigration = "migration"
	// UpgradeRepair tidies up what the upgrade's migrations queued.
	UpgradeRepair = "repair"
	// UpgradeTableRebuild copies Table beside itself with its new indexes,
	// a chunk at a time, and swaps the copy in.
	UpgradeTableRebuild = "table_rebuild"
)

// UpgradeStep is what the part of an upgrade that finishes after the server
// listens is doing now. The zero value means it is between steps.
type UpgradeStep struct {
	// Migration is the step, "component/version".
	Migration string
	// Activity is the kind of work: UpgradeIndex, UpgradeIndexDrop,
	// UpgradeTableRebuild, UpgradeBackfill, UpgradeMigration or
	// UpgradeRepair.
	Activity string
	// Index is the index the step builds, removes or waits for, if any.
	Index string
	// Table is the table an UpgradeTableRebuild rebuilds.
	Table      string
	Started    time.Time
	Progress   *UpgradeStepProgress
	WaitingWAL bool
	// ViewersUntil is set while an index waits until nobody is watching, to when
	// it is built anyway.
	ViewersUntil time.Time
}

var upgradeTallies sync.Map // weak.Pointer[sql.DB] -> *upgradeTally

func upgradeTallyOf(db *sql.DB) *upgradeTally {
	key := weak.Make(db)
	if v, ok := upgradeTallies.Load(key); ok {
		return v.(*upgradeTally)
	}
	v, loaded := upgradeTallies.LoadOrStore(key, &upgradeTally{})
	if !loaded {
		runtime.AddCleanup(db, func(k weak.Pointer[sql.DB]) {
			upgradeTallies.Delete(k)
		}, key)
	}
	return v.(*upgradeTally)
}

// UpgradeProgress is how far the part of db's upgrade that finishes after
// the server listens has come, for the console to show. It reads no rows.
// On SQLite it is OnlineUpgrade. On PostgreSQL it counts what this process
// found left to do since it started, whichever node does the work.
func UpgradeProgress(ctx context.Context, db *sql.DB) OnlineUpgradeStatus {
	if db == nil {
		return OnlineUpgradeStatus{}
	}
	if DialectOf(db) != Postgres {
		status := OnlineUpgrade(ctx, db)
		if status.Pending() && !status.Snapshot {
			if p := onlineUpgradeOf(ctx, db); p != nil {
				status.LongestEstimate = p.longestEstimate(db, time.Now())
			}
		}
		return status
	}
	v, ok := upgradeTallies.Load(weak.Make(db))
	if !ok {
		return OnlineUpgradeStatus{}
	}
	tally := v.(*upgradeTally)
	// A part is counted before it can finish, so done is read first.
	done := tally.done.Load()
	status := OnlineUpgradeStatus{Steps: int(tally.steps.Load()), Done: int(done)}
	if failed := tally.failed.Load(); failed != nil {
		status.Failed = []string{*failed}
	}
	if step := tally.step.Load(); step != nil {
		status.Working, status.Step = step.Migration, *step
	}
	return status
}

// TrackUpgradeWork counts one more part of db's upgrade that is finishing
// after the server listens, for UpgradeProgress. The caller runs finished
// once when that part is complete. It does nothing on SQLite.
func TrackUpgradeWork(db *sql.DB) (finished func()) {
	if db == nil || DialectOf(db) != Postgres {
		return func() {}
	}
	tally := upgradeTallyOf(db)
	tally.steps.Add(1)
	var once sync.Once
	return func() { once.Do(func() { tally.done.Add(1) }) }
}

// recordedMigrations is every migration db has a receipt for.
func recordedMigrations(ctx context.Context, db Querier) (map[migrationVersion]bool, error) {
	rows, err := db.QueryContext(ctx, `SELECT component, version FROM schema_migrations`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	recorded := map[migrationVersion]bool{}
	for rows.Next() {
		var m migrationVersion
		if err := rows.Scan(&m.component, &m.version); err != nil {
			return nil, err
		}
		recorded[m] = true
	}
	return recorded, rows.Err()
}
