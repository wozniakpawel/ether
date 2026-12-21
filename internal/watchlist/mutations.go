package watchlist

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	traktWritesTable = "watchlist_trakt_writes"
	manualWrite      = "manual"
)

func init() {
	store.Register(traktWritesTable, 1, `
CREATE TABLE watchlist_trakt_writes(
	user_id INTEGER NOT NULL, item_key INTEGER NOT NULL, source TEXT NOT NULL,
	title TEXT NOT NULL, add_title INTEGER NOT NULL, revision TEXT NOT NULL,
	lease TEXT NOT NULL DEFAULT '', lease_until INTEGER NOT NULL DEFAULT 0,
	last_attempt INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(user_id,item_key)
);
CREATE INDEX watchlist_trakt_writes_retry ON watchlist_trakt_writes(user_id,source,last_attempt,item_key);
`)
	store.RegisterViewerTable(traktWritesTable, traktWritesTable, "user_id", store.ViewerMergeDrop)
}

type traktWriter interface {
	SetWatchlist(ctx context.Context, userID int64, title core.Title, add bool) (bool, error)
}

type MutationSource int

const (
	// MembershipWrite allows removing previously saved items even if they
	// can no longer be looked up in the catalogue.
	MembershipWrite MutationSource = iota
	// CatalogWrite requires a visible catalogue movie or show.
	CatalogWrite
)

type MutationResult struct {
	Saved        bool
	TraktLinked  bool
	TraktPending bool
}

var (
	errInvalidWatchlistTitle = errors.New("invalid title")
	errWatchlistLookup       = errors.New("title lookup failed")
)

// Mutate changes local membership first and attempts delivery of this title
// only. Other imported sources remain authoritative on their next sync.
func (s *Service) Mutate(ctx context.Context, u *core.User, key core.RatingKey, add bool, source MutationSource) (MutationResult, error) {
	var result MutationResult
	if u == nil {
		return result, core.ErrUnauthorized
	}
	// A native personal video has no catalogue identity to put on a watchlist.
	if key.IsLocalFileKey() {
		return result, core.ErrNotFound
	}

	writer, canPush := s.o.Trakt.(traktWriter)
	if canPush {
		on, err := s.traktWritesOn(ctx)
		if err != nil {
			return result, err
		}
		canPush = on
	}
	var title *core.Title
	if add || source == CatalogWrite {
		if s.o.Catalog == nil {
			return result, errWatchlistLookup
		}
		var err error
		title, err = s.o.Catalog.Get(ctx, key)
		if errors.Is(err, core.ErrNotFound) {
			return result, core.ErrNotFound
		}
		if err != nil {
			return result, fmt.Errorf("%w: %w", errWatchlistLookup, err)
		}
		if !s.allowed(ctx, u, title) {
			return result, core.ErrNotFound
		}
		if source == CatalogWrite && !traktTitle(title) {
			return result, errInvalidWatchlistTitle
		}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return result, err
	}
	defer tx.Rollback()

	if !add && source == MembershipWrite && canPush {
		title, err = removalTitle(ctx, tx, u.ID, key)
		if err != nil {
			return result, err
		}
	}
	push := canPush && traktTitle(title)
	if push && !add {
		push, err = traktRemovalWaits(ctx, tx, u.ID, key)
		if err != nil {
			return result, err
		}
	}
	var raw []byte
	if add || push {
		raw, err = json.Marshal(title)
		if err != nil {
			return result, err
		}
	}

	var added bool
	if add {
		added, err = s.storeAdd(ctx, tx, u.ID, manualWrite, key, string(raw))
	} else {
		err = removeMembership(ctx, tx, u.ID, key)
	}
	if err != nil {
		return result, err
	}
	if push && add {
		room, err := traktQueueRoom(ctx, tx, u.ID, key)
		if err != nil {
			return result, err
		}
		if !room {
			// The list is full and traktPendingMax adds already wait: this
			// one stays in Ether only, and a waiting removal of the title is
			// cancelled, leaving it as it is on Trakt.
			s.o.Logger.Warn("watchlist Trakt list full and too many changes waiting, change kept in Ether only", "user", u.ID, "item", key)
			if _, err := tx.ExecContext(ctx, `DELETE FROM watchlist_trakt_writes WHERE user_id=? AND item_key=?`, u.ID, key); err != nil {
				return result, err
			}
			push = false
		}
	}
	var revision string
	if push {
		revision, err = queueTraktWrite(ctx, tx, u.ID, key, manualWrite, string(raw), add)
		if err != nil {
			return result, err
		}
	}
	if err := tx.Commit(); err != nil {
		return result, err
	}
	s.gen.Add(1)
	if added {
		s.queueAdded(u.ID, key)
	}
	if add && s.o.OnAdded != nil {
		s.o.OnAdded()
	}

	result.Saved = add
	if push {
		var pushErr error
		result.TraktLinked, result.TraktPending, pushErr = s.deliverTraktWrite(ctx, writer, u.ID, key, revision)
		if pushErr != nil {
			s.o.Logger.Warn("watchlist Trakt write pending", "user", u.ID, "item", key, "err", pushErr)
		}
	}
	return result, nil
}

