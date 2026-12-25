// Package auth implements core.Auth: it maps the X-Plex-Token a Plex app
// presents to an Ether user, and keeps the users table with per-user
// settings (stream limit, content rating cap, languages, sections).
//
// A token is recognised, in order, as
//
//  1. the server's own token (the owner),
//  2. a server access token synced from plex.tv for the owner or a friend,
//  3. any other plex.tv token, validated against plex.tv (GET /api/v2/user)
//     and checked for access to this server (owner id, synced friend, or
//     the server in that token's resources list).
//
// Results of (3) are cached (positive and negative) so plex.tv is asked at
// most once per token per TTL; during a plex.tv outage a previously valid
// token keeps working for StaleTTL.
package auth

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/flight"
	identityschema "github.com/braedonsaunders/ether/internal/identity/schema"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("auth", 1, `
CREATE TABLE auth_users (
	id                 INTEGER PRIMARY KEY AUTOINCREMENT,
	plex_id            INTEGER NOT NULL UNIQUE,
	uuid               TEXT    NOT NULL DEFAULT '',
	username           TEXT    NOT NULL DEFAULT '',
	title              TEXT    NOT NULL DEFAULT '',
	email              TEXT    NOT NULL DEFAULT '',
	thumb              TEXT    NOT NULL DEFAULT '',
	is_owner           INTEGER NOT NULL DEFAULT 0,
	is_home            INTEGER NOT NULL DEFAULT 0,
	restricted         INTEGER NOT NULL DEFAULT 0,
	active             INTEGER NOT NULL DEFAULT 1,
	origin             TEXT    NOT NULL DEFAULT 'friend',
	plex_sections      TEXT    NOT NULL DEFAULT '[]',
	stream_limit       INTEGER NOT NULL DEFAULT 0,
	max_content_rating TEXT    NOT NULL DEFAULT '',
	subtitle_languages TEXT    NOT NULL DEFAULT '[]',
	audio_languages    TEXT    NOT NULL DEFAULT '[]',
	allowed_sections   TEXT    NOT NULL DEFAULT '[]',
	created_at         INTEGER NOT NULL,
	updated_at         INTEGER NOT NULL,
	last_seen_at       INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE auth_tokens (
	token_hash TEXT    PRIMARY KEY,
	user_id    INTEGER NOT NULL REFERENCES auth_users(id) ON DELETE CASCADE,
	source     TEXT    NOT NULL,
	created_at INTEGER NOT NULL
);
CREATE INDEX auth_tokens_user ON auth_tokens(user_id);
`)
	// At most one owner, enforced by the database so concurrent SetOwner
	// calls on different nodes cannot both win. Older databases could hold
	// several owner rows; keep the most recently updated one.
	store.Register("auth", 2, `
UPDATE auth_users SET is_owner=0 WHERE is_owner=1 AND id <> (
	SELECT id FROM auth_users WHERE is_owner=1 ORDER BY updated_at DESC, id DESC LIMIT 1);
CREATE UNIQUE INDEX auth_users_one_owner ON auth_users(is_owner) WHERE is_owner=1;
`)
	// SQLite enforces foreign keys for the whole migration transaction, and
	// PRAGMA foreign_keys cannot be changed inside one. auth_tokens and
	// auth_delegations exist by version 3 and are copied below. auth_sessions
	// is created only after every auth version on a fresh database, but a
	// delivered 9503 database already has it referencing auth_users with
	// ON DELETE CASCADE. RegisterAfter cannot run anything between auth
	// versions, so the SQLite apply preserves that table when it is present.
	store.Register("auth", 4, sqliteAuthV4)
	store.RegisterDialect("auth", 4, store.Postgres, `ALTER TABLE auth_users ALTER COLUMN plex_id DROP NOT NULL;`)
	store.RegisterSQLiteApply("auth", 4, applySQLiteAuthV4)
	// v0.3.8: viewer sharing is library sharing (§1.4). Values carry over
	// because Movies=1 and Shows=2 already are the library ids. RENAME
	// COLUMN has the same syntax on SQLite and PostgreSQL, and the
	// logical-restore history reads it from this SQL.
	store.Register("auth", 9, `ALTER TABLE auth_users RENAME COLUMN allowed_sections TO allowed_libraries;`)
	// v0.3.19: MediaBrowser IsHidden policy persists on the viewer row.
	store.Register("auth", 10, `ALTER TABLE auth_users ADD COLUMN hidden INTEGER NOT NULL DEFAULT 0;`)
	store.Register("auth", 12, `ALTER TABLE auth_users ADD COLUMN plex_home_pin INTEGER;`)

}

// ViewerCascadeForeignKeySQL is the column constraint for rows that must be
// deleted with their viewer. Migrations that use it must run after auth.
const ViewerCascadeForeignKeySQL = `REFERENCES auth_users(id) ON DELETE CASCADE`

// sqliteAuthV4 rebuilds auth_users so plex_id may be null. It copies the
// dependents that version 3 always has. auth_sessions is not named here:
// a fresh database does not have that table yet.
const sqliteAuthV4 = `
CREATE TEMP TABLE auth_tokens_saved AS SELECT * FROM auth_tokens;
CREATE TEMP TABLE auth_delegations_saved AS SELECT * FROM auth_delegations;
DROP TABLE auth_tokens;
DROP TABLE auth_delegations;
CREATE TABLE auth_users_new (
	id                 INTEGER PRIMARY KEY AUTOINCREMENT,
	plex_id            INTEGER UNIQUE,
	uuid               TEXT    NOT NULL DEFAULT '',
	username           TEXT    NOT NULL DEFAULT '',
	title              TEXT    NOT NULL DEFAULT '',
	email              TEXT    NOT NULL DEFAULT '',
	thumb              TEXT    NOT NULL DEFAULT '',
	is_owner           INTEGER NOT NULL DEFAULT 0,
	is_home            INTEGER NOT NULL DEFAULT 0,
	restricted         INTEGER NOT NULL DEFAULT 0,
	active             INTEGER NOT NULL DEFAULT 1,
	origin             TEXT    NOT NULL DEFAULT 'friend',
	plex_sections      TEXT    NOT NULL DEFAULT '[]',
	stream_limit       INTEGER NOT NULL DEFAULT 0,
	max_content_rating TEXT    NOT NULL DEFAULT '',
	subtitle_languages TEXT    NOT NULL DEFAULT '[]',
	audio_languages    TEXT    NOT NULL DEFAULT '[]',
	allowed_sections   TEXT    NOT NULL DEFAULT '[]',
	created_at         INTEGER NOT NULL,
	updated_at         INTEGER NOT NULL,
	last_seen_at       INTEGER NOT NULL DEFAULT 0
);
INSERT INTO auth_users_new (
	id, plex_id, uuid, username, title, email, thumb, is_owner, is_home,
	restricted, active, origin, plex_sections, stream_limit, max_content_rating,
	subtitle_languages, audio_languages, allowed_sections, created_at, updated_at, last_seen_at
)
SELECT id, plex_id, uuid, username, title, email, thumb, is_owner, is_home,
	restricted, active, origin, plex_sections, stream_limit, max_content_rating,
	subtitle_languages, audio_languages, allowed_sections, created_at, updated_at, last_seen_at
FROM auth_users;
DROP TABLE auth_users;
ALTER TABLE auth_users_new RENAME TO auth_users;
CREATE UNIQUE INDEX auth_users_one_owner ON auth_users(is_owner) WHERE is_owner=1;
CREATE TABLE auth_tokens (token_hash TEXT PRIMARY KEY, user_id INTEGER NOT NULL REFERENCES auth_users(id) ON DELETE CASCADE, source TEXT NOT NULL, created_at INTEGER NOT NULL);
INSERT INTO auth_tokens SELECT * FROM auth_tokens_saved;
DROP TABLE auth_tokens_saved;
CREATE INDEX auth_tokens_user ON auth_tokens(user_id);
CREATE TABLE auth_delegations (token_hash TEXT PRIMARY KEY, user_id INTEGER NOT NULL REFERENCES auth_users(id) ON DELETE CASCADE, expires_at INTEGER NOT NULL);
INSERT INTO auth_delegations SELECT * FROM auth_delegations_saved;
DROP TABLE auth_delegations_saved;
CREATE INDEX auth_delegations_user ON auth_delegations(user_id);
`

var sqliteAuthSessionColumns = []string{"token_hash", "user_id", "created_at", "expires_at"}

// applySQLiteAuthV4 is the SQLite body of auth/4. Delivered databases keep
// every existing auth_sessions row, including expired ones still stored.
// Revoked sessions are already deleted and are not inserted. Tables other
// than tokens, delegations, and sessions that reference auth_users stop the
// rebuild; this binary does not have a proven copy plan for them.
func applySQLiteAuthV4(ctx context.Context, tx *sql.Tx) error {
	children, err := sqliteTablesReferencing(ctx, tx, "auth_users")
	if err != nil {
		return err
	}
	var unexpected []string
	sessions := false
	for _, name := range children {
		switch name {
		case "auth_tokens", "auth_delegations":
		case "auth_sessions":
			sessions = true
		default:
			unexpected = append(unexpected, name)
		}
	}
	if len(unexpected) > 0 {
		// Before any copy or DROP. An unhandled child must not cascade.
		return fmt.Errorf("auth/4: refusing rebuild because unhandled tables reference auth_users: %s", strings.Join(unexpected, ", "))
	}
	if sessions {
		cols, err := sqliteTableColumns(ctx, tx, "auth_sessions")
		if err != nil {
			return err
		}
		if strings.Join(cols, ",") != strings.Join(sqliteAuthSessionColumns, ",") {
			return fmt.Errorf("auth/4: auth_sessions columns are %s, want %s", strings.Join(cols, ","), strings.Join(sqliteAuthSessionColumns, ","))
		}
		if _, err := tx.ExecContext(ctx, `CREATE TEMP TABLE auth_sessions_saved AS SELECT token_hash, user_id, created_at, expires_at FROM auth_sessions`); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, sqliteAuthV4); err != nil {
		return err
	}
	if !sessions {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO auth_sessions(token_hash, user_id, created_at, expires_at)
 SELECT token_hash, user_id, created_at, expires_at FROM auth_sessions_saved`); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DROP TABLE auth_sessions_saved`)
	return err
}

func sqliteTablesReferencing(ctx context.Context, tx *sql.Tx, parent string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		return nil, err
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return nil, err
		}
		names = append(names, name)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, name := range names {
		fks, err := tx.QueryContext(ctx, `SELECT "table" FROM pragma_foreign_key_list(`+quoteSQLiteIdent(name)+`)`)
		if err != nil {
			return nil, err
		}
		referenced := false
		for fks.Next() {
			var table string
			if err := fks.Scan(&table); err != nil {
				fks.Close()
				return nil, err
			}
			if table == parent {
				referenced = true
			}
		}
		err = fks.Err()
		fks.Close()
		if err != nil {
			return nil, err
		}
		if referenced {
			out = append(out, name)
		}
	}
	return out, nil
}

func sqliteTableColumns(ctx context.Context, tx *sql.Tx, table string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT name FROM pragma_table_info(`+quoteSQLiteIdent(table)+`) ORDER BY cid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		cols = append(cols, name)
	}
	return cols, rows.Err()
}

func quoteSQLiteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// User origins.
const (
	originFriend    = "friend"    // from the plex.tv friend sync
	originValidated = "validated" // first seen through plex.tv validation
)

