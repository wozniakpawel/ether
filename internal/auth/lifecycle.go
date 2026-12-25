package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Viewer lifecycle refusals. The owner can never be paused, removed or
// merged. Plex viewers are managed on plex.tv for removal and merging,
// though the owner can still pause and resume their access on this server.
var (
	ErrViewerIsOwner       = errors.New("auth: viewer is the owner")
	ErrViewerPlexManaged   = errors.New("auth: viewer is managed on plex.tv")
	ErrMergeProviderViewer = errors.New("Sign-in provider accounts keep their own viewer profile.")
	ErrMergeSameViewer     = errors.New("auth: cannot merge a viewer into itself")
)

// plexManaged reports whether r is a Plex viewer managed on plex.tv.
func (r *row) plexManaged() bool { return !r.IsOwner && r.HasPlex }

func loadRow(ctx context.Context, db *sql.DB, id int64) (*row, error) {
	r, err := scanRow(db.QueryRowContext(ctx, `SELECT `+userColumns(ctx, db)+` FROM auth_users WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, core.ErrNotFound
	}
	return r, err
}

func checkLifecycleAllowed(r *row) error {
	if r.IsOwner {
		return ErrViewerIsOwner
	}
	if r.plexManaged() {
		return ErrViewerPlexManaged
	}
	return nil
}

// PauseViewer pauses a viewer's access: everything of theirs is kept,
// but they can no longer sign in or watch. The caller signs them out
// everywhere as part of pausing (admin does, via identity grants).
func (s *Service) PauseViewer(ctx context.Context, viewerID int64) error {
	r, err := loadRow(ctx, s.db, viewerID)
	if err != nil {
		return err
	}
	if r.IsOwner {
		return ErrViewerIsOwner
	}
	return s.SetOwnerEnabled(ctx, viewerID, false)
}

// ResumeViewer ends a pause. For Plex viewers, access returns to whatever
// plex.tv currently shares (active = owner_enabled AND plex_shared).
func (s *Service) ResumeViewer(ctx context.Context, viewerID int64) error {
	r, err := loadRow(ctx, s.db, viewerID)
	if err != nil {
		return err
	}
	if r.IsOwner {
		return ErrViewerIsOwner
	}
	return s.SetOwnerEnabled(ctx, viewerID, true)
}

// RevokeViewerSessions deletes the viewer's console sessions and
// delegated credentials, returning how many were revoked. Device grants
// and app passwords live in identity and are revoked there; together
// they make "sign out everywhere".
func (s *Service) RevokeViewerSessions(ctx context.Context, viewerID int64) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE auth_users SET cast_generation=cast_generation+1 WHERE id=?`, viewerID); err != nil {
		return 0, err
	}
	var total int64
	for _, q := range []string{
		`DELETE FROM auth_sessions WHERE user_id=?`,
		`DELETE FROM auth_delegations WHERE user_id=?`,
	} {
		res, err := tx.ExecContext(ctx, q, viewerID)
		if err != nil {
			return 0, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, err
		}
		total += n
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if total > 0 {
		s.emitViewerEvent(ViewerEvent{
			Kind:      "grant_revoked",
			ViewerID:  viewerID,
			GrantKind: "sessions",
			Reason:    "sign_out",
			Actor:     "owner",
		})
	}
	return int(total), nil
}

// ViewerChange describes a committed membership change. A zero value is a
// peer resync, where individual changes may have been missed.
type ViewerChange struct {
	FromID, IntoID int64
	Generation     int64
}

// ViewerParticipant coordinates live component state around a viewer change.
// Fence holds admission until its release function receives the outcome.
// Committed is also called on peers and on cluster resync.
type ViewerParticipant struct {
	Fence     func(context.Context, int64, int64) (release func(committed bool), err error)
	Committed func(context.Context, ViewerChange)
}

func (s *Service) AddViewerParticipant(p ViewerParticipant) {
	s.viewerParticipantsMu.Lock()
	defer s.viewerParticipantsMu.Unlock()
	s.viewerParticipants = append(s.viewerParticipants, p)
}

func (s *Service) lifecycleParticipants() []ViewerParticipant {
	s.viewerParticipantsMu.Lock()
	defer s.viewerParticipantsMu.Unlock()
	return append([]ViewerParticipant(nil), s.viewerParticipants...)
}

func notifyViewerParticipants(ctx context.Context, participants []ViewerParticipant, change ViewerChange) {
	for _, p := range participants {
		if p.Committed != nil {
			p.Committed(ctx, change)
		}
	}
}

func (s *Service) applyRemoteViewerChange(ctx context.Context, hints []string, all bool) {
	participants := s.lifecycleParticipants()
	if all {
		notifyViewerParticipants(ctx, participants, ViewerChange{})
		return
	}
	for _, hint := range hints {
		if change, ok := parseViewerChange(hint); ok {
			notifyViewerParticipants(ctx, participants, change)
		}
	}
}

func (c ViewerChange) hint() string {
	return fmt.Sprintf("viewer:%d:%d:%d", c.FromID, c.IntoID, c.Generation)
}

func parseViewerChange(hint string) (ViewerChange, bool) {
	parts := strings.Split(hint, ":")
	if len(parts) != 4 || parts[0] != "viewer" {
		return ViewerChange{}, false
	}
	from, e1 := strconv.ParseInt(parts[1], 10, 64)
	into, e2 := strconv.ParseInt(parts[2], 10, 64)
	gen, e3 := strconv.ParseInt(parts[3], 10, 64)
	return ViewerChange{FromID: from, IntoID: into, Generation: gen}, e1 == nil && e2 == nil && e3 == nil && from > 0 && into >= 0 && gen > 0
}

// RemoveViewer deletes a viewer and all of their data in one transaction:
// every registered per-viewer purge (store.PurgeViewer), then the
// auth_users row itself, whose ON DELETE CASCADE children are a backstop.
func (s *Service) RemoveViewer(ctx context.Context, viewerID int64) error {
	return s.RemoveViewerWithRules(ctx, viewerID, nil)
}

// RemoveViewerWithRules updates viewer-specific quality rules with the viewer change.
func (s *Service) RemoveViewerWithRules(ctx context.Context, viewerID int64, cfg *config.Store) error {
	s.membershipMu.Lock()
	defer s.membershipMu.Unlock()
	var name string
	committed, err := s.changeViewer(ctx, cfg, viewerID, 0, func(tx *sql.Tx) error {
		r, err := loadLifecycleRow(ctx, tx, viewerID, s.db)
		if err != nil {
			return err
		}
		if err := checkLifecycleAllowed(r); err != nil {
			return err
		}
		name = r.Username
		if name == "" {
			name = r.Title
		}
		if err := store.PurgeViewer(ctx, tx, viewerID); err != nil {
			return err
		}
		return nil
	})
	if !committed {
		return err
	}
	s.emitViewerEvent(ViewerEvent{
		Kind:     "deactivated",
		ViewerID: viewerID,
		Username: name,
		Reason:   "removed_by_owner",
		Actor:    "owner",
	})
	return err
}

// MergeViewers moves everything from the source viewer into the target
// (store.MergeViewer: the target wins conflicts, watch history and plays
// union), then removes the source, in one transaction. Neither side may
// be the owner or a Plex viewer.
func (s *Service) MergeViewers(ctx context.Context, fromID, intoID int64) error {
	return s.MergeViewersWithRules(ctx, fromID, intoID, nil)
}

// MergeViewersWithRules updates viewer-specific quality rules with the viewer change.
func (s *Service) MergeViewersWithRules(ctx context.Context, fromID, intoID int64, cfg *config.Store) error {
	if fromID == intoID {
		return ErrMergeSameViewer
	}
	s.membershipMu.Lock()
	defer s.membershipMu.Unlock()
	committed, err := s.changeViewer(ctx, cfg, fromID, intoID, func(tx *sql.Tx) error {
		from, err := loadLifecycleRow(ctx, tx, fromID, s.db)
		if err != nil {
			return err
		}
		if err := checkLifecycleAllowed(from); err != nil {
			return err
		}
		into, err := loadLifecycleRow(ctx, tx, intoID, s.db)
		if err != nil {
			return err
		}
		if err := checkLifecycleAllowed(into); err != nil {
			return err
		}
		if from.Origin == "sign_in" || into.Origin == "sign_in" {
			return ErrMergeProviderViewer
		}
		if err := store.MergeViewerWithSealer(ctx, tx, fromID, intoID, s.o.Sealer); err != nil {
			return err
		}
		if err := s.mirrorMergedTrackLanguages(ctx, tx, intoID); err != nil {
			return err
		}
		// Anything a merge chose not to move is the source's to lose: purge
		// the remainder so removing the source leaves nothing behind.
		if err := store.PurgeViewer(ctx, tx, fromID); err != nil {
			return err
		}
		return nil
	})
	if !committed {
		return err
	}
	s.emitViewerEvent(ViewerEvent{
		Kind:         "merged",
		ViewerID:     intoID,
		FromViewerID: fromID,
		IntoViewerID: intoID,
		Actor:        "owner",
	})
	return err
}

func (s *Service) changeViewer(ctx context.Context, cfg *config.Store, fromID, intoID int64, mutate func(*sql.Tx) error) (committed bool, err error) {
	participants := s.lifecycleParticipants()
	for _, p := range participants {
		if p.Fence == nil {
			continue
		}
		release, err := p.Fence(ctx, fromID, intoID)
		if err != nil {
			return false, err
		}
		defer func() { release(committed) }()
	}

	change := ViewerChange{FromID: fromID, IntoID: intoID}
	apply := func(tx *sql.Tx) error {
		// Take the shared membership lock before touching viewer-owned rows.
		if err := tx.QueryRowContext(ctx, `UPDATE auth_membership_epoch SET epoch=epoch+1 WHERE id=1 RETURNING epoch`).Scan(&change.Generation); err != nil {
			return fmt.Errorf("auth: bump membership epoch: %w", err)
		}
		if err := mutate(tx); err != nil {
			return err
		}
		return deleteViewerRowAfterEpoch(ctx, tx, fromID)
	}
	committed, err = s.commitViewerChange(ctx, cfg, change, apply)
	if !committed {
		return false, err
	}

	// The caller can disconnect after commit. Publish the durable change
	// even when a subsequent local reload fails.
	postCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	s.forgetViewer(fromID)
	var reloadErr error
	if intoID == 0 {
		s.evictRemovedViewer(fromID)
	} else {
		reloadErr = s.reload(postCtx)
	}
	s.accessChanged()
	notifyViewerParticipants(postCtx, participants, change)
	s.invalMu.Lock()
	viewerInval := s.viewerInval
	s.invalMu.Unlock()
	viewerInval.Notify(change.hint())
	s.notify("")
	return true, errors.Join(err, reloadErr)
}

func (s *Service) commitViewerChange(ctx context.Context, cfg *config.Store, change ViewerChange, mutate func(*sql.Tx) error) (bool, error) {
	if cfg != nil {
		return cfg.UpdateInTransaction(ctx, s.db, func(c *config.Config) error {
			if change.IntoID == 0 {
				config.RemoveViewerFromRules(&c.Quality, change.FromID)
			} else {
				config.ReplaceViewerInRules(&c.Quality, change.FromID, change.IntoID)
			}
			return nil
		}, mutate)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if err := mutate(tx); err != nil {
		return false, err
	}
	err = tx.Commit()
	return err == nil, err
}

func loadLifecycleRow(ctx context.Context, tx *sql.Tx, id int64, db *sql.DB) (*row, error) {
	r, err := scanRow(tx.QueryRowContext(ctx, `SELECT `+userColumns(ctx, db)+` FROM auth_users WHERE id=?`+store.ForUpdate(store.DialectOf(db)), id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, core.ErrNotFound
	}
	return r, err
}

func deleteViewerRow(ctx context.Context, tx *sql.Tx, viewerID int64) error {
	if _, err := tx.ExecContext(ctx, `UPDATE auth_membership_epoch SET epoch=epoch+1 WHERE id=1`); err != nil {
		return fmt.Errorf("auth: bump membership epoch: %w", err)
	}
	return deleteViewerRowAfterEpoch(ctx, tx, viewerID)
}

func deleteViewerRowAfterEpoch(ctx context.Context, tx *sql.Tx, viewerID int64) error {
	res, err := tx.ExecContext(ctx, `DELETE FROM auth_users WHERE id=? AND is_owner=0`, viewerID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return core.ErrNotFound
	}
	return nil
}

// forgetViewer drops the removed viewer's pending last-seen writes.
func (s *Service) forgetViewer(viewerID int64) {
	s.seenMu.Lock()
	delete(s.seen, viewerID)
	s.seenMu.Unlock()
}

// Removing one viewer changes their account and credentials. Serialize
// eviction with reload so a snapshot started before commit cannot restore them.
func (s *Service) evictRemovedViewer(viewerID int64) {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if old := s.users[viewerID]; old != nil {
		delete(s.users, viewerID)
		if s.byPlex[old.PlexID] == viewerID {
			delete(s.byPlex, old.PlexID)
		}
		if old.isActivePlexHomeProfile() {
			s.activeHomeProfiles--
		}
		if !old.IsOwner && old.Home && old.PlexShared && old.PlexID > 0 && old.Origin != "dlna_guest" {
			s.hasCachedHome = false
			for _, user := range s.users {
				if !user.IsOwner && user.Home && user.PlexShared && user.PlexID > 0 && user.Origin != "dlna_guest" {
					s.hasCachedHome = true
					break
				}
			}
		}
	}
	for hash, id := range s.tokens {
		if id == viewerID {
			delete(s.tokens, hash)
			delete(s.serverTokens, hash)
			s.retireHashLocked(hash)
			s.tokenGen[hash]++
		}
	}
	for hash, cached := range s.pos {
		if cached.userID == viewerID {
			delete(s.pos, hash)
			s.retireCacheLocked(hash)
		}
	}
}