func removalTitle(ctx context.Context, tx *sql.Tx, uid int64, key core.RatingKey) (*core.Title, error) {
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT title FROM watchlist_items WHERE user_id=? AND item_key=?
		ORDER BY CASE WHEN source='trakt' THEN 0 ELSE 1 END,source LIMIT 1`, uid, key).Scan(&raw)
	switch {
	case err == nil:
		var title core.Title
		if err := json.Unmarshal([]byte(raw), &title); err == nil {
			return &title, nil
		}
	case !errors.Is(err, sql.ErrNoRows):
		return nil, err
	}

	// A canonical movie or show key carries its Trakt lookup identity even
	// when the catalogue and the local watchlist no longer have a record.
	if key.TMDB() > 0 {
		switch key.Kind() {
		case core.KindMovie:
			return &core.Title{Key: key, Type: core.TypeMovie}, nil
		case core.KindShow:
			return &core.Title{Key: key, Type: core.TypeShow}, nil
		}
	}
	return nil, nil
}

// traktRemovalWaits reports whether a removal of key is sent to the
// viewer's Trakt watchlist. While the list is full, it is sent only for a
// title the last Trakt import listed or one whose removal already waits;
// a waiting add of key is cancelled instead, and a title that is only in
// Ether has nothing to remove on Trakt. Removals take no slot, so this
// keeps them bounded by the viewer's Trakt list. Call it before the
// membership is removed.
func traktRemovalWaits(ctx context.Context, tx *sql.Tx, uid int64, key core.RatingKey) (bool, error) {
	var full bool
	err := tx.QueryRowContext(ctx, `SELECT list_full FROM watchlist_trakt_status WHERE user_id=?`, uid).Scan(&full)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !full) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	var imported, removal bool
	err = tx.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM watchlist_items WHERE user_id=? AND item_key=? AND source='trakt'),
		EXISTS(SELECT 1 FROM watchlist_trakt_writes WHERE user_id=? AND item_key=? AND add_title=0)`,
		uid, key, uid, key).Scan(&imported, &removal)
	if err != nil || imported || removal {
		return err == nil, err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM watchlist_trakt_writes WHERE user_id=? AND item_key=?`, uid, key)
	return false, err
}

func traktTitle(title *core.Title) bool {
	return title != nil && (title.Type == core.TypeMovie || title.Type == core.TypeShow)
}

func queueTraktWrite(ctx context.Context, tx *sql.Tx, uid int64, key core.RatingKey, source, title string, add bool) (string, error) {
	revision := rand.Text()
	addTitle := 0
	if add {
		addTitle = 1
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO watchlist_trakt_writes(user_id,item_key,source,title,add_title,revision)
		VALUES(?,?,?,?,?,?) ON CONFLICT(user_id,item_key) DO UPDATE SET source=excluded.source,title=excluded.title,
		add_title=excluded.add_title,revision=excluded.revision,last_attempt=0
		WHERE excluded.source=?`, uid, key, source, title, addTitle, revision, manualWrite)
	return revision, err
}

