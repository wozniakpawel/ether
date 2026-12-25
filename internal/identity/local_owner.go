package identity

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/core"
)

// CreateOwner atomically creates the first local owner and their credential.
// The database's single-owner constraint arbitrates concurrent setup requests.
// Callers must refresh auth's viewer cache after successful creation.
func (l *Local) CreateOwner(ctx context.Context, username, password string) (int64, error) {
	if !validUsername(username) {
		return 0, errors.New("identity: invalid username")
	}
	hash, err := hashPassword(password)
	if err != nil {
		return 0, err
	}
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	now := time.Now().Unix()
	var id int64
	err = tx.QueryRowContext(ctx, auth.InsertAccountSQL(`plex_id,username,title,is_owner,active,origin,created_at,updated_at`, `NULL,?,?,1,1,'local',?,?`, `RETURNING id`), username, username, now, now).Scan(&id)
	if err != nil {
		return 0, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO identity_links(viewer_id,provider,subject,display,verified_at,password_hash) VALUES(?,'local',?,?,?,?)`, id, username, username, now, hash)
	if err != nil {
		return 0, err
	}
	if err = tx.Commit(); err != nil {
		return 0, err
	}
	l.emitViewerCreated(id, username, "owner", "local", ViewerSettings{})
	return id, nil
}

// ResetOwnerPassword installs a password on the existing active owner.
// An omitted username uses the owner's existing local name, or "owner"
// when there is no local identity yet.
func (l *Local) ResetOwnerPassword(ctx context.Context, username, password string) (string, error) {
	var id int64
	err := l.db.QueryRowContext(ctx, `SELECT id FROM auth_users WHERE is_owner=1 AND active=1`).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errors.New("no active owner exists")
	}
	if err != nil {
		return "", err
	}
	existing, err := l.LocalUsername(ctx, id)
	if err != nil {
		return "", err
	}
	if existing != "" {
		if username != "" && username != existing {
			return "", errors.New("the owner already has a local username; omit --username to keep it")
		}
		username = existing
	} else if username == "" {
		username = "owner"
	}
	if err := l.upsertPassword(ctx, id, username, password, true, nil); err != nil {
		if errors.Is(err, core.ErrUnauthorized) {
			return "", errors.New("the owner or username changed, or the username is already in use")
		}
		return "", err
	}
	return username, nil
}

// OwnerCredential is the owner's local sign-in: what a failed start's
// recovery page verifies against while the database cannot be used.
type OwnerCredential struct {
	ViewerID   int64  `json:"viewerId"`
	IdentityID int64  `json:"identityId"`
	Username   string `json:"username"`
	Hash       string `json:"hash"`
}

// OwnerLocalCredential reads the active owner's local credential from q (a
// database, possibly opened read-only). ok is false when the owner has no
// local password.
func OwnerLocalCredential(ctx context.Context, q interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}) (cred OwnerCredential, ok bool, err error) {
	err = q.QueryRowContext(ctx, `SELECT l.viewer_id,l.id,l.subject,l.password_hash FROM identity_links l JOIN auth_users u ON u.id=l.viewer_id WHERE l.provider='local' AND u.is_owner=1 AND u.active=1 AND l.password_hash<>'' ORDER BY l.id LIMIT 1`).
		Scan(&cred.ViewerID, &cred.IdentityID, &cred.Username, &cred.Hash)
	if errors.Is(err, sql.ErrNoRows) {
		return OwnerCredential{}, false, nil
	}
	if err != nil {
		return OwnerCredential{}, false, err
	}
	return cred, true, nil
}

// VerifyOwnerCredential checks username and password against cred with the
// same Argon2id verification and constant-time comparison as Authenticate.
func VerifyOwnerCredential(cred OwnerCredential, username, password string) bool {
	nameOK := subtle.ConstantTimeCompare([]byte(cred.Username), []byte(username)) == 1
	return verifyPassword(cred.Hash, password) && nameOK
}

// ReplaceOwnerCredential updates only the local identity proved by recovery.
// A concurrent credential change invalidates the recovery authorization.
func (l *Local) ReplaceOwnerCredential(ctx context.Context, old OwnerCredential, username, password string) error {
	if username == "" {
		username = old.Username
	}
	if !validUsername(username) {
		return errors.New("identity: invalid username")
	}
	hash, err := hashPassword(password)
	if err != nil {
		return err
	}
	return replaceOwnerCredential(ctx, l.db, old, username, hash)
}

func replaceOwnerCredential(ctx context.Context, q interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, old OwnerCredential, username, hash string) error {
	result, err := q.ExecContext(ctx, `UPDATE identity_links SET subject=?,display=?,password_hash=?
		WHERE id=? AND viewer_id=? AND provider='local' AND subject=? AND password_hash=?
		AND EXISTS(SELECT 1 FROM auth_users WHERE id=? AND is_owner=1 AND active=1)`,
		username, username, hash, old.IdentityID, old.ViewerID, old.Username, old.Hash, old.ViewerID)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return core.ErrUnauthorized
	}
	return nil
}

// ChangeOwnerPassword replaces the verified credential and signs out the
// owner's other sessions in one transaction, keeping the requesting grant.
func (g *Grants) ChangeOwnerPassword(ctx context.Context, viewerID int64, current, password, credential string) error {
	keep, ok := grantHash(credential)
	if !ok {
		return core.ErrUnauthorized
	}
	old, found, err := OwnerLocalCredential(ctx, g.db)
	if err != nil {
		return err
	}
	if !found || old.ViewerID != viewerID {
		return core.ErrUnauthorized
	}
	hash, err := passwordHashForChange(ctx, old.Hash, current, password)
	if err != nil {
		return err
	}

	tx, err := g.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockRefreshViewer(ctx, tx, viewerID); err != nil {
		return err
	}
	// Read queued expiry before the row, as in Resolve, so an activity
	// update that has yet to reach the database can keep the grant live.
	queued := max(g.queuedExpiry(keep, "jellyfin"), g.queuedExpiry(keep, "emby"))
	var expires int64
	err = tx.QueryRowContext(ctx, `SELECT expires FROM identity_grants
		WHERE viewer_id=? AND hash=? AND surface IN ('jellyfin','emby') AND revoked=0`,
		viewerID, keep).Scan(&expires)
	if errors.Is(err, sql.ErrNoRows) {
		return core.ErrUnauthorized
	}
	if err != nil {
		return err
	}
	if max(expires, queued) <= g.now().UnixMilli() {
		return core.ErrUnauthorized
	}
	if err := replaceOwnerCredential(ctx, tx, old, old.Username, hash); err != nil {
		return err
	}
	revoked, err := revokeGrants(ctx, tx, viewerID, "hash<>?", "access_hash<>?", keep)
	if err != nil {
		return err
	}
	for _, q := range []string{
		`DELETE FROM auth_sessions WHERE user_id=?`,
		`DELETE FROM auth_delegations WHERE user_id=?`,
	} {
		if _, err := tx.ExecContext(ctx, q, viewerID); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if revoked > 0 {
		g.noteRevocation()
		g.emitRevoked(viewerID, "viewer", "sign_out")
	}
	return nil
}
