package catalog

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

const (
	summaryWriteRows = 64
	// backgroundSummaryRows is a background writer's summary chunk on
	// SQLite. Each chunk holds the database's only writer, and a viewer's
	// write (a Play saving its release's Parts) waits for the chunk in
	// progress (#1730). On a slow disk a title takes seconds, so summaryPace
	// makes the chunks there smaller.
	backgroundSummaryRows = 16
	detailWriteRows       = 2
	seasonWriteRows       = 8
	tallyWriteRows        = 2000
	facetWriteRows        = 100
)

func (c *Catalog) runWriteChunk(ctx context.Context, write func(context.Context, *sql.Tx) error) error {
	return c.runWriteChunkWithOptions(ctx, nil, write)
}

func (c *Catalog) runWriteChunkWithOptions(ctx context.Context, opts *sql.TxOptions, write func(context.Context, *sql.Tx) error) error {
	return c.retryCatalogWrite(ctx, func(ctx context.Context) error {
		return c.tryWriteChunk(ctx, opts, write)
	})
}

// catalogWriteAttempts bounds how often one write is retried after its
// transaction was aborted. Each abort means another writer got there first;
// the retry runs only once that writer has finished. A sync's writes are
// not bounded (untilWritten): an abort is never the sync's failure.
const catalogWriteAttempts = 8

// untilWrittenKey marks work whose catalogue writes retry every abort
// until they commit (untilWritten).
type untilWrittenKey struct{}

// untilWritten makes every catalogue write under ctx retry an aborted
// transaction until it commits or ctx ends. A catalogue sync runs so: a
// serialization failure or a deadlock means another writer committed or
// holds the rows, and the retry waits for it (retryCatalogWrite), so a busy
// catalogue slows a sync down and never fails it. Every
// catalogWriteAttempts aborts in a row are logged, so a write that keeps
// meeting others shows.
func untilWritten(ctx context.Context) context.Context {
	return context.WithValue(ctx, untilWrittenKey{}, true)
}

// A deadlock, a serialization failure or a raced insert aborts the
// transaction. Retry only those definite rollbacks since the outcome of a
// connection failure during commit may be unknown.
//
// No timer paces a retry (#1729); an event starts it. The abort means
// another transaction conflicted with this one. A raced insert or a 40001
// comes after that transaction committed. A deadlock victim's survivor
// still holds its locks. So the retry first waits for every catalogue write
// run of this process that was in flight when this one aborted: each run
// signals when its transaction has ended. The retry therefore never meets
// the transaction that aborted it again, and it waits exactly as long as
// that transaction runs, however long that is. A conflict with another
// process's transaction is waited out on the rows themselves: the retry
// blocks on that transaction's locks until it ends. A write nested in
// another catalogue write runs again at once, since its outer transaction
// may hold locks a run it would wait for needs. Key-ordered locks keep
// catalogue writers from deadlocking each other in the first place, so a
// retry is rare. A fixed time budget cancelled healthy writes that were
// queued behind a long one; the caller's context still bounds the whole
// write.
func (c *Catalog) retryCatalogWrite(ctx context.Context, write func(context.Context) error) error {
	ctx, release := withoutProviderBudget(ctx)
	defer release()
	if store.DialectOf(c.db) != store.Postgres {
		return store.GiveWayToSaves(ctx, c.db, write)
	}
	nested := ctx.Value(catalogWriteRunKey{}) != nil
	persistent := ctx.Value(untilWrittenKey{}) != nil
	var err error
	for attempt := 1; ; attempt++ {
		run := c.writeRuns.start()
		err = write(context.WithValue(ctx, catalogWriteRunKey{}, run))
		var overlapped []<-chan struct{}
		if catalogTransactionAborted(err) && !errors.Is(err, errAliasLockScopeChanged) && !nested {
			overlapped = c.writeRuns.others(run)
		}
		c.writeRuns.finish(run)
		if errors.Is(err, errAliasLockScopeChanged) && ctx.Err() == nil {
			// A wider lock set, not a conflict: it does not use an attempt.
			attempt--
			continue
		}
		if !catalogTransactionAborted(err) || ctx.Err() != nil || attempt == catalogWriteAttempts && !persistent {
			return err
		}
		c.abortedWrites.Add(1)
		if attempt%catalogWriteAttempts == 0 {
			c.log.Warn("catalog: write still meets other writers, retrying", "attempts", attempt, "err", err)
		}
		c.log.Debug("catalog: write aborted, retrying", "attempt", attempt, "err", err, "waiting_for", len(overlapped))
		for _, done := range overlapped {
			select {
			case <-done:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
}

// catalogWriteRunKey marks the context of a write run (catalogWriteRuns).
type catalogWriteRunKey struct{}

// catalogWriteRuns tracks the catalogue write runs in flight: one call of a
// retryCatalogWrite write, which begins and ends its own transaction. A
// run's channel closes once that transaction has committed or rolled back.
type catalogWriteRuns struct {
	mu   sync.Mutex
	next uint64
	live map[uint64]chan struct{}
}

func (r *catalogWriteRuns) start() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.live == nil {
		r.live = make(map[uint64]chan struct{})
	}
	r.next++
	r.live[r.next] = make(chan struct{})
	return r.next
}

func (r *catalogWriteRuns) finish(run uint64) {
	r.mu.Lock()
	done := r.live[run]
	delete(r.live, run)
	r.mu.Unlock()
	close(done)
}

// others returns the end signals of every run in flight except run.
func (r *catalogWriteRuns) others(run uint64) []<-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]<-chan struct{}, 0, len(r.live))
	for id, done := range r.live {
		if id != run {
			out = append(out, done)
		}
	}
	return out
}

