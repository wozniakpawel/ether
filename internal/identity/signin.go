package identity

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/identity/grantsurface"
	"github.com/braedonsaunders/ether/internal/plugins/signinwire"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	providerPrefix = "plugin:"
	providerFresh  = 30 * time.Second
	providerGrace  = 5 * time.Minute
)

type SignInBackend interface {
	SignInEnabled(context.Context, string) (bool, error)
	VerifySignIn(context.Context, string, string, string) (signinwire.SignInIdentity, error)
	LookupSignIn(context.Context, string, string) (signinwire.SignInIdentity, error)
}

type SignInProviders struct {
	local   *Local
	grants  *Grants
	config  func() []config.SignInProvider
	manager func() SignInBackend
	reload  func(context.Context) error
}

func ConnectSignInProviders(local *Local, grants *Grants, configuration func() []config.SignInProvider, manager func() SignInBackend, reload func(context.Context) error) {
	if local == nil || grants == nil {
		return
	}
	p := &SignInProviders{local: local, grants: grants, config: configuration, manager: manager, reload: reload}
	local.external, grants.external = p, p
}

// SignInPassword is used only at explicit password sign-in entry points.
// Local verification retains precedence, including for the break-glass owner.
func (l *Local) SignInPassword(ctx context.Context, username, password string) (int64, int64, error) {
	viewer, link, err := l.Authenticate(ctx, username, password)
	if l.external == nil || !errors.Is(err, core.ErrUnauthorized) || len(password) == 0 || len(password) > 1024 || !validUsername(username) {
		return viewer, link, err
	}
	return l.external.verify(ctx, username, password)
}

