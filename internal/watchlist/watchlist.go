// Package watchlist ingests authorized viewers' watchlists and lazily checks
// their release availability.
package watchlist

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/plexguid"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/schedule"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/google/uuid"
)

const Redacted = "••••"

func init() {
	store.Register("watchlist", 17, `CREATE INDEX watchlist_membership_order ON watchlist_items(user_id,added DESC,item_key,source);`)

	store.Register("watchlist", 1, `
CREATE TABLE watchlist_settings(id INTEGER PRIMARY KEY CHECK(id=1),value TEXT NOT NULL);
CREATE TABLE watchlist_items(user_id INTEGER NOT NULL,item_key INTEGER NOT NULL,source TEXT NOT NULL,title TEXT NOT NULL,added INTEGER NOT NULL,checked INTEGER NOT NULL DEFAULT 0,available INTEGER NOT NULL DEFAULT 0,notified INTEGER NOT NULL DEFAULT 0,warmed INTEGER NOT NULL DEFAULT 0,PRIMARY KEY(user_id,item_key,source));
CREATE INDEX watchlist_viewer ON watchlist_items(user_id,available,added);
`)
	// Cluster-wide record of the last scheduled pass, so a new leader
	// continues the schedule rather than re-running at once.
	store.Register("watchlist", 2, `CREATE TABLE watchlist_meta(k TEXT PRIMARY KEY, v TEXT NOT NULL DEFAULT '');`)
	store.Register("watchlist", 4, `CREATE TABLE watchlist_community_jobs(id INTEGER PRIMARY KEY AUTOINCREMENT,user_id INTEGER NOT NULL,state TEXT NOT NULL,created_at INTEGER NOT NULL,started_at INTEGER NOT NULL DEFAULT 0,finished_at INTEGER NOT NULL DEFAULT 0,count INTEGER NOT NULL DEFAULT 0,error TEXT NOT NULL DEFAULT '',plex TEXT NOT NULL DEFAULT ''); CREATE UNIQUE INDEX watchlist_community_active ON watchlist_community_jobs(user_id) WHERE state IN ('queued','running'); CREATE INDEX watchlist_community_history ON watchlist_community_jobs(user_id,id);`)
	store.Register("watchlist", 5, `CREATE TABLE watchlist_community_locks(user_id TEXT PRIMARY KEY,touched INTEGER NOT NULL);`)
	store.Register("watchlist", 7, `CREATE TABLE watchlist_rss_authors(friend_id TEXT NOT NULL,item_key INTEGER NOT NULL,PRIMARY KEY(friend_id,item_key));`)
	store.Register("watchlist", 10, `CREATE INDEX watchlist_checked ON watchlist_items(user_id,checked);`)
	const revisionFields = "NEW.item_key<>OLD.item_key OR NEW.source<>OLD.source OR NEW.title<>OLD.title OR NEW.added<>OLD.added OR NEW.checked<>OLD.checked OR NEW.available<>OLD.available"
	store.RegisterViewerRevision("watchlist", 11, "watchlist_items", "watchlist_items_revision", revisionFields)
	const ordinal = `ALTER TABLE watchlist_items ADD COLUMN source_ordinal INTEGER;`
	const revision = "watchlist_items_revision"
	const rankFields = revisionFields + " OR COALESCE(NEW.source_ordinal,0)<>COALESCE(OLD.source_ordinal,0)"
	const increment = "generation=watchlist_items_revision.generation+1"
	store.Register("watchlist", 15, ordinal+`
DROP TRIGGER watchlist_items_revision_insert;
DROP TRIGGER watchlist_items_revision_delete;
DROP TRIGGER watchlist_items_revision_update;
DROP TRIGGER watchlist_items_revision_move;
`+store.ViewerRevisionTriggers(store.SQLite, "watchlist_items", revision, "generation", "1", increment, rankFields))
	store.RegisterDialect("watchlist", 15, store.Postgres, ordinal+`
DROP TRIGGER watchlist_items_revision_change ON watchlist_items;
DROP FUNCTION watchlist_items_revision_change();
`+store.ViewerRevisionTriggers(store.Postgres, "watchlist_items", revision, "generation", "1", increment, rankFields))
}

type Source interface {
	Watchlist(context.Context, int64, int) ([]core.Title, error)
}

type snapshotSource interface {
	WatchlistSnapshot(context.Context, int64) (core.WatchlistSnapshot, error)
}

func requireUsableSnapshot(snapshot core.WatchlistSnapshot) error {
	if !snapshot.Complete && !snapshot.Capped {
		return errors.New("The watchlist could not be read in full")
	}
	return nil
}

type Notifier interface {
	TitleAvailable(context.Context, string) error
}

// Account-source names in settings and feed encryption contexts are persisted identities.
type Settings struct {
	PlexFriendsStatus    []FriendFeedStatus `json:"plexFriendsStatus,omitempty"`
	Enabled              bool               `json:"enabled"`
	Plex                 bool               `json:"plex"`
	PlexFriendsRSSURL    string             `json:"plexFriendsRssUrl"`
	PlexOwnerRSSURL      string             `json:"plexOwnerRssUrl"`
	PlexFriendsRSSStatus *RSSFeedStatus     `json:"plexFriendsRssStatus,omitempty"`
	PlexOwnerRSSStatus   *RSSFeedStatus     `json:"plexOwnerRssStatus,omitempty"`
	Trakt                bool               `json:"trakt"`
	Notify               bool               `json:"notify"`
	Prewarm              bool               `json:"prewarm"`
	CheckHours           int                `json:"checkHours"`
	NaturalSearch        bool               `json:"naturalSearch"`
	Recaps               bool               `json:"recaps"`
	SubtitleTranslate    bool               `json:"subtitleTranslate"`
	SpeechToText         bool               `json:"speechToText"`
	OverviewTranslate    bool               `json:"overviewTranslate"`
}

// RowScope describes one library partition of a configured Watchlist row.
type RowScope struct {
	Library core.LibraryID
	Name    string
	Filter  func([]core.Title) []core.Title
}