func catalogTransactionAborted(err error) bool {
	if errors.Is(err, errAliasLockScopeChanged) || errors.Is(err, errTitleInsertRaced) {
		return true
	}
	var pgErr interface{ SQLState() string }
	if !errors.As(err, &pgErr) {
		return false
	}
	switch pgErr.SQLState() {
	case "40001", "40P01":
		return true
	default:
		return false
	}
}

func (c *Catalog) tryWriteChunk(ctx context.Context, opts *sql.TxOptions, write func(context.Context, *sql.Tx) error) error {
	tx, err := store.WorkDB(ctx, c.db).BeginTx(ctx, opts)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if held, ok := ctx.Value(writeHeldKey{}).(*time.Duration); ok {
		began := time.Now()
		defer func() { *held += time.Since(began) }()
	}
	if err := write(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

// writeHeldKey holds the *time.Duration to which a chunk's transactions add how
// long they held the writer, those that gave way included.
type writeHeldKey struct{}

// summaryPace is how many titles a chunk takes on this disk at most: 0 until
// one held SQLite's writer for longer than syncWriteHold. Then the next chunks,
// whoever writes them, are halves of it, down to one title, so that their few
// statements stay prepared. They grow again when the disk keeps up.
type summaryPace struct{ rows atomic.Int64 }

func (p *summaryPace) limit(rows int) int {
	if most := int(p.rows.Load()); most > 0 {
		return min(most, rows)
	}
	return rows
}

func (p *summaryPace) note(titles int, held time.Duration) {
	most := int(p.rows.Load())
	switch {
	case held > syncWriteHold:
		most = titles
		for most > 1 && held > syncWriteHold {
			most, held = most/2, held/2
		}
	case most > 0 && held < syncWriteHold/4 && titles >= most:
		if most *= 2; most > summaryWriteRows {
			most = 0
		}
	default:
		return
	}
	p.rows.Store(int64(most))
}

// writePaced writes count titles in chunks of at most rows. Before one it calls
// next, if set.
func (c *Catalog) writePaced(ctx context.Context, count, rows int, next func() error, write func(ctx context.Context, start, end int) error) error {
	sqlite := store.DialectOf(c.db) == store.SQLite
	for start, end := 0, 0; start < count; start = end {
		if next != nil {
			if err := next(); err != nil {
				return err
			}
		}
		if !sqlite {
			end = min(start+rows, count)
			if err := write(ctx, start, end); err != nil {
				return err
			}
			continue
		}
		end = min(start+c.summaryPace.limit(rows), count)
		var held time.Duration
		if err := write(context.WithValue(ctx, writeHeldKey{}, &held), start, end); err != nil {
			return err
		}
		c.summaryPace.note(end-start, held)
	}
	return nil
}

func (c *Catalog) writeSummaryChunks(ctx context.Context, count int, write func(ctx context.Context, start, end int) error) error {
	ctx, release := withoutProviderBudget(ctx)
	defer release()
	rows := summaryWriteRows
	if store.SQLiteBackgroundWriter(ctx) && store.DialectOf(c.db) == store.SQLite {
		rows = backgroundSummaryRows
	}
	var next func() error
	if small := ctx.Value(chartWriteKey{}) != nil && count <= trendPoolSize; count > 1 && !small {
		next = func() error { return store.WaitWALBudget(ctx, c.db) }
	}
	return c.writePaced(ctx, count, rows, next, write)
}

// chartWriteKey marks the write of one trending chart: at most trendPoolSize
// titles, for each of the four charts at most once in trendRefresh. It keeps
// its background rank but does not wait for the WAL to be emptied. During the
// copy of the database from before an upgrade that can take half an hour, and
// everything that shows a chart would wait for it.
type chartWriteKey struct{}

// providerBudgetKey holds the context a provider budget was set on
// (withProviderBudget).
type providerBudgetKey struct{}

// withProviderBudget bounds the provider requests of work under ctx by d:
// a TMDB fetch that hangs ends there. Its catalogue writes do not inherit
// that deadline (withoutProviderBudget): a write that starts commits, or
// ends with ctx itself, so a slow write shows as slow instead of as a
// timeout that throws away what the fetch brought. ctx's own cancellation
// (shutdown, an owner's cancel) still ends both.
func withProviderBudget(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	parent, _ := ctx.Value(providerBudgetKey{}).(context.Context)
	if parent == nil {
		parent = ctx
	}
	timed, cancel := context.WithTimeout(ctx, d)
	return context.WithValue(timed, providerBudgetKey{}, parent), cancel
}

// withoutProviderBudget is ctx for a catalogue write: the values of ctx,
// the cancellation of the context its provider budget was set on, and no
// budget deadline. Without a provider budget it is ctx.
func withoutProviderBudget(ctx context.Context) (context.Context, context.CancelFunc) {
	parent, ok := ctx.Value(providerBudgetKey{}).(context.Context)
	if !ok || parent == nil {
		return ctx, func() {}
	}
	write, cancel := context.WithCancel(context.WithValue(context.WithoutCancel(ctx), providerBudgetKey{}, nil))
	stop := context.AfterFunc(parent, cancel)
	if parent.Err() != nil {
		cancel() // AfterFunc's call runs in a goroutine of its own
	}
	return write, func() {
		stop()
		cancel()
	}
}