// Token sources in auth_tokens.
const (
	sourceServer = "server" // the server token (owner)
	sourceFriend = "friend" // synced access tokens (owner's or a friend's)
)

// Validator checks tokens Ether does not already know against plex.tv.
type Validator interface {
	// Account returns the account behind token. An error matching
	// core.ErrUnauthorized means the token is invalid; other errors mean
	// plex.tv could not answer.
	Account(ctx context.Context, token string) (*plextv.Account, error)
	// HasServer checks whether the account owns or has shared access to the
	// claimed server.
	HasServer(ctx context.Context, token string, accountID, ownerID int64) (bool, error)
}

// PlexTVValidator is the production Validator.
type PlexTVValidator struct {
	Client       *plextv.Client
	MachineID    string
	ClaimedOwner func() int64
}

// Account implements Validator.
func (v PlexTVValidator) Account(ctx context.Context, token string) (*plextv.Account, error) {
	return v.Client.User(ctx, token)
}

// HasServer implements Validator.
func (v PlexTVValidator) HasServer(ctx context.Context, token string, accountID, ownerID int64) (bool, error) {
	if accountID <= 0 || ownerID <= 0 || v.MachineID == "" || v.ClaimedOwner == nil || v.ClaimedOwner() != ownerID {
		return false, core.ErrUnauthorized
	}
	resources, err := v.Client.Resources(ctx, token)
	if err != nil {
		return false, err
	}
	if v.ClaimedOwner() != ownerID {
		return false, core.ErrUnauthorized
	}
	for _, resource := range resources {
		if !strings.EqualFold(resource.ClientIdentifier, v.MachineID) || !resource.ProvidesServer() {
			continue
		}
		if resource.Owned {
			if accountID == ownerID {
				return true, nil
			}
		} else if resource.OwnerID != nil && *resource.OwnerID == ownerID {
			return true, nil
		}
	}
	return false, nil
}

// Options configures the Service.
type Options struct {
	AsyncProfileRefresh bool
	Sealer              config.FieldSealer
	// Validator checks unknown tokens; nil means only server and synced
	// tokens are accepted.
	Validator Validator
	// RefreshUnknownToken, when set, runs a rate-limited friend/access-token
	// sync when an unrecognised token arrives, so a newly granted server
	// access token is accepted without waiting for the periodic sync.
	RefreshUnknownToken func(context.Context) error
	// CacheTTL is how long a plex.tv-validated token is trusted (15m).
	CacheTTL time.Duration
	// NegativeTTL is how long a rejected token is remembered (2m).
	NegativeTTL time.Duration
	// StaleTTL lets a validated token keep working this long past CacheTTL
	// while plex.tv is unreachable (24h).
	StaleTTL time.Duration
	// MaxCacheEntries bounds the token caches (10000).
	MaxCacheEntries int
	// MaxConcurrentValidations bounds distinct unknown tokens being checked
	// with plex.tv (16). Excess requests fail fast; cached tokens still work.
	MaxConcurrentValidations int
	Logger                   *slog.Logger
	Now                      func() time.Time
}

type cacheEntry struct {
	userID  int64
	expires time.Time
	seq     uint64
}

// Service implements core.Auth and plextv.UserSync.
type Service struct {
	profileWrites   *store.Outbox[int64, func(context.Context) error]
	sessionRenewals *store.Outbox[string, int64]
	db              *sql.DB
	o               Options
	log             *slog.Logger

	mu           sync.RWMutex
	users        map[int64]*row  // by local id
	byPlex       map[int64]int64 // plex id -> local id
	tokens       map[string]int64
	serverTokens map[string]bool
	pos          map[string]cacheEntry
	neg          map[string]negEntry
	inflight     flight.Group[string, validation]
	ownerPlexID  int64
	plexDefaults map[int64]PlexViewerDefaults
	gen          atomic.Uint64
	access       atomic.Uint64 // without pictures and languages
	plexEpoch    atomic.Int64

	activeHomeProfiles int // protected by mu and published with users
	hasCachedHome      bool
	homeSyncedOwnerID  int64

	incarnation uint64
	entrySeq    uint64
	receiptSeq  uint64
	receipts    map[uint64]receipt
	idsByHash   map[string][]uint64
	tokenGen    map[string]uint64

	membershipMu         sync.Mutex // serializes validation writes with authoritative revocation
	viewerParticipantsMu sync.Mutex
	viewerParticipants   []ViewerParticipant
	reloadMu             sync.Mutex // orders database snapshots through publication; acquired before mu
	seenMu               sync.Mutex
	seen                 map[int64]time.Time // pending last_seen_at writes

	refreshMu   sync.RWMutex
	refreshFunc func(context.Context) error

	onViewerEvent atomic.Pointer[func(ViewerEvent)]

	invalMu     sync.Mutex
	inval       *clusterbus.Invalidator // nil on a standalone server
	viewerInval *clusterbus.Invalidator
}

// ViewerEvent describes a viewer membership, access, or session lifecycle change.
type ViewerEvent struct {
	Kind             string // "joined", "deactivated", "merged", "access_changed", "grant_revoked"
	ViewerID         int64
	Username         string
	Role             string
	Source           string
	Reason           string
	Actor            string
	FromViewerID     int64
	IntoViewerID     int64
	StreamLimit      int
	MaxContentRating string
	AllowedLibraries []core.LibraryID
	PreferredQuality string
	MaxHeight        int
	MaxBitrateKbps   int
	GrantKind        string
}

// SetOnViewerEvent installs an optional non-blocking observer for viewer lifecycle events.
func (s *Service) SetOnViewerEvent(fn func(ViewerEvent)) {
	if s == nil {
		return
	}
	if fn == nil {
		s.onViewerEvent.Store(nil)
		return
	}
	s.onViewerEvent.Store(&fn)
}

func (s *Service) emitViewerEvent(ev ViewerEvent) {
	if s == nil {
		return
	}
	if fn := s.onViewerEvent.Load(); fn != nil && *fn != nil {
		(*fn)(ev)
	}
}

// SetUnknownTokenRefresher installs or replaces the callback invoked when an
// unrecognised token arrives before falling back to plex.tv validation.
func (s *Service) SetUnknownTokenRefresher(fn func(context.Context) error) {
	s.refreshMu.Lock()
	s.refreshFunc = fn
	s.refreshMu.Unlock()
}

func (s *Service) unknownTokenRefresher() func(context.Context) error {
	s.refreshMu.RLock()
	fn := s.refreshFunc
	s.refreshMu.RUnlock()
	return fn
}

// Generation changes when cached household access or viewer settings change.
func (s *Service) Generation() uint64 {
	if s == nil {
		return 0
	}
	return s.gen.Load()
}

// AccessGeneration changes when what a viewer may see may have changed, and not
// for a new picture or the languages somebody chose.
func (s *Service) AccessGeneration() uint64 {
	if s == nil {
		return 0
	}
	return s.access.Load()
}

func (s *Service) accessChanged() {
	s.access.Add(1)
	s.gen.Add(1)
}

type row struct {
	core.User
	Active       bool
	Origin       string
	Home         bool
	Restricted   bool
	PlexSections []int
	LastSeen     time.Time
	// OwnerEnabled is the owner's pause decision (owner_enabled);
	// PlexShared is whether plex.tv still shares the server with this
	// viewer (plex_shared); HasPlex is plex_id IS NOT NULL.
	OwnerEnabled      bool
	PlexShared        bool
	HasPlex           bool
	inheritsLanguages bool
}

var (
	_ core.Auth       = (*Service)(nil)
	_ plextv.UserSync = (*Service)(nil)
)

// New loads users and known tokens from db (migrated with store.Migrate).
func New(ctx context.Context, db *sql.DB, o Options) (*Service, error) {
	if db == nil {
		return nil, errors.New("auth: db required")
	}
	if o.CacheTTL <= 0 {
		o.CacheTTL = 15 * time.Minute
	}
	if o.NegativeTTL <= 0 {
		o.NegativeTTL = 2 * time.Minute
	}
	if o.StaleTTL <= 0 {
		o.StaleTTL = 24 * time.Hour
	}
	if o.MaxCacheEntries <= 0 {
		o.MaxCacheEntries = 10000
	}
	if o.MaxConcurrentValidations <= 0 {
		o.MaxConcurrentValidations = 16
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	var inc [8]byte
	if _, err := rand.Read(inc[:]); err != nil {
		return nil, err
	}
	incarnation := binary.BigEndian.Uint64(inc[:])
	if incarnation == 0 {
		incarnation = 1
	}
	s := &Service{db: db, o: o, log: o.Logger.With("component", "auth"),
		pos: map[string]cacheEntry{}, neg: map[string]negEntry{}, serverTokens: map[string]bool{},
		seen: map[int64]time.Time{}, incarnation: incarnation,
		receipts: map[uint64]receipt{}, idsByHash: map[string][]uint64{},
		tokenGen: map[string]uint64{}, refreshFunc: o.RefreshUnknownToken}
	if err := backfillPlexLinks(ctx, db); err != nil {
		return nil, err
	}
	if err := seedDelegationSigningKey(ctx, db); err != nil {
		return nil, err
	}
	if err := s.reload(ctx); err != nil {
		return nil, err
	}
	if o.AsyncProfileRefresh && !store.HasBookkeeping(db) {
		s.profileWrites = store.NewOutbox(store.OutboxOptions[int64, func(context.Context) error]{
			SQLiteDB: db,
			Name:     "Plex viewer profiles", Logger: s.log, Cap: o.MaxCacheEntries, Timeout: time.Second,
			MinBackoff: 100 * time.Millisecond, MaxBackoff: 500 * time.Millisecond,
			Apply: func(ctx context.Context, _ int64, write func(context.Context) error) error { return write(ctx) },
		})
	}
	s.sessionRenewals = s.newSessionRenewals()
	return s, nil
}

// HashToken is how tokens are stored: never in plain text.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// userColumns are the columns scanRow reads. Until auth_legacy_created/1 has
// stored every old account's creation time, an account without one derives
// it; afterwards created_at is read as stored.
func userColumns(ctx context.Context, db *sql.DB) string {
	if applied, err := store.Applied(ctx, db, identityschema.LegacyCreatedComponent, identityschema.LegacyCreatedVersion); err == nil && applied {
		return userColsStored
	}
	return userColsLegacy
}

const (
	userColsHead = `id, COALESCE(plex_id, 0), uuid, username, COALESCE(NULLIF(profile_name, ''),title), email, CASE WHEN profile_photo_tag<>'' THEN '/ether/api/profile-photo/' || id || '/' || profile_photo_tag ELSE thumb END, is_owner, is_home, restricted, active, origin,
	plex_sections, stream_limit, max_content_rating,
	subtitle_languages, audio_languages,
	allowed_libraries, last_seen_at, `
	userColsTail = `, updated_at, COALESCE(owner_enabled, 1), COALESCE(plex_shared, 1), plex_id, COALESCE(hidden, 0), profile_name,
	CASE WHEN inherits_languages=1 AND audio_languages='[]' AND subtitle_languages='[]'
		AND NOT EXISTS (SELECT 1 FROM trackprefs_rules WHERE user_id=auth_users.id)
		THEN (SELECT languages FROM auth_language_defaults) END,
	(SELECT rules FROM trackprefs_rules WHERE user_id=0), default_vela_skin_id`
	userColsStored = userColsHead + `CASE WHEN created_at>0 THEN created_at ELSE 0 END` + userColsTail
	userColsLegacy = userColsHead + `CASE WHEN created_at>0 THEN created_at ELSE ` + identityschema.LegacyCreatedAt + ` END` + userColsTail
)

func scanRow(sc interface{ Scan(...any) error }) (*row, error) {
	var r row
	var isOwner, home, restricted, active, ownerEnabled, plexShared, hidden int
	var plexSecs, subs, auds, secs string
	var lastSeen, created, updated int64
	var rawPlexID sql.NullInt64
	var languageFallback, sharedRules sql.NullString
	if err := sc.Scan(&r.ID, &r.PlexID, &r.UUID, &r.Username, &r.Title, &r.Email, &r.Thumb, &isOwner, &home,
		&restricted, &active, &r.Origin, &plexSecs, &r.StreamLimit, &r.MaxContentRating, &subs, &auds, &secs, &lastSeen, &created, &updated, &ownerEnabled, &plexShared, &rawPlexID, &hidden, &r.ProfileName, &languageFallback, &sharedRules, &r.DefaultVelaSkinID); err != nil {
		return nil, err
	}
	r.IsOwner, r.Home, r.Restricted, r.Active = isOwner == 1, home == 1, restricted == 1, active == 1
	r.PlexRestricted = r.Restricted
	r.inheritsLanguages = languageFallback.Valid
	r.OwnerEnabled, r.PlexShared, r.HasPlex, r.Hidden = ownerEnabled == 1, plexShared == 1, rawPlexID.Valid, hidden == 1
	_ = json.Unmarshal([]byte(plexSecs), &r.PlexSections)
	_ = json.Unmarshal([]byte(subs), &r.SubtitleLanguages)
	_ = json.Unmarshal([]byte(auds), &r.AudioLanguages)
	if r.inheritsLanguages {
		r.AudioLanguages, r.SubtitleLanguages = inheritedViewerLanguages(languageFallback.String, sharedRules.String)
	}
	_ = json.Unmarshal([]byte(secs), &r.AllowedLibraries)
	if created > 0 {
		r.CreatedAt = time.Unix(created, 0).UTC()
	}
	if updated > 0 {
		r.UpdatedAt = time.Unix(updated, 0).UTC()
	} else if created > 0 {
		r.UpdatedAt = r.CreatedAt
	}
	if lastSeen > 0 {
		r.LastSeen = time.Unix(lastSeen, 0)
	}
	return &r, nil
}

// SetBus connects the cluster bus (nil disconnects): after every write this
// service tells the other nodes to reload users and tokens, and it reloads
// when they write. A standalone server never calls it.
func (s *Service) SetBus(bus clusterbus.Bus) {
	iv := clusterbus.NewInvalidator(bus, "auth", s.log, s.applyRemote)
	viewer := clusterbus.NewInvalidator(bus, "viewer-lifecycle", s.log, s.applyRemoteViewerChange)
	s.invalMu.Lock()
	old, oldViewer := s.inval, s.viewerInval
	s.inval, s.viewerInval = iv, viewer
	s.invalMu.Unlock()
	old.Close()
	oldViewer.Close()
}

// Close drains viewer activity and profile refreshes, then disconnects the bus.
func (s *Service) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if s.profileWrites != nil {
		if err := s.profileWrites.Close(ctx); err != nil {
			s.log.Warn("Plex profile writes still pending", "err", err)
		}
	}
	if err := s.sessionRenewals.Close(ctx); err != nil {
		s.log.Warn("owner session renewals still pending", "err", err)
	}
	if err := store.RetryWrite(ctx, time.Second, s.FlushSeen); err != nil {
		s.log.Warn("Plex activity writes still pending", "err", err)
	}
	s.SetBus(nil)
}

