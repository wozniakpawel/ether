// Package tmdb is a TMDB API v3 client with rate limiting, retries,
// request coalescing and an ETag/TTL response cache.
package tmdb

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/flight"
	"github.com/braedonsaunders/ether/internal/httpclient"
	"github.com/braedonsaunders/ether/internal/keypause"
)

// BundledKey is set at build time via
// -ldflags "-X github.com/braedonsaunders/ether/internal/tmdb.BundledKey=...".
// Never commit a real key here.
var BundledKey string

const DefaultBaseURL = "https://api.themoviedb.org/3"
const defaultImageBase = "https://image.tmdb.org/t/p/"

// BaseURLEnv overrides the TMDB API v3 base URL for this process.
const BaseURLEnv = config.TMDBBaseURLEnv

// EffectiveBaseURL returns the validated ETHER_TMDB_BASE_URL override, or
// DefaultBaseURL when unset or invalid.
func EffectiveBaseURL() string {
	return config.EffectiveMetadataBaseURL(BaseURLEnv, DefaultBaseURL)
}

// ErrNoKey is returned when no TMDB key is configured or bundled.
var ErrNoKey = errors.New("tmdb: no API key configured")

// ErrInvalidResponse reports a successful reply whose body is not JSON, or
// is too large to be one title's. It can concern that one request alone.
var ErrInvalidResponse = errors.New("tmdb: invalid or oversized JSON response")

// HTTPError is a non-2xx TMDB response.
type HTTPError struct {
	StatusCode int
	// TMDBCode is the API's status_code, distinct from the HTTP status.
	TMDBCode  int
	StatusMsg string
	Body      string
	keyWait   bool // work deferred by a key pause, including the 429 that started it
}

// IsInvalidPage identifies TMDB error 22. Some proxies return the message
// without the numeric code. Never treat an unrelated HTTP 400 as end of data.
func IsInvalidPage(err error) bool {
	var e *HTTPError
	if !errors.As(err, &e) || e.StatusCode != http.StatusBadRequest {
		return false
	}
	return e.TMDBCode == 22 || (e.TMDBCode == 0 && strings.HasPrefix(e.StatusMsg, "Invalid page: Pages start at 1 and max at "))
}

func (e *HTTPError) Error() string {
	if e.StatusMsg != "" {
		return fmt.Sprintf("tmdb: HTTP %d: %s", e.StatusCode, e.StatusMsg)
	}
	return fmt.Sprintf("tmdb: HTTP %d: %s", e.StatusCode, e.Body)
}
func (e *HTTPError) Is(target error) bool {
	return target == core.ErrNotFound && e.StatusCode == http.StatusNotFound ||
		target == ErrUnavailable && e.keyWait
}

// IsBearerKey reports whether key looks like a v4 read-access token (JWT)
// rather than a 32-char v3 api_key.
func IsBearerKey(key string) bool {
	key = strings.TrimSpace(key)
	return strings.Count(key, ".") >= 2 || len(key) > 64
}

// APIKeyEnv supplies the TMDB key for this process, so container and service
// deployments can keep it out of config.json. When set it takes precedence
// over the key saved in Catalog settings; it is never written to config.json,
// and "Use TMDB" switched off still disables it.
const APIKeyEnv = "ETHER_TMDB_API_KEY"

const DefaultAPIKeyEnv = "ETHER_TMDB_DEFAULT_API_KEY"

func EnvDefaultKey() string { return config.EnvMetadataDefaultKey(DefaultAPIKeyEnv) }

// Where the effective TMDB key comes from, as the console reports it.
const (
	KeySourceEnvironment = "environment"
	KeySourceOwner       = "owner"
	KeySourceBuiltIn     = "built-in"
	KeySourceNone        = "none"
)

// EnvKey returns the trimmed ETHER_TMDB_API_KEY value, or "".
func EnvKey() string { return strings.TrimSpace(os.Getenv(APIKeyEnv)) }

// KeySource reports which key ResolveKey uses while TMDB is enabled.
func KeySource(cfg config.Catalog) string {
	switch {
	case EnvKey() != "":
		return KeySourceEnvironment
	case strings.TrimSpace(cfg.TMDBKey) != "":
		return KeySourceOwner
	case EnvDefaultKey() != "" || strings.TrimSpace(BundledKey) != "":
		return KeySourceBuiltIn
	}
	return KeySourceNone
}

// ResolveKey picks the environment key, the owner key, the environment default or the bundled key,
// in that order, when TMDB is enabled.
func ResolveKey(cfg config.Catalog) string {
	key, _ := ResolveCredential(cfg)
	return key
}

// ResolveCredential also reports whether the selected key belongs to the operator.
func ResolveCredential(cfg config.Catalog) (key string, operator bool) {
	if cfg.TMDBDisabled {
		return "", false
	}
	if key := EnvKey(); key != "" {
		return key, true
	}
	if key := strings.TrimSpace(cfg.TMDBKey); key != "" {
		return key, false
	}
	if key := EnvDefaultKey(); key != "" {
		return key, true
	}
	key = strings.TrimSpace(BundledKey)
	return key, key != ""
}

type options struct {
	baseURL    string
	httpClient *http.Client
	ratePerSec float64
	burst      int
	cacheTTL   time.Duration
	maxRetries int
	userAgent  string
	// Response cache bounds; zero means the package defaults.
	cacheMaxEntries   int
	cacheMaxBytes     int64
	cacheDir          string
	diskCacheSlots    int
	diskCacheMaxEntry int
}

// Option customises a Client.
type Option func(*options)

func WithBaseURL(u string) Option { return func(o *options) { o.baseURL = strings.TrimRight(u, "/") } }

func WithMaxRetries(n int) Option { return func(o *options) { o.maxRetries = n } }