type Options struct {
	HomeMembership func(context.Context, core.LibraryID) (string, []any, error)
	HomeScopes     func(context.Context, *core.User, core.Row) []RowScope
	Rows           func(context.Context, *core.User) []core.Row
	User           func(context.Context, int64) (*core.User, error)
	Availability   func(context.Context, *core.Title) (ready, handled bool, err error)
	OnAdded        func() // wakes the bounded intent consumer after membership commits

	Community  *plextv.CommunityClient
	OwnerToken func(context.Context) (string, error)
	PlexLookup func(context.Context, string) (core.RatingKey, error)
	Logger     *slog.Logger
	Sealer     config.FieldSealer
	Catalog    core.Catalog
	Resolver   core.Resolver
	Engine     core.Engine
	Trakt      Source
	MDBList    Source
	Tokens     func(context.Context, int64) (string, error)
	Users      func(context.Context) ([]core.User, error)
	// Allowed applies the viewer's title policy on the caller's context.
	// PreparePolicy reads what Allowed checks of a batch of titles at once,
	// so a list checks its titles against one read (policyFor).
	Allowed          func(context.Context, *core.User, *core.Title) bool
	PreparePolicy    func(context.Context, *core.User, []core.Title) context.Context
	Notifier         Notifier
	Client           *http.Client
	PlexBaseURL      string
	ClientIdentifier string
	Now              func() time.Time
	ManagedWarming   bool // route explicit intent through the budgeted cache planner
	PrewarmBytes     int64
	// Cache records why an arrival was warmed when it supports provenance.
	Cache core.CacheProvenanceRecorder
	// SyncInterval is how often Run passes over every viewer (30m).
	SyncInterval time.Duration
	// RSSInterval is how often Run polls configured Plex watchlist RSS feeds (5m).
	// This is an internal scheduling option, not a persisted owner setting.
	RSSInterval time.Duration
	// ResumeSchedule makes Run wait until SyncInterval has passed since the
	// last pass recorded in the database (by any node) before its first
	// pass, instead of passing at once. A cluster sets it because Run
	// restarts on every leader handoff.
	ResumeSchedule bool
	// OnAvailable runs when a watchlist title first becomes playable.
	// The key is the movie, show, or newly released episode.
	OnAvailable func(context.Context, int64, core.RatingKey)
	// OnUnavailable runs when a previously playable watchlist title loses playability.
	OnUnavailable func(context.Context, int64, core.Title, string)
	// OnSynced runs after a viewer's watchlist finishes syncing from a provider.
	OnSynced func(SyncEvent)
	// OnFriendsRSSChanged runs when the household "Friends' watchlists" set changes.
	OnFriendsRSSChanged func(context.Context)
}

// SyncEvent describes a completed external watchlist sync for a viewer.
type SyncEvent struct {
	Provider   string
	ViewerID   int64
	Added      int
	Removed    int
	TotalItems int
	DurationMS int64
}
type Service struct {
	db                 *sql.DB
	o                  Options
	checkSlot          chan struct{}
	addMu              sync.Mutex
	addPending         map[addedTitle]struct{}
	addQueue           []addedTitle
	addWake            chan struct{}
	rssMu              sync.Mutex
	rssClient          *http.Client
	communityMu        sync.Mutex
	nextCheck          time.Time
	gen                atomic.Uint64
	friendsSyncRunning atomic.Bool
	// traktFlushing holds the viewers whose waiting Trakt changes are being
	// sent after their full mark cleared; traktFlushes counts those runs.
	traktFlushing sync.Map
	traktFlushes  sync.WaitGroup
}

// Generation changes when watchlist membership changes.
func (s *Service) Generation() uint64 {
	if s == nil {
		return 0
	}
	return s.gen.Load()
}

type Item struct {
	Title       core.Title `json:"title"`
	Sources     []string   `json:"sources"`
	AddedAt     time.Time  `json:"addedAt"`
	CheckedAt   time.Time  `json:"checkedAt,omitempty"`
	AvailableAt time.Time  `json:"availableAt,omitempty"`
}