// Claim a single delivery before making the network call. A newer edit
// replaces the desired state while the lease keeps the two writes in order.
//
// While the viewer's Trakt watchlist is full (Trakt answered HTTP 420), a
// change that fails stays waiting, add or removal, and is not retried. The
// first write Trakt takes for the viewer clears the mark and sends what
// waits (flushTraktWrites).
func (s *Service) deliverTraktWrite(ctx context.Context, writer traktWriter, uid int64, key core.RatingKey, revision string) (linked, pending bool, err error) {
	lease := rand.Text()
	now := s.o.Now()
	var raw string
	var add bool
	err = s.db.QueryRowContext(ctx, `UPDATE watchlist_trakt_writes SET lease=?,lease_until=?,last_attempt=?
		WHERE user_id=? AND item_key=? AND revision=? AND lease_until<=? RETURNING title,add_title`,
		lease, now.Add(time.Minute).Unix(), now.Unix(), uid, key, revision, now.Unix()).Scan(&raw, &add)
	if errors.Is(err, sql.ErrNoRows) {
		err = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM watchlist_trakt_writes WHERE user_id=? AND item_key=?)`, uid, key).Scan(&pending)
		return false, pending || err != nil, err
	}
	if err != nil {
		return false, true, err
	}

	var title core.Title
	err = json.Unmarshal([]byte(raw), &title)
	if err == nil {
		pushCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		linked, err = writer.SetWatchlist(pushCtx, uid, title, add)
		cancel()
	}
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err == nil {
		// Trakt took the write: the list is no longer full.
		_, cleared := s.recordTraktWrite(finishCtx, uid, nil)
		res, deleteErr := s.db.ExecContext(finishCtx, `DELETE FROM watchlist_trakt_writes WHERE user_id=? AND item_key=? AND revision=? AND lease=?`,
			uid, key, revision, lease)
		if cleared {
			s.flushTraktWritesLater(writer, uid)
		}
		if deleteErr != nil {
			err = deleteErr
		} else if n, countErr := res.RowsAffected(); countErr != nil {
			err = countErr
		} else if n == 1 {
			return linked, false, nil
		}
	} else {
		s.recordTraktWrite(finishCtx, uid, err)
	}
	_, releaseErr := s.db.ExecContext(finishCtx, `UPDATE watchlist_trakt_writes SET lease='',lease_until=0 WHERE user_id=? AND item_key=? AND lease=?`,
		uid, key, lease)
	return linked, true, errors.Join(err, releaseErr)
}

// retryDueTraktWrites retries the manual Trakt writes that are due, for
// the viewers that have any: a pass with watchlist sync off reads nothing
// per viewer.
func (s *Service) retryDueTraktWrites(ctx context.Context) {
	if _, ok := s.o.Trakt.(traktWriter); !ok {
		return
	}
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT user_id FROM watchlist_trakt_writes WHERE source=? AND lease_until<=? ORDER BY user_id`, manualWrite, s.o.Now().Unix())
	if err != nil {
		s.o.Logger.Warn("watchlist could not read pending Trakt writes", "err", err)
		return
	}
	var users []int64
	for rows.Next() {
		var uid int64
		if err = rows.Scan(&uid); err != nil {
			break
		}
		users = append(users, uid)
	}
	if err = errors.Join(err, rows.Err(), rows.Close()); err != nil {
		s.o.Logger.Warn("watchlist could not read pending Trakt writes", "err", err)
		return
	}
	for _, uid := range users {
		if ctx.Err() != nil {
			return
		}
		s.retryTraktWrites(ctx, uid, manualWrite)
	}
}

func (s *Service) retryTraktWrites(ctx context.Context, uid int64, source string) {
	writer, ok := s.o.Trakt.(traktWriter)
	if !ok {
		return
	}
	// Nothing is retried while Trakt watchlists are off for the household or
	// while this viewer's Trakt watchlist is full.
	on, err := s.traktWritesOn(ctx)
	if err == nil && on {
		var st traktStatus
		st, err = s.traktStatus(ctx, uid)
		on = !st.Full
	}
	if err != nil || !on {
		if err != nil {
			s.o.Logger.Warn("watchlist could not read the Trakt write status", "user", uid, "err", err)
		}
		return
	}
	s.sendTraktWrites(ctx, writer, uid, source, 100)
}

