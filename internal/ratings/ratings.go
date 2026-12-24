// Package ratings caches licensed, owner-keyed rating data. Values preserve
// their source scale; Plex's main rating fields alone use the 0–10 scale.
package ratings

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/flight"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ratings"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

const Redacted = "[configured]"

func init() {
	store.Register("ratings", 2, "")
	store.RegisterDialect("ratings", 2, store.Postgres, store.PostgresCacheInvalidationSQL("ratings_settings", "invalidate:ratings-settings"))
	store.Register("ratings", 1, `CREATE TABLE ratings_settings(id INTEGER PRIMARY KEY CHECK(id=1),value TEXT NOT NULL);CREATE TABLE ratings_cache(item_key INTEGER NOT NULL,provider TEXT NOT NULL,value TEXT NOT NULL,updated INTEGER NOT NULL,PRIMARY KEY(item_key,provider));`)
}

type Settings struct {
	Enabled        bool   `json:"enabled"`
	Provider       string `json:"provider"`
	APIKey         string `json:"apiKey"`
	BackupProvider string `json:"backupProvider"`
	BackupAPIKey   string `json:"backupApiKey"`
	Critic         string `json:"critic"`
	Audience       string `json:"audience"`
	Missing        string `json:"missing"`
	CacheHours     int    `json:"cacheHours"`
}
type Badge = ratings.Badge

type Options struct {
	Client         *http.Client
	OMDbBaseURL    string
	MDBListBaseURL string
	Now            func() time.Time
	// Sealer protects the stored API key, bound to its provider; nil
	// stores it as given.
	Sealer config.FieldSealer
	// Certification receives the US certification (IMDb's, e.g. "TV-G")
	// a provider reports with a fresh fetch, so the catalogue can rate
	// titles TMDB leaves unrated. Nil ignores it.
	Certification func(ctx context.Context, key core.RatingKey, label, provider string) error
	// PosterSources is consulted only during a provider refresh.
	PosterSources func(context.Context) []string
	// Unrated lists catalogue titles without a rating, by key after the
	// given one; Run looks a few of them up each cycle (Backfill). Nil
	// disables the backfill.
	Unrated func(ctx context.Context, after core.RatingKey, limit int) ([]core.Title, error)
	Log     *slog.Logger
}

type Service struct {
	settingsCache *clusterbus.Snapshot[Settings]
	db            *sql.DB
	o             Options

	flights flight.Group[refreshKey, lookupResult]
	// Publication serializes cache and catalogue writes with settings saves.
	// Queue admission uses only qmu and never waits on database or network I/O.
	publication sync.Mutex
	qmu         sync.Mutex
	generation  uint64
	active      map[core.RatingKey]*refreshState
	cooldown    map[string]*ProviderError
	queue       chan core.Title
	queued      map[core.RatingKey]core.Title
	retryAt     map[core.RatingKey]queueRetry

	backfillMu    sync.Mutex
	backfillAfter core.RatingKey
}