func New(db *sql.DB, o Options) *Service {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Client == nil {
		o.Client = egress.Client(egress.CapMetadata, 20*time.Second)
		o.Client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	if o.Community == nil {
		// Community is an account service; Discover watchlist metadata above
		// remains on the independently selectable metadata route.
		client := egress.Client(egress.CapPlexTV, 20*time.Second)
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		o.Community = &plextv.CommunityClient{Client: client}
	}
	if o.PlexBaseURL == "" {
		o.PlexBaseURL = "https://discover.provider.plex.tv"
	}
	if o.ClientIdentifier == "" {
		o.ClientIdentifier = plexguid.ClientIdentifier("", "")
	}
	if o.PrewarmBytes <= 0 {
		o.PrewarmBytes = 8 << 20
	}
	if o.SyncInterval <= 0 {
		o.SyncInterval = 30 * time.Minute
	}
	if o.RSSInterval <= 0 {
		o.RSSInterval = 5 * time.Minute
	}
	return &Service{db: db, o: o, rssClient: rssHTTPClient(o.Client), checkSlot: make(chan struct{}, 1), addWake: make(chan struct{}, 1), addPending: make(map[addedTitle]struct{})}
}

func (s *Service) memoKey() string { return fmt.Sprintf("watchlist:settings:%p", s) }

func friendsRSSContext() []string { return []string{"watchlist_settings", "plexFriendsRssUrl", "1"} }
func ownerRSSContext() []string   { return []string{"watchlist_settings", "plexOwnerRssUrl", "1"} }

type settingsReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readSettingsRow(ctx context.Context, db settingsReader) (*string, error) {
	var raw string
	err := db.QueryRowContext(ctx, `SELECT value FROM watchlist_settings WHERE id=1`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &raw, err
}

func (s *Service) settings(ctx context.Context) (Settings, error) {
	// Every item of a list asks: read the row once per request.
	row, err := reqmemo.Do(ctx, s.memoKey(), func() (*string, error) {
		return readSettingsRow(ctx, s.db)
	})
	if err != nil {
		return Settings{}, err
	}
	return s.decodeSettings(row)
}

func (s *Service) decodeSettings(row *string) (Settings, error) {
	v := Settings{Plex: true, Trakt: true, CheckHours: 6}
	var err error
	if row == nil {
		return v, nil
	}
	if err = json.Unmarshal([]byte(*row), &v); err != nil {
		return v, err
	}
	if v.PlexFriendsRSSURL, _, err = config.OpenWith(s.o.Sealer, v.PlexFriendsRSSURL, friendsRSSContext()...); err != nil {
		return v, fmt.Errorf("watchlist: stored friends RSS URL: %w", err)
	}
	if v.PlexOwnerRSSURL, _, err = config.OpenWith(s.o.Sealer, v.PlexOwnerRSSURL, ownerRSSContext()...); err != nil {
		return v, fmt.Errorf("watchlist: stored owner RSS URL: %w", err)
	}
	v.PlexFriendsStatus = nil
	v.PlexFriendsRSSStatus = nil
	v.PlexOwnerRSSStatus = nil
	return v, nil
}

func (s *Service) encodeSettings(v Settings) (string, error) {
	var err error
	v.PlexFriendsStatus = nil
	v.PlexFriendsRSSStatus = nil
	v.PlexOwnerRSSStatus = nil
	if v.PlexFriendsRSSURL, err = config.SealWith(s.o.Sealer, v.PlexFriendsRSSURL, friendsRSSContext()...); err != nil {
		return "", fmt.Errorf("watchlist: seal friends RSS URL: %w", err)
	}
	if v.PlexOwnerRSSURL, err = config.SealWith(s.o.Sealer, v.PlexOwnerRSSURL, ownerRSSContext()...); err != nil {
		return "", fmt.Errorf("watchlist: seal owner RSS URL: %w", err)
	}
	// Give each saved configuration a distinct revision, even when switching
	// back to a previous URL or running without credential sealing.
	raw, err := json.Marshal(struct {
		Settings
		Revision string `json:"revision"`
	}{v, uuid.NewString()})
	return string(raw), err
}

// MigrateSecrets seals RSS URLs stored in plaintext; it returns 1 when it
// rewrote the settings row. Unreadable rows are left untouched.
func (s *Service) MigrateSecrets(ctx context.Context) (int, error) {
	if s == nil || s.db == nil || s.o.Sealer == nil {
		return 0, nil
	}
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM watchlist_settings WHERE id=1`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var v Settings
	if err = json.Unmarshal([]byte(raw), &v); err != nil {
		return 0, err
	}
	friendsPlain, friendsLegacy, err := config.OpenWith(s.o.Sealer, v.PlexFriendsRSSURL, friendsRSSContext()...)
	if err != nil {
		return 0, fmt.Errorf("watchlist: stored friends RSS URL left unchanged: %w", err)
	}
	ownerPlain, ownerLegacy, err := config.OpenWith(s.o.Sealer, v.PlexOwnerRSSURL, ownerRSSContext()...)
	if err != nil {
		return 0, fmt.Errorf("watchlist: stored owner RSS URL left unchanged: %w", err)
	}
	if !friendsLegacy && !ownerLegacy {
		return 0, nil
	}
	v.PlexFriendsRSSURL = friendsPlain
	v.PlexOwnerRSSURL = ownerPlain
	next, err := s.encodeSettings(v)
	if err != nil || next == raw {
		return 0, err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE watchlist_settings SET value=? WHERE id=1 AND value=?`, next, raw)
	if err != nil {
		return 0, err
	}
	reqmemo.Forget(ctx, s.memoKey())
	n, _ := res.RowsAffected()
	return int(n), nil
}

// FeatureSettings is Settings without the friend/feed status reads: the
// stored switches alone, memoized per request by settings. Per-item
// feature gates (recaps, natural search, language features) read this so
// rendering a page never re-reads the community status rows per item.
func (s *Service) FeatureSettings(ctx context.Context) (Settings, error) {
	return s.settings(ctx)
}

func (s *Service) Settings(ctx context.Context) (Settings, error) {
	v, err := s.settings(ctx)
	if err != nil {
		return v, err
	}
	// Status rows change only on a sync, never within one read request:
	// read them once per request however many items ask.
	type statuses struct {
		friends []FriendFeedStatus
		feed    *RSSFeedStatus
		owner   *RSSFeedStatus
	}
	st, _ := reqmemo.Do(ctx, s.memoKey()+":status", func() (statuses, error) {
		return statuses{
			friends: s.friendStatuses(ctx),
			feed:    s.feedStatus(ctx, v.PlexFriendsRSSURL, metaKeyFriendsRSS),
			owner:   s.feedStatus(ctx, v.PlexOwnerRSSURL, metaKeyOwnerRSS),
		}, nil
	})
	v.PlexFriendsStatus = st.friends
	v.PlexFriendsRSSStatus = st.feed
	v.PlexOwnerRSSStatus = st.owner
	if v.PlexFriendsRSSURL != "" {
		v.PlexFriendsRSSURL = Redacted
	}
	if v.PlexOwnerRSSURL != "" {
		v.PlexOwnerRSSURL = Redacted
	}
	return v, nil
}

func (s *Service) SaveSettings(ctx context.Context, v Settings) error {
	reqmemo.Forget(ctx, s.memoKey())
	if v.CheckHours < 1 || v.CheckHours > 168 {
		return errors.New("check interval must be between 1 and 168 hours")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := store.LockKey(ctx, store.DialectOf(s.db), tx, "watchlist:settings"); err != nil {
		return err
	}
	row, err := readSettingsRow(ctx, tx)
	if err != nil {
		return err
	}
	old, err := s.decodeSettings(row)
	if err != nil {
		return err
	}
	if v.PlexFriendsRSSURL == Redacted {
		if old.PlexFriendsRSSURL == "" {
			return errors.New("enter the Friends' Watchlist RSS URL")
		}
		v.PlexFriendsRSSURL = old.PlexFriendsRSSURL
	} else {
		v.PlexFriendsRSSURL = strings.TrimSpace(v.PlexFriendsRSSURL)
		if err := validateRSSURL(v.PlexFriendsRSSURL); err != nil {
			return err
		}
	}
	if v.PlexOwnerRSSURL == Redacted {
		if old.PlexOwnerRSSURL == "" {
			return errors.New("enter Your Watchlist RSS URL")
		}
		v.PlexOwnerRSSURL = old.PlexOwnerRSSURL
	} else {
		v.PlexOwnerRSSURL = strings.TrimSpace(v.PlexOwnerRSSURL)
		if err := validateRSSURL(v.PlexOwnerRSSURL); err != nil {
			return err
		}
	}
	raw, err := s.encodeSettings(v)
	if err != nil {
		return err
	}
	var previous string
	if row != nil {
		previous = *row
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO watchlist_settings(id,value) VALUES(1,?) ON CONFLICT(id) DO UPDATE SET value=excluded.value WHERE watchlist_settings.value=?`, raw, previous)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return errors.New("Settings unavailable")
	}
	friendsCleared := v.PlexFriendsRSSURL == "" && old.PlexFriendsRSSURL != ""
	removed := 0
	for _, feed := range []struct {
		source, metaKey, before, after string
	}{
		{sourcePlexFriendsRSS, metaKeyFriendsRSS, old.PlexFriendsRSSURL, v.PlexFriendsRSSURL},
		{sourcePlexOwnerRSS, metaKeyOwnerRSS, old.PlexOwnerRSSURL, v.PlexOwnerRSSURL},
	} {
		if feed.before == feed.after {
			continue
		}
		if feed.after == "" {
			count, err := s.clearFeedSourceTx(ctx, tx, feed.source, feed.metaKey)
			if err != nil {
				return err
			}
			removed += count
		} else if _, err := tx.ExecContext(ctx, `DELETE FROM watchlist_meta WHERE k=?`, feed.metaKey); err != nil {
			return err
		}
	}
	activatePrewarm := v.Prewarm && !old.Prewarm
	if activatePrewarm {
		if err := queueRecentWarmAdds(ctx, tx); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	reqmemo.Forget(ctx, s.memoKey())
	if removed > 0 {
		s.gen.Add(1)
	}
	if friendsCleared {
		s.notifyFriendsRSSChanged(ctx)
	}
	if activatePrewarm && s.o.OnAdded != nil {
		s.o.OnAdded()
	}
	return nil
}

// policyFor reads u's policy evidence for titles once, so the checks of
// those titles on the returned context read none.
func (s *Service) policyFor(ctx context.Context, u *core.User, titles []core.Title) context.Context {
	if s.o.PreparePolicy == nil || s.o.Allowed == nil || u == nil || u.IsOwner || len(titles) == 0 {
		return ctx
	}
	return s.o.PreparePolicy(ctx, u, titles)
}

func (s *Service) allowed(ctx context.Context, u *core.User, t *core.Title) bool {
	if u == nil || t == nil || t.Adult || contentrating.Exceeds(t.ContentRating, u.MaxContentRating) {
		return false
	}
	section := core.LibraryMovies
	if t.Type != core.TypeMovie {
		section = core.LibraryShows
	}
	if len(u.AllowedLibraries) > 0 {
		ok := false
		for _, id := range u.AllowedLibraries {
			ok = ok || id == section
		}
		if !ok {
			return false
		}
	}
	return s.o.Allowed == nil || s.o.Allowed(ctx, u, t)
}

// allowedItems keeps the items allowedForSet admits, with the policy
// evidence for all of them read once.
func (s *Service) allowedItems(ctx context.Context, u *core.User, items []Item) []Item {
	titles := make([]core.Title, len(items))
	for i := range items {
		titles[i] = items[i].Title
	}
	ctx = s.policyFor(ctx, u, titles)
	out := items[:0]
	for _, item := range items {
		if s.allowedForSet(ctx, u, &item.Title) {
			out = append(out, item)
		}
	}
	return out
}

// allowedForSet applies viewer rules when u != nil, and household safety
// (non-adult) when u == nil (the shared Friends' watchlists set).
func (s *Service) allowedForSet(ctx context.Context, u *core.User, t *core.Title) bool {
	if u != nil {
		return s.allowed(ctx, u, t)
	}
	return t != nil && !t.Adult
}

func (s *Service) Remind(ctx context.Context, u *core.User, key core.RatingKey) error {
	t, err := s.o.Catalog.Get(ctx, key)
	if err != nil {
		return err
	}
	if !s.allowed(ctx, u, t) {
		return core.ErrNotFound
	}
	return s.upsert(ctx, u.ID, "manual", *t)
}

// Contains reports membership from any watchlist source for one viewer.
func (s *Service) Contains(ctx context.Context, userID int64, key core.RatingKey) (bool, error) {
	var present bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM watchlist_items WHERE user_id=? AND item_key=?)`, userID, key).Scan(&present)
	return present, err
}

// ContainsMany reads membership for a page in one query per chunk.
func (s *Service) ContainsMany(ctx context.Context, userID int64, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
	out := make(map[core.RatingKey]bool, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	for start := 0; start < len(keys); start += 400 {
		chunk := keys[start:min(start+400, len(keys))]
		args := make([]any, 0, len(chunk)+1)
		args = append(args, userID)
		query := `SELECT item_key FROM watchlist_items WHERE user_id=? AND item_key IN (`
		for i, key := range chunk {
			if i > 0 {
				query += ","
			}
			query += "?"
			args = append(args, key)
		}
		query += ")"
		rows, err := s.db.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var key int64
			if err := rows.Scan(&key); err != nil {
				rows.Close()
				return nil, err
			}
			out[core.RatingKey(key)] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}
func (s *Service) Remove(ctx context.Context, userID int64, key core.RatingKey) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := removeMembership(ctx, tx, userID, key); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.gen.Add(1)
	return nil
}
func removeMembership(ctx context.Context, tx *sql.Tx, userID int64, key core.RatingKey) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM watchlist_items WHERE user_id=? AND item_key=?`, userID, key); err != nil {
		return err
	}
	if err := forgetItemChecks(ctx, tx, userID, key); err != nil {
		return err
	}
	return nil
}

func (s *Service) upsert(ctx context.Context, uid int64, source string, t core.Title) error {
	raw, err := json.Marshal(t)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	added, err := s.storeAdd(ctx, tx, uid, source, t.Key, string(raw))
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.gen.Add(1)
	if added {
		s.queueAdded(uid, t.Key)
	}
	if s.o.OnAdded != nil {
		s.o.OnAdded()
	}
	return nil
}

func (s *Service) storeAdd(ctx context.Context, tx *sql.Tx, uid int64, source string, key core.RatingKey, title string) (bool, error) {
	return storeAddAt(ctx, tx, uid, source, key, title, s.o.Now().Unix())
}

func storeAddAt(ctx context.Context, tx *sql.Tx, uid int64, source string, key core.RatingKey, title string, addedAt int64) (bool, error) {
	var present bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM watchlist_items WHERE user_id=? AND item_key=?)`, uid, key).Scan(&present); err != nil {
		return false, err
	}
	if err := queueWarmAdd(ctx, tx, uid, key, addedAt); err != nil {
		return false, err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO watchlist_items(user_id,item_key,source,title,added) VALUES(?,?,?,?,?) ON CONFLICT(user_id,item_key,source) DO UPDATE SET title=excluded.title`, uid, key, source, title, addedAt)
	return !present, err
}

func (s *Service) replace(ctx context.Context, u *core.User, source string, ts []core.Title) error {
	order, err := s.startSnapshot(ctx, u.ID, source)
	if err != nil {
		return err
	}
	return s.applySnapshot(ctx, u, source, core.WatchlistSnapshot{Titles: ts, Complete: true}, order, nil)
}

func (s *Service) applySnapshot(ctx context.Context, u *core.User, source string, snapshot core.WatchlistSnapshot, order snapshotOrder, count *int) error {
	if err := requireUsableSnapshot(snapshot); err != nil {
		return err
	}
	started := s.o.Now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	apply, err := order.advance(ctx, tx, u.ID, source)
	if err != nil {
		return err
	}
	if !apply {
		if count != nil {
			return tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM watchlist_items WHERE user_id=? AND source=?`, u.ID, source).Scan(count)
		}
		return nil
	}
	policyCtx := s.policyFor(ctx, u, snapshot.Titles)
	diff, err := s.reconcileSource(ctx, tx, sourceScope{source: source, viewer: u.ID}, snapshot, func(t *core.Title) bool {
		return s.allowed(policyCtx, u, t)
	}, false)
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if count != nil {
		*count = diff.total
	}
	s.gen.Add(1)
	if ctx.Value(communityScheduledKey{}) != true {
		for _, title := range diff.newTitles {
			s.queueAdded(u.ID, title.Key)
		}
	}
	if s.o.OnAdded != nil {
		s.o.OnAdded()
	}
	if s.o.OnSynced != nil {
		durMS := max(s.o.Now().Sub(started).Milliseconds(), int64(0))
		s.o.OnSynced(SyncEvent{
			Provider:   source,
			ViewerID:   u.ID,
			Added:      diff.added,
			Removed:    diff.removed,
			TotalItems: diff.total,
			DurationMS: durMS,
		})
	}
	return nil
}

