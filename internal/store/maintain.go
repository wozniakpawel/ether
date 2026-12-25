package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// journalSizeLimit is the WAL budget of bulk writers (WaitWALBudget), and the size
// over which the runtime checkpointer truncates the file.
const journalSizeLimit = 64 << 20

// retainedWAL is how much of a used-up WAL SQLite keeps when the next writer begins
// it from the top. Frames don't end where the system's pages do, so writing over an
// old one reads its page from the disk first if it is no longer in memory. With 64 MB
// kept, a commit on a busy hard disk stood in line once for every page it wrote. A
// file that grows reads nothing.
const retainedWAL = 1 << 20

// upkeepSpaceLimit is how long one pass may return free pages: at the 50 MB/s
// its steps and pauses allow, 90 GB.
var upkeepSpaceLimit = 30 * time.Minute

// Maintain is Upkeep and then a check of the whole database.
func Maintain(ctx context.Context, db *sql.DB) error {
	if err := Upkeep(ctx, db); err != nil {
		return err
	}
	res, err := CheckDatabase(ctx, db, DefaultCheckLimits)
	if err != nil {
		return fmt.Errorf("integrity check: %w", err)
	}
	if !res.OK {
		return &CorruptionError{Integrity: res}
	}
	return nil
}

// Upkeep is the periodic (daily) upkeep for a long-running database: it
// returns free pages beyond a small reuse slack to the filesystem in short
// incremental_vacuum steps (ReleaseFreePages), PASSIVE-checkpoints the WAL, then refreshes
// query-planner statistics. It never runs a full VACUUM, which rewrites the
// whole file under the write lock; legacy conversion requires a separately coordinated generation transition.
//
// On PostgreSQL the server manages its own WAL and autovacuum; Upkeep only
// refreshes planner statistics with ANALYZE. SKIP_LOCKED passes over a
// table it cannot lock at once, such as one an index is being built on
// (CREATE INDEX CONCURRENTLY): an ANALYZE that waited for it would hold a
// snapshot the build waits for, and PostgreSQL would end one of them as a
// deadlock. It also passes over a table autovacuum is processing at that
// moment, where a waiting ANALYZE used to have autovacuum cancelled and then
// analyzed the table itself; autovacuum analyzes such a table on its own.
// Stale statistics on one table for a day can come from either. Autovacuum,
// or the next day's pass, analyzes that table.
func Upkeep(ctx context.Context, db *sql.DB) error {
	if DialectOf(db) == Postgres {
		if _, err := db.ExecContext(ctx, `ANALYZE (SKIP_LOCKED)`); err != nil {
			return fmt.Errorf("analyze: %w", err)
		}
		return nil
	}
	// Returning pages waits while a long read keeps the WAL over its budget
	// (WaitWALBudget). What is left is returned by the next pass.
	space, stop := context.WithTimeout(ctx, upkeepSpaceLimit)
	released, err := ReleaseFreePages(space, db)
	late := space.Err() != nil && ctx.Err() == nil && !IsCorrupt(err)
	stop()
	switch {
	case late:
		storeLog().Info("store: stopped returning free pages for now; the next maintenance goes on", "limit", upkeepSpaceLimit, "released_pages", released)
	case err != nil:
		return err
	}
	// PASSIVE never takes the strong checkpoint writer lock. Idle observations
	// cannot safely authorize TRUNCATE on a live pool.
	if err := Checkpoint(ctx, db, false); err != nil {
		return err
	}
	// Never PRAGMA optimize itself: it samples (RefreshStatistics).
	if _, err := RefreshStatistics(ctx, db); err != nil {
		return fmt.Errorf("planner statistics: %w", err)
	}
	return nil
}