func New(db *sql.DB, o Options) *Service {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.Client == nil {
		o.Client = egress.Client(egress.CapMetadata, 15*time.Second)
		o.Client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	if o.OMDbBaseURL == "" {
		o.OMDbBaseURL = "https://www.omdbapi.com/"
	}
	if o.MDBListBaseURL == "" {
		o.MDBListBaseURL = config.EffectiveMetadataBaseURL(config.MDBListBaseURLEnv, "https://api.mdblist.com")
	}
	return &Service{
		db: db, o: o, queue: make(chan core.Title, 128),
		queued: make(map[core.RatingKey]core.Title), retryAt: make(map[core.RatingKey]queueRetry),
		active: make(map[core.RatingKey]*refreshState), cooldown: make(map[string]*ProviderError),
	}
}

// CacheSettings enables process-wide settings reads for the running service.
func (s *Service) CacheSettings(bus clusterbus.Bus) func() {
	var ttl time.Duration
	if store.DialectOf(s.db) == store.Postgres {
		ttl = 5 * time.Second
	}
	s.settingsCache = clusterbus.NewSnapshot[Settings](bus, "ratings-settings", ttl)
	return s.settingsCache.Close
}

func (s *Service) settings(ctx context.Context) (Settings, error) {
	if snap, ok := ctx.Value(settingsSnapshotKey{s}).(settingsSnapshot); ok {
		return snap.value, snap.err
	}
	if s.settingsCache == nil {
		return readSettings(ctx, s.db, s.o.Sealer)
	}
	return s.settingsCache.Read(ctx, func() (Settings, error) {
		row, err := loadSettings(ctx, s.db)
		return decodeSettings(row, err, s.o.Sealer)
	})
}

func loadSettings(ctx context.Context, db *sql.DB) (storedSettings, error) {
	var raw string
	err := db.QueryRowContext(ctx, `SELECT value FROM ratings_settings WHERE id=1`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return storedSettings{}, nil
	}
	return storedSettings{raw: raw, ok: err == nil}, err
}

func readSettings(ctx context.Context, db *sql.DB, sealer config.FieldSealer) (Settings, error) {
	row, err := reqmemo.Do(ctx, fmt.Sprintf("ratings:settings:%p", db), func() (storedSettings, error) {
		return loadSettings(ctx, db)
	})
	return decodeSettings(row, err, sealer)
}

func decodeSettings(row storedSettings, e error, sealer config.FieldSealer) (Settings, error) {
	v := Settings{Provider: "omdb", Critic: "tomatoes", Audience: "imdb", Missing: "tmdb", CacheHours: 168}
	if e != nil {
		return v, e
	}
	if !row.ok {
		return v, nil
	}
	raw := row.raw
	if e = json.Unmarshal([]byte(raw), &v); e != nil {
		return v, e
	}
	if v.Missing == "" {
		v.Missing = "tmdb"
	}
	if v.APIKey, _, e = config.OpenWith(sealer, v.APIKey, apiKeyContext(v.Provider)...); e != nil {
		return v, fmt.Errorf("ratings: stored API key: %w", e)
	}
	if v.BackupAPIKey, _, e = config.OpenWith(sealer, v.BackupAPIKey, backupKeyContext(v.BackupProvider)...); e != nil {
		return v, fmt.Errorf("ratings: stored backup API key: %w", e)
	}
	return v, nil
}

// storedSettings is the settings row as stored; ok is false when there is none.
type storedSettings struct {
	raw string
	ok  bool
}

// apiKeyContext binds the stored key to the provider it is sent to.
func apiKeyContext(provider string) []string {
	return []string{"ratings_settings", "apiKey", "1", provider}
}

func backupKeyContext(provider string) []string {
	return []string{"ratings_settings", "backupApiKey", "1", provider}
}

// encodeSettings is the stored form of v, with the API key sealed.
func (s *Service) encodeSettings(v Settings) (string, error) {
	sealed, err := config.SealWith(s.o.Sealer, v.APIKey, apiKeyContext(v.Provider)...)
	if err != nil {
		return "", fmt.Errorf("ratings: seal API key: %w", err)
	}
	v.APIKey = sealed
	v.BackupAPIKey, err = config.SealWith(s.o.Sealer, v.BackupAPIKey, backupKeyContext(v.BackupProvider)...)
	if err != nil {
		return "", fmt.Errorf("ratings: seal backup API key: %w", err)
	}
	raw, err := json.Marshal(v)
	return string(raw), err
}

// MigrateSecrets seals an API key stored in plaintext; it returns 1 when
// it rewrote the settings. The row is replaced only if unchanged since
// read, and a key that does not open is left untouched.
func (s *Service) MigrateSecrets(ctx context.Context) (int, error) {
	if s.db == nil || s.o.Sealer == nil {
		return 0, nil
	}
	var raw string
	e := s.db.QueryRowContext(ctx, `SELECT value FROM ratings_settings WHERE id=1`).Scan(&raw)
	if errors.Is(e, sql.ErrNoRows) {
		return 0, nil
	}
	if e != nil {
		return 0, e
	}
	var v Settings
	if e = json.Unmarshal([]byte(raw), &v); e != nil {
		return 0, e
	}
	plain, legacy, e := config.OpenWith(s.o.Sealer, v.APIKey, apiKeyContext(v.Provider)...)
	if e != nil {
		return 0, fmt.Errorf("ratings: stored API key left unchanged: %w", e)
	}
	if !legacy {
		return 0, nil
	}
	v.APIKey = plain
	v.BackupAPIKey, _, e = config.OpenWith(s.o.Sealer, v.BackupAPIKey, backupKeyContext(v.BackupProvider)...)
	if e != nil {
		return 0, fmt.Errorf("ratings: stored backup API key left unchanged: %w", e)
	}
	next, e := s.encodeSettings(v)
	if e != nil || next == raw {
		return 0, e
	}
	res, e := s.db.ExecContext(ctx, `UPDATE ratings_settings SET value=? WHERE id=1 AND value=?`, next, raw)
	if e != nil {
		return 0, e
	}
	n, _ := res.RowsAffected()
	if n > 0 && s.settingsCache != nil {
		s.settingsCache.Changed()
	}
	return int(n), nil
}
func (s *Service) Settings(ctx context.Context) (Settings, error) {
	v, e := s.settings(ctx)
	if v.APIKey != "" {
		v.APIKey = Redacted
	}
	if v.BackupAPIKey != "" {
		v.BackupAPIKey = Redacted
	}
	return v, e
}

// MDBListAPIKey returns the configured MDBList credential for server-side list reads.
func MDBListAPIKey(ctx context.Context, db *sql.DB, sealer config.FieldSealer) string {
	cfg, err := readSettings(ctx, db, sealer)
	if err != nil {
		return ""
	}
	if cfg.Provider == "mdblist" {
		return cfg.APIKey
	}
	if cfg.BackupProvider == "mdblist" {
		return cfg.BackupAPIKey
	}
	return ""
}

func (s *Service) SaveSettings(ctx context.Context, v Settings) error {
	if v.Provider != "omdb" && v.Provider != "mdblist" {
		return errors.New("provider must be omdb or mdblist")
	}
	if v.CacheHours < 1 || v.CacheHours > 2160 {
		return errors.New("cache interval must be 1–2160 hours")
	}
	if v.Missing != "" && v.Missing != "none" && v.Missing != "tmdb" {
		return errors.New("invalid missing rating behavior")
	}
	if v.BackupProvider != "" && v.BackupProvider != "omdb" && v.BackupProvider != "mdblist" {
		return errors.New("invalid backup provider")
	}
	if v.BackupProvider != "" && v.BackupProvider == v.Provider {
		return errors.New("backup provider must differ from primary")
	}
	if v.APIKey == Redacted || v.BackupAPIKey == Redacted {
		// Open one snapshot in its original slot/provider contexts. Masked
		// keys refer to providers, even when they move to the other slot.
		old, err := s.settings(ctx)
		if err != nil {
			return err
		}
		keyFor := func(provider string) string {
			switch provider {
			case old.Provider:
				return old.APIKey
			case old.BackupProvider:
				return old.BackupAPIKey
			default:
				return ""
			}
		}
		if v.APIKey == Redacted {
			v.APIKey = keyFor(v.Provider)
			if v.APIKey == "" && v.Provider != old.Provider {
				return errors.New("enter the API key for the new ratings provider")
			}
		}
		if v.BackupAPIKey == Redacted {
			v.BackupAPIKey = keyFor(v.BackupProvider)
			if v.BackupProvider != "" && v.BackupAPIKey == "" {
				return errors.New("enter the API key for the new backup provider")
			}
		}
	}
	if v.BackupProvider != "" && strings.TrimSpace(v.BackupAPIKey) == "" {
		return errors.New("backup provider requires an API key")
	}
	for _, src := range []string{v.Critic, v.Audience} {
		if src != "" && src != "none" && src != "imdb" && src != "tomatoes" && src != "popcorn" {
			return errors.New("Plex rating slots support imdb, tomatoes or popcorn; other ratings are poster badges")
		}
	}
	if v.Enabled && strings.TrimSpace(v.APIKey) == "" {
		return errors.New("an owner API key is required")
	}
	raw, e := s.encodeSettings(v)
	if e != nil {
		return e
	}
	s.publication.Lock()
	defer s.publication.Unlock()
	_, e = s.db.ExecContext(ctx, `INSERT INTO ratings_settings(id,value) VALUES(1,?) ON CONFLICT(id) DO UPDATE SET value=excluded.value`, raw)
	if e == nil {
		s.qmu.Lock()
		s.generation++
		clear(s.cooldown)
		clear(s.retryAt)
		s.qmu.Unlock()
		reqmemo.Forget(ctx, fmt.Sprintf("ratings:settings:%p", s.db))
		if s.settingsCache != nil {
			s.settingsCache.Changed()
		}
	}
	return e
}

func cacheProvider(cfg Settings) string {
	if cfg.BackupProvider == "" {
		return cfg.Provider
	}
	return cfg.Provider + "+" + cfg.BackupProvider + ":" + cfg.Critic + ":" + cfg.Audience
}

// Cached never performs network I/O; safe for metadata and hub rendering.
func (s *Service) Cached(ctx context.Context, t *core.Title) ([]Badge, error) {
	cfg, e := s.settings(ctx)
	if e != nil || !cfg.Enabled || t == nil {
		return nil, e
	}
	if snap, ok := ctx.Value(pageSnapshotKey{s}).(pageSnapshot); ok && snap.provider == cacheProvider(cfg) {
		if row, checked := snap.rows[t.Key]; checked {
			if row.servable(cfg, sourceOf(t), s.o.Now()) {
				return append([]Badge{}, row.entry.Badges...), nil
			}
			return nil, nil
		}
	}
	row, err := s.readCache(ctx, t.Key, cacheProvider(cfg))
	if err != nil || !row.servable(cfg, sourceOf(t), s.o.Now()) {
		return nil, err
	}
	return row.entry.Badges, nil
}

// CachedMany is Cached for a page. Missing and expired titles are omitted.
// The provider being disabled returns an empty map and a nil error.
func (s *Service) CachedMany(ctx context.Context, titles []core.Title) (map[core.RatingKey][]Badge, error) {
	out := map[core.RatingKey][]Badge{}
	if s == nil || s.db == nil {
		return out, nil
	}
	cfg, err := s.settings(ctx)
	if err != nil || !cfg.Enabled {
		return out, err
	}
	keys := make([]core.RatingKey, 0, len(titles))
	seen := map[core.RatingKey]sourceFingerprint{}
	for _, title := range titles {
		if title.Key == 0 {
			continue
		}
		if _, exists := seen[title.Key]; !exists {
			keys = append(keys, title.Key)
		}
		seen[title.Key] = sourceOf(&title)
	}
	rows, err := s.readCachePage(ctx, keys, cacheProvider(cfg))
	if err != nil {
		return nil, err
	}
	now := s.o.Now()
	for key, row := range rows {
		if row.servable(cfg, seen[key], now) {
			out[key] = row.entry.Badges
		}
	}
	return out, nil
}

func (s *Service) readCachePage(ctx context.Context, keys []core.RatingKey, provider string) (map[core.RatingKey]cacheRow, error) {
	out := make(map[core.RatingKey]cacheRow, len(keys))
	if s.db == nil || len(keys) == 0 {
		return out, nil
	}
	source, arg := store.IntegerKeyRows(store.DialectOf(s.db), keys)
	rows, err := store.QueryRead(ctx, store.CatalogueReader(ctx, s.db),
		`SELECT item_key,value,updated FROM ratings_cache WHERE provider=? AND item_key IN (`+source+`)`, provider, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		var updated int64
		var raw string
		if err := rows.Scan(&key, &raw, &updated); err != nil {
			return nil, err
		}
		out[key] = decodeCache(raw, updated)
	}
	return out, rows.Err()
}

// parseOMDb returns the badges and OMDb's "Rated" (IMDb's US certificate;
// "N/A" when it has none).
func parseOMDb(data []byte) ([]Badge, string, error) {
	var response struct {
		Response string
		Error    string
		Rated    string
		Ratings  []struct {
			Source string
			Value  string
		}
	}
	if json.Unmarshal(data, &response) != nil {
		return nil, "", errors.New("invalid OMDb response")
	}
	if response.Response == "False" {
		// A title OMDb does not have is a definite answer (no ratings),
		// cached like one; key and quota errors pause lookups.
		msg := strings.ToLower(response.Error)
		if strings.Contains(msg, "not found") || strings.Contains(msg, "incorrect imdb id") {
			return []Badge{}, "", nil
		}
		if code := providerMessage("omdb", msg); code != "" {
			return nil, "", &ProviderError{Provider: "omdb", Code: code}
		}
		return nil, "", errors.New("OMDb lookup failed")
	}
	if response.Response != "True" || response.Error != "" {
		return nil, "", errors.New("invalid OMDb response")
	}
	var out []Badge
	for _, r := range response.Ratings {
		source := ""
		scale := 100.
		switch r.Source {
		case "Internet Movie Database":
			source = "imdb"
			scale = 10
		case "Rotten Tomatoes":
			source = "tomatoes"
		case "Metacritic":
			source = "metacritic"
		default:
			continue
		}
		str := strings.TrimSuffix(strings.SplitN(r.Value, "/", 2)[0], "%")
		value, e := strconv.ParseFloat(str, 64)
		if e == nil && valid(value, scale) {
			out = append(out, Badge{Source: source, Value: value, Scale: scale})
		}
	}
	return out, response.Rated, nil
}
func valid(v, scale float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 && v <= scale }

// parseMDBList returns the badges and MDBList's US certification.
func parseMDBList(data []byte) ([]Badge, string, error) {
	var response struct {
		Error         json.RawMessage   `json:"error"`
		Certification string            `json:"certification"`
		Keywords      []json.RawMessage `json:"keywords"`
		Ratings       []struct {
			Source string          `json:"source"`
			Value  json.RawMessage `json:"value"`
			Votes  int64           `json:"votes"`
		}
	}
	if json.Unmarshal(data, &response) != nil || (len(response.Error) > 0 && string(response.Error) != "null") {
		return nil, "", errors.New("invalid MDBList response")
	}
	certifiedFresh := false
	for _, raw := range response.Keywords {
		var name string
		if json.Unmarshal(raw, &name) != nil {
			var keyword struct {
				Name string `json:"name"`
			}
			if json.Unmarshal(raw, &keyword) == nil {
				name = keyword.Name
			}
		}
		name = strings.ToLower(strings.TrimSpace(name))
		if name == "certified-fresh" || strings.HasSuffix(name, ".certified-fresh") {
			certifiedFresh = true
			break
		}
	}
	var out []Badge
	for _, r := range response.Ratings {
		source := ratings.CanonicalSource(r.Source)
		desc, ok := scoreSources[source]
		if !ok {
			continue
		}
		scale := desc.scale
		value, e := strconv.ParseFloat(strings.Trim(string(r.Value), "\""), 64)
		if e == nil && valid(value, scale) {
			badge := Badge{Source: r.Source, Value: value, Scale: scale, Votes: r.Votes}
			if source == "tomatoes" && certifiedFresh {
				badge.State = "certified"
			}
			out = append(out, badge)
		}
	}
	return CanonicalBadges(out), response.Certification, nil
}

type providerReply struct {
	badges        []Badge
	certification string
	dailyPause    *ProviderError
}

func (s *Service) fetchProvider(ctx context.Context, t *core.Title, provider, apiKey string) (providerReply, error) {
	base := s.o.OMDbBaseURL
	if provider == "mdblist" {
		if t.IDs.TMDB <= 0 {
			return providerReply{}, nil
		}
		typ := "movie"
		if t.Type == core.TypeShow {
			typ = "show"
		} else if t.Type != core.TypeMovie {
			return providerReply{}, nil
		}
		base = strings.TrimRight(s.o.MDBListBaseURL, "/") + "/tmdb/" + typ + "/" + strconv.FormatInt(t.IDs.TMDB, 10) + "/"
	} else if t.IDs.IMDB == "" {
		return providerReply{}, nil
	}
	u, e := url.Parse(base)
	if e != nil {
		return providerReply{}, errors.New("rating provider URL invalid")
	}
	q := u.Query()
	q.Set("apikey", apiKey)
	if provider == "omdb" {
		q.Set("i", t.IDs.IMDB)
	} else {
		// Certified Fresh is provider metadata, not a score threshold. MDBList
		// includes it in the optional keyword payload.
		q.Set("append_to_response", "keyword")
	}
	u.RawQuery = q.Encode()
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if e != nil {
		return providerReply{}, errors.New("rating request invalid")
	}
	resp, e := s.o.Client.Do(req)
	if e != nil {
		if ctx.Err() != nil {
			return providerReply{}, ctx.Err()
		}
		return providerReply{}, connectionFailed(provider, e)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 500 {
		return providerReply{}, unusableReply(provider, fmt.Sprintf("HTTP %d", resp.StatusCode))
	}
	data, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if readErr != nil && resp.StatusCode != http.StatusTooManyRequests {
		return providerReply{}, connectionFailed(provider, readErr)
	}
	now := s.o.Now()
	if err := providerResponseError(provider, resp, data, now); err != nil {
		return providerReply{}, err
	}
	var reply providerReply
	if provider == "mdblist" && resp.Header.Get("X-RateLimit-Remaining") == "0" {
		reply.dailyPause = &ProviderError{Provider: provider, Code: ProviderDailyLimit, RetryAt: dailyLimitRetryAt(resp.Header, now)}
	}
	if resp.StatusCode == http.StatusNotFound && provider == "mdblist" {
		reply.badges = []Badge{}
		return reply, nil
	}
	if resp.StatusCode != http.StatusOK {
		return providerReply{}, unusableReply(provider, fmt.Sprintf("HTTP %d", resp.StatusCode))
	}
	if provider == "omdb" {
		reply.badges, reply.certification, e = parseOMDb(data)
	} else {
		reply.badges, reply.certification, e = parseMDBList(data)
	}
	if e != nil {
		return providerReply{}, unusableReply(provider, e.Error())
	}
	return reply, nil
}