// SyncResult describes the Plex outcome of an explicit viewer sync.
// SyncResult names external account sources, independent of the requesting frontend.
type SyncResult struct {
	Plex  string `json:"plex"`
	Count int    `json:"count"`
}

// Sync preserves the last successful snapshot when an upstream fails.
func (s *Service) Sync(ctx context.Context, u *core.User) error {
	return s.syncViewer(ctx, u, &SyncResult{})
}
func (s *Service) syncViewer(ctx context.Context, u *core.User, result *SyncResult) error {
	cfg, err := s.settings(ctx)
	if err != nil {
		return err
	}
	if u == nil {
		return core.ErrUnauthorized
	}
	s.retryTraktWrites(ctx, u.ID, manualWrite)
	var errs []error
	result.Plex = "disabled"
	if !cfg.Enabled {
		return nil
	}
	if cfg.Plex && s.o.Tokens != nil {
		token, e := s.o.Tokens(ctx, u.ID)
		switch {
		case errors.Is(e, core.ErrUnauthorized):
			result.Plex = "synced"
			count, syncErr := 0, error(nil)
			if ctx.Value(communityScheduledKey{}) != true {
				count, syncErr = s.syncCommunityViewer(ctx, u)
			}
			result.Count = count
			if syncErr != nil {
				result.Plex = "refused"
				errs = append(errs, syncErr)
			}
		case errors.Is(e, plextv.ErrHomePINRequired):
			result.Plex = "pin"
			errs = append(errs, e)
		case e != nil:
			result.Plex = "refused"
			errs = append(errs, e)
		case token != "":
			result.Plex = "synced"
			order, e := s.startSnapshot(ctx, u.ID, "plex")
			if e == nil {
				var snapshot core.WatchlistSnapshot
				snapshot, e = s.plex(ctx, token)
				if e == nil {
					e = s.applySnapshot(ctx, u, "plex", snapshot, order, &result.Count)
				}
			}
			if e != nil {
				result.Plex = "refused"
			}
			errs = append(errs, e)
		default:
			result.Plex = "refused"
		}
	}
	if cfg.Trakt && s.o.Trakt != nil {
		errs = append(errs, s.syncSource(ctx, u, "trakt", s.o.Trakt))
	}
	if s.o.MDBList != nil {
		errs = append(errs, s.syncSource(ctx, u, "mdblist", s.o.MDBList))
	}
	return errors.Join(errs...)
}

