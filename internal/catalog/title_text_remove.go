package catalog

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// Text in a language stays useful only while a viewer reads that language.
// When the last one leaves it, its rows go: a few thousand a statement, with
// a pause between, so that no writer waits behind the whole language.
//
// The removal runs where the fill does, on the leader, and is woken with it
// when a choice changes on any node. It keeps no state. A pass asks the
// table which languages it holds and the database which ones viewers read,
// so a removal that was stopped, by the service ending or by an error, goes
// on with the next pass or the next start. Before every statement it asks
// again who reads the language, and stops when somebody does.
//
// The server's own language is never removed, and nothing is while the
// viewers' choices cannot be read.
const (
	titleTextRemoveChunk = 2000
	titleTextRemovePause = 500 * time.Millisecond
)

// SetViewerLanguagesRead names the read of the languages viewers read beyond
// the server's that the removal trusts: from the database, and failing when
// it cannot tell. Nil, the default, removes nothing.
func (c *Catalog) SetViewerLanguagesRead(read func(context.Context) ([]string, error)) {
	c.titleText.read.Store(&read)
}

func (c *Catalog) titleTextRemovalLoop(ctx context.Context) {
	c.titleText.init()
	for ctx.Err() == nil {
		wait := titleTextIdle
		if err := c.removeUnreadTitleTexts(ctx); err != nil && ctx.Err() == nil {
			wait = titleTextRetry
			c.log.Warn("catalog: removing text in languages no viewer reads", "retry_in", wait, "err", err)
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
		case <-timer.C:
		case <-c.titleText.unread:
		}
		timer.Stop()
	}
}

// titleTextRead reports whether language is one whose text is kept: the
// server's own, or one of read, the languages viewers read.
func (c *Catalog) titleTextRead(language string, read []string) bool {
	return strings.EqualFold(language, strings.TrimSpace(c.config().Language)) ||
		slices.ContainsFunc(read, func(tag string) bool { return strings.EqualFold(tag, language) })
}

// removeUnreadTitleTexts is one pass: it removes the text of every stored
// language no viewer reads.
func (c *Catalog) removeUnreadTitleTexts(ctx context.Context) error {
	fn := c.titleText.read.Load()
	if fn == nil || *fn == nil {
		return nil
	}
	read, err := (*fn)(ctx)
	if err != nil {
		return err
	}
	db := store.WorkDB(ctx, c.db)
	// The stored languages, one index seek each: the table may be large, and
	// its key begins with the language.
	for language := ""; ; {
		err := db.QueryRowContext(ctx, `SELECT language FROM title_text WHERE language>? ORDER BY language LIMIT 1`, language).Scan(&language)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if c.titleTextRead(language, read) {
			continue
		}
		if err := c.removeTitleTexts(ctx, db, language, *fn); err != nil {
			return err
		}
	}
}

// removeTitleTexts removes the rows of one language, a chunk a statement,
// until none is left, ctx ends or a viewer reads the language again.
func (c *Catalog) removeTitleTexts(ctx context.Context, db *sql.DB, language string, read func(context.Context) ([]string, error)) error {
	s := &c.titleText
	chunk, pause := int64(titleTextRemoveChunk), sleepCtx
	if s.removeChunk > 0 {
		chunk = int64(s.removeChunk)
	}
	if s.removePause != nil {
		pause = s.removePause
	}
	write := ctx
	if store.SQLiteBackgroundWriter(ctx) {
		write = store.BulkMaintenanceWrite(ctx)
	}
	var removed int64
	defer func() {
		if removed == 0 {
			return
		}
		// Names went: every node reads the names it searches again.
		c.titleTextChanged(true)
		c.log.Info("catalog: removed text in a language no viewer reads", "language", language, "rows", removed)
	}()
	for {
		// A viewer may have chosen the language since the last statement.
		now, err := read(ctx)
		if err != nil || c.titleTextRead(language, now) {
			return err
		}
		result, err := db.ExecContext(write, `DELETE FROM title_text WHERE language=? AND key IN (
			SELECT key FROM title_text WHERE language=? ORDER BY key LIMIT ?)`, language, language, chunk)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		removed += n
		if n < chunk {
			return nil
		}
		if !pause(ctx, titleTextRemovePause) {
			return ctx.Err()
		}
		// A long read pins SQLite's WAL: wait for it, as store.PruneBatched does.
		if err := store.WaitWALBudget(ctx, db); err != nil {
			return err
		}
	}
}
