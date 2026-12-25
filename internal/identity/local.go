package identity

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/argon2"

	"github.com/braedonsaunders/ether/internal/core"
	_ "github.com/braedonsaunders/ether/internal/identity/schema"
)

// Local authenticates unique local usernames, independent of display names.
// Membership is checked at authentication time against the viewer record.
type Local struct {
	external        *SignInProviders
	db              *sql.DB
	verify          func(string, string) bool
	onViewerCreated atomic.Pointer[func(viewerID int64, username, role, source string, settings ViewerSettings)]
	background      *backgroundWrites
}

// SetOnViewerCreated installs an optional observer invoked after a local viewer
// or owner account is created or activated.
func (l *Local) SetOnViewerCreated(fn func(viewerID int64, username, role, source string, settings ViewerSettings)) {
	if l == nil {
		return
	}
	if fn == nil {
		l.onViewerCreated.Store(nil)
		return
	}
	l.onViewerCreated.Store(&fn)
}

func (l *Local) emitViewerCreated(viewerID int64, username, role, source string, settings ViewerSettings) {
	if l == nil {
		return
	}
	if fn := l.onViewerCreated.Load(); fn != nil && *fn != nil {
		(*fn)(viewerID, username, role, source, settings)
	}
}

var loginKDFSlots = make(chan struct{}, 4)

const dummyPasswordHash = "$argon2id$v=19$m=19456,t=2,p=1$AAAAAAAAAAAAAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

func NewLocal(db *sql.DB) (*Local, error) {
	if db == nil {
		return nil, errors.New("identity: database required")
	}
	return &Local{db: db, verify: verifyPassword, background: backgroundFor(db)}, nil
}

func validUsername(s string) bool {
	return len(s) > 0 && len(s) <= 128 && strings.TrimSpace(s) == s && !strings.ContainsAny(s, "\x00\r\n")
}

// argonProfile is one accepted Argon2id parameter set. New passwords use the
// OWASP minimum (19 MiB, two iterations, one lane). The older 64 MiB profile
// still verifies so existing credentials keep working, and a successful check
// rewrites them. Parameters outside these two sets are rejected: a stored
// hash must not be able to demand unbounded memory.
type argonProfile struct {
	memory, time uint32
	threads      uint8
}

func (p argonProfile) prefix() string {
	return fmt.Sprintf("$argon2id$v=19$m=%d,t=%d,p=%d$", p.memory, p.time, p.threads)
}

var (
	argonCurrent = argonProfile{memory: 19 * 1024, time: 2, threads: 1}
	argonLegacy  = argonProfile{memory: 64 * 1024, time: 3, threads: 1}
)

const MinPasswordLength = 12

var ErrPasswordTooShort = errors.New("identity: password must be at least 12 characters")

// hashPassword uses a fresh salt and the current Argon2id profile.
// New passwords must be at least MinPasswordLength bytes; existing shorter
// passwords still verify and rehash through hashPasswordWith.
func hashPassword(password string) (string, error) {
	if len(password) < MinPasswordLength {
		return "", ErrPasswordTooShort
	}
	return hashPasswordWith(argonCurrent, password)
}

// ErrCurrentPassword indicates that the viewer must prove their existing password.
var ErrCurrentPassword = fmt.Errorf("identity: incorrect current password: %w", core.ErrUnauthorized)