func (s *Service) syncSource(ctx context.Context, viewer *core.User, name string, source Source) error {
	order, err := s.startSnapshot(ctx, viewer.ID, name)
	if err != nil {
		return err
	}
	var waiting map[core.RatingKey]traktWait
	if name == "trakt" {
		if waiting, err = s.waitingTraktWrites(ctx, viewer.ID); err != nil {
			return err
		}
	}
	var snapshot core.WatchlistSnapshot
	if src, ok := source.(snapshotSource); ok {
		snapshot, err = src.WatchlistSnapshot(ctx, viewer.ID)
	} else {
		// Legacy adapters have no paging metadata. A list at the preview
		// limit cannot establish which keys are absent.
		const limit = 1000
		titles, readErr := source.Watchlist(ctx, viewer.ID, limit)
		snapshot = core.WatchlistSnapshot{Titles: titles, Observed: len(titles), Complete: titles != nil && len(titles) < limit}
		err = readErr
	}
	var unlinked interface{ NotConnected() bool }
	if errors.As(err, &unlinked) && unlinked.NotConnected() {
		return nil
	}
	if err != nil {
		return err
	}
	if name == "trakt" {
		if snapshot.Complete {
			if err := s.dropSettledTraktWrites(ctx, viewer.ID, waiting, snapshot.Titles); err != nil {
				return err
			}
		}
		pending, err := s.pendingTraktRemovals(ctx, viewer.ID)
		if err != nil {
			return err
		}
		if len(pending) > 0 {
			filtered := make([]core.Title, 0, len(snapshot.Titles))
			for _, title := range snapshot.Titles {
				if !pending[title.Key] {
					filtered = append(filtered, title)
				}
			}
			snapshot.Titles = filtered
		}
	}
	return s.applySnapshot(ctx, viewer, name, snapshot, order, nil)
}

