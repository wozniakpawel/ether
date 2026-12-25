package identity

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/plugins/signinwire"
	"github.com/braedonsaunders/ether/internal/store"
)

var ErrDirectoryLinkConflict = errors.New("the viewer or directory account cannot be linked")

func init() {
	store.RegisterAfter("identity_directory_links", "auth")
	store.Register("identity_directory_links", 1, `
CREATE TABLE identity_directory_links (
 viewer_id INTEGER PRIMARY KEY REFERENCES auth_users(id) ON DELETE CASCADE,
 origin TEXT NOT NULL,
 restricted INTEGER NOT NULL,
 stream_limit INTEGER NOT NULL,
 max_content_rating TEXT NOT NULL,
 allowed_libraries TEXT NOT NULL,
 safety TEXT,
 livetv TEXT,
 catalog_rules TEXT
);`)
	store.RegisterViewerTable("identity", "identity_directory_links", "viewer_id", store.ViewerMergeDrop)
}

type DirectoryLink struct {
	PluginID string `json:"pluginId"`
	Display  string `json:"display"`
}

type DirectoryLinkStatus struct {
	CanLink    bool           `json:"canLink"`
	ViewerName string         `json:"-"`
	Link       *DirectoryLink `json:"link,omitempty"`
}

// DirectoryTemplateViewers reports linked viewers whose original limits are
// still available to use as a sign-in group template.
func (l *Local) DirectoryTemplateViewers(ctx context.Context) (map[int64]bool, error) {
	rows, err := l.db.QueryContext(ctx, `SELECT viewer_id FROM identity_directory_links`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	viewers := make(map[int64]bool)
	for rows.Next() {
		var viewer int64
		if err := rows.Scan(&viewer); err != nil {
			return nil, err
		}
		viewers[viewer] = true
	}
	return viewers, rows.Err()
}

const signInTemplateExists = `SELECT EXISTS(SELECT 1 FROM auth_users u
	WHERE u.id=? AND u.is_owner=0 AND u.origin<>'dlna_guest'
	AND (u.origin<>'sign_in' OR EXISTS(SELECT 1 FROM identity_directory_links WHERE viewer_id=u.id)))`

func (l *Local) DirectoryLinkStatus(ctx context.Context, viewer int64) (DirectoryLinkStatus, error) {
	var status DirectoryLinkStatus
	var plugin, display string
	err := l.db.QueryRowContext(ctx, `SELECT
		u.origin IN ('local','invite') AND u.is_owner=0 AND NOT EXISTS (SELECT 1 FROM admin_members WHERE user_id=u.id),
		COALESCE(NULLIF(u.title,''),u.username), COALESCE(i.provider,''), COALESCE(i.display,'')
		FROM auth_users u LEFT JOIN identity_directory_links d ON d.viewer_id=u.id
		LEFT JOIN identity_links i ON i.viewer_id=d.viewer_id AND i.provider LIKE 'plugin:%'
		WHERE u.id=?`, viewer).Scan(&status.CanLink, &status.ViewerName, &plugin, &display)
	if errors.Is(err, sql.ErrNoRows) {
		return status, core.ErrNotFound
	}
	if plugin != "" {
		status.Link = &DirectoryLink{PluginID: strings.TrimPrefix(plugin, providerPrefix), Display: display}
	}
	return status, err
}

func (l *Local) FindDirectoryAccount(ctx context.Context, plugin, username string) (signinwire.SignInIdentity, error) {
	username = strings.TrimSpace(username)
	if !validUsername(username) {
		return signinwire.SignInIdentity{}, ErrDirectoryLinkConflict
	}
	_, backend, err := l.directoryBackend(ctx, plugin)
	if err != nil {
		return signinwire.SignInIdentity{}, err
	}
	finder, ok := backend.(interface {
		FindSignIn(context.Context, string, string) (signinwire.SignInIdentity, error)
	})
	if !ok {
		return signinwire.SignInIdentity{}, frontend.ErrIdentityUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return finder.FindSignIn(ctx, plugin, username)
}

func (l *Local) directoryBackend(ctx context.Context, plugin string) (config.SignInProvider, SignInBackend, error) {
	if l.external == nil {
		return config.SignInProvider{}, nil, frontend.ErrIdentityUnavailable
	}
	backend := l.external.manager()
	if backend == nil {
		return config.SignInProvider{}, nil, frontend.ErrIdentityUnavailable
	}
	provider := findProvider(l.external.config(), plugin)
	if provider.PluginID == "" {
		return provider, nil, ErrDirectoryLinkConflict
	}
	enabled, err := backend.SignInEnabled(ctx, plugin)
	if err != nil || !enabled {
		return provider, nil, frontend.ErrIdentityUnavailable
	}
	return provider, backend, nil
}

func (l *Local) LookupDirectoryAccount(ctx context.Context, plugin, externalID string) (signinwire.SignInIdentity, error) {
	_, account, err := l.lookupDirectoryAccount(ctx, plugin, externalID)
	return account, err
}

func (l *Local) lookupDirectoryAccount(ctx context.Context, plugin, externalID string) (config.SignInProvider, signinwire.SignInIdentity, error) {
	if strings.TrimSpace(externalID) == "" || len(externalID) > 1024 {
		return config.SignInProvider{}, signinwire.SignInIdentity{}, ErrDirectoryLinkConflict
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	provider, backend, err := l.directoryBackend(lookupCtx, plugin)
	if err != nil {
		return provider, signinwire.SignInIdentity{}, err
	}
	account, err := backend.LookupSignIn(lookupCtx, plugin, externalID)
	if err == nil && (!account.Active || account.ExternalID != externalID) {
		err = ErrDirectoryLinkConflict
	}
	return provider, account, err
}

func (l *Local) LinkDirectoryAccount(ctx context.Context, viewer int64, plugin, externalID string) error {
	provider, account, err := l.lookupDirectoryAccount(ctx, plugin, externalID)
	if err != nil {
		return err
	}
	rule := matchGroup(provider, account)
	if rule.ViewerID == 0 {
		return ErrDirectoryLinkConflict
	}
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockProfiles(ctx, tx); err != nil {
		return err
	}
	key := providerPrefix + plugin
	if err := store.LockKey(ctx, store.DialectOf(l.db), tx, "sign-in:"+key+":"+externalID); err != nil {
		return err
	}
	if err := lockRefreshViewer(ctx, tx, viewer); err != nil {
		return err
	}
	// Preserve the local access settings while the directory controls access.
	result, err := tx.ExecContext(ctx, `INSERT INTO identity_directory_links
		(viewer_id,origin,restricted,stream_limit,max_content_rating,allowed_libraries,safety,livetv,catalog_rules)
		SELECT id,origin,restricted,stream_limit,max_content_rating,allowed_libraries,
		(SELECT policy FROM safety_policies WHERE user_id=u.id),
		(SELECT data FROM livetv_policies WHERE user_id=u.id),
		(SELECT document FROM catalog_viewer_rules WHERE viewer_id=u.id)
		FROM auth_users u WHERE id=? AND origin IN ('local','invite') AND is_owner=0
		AND NOT EXISTS (SELECT 1 FROM admin_members WHERE user_id=u.id)
		AND NOT EXISTS (SELECT 1 FROM identity_links WHERE provider=? AND subject=?)
		ON CONFLICT(viewer_id) DO NOTHING`, viewer, key, externalID)
	if err := directoryLinkAffected(result, err); err != nil {
		return err
	}
	var eligible bool
	if err := tx.QueryRowContext(ctx, signInTemplateExists, rule.ViewerID).Scan(&eligible); err != nil {
		return err
	}
	if !eligible {
		return ErrDirectoryLinkConflict
	}
	now := time.Now().Unix()
	var link int64
	if err := tx.QueryRowContext(ctx, `INSERT INTO identity_links(viewer_id,provider,subject,display,verified_at)
		VALUES(?,?,?,?,?) RETURNING id`, viewer, key, externalID, account.DisplayName, now).Scan(&link); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE auth_users SET origin='sign_in' WHERE id=?`, viewer); err != nil {
		return err
	}
	if _, err := applyProviderAccess(ctx, tx, viewer, link, rule, account, "", now); err != nil {
		return err
	}
	return l.external.finishDirectoryChange(ctx, tx, viewer)
}

func (l *Local) UnlinkDirectoryAccount(ctx context.Context, viewer int64) error {
	if l.external == nil {
		return frontend.ErrIdentityUnavailable
	}
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockProfiles(ctx, tx); err != nil {
		return err
	}
	if err := lockRefreshViewer(ctx, tx, viewer); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE auth_users
		SET (origin,restricted,stream_limit,max_content_rating,allowed_libraries)=
		(SELECT origin,restricted,stream_limit,max_content_rating,allowed_libraries FROM identity_directory_links WHERE viewer_id=?),
		active=owner_enabled,updated_at=?
		WHERE id=? AND is_owner=0 AND origin='sign_in' AND EXISTS(SELECT 1 FROM identity_directory_links WHERE viewer_id=?)`,
		viewer, time.Now().Unix(), viewer, viewer)
	if err := directoryLinkAffected(result, err); err != nil {
		return err
	}
	for _, statement := range []string{
		`DELETE FROM safety_policies WHERE user_id=?`,
		`INSERT INTO safety_policies(user_id,policy) SELECT viewer_id,safety FROM identity_directory_links WHERE viewer_id=? AND safety IS NOT NULL`,
		`DELETE FROM livetv_policies WHERE user_id=?`,
		`INSERT INTO livetv_policies(user_id,data) SELECT viewer_id,livetv FROM identity_directory_links WHERE viewer_id=? AND livetv IS NOT NULL`,
		`DELETE FROM catalog_viewer_rules WHERE viewer_id=? AND EXISTS(SELECT 1 FROM identity_directory_links WHERE viewer_id=catalog_viewer_rules.viewer_id AND catalog_rules IS NULL)`,
		`INSERT INTO catalog_viewer_rules(viewer_id,document,revision) SELECT viewer_id,catalog_rules,1 FROM identity_directory_links WHERE viewer_id=? AND catalog_rules IS NOT NULL
			ON CONFLICT(viewer_id) DO UPDATE SET document=excluded.document,revision=catalog_viewer_rules.revision+1`,
		`DELETE FROM admin_members WHERE user_id=?`,
		`DELETE FROM identity_links WHERE viewer_id=? AND provider LIKE 'plugin:%'`,
		`DELETE FROM identity_directory_links WHERE viewer_id=?`,
	} {
		if _, err := tx.ExecContext(ctx, statement, viewer); err != nil {
			return err
		}
	}
	return l.external.finishDirectoryChange(ctx, tx, viewer)
}

func directoryLinkAffected(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err == nil && count != 1 {
		return ErrDirectoryLinkConflict
	}
	return err
}

func (p *SignInProviders) finishDirectoryChange(ctx context.Context, tx *sql.Tx, viewer int64) error {
	revoked, err := revokeProviderSessions(ctx, tx, viewer)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if revoked > 0 {
		p.grants.noteRevocation()
		p.grants.emitRevoked(viewer, "viewer", "sign_in_access_changed")
	}
	// The change is committed even if a cache refresh fails or the caller disconnects.
	refresh, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = p.reload(refresh)
	return nil
}

func revokeProviderSessions(ctx context.Context, tx *sql.Tx, viewer int64) (int, error) {
	for _, statement := range []string{
		`DELETE FROM identity_quickconnect WHERE viewer_id=?`,
		`DELETE FROM identity_web_codes WHERE viewer_id=?`,
		`DELETE FROM auth_sessions WHERE user_id=?`,
		`DELETE FROM auth_delegations WHERE user_id=?`,
	} {
		if _, err := tx.ExecContext(ctx, statement, viewer); err != nil {
			return 0, err
		}
	}
	return revokeGrants(ctx, tx, viewer, "1=1", "1=1")
}
