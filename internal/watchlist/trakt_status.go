package watchlist

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const traktStatusTable = "watchlist_trakt_status"

func init() {
	store.Register(traktStatusTable, 1, `
CREATE TABLE watchlist_trakt_status(
	user_id INTEGER PRIMARY KEY, write_error TEXT NOT NULL DEFAULT '',
	write_error_at INTEGER NOT NULL DEFAULT 0, list_full INTEGER NOT NULL DEFAULT 0
);
`)
	store.RegisterViewerTable(traktStatusTable, traktStatusTable, "user_id", store.ViewerMergeDrop)
}

// traktStatus is the outcome of the last watchlist write Ether sent to a
// viewer's Trakt account.
type traktStatus struct {
	// Full is set when Trakt refused a write because the account is at its
	// list limit, until a later write for the viewer succeeds.
	Full         bool
	WriteError   string
	WriteErrorAt time.Time
}

func (s *Service) traktStatus(ctx context.Context, userID int64) (traktStatus, error) {
	var st traktStatus
	var at int64
	err := s.db.QueryRowContext(ctx, `SELECT list_full,write_error,write_error_at FROM watchlist_trakt_status WHERE user_id=?`, userID).
		Scan(&st.Full, &st.WriteError, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return st, nil
	}
	if st.WriteError != "" && at > 0 {
		st.WriteErrorAt = time.Unix(at, 0).UTC()
	}
	return st, err
}

// traktWritesOn reports whether Ether writes watchlist changes to Trakt at
// all: only while the household "Trakt watchlists" source is on.
func (s *Service) traktWritesOn(ctx context.Context) (bool, error) {
	cfg, err := s.settings(ctx)
	return err == nil && cfg.Trakt, err
}

// recordTraktWrite keeps the outcome of the latest write and reports whether
// the viewer's Trakt watchlist is now marked full, and whether this write
// cleared the mark. A nil error clears both the failure and the mark; a
// refusal at the account limit sets the mark; any other failure keeps
// whatever mark was there.
func (s *Service) recordTraktWrite(ctx context.Context, userID int64, writeErr error) (full, cleared bool) {
	var err error
	switch {
	case writeErr == nil:
		var wasFull bool
		err = s.db.QueryRowContext(ctx, `SELECT list_full FROM watchlist_trakt_status WHERE user_id=?`, userID).Scan(&wasFull)
		if errors.Is(err, sql.ErrNoRows) {
			return false, false
		}
		if err == nil {
			var res sql.Result
			res, err = s.db.ExecContext(ctx, `UPDATE watchlist_trakt_status SET write_error='',write_error_at=0,list_full=0
				WHERE user_id=? AND (write_error<>'' OR list_full<>0)`, userID)
			if err == nil && wasFull {
				var n int64
				n, err = res.RowsAffected()
				cleared = n == 1
			}
		}
	case errors.Is(writeErr, core.ErrTraktWatchlistFull):
		full = true
		_, err = s.db.ExecContext(ctx, `INSERT INTO watchlist_trakt_status(user_id,write_error,write_error_at,list_full) VALUES(?,?,?,1)
			ON CONFLICT(user_id) DO UPDATE SET write_error=excluded.write_error,write_error_at=excluded.write_error_at,list_full=1`,
			userID, writeErr.Error(), s.o.Now().Unix())
	default:
		err = s.db.QueryRowContext(ctx, `INSERT INTO watchlist_trakt_status(user_id,write_error,write_error_at) VALUES(?,?,?)
			ON CONFLICT(user_id) DO UPDATE SET write_error=excluded.write_error,write_error_at=excluded.write_error_at
			RETURNING list_full`, userID, writeErr.Error(), s.o.Now().Unix()).Scan(&full)
	}
	if err != nil {
		s.o.Logger.Warn("watchlist could not record the Trakt write outcome", "user", userID, "err", err)
	}
	return full, cleared
}

// traktPendingMax bounds how many adds a viewer can have waiting for Trakt
// while their Trakt watchlist is full. Each title waits once: a newer change
// to it replaces the waiting one, so removing a title cancels its waiting
// add. Removals never take an add's slot: they can only free room, and
// while the list is full one waits only for a title on Trakt
// (traktRemovalWaits).
var traktPendingMax = 1000

// traktQueueRoom reports whether an add of key can wait for the viewer's
// Trakt watchlist: always while the list is not full or when an add of key
// already waits, otherwise while fewer than traktPendingMax adds wait.
func traktQueueRoom(ctx context.Context, tx *sql.Tx, uid int64, key core.RatingKey) (bool, error) {
	var full bool
	err := tx.QueryRowContext(ctx, `SELECT list_full FROM watchlist_trakt_status WHERE user_id=?`, uid).Scan(&full)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !full) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	var waiting, count int
	err = tx.QueryRowContext(ctx, `SELECT COUNT(CASE WHEN item_key=? THEN 1 END),COUNT(*) FROM watchlist_trakt_writes WHERE user_id=? AND add_title=1`, key, uid).
		Scan(&waiting, &count)
	return err == nil && (waiting > 0 || count < traktPendingMax), err
}