func (s *Service) Items(ctx context.Context, u *core.User) ([]Item, error) {
	if u == nil {
		return []Item{}, core.ErrUnauthorized
	}
	return s.itemsForUser(ctx, u.ID, u, 0, false)
}

// HouseholdItems returns released titles in the shared "Friends' watchlists"
// set (user_id=0) for availability monitoring and inspection.
func (s *Service) HouseholdItems(ctx context.Context) ([]Item, error) {
	return s.itemsForUser(ctx, householdUserID, nil, 0, false)
}

func (s *Service) itemsForUser(ctx context.Context, userID int64, policyUser *core.User, key core.RatingKey, includeUnreleased bool) ([]Item, error) {
	out := []Item{}
	query := `SELECT title,source,added,checked,available FROM watchlist_items WHERE user_id=?`
	args := []any{userID}
	if key != 0 {
		query += ` AND item_key=?`
		args = append(args, key)
	}
	// Most recent additions come first. Within the same second, ranked
	// snapshots group by source and use its ordinal, then the stable item key.
	rows, err := s.db.QueryContext(ctx, query+` ORDER BY added DESC,
		CASE WHEN source_ordinal IS NOT NULL THEN source ELSE '' END,
		source_ordinal, item_key, source`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byKey := map[core.RatingKey]int{}
	for rows.Next() {
		var raw, source string
		var added, checked, available int64
		if err := rows.Scan(&raw, &source, &added, &checked, &available); err != nil {
			return nil, err
		}
		var t core.Title
		if json.Unmarshal([]byte(raw), &t) != nil || (!includeUnreleased && !t.IsReleased(s.o.Now())) {
			continue
		}
		if i, ok := byKey[t.Key]; ok {
			out[i].Sources = append(out[i].Sources, source)
			if checked > 0 {
				if ct := time.Unix(checked, 0); out[i].CheckedAt.IsZero() || ct.After(out[i].CheckedAt) {
					out[i].CheckedAt = ct
				}
			}
			if available > 0 {
				if at := time.Unix(available, 0); out[i].AvailableAt.IsZero() || at.Before(out[i].AvailableAt) {
					out[i].AvailableAt = at
				}
			}
			continue
		}
		it := Item{Title: t, Sources: []string{source}, AddedAt: time.Unix(added, 0)}
		if checked > 0 {
			it.CheckedAt = time.Unix(checked, 0)
		}
		if available > 0 {
			it.AvailableAt = time.Unix(available, 0)
		}
		byKey[t.Key] = len(out)
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// The titles are checked against one read of policy evidence.
	return s.allowedItems(ctx, policyUser, out), nil
}

// Check resolves only explicitly watched-for, released titles, never the whole
// catalogue. A healthy resolver result is required before marking available.
//
// A show (or season) becomes available through its first released episode.
// After that, each newer regular episode is resolved once it airs and, when
// a healthy release exists, announced and prewarmed once (see newEpisode).
func (s *Service) Check(ctx context.Context, u *core.User) error {
	cfg, err := s.settings(ctx)
	if err != nil || !cfg.Enabled || s.o.Resolver == nil {
		return err
	}
	items, err := s.Items(ctx, u)
	if err != nil {
		return err
	}
	return s.checkSet(ctx, cfg, u.ID, u, u, items)
}

// CheckHousehold checks availability and prefetches releases for the shared
// "Friends' watchlists" set within the same per-pass 20-title budget.
func (s *Service) CheckHousehold(ctx context.Context) error {
	cfg, err := s.settings(ctx)
	if err != nil || !cfg.Enabled || s.o.Resolver == nil {
		return err
	}
	items, err := s.HouseholdItems(ctx)
	if err != nil {
		return err
	}
	return s.checkSet(ctx, cfg, householdUserID, nil, s.ownerOrNil(ctx), items)
}

const availabilityPassBudget = 20

func orderChecks(items []Item) {
	sort.SliceStable(items, func(i, j int) bool { return items[i].CheckedAt.Before(items[j].CheckedAt) })
}

func (s *Service) checkSet(ctx context.Context, cfg Settings, userID int64, policyUser, resolveUser *core.User, items []Item) error {
	orderChecks(items)
	if cfg.Notify {
		if err := s.retryAlerts(ctx); err != nil {
			return err
		}
	}
	checked := 0
	for _, it := range items {
		if checked >= availabilityPassBudget || ctx.Err() != nil {
			break
		}
		if it.Title.Type != core.TypeShow && it.Title.Type != core.TypeSeason && !it.CheckedAt.IsZero() &&
			s.o.Now().Sub(it.CheckedAt) < time.Duration(cfg.CheckHours)*time.Hour {
			continue
		}
		if err := s.checkTitle(ctx, cfg, userID, policyUser, resolveUser, it.Title.Key, &checked); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// Take the shared slot for one title at a time so new adds can run between
// titles in a scheduled pass. Reload membership and check state after waiting.
func (s *Service) checkTitle(ctx context.Context, cfg Settings, userID int64, policyUser, resolveUser *core.User, key core.RatingKey, checked *int) error {
	select {
	case s.checkSlot <- struct{}{}:
		defer func() { <-s.checkSlot }()
	case <-ctx.Done():
		return ctx.Err()
	}
	items, err := s.itemsForUser(ctx, userID, policyUser, key, false)
	if err != nil || len(items) == 0 {
		return err
	}
	it := items[0]
	t := it.Title
	if fresh, e := s.o.Catalog.Get(ctx, t.Key); e == nil && fresh != nil {
		t = *fresh
	}
	if !s.allowedForSet(ctx, policyUser, &t) || !t.IsReleased(s.o.Now()) {
		return nil
	}
	resolveTitle := &t
	var episodes []core.Title
	isShow := t.Type == core.TypeShow || t.Type == core.TypeSeason
	if isShow {
		var e error
		resolveTitle, episodes, e = s.releasedEpisodes(ctx, policyUser, &t)
		if e != nil || resolveTitle == nil {
			return nil
		}
	}
	if isShow && !it.AvailableAt.IsZero() {
		due, pending, err := s.dueEpisodes(ctx, cfg, userID, it, episodes)
		if err != nil {
			return err
		}
		if pending {
			for _, ep := range due {
				if *checked >= availabilityPassBudget {
					break
				}
				if err := s.takeAvailabilityCheck(ctx, checked); err != nil {
					return err
				}
				if err := s.newEpisodeForSet(ctx, cfg, userID, resolveUser, &t, &ep); err != nil {
					return err
				}
			}
			return nil
		}
	}
	interval := time.Duration(cfg.CheckHours) * time.Hour
	if !it.CheckedAt.IsZero() && s.o.Now().Sub(it.CheckedAt) < interval {
		return nil
	}
	if err := s.takeAvailabilityCheck(ctx, checked); err != nil {
		return err
	}
	wasAvailable := !it.AvailableAt.IsZero()
	res, e := s.resolve(ctx, cfg, resolveUser, resolveTitle)
	now := s.o.Now().Unix()
	// Transient resolver failures do not establish that a stream is absent.
	if e != nil && !errors.Is(e, core.ErrNotAvailable) {
		if cfg.CheckHours == 0 {
			return e
		}
		return nil
	}
	if errors.Is(e, core.ErrNotAvailable) || res == nil {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		result, err := tx.ExecContext(ctx, `UPDATE watchlist_items SET checked=?,available=0,notified=0,warmed=0 WHERE user_id=? AND item_key=?`, now, userID, t.Key)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM watchlist_title_alerts WHERE user_id=? AND item_key=?`, userID, t.Key); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		if n > 0 && wasAvailable && s.o.OnUnavailable != nil {
			s.o.OnUnavailable(ctx, userID, t, "no playable release")
		}
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE watchlist_items SET checked=?,available=CASE WHEN available=0 THEN ? ELSE available END,title=? WHERE user_id=? AND item_key=?`, now, now, mustTitle(t), userID, t.Key)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return err
	}
	if isShow {
		if err := s.baselineEpisodes(ctx, tx, userID, t.Key, episodes, time.Unix(now, 0)); err != nil {
			return err
		}
	}
	var notified, warmed int
	if err := tx.QueryRowContext(ctx, `SELECT MAX(notified),MAX(warmed) FROM watchlist_items WHERE user_id=? AND item_key=?`, userID, t.Key).Scan(&notified, &warmed); err != nil {
		return err
	}
	alert := titleAlert(userID, t, now)
	recorded := false
	if notified == 0 {
		recorded, err = s.recordAlert(ctx, tx, cfg, alert)
		if err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if !wasAvailable && s.o.OnAvailable != nil {
		s.o.OnAvailable(ctx, userID, t.Key)
	}
	if !s.o.ManagedWarming && cfg.Prewarm && warmed == 0 && s.o.Engine != nil {
		if s.prewarm(ctx, res) == nil {
			_, err := s.db.ExecContext(ctx, `UPDATE watchlist_items SET warmed=1 WHERE user_id=? AND item_key=?`, userID, t.Key)
			if err != nil {
				return err
			}
		}
	}
	if recorded {
		return s.sendAlert(ctx, alert)
	}
	return nil
}

// Share the scheduled pass budget with owner jobs; concurrency stays one.
func (s *Service) takeAvailabilityCheck(ctx context.Context, checked *int) error {
	timer := time.NewTimer(max(time.Until(s.nextCheck), 0))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
	}
	(*checked)++
	s.nextCheck = time.Now().Add(3 * time.Second)
	return nil
}

// resolve asks for a healthy release of title for u. It returns a nil
// Resolution, with a nil error, when nothing playable was found.
func (s *Service) resolve(ctx context.Context, cfg Settings, u *core.User, title *core.Title) (*core.Resolution, error) {
	if s.o.Availability != nil {
		ready, handled, err := s.o.Availability(ctx, title)
		if handled || err != nil {
			if !ready || err != nil {
				return nil, err
			}
			// The managed shelf acquires this title independently.
			return &core.Resolution{Title: title.Key}, nil
		}
	}
	caps := core.ClientCaps{NoDeviceFit: true}
	job, cancel := context.WithTimeout(core.WithIndexerPurpose(ctx, core.IndexerPurposeWarmup), 45*time.Second)
	defer cancel()
	if cfg.Notify || cfg.Prewarm {
		job = core.WithSpeculativeGrabs(job)
	}
	// Reuse saved sources. The speculative grant lets validation try
	// saved NZBs, while the indexer layer refuses new downloads.
	res, err := s.o.Resolver.Resolve(core.WithUnattendedSearch(job), core.ResolveRequest{Title: title, User: u, Client: caps})
	if err != nil {
		return nil, err
	}
	if res == nil || len(res.NZB) == 0 || res.Release.ID == "" {
		return nil, nil
	}
	return res, nil
}

func (s *Service) prewarm(ctx context.Context, res *core.Resolution) error {
	job, cancel := context.WithTimeout(core.WithUnattendedSearch(ctx), time.Minute)
	defer cancel()
	if s.o.Cache != nil {
		origin := "Usenet"
		if res.Release.Protocol == core.ProtocolTorrent {
			origin = "Debrid"
		} else if res.Release.Protocol == core.ProtocolHTTP {
			origin = "HTTP"
		}
		s.o.Cache.RecordProvenance(core.CacheProvenance{ReleaseID: res.Release.ID, RatingKey: res.Title, Title: res.Release.Name, Source: res.Release.Name, Indexer: res.Release.Indexer, Origin: origin, Cause: core.CacheCauseWatchlist})
	}
	return s.o.Engine.Prefetch(job, res.Release.ID, res.NZB, 0, s.o.PrewarmBytes)
}

func mustTitle(t core.Title) string { raw, _ := json.Marshal(t); return string(raw) }

// Run is cancelled by the app; individual viewers are isolated and bounded.
// Run passes over every viewer (watchlist sync and availability check) plus
// the shared household Friends' watchlists set at once and then every
// SyncInterval; with ResumeSchedule the first pass waits out the interval
// since the last recorded pass.
func (s *Service) Run(ctx context.Context) {
	var wg sync.WaitGroup
	if s.o.RSSInterval > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				interval := max(s.o.RSSInterval, time.Minute)
				if !schedule.Wait(ctx, s.o.Now, interval+time.Duration(rand.Int64N(int64(interval/5)))) {
					return
				}
				feedJob, feedCancel := context.WithTimeout(ctx, time.Minute)
				err := s.SyncRSS(feedJob)
				feedCancel()
				if err != nil {
					s.o.Logger.Warn("watchlist rss sync failed", "err", err)
					if !schedule.Wait(ctx, s.o.Now, time.Minute) {
						return
					}

				}
			}
		}()
	}
	defer wg.Wait()

	if !schedule.Wait(ctx, s.o.Now, s.untilDue(ctx)) {
		return
	}

	run := func() {
		cfg, err := s.settings(ctx)
		if err != nil {
			s.o.Logger.Warn("watchlist sync failed", "err", err)
			return
		}
		if !cfg.Enabled {
			// Nothing syncs or checks; only Trakt writes queued earlier
			// are still delivered. The pass is not recorded: there is no
			// schedule to resume.
			s.retryDueTraktWrites(ctx)
			return
		}
		defer s.recordPass(ctx)
		var us []core.User
		if s.o.Users != nil {
			var err error
			us, err = s.o.Users(ctx)
			if err != nil {
				return
			}
		}
		if ctx.Err() != nil {
			return
		}
		feedJob, feedCancel := context.WithTimeout(ctx, 3*time.Minute)
		if err := s.syncRSSUsers(feedJob, us); err != nil {
			s.o.Logger.Warn("watchlist rss sync failed", "err", err)
		}
		feedCancel()
		communityJob, communityCancel := context.WithTimeout(ctx, 15*time.Minute)
		if err := s.syncCommunityFriends(communityJob, us, nil); err != nil {
			s.o.Logger.Warn("watchlist friends sync failed", "err", err)
		}
		communityCancel()
		for i := range us {
			if ctx.Err() != nil {
				return
			}
			job, cancel := context.WithTimeout(ctx, 3*time.Minute)
			if err := s.syncViewer(context.WithValue(job, communityScheduledKey{}, true), &us[i], &SyncResult{}); err != nil {
				s.o.Logger.Warn("watchlist sync failed", "user", us[i].ID, "err", err)
			}
			if err := s.Check(job, &us[i]); err != nil {
				s.o.Logger.Warn("watchlist check failed", "user", us[i].ID, "err", err)
			}
			cancel()
		}
		if ctx.Err() != nil {
			return
		}
		houseJob, houseCancel := context.WithTimeout(ctx, 3*time.Minute)
		if err := s.CheckHousehold(houseJob); err != nil {
			s.o.Logger.Warn("watchlist household check failed", "err", err)
		}
		houseCancel()
	}
	for ctx.Err() == nil {
		run()
		if !schedule.Wait(ctx, s.o.Now, s.o.SyncInterval) {
			return
		}
	}
}