// flushTraktWritesLater sends, in the background, every change waiting for
// the viewer's Trakt watchlist once a write has cleared its full mark, batch
// after batch until none is left or a write fails. One flush runs per viewer
// at a time.
func (s *Service) flushTraktWritesLater(writer traktWriter, uid int64) {
	if _, running := s.traktFlushing.LoadOrStore(uid, true); running {
		return
	}
	s.traktFlushes.Add(1)
	go func() {
		defer s.traktFlushes.Done()
		defer s.traktFlushing.Delete(uid)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		for s.sendTraktWrites(ctx, writer, uid, "", 100) {
		}
	}()
}

// sendTraktWrites sends up to limit of the viewer's waiting changes from
// source (every source when empty), oldest attempt first, each once. It
// stops when Trakt says the list is full again: that write and the rest
// keep waiting. It reports whether more may wait: a full batch went out
// without a failure.
func (s *Service) sendTraktWrites(ctx context.Context, writer traktWriter, uid int64, source string, limit int) (more bool) {
	rows, err := s.db.QueryContext(ctx, `SELECT item_key,revision FROM watchlist_trakt_writes
		WHERE user_id=? AND (?='' OR source=?) AND lease_until<=? ORDER BY last_attempt,item_key LIMIT ?`,
		uid, source, source, s.o.Now().Unix(), limit)
	if err != nil {
		s.o.Logger.Warn("watchlist could not read pending Trakt writes", "err", err)
		return false
	}
	type write struct {
		key      core.RatingKey
		revision string
	}
	var writes []write
	for rows.Next() {
		var w write
		if err = rows.Scan(&w.key, &w.revision); err != nil {
			break
		}
		writes = append(writes, w)
	}
	err = errors.Join(err, rows.Err(), rows.Close())
	if err != nil {
		s.o.Logger.Warn("watchlist could not read pending Trakt writes", "err", err)
		return false
	}
	more = len(writes) == limit
	for _, w := range writes {
		if ctx.Err() != nil {
			return false
		}
		if _, _, err := s.deliverTraktWrite(ctx, writer, uid, w.key, w.revision); err != nil {
			s.o.Logger.Warn("watchlist Trakt write pending", "user", uid, "item", w.key, "err", err)
			if errors.Is(err, core.ErrTraktWatchlistFull) {
				return false
			}
			more = false
		}
	}
	return more
}

// traktWait is a change waiting for the viewer's Trakt watchlist.
type traktWait struct {
	revision string
	add      bool
}

func (s *Service) waitingTraktWrites(ctx context.Context, uid int64) (map[core.RatingKey]traktWait, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT item_key,revision,add_title FROM watchlist_trakt_writes WHERE user_id=?`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	waiting := make(map[core.RatingKey]traktWait)
	for rows.Next() {
		var key core.RatingKey
		var w traktWait
		if err := rows.Scan(&key, &w.revision, &w.add); err != nil {
			return nil, err
		}
		waiting[key] = w
	}
	return waiting, rows.Err()
}

// dropSettledTraktWrites drops the waiting changes a complete Trakt import
// has settled: a removal of a title no longer on Trakt and an add of a title
// already there. Only changes that waited unchanged since before the import
// was read are dropped, and none that is being sent.
func (s *Service) dropSettledTraktWrites(ctx context.Context, uid int64, waiting map[core.RatingKey]traktWait, onTrakt []core.Title) error {
	listed := make(map[core.RatingKey]bool, len(onTrakt))
	for _, title := range onTrakt {
		listed[title.Key] = true
	}
	for key, w := range waiting {
		if w.add != listed[key] {
			continue
		}
		if _, err := s.db.ExecContext(ctx, `DELETE FROM watchlist_trakt_writes WHERE user_id=? AND item_key=? AND revision=? AND lease_until<=?`,
			uid, key, w.revision, s.o.Now().Unix()); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) pendingTraktRemovals(ctx context.Context, uid int64) (map[core.RatingKey]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT item_key FROM watchlist_trakt_writes WHERE user_id=? AND add_title=0`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := make(map[core.RatingKey]bool)
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		keys[key] = true
	}
	return keys, rows.Err()
}
