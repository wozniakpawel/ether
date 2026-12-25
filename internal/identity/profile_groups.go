package identity

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
)

var (
	ErrProfileInput    = errors.New("invalid profile information")
	ErrProfileRevision = errors.New("profile group revision changed")
	ErrProfileGroupPIN = errors.New("profile requires a PIN in a group")
)

type ProfileGroup struct {
	ID        string  `json:"id"`
	Name      string  `json:"name"`
	ViewerIDs []int64 `json:"viewerIds"`
	Revision  int64   `json:"revision"`
	UpdatedAt int64   `json:"updatedAt,omitempty"`
}

const profileRequiresPIN = `(u.is_owner=1 OR (u.is_home=1 AND u.plex_id IS NOT NULL AND COALESCE(u.plex_home_pin,1)=1))`

func (g *Grants) ProfileGroups(ctx context.Context) ([]ProfileGroup, error) {
	rows, err := g.db.QueryContext(ctx, `SELECT g.id,g.name,g.revision,g.updated_at,m.viewer_id FROM vela_profile_groups g LEFT JOIN vela_profile_group_members m ON m.group_id=g.id ORDER BY LOWER(g.name),g.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	groups := []ProfileGroup{}
	for rows.Next() {
		group := ProfileGroup{ViewerIDs: []int64{}}
		var member sql.NullInt64
		if err := rows.Scan(&group.ID, &group.Name, &group.Revision, &group.UpdatedAt, &member); err != nil {
			return nil, err
		}
		if len(groups) == 0 || groups[len(groups)-1].ID != group.ID {
			groups = append(groups, group)
		}
		if member.Valid {
			last := &groups[len(groups)-1]
			last.ViewerIDs = append(last.ViewerIDs, member.Int64)
		}
	}
	for i := range groups {
		slices.Sort(groups[i].ViewerIDs)
	}
	return groups, rows.Err()
}

func (g *Grants) SaveProfileGroup(ctx context.Context, group ProfileGroup) (ProfileGroup, error) {
	group.Name = strings.TrimSpace(group.Name)
	if group.Name == "" || utf8.RuneCountInString(group.Name) > 100 || group.ViewerIDs == nil || (group.ID != "" && group.Revision < 1) {
		return ProfileGroup{}, ErrProfileInput
	}
	slices.Sort(group.ViewerIDs)
	group.ViewerIDs = slices.Compact(group.ViewerIDs)
	tx, err := g.beginProfiles(ctx)
	if err != nil {
		return ProfileGroup{}, err
	}
	defer tx.Rollback()
	group.UpdatedAt = g.now().UnixMilli()
	if group.ID == "" {
		group.ID, err = randomCredential("pg_")
		if err == nil {
			_, err = tx.ExecContext(ctx, `INSERT INTO vela_profile_groups(id,name,revision,updated_at) VALUES(?,?,1,?)`, group.ID, group.Name, group.UpdatedAt)
		}
		group.Revision = 1
	} else {
		err = tx.QueryRowContext(ctx, `UPDATE vela_profile_groups SET name=?,revision=revision+1,updated_at=? WHERE id=? AND revision=? RETURNING revision`,
			group.Name, group.UpdatedAt, group.ID, group.Revision).Scan(&group.Revision)
		if errors.Is(err, sql.ErrNoRows) {
			err = ErrProfileRevision
		}
	}
	if err != nil {
		return ProfileGroup{}, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM vela_profile_group_members WHERE group_id=?`, group.ID); err != nil {
		return ProfileGroup{}, err
	}
	for _, viewer := range group.ViewerIDs {
		var missingPIN bool
		err := tx.QueryRowContext(ctx, `SELECT `+profileRequiresPIN+` AND p.viewer_id IS NULL FROM auth_users u LEFT JOIN vela_profile_pins p ON p.viewer_id=u.id WHERE u.id=? AND u.origin<>'dlna_guest'`, viewer).Scan(&missingPIN)
		if errors.Is(err, sql.ErrNoRows) {
			return ProfileGroup{}, core.ErrNotFound
		}
		if err != nil {
			return ProfileGroup{}, err
		}
		if missingPIN {
			return ProfileGroup{}, ErrProfileGroupPIN
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO vela_profile_group_members(group_id,viewer_id) VALUES(?,?)`, group.ID, viewer); err != nil {
			return ProfileGroup{}, err
		}
	}
	scopes, err := revokeUnsharedProfiles(ctx, tx)
	if err != nil {
		return ProfileGroup{}, err
	}
	return group, g.commitProfileRevocations(tx, scopes)
}

func (g *Grants) DeleteProfileGroup(ctx context.Context, id string, revision int64) error {
	tx, err := g.beginProfiles(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	err = tx.QueryRowContext(ctx, `DELETE FROM vela_profile_groups WHERE id=? AND revision=? RETURNING id`, id, revision).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrProfileRevision
	}
	if err != nil {
		return err
	}
	scopes, err := revokeUnsharedProfiles(ctx, tx)
	if err != nil {
		return err
	}
	return g.commitProfileRevocations(tx, scopes)
}

func validProfilePIN(pin string) bool {
	if len(pin) < 4 || len(pin) > 12 {
		return false
	}
	for _, digit := range pin {
		if digit < '0' || digit > '9' {
			return false
		}
	}
	return true
}

func (g *Grants) SetProfilePIN(ctx context.Context, viewer int64, pin *string) error {
	var hash string
	if pin != nil {
		if !validProfilePIN(*pin) {
			return ErrProfileInput
		}
		select {
		case loginKDFSlots <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
		var err error
		hash, err = hashPasswordWith(argonCurrent, *pin)
		<-loginKDFSlots
		if err != nil {
			return err
		}
	}
	tx, err := g.beginProfiles(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var required bool
	err = tx.QueryRowContext(ctx, `SELECT `+profileRequiresPIN+` AND EXISTS(SELECT 1 FROM vela_profile_group_members WHERE viewer_id=u.id)
	FROM auth_users u WHERE u.id=? AND u.origin<>'dlna_guest'`, viewer).Scan(&required)
	if errors.Is(err, sql.ErrNoRows) {
		return core.ErrNotFound
	}
	if err != nil {
		return err
	}
	if required && pin == nil {
		return ErrProfileGroupPIN
	}
	if pin == nil {
		res, err := tx.ExecContext(ctx, `DELETE FROM vela_profile_pins WHERE viewer_id=?`, viewer)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return err
		}
	} else if _, err = tx.ExecContext(ctx, `INSERT INTO vela_profile_pins(viewer_id,password_hash,revision) VALUES(?,?,1)
	ON CONFLICT(viewer_id) DO UPDATE SET password_hash=excluded.password_hash,revision=vela_profile_pins.revision+1`, viewer, hash); err != nil {
		return err
	}
	scopes, err := revokeProfileFamilies(ctx, tx, false, `s.viewer_id=? AND s.anchor_id<>s.viewer_id`, viewer)
	if err != nil {
		return err
	}
	return g.commitProfileRevocations(tx, scopes)
}

const profileCommonGroup = `EXISTS (
 SELECT 1 FROM vela_profile_group_members a
 JOIN vela_profile_group_members b ON b.group_id=a.group_id
 JOIN vela_profile_group_members c ON c.group_id=a.group_id
 WHERE a.viewer_id=s.anchor_id AND b.viewer_id=s.active_id AND c.viewer_id=u.id
)`

// Flip this policy to return the device to its signed-in viewer on refresh.
const returnToAnchorOnGroupRemoval = false

func revokeUnsharedProfiles(ctx context.Context, tx *sql.Tx) ([]string, error) {
	return revokeProfileFamilies(ctx, tx, returnToAnchorOnGroupRemoval, `s.anchor_id<>s.viewer_id AND NOT EXISTS (
	SELECT 1 FROM vela_profile_group_members a JOIN vela_profile_group_members b ON b.group_id=a.group_id
	WHERE a.viewer_id=s.anchor_id AND b.viewer_id=s.viewer_id)`)
}

func revokeProfileFamilies(ctx context.Context, tx *sql.Tx, returnToAnchor bool, predicate string, args ...any) ([]string, error) {
	families := `SELECT s.family_id FROM vela_profile_sessions s WHERE ` + predicate
	query := `UPDATE identity_refresh_families SET revoked=1 WHERE revoked=0 AND id IN (` + families + `) RETURNING id`
	if returnToAnchor {
		query = `UPDATE vela_profile_sessions SET return_pending=1 WHERE family_id IN (` + families + `) AND
		EXISTS(SELECT 1 FROM identity_refresh_families f JOIN identity_grants g ON g.hash=f.access_hash
		WHERE f.id=vela_profile_sessions.family_id AND f.revoked=0 AND g.revoked=0) RETURNING family_id`
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	var scopes []string
	for rows.Next() {
		var scope string
		if err := rows.Scan(&scope); err != nil {
			rows.Close()
			return nil, err
		}
		scopes = append(scopes, scope)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE identity_grants SET revoked=1 WHERE revoked=0 AND hash IN
	(SELECT access_hash FROM identity_refresh_families WHERE id IN (`+families+`))`, args...)
	return scopes, err
}

func (g *Grants) commitProfileRevocations(tx *sql.Tx, scopes []string) error {
	if err := g.commitProfiles(tx); err != nil {
		return err
	}
	g.revocations.Add(1)
	g.notifyProfileRevocations(scopes)
	return nil
}

func (g *Grants) beginProfiles(ctx context.Context) (*sql.Tx, error) {
	return beginProfileMutation(ctx, g.db)
}

func beginProfileMutation(ctx context.Context, db *sql.DB) (*sql.Tx, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	if err := lockProfiles(ctx, tx); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	return tx, nil
}

func (g *Grants) commitProfiles(tx *sql.Tx) error {
	if err := tx.Commit(); err != nil {
		return err
	}
	g.gen.Add(1)
	return nil
}

func (g *Grants) ProfilePINSet(ctx context.Context, viewer int64) (bool, error) {
	var set bool
	err := g.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM vela_profile_pins WHERE viewer_id=?)`, viewer).Scan(&set)
	return set, err
}

// CheckLivePIN uses the profile switcher's PIN and attempt budget. A setup
// request can create a missing PIN, but cannot replace one another request set.
func CheckLivePIN(ctx context.Context, db *sql.DB, viewer int64, request core.LivePIN) error {
	var hash string
	err := db.QueryRowContext(ctx, `SELECT password_hash FROM vela_profile_pins WHERE viewer_id=?`, viewer).Scan(&hash)
	create := errors.Is(err, sql.ErrNoRows)
	if err != nil && !create {
		return err
	}
	if create && !request.Create {
		return core.ErrLivePINSetup
	}
	if request.PIN == "" {
		return core.ErrLivePINRequired
	}
	select {
	case loginKDFSlots <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-loginKDFSlots }()
	tx, err := beginProfileMutation(ctx, db)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := countProfileAttempts(ctx, tx, viewer, request.Device, time.Now().UnixMilli()); err != nil {
		return err
	}
	if !validProfilePIN(request.PIN) {
		if err := tx.Commit(); err != nil {
			return err
		}
		return core.ErrLivePINIncorrect
	}

	if create {
		hash, err = hashPasswordWith(argonCurrent, request.PIN)
		if err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO vela_profile_pins(viewer_id,password_hash,revision)
			SELECT id,?,1 FROM auth_users WHERE id=? AND active=1 AND origin<>'dlna_guest'
			ON CONFLICT(viewer_id) DO NOTHING`, hash, viewer)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return core.ErrLivePINRequired
		}
	} else {
		var current string
		err := tx.QueryRowContext(ctx, `SELECT password_hash FROM vela_profile_pins WHERE viewer_id=?`, viewer).Scan(&current)
		if errors.Is(err, sql.ErrNoRows) {
			return core.ErrLivePINSetup
		}
		if err != nil {
			return err
		}
		if current != hash || !verifyPassword(current, request.PIN) {
			if err := tx.Commit(); err != nil {
				return err
			}
			return core.ErrLivePINIncorrect
		}
	}
	return tx.Commit()
}