// untilDue is how long Run waits before its first pass.
func (s *Service) untilDue(ctx context.Context) time.Duration {
	if !s.o.ResumeSchedule {
		return 0
	}
	ms, err := s.lastPassMillis(ctx)
	if err != nil || ms <= 0 {
		return 0
	}
	return min(s.o.SyncInterval, max(time.UnixMilli(ms).Add(s.o.SyncInterval).Sub(s.o.Now().Round(0)), 0))
}

func (s *Service) lastPassMillis(ctx context.Context) (int64, error) {
	var ms int64
	err := s.db.QueryRowContext(ctx, `SELECT v FROM watchlist_meta WHERE k='last_pass'`).Scan(&ms)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return ms, err
}

// recordPass notes a finished (or attempted) pass for ResumeSchedule.
func (s *Service) recordPass(ctx context.Context) {
	if ctx.Err() != nil {
		return // interrupted (leadership lost): let the next leader redo it
	}
	if _, err := s.db.ExecContext(store.MaintenanceWrite(ctx), `INSERT INTO watchlist_meta(k,v) VALUES('last_pass',?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`,
		strconv.FormatInt(s.o.Now().UnixMilli(), 10)); err != nil {
		s.o.Logger.Warn("watchlist: record pass failed", "err", err)
	}
}

func (s *Service) ownerOrNil(ctx context.Context) *core.User {
	if s.o.Users == nil {
		return nil
	}
	users, err := s.o.Users(ctx)
	if err != nil {
		return nil
	}
	for i := range users {
		if users[i].IsOwner {
			return &users[i]
		}
	}
	return nil
}

func (s *Service) user(ctx context.Context, id int64) (*core.User, error) {
	if s.o.User != nil {
		return s.o.User(ctx, id)
	}
	if s.o.Users == nil {
		return nil, core.ErrNotFound
	}
	users, err := s.o.Users(ctx)
	if err != nil {
		return nil, err
	}
	for i := range users {
		if users[i].ID == id {
			return &users[i], nil
		}
	}
	return nil, fmt.Errorf("viewer: %w", core.ErrNotFound)
}