// notify tells other nodes this one changed users or tokens. hint is
// "" (users/tokens changed), "caches" (drop every cached validation) or
// "token:<hash>" (forget one token's cached validation).
func (s *Service) notify(hint string) {
	s.invalMu.Lock()
	iv := s.inval
	s.invalMu.Unlock()
	iv.Notify(hint)
}

// applyRemote follows another node's write: reload users and tokens (which
// also drops cached validations of users who lost access) and forget
// negative results, which may predate access granted elsewhere.
func (s *Service) applyRemote(ctx context.Context, hints []string, all bool) {
	if err := s.reload(ctx); err != nil {
		s.log.Warn("auth: reload after another node's change", "err", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.neg = map[string]negEntry{}
	if all {
		s.pos = map[string]cacheEntry{}
		s.retireAllCacheLocked()
		return
	}
	for _, h := range hints {
		switch {
		case h == "caches":
			s.pos = map[string]cacheEntry{}
			s.retireAllCacheLocked()
		case strings.HasPrefix(h, "token:"):
			hash := strings.TrimPrefix(h, "token:")
			delete(s.pos, hash)
			s.retireCacheLocked(hash)
		}
	}
}

// reload rebuilds the in-memory users and token maps from the database.
func (s *Service) reload(ctx context.Context) error {
	// An older reload must publish before a newer one reads the database.
	// Otherwise it can restore revoked users and tokens after SyncFriends
	// has already published their removal and returned successfully.
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()
	// Read the epoch before taking the snapshot. If a peer commits during
	// reload, the next request will observe its newer epoch.
	var plexEpoch int64
	if err := s.db.QueryRowContext(ctx, `SELECT epoch FROM auth_plex_epoch WHERE id=1`).Scan(&plexEpoch); err != nil {
		return err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+userColumns(ctx, s.db)+` FROM auth_users`)
	if err != nil {
		return fmt.Errorf("auth: load users: %w", err)
	}
	users := map[int64]*row{}
	byPlex := map[int64]int64{}
	var owner int64
	var activeHomeProfiles int
	var hasCachedHome bool
	for rows.Next() {
		r, err := scanRow(rows)
		if err != nil {
			rows.Close()
			return err
		}
		users[r.ID] = r
		if r.PlexID != 0 {
			byPlex[r.PlexID] = r.ID
		}
		hasCachedHome = hasCachedHome || (!r.IsOwner && r.Home && r.PlexShared && r.PlexID > 0 && r.Origin != "dlna_guest")
		if r.isActivePlexHomeProfile() {
			activeHomeProfiles++
		}
		if r.IsOwner {
			owner = r.PlexID
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	trows, err := s.db.QueryContext(ctx, `SELECT token_hash, user_id FROM auth_tokens`)
	if err != nil {
		return fmt.Errorf("auth: load tokens: %w", err)
	}
	tokens := map[string]int64{}
	for trows.Next() {
		var h string
		var id int64
		if err := trows.Scan(&h, &id); err != nil {
			trows.Close()
			return err
		}
		tokens[h] = id
	}
	trows.Close()
	if err := trows.Err(); err != nil {
		return err
	}
	srows, err := s.db.QueryContext(ctx, `SELECT token_hash FROM auth_tokens WHERE source=?`, sourceServer)
	if err != nil {
		return fmt.Errorf("auth: load server tokens: %w", err)
	}
	serverTokens := map[string]bool{}
	for srows.Next() {
		var h string
		if err := srows.Scan(&h); err != nil {
			srows.Close()
			return err
		}
		serverTokens[h] = true
	}
	srows.Close()
	if err := srows.Err(); err != nil {
		return err
	}
	defaults, err := s.loadPlexDefaults(ctx)
	if err != nil {
		return fmt.Errorf("auth: load plex defaults: %w", err)
	}
	s.mu.Lock()
	oldUsers := s.users
	oldTokens := s.tokens
	for h, id := range oldTokens {
		oldActive := oldUsers[id] != nil && oldUsers[id].Active
		newActive := users[id] != nil && users[id].Active
		if tokens[h] != id || (oldActive && !newActive) {
			delete(s.pos, h)
			s.retireHashLocked(h)
			s.tokenGen[h]++
		}
	}
	for h := range tokens {
		if _, ok := oldTokens[h]; ok {
			continue
		}
		delete(s.pos, h)
		s.retireCacheLocked(h)
		if s.tokenGen[h] == 0 {
			s.tokenGen[h] = 1
		} else {
			s.retireHashLocked(h)
			s.tokenGen[h]++
		}
	}
	access := !plexDefaultsEqual(s.plexDefaults, defaults) || userAccessChanged(oldUsers, users)
	changed := access || userThumbsChanged(oldUsers, users) || userLanguagesChanged(oldUsers, users)
	s.users, s.byPlex, s.tokens, s.serverTokens, s.ownerPlexID, s.plexDefaults = users, byPlex, tokens, serverTokens, owner, defaults
	s.activeHomeProfiles = activeHomeProfiles
	s.hasCachedHome = hasCachedHome
	s.plexEpoch.Store(plexEpoch)
	if access {
		s.access.Add(1)
	}
	if changed {
		s.gen.Add(1)
	}
	// Cached validations may point at users whose state changed.
	for h, e := range s.pos {
		if u := users[e.userID]; u == nil || !u.Active {
			delete(s.pos, h)
			s.retireCacheLocked(h)
		}
	}
	for h, n := range s.neg {
		if n.plexID != 0 {
			if id, ok := byPlex[n.plexID]; ok && users[id] != nil && users[id].Active {
				delete(s.neg, h)
			}
		}
	}
	s.mu.Unlock()
	return nil
}

func userThumbsChanged(prev, next map[int64]*row) bool {
	if len(prev) == 0 {
		return false
	}
	for id, cur := range next {
		old := prev[id]
		if old == nil {
			if cur.Thumb != "" {
				return true
			}
			continue
		}
		if old.Thumb != cur.Thumb {
			return true
		}
	}
	return false
}

func userLanguagesChanged(prev, next map[int64]*row) bool {
	for id, r := range next {
		if old := prev[id]; old != nil && (old.inheritsLanguages != r.inheritsLanguages ||
			!slices.Equal(old.AudioLanguages, r.AudioLanguages) || !slices.Equal(old.SubtitleLanguages, r.SubtitleLanguages)) {
			return true
		}
	}
	return false
}

func userAccessChanged(prev, next map[int64]*row) bool {
	for id, cur := range next {
		old := prev[id]
		if old == nil {
			if cur.Active {
				return true
			}
			continue
		}
		if old.Active != cur.Active || old.IsOwner != cur.IsOwner || old.OwnerEnabled != cur.OwnerEnabled ||
			old.Home != cur.Home || old.Restricted != cur.Restricted || old.PlexShared != cur.PlexShared ||
			old.PlexID != cur.PlexID || old.Hidden != cur.Hidden || old.StreamLimit != cur.StreamLimit ||
			old.MaxContentRating != cur.MaxContentRating || !slices.Equal(old.AllowedLibraries, cur.AllowedLibraries) ||
			!slices.Equal(old.PlexSections, cur.PlexSections) {
			return true
		}
	}
	for id, old := range prev {
		if old.Active && next[id] == nil {
			return true
		}
	}
	return false
}

// SyncPlexThumbs persists changed non-empty Plex avatar URLs for active
// Plex-linked viewers. It is a read-only fast path when nothing changed.
func (s *Service) SyncPlexThumbs(ctx context.Context, thumbs map[int64]string) error {
	if s == nil || len(thumbs) == 0 {
		return nil
	}
	type thumbUpdate struct {
		id    int64
		thumb string
	}
	var updates []thumbUpdate
	s.mu.RLock()
	for plexID, raw := range thumbs {
		thumb := strings.TrimSpace(raw)
		if plexID <= 0 || thumb == "" {
			continue
		}
		if id, ok := s.byPlex[plexID]; ok {
			if cur := s.users[id]; cur != nil && cur.Active && cur.Thumb != thumb {
				updates = append(updates, thumbUpdate{id: id, thumb: thumb})
			}
		}
	}
	s.mu.RUnlock()
	if len(updates) == 0 {
		return nil
	}
	s.membershipMu.Lock()
	defer s.membershipMu.Unlock()
	now := s.o.Now().Unix()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, u := range updates {
		if _, err := tx.ExecContext(ctx, `UPDATE auth_users SET thumb=?, updated_at=? WHERE id=? AND active=1`, u.thumb, now, u.id); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return s.reload(ctx)
}

// effective returns the core.User view of a row.
func (r *row) effective() core.User {
	u := r.User
	u.SubtitleLanguages = append([]string{}, r.SubtitleLanguages...)
	u.AudioLanguages = append([]string{}, r.AudioLanguages...)
	u.AllowedLibraries = append([]core.LibraryID{}, r.AllowedLibraries...)
	if len(u.AllowedLibraries) == 0 && len(r.PlexSections) > 0 && !r.IsOwner {
		// No Ether-side restriction: honour the sections the owner shared
		// on plex.tv. Plex section id == LibraryID (§1.4), so no
		// translation table is needed.
		u.AllowedLibraries = make([]core.LibraryID, len(r.PlexSections))
		for i, sec := range r.PlexSections {
			u.AllowedLibraries[i] = core.LibraryID(sec)
		}
	}
	return u
}

// Authenticate implements core.Auth. It keeps the historical user and error
// result; Accept is the same decision plus the receipt minted inside it.
func (s *Service) Authenticate(ctx context.Context, token string) (*core.User, error) {
	u, _, err := s.Accept(ctx, token)
	return u, err
}

// Accept authenticates token and returns the receipt minted by that acceptance.
// Callers must keep the receipt from this call. Reconstructing one from the
// request does not establish which branch accepted it.
func (s *Service) Accept(ctx context.Context, token string) (*core.User, Acceptance, error) {
	return s.accept(ctx, token, false)
}

// ReadOwner verifies an existing owner credential without reconciling Plex
// shares, provisioning viewers, or writing session renewals on the request.
func (s *Service) ReadOwner(ctx context.Context, token string) (*core.User, error) {
	if IsOwnerSession(token) {
		return s.ownerSession(ctx, token, true)
	}
	u, _, err := s.accept(ctx, token, true)
	if err == nil && (u == nil || !u.IsOwner) {
		return nil, core.ErrUnauthorized
	}
	return u, err
}

func (s *Service) accept(ctx context.Context, token string, ownerRead bool) (*core.User, Acceptance, error) {
	token = strings.TrimSpace(token)
	if token == "" || core.IsGrantCredential(token) || core.IsAPIKeyCredential(token) {
		return nil, Acceptance{}, core.ErrUnauthorized
	}
	if strings.HasPrefix(token, delegationPrefix) {
		u, expires, generation, err := s.authenticateDelegation(ctx, token)
		if err != nil {
			return nil, Acceptance{}, err
		}
		h := HashToken(token)
		s.mu.Lock()
		origin := originDelegation
		if strings.HasPrefix(token, signedDelegationPrefix) {
			origin = originSignedDelegation
		}
		acc := s.mintLocked(h, origin, u.ID, generation, expires)
		s.mu.Unlock()
		return u, acc, nil
	}
	if IsOwnerSession(token) {
		// Console sessions only open the admin API (OwnerSession), and must
		// never be forwarded to plex.tv for validation.
		return nil, Acceptance{}, core.ErrUnauthorized
	}
	h := HashToken(token)
	if err := s.syncPlexCredential(ctx); err != nil {
		return nil, Acceptance{}, err
	}
	now := s.o.Now()

	s.mu.RLock()
	if id, ok := s.tokens[h]; ok {
		u := s.activePlexUser(id)
		gen := s.tokenGen[h]
		var acc Acceptance
		var found bool
		if u != nil {
			acc, found = s.findLocked(h, originDurable, u.ID, gen, time.Time{})
		}
		s.mu.RUnlock()
		if u == nil {
			return nil, Acceptance{}, core.ErrUnauthorized
		}
		if !found || acc.viewer != u.ID {
			s.mu.Lock()
			u = s.activePlexUser(s.tokens[h])
			gen = s.tokenGen[h]
			if u == nil {
				s.mu.Unlock()
				return nil, Acceptance{}, core.ErrUnauthorized
			}
			acc = s.mintLocked(h, originDurable, u.ID, gen, time.Time{})
			s.mu.Unlock()
		}
		s.touch(u.ID, now)
		return u, acc, nil
	}
	if e, ok := s.pos[h]; ok && now.Before(e.expires) {
		u := s.activePlexUser(e.userID)
		acc, found := s.findEntryReceipt(h, e.seq, e.expires)
		s.mu.RUnlock()
		if u == nil {
			return nil, Acceptance{}, core.ErrUnauthorized
		}
		if !found {
			s.mu.Lock()
			e, ok = s.pos[h]
			u = nil
			if ok && now.Before(e.expires) {
				u = s.activePlexUser(e.userID)
			}
			if u == nil {
				s.mu.Unlock()
				return nil, Acceptance{}, core.ErrUnauthorized
			}
			acc = s.mintLocked(h, originPositive, u.ID, e.seq, e.expires)
			s.mu.Unlock()
		}
		s.touch(u.ID, now)
		return u, acc, nil
	}
	if neg, ok := s.neg[h]; ok && now.Before(neg.expires) {
		s.mu.RUnlock()
		return nil, Acceptance{}, core.ErrUnauthorized
	}
	s.mu.RUnlock()

	if s.o.Validator == nil && s.unknownTokenRefresher() == nil {
		return nil, Acceptance{}, core.ErrUnauthorized
	}
	if ownerRead {
		out, err := s.validateResultMode(ctx, token, h, true)
		return out.user, out.acc, err
	}
	return s.validate(ctx, token, h)
}

func (s *Service) acceptDurable(h string, now time.Time) (*core.User, Acceptance, bool, error) {
	s.mu.RLock()
	id, ok := s.tokens[h]
	if !ok {
		s.mu.RUnlock()
		return nil, Acceptance{}, false, nil
	}
	u := s.activePlexUser(id)
	gen := s.tokenGen[h]
	var acc Acceptance
	var found bool
	if u != nil {
		acc, found = s.findLocked(h, originDurable, u.ID, gen, time.Time{})
	}
	s.mu.RUnlock()
	if u == nil {
		return nil, Acceptance{}, true, core.ErrUnauthorized
	}
	if !found || acc.viewer != u.ID {
		s.mu.Lock()
		u = s.activePlexUser(s.tokens[h])
		gen = s.tokenGen[h]
		if u == nil {
			s.mu.Unlock()
			return nil, Acceptance{}, true, core.ErrUnauthorized
		}
		acc = s.mintLocked(h, originDurable, u.ID, gen, time.Time{})
		s.mu.Unlock()
	}
	s.touch(u.ID, now)
	return u, acc, true, nil
}

// activeUser returns a copy of an active user; callers hold s.mu.
func (s *Service) activeUser(id int64) *core.User {
	r := s.users[id]
	if r == nil || !r.Active {
		return nil
	}
	u := r.effective()
	return &u
}

// activePlexUser excludes local-only DLNA guests from Plex credentials.
// Callers hold s.mu, as for activeUser.
func (s *Service) activePlexUser(id int64) *core.User {
	if row := s.users[id]; row == nil || row.Origin == "dlna_guest" {
		return nil
	}
	return s.activeUser(id)
}

// validate asks plex.tv, collapsing concurrent requests for one token.
func (s *Service) validate(ctx context.Context, token, h string) (*core.User, Acceptance, error) {
	out, err := s.validateResult(ctx, token, h)
	return out.user, out.acc, err
}

func (s *Service) validateOnce(ctx context.Context, token, h string, ownerRead bool) (validation, error) {
	// Prefer the owner-side share sync so newly learned friends retain the
	// library limits and profile supplied by the server's share list.
	s.mu.RLock()
	_, previouslyAccepted := s.pos[h]
	_, previouslyRejected := s.neg[h]
	s.mu.RUnlock()
	refresh := s.unknownTokenRefresher()
	firstCheck := !ownerRead && refresh != nil && !previouslyAccepted && !previouslyRejected
	if firstCheck {
		var known bool
		if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM auth_checked_plex_tokens WHERE token_hash=?)`, h).Scan(&known); err != nil {
			return validation{}, err
		}
		firstCheck = !known
	}
	if firstCheck {
		_ = refresh(ctx)
		if u, acc, matched, err := s.acceptDurable(h, s.o.Now()); matched {
			var plexID int64
			var notShared bool
			if u != nil {
				plexID = u.PlexID
			} else {
				s.mu.RLock()
				if r := s.users[s.tokens[h]]; r != nil && r.Origin != "dlna_guest" && r.PlexID != 0 {
					plexID = r.PlexID
					notShared = true
				}
				s.mu.RUnlock()
			}
			return validation{user: u, acc: acc, plexID: plexID, notShared: notShared}, err
		}
	}
	if s.o.Validator == nil {
		return validation{}, core.ErrUnauthorized
	}
	acct, err := s.o.Validator.Account(ctx, token)
	if err != nil {
		if errors.Is(err, core.ErrUnauthorized) {
			s.discardPositivePlexValidation(h)
			return validation{}, core.ErrUnauthorized
		}
		u, acc, staleErr := s.stale(h, err)
		var plexID int64
		if u != nil {
			plexID = u.PlexID
		}
		return validation{user: u, acc: acc, plexID: plexID}, staleErr
	}
	if acct == nil || acct.ID <= 0 {
		s.reject(h)
		return validation{}, core.ErrUnauthorized
	}
	if err := s.syncPlexCredential(ctx); err != nil {
		return validation{}, err
	}
	// Membership changes must remain available while plex.tv is slow. Only
	// local membership decisions and writes hold this lock, never network I/O.
	s.membershipMu.Lock()
	defer s.membershipMu.Unlock()
	s.mu.RLock()
	owner := s.ownerPlexID
	localID, known := s.byPlex[acct.ID]
	var knownFriend, revoked bool
	if known {
		revoked = s.users[localID] != nil && !s.users[localID].Active
		knownFriend = s.users[localID] != nil && s.users[localID].Active && s.users[localID].Origin == originFriend
	}
	s.mu.RUnlock()

	if ownerRead && acct.ID != owner {
		// This credential may still belong to a valid viewer. Drop older
		// positive evidence without rejecting its use on viewer routes.
		s.mu.Lock()
		delete(s.pos, h)
		s.retireCacheLocked(h)
		s.mu.Unlock()
		return validation{}, core.ErrUnauthorized
	}
	if revoked {
		s.rejectNotShared(h, acct.ID)
		return validation{plexID: acct.ID, notShared: true}, core.ErrUnauthorized
	}
	switch {
	case owner != 0 && acct.ID == owner:
		// The owner signed in on another device.
	case knownFriend:
		// A friend from the last sync, using a personal token.
	case owner == 0:
		s.rejectNotShared(h, acct.ID)
		return validation{plexID: acct.ID, notShared: true}, core.ErrUnauthorized
	default:
		s.membershipMu.Unlock()
		ok, err := s.o.Validator.HasServer(ctx, token, acct.ID, owner)
		s.membershipMu.Lock()
		if epochErr := s.syncPlexCredential(ctx); epochErr != nil {
			return validation{}, epochErr
		}
		if s.OwnerPlexID() != owner {
			return validation{plexID: acct.ID, notShared: true}, core.ErrUnauthorized
		}
		// A friend may have been synced while the resource request was in
		// flight. Use that membership and its restrictions when available.
		s.mu.RLock()
		currentID := s.byPlex[acct.ID]
		current := s.users[currentID]
		synced := current != nil && current.Active && current.Origin == originFriend
		inactive := current != nil && !current.Active
		s.mu.RUnlock()
		if inactive {
			s.rejectNotShared(h, acct.ID)
			return validation{plexID: acct.ID, notShared: true}, core.ErrUnauthorized
		}
		if synced {
			localID = currentID
			break
		}
		if err != nil {
			if errors.Is(err, core.ErrUnauthorized) {
				s.discardPositivePlexValidation(h)
				return validation{}, core.ErrUnauthorized
			}
			u, acc, staleErr := s.stale(h, err)
			var plexID int64
			if u != nil {
				plexID = u.PlexID
			}
			return validation{user: u, acc: acc, plexID: plexID}, staleErr
		}
		if !ok {
			if known {
				if _, err := s.db.ExecContext(ctx, `UPDATE auth_users SET active=0, plex_shared=0 WHERE id=? AND origin=? AND is_owner=0 AND active=1`, localID, originValidated); err != nil {
					return validation{}, err
				}
				s.accessChanged()
				if err := s.reload(ctx); err != nil {
					return validation{}, err
				}
				s.notify("")
			}
			s.log.Info("token without access to this server", "plexId", acct.ID, "username", acct.Username)
			s.rejectNotShared(h, acct.ID)
			return validation{plexID: acct.ID, notShared: true}, core.ErrUnauthorized
		}
		// A sync may have revoked this account during HasServer. The upsert
		// preserves active=0 on existing rows; activeUser below then refuses it.
		if currentID > 0 && store.HasBookkeeping(s.db) {
			localID = currentID
			at := s.o.Now().Unix()
			profile := *acct
			store.QueueBookkeeping(s.db, store.BookkeepingKey{Kind: "Plex viewer profile", ID: strconv.FormatInt(currentID, 10)}, store.BookkeepingWrite{
				ObservedAt: at,
				Apply: func(ctx context.Context, tx *sql.Tx) error {
					err := saveValidatedProfile(ctx, tx, &profile, owner, at, currentID)
					if errors.Is(err, core.ErrUnauthorized) {
						// A membership change made the observation obsolete.
						return nil
					}
					return err
				},
				Committed: s.reloadAfterProfileWrite, CommitGroup: "Plex profile refresh",
			})
		} else if currentID > 0 && s.profileWrites != nil {
			localID = currentID
			at := s.o.Now().Unix()
			profile := *acct
			s.profileWrites.Enqueue(localID, func(ctx context.Context) error {
				_, err := s.upsertValidatedAt(ctx, &profile, owner, at, currentID)
				return err
			})
		} else {
			id, err := s.upsertValidated(ctx, acct, owner)
			if err != nil {
				return validation{}, err
			}
			localID = id
		}
	}
	if owner != 0 && acct.ID == owner {
		s.mu.RLock()
		localID = s.byPlex[owner]
		s.mu.RUnlock()
	}
	if !ownerRead && localID > 0 && acct.Thumb != "" {
		s.mu.RLock()
		cur := s.users[localID]
		thumbDiffers := cur != nil && cur.Active && cur.Thumb != acct.Thumb
		s.mu.RUnlock()
		if thumbDiffers {
			viewer, plexID, thumb, at := localID, acct.ID, acct.Thumb, s.o.Now().Unix()
			write := func(ctx context.Context) error {
				if _, err := s.db.ExecContext(ctx, plexThumbUpdate, thumb, at, viewer, plexID, at); err != nil {
					return err
				}
				return s.reload(ctx)
			}
			if store.HasBookkeeping(s.db) {
				store.QueueBookkeeping(s.db, store.BookkeepingKey{Kind: "Plex viewer thumb", ID: strconv.FormatInt(viewer, 10)}, store.BookkeepingWrite{
					ObservedAt: at,
					Apply: func(ctx context.Context, tx *sql.Tx) error {
						_, err := tx.ExecContext(ctx, plexThumbUpdate, thumb, at, viewer, plexID, at)
						return err
					},
					Committed: s.reloadAfterProfileWrite, CommitGroup: "Plex profile refresh",
				})
			} else if s.profileWrites != nil {
				if _, pending := s.profileWrites.Pending(viewer); !pending {
					s.profileWrites.Enqueue(viewer, write)
				}
			} else if err := write(ctx); err != nil {
				return validation{}, err
			}
		}
	}
	expires := s.o.Now().Add(s.o.CacheTTL)
	s.mu.Lock()
	u := s.activePlexUser(localID)
	var acc Acceptance
	if u != nil {
		s.evictLocked()
		s.entrySeq++
		seq := s.entrySeq
		s.retireCacheLocked(h)
		s.pos[h] = cacheEntry{userID: localID, expires: expires, seq: seq}
		delete(s.neg, h)
		acc = s.mintLocked(h, originFresh, u.ID, seq, expires)
	}
	s.mu.Unlock()
	if u == nil {
		if !ownerRead {
			s.rejectNotShared(h, acct.ID)
		}
		return validation{plexID: acct.ID, notShared: true}, core.ErrUnauthorized
	}
	if firstCheck {
		s.rememberPlexCheck(ctx, h)
	}
	s.touch(u.ID, s.o.Now())
	return validation{user: u, acc: acc, plexID: u.PlexID}, nil
}

func (s *Service) reject(h string) {
	s.rejectEntry(h, negEntry{expires: s.o.Now().Add(s.o.NegativeTTL)})
}

func (s *Service) rejectNotShared(h string, plexID int64) {
	s.rejectEntry(h, negEntry{expires: s.o.Now().Add(s.o.NegativeTTL), plexID: plexID, notShared: true})
}

func (s *Service) rejectEntry(h string, entry negEntry) {
	s.mu.Lock()
	s.evictLocked()
	s.neg[h] = entry
	delete(s.pos, h)
	s.retireCacheLocked(h)
	s.mu.Unlock()
}

// stale serves an expired positive entry while plex.tv is unreachable.
func (s *Service) stale(h string, cause error) (*core.User, Acceptance, error) {
	now := s.o.Now()
	s.mu.Lock()
	e, ok := s.pos[h]
	var u *core.User
	var acc Acceptance
	if ok && now.Before(e.expires.Add(s.o.StaleTTL)) {
		u = s.activePlexUser(e.userID)
		if u != nil {
			acc = s.mintLocked(h, originStale, u.ID, e.seq, e.expires.Add(s.o.StaleTTL))
		}
	}
	s.mu.Unlock()
	if u != nil {
		s.log.Warn("plex.tv unreachable; using cached token validation")
		return u, acc, nil
	}
	return nil, Acceptance{}, fmt.Errorf("%w: %w", ErrPlexUnreachable, cause)
}

// evictLocked bounds the caches; callers hold s.mu for writing.
func (s *Service) evictLocked() {
	if len(s.pos)+len(s.neg) < s.o.MaxCacheEntries {
		return
	}
	now := s.o.Now()
	for h, e := range s.pos {
		if now.After(e.expires.Add(s.o.StaleTTL)) {
			delete(s.pos, h)
			s.retireCacheLocked(h)
		}
	}
	for h, neg := range s.neg {
		if now.After(neg.expires) {
			delete(s.neg, h)
		}
	}
	// Still full: drop arbitrary entries (map order is random).
	for h := range s.neg {
		if len(s.pos)+len(s.neg) < s.o.MaxCacheEntries*3/4 {
			break
		}
		delete(s.neg, h)
	}
	for h := range s.pos {
		if len(s.pos)+len(s.neg) < s.o.MaxCacheEntries*3/4 {
			break
		}
		delete(s.pos, h)
		s.retireCacheLocked(h)
	}
}

// Do not accept a stale success after plex.tv refused this credential.
func (s *Service) discardPositivePlexValidation(hash string) {
	s.mu.Lock()
	delete(s.pos, hash)
	s.retireCacheLocked(hash)
	s.mu.Unlock()
}

// Invalidate forgets cached validations of token.
func (s *Service) Invalidate(token string) {
	h := HashToken(token)
	s.mu.Lock()
	delete(s.pos, h)
	delete(s.neg, h)
	s.retireCacheLocked(h)
	s.mu.Unlock()
	s.notify("token:" + h)
}

// seenCreatedAt is what a last-seen write stores as created_at: the stored
// time, or for an account without one its earliest event before this one
// (SET reads the row as it was), or this one.
func seenCreatedAt(seen string) string {
	return `CASE WHEN auth_users.created_at>0 THEN auth_users.created_at ELSE COALESCE(NULLIF(` + identityschema.LegacyCreatedAt + `,0),` + seen + `) END`
}

// touch records activity; written to the database by FlushSeen.
func (s *Service) touch(id int64, at time.Time) {
	if store.HasBookkeeping(s.db) {
		store.QueueBookkeeping(s.db, store.BookkeepingKey{Kind: "plex viewer activity", ID: strconv.FormatInt(id, 10)}, store.BookkeepingWrite{
			ObservedAt: at.UnixNano(),
			Apply: func(ctx context.Context, tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `UPDATE auth_users SET last_seen_at=?, created_at=`+seenCreatedAt("?")+` WHERE id=? AND last_seen_at<?`, at.Unix(), at.Unix(), id, at.Unix())
				return err
			},
			Committed: func() { s.noteSeen(id, at) },
		})
		return
	}
	s.seenMu.Lock()
	if at.After(s.seen[id]) {
		s.seen[id] = at
	}
	s.seenMu.Unlock()
}

// FlushSeen persists last-seen times (call periodically and at shutdown).
// Every node flushes its own observations; the update only ever moves
// last_seen_at forward, so nodes flushing in any order keep the latest.
func (s *Service) FlushSeen(ctx context.Context) error {
	s.seenMu.Lock()
	pending := s.seen
	s.seen = map[int64]time.Time{}
	s.seenMu.Unlock()
	ids := make([]int64, 0, len(pending))
	for id := range pending {
		ids = append(ids, id)
	}
	// Keep bind counts portable across SQLite and PostgreSQL. Each update
	// joins only affected users and leaves newer timestamps untouched.
	for chunk := range store.Chunks(ids, 200) {
		args := make([]any, 0, 2*len(chunk))
		for _, id := range chunk {
			args = append(args, id, pending[id].Unix())
		}
		values := strings.TrimSuffix(strings.Repeat("(CAST(? AS BIGINT),CAST(? AS BIGINT)),", len(chunk)), ",")
		if _, err := s.db.ExecContext(ctx, `WITH observed(id, seen_at) AS (VALUES `+values+`)
UPDATE auth_users SET last_seen_at=observed.seen_at,
 created_at=`+seenCreatedAt("observed.seen_at")+` FROM observed
WHERE auth_users.id=observed.id AND auth_users.last_seen_at<observed.seen_at`, args...); err != nil {
			// Authentication may have added newer observations since the drain.
			s.seenMu.Lock()
			for id, at := range pending {
				if at.After(s.seen[id]) {
					s.seen[id] = at
				}
			}
			s.seenMu.Unlock()
			return err
		}
		for _, id := range chunk {
			at := pending[id]
			delete(pending, id)
			s.noteSeen(id, at)
		}
	}
	return nil
}

func (s *Service) noteSeen(id int64, at time.Time) {
	s.mu.Lock()
	if r := s.users[id]; r != nil && at.After(r.LastSeen) {
		r.LastSeen = at
	}
	s.mu.Unlock()
}

func (s *Service) upsertValidated(ctx context.Context, a *plextv.Account, owner int64) (int64, error) {
	return s.upsertValidatedAt(ctx, a, owner, s.o.Now().Unix(), 0)
}

func (s *Service) upsertValidatedAt(ctx context.Context, a *plextv.Account, owner, now, existingID int64) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if err := saveValidatedProfile(ctx, tx, a, owner, now, existingID); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if err := s.reload(ctx); err != nil {
		return 0, err
	}
	s.notify("")
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.byPlex[a.ID], nil
}

const plexThumbUpdate = `UPDATE auth_users SET thumb=?, updated_at=? WHERE id=? AND plex_id=? AND active=1 AND updated_at<=?`

func (s *Service) reloadAfterProfileWrite() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := s.reload(ctx); err != nil {
		s.log.Debug("Plex viewer profile reload", "err", err)
	}
	s.notify("")
}

func saveValidatedProfile(ctx context.Context, tx *sql.Tx, a *plextv.Account, owner, now, existingID int64) error {
	explicitTitle := strings.TrimSpace(a.FriendlyName)
	if explicitTitle == "" {
		explicitTitle = a.Title
	}
	p := normalizePlexProfile(a.ID, a.UUID, a.Username, explicitTitle, a.Email, a.Thumb)
	var display string
	err := tx.QueryRowContext(ctx, `INSERT INTO auth_users (plex_id, uuid, username, title, plex_title_derived, email, thumb, is_home, restricted, active, origin, created_at, updated_at)
SELECT CAST(? AS BIGINT), ?, ?, ?, CAST(? AS INTEGER), ?, ?, CAST(? AS INTEGER), CAST(? AS INTEGER), 1, ?, CAST(? AS BIGINT), CAST(? AS BIGINT)
WHERE EXISTS (SELECT 1 FROM auth_users WHERE is_owner=1 AND plex_id=?)
AND (CAST(? AS BIGINT)=0 OR EXISTS (SELECT 1 FROM auth_users WHERE id=? AND plex_id=? AND active=1 AND updated_at<=?))
ON CONFLICT(plex_id) DO UPDATE SET `+mergePlexProfileSQL+`updated_at=excluded.updated_at
RETURNING title`,
		a.ID, p.uuid, p.username, p.title, p.titleDerived, p.email, p.thumb, store.BoolInt(a.Home), store.BoolInt(a.Restricted), originValidated, now, now, owner, existingID, existingID, a.ID, now).Scan(&display)
	if errors.Is(err, sql.ErrNoRows) {
		return core.ErrUnauthorized
	}
	if err != nil {
		return fmt.Errorf("auth: save user: %w", err)
	}
	if err := upsertPlexLink(ctx, tx, a.ID, display, now); err != nil {
		return err
	}
	return nil
}

// BootstrapOwner creates the owner from config without network access (on
// startup, before plex.tv is reachable) and registers the server token.
func (s *Service) BootstrapOwner(ctx context.Context, p config.Plex) error {
	if p.OwnerPlexID == 0 {
		return nil
	}
	s.mu.RLock()
	id, ok := s.byPlex[p.OwnerPlexID]
	var r *row
	if ok {
		r = s.users[id]
	}
	s.mu.RUnlock()
	acct := plextv.Account{ID: p.OwnerPlexID, Username: p.OwnerUsername, Title: p.OwnerUsername}
	if r != nil {
		// Keep the richer profile already stored.
		acct.UUID, acct.Email, acct.Thumb, acct.Title = r.UUID, r.Email, r.Thumb, r.Title
		if acct.Username == "" {
			acct.Username = r.Username
		}
	}
	return s.SetOwner(ctx, acct, p.Token)
}

// ownerCurrent reports that setOwnerTx would change nothing for a and
// serverToken but the times it stamps: a is the only owner, with the
// profile, flags, Plex identity link, server token and plex.tv defaults
// setOwnerTx gives it, and nothing setOwnerTx removes is there.
func (s *Service) ownerCurrent(ctx context.Context, a plextv.Account, serverToken string) (bool, error) {
	if a.ID == 0 {
		return false, nil
	}
	var owners, id, derived, active, enabled, shared int64
	var uuid, username, title, email, thumb, origin string
	err := s.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM auth_users WHERE is_owner=1),
		id, uuid, username, title, plex_title_derived, email, thumb, active, owner_enabled, plex_shared, origin
		FROM auth_users WHERE plex_id=? AND is_owner=1`, a.ID).Scan(
		&owners, &id, &uuid, &username, &title, &derived, &email, &thumb, &active, &enabled, &shared, &origin)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	same := func(incoming, stored string) bool { return incoming == "" || incoming == stored }
	display := a.DisplayName()
	if owners != 1 || active != 1 || enabled != 1 || shared != 1 || origin != "owner" ||
		!same(a.UUID, uuid) || !same(a.Username, username) || !same(display, title) || !same(a.Email, email) || !same(a.Thumb, thumb) ||
		(display != "" && derived != 0) {
		return false, nil
	}
	var linked int64
	var linkedDisplay string
	err = s.db.QueryRowContext(ctx, `SELECT viewer_id, display FROM identity_links WHERE provider='plex' AND subject=?`,
		strconv.FormatInt(a.ID, 10)).Scan(&linked, &linkedDisplay)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if linked != id || linkedDisplay != display {
		return false, nil
	}
	tokenHash := ""
	if serverToken != "" {
		tokenHash = HashToken(serverToken)
	}
	var sessions, others, registered int
	if err := s.db.QueryRowContext(ctx, `SELECT
		CASE WHEN EXISTS(SELECT 1 FROM auth_sessions WHERE user_id NOT IN (SELECT id FROM auth_users WHERE is_owner=1)) THEN 1 ELSE 0 END,
		CASE WHEN EXISTS(SELECT 1 FROM auth_tokens WHERE source=? AND token_hash<>?) THEN 1 ELSE 0 END,
		CASE WHEN EXISTS(SELECT 1 FROM auth_tokens WHERE token_hash=? AND user_id=? AND source=?) THEN 1 ELSE 0 END`,
		sourceServer, tokenHash, tokenHash, id, sourceServer).Scan(&sessions, &others, &registered); err != nil {
		return false, err
	}
	if sessions != 0 || others != 0 || (tokenHash != "" && registered != 1) {
		return false, nil
	}
	return plexDefaultsCurrent(ctx, s.db, id, a.ID, defaultsFromAccount(a))
}

// SetOwner implements plextv.UserSync: it makes a the owner and registers
// serverToken as the owner's token. A unique index admits one owner row, so
// when another node changes the owner concurrently the losing transaction is
// retried against the winner's committed state.
func (s *Service) SetOwner(ctx context.Context, a plextv.Account, serverToken string) error {
	if a.ID == 0 {
		return errors.New("auth: owner without plex id")
	}
	// Every start sets the owner again, from config and from plex.tv: when
	// it is already the stored one, nothing is written.
	current, err := s.ownerCurrent(ctx, a, serverToken)
	if err != nil || current {
		return err
	}
	for attempt := 0; attempt < 5; attempt++ {
		if err = s.setOwnerTx(ctx, a, serverToken); err == nil || !isUniqueViolation(err) {
			break
		}
	}
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.pos = map[string]cacheEntry{}
	s.neg = map[string]negEntry{}
	s.mu.Unlock()
	err = s.reload(ctx)
	s.notify("caches")
	return err
}

// isUniqueViolation reports a unique-constraint failure from SQLite or
// PostgreSQL (SQLSTATE 23505).
func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	m := err.Error()
	return strings.Contains(m, "UNIQUE constraint failed") || strings.Contains(m, "23505") ||
		strings.Contains(m, "duplicate key value")
}

func (s *Service) setOwnerTx(ctx context.Context, a plextv.Account, serverToken string) error {
	now := s.o.Now().Unix()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := store.LockViewerMembership(ctx, tx); err != nil {
		return err
	}
	// A Plex claim attaches to the existing local owner, retaining its viewer
	// ID and all state. The claim is a plex.tv sign-in, so the claimer
	// controls this Plex account: a non-owner viewer row already holding it
	// (a Plex app that signed in before the claim) is the same person, and
	// is merged into the owner rather than refusing the claim with a
	// constraint error.
	var localOwner, holder int64
	if err := tx.QueryRowContext(ctx, `SELECT id FROM auth_users WHERE is_owner=1 AND plex_id IS NULL`).Scan(&localOwner); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if localOwner != 0 {
		if err := tx.QueryRowContext(ctx, `SELECT id FROM auth_users WHERE plex_id=? AND is_owner=0 AND origin<>'dlna_guest'`, a.ID).Scan(&holder); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if holder != 0 {
		if err := store.MergeViewerWithSealer(ctx, tx, holder, localOwner, s.o.Sealer); err != nil {
			return fmt.Errorf("auth: merge Plex viewer into owner: %w", err)
		}
		if err := s.mirrorMergedTrackLanguages(ctx, tx, localOwner); err != nil {
			return err
		}
		if err := store.PurgeViewer(ctx, tx, holder); err != nil {
			return err
		}
		if err := deleteViewerRow(ctx, tx, holder); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE auth_users SET plex_id=? WHERE is_owner=1 AND plex_id IS NULL`, a.ID); err != nil {
		return fmt.Errorf("auth: attach Plex owner: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE auth_users SET is_owner=0, origin=CASE WHEN origin='owner' THEN 'friend' ELSE origin END,
		active=CASE WHEN is_owner=1 THEN 0 ELSE active END WHERE is_owner=1 AND plex_id<>?`, a.ID); err != nil {
		return err
	}
	title := a.DisplayName()
	if _, err := tx.ExecContext(ctx, InsertAccountSQL(`plex_id, uuid, username, title, email, thumb, is_owner, is_home, active, origin, created_at, updated_at`, `?, ?, ?, ?, ?, ?, 1, ?, 1, 'owner', ?, ?`, `ON CONFLICT(plex_id) DO UPDATE SET
	uuid=CASE WHEN excluded.uuid<>'' THEN excluded.uuid ELSE auth_users.uuid END,
	username=CASE WHEN excluded.username<>'' THEN excluded.username ELSE auth_users.username END,
	title=CASE WHEN excluded.title<>'' THEN excluded.title ELSE auth_users.title END,
	plex_title_derived=CASE WHEN excluded.title<>'' THEN 0 ELSE auth_users.plex_title_derived END,
	email=CASE WHEN excluded.email<>'' THEN excluded.email ELSE auth_users.email END,
	thumb=CASE WHEN excluded.thumb<>'' THEN excluded.thumb ELSE auth_users.thumb END,
	is_owner=1, active=1, owner_enabled=1, plex_shared=1, origin='owner', updated_at=excluded.updated_at
WHERE auth_users.origin<>'dlna_guest'`),
		a.ID, a.UUID, a.Username, title, a.Email, a.Thumb, store.BoolInt(a.Home), now, now); err != nil {
		return fmt.Errorf("auth: save owner: %w", err)
	}
	if err := upsertPlexLink(ctx, tx, a.ID, title, now); err != nil {
		return err
	}
	// A former owner's console sessions end with their ownership.
	if _, err := tx.ExecContext(ctx, `DELETE FROM auth_sessions WHERE user_id NOT IN (SELECT id FROM auth_users WHERE is_owner=1)`); err != nil {
		return err
	}
	var currentServerHash string
	if serverToken != "" {
		currentServerHash = HashToken(serverToken)
		if _, err := tx.ExecContext(ctx, `INSERT INTO auth_tokens (token_hash, user_id, source, created_at)
			SELECT CAST(? AS TEXT), id, CAST(? AS TEXT), CAST(? AS BIGINT) FROM auth_users WHERE plex_id=?
			ON CONFLICT(token_hash) DO UPDATE SET user_id=excluded.user_id, source=excluded.source, created_at=excluded.created_at
			WHERE auth_tokens.user_id<>excluded.user_id OR auth_tokens.source<>excluded.source`,
			currentServerHash, sourceServer, now, a.ID); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM auth_tokens WHERE source=? AND token_hash<>?`, sourceServer, currentServerHash); err != nil {
		return err
	}
	var ownerID int64
	if err := tx.QueryRowContext(ctx, `SELECT id FROM auth_users WHERE is_owner=1`).Scan(&ownerID); err != nil {
		return err
	}
	if _, err := upsertPlexDefaultsTx(ctx, tx, ownerID, a.ID, now, defaultsFromAccount(a)); err != nil {
		return err
	}
	return tx.Commit()
}

// EnsurePlexFriend upserts a Plex.tv friend or home user into auth_users with
// their full Plex profile so PMS imports can link to a Plex viewer even before
// Plex.tv access_tokens reflects a newly created share.
func (s *Service) EnsurePlexFriend(ctx context.Context, u plextv.SharedUser) (int64, error) {
	if u.PlexID <= 0 {
		return 0, errors.New("auth: plex user ID required")
	}
	title := strings.TrimSpace(u.Title)
	if title == "" {
		title = u.FriendlyName
	}
	p := normalizePlexProfile(u.PlexID, u.UUID, u.Username, title, u.Email, u.Thumb)
	s.membershipMu.Lock()
	defer s.membershipMu.Unlock()
	now := s.o.Now().Unix()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var uid int64
	var display string
	if err := tx.QueryRowContext(ctx, InsertAccountSQL(`plex_id, uuid, username, title, plex_title_derived, email, thumb, is_home, restricted, active, plex_shared, origin, plex_sections, created_at, updated_at`, `?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 0, 'friend', '[]', ?, ?`, `ON CONFLICT(plex_id) DO UPDATE SET `+mergePlexProfileSQL+`
	is_home=CASE WHEN excluded.is_home=1 THEN 1 ELSE auth_users.is_home END,
	restricted=CASE WHEN excluded.restricted=1 THEN 1 ELSE auth_users.restricted END,
	origin=CASE WHEN auth_users.origin='owner' THEN auth_users.origin ELSE 'friend' END,
	updated_at=excluded.updated_at
WHERE auth_users.origin<>'dlna_guest'
RETURNING id, title`),
		u.PlexID, p.uuid, p.username, p.title, p.titleDerived, p.email, p.thumb, store.BoolInt(u.Home), store.BoolInt(u.Restricted), now, now).Scan(&uid, &display); err != nil {
		return 0, fmt.Errorf("auth: ensure plex friend %d: %w", u.PlexID, err)
	}
	if err := upsertPlexLink(ctx, tx, u.PlexID, display, now); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if err := s.reload(ctx); err != nil {
		return 0, err
	}
	s.notify("")
	return uid, nil
}

// SyncFriends implements plextv.UserSync: it replaces the synced access
// tokens, upserts friends' profiles (never their Ether settings) and
// deactivates every non-owner absent from the authoritative membership list,
// including viewers first discovered through personal-token validation.
func (s *Service) SyncFriends(ctx context.Context, friends []plextv.Friend) error {
	s.membershipMu.Lock()
	defer s.membershipMu.Unlock()
	now := s.o.Now().Unix()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE auth_membership_epoch SET epoch=epoch+1 WHERE id=1`); err != nil {
		return err
	}
	var ownerLocal, ownerPlexID int64
	if err := tx.QueryRowContext(ctx, `SELECT id, COALESCE(plex_id,0) FROM auth_users WHERE is_owner=1`).Scan(&ownerLocal, &ownerPlexID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	// Read the previous share state under the membership transaction. The
	// in-memory snapshot may lag another node's last sync.
	shareRulesChanged := make(map[int64]bool)
	type priorFriend struct {
		name   string
		shared bool
	}
	priorUsers := map[int64]priorFriend{}
	rows, err := tx.QueryContext(ctx, `SELECT id, username, title, plex_shared
		FROM auth_users WHERE is_owner=0 AND plex_id IS NOT NULL`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id int64
		var username, title string
		var shared int
		if err := rows.Scan(&id, &username, &title, &shared); err != nil {
			rows.Close()
			return err
		}
		priorUsers[id] = priorFriend{name: plexViewerLabel(username, title, ""), shared: shared == 1}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	// Upsert in plex id order so concurrent syncs on different nodes take
	// row locks in the same order.
	friends = append([]plextv.Friend(nil), friends...)
	sort.SliceStable(friends, func(i, j int) bool { return friends[i].PlexID < friends[j].PlexID })
	lastProfile := make(map[int64]int, len(friends))
	for n, f := range friends {
		if !f.Owned {
			lastProfile[f.PlexID] = n
		}
	}
	keep := map[int64]bool{}
	currentTokens := make(map[string]bool, len(friends))
	var joined []ViewerEvent
	for n, f := range friends {
		var uid int64
		switch {
		case f.Owned:
			if ownerLocal == 0 {
				continue
			}
			uid = ownerLocal
		case f.PlexID == 0:
			continue
		default:
			p := normalizePlexProfile(f.PlexID, f.UUID, f.Username, f.Title, f.Email, f.Thumb)
			pending := friends[lastProfile[f.PlexID]].Pending
			var username, title string
			var shared, owner, home int
			secs, _ := json.Marshal(sectionIDs(f.Sections, f.AllLibs))
			var homePIN *int
			if f.HomePINProtected != nil {
				required := store.BoolInt(*f.HomePINProtected)
				homePIN = &required
			}
			if err := tx.QueryRowContext(ctx, InsertAccountSQL(`plex_id, uuid, username, title, plex_title_derived, email, thumb, is_home, restricted, active, plex_shared, origin, plex_sections, created_at, updated_at, plex_home_pin`, `?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'friend', ?, ?, ?, ?`, `ON CONFLICT(plex_id) DO UPDATE SET `+mergePlexProfileSQL+`
	is_home=excluded.is_home, restricted=excluded.restricted,
	plex_shared=CASE WHEN auth_users.is_owner=1 THEN 1 ELSE excluded.active END,
 active=CASE WHEN auth_users.is_owner=1 THEN 1 WHEN auth_users.owner_enabled=1 THEN excluded.active ELSE 0 END,
	origin=CASE WHEN auth_users.origin='owner' THEN auth_users.origin ELSE 'friend' END,
	plex_sections=excluded.plex_sections, updated_at=excluded.updated_at,
	plex_home_pin=excluded.plex_home_pin
WHERE auth_users.origin<>'dlna_guest'
RETURNING id, username, title, plex_shared, is_owner, is_home`),
				f.PlexID, p.uuid, p.username, p.title, p.titleDerived, p.email, p.thumb, store.BoolInt(f.Home), store.BoolInt(f.Restricted),
				store.BoolInt(!pending), store.BoolInt(!pending), string(secs), now, now, homePIN).Scan(&uid, &username, &title, &shared, &owner, &home); err != nil {
				return fmt.Errorf("auth: save friend %d: %w", f.PlexID, err)
			}
			if n == lastProfile[f.PlexID] && !pending {
				if err := upsertPlexLink(ctx, tx, f.PlexID, title, now); err != nil {
					return err
				}
				if owner == 0 && shared == 1 && !priorUsers[uid].shared {
					role := "friend"
					if home == 1 {
						role = "home"
					}
					joined = append(joined, ViewerEvent{
						Kind: "joined", ViewerID: uid, Username: plexViewerLabel(username, title, ""),
						Role: role, Source: "plex",
					})
				}
			}
			if pending || f.Pending {
				continue // invited but not accepted: no access yet
			}
			keep[uid] = true
		}
		if uid != 0 {
			plexID := f.PlexID
			if f.Owned {
				plexID = ownerPlexID
			}
			changed, err := upsertPlexDefaultsTx(ctx, tx, uid, plexID, now, defaultsFromFriend(f))
			if err != nil {
				return fmt.Errorf("auth: save plex defaults %d: %w", plexID, err)
			}
			if changed {
				shareRulesChanged[uid] = true
			}
		}
		if f.Token == "" {
			continue // Membership is authoritative even without a shared token.
		}
		hash := HashToken(f.Token)
		currentTokens[hash] = true
		if _, err := tx.ExecContext(ctx, `INSERT INTO auth_tokens (token_hash, user_id, source, created_at) VALUES (?, ?, ?, ?)
			ON CONFLICT(token_hash) DO UPDATE SET user_id=excluded.user_id, source=excluded.source, created_at=excluded.created_at
			WHERE auth_tokens.source<>? AND (auth_tokens.user_id<>excluded.user_id OR auth_tokens.source<>excluded.source)`,
			hash, uid, sourceFriend, now, sourceServer); err != nil {
			return err
		}
	}
	tokenRows, err := tx.QueryContext(ctx, `SELECT token_hash FROM auth_tokens WHERE source=? ORDER BY token_hash`, sourceFriend)
	if err != nil {
		return err
	}
	var removedTokens []string
	for tokenRows.Next() {
		var hash string
		if err := tokenRows.Scan(&hash); err != nil {
			tokenRows.Close()
			return err
		}
		if !currentTokens[hash] {
			removedTokens = append(removedTokens, hash)
		}
	}
	tokenRows.Close()
	if err := tokenRows.Err(); err != nil {
		return err
	}
	for _, hash := range removedTokens {
		if _, err := tx.ExecContext(ctx, `DELETE FROM auth_tokens WHERE source=? AND token_hash=?`, sourceFriend, hash); err != nil {
			return err
		}
	}
	// Friends no longer in the list lost access.
	// Only friends who still have access can lose it: users already
	// deactivated by an earlier sync are not counted (or rewritten) again.
	rows, err = tx.QueryContext(ctx, `SELECT id FROM auth_users WHERE is_owner=0 AND plex_id IS NOT NULL AND (active=1 OR plex_shared=1)`)
	if err != nil {
		return err
	}
	var gone []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		if !keep[id] {
			gone = append(gone, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range gone {
		if _, err := tx.ExecContext(ctx, `UPDATE auth_users SET active=0, plex_shared=0, updated_at=? WHERE id=?`, now, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM auth_plex_defaults WHERE user_id=?`, id); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if len(gone) > 0 {
		s.accessChanged()
		s.log.Info("friends lost access", "count", len(gone))
	}
	err = s.reload(ctx)
	if err == nil {
		s.mu.Lock()
		if s.ownerPlexID == ownerPlexID {
			s.homeSyncedOwnerID = ownerPlexID
		}
		s.mu.Unlock()
	}
	s.notify("")
	if err == nil {
		for id := range shareRulesChanged {
			s.emitViewerEvent(ViewerEvent{Kind: "share_rules_changed", ViewerID: id, Actor: "plex"})
		}
	}
	for _, ev := range joined {
		s.emitViewerEvent(ev)
	}
	for _, id := range gone {
		s.emitViewerEvent(ViewerEvent{
			Kind:     "deactivated",
			ViewerID: id,
			Username: priorUsers[id].name,
			Reason:   "plex_unshared",
			Actor:    "plex",
		})
	}
	return err
}

// sectionIDs converts plex.tv section keys ("1", "/library/sections/1") to
// ints; nil when everything is shared.
func sectionIDs(keys []string, all bool) []int {
	if all {
		return []int{}
	}
	out := []int{}
	for _, k := range keys {
		k = strings.TrimRight(k, "/")
		if i := strings.LastIndex(k, "/"); i >= 0 {
			k = k[i+1:]
		}
		if n, err := strconv.Atoi(k); err == nil {
			out = append(out, n)
		}
	}
	return out
}

// Users implements core.Auth: active users, owner first, then by name.
func (s *Service) Users(ctx context.Context) ([]core.User, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]core.User, 0, len(s.users))
	for _, r := range s.users {
		if r.Active {
			out = append(out, r.effective())
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsOwner != out[j].IsOwner {
			return out[i].IsOwner
		}
		ti, tj := strings.ToLower(out[i].Title), strings.ToLower(out[j].Title)
		if ti != tj {
			return ti < tj
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// ActiveUser returns a current access snapshot, including for stream grants.
func (s *Service) ActiveUser(ctx context.Context, id int64) (*core.User, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if u := s.activeUser(id); u != nil {
		return u, nil
	}
	return nil, core.ErrUnauthorized
}

// RecentViewers returns up to limit viewers who may use the server now and were
// seen since, the latest first.
func (s *Service) RecentViewers(since time.Time, limit int) []int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var recent []*row
	for _, r := range s.users {
		if r.Active && !r.LastSeen.Before(since) {
			recent = append(recent, r)
		}
	}
	slices.SortFunc(recent, func(a, b *row) int {
		return cmp.Or(b.LastSeen.Compare(a.LastSeen), cmp.Compare(a.ID, b.ID))
	})
	ids := make([]int64, 0, limit)
	for _, r := range recent[:min(limit, len(recent))] {
		ids = append(ids, r.ID)
	}
	return ids
}

// PolicyUser reads durable membership and restrictions without the process cache.
// A read request reads each viewer once; every caller gets its own copy.
func (s *Service) PolicyUser(ctx context.Context, id int64) (*core.User, error) {
	r, err := reqmemo.Do(ctx, fmt.Sprintf("auth:policy-user:%p:%d", s, id), func() (*row, error) {
		return scanRow(store.CatalogueReader(ctx, s.db).QueryRowContext(ctx, `SELECT `+userColumns(ctx, s.db)+` FROM auth_users WHERE id=?`, id))
	})
	if err != nil {
		return nil, err
	}
	if !r.Active {
		return nil, core.ErrUnauthorized
	}
	u := r.effective()
	return &u, nil
}

// UserInfo is a user plus bookkeeping for the admin UI.
type UserInfo struct {
	core.User
	Active       bool      `json:"active"`
	Origin       string    `json:"origin"`
	Home         bool      `json:"home"`
	Restricted   bool      `json:"restricted"`
	PlexSections []int     `json:"plexSections"`
	LastSeen     time.Time `json:"lastSeen,omitempty"`
	// OwnerEnabled is false when the owner paused this viewer;
	// PlexShared is whether plex.tv still shares the server with them;
	// HasPlex is whether the viewer carries a Plex account id.
	OwnerEnabled bool `json:"ownerEnabled"`
	PlexShared   bool `json:"plexShared"`
	HasPlex      bool `json:"hasPlex"`
}

// HomeMember reports active Plex Home membership with a constant-time lookup.
func (s *Service) HomeMember(id int64) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	r := s.users[id]
	return r != nil && r.Active && r.Home
}

// AllUsers lists every known user including those who lost access.
func (s *Service) AllUsers(ctx context.Context) ([]UserInfo, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]UserInfo, 0, len(s.users))
	for _, r := range s.users {
		out = append(out, r.userInfo())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// UserInfoByID returns one stored identity for owner administration.
func (s *Service) UserInfoByID(id int64) (UserInfo, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	r := s.users[id]
	if r == nil {
		return UserInfo{}, core.ErrNotFound
	}
	return r.userInfo(), nil
}

func (r *row) userInfo() UserInfo {
	return UserInfo{User: r.effective(), Active: r.Active, Origin: r.Origin, Home: r.Home,
		Restricted: r.Restricted, PlexSections: append([]int{}, r.PlexSections...), LastSeen: r.LastSeen,
		OwnerEnabled: r.OwnerEnabled, PlexShared: r.PlexShared, HasPlex: r.HasPlex}
}

// User returns one user by local id (active or not).
func (s *Service) User(ctx context.Context, id int64) (*core.User, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	r := s.users[id]
	if r == nil {
		return nil, core.ErrNotFound
	}
	u := r.effective()
	return &u, nil
}

// KnownUsers returns every known user (active and deactivated).
func (s *Service) KnownUsers(ctx context.Context) ([]core.User, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]core.User, 0, len(s.users))
	for _, r := range s.users {
		out = append(out, r.effective())
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsOwner != out[j].IsOwner {
			return out[i].IsOwner
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// Owner implements core.Auth.
func (s *Service) Owner(ctx context.Context) (*core.User, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var r *row
	for _, candidate := range s.users {
		if candidate.IsOwner {
			r = candidate
			break
		}
	}
	if r == nil {
		return nil, core.ErrNotFound
	}
	u := r.effective()
	return &u, nil
}

// UpdateUser implements core.Auth. It changes only per-user settings:
// stream limit, content rating cap, languages and allowed sections.
// Identity fields come from plex.tv and are ignored.
// plexShareEcho reports sections that are only the plex.tv share effective()
// filled in for a viewer without an Ether-side library restriction.
func (s *Service) plexShareEcho(id int64, secs []core.LibraryID) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	r := s.users[id]
	if r == nil || r.IsOwner || len(r.AllowedLibraries) > 0 || len(r.PlexSections) == 0 || len(secs) != len(r.PlexSections) {
		return false
	}
	have := map[core.LibraryID]bool{}
	for _, sec := range r.PlexSections {
		have[core.LibraryID(sec)] = true
	}
	for _, sec := range secs {
		if !have[sec] {
			return false
		}
	}
	return true
}

func viewerLanguagesJSON(languages []string) string {
	out := []string{}
	seen := map[string]bool{}
	for _, language := range languages {
		language = strings.ToLower(strings.TrimSpace(language))
		if language != "" && !seen[language] {
			seen[language] = true
			out = append(out, language)
		}
	}
	raw, _ := json.Marshal(out)
	return string(raw)
}

// UpdateViewerLanguagesInTransaction mirrors track rules into the viewer row.
// The caller holds the viewer lock and publishes the change after commit.
func (s *Service) UpdateViewerLanguagesInTransaction(ctx context.Context, tx *sql.Tx, id int64, audio, subtitles []string) (bool, error) {
	auds := viewerLanguagesJSON(audio)
	subs := viewerLanguagesJSON(subtitles)
	res, err := tx.ExecContext(ctx, `UPDATE auth_users SET audio_languages=?, subtitle_languages=?, inherits_languages=0, updated_at=? WHERE id=? AND (inherits_languages<>0 OR audio_languages<>? OR subtitle_languages<>?)`, auds, subs, s.o.Now().Unix(), id, auds, subs)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (s *Service) ViewerLanguagesCommitted(ctx context.Context) {
	s.gen.Add(1)
	if err := s.reload(ctx); err != nil {
		s.log.Warn("auth: reload after viewer language update", "err", err)
	}
	s.notify("")
}

func (s *Service) UpdateUser(ctx context.Context, u core.User) error {
	if u.StreamLimit < 0 {
		return fmt.Errorf("auth: stream limit must be >= 0")
	}
	subs := viewerLanguagesJSON(u.SubtitleLanguages)
	auds := viewerLanguagesJSON(u.AudioLanguages)
	s.mu.RLock()
	current := s.users[u.ID]
	languagesChanged := current != nil && (subs != viewerLanguagesJSON(current.SubtitleLanguages) || auds != viewerLanguagesJSON(current.AudioLanguages))
	s.mu.RUnlock()
	secs := u.AllowedLibraries
	if secs == nil {
		secs = []core.LibraryID{}
	}
	if s.plexShareEcho(u.ID, secs) {
		// The caller passed back the plex.tv share that ActiveUser and the
		// viewer list fill in when Ether adds no restriction of its own.
		// Storing it would freeze today's share: libraries later shared or
		// unshared on app.plex.tv would stop applying to this viewer.
		secs = []core.LibraryID{}
	}
	secJSON, _ := json.Marshal(secs)
	// A policy-only save echoes the effective lists. Keep inheritance in
	// that case, and leave the mirror of saved rules to the track writers.
	const updatePolicy = `UPDATE auth_users SET stream_limit=?, max_content_rating=?, allowed_libraries=?, updated_at=?`
	args := []any{u.StreamLimit, strings.TrimSpace(u.MaxContentRating), string(secJSON), s.o.Now().Unix()}
	query := updatePolicy
	if languagesChanged {
		const explicitLanguages = `NOT EXISTS (SELECT 1 FROM trackprefs_rules WHERE user_id=auth_users.id)`
		query += `, subtitle_languages=CASE WHEN ` + explicitLanguages + ` THEN ? ELSE subtitle_languages END,
			audio_languages=CASE WHEN ` + explicitLanguages + ` THEN ? ELSE audio_languages END,
			inherits_languages=CASE WHEN ` + explicitLanguages + ` THEN 0 ELSE inherits_languages END`
		args = append(args, subs, auds)
	}
	res, err := s.db.ExecContext(ctx, query+` WHERE id=?`, append(args, u.ID)...)
	if err != nil {
		return fmt.Errorf("auth: update user: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return core.ErrNotFound
	}
	s.accessChanged()
	err = s.refreshViewer(ctx, u.ID)
	s.notify("")
	if err == nil {
		name := u.Username
		if cur, e := s.User(ctx, u.ID); e == nil && cur != nil {
			if cur.Username != "" {
				name = cur.Username
			} else if cur.Title != "" {
				name = cur.Title
			}
		}
		s.emitViewerEvent(ViewerEvent{
			Kind:             "access_changed",
			ViewerID:         u.ID,
			Username:         name,
			StreamLimit:      u.StreamLimit,
			MaxContentRating: strings.TrimSpace(u.MaxContentRating),
			AllowedLibraries: append([]core.LibraryID(nil), secs...),
			Actor:            "owner",
		})
	}
	return err
}

// WriteTrackLanguages mirrors the ordered playback lists in the viewer row
// without rewriting account policy from a cached user snapshot.
func (s *Service) WriteTrackLanguages(ctx context.Context, tx *sql.Tx, user int64, audio, subtitles []string) (bool, error) {
	aud, sub := viewerLanguagesJSON(audio), viewerLanguagesJSON(subtitles)
	result, err := tx.ExecContext(ctx, `UPDATE auth_users SET audio_languages=?, subtitle_languages=?, inherits_languages=0, updated_at=? WHERE id=? AND active=1 AND (inherits_languages<>0 OR audio_languages<>? OR subtitle_languages<>?)`, aud, sub, s.o.Now().Unix(), user, aud, sub)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count != 0, err
}

// TrackLanguagesCommitted refreshes the account view after the durable write.
func (s *Service) TrackLanguagesCommitted(ctx context.Context) error {
	s.gen.Add(1)
	err := s.reload(ctx)
	s.notify("")
	return err
}