func passwordHashForChange(ctx context.Context, oldHash, current, password string) (string, error) {
	if len(password) < MinPasswordLength {
		return "", ErrPasswordTooShort
	}
	select {
	case loginKDFSlots <- struct{}{}:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	defer func() { <-loginKDFSlots }()
	if oldHash != "" && !verifyPassword(oldHash, current) {
		return "", ErrCurrentPassword
	}
	return hashPassword(password)
}

func hashPasswordWith(profile argonProfile, password string) (string, error) {
	if len(password) == 0 || len(password) > 1024 {
		return "", errors.New("identity: invalid password length")
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	hash := argon2.IDKey([]byte(password), salt, profile.time, profile.memory, profile.threads, 32)
	return profile.prefix() + base64.RawStdEncoding.EncodeToString(salt) + "$" + base64.RawStdEncoding.EncodeToString(hash), nil
}

func verifyPassword(encoded, password string) bool {
	if len(password) == 0 || len(password) > 1024 {
		return false
	}
	profile, rest, ok := argonProfileOf(encoded)
	if !ok {
		return false
	}
	fields := strings.Split(rest, "$")
	if len(fields) != 2 || len(fields[0]) != 22 || len(fields[1]) != 43 {
		return false
	}
	salt, err := base64.RawStdEncoding.Strict().DecodeString(fields[0])
	if err != nil || len(salt) != 16 {
		return false
	}
	want, err := base64.RawStdEncoding.Strict().DecodeString(fields[1])
	if err != nil || len(want) != 32 {
		return false
	}
	got := argon2.IDKey([]byte(password), salt, profile.time, profile.memory, profile.threads, 32)
	return subtle.ConstantTimeCompare(got, want) == 1
}

func argonProfileOf(encoded string) (argonProfile, string, bool) {
	for _, profile := range []argonProfile{argonCurrent, argonLegacy} {
		prefix := profile.prefix()
		if strings.HasPrefix(encoded, prefix) {
			return profile, strings.TrimPrefix(encoded, prefix), true
		}
	}
	return argonProfile{}, "", false
}

// Create links a username and password to an existing viewer. Database
// uniqueness prevents two identities from claiming the same username.
func (l *Local) Create(ctx context.Context, viewerID int64, username, password string) error {
	if viewerID <= 0 || !validUsername(username) {
		return errors.New("identity: invalid local identity")
	}
	hash, err := hashPassword(password)
	if err != nil {
		return err
	}
	result, err := l.db.ExecContext(ctx, `INSERT INTO identity_links (viewer_id,provider,subject,display,verified_at,password_hash) SELECT ?, 'local', ?, ?, ?, ? WHERE EXISTS(SELECT 1 FROM auth_users WHERE id=? AND origin NOT IN ('dlna_guest','sign_in'))`, viewerID, username, username, time.Now().Unix(), hash, viewerID)
	if err != nil {
		return fmt.Errorf("identity: create local identity: %w", err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return core.ErrUnauthorized
	}
	return nil
}

// SetPassword resets a linked local credential by viewer and username.
func (l *Local) SetPassword(ctx context.Context, viewerID int64, username, password string) error {
	if viewerID <= 0 || !validUsername(username) {
		return errors.New("identity: invalid local identity")
	}
	hash, err := hashPassword(password)
	if err != nil {
		return err
	}
	result, err := l.db.ExecContext(ctx, `UPDATE identity_links SET password_hash=? WHERE viewer_id=? AND provider='local' AND subject=? AND EXISTS(SELECT 1 FROM auth_users WHERE id=? AND origin NOT IN ('dlna_guest','sign_in'))`, hash, viewerID, username, viewerID)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return core.ErrNotFound
	}
	return nil
}

// Authenticate returns the viewer and identity IDs only for active members.
func (l *Local) Authenticate(ctx context.Context, username, password string) (viewerID, identityID int64, err error) {
	if !validUsername(username) || len(password) == 0 || len(password) > 1024 {
		return 0, 0, core.ErrUnauthorized
	}
	var hash string
	err = l.db.QueryRowContext(ctx, `SELECT l.viewer_id,l.id,l.password_hash FROM identity_links l JOIN auth_users u ON u.id=l.viewer_id WHERE l.provider='local' AND l.subject=? AND u.active=1 AND u.origin NOT IN ('dlna_guest','sign_in')`, username).Scan(&viewerID, &identityID, &hash)
	missing := errors.Is(err, sql.ErrNoRows)
	if err != nil && !missing {
		return 0, 0, notJudged(err)
	}
	if missing {
		hash = dummyPasswordHash
	}
	select {
	case loginKDFSlots <- struct{}{}:
	case <-ctx.Done():
		return 0, 0, ctx.Err()
	}
	verified := l.verify(hash, password)
	<-loginKDFSlots
	if missing || !verified {
		return 0, 0, core.ErrUnauthorized
	}
	if strings.HasPrefix(hash, argonLegacy.prefix()) {
		l.background.start(func() { l.rehash(viewerID, username, password, hash) })
	}
	return viewerID, identityID, nil
}

// rehash replaces a legacy Argon2id encoding after it has already verified.
// A failed rewrite leaves the old hash in place for the next sign-in.
func (l *Local) rehash(viewerID int64, username, password, oldHash string) {
	hash, err := hashPasswordWith(argonCurrent, password)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = l.db.ExecContext(ctx, `UPDATE identity_links SET password_hash=? WHERE viewer_id=? AND provider='local' AND subject=? AND password_hash=?`, hash, viewerID, username, oldHash)
}

// HasPassword reports whether an active viewer has a local password identity.
func (l *Local) HasPassword(ctx context.Context, viewerID int64) (bool, error) {
	var found bool
	err := l.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM identity_links i JOIN auth_users u ON u.id=i.viewer_id WHERE i.viewer_id=? AND i.provider='local' AND i.password_hash<>'' AND u.active=1 AND u.origin<>'dlna_guest')`, viewerID).Scan(&found)
	return found, err
}
