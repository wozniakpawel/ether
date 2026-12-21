package favorites

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// favorites_heart holds one viewer choice: on Jellyfin and Emby clients the
// heart on a film or series (and on its seasons and episodes) is the viewer's
// watchlist instead of their favourites. It changes neither set.
func init() {
	store.Register("favorites_heart", 1, `
CREATE TABLE favorites_heart (viewer_id INTEGER PRIMARY KEY, watchlist INTEGER NOT NULL DEFAULT 0);
`)
	store.RegisterViewerTable("favorites_heart", "favorites_heart", "viewer_id", store.ViewerMergeMove)
}

func (s *Service) activeViewer(ctx context.Context, viewer *core.User) error {
	if viewer == nil || viewer.ID <= 0 {
		return ErrForbidden
	}
	active, err := s.o.Active(ctx, viewer.ID)
	if err != nil || active == nil || active.ID != viewer.ID {
		return ErrForbidden
	}
	return nil
}

// HeartIsWatchlist reports the viewer's "My heart is my watchlist" choice.
// It is off until the viewer or the owner turns it on.
func (s *Service) HeartIsWatchlist(ctx context.Context, viewer *core.User) (bool, error) {
	if err := s.activeViewer(ctx, viewer); err != nil {
		return false, err
	}
	var on int
	err := s.o.DB.QueryRowContext(ctx, `SELECT watchlist FROM favorites_heart WHERE viewer_id=?`, viewer.ID).Scan(&on)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return on != 0, err
}

// SetHeartIsWatchlist stores the choice. Lists and badges that read
// favourites change with it, so it advances the title revision.
func (s *Service) SetHeartIsWatchlist(ctx context.Context, viewer *core.User, on bool) error {
	if err := s.activeViewer(ctx, viewer); err != nil {
		return err
	}
	tx, err := s.o.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = store.LockKey(ctx, store.DialectOf(s.o.DB), tx, fmt.Sprintf("favorites:viewer:%d", viewer.ID)); err != nil {
		return err
	}
	value := 0
	if on {
		value = 1
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO favorites_heart(viewer_id,watchlist) VALUES(?,?)
		ON CONFLICT(viewer_id) DO UPDATE SET watchlist=excluded.watchlist WHERE favorites_heart.watchlist<>excluded.watchlist`, viewer.ID, value)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	if err = advanceRevision(ctx, tx, viewer.ID, KindTitle, s.o.Now()); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.gen.Add(1)
	return nil
}