func (l *Local) IsProviderViewer(ctx context.Context, viewer int64) bool {
	var exists bool
	_ = l.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM auth_users WHERE id=? AND origin='sign_in')`, viewer).Scan(&exists)
	return exists
}

func (p *SignInProviders) verify(ctx context.Context, username, password string) (int64, int64, error) {
	configured := p.config()
	prefix, name, qualified := strings.Cut(username, ":")
	var provider config.SignInProvider
	if !qualified {
		if len(configured) != 1 {
			return 0, 0, core.ErrUnauthorized
		}
		provider, name = configured[0], username
	} else {
		provider = findProvider(configured, prefix)
	}
	if provider.PluginID == "" || !validUsername(name) {
		return 0, 0, core.ErrUnauthorized
	}
	manager := p.manager()
	if manager == nil {
		return 0, 0, frontend.ErrIdentityUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	account, err := manager.VerifySignIn(ctx, provider.PluginID, name, password)
	if err != nil {
		return 0, 0, err
	}
	if !account.Active && account.ExternalID == "" {
		// A failed password may also mean the directory removed the account.
		// A prior login name only finds candidates for lifecycle checks. Each
		// lookup still uses the immutable account ID bound to that viewer.
		var viewerID int64
		if err := p.local.db.QueryRowContext(ctx, `SELECT u.id FROM auth_users u JOIN identity_links i ON i.viewer_id=u.id WHERE i.provider=? AND LOWER(u.username)=LOWER(?) AND u.origin='sign_in' AND u.active=1 ORDER BY u.id LIMIT 1`, providerPrefix+provider.PluginID, name).Scan(&viewerID); err == nil {
			_ = p.recheck(ctx, viewerID, true)
		}
		return 0, 0, core.ErrUnauthorized
	}
	return p.apply(ctx, provider, account, name, 0)
}

func findProvider(providers []config.SignInProvider, id string) config.SignInProvider {
	for _, provider := range providers {
		if provider.PluginID == id {
			return provider
		}
	}
	return config.SignInProvider{}
}

func matchGroup(provider config.SignInProvider, account signinwire.SignInIdentity) config.SignInGroup {
	if account.Active {
		for _, rule := range provider.Groups {
			key := strings.TrimSpace(rule.Group)
			if key == "" {
				continue
			}
			for _, group := range account.Groups {
				if strings.EqualFold(key, group.ID) || strings.EqualFold(key, group.Name) {
					return rule
				}
			}
		}
	}
	return config.SignInGroup{}
}

// RecheckSignIn confirms provider access when establishing or refreshing a session.
func (g *Grants) RecheckSignIn(ctx context.Context, viewer int64) error {
	if g.external == nil {
		return nil
	}
	return g.external.recheck(ctx, viewer, false)
}

func (p *SignInProviders) recheck(ctx context.Context, viewer int64, force bool) error {
	var key, externalID string
	var checked, link int64
	err := p.local.db.QueryRowContext(ctx, `SELECT i.provider,i.subject,i.verified_at,i.id FROM identity_links i JOIN auth_users u ON u.id=i.viewer_id WHERE u.id=? AND u.origin='sign_in' AND i.provider LIKE 'plugin:%'`, viewer).Scan(&key, &externalID, &checked, &link)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	id := strings.TrimPrefix(key, providerPrefix)
	provider := findProvider(p.config(), id)
	account := signinwire.SignInIdentity{ExternalID: externalID}
	age := time.Since(time.Unix(checked, 0))
	manager := p.manager()
	if provider.PluginID != "" && len(provider.Groups) != 0 {
		if manager != nil {
			enabled, loadErr := manager.SignInEnabled(ctx, id)
			if loadErr == nil && enabled {
				if !force && age >= 0 && age < providerFresh {
					return nil
				}
				ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
				defer cancel()
				account, err = manager.LookupSignIn(ctx, id, externalID)
				if err == nil && account.Active && account.ExternalID != externalID {
					err = frontend.ErrIdentityUnavailable
				}
			} else if loadErr != nil {
				err = frontend.ErrIdentityUnavailable
			}
		} else {
			err = frontend.ErrIdentityUnavailable
		}
		if err != nil {
			if age >= 0 && age < providerGrace {
				return nil
			}
			return frontend.ErrIdentityUnavailable
		}
	}
	provider.PluginID = id
	account.ExternalID = externalID
	_, _, err = p.apply(ctx, provider, account, "", link)
	return err
}

func (p *SignInProviders) apply(ctx context.Context, provider config.SignInProvider, account signinwire.SignInIdentity, username string, expectedLink int64) (int64, int64, error) {
	rule := matchGroup(provider, account)
	key := providerPrefix + provider.PluginID
	now := time.Now().Unix()
	db := p.local.db
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	if err := lockProfiles(ctx, tx); err != nil {
		return 0, 0, err
	}
	// Serialize account creation, membership and policy changes across nodes.
	if err = store.LockKey(ctx, store.DialectOf(db), tx, "sign-in:"+key+":"+account.ExternalID); err != nil {
		return 0, 0, err
	}
	var viewer, link int64
	err = tx.QueryRowContext(ctx, `SELECT u.id,i.id FROM identity_links i JOIN auth_users u ON u.id=i.viewer_id WHERE i.provider=? AND i.subject=? AND u.origin='sign_in' AND u.is_owner=0`, key, account.ExternalID).Scan(&viewer, &link)
	created := errors.Is(err, sql.ErrNoRows)
	if err != nil && !created {
		return 0, 0, err
	}
	if expectedLink != 0 && link != expectedLink {
		return 0, 0, core.ErrUnauthorized
	}
	if rule.ViewerID != 0 {
		var exists bool
		if err := tx.QueryRowContext(ctx, signInTemplateExists, rule.ViewerID).Scan(&exists); err != nil {
			return 0, 0, err
		}
		if !exists {
			rule = config.SignInGroup{}
		}
	}
	if username != "" {
		// A local login name belongs to that viewer until the owner binds the
		// directory identity to them, including on provider-qualified logins.
		var reserved bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM identity_links WHERE provider='local' AND LOWER(subject)=LOWER(?) AND viewer_id<>?
			UNION ALL SELECT 1 FROM auth_users WHERE origin IN ('local','invite') AND LOWER(username)=LOWER(?) AND id<>?)`, username, viewer, username, viewer).Scan(&reserved); err != nil {
			return 0, 0, err
		}
		if reserved {
			return 0, 0, core.ErrUnauthorized
		}
	}
	if created {
		if !provider.Create || rule.ViewerID == 0 || username == "" {
			return 0, 0, core.ErrUnauthorized
		}
		err = tx.QueryRowContext(ctx, auth.InsertAccountSQL(`username,title,email,is_owner,active,origin,created_at,updated_at`, `?,?,?,0,1,'sign_in',?,?`, `RETURNING id`), username, account.DisplayName, account.Email, now, now).Scan(&viewer)
		if err != nil {
			return 0, 0, err
		}
		err = tx.QueryRowContext(ctx, `INSERT INTO identity_links(viewer_id,provider,subject,display,verified_at)
			VALUES(?,?,?,?,?) RETURNING id`, viewer, key, account.ExternalID, account.DisplayName, now).Scan(&link)
		if err != nil {
			return 0, 0, err
		}
	}
	if err = lockRefreshViewer(ctx, tx, viewer); err != nil {
		return 0, 0, err
	}
	var stillLinked bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM identity_links i JOIN auth_users u ON u.id=i.viewer_id WHERE i.id=? AND u.id=? AND u.origin='sign_in')`, link, viewer).Scan(&stillLinked); err != nil {
		return 0, 0, err
	}
	if !stillLinked {
		return 0, 0, core.ErrUnauthorized
	}
	var revoked int
	if rule.ViewerID == 0 {
		if _, err = tx.ExecContext(ctx, `UPDATE auth_users SET active=0,updated_at=? WHERE id=?`, now, viewer); err != nil {
			return 0, 0, err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE identity_links SET verified_at=0 WHERE id=?`, link); err != nil {
			return 0, 0, err
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM admin_members WHERE user_id=?`, viewer); err != nil {
			return 0, 0, err
		}
		revoked, err = revokeProviderSessions(ctx, tx, viewer)
	} else {
		revoked, err = applyProviderAccess(ctx, tx, viewer, link, rule, account, username, now)
	}
	if err != nil {
		return 0, 0, err
	}
	var enabled bool
	if err = tx.QueryRowContext(ctx, `SELECT active=1 FROM auth_users WHERE id=?`, viewer).Scan(&enabled); err != nil {
		return 0, 0, err
	}
	if err = tx.Commit(); err != nil {
		return 0, 0, err
	}
	if revoked > 0 {
		p.grants.noteRevocation()
		p.grants.emitRevoked(viewer, "viewer", "sign_in_access_changed")
	}
	if err = p.reload(ctx); err != nil {
		return 0, 0, err
	}
	if created {
		p.local.emitViewerCreated(viewer, username, "viewer", "sign_in", ViewerSettings{})
	}
	if !enabled {
		return 0, 0, core.ErrUnauthorized
	}
	return viewer, link, nil
}

func applyProviderAccess(ctx context.Context, tx *sql.Tx, viewer, link int64, rule config.SignInGroup, account signinwire.SignInIdentity, username string, now int64) (int, error) {
	if _, err := tx.ExecContext(ctx, `UPDATE auth_users SET username=CASE WHEN d.viewer_id IS NULL THEN COALESCE(NULLIF(?,''),username) ELSE username END,
		title=CASE WHEN d.viewer_id IS NULL THEN COALESCE(NULLIF(?,''),title) ELSE title END,
		email=CASE WHEN d.viewer_id IS NULL THEN ? ELSE email END,active=owner_enabled,
		(restricted,stream_limit,max_content_rating,allowed_libraries)=(SELECT
			COALESCE(original.restricted,source.restricted),
			COALESCE(original.stream_limit,source.stream_limit),
			COALESCE(original.max_content_rating,source.max_content_rating),
			COALESCE(original.allowed_libraries,CASE WHEN source.allowed_libraries IN ('[]','') AND source.plex_id IS NOT NULL
				THEN source.plex_sections ELSE source.allowed_libraries END)
			FROM auth_users source LEFT JOIN identity_directory_links original ON original.viewer_id=source.id WHERE source.id=?),
		updated_at=? FROM (SELECT (SELECT viewer_id FROM identity_directory_links WHERE viewer_id=?) AS viewer_id) d
		WHERE id=?`, username, account.DisplayName, account.Email, rule.ViewerID, now, viewer, viewer); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO safety_policies(user_id,policy)
		VALUES(?,COALESCE((SELECT CASE WHEN original.viewer_id IS NULL THEN policy.policy ELSE original.safety END
			FROM auth_users source LEFT JOIN identity_directory_links original ON original.viewer_id=source.id
			LEFT JOIN safety_policies policy ON policy.user_id=source.id WHERE source.id=?),'{}'))
		ON CONFLICT(user_id) DO UPDATE SET policy=excluded.policy WHERE safety_policies.policy<>excluded.policy`, viewer, rule.ViewerID); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO livetv_policies(user_id,data)
		VALUES(?,COALESCE((SELECT CASE WHEN original.viewer_id IS NULL THEN policy.data ELSE original.livetv END
			FROM auth_users source LEFT JOIN identity_directory_links original ON original.viewer_id=source.id
			LEFT JOIN livetv_policies policy ON policy.user_id=source.id WHERE source.id=?),'{}'))
		ON CONFLICT(user_id) DO UPDATE SET data=excluded.data WHERE livetv_policies.data<>excluded.data`, viewer, rule.ViewerID); err != nil {
		return 0, err
	}
	var rulesDoc sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT CASE WHEN original.viewer_id IS NULL THEN rules.document ELSE original.catalog_rules END
		FROM auth_users source LEFT JOIN identity_directory_links original ON original.viewer_id=source.id
		LEFT JOIN catalog_viewer_rules rules ON rules.viewer_id=source.id WHERE source.id=?`, rule.ViewerID).Scan(&rulesDoc); err != nil {
		return 0, err
	}
	if rulesDoc.Valid {
		if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_viewer_rules(viewer_id,document,revision)
			VALUES(?,?,1) ON CONFLICT(viewer_id) DO UPDATE SET document=excluded.document,revision=catalog_viewer_rules.revision+1
			WHERE catalog_viewer_rules.document<>excluded.document`, viewer, rulesDoc.String); err != nil {
			return 0, err
		}
	} else if _, err := tx.ExecContext(ctx, `DELETE FROM catalog_viewer_rules WHERE viewer_id=?`, viewer); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE identity_links SET verified_at=?,display=? WHERE id=?`, now, account.DisplayName, link); err != nil {
		return 0, err
	}
	var current int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT role_id FROM admin_members WHERE user_id=?),0)`, viewer).Scan(&current); err != nil {
		return 0, err
	}
	var role int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT id FROM admin_roles WHERE id=?),0)`, rule.RoleID).Scan(&role); err != nil {
		return 0, err
	}
	if role == current {
		return 0, nil
	}
	if role == 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM admin_members WHERE user_id=?`, viewer); err != nil {
			return 0, err
		}
	} else if _, err := tx.ExecContext(ctx, `INSERT INTO admin_members(user_id,role_id,added_at) VALUES(?,?,?)
		ON CONFLICT(user_id) DO UPDATE SET role_id=excluded.role_id`, viewer, role, now); err != nil {
		return 0, err
	}
	const console = "surface='" + grantsurface.AdminsConsole + "'"
	return revokeGrants(ctx, tx, viewer, console, console)
}
