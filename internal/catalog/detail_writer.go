package catalog

import (
	"context"
	"database/sql"
	"slices"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Detail fills arrive in clumps (WarmDetails keeps eight fetches in flight,
// a Home build hydrates a page of titles), and a transaction per title
// rewrote the same shared index pages over and over: on the lab catalogue
// each page a fill touched was written about five times. Detail writes are
// group-committed: one that finds no flush running commits at once (no
// added latency), and those that arrive while a flush runs commit together
// as soon as it ends. A failed group is retried title by title so one bad
// title fails only its own write.
type detailWrites struct {
	mu       sync.Mutex
	pending  []detailWrite
	flushing bool
}

type detailWrite struct {
	ctx  context.Context // the writer's, for its values (query stats)
	item upsertItem
	// extra is written after the title commits, as summaries (the
	// recommendations a detail fetch carried), before the writer returns;
	// a failure of extra never fails item.
	extra *detailExtra
	done  chan error
}

// detailExtra is more writes that follow a detail write.
type detailExtra struct {
	items []upsertItem
	after func(context.Context, *sql.Tx) error
}

// writeDetail stores one fetched title, batched with concurrent detail
// writes. It returns once the title's transaction committed (or failed).
func (c *Catalog) writeDetail(ctx context.Context, t core.Title, o upsertOpts, extra ...*detailExtra) error {
	w := detailWrite{ctx: ctx, item: upsertItem{t: t, o: o}, done: make(chan error, 1)}
	if len(extra) > 0 {
		w.extra = extra[0]
	}
	dw := &c.detailWrites
	dw.mu.Lock()
	start := !dw.flushing
	if start && !c.beginBackground() {
		dw.mu.Unlock()
		return sql.ErrConnDone
	}
	dw.pending = append(dw.pending, w)
	dw.flushing = true
	dw.mu.Unlock()
	if start {
		go c.flushDetailsLoop()
	}
	select {
	case err := <-w.done:
		return err
	case <-ctx.Done():
		// The write goes ahead; the caller stops waiting for it.
		return ctx.Err()
	}
}

func (c *Catalog) flushDetailsLoop() {
	defer c.background.Done()
	dw := &c.detailWrites
	for {
		dw.mu.Lock()
		if len(dw.pending) == 0 {
			dw.flushing = false
			dw.mu.Unlock()
			return
		}
		batch := takeDetailBatch(&dw.pending)
		dw.mu.Unlock()
		c.flushDetails(batch)
	}
}

// takeDetailBatch removes the next group from pending. A group runs with its
// first writer's context, so it holds one kind of writer only: the writes a
// request waits for, which go first, or the writes of background refreshes,
// which queue at the write gate behind foreground writers.
func takeDetailBatch(pending *[]detailWrite) []detailWrite {
	background := true
	for _, w := range *pending {
		if !store.SQLiteBackgroundWriter(w.ctx) {
			background = false
			break
		}
	}
	var batch []detailWrite
	rest := (*pending)[:0]
	for _, w := range *pending {
		if len(batch) < detailWriteRows && store.SQLiteBackgroundWriter(w.ctx) == background {
			batch = append(batch, w)
		} else {
			rest = append(rest, w)
		}
	}
	clear((*pending)[len(rest):])
	*pending = rest
	return batch
}

func (c *Catalog) flushDetails(batch []detailWrite) {
	if len(batch) == 0 {
		return
	}
	// Not cancelled with any one caller: a cancelled request must not fail
	// the others' writes. Catalogue shutdown still releases its workers and
	// their store access. The first writer's values (its routing and query
	// stats) see the batch's work.
	ctx, cancel := c.shutdownContext(batch[0].ctx)
	defer cancel()
	var flush func([]detailWrite)
	flush = func(ws []detailWrite) {
		items := make([]upsertItem, len(ws))
		for i, w := range ws {
			items[i] = w.item
		}
		err := c.upsertItems(ctx, items)
		if err != nil && len(ws) > 1 && ctx.Err() == nil {
			// upsertTx has rolled back and released admission before
			// this split. Never replay a partially committed group.
			n := len(ws) / 2
			flush(ws[:n])
			flush(ws[n:])
			return
		}
		// A failed primary write is reported; it is never counted as a
		// successful touch or silently discarded.
		if err != nil {
			for _, w := range ws {
				w.done <- err
			}
			return
		}
		for _, w := range ws {
			if w.item.t.Type == core.TypeShow {
				signalHydrationPublication(w.ctx)
			}
		}
		// The recommendations follow as summaries, in transactions sized
		// like any summary write, so a title's hold does not carry a few
		// dozen more rows. Each list row commits after its titles, and
		// the callers return once they are stored, as when they shared
		// the title's transaction.
		var extra []upsertItem
		var after []func(context.Context, *sql.Tx) error
		for _, w := range ws {
			if w.extra != nil {
				extra = append(extra, w.extra.items...)
				if w.extra.after != nil {
					after = append(after, w.extra.after)
				}
			}
		}
		if len(extra) > 0 || len(after) > 0 {
			if err := c.upsertSummaryChunks(ctx, extra, after...); err != nil && ctx.Err() == nil {
				c.log.Debug("catalog: detail recommendations not stored", "err", err)
			}
		}
		for _, w := range ws {
			w.done <- nil
		}
	}
	flush(batch)
}

// upsertSeasonRows publishes provider season payloads in short transactions.
// In particular guest-star credits must not hold the sole writer for an entire
// long anime season. Each fixed-size chunk commits before the next starts.
func (c *Catalog) upsertSeasonRows(ctx context.Context, titles []core.Title, o upsertOpts) error {
	return c.upsertSeasonChunks(ctx, titles, o, nil, nil)
}

// Lock every batch title and its show parents before any statement can take
// a credit, step-aside version or projection lock.
func lockUpsertShows(ctx context.Context, tx *sql.Tx, items []upsertItem, aliases sourceAliasLocks) error {
	if len(aliases) == 0 && len(items) == 0 {
		return nil
	}
	if len(aliases) > 0 {
		if err := beginAliasLockSnapshot(ctx, tx); err != nil {
			return err
		}
	}
	var shows, children []int64
	keys := aliases.appendKeys(make([]int64, 0, len(items)+len(aliases)))
	for _, item := range items {
		keys = append(keys, int64(item.t.Key))
		switch item.t.Type {
		case core.TypeSeason, core.TypeEpisode:
			if item.t.ShowKey != 0 {
				shows = append(shows, int64(item.t.ShowKey))
			}
			children = append(children, int64(item.t.Key))
		}
	}

	// A row lock cannot cover a first insert. Reserve the keys in the
	// title-match namespace, in numeric key order, before locking rows.
	reserved := append(slices.Clone(keys), shows...)
	slices.Sort(reserved)
	reserved = slices.Compact(reserved)
	for i, key := range reserved {
		reserved[i] = store.LockHash("title-match:" + core.RatingKey(key).String())
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(locks.id)
		FROM unnest(?::bigint[]) WITH ORDINALITY AS locks(id, position)
		ORDER BY locks.position`, reserved); err != nil {
		return err
	}
	_, err := store.LockCatalogueTitles(ctx, tx, keys, shows, children)
	return err
}

func lockTitleBatchShows(ctx context.Context, tx *sql.Tx, keys []core.RatingKey) error {
	if !containsChildTitle(keys) {
		return nil
	}
	titleKeys := make([]int64, 0, len(keys))
	for _, key := range keys {
		titleKeys = append(titleKeys, int64(key))
	}
	_, err := store.LockCatalogueShows(ctx, tx, nil, titleKeys)
	return err
}

func containsChildTitle(keys []core.RatingKey) bool {
	return slices.ContainsFunc(keys, func(key core.RatingKey) bool {
		return key.Kind() == core.KindSeason || key.Kind() == core.KindEpisode
	})
}

func containsMultipleShows(keys []core.RatingKey) bool {
	var first core.RatingKey
	for _, key := range keys {
		if key.Kind() == core.KindShow {
			if first != 0 && first != key {
				return true
			}
			first = key
		}
	}
	return false
}

// execTitleUpdate keeps standalone updates in autocommit unless the write
// includes children or multiple shows and must acquire ordered show locks.
// shows names the parents of children selected by show_key in the update.
func (c *Catalog) execTitleUpdate(ctx context.Context, keys []core.RatingKey, shows []int64, query string, args ...any) (sql.Result, error) {
	db := store.WorkDB(ctx, c.db)
	if store.DialectOf(db) != store.Postgres || (len(shows) == 0 && !containsChildTitle(keys) && !containsMultipleShows(keys)) {
		return db.ExecContext(ctx, query, args...)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	titleKeys := make([]int64, 0, len(keys))
	for _, key := range keys {
		titleKeys = append(titleKeys, int64(key))
	}
	if _, err := store.LockCatalogueShows(ctx, tx, shows, titleKeys); err != nil {
		return nil, err
	}
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return result, tx.Commit()
}

// Keep the publication header with the final chunk. An empty season publishes
// its header on its own.
func (c *Catalog) upsertSeasonChunks(ctx context.Context, titles []core.Title, o upsertOpts, publish *upsertItem, after func(context.Context, *sql.Tx) error) error {
	write := func(ctx context.Context, titles []core.Title, last bool) error {
		items := make([]upsertItem, 0, len(titles)+1)
		for _, t := range titles {
			items = append(items, upsertItem{t: t, o: o})
		}
		if last && publish != nil {
			items = append(items, *publish)
		}
		return c.upsertItems(ctx, items, func(ctx context.Context, tx *sql.Tx) error {
			if err := writeProviderEpisodeAir(ctx, tx, items); err != nil {
				return err
			}
			if last && after != nil {
				return after(ctx, tx)
			}
			return nil
		})
	}
	if len(titles) == 0 && publish != nil {
		return write(ctx, nil, true)
	}
	return c.writePaced(ctx, len(titles), seasonWriteRows, nil, func(ctx context.Context, start, end int) error {
		return write(ctx, titles[start:end], end == len(titles))
	})
}

// writeProviderEpisodeAir keeps the provider date separate from release
// evidence, which may move the playable date ahead of the broadcast.
func writeProviderEpisodeAir(ctx context.Context, tx *sql.Tx, items []upsertItem) error {
	args := make([]any, 0, 2*min(len(items), 500))
	flush := func() error {
		if len(args) == 0 {
			return nil
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO catalog_episode_provider_air(key,air_ts) VALUES `+valueRows(len(args)/2, 2)+`
 ON CONFLICT(key) DO UPDATE SET air_ts=excluded.air_ts
 WHERE catalog_episode_provider_air.air_ts<>excluded.air_ts`, args...)
		args = args[:0]
		return err
	}
	for _, item := range items {
		if !item.o.airDates || (item.t.Type != core.TypeEpisode && item.t.Type != core.TypeSeason) {
			continue
		}
		var stamp int64
		if !item.t.Released.IsZero() {
			stamp = item.t.Released.Unix()
		}
		args = append(args, item.t.Key, stamp)
		if len(args) == 1000 {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	return flush()
}