// WithCacheDir enables persistent on-disk caching of TMDB JSON responses and
// ETags in dir. An empty dir disables disk caching.
func WithCacheDir(dir string) Option { return func(o *options) { o.cacheDir = dir } }

// Client is a TMDB API client. Safe for concurrent use.
type Client struct {
	pauses   *keypause.Pauses
	key      string
	bearer   bool
	operator bool
	language string
	region   string
	log      *slog.Logger
	opts     options

	lim          *rateLimiter
	brk, keepBrk breaker

	mu          sync.Mutex
	cache       *respCache
	disk        *diskCache
	flights     flight.Group[string, []byte]
	wireFlights flight.Group[string, wireResponse]
	generation  uint64
	cacheEpoch  uint64 // advances when an authoritative fetch updates the cache

	cfgMu sync.RWMutex
	img   *Configuration
}

type cacheEntry struct {
	body    []byte
	etag    string
	expires time.Time
	miss    error
}

// New creates a client with an explicit key (v3 api_key or v4 bearer).
func New(key string, log *slog.Logger, opts ...Option) *Client {
	return newClient(key, "en-US", "US", log, opts...)
}

// TestKey always checks the service, even if configuration is cached.
// Share pauses for the active key so a passed test resumes title lookups.
func (c *Client) TestKey(ctx context.Context, key string) error {
	probe := New(key, c.log, WithBaseURL(c.opts.baseURL))
	defer probe.Close()
	probe.opts.httpClient = c.opts.httpClient
	if probe.key == c.settings().key {
		probe.pauses = c.pauses
	}
	_, err := probe.Configuration(keypause.Testing(ctx))
	return err
}

// NewFromConfig creates a client from catalogue config, falling back to BundledKey.
func NewFromConfig(cfg config.Catalog, log *slog.Logger, opts ...Option) *Client {
	lang, region := cfg.Language, cfg.Region
	if lang == "" {
		lang = "en-US"
	}
	if region == "" {
		region = "US"
	}
	key, operator := ResolveCredential(cfg)
	c := newClient(key, lang, region, log, opts...)
	c.operator = operator
	return c
}

func newClient(key, lang, region string, log *slog.Logger, opts ...Option) *Client {
	o := options{baseURL: EffectiveBaseURL(), httpClient: egress.Client(egress.CapMetadata, 30*time.Second),
		ratePerSec: 40, burst: 40, cacheTTL: 10 * time.Minute, maxRetries: 3, userAgent: httpclient.UserAgent()}
	for _, fn := range opts {
		fn(&o)
	}
	if log == nil {
		log = slog.Default()
	}
	key = strings.TrimSpace(key)
	return &Client{pauses: new(keypause.Pauses), key: key, bearer: IsBearerKey(key), language: lang, region: region, log: log,
		opts: o, lim: newRateLimiter(o.ratePerSec, o.burst),
		cache: newRespCache(o.cacheMaxEntries, o.cacheMaxBytes),
		disk:  newDiskCache(o.cacheDir, o.diskCacheSlots, o.diskCacheMaxEntry)}
}

// MinClusterRate is the floor, in requests per second, of a node's TMDB
// rate when a cluster divides the per-key budget (SetRateShare).
const MinClusterRate = 5

// SetRateShare divides the configured request rate and burst by nodes, the
// number of live cluster nodes sharing the API key, with a floor of
// MinClusterRate requests per second (and burst) so a node of a large
// cluster still makes progress; nodes ≤ 1 restores the configured rate.
// TMDB's limit is per key (or per IP), so N nodes at the full rate would
// together exceed it.
func (c *Client) SetRateShare(nodes int) {
	rate, burst := c.opts.ratePerSec, c.opts.burst
	if nodes > 1 {
		floor := min(float64(MinClusterRate), rate)
		rate = max(rate/float64(nodes), floor)
		burst = max(burst/nodes, min(MinClusterRate, burst), 1)
	}
	c.lim.setRate(rate, burst)
}

// RateLimit reports the current request rate (per second) and burst.
func (c *Client) RateLimit() (perSec float64, burst int) { return c.lim.current() }

// HasKey reports whether a key is available.
func (c *Client) HasKey() bool { return c.settings().key != "" }

// Language returns the configured TMDB language.
func (c *Client) Language() string { return c.settings().language }

// Region returns the configured region.
func (c *Client) Region() string { return c.settings().region }

// clientSettings is one immutable request snapshot, including its cache generation.
type clientSettings struct {
	key, language, region string
	bearer, operator      bool
	generation            uint64
}

func (c *Client) settings() clientSettings {
	c.mu.Lock()
	defer c.mu.Unlock()
	return clientSettings{c.key, c.language, c.region, c.bearer, c.operator, c.generation}
}

// UpdateConfig changes credentials and locale without replacing the client held
// by catalogue workers. Existing requests finish with their original snapshot;
// they cannot populate the new configuration's cache.
func (c *Client) UpdateConfig(cfg config.Catalog) {
	key, operator := ResolveCredential(cfg)
	lang, region := cfg.Language, cfg.Region
	if lang == "" {
		lang = "en-US"
	}
	if region == "" {
		region = "US"
	}
	c.mu.Lock()
	if c.key == key && c.operator == operator && c.language == lang && c.region == region {
		c.mu.Unlock()
		return
	}
	c.key, c.bearer, c.language, c.region = key, IsBearerKey(key), lang, region
	c.operator = operator
	c.generation++
	c.cache = newRespCache(c.opts.cacheMaxEntries, c.opts.cacheMaxBytes)
	generation := c.generation
	c.mu.Unlock()
	if debuggate.Enabled(context.Background(), c.log) {
		c.log.Debug("tmdb: config updated", "has_key", key != "", "generation", generation)
	}
}
