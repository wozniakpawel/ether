package newznab

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

// The timeout bounds the send, and the margin allows the response to be
// recorded even when a node is briefly busy finishing the database write.
const budgetLeaseGrace = 15 * time.Second
const defaultBudgetLeaseTimeout = config.MaxIndexerTimeoutSeconds * time.Second

func reapBudgetLeases(ctx context.Context, db *sql.DB, now time.Time) error {
	// The matching provisional charges are excluded from completed usage.
	// Dropping an expired lease is enough to stop it holding capacity.
	// Look first: most runs find nothing expired and should not write.
	var expired bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM newznab_budget_leases WHERE expires_at<=?)`, now.UnixNano()).Scan(&expired); err != nil || !expired {
		return err
	}
	_, err := db.ExecContext(ctx, `DELETE FROM newznab_budget_leases WHERE expires_at<=?`, now.UnixNano())
	return err
}

func (c *Client) reserveDBBudget(ctx context.Context, ep quotaEndpoint, day, kind string, feed bool, timeout time.Duration, check func(budgetSnapshot) error) (func(bool) (bool, error), error) {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var local *sqliteBudgetWrites
	if store.DialectOf(c.db) == store.SQLite {
		local = &c.cacheWriter.budget
		local.mu.Lock()
		defer local.mu.Unlock()
	}
	// Lock this account/day before reading or adding leases. A waiter on
	// another node reads the newly committed leases after taking the lock.
	if _, err := tx.ExecContext(ctx, `INSERT INTO newznab_budget(indexer_id, day) VALUES (?, ?)
		ON CONFLICT(indexer_id, day) DO UPDATE SET day=excluded.day`, ep.id, day); err != nil {
		return nil, err
	}
	now := c.now()
	if _, err := tx.ExecContext(ctx, `DELETE FROM newznab_budget_leases WHERE indexer_id=? AND day=? AND expires_at<=?`,
		ep.id, day, now.UnixNano()); err != nil {
		return nil, err
	}
	// Keep the admission date fixed even if we took the lock at midnight.
	snap, err := readBudgetSnapshotForDay(ctx, tx, ep, day, now)
	if err != nil {
		return nil, err
	}
	if local != nil {
		local.addToSnapshot(ep.id, day, &snap)
	}
	if err := check(snap); err != nil {
		// Keep the cleanup even if the completed usage exhausts the budget.
		if commitErr := tx.Commit(); commitErr != nil {
			return nil, commitErr
		}
		return nil, err
	}
	pending := timeout > 0
	// Save the charge before HTTP can start, along with its provisional
	// offset. A failed counter update rolls back the whole admission.
	if err := writeBudgetCharge(ctx, tx, ep.id, day, kind, feed, 1, store.BoolInt(pending)); err != nil {
		return nil, err
	}
	keep := keepFlight(ctx) && kind == "hit"
	if !pending {
		if keep {
			if _, err := tx.ExecContext(ctx, `UPDATE newznab_budget SET keep_hits=keep_hits+1 WHERE indexer_id=? AND day=?`, ep.id, day); err != nil {
				return nil, err
			}
		}
		return func(sent bool) (bool, error) { return sent, nil }, tx.Commit()
	}
	lease := rand.Text()
	expires := now.Add(max(timeout, defaultBudgetLeaseTimeout) + budgetLeaseGrace)
	if _, err := tx.ExecContext(ctx, `INSERT INTO newznab_budget_leases(id, indexer_id, day, kind, feed, expires_at,keep_hit)
		VALUES (?, ?, ?, ?, ?, ?,?)`, lease, ep.id, day, kind, store.BoolInt(feed), expires.UnixNano(), store.BoolInt(keep)); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return func(sent bool) (bool, error) {
		settle := func(parent context.Context, timeout time.Duration) (bool, error) {
			wctx, cancel := context.WithTimeout(parent, timeout)
			defer cancel()
			billed, err := c.settleBudgetLease(wctx, lease, ep.id, day, kind, feed, sent)
			return billed, withDeadline(wctx, err)
		}
		// A viewer waiting for this answer does not wait for its accounting:
		// the reservation already counts against the budget.
		if !c.playbackAccounting(ctx) {
			return settle(context.WithoutCancel(ctx), 2*time.Second)
		}
		// Use a fresh context. The immediate admission policy must not be
		// inherited by the background settlement retry.
		parent := context.Background()
		if store.DialectOf(c.db) != store.SQLite {
			parent = context.WithoutCancel(ctx) // no such policy; keep the request's query accounting
		}
		billed, err := settle(parent, 250*time.Millisecond)
		if store.IsWriteContention(err) {
			c.queueUsageJob(func(ctx context.Context) error { _, err := settle(ctx, 2*time.Second); return err })
		}
		return billed, err
	}, nil
}

// withDeadline names an ended deadline as the cause of err. Between the last
// statement and the commit database/sql reports only sql.ErrTxDone for it.
func withDeadline(ctx context.Context, err error) error {
	if err == nil || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return err
	}
	return errors.Join(err, context.DeadlineExceeded)
}

func (c *Client) settleBudgetLease(ctx context.Context, lease, id, day, kind string, feed, sent bool) (bool, error) {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	// Take locks in the same order as reserveDBBudget.
	if _, err := tx.ExecContext(ctx, `UPDATE newznab_budget SET day=day WHERE indexer_id=? AND day=?`, id, day); err != nil {
		return false, err
	}
	var keep int
	err = tx.QueryRowContext(ctx, `DELETE FROM newznab_budget_leases WHERE id=? RETURNING keep_hit`, lease).Scan(&keep)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if keep != 0 && sent {
		if _, err := tx.ExecContext(ctx, `UPDATE newznab_budget SET keep_hits=keep_hits+1 WHERE indexer_id=? AND day=?`, id, day); err != nil {
			return false, err
		}
	}
	// A sent request keeps the charge. An unsent request returns it along
	// with its provisional offset.
	if err := writeBudgetCharge(ctx, tx, id, day, kind, feed, -store.BoolInt(!sent), -1); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return sent, nil
}

func writeBudgetCharge(ctx context.Context, tx *sql.Tx, id, day, kind string, feed bool, usedDelta, pendingDelta int) error {
	column := "hits"
	if kind == "grab" {
		column = "grabs"
	}
	pending := "pending_" + column
	q := `UPDATE newznab_budget SET ` + column + `=` + column + `+?, ` + pending + `=` + pending + `+?`
	args := []any{usedDelta, pendingDelta}
	if feed {
		q += `, feed_hits=feed_hits+?, pending_feed_hits=pending_feed_hits+?`
		args = append(args, usedDelta, pendingDelta)
	}
	result, err := tx.ExecContext(ctx, q+` WHERE indexer_id=? AND day=?`, append(args, id, day)...)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err == nil && rows != 1 {
		return sql.ErrNoRows
	}
	return err
}
