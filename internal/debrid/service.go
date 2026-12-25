package debrid

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/lane"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/retryafter"
	"github.com/braedonsaunders/ether/internal/safefetch"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

func init() {
	// Portable SQL (no INSERT OR REPLACE; 0/1 booleans).
	store.Register("debrid", 1, `
CREATE TABLE debrid_payloads (
  release_key TEXT PRIMARY KEY,
  payload     TEXT NOT NULL,
  updated_at  INTEGER NOT NULL
);
CREATE TABLE debrid_torrents (
  provider_id TEXT NOT NULL,
  info_hash   TEXT NOT NULL,
  torrent_id  TEXT NOT NULL DEFAULT '',
  cached      INTEGER NOT NULL DEFAULT 0,
  checked_at  INTEGER NOT NULL,
  PRIMARY KEY (provider_id, info_hash)
);`)
}

const (
	defaultPayloadTTL  = 7 * 24 * time.Hour
	defaultCachedTTL   = 12 * time.Hour
	defaultUncachedTTL = 30 * time.Minute
	providerOpTimeout  = core.DebridProviderTimeout
	providerParallel   = 4
	authBackoff        = 15 * time.Minute
	maxBackoff         = 5 * time.Minute
	// linkMargin is how long before expiry a link counts as stale, less for
	// a short link (shortLinkRefresh).
	linkMargin = 2 * time.Minute
	// linkUseBudget bounds the time from admitting a request to the server
	// reading its URL: the media dial and TLS limits.
	linkUseBudget = mediaDialTimeout + mediaTLSTimeout
)

// Options configure a Service.
type Options struct {
	RefreshAddonStream    func(context.Context, core.AddonStreamRef) (core.Release, error)
	AcquireStreamProvider func(context.Context, string) (func(), error)
	OpenPlacedProvider    func(*http.Request, string) (*http.Response, bool, error)
	DB                    *sql.DB // nil keeps state in memory
	Logger                *slog.Logger
	Now                   func() time.Time
	// Provider options (tests point them at httptest servers).
	ProviderOptions ProviderOptions
	// NewProvider overrides provider construction (tests).
	NewProvider func(config.DebridProvider, ProviderOptions) (Provider, error)
	PayloadTTL  time.Duration // stored payload reuse, 0 = 7 days
	CachedTTL   time.Duration // known-cached memory, 0 = 12h
	UncachedTTL time.Duration // known-uncached memory, 0 = 30m
	// DirectGuard guards direct HTTP stream requests (tests map fake public
	// hosts onto local servers); nil uses a zero safefetch.Guard.
	DirectGuard   *safefetch.Guard
	IsIndexerHost func(host, port string) bool
	// OnChange is notified when provider configuration or breaker state changes.
	OnChange func()
	// Events receives non-blocking provider.* domain events when set.
	Events *events.Bus
	// InstallID names this installation on the add claims it writes
	// (LoadInstallID); "" writes claims that name none.
	InstallID string
	// KeepProtected is Keep's protection of the items it holds, asked
	// before any automatic delete leaves (SetKeepProtected); given here it
	// also covers the cleanup that runs at start.
	KeepProtected KeepProtected
	// KeepRemovalNotifyTx publishes a removal wake with its intent's commit.
	KeepRemovalNotifyTx func(context.Context, *sql.Tx) error
	// ProviderLinkKey authenticates provider-issued URLs across payload storage.
	ProviderLinkKey []byte
}

// Service holds the configured debrid providers and applies priority,
// backoff, bounded concurrency and caching to every provider call.
type Service struct {
	vault          vault.Store
	analysisTotals analysisCounters
	analysisMu     sync.Mutex
	analysis       map[string]*analysisAccount
	opts           Options
	log            *slog.Logger
	db             *sql.DB
	now            func() time.Time

	mu      sync.RWMutex
	cfg     config.Debrid
	entries []*entry          // configured providers in priority order
	plugins map[string]*entry // native plugin providers, not serialized into config

	// hinter holds the plugins answering which torrents a provider holds
	// (cache_hints.go); read without s.mu, before the hint deadline starts.
	hinter atomic.Pointer[CacheHinter]
	// hintJobs runs the search-time asks in the background.
	hintJobs      hintRunner
	verdictWriter verdictWriter
	// hintsReadHook, when set by a test, runs once the hint ask's account
	// reads are done.
	hintsReadHook func()
	// claims writes the add claims (claims.go); nil without a database.
	claims *claimWriter
	// claimsStart is when this run started, for the stale-row sweep.
	claimsStart       time.Time
	claimCleanupReady atomic.Bool
	// keepAdds switches Keep adds per provider class (keep_admission.go).
	keepAdds keepSwitch
	// keepBeforeSend, when set by a test, runs at the last check before a
	// Keep add request leaves.
	keepBeforeSend func()
	// keepMemory is Keep's own refusal state without a database.
	keepMemory keepMemory
	// cleanups tracks startup and deferred removals and resumed Keep
	// selections. Close cancels and joins them before draining claims.
	cleanups   sync.WaitGroup
	lifeMu     sync.Mutex
	life       context.Context
	lifeEnd    context.CancelFunc
	lifeClosed bool

	cdnEdges knownCDNEdges

	knownMu sync.Mutex
	known   map[string]knownState // providerID|hash

	playTrialsMu  sync.Mutex
	playTrials    map[leaseKey]*playTrial
	removedTrials *lru.Cache[leaseKey, struct{}]
	// pendingRemovals are deletes not sent yet, one entry per item while
	// any of them is pending; a take-up meanwhile marks it, and no delete
	// of the item is sent.
	pendingRemovals map[removalKey]*pendingRemoval
	// keepProtected is Keep's protection (SetKeepProtected), nil without.
	keepProtected   atomic.Pointer[KeepProtected]
	keepRemovalWake atomic.Pointer[func()]

	payloadMetaMu sync.RWMutex
	payloadMeta   map[string]CachedFileMeta // payloadKey or bt:<hash> -> already-fetched file metadata

	queuedMu          sync.Mutex
	queued            map[string]queuedDownload // queueKey -> the download sent for that title
	queuedByHash      map[string]string         // lowercase info hash -> queueKey (O(1) sibling lookup)
	queueCountVersion uint64                    // orders account counts observed by overlapping queue requests

	direct directClients // direct HTTP streams (direct.go)

	mediaPausedMu sync.RWMutex
	mediaEngine   *Engine
	mediaPaused   func(provider, rawURL string) error
	mediaPause    func(provider, rawURL string, status int, after time.Duration) error

	// Cluster (cluster.go); all nil/zero on a standalone server.
	clusterMu sync.RWMutex
	node      clusterbus.Node
	inval     *clusterbus.Invalidator
	origin    string
	unsubs    []func()
	share     func(configured int) int // concurrency share; nil = configured
}

type knownState struct {
	cached bool
	// refused marks a hash the provider refused (Real-Debrid's
	// infringing_file, a file it will not serve): it is not offered there
	// again, not even as a download, until the memory expires.
	refused bool
	// checkUncertain marks a negative verdict produced only by a zip-blind
	// CheckCached call (such as TorBox, whose checkcached reports 100+-file
	// server-side zips as not cached). Ordinary torrents still honour it for
	// UncachedTTL, while likely zip-only torrents ignore it and try the
	// cached-only add.
	checkUncertain bool
	// hint marks a state ApplyHints wrote from a source's marker, not the
	// provider's own answer; any answer recorded later replaces it.
	hint     bool
	until    time.Time
	observed time.Time
}

// entry is one configured provider with its breaker and counters.
type entry struct {
	cfg atomic.Pointer[config.DebridProvider]
	p   Provider
	api *accountPacer
	err error // construction error (missing key, unknown kind)
	sem *limiter

	mu              sync.Mutex
	failures        int
	until           time.Time
	outageAt        time.Time
	state           string // "", "backoff", "auth_failed"
	accountWarning  string
	lastError       string
	lastSpeedSample playbackSpeedSample
	stats           ProviderStats
	// Add refusals (ErrAddRefused): consecutive count, the latest, and the
	// pause on new torrents they caused.
	addRefusals int
	lastRefusal time.Time
	addsUntil   time.Time
}

func newEntry(cfg config.DebridProvider, slots int) *entry {
	e := &entry{sem: newLimiter(slots)}
	e.cfg.Store(&cfg)
	return e
}

// config returns a snapshot that is safe to read while hot reload publishes
// a new provider configuration on the same live entry.
func (e *entry) config() config.DebridProvider {
	return *e.cfg.Load()
}

const (
	// addRefusedTTL is how long a refused add skips that hash: short, since
	// a refusal may be the account's add throttle rather than the torrent.
	addRefusedTTL = 5 * time.Minute
	addPauseMin   = 2 * time.Minute
	addPauseMax   = 15 * time.Minute
)

// addRefused records a refused add. A second refusal in a row pauses new
// torrents on the provider (existing torrents and links keep working),
// doubling while refusals continue, so Ether does not keep provoking an
// account-level throttle.
func (e *entry) addRefused(now time.Time) time.Duration {
	e.mu.Lock()
	defer e.mu.Unlock()
	if now.Sub(e.lastRefusal) > addPauseMax {
		e.addRefusals = 0
	}
	e.addRefusals++
	e.lastRefusal = now
	if e.addRefusals >= 2 {
		duration := min(addPauseMin<<min(e.addRefusals-2, 3), addPauseMax)
		e.addsUntil = now.Add(duration)
		return duration
	}
	return 0
}

// addAccepted ends a run of refusals.
func (e *entry) addAccepted() {
	e.mu.Lock()
	e.addRefusals = 0
	e.mu.Unlock()
}

// addsPaused reports a pause on new torrents as not cached for now: the
// release is skipped on this provider without marking it.
func (e *entry) addsPaused(now time.Time) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if now.Before(e.addsUntil) {
		return fmt.Errorf("debrid provider %q is not adding torrents until %s: %w", displayName(e.config()), e.addsUntil.Format(time.Kitchen), errAddsPaused)
	}
	return nil
}

// errAddsPaused is a release skipped while a provider's adds are paused.
var errAddsPaused = fmt.Errorf("debrid: adds paused after refusals: %w", core.ErrDownloadPaused)

// errAddNameSkipped is an add Real-Debrid was not asked for because the
// release name contains an entry of the owner's name list
// (config.Debrid.RealDebridSkipAddNames). Nothing is remembered about the
// torrent. It unwraps to ErrBlockedHash, so callers treat it like a
// remembered decline of the hash: the release goes to the next account
// and is not queued on this one. Only its message differs: it names the
// list.
var errAddNameSkipped error = addNameSkipped{}

type addNameSkipped struct{}

func (addNameSkipped) Error() string { return "skipped by your Real-Debrid name list" }

// Unwrap makes every errors.Is or Unwrap walk see a remembered decline.
func (addNameSkipped) Unwrap() error { return ErrBlockedHash }

// ProviderStats are one provider's counters and latency EWMAs.
type ProviderStats struct {
	ID                string        `json:"id"`
	Name              string        `json:"name"`
	Kind              string        `json:"kind"`
	Enabled           bool          `json:"enabled"`
	Priority          int           `json:"priority"`
	State             string        `json:"state"` // ok, backoff, auth_failed, disabled
	LastError         string        `json:"lastError,omitempty"`
	BackoffUntil      *time.Time    `json:"backoffUntil,omitempty"`
	RateLimitedUntil  *time.Time    `json:"rateLimitedUntil,omitempty"`
	MediaRefusedUntil *time.Time    `json:"mediaRefusedUntil,omitempty"`
	API               *APICallStats `json:"api,omitempty"`
	Requests          int64         `json:"requests"`
	Failures          int64         `json:"failures"`
	Cached            int64         `json:"cached"`
	NotCached         int64         `json:"notCached"`
	Blocked           int64         `json:"blocked"` // cached files the provider refused to serve
	LinksRefreshed    int64         `json:"linksRefreshed"`
	Reused            int64         `json:"reused"`
	// Slots is how many API calls this node makes to the provider at once:
	// AccountSlots on a standalone server, this node's share of it in a
	// cluster.
	Slots           int        `json:"slots"`
	AccountSlots    int        `json:"accountSlots"`
	QueuedDownloads int        `json:"queuedDownloads,omitempty"`
	QueuedDetail    string     `json:"queuedDetail,omitempty"`
	LastSuccess     *time.Time `json:"lastSuccess,omitempty"`
	Latency         Latency    `json:"latency"`
}

// Latency holds exponentially weighted averages of provider timings and
// the recent peak rate of sustained playback reads in bytes per second.
type Latency struct {
	ResolveMs     float64   `json:"resolveMs"`
	LinkMs        float64   `json:"linkMs"`
	ConnectMs     float64   `json:"connectMs"`
	TTFBMs        float64   `json:"ttfbMs"`
	ThroughputBps float64   `json:"throughputBps"`
	ThroughputAt  time.Time `json:"-"`
	Samples       int64     `json:"samples"`
}

const ewmaAlpha = 0.3

const (
	minAccountSampleBytes = 2 << 20
	accountThroughputTTL  = 2 * time.Minute
)

func (l Latency) recentThroughput(now time.Time) float64 {
	if now.Sub(l.ThroughputAt) > accountThroughputTTL {
		return 0
	}
	return l.ThroughputBps
}

func ewma(cur, x float64, first bool) float64 {
	if first || cur == 0 {
		return x
	}
	return ewmaAlpha*x + (1-ewmaAlpha)*cur
}

// Status is the admin "debrid" status.
type Status struct {
	Enabled    bool `json:"enabled"`
	CachedOnly bool `json:"cachedOnly"`
	// Kinds is the server's registry of provider kinds; the console
	// builds its "add a debrid service" list from it.
	Kinds     []KindInfo      `json:"kinds"`
	Providers []ProviderStats `json:"providers"`
	Engine    *EngineStats    `json:"engine,omitempty"`
}

// NewService builds a Service from the debrid config section.
func NewService(cfg config.Debrid, opts Options) *Service {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.NewProvider == nil {
		opts.NewProvider = NewProvider
	}
	if opts.PayloadTTL <= 0 {
		opts.PayloadTTL = defaultPayloadTTL
	}
	if opts.CachedTTL <= 0 {
		opts.CachedTTL = defaultCachedTTL
	}
	if opts.UncachedTTL <= 0 {
		opts.UncachedTTL = defaultUncachedTTL
	}
	if opts.ProviderOptions.Now == nil {
		opts.ProviderOptions.Now = opts.Now
	}
	s := &Service{opts: opts, log: opts.Logger, db: opts.DB, now: opts.Now, known: map[string]knownState{}, payloadMeta: map[string]CachedFileMeta{}}
	s.opts.ProviderOptions.paces = &accountPaces{onPause: s.publishAccountPause, onRecovered: s.publishAccountRecovered, onThrottleImpact: s.publishAccountThrottleImpact, onAddPause: s.notifyChange, share: s.slotsFor, answers: &answerStore{
		db:         opts.DB,
		queueFiles: func(fill answerFileWrite) { s.verdictWriter.enqueueAnswerFiles(s, fill) },
		queuePace:  func(p *accountPacer) { s.verdictWriter.enqueuePace(s, p) },
	}}
	s.direct.guard = opts.DirectGuard
	s.SetKeepProtected(opts.KeepProtected)
	s.claims = newClaimWriter(opts.DB, opts.Logger)
	s.claimsStart = opts.Now()
	s.claims.markStale(opts.InstallID, "", s.claimsStart)
	s.UpdateConfig(cfg)
	s.preloadPayloadMeta()
	if opts.KeepRemovalNotifyTx == nil {
		s.startClaimCleanup("")
	}
	return s
}

// UpdateConfig hot-applies an edited debrid section. Providers whose
// identity and key are unchanged keep their breaker state and counters.
func (s *Service) notifyChange() {
	if s != nil && s.opts.OnChange != nil {
		s.opts.OnChange()
	}
}

func (s *Service) UpdateConfig(cfg config.Debrid) {
	defer s.notifyChange()
	s.mu.Lock()
	defer s.mu.Unlock()
	old := map[[4]string]*entry{}
	for _, e := range s.entries {
		pc := e.config()
		old[[4]string{pc.ID, pc.Kind, pc.APIKey, pc.BaseURL}] = e
	}
	next := make([]*entry, 0, len(cfg.Providers))
	invalid := cfg.InvalidProviderIndexes()
	for i, pc := range cfg.Providers {
		if invalid[i] {
			continue
		}
		pc = pc.WithEffectiveBaseURL()
		if pc.ID == "" {
			pc.ID = fmt.Sprintf("%s-%d", pc.Kind, i)
		}
		if e, ok := old[[4]string{pc.ID, pc.Kind, pc.APIKey, pc.BaseURL}]; ok && (!pc.Enabled || e.p != nil) {
			e.mu.Lock()
			e.cfg.Store(&pc)
			e.mu.Unlock()
			if e.api != nil {
				e.api.setLabel(displayName(pc))
			}
			if pc.Kind == config.DebridRealDebrid && e.api != nil {
				e.api.configureRDAddPace(s.realDebridAddSpacing(cfg.RealDebridAddSpacingSeconds), s.realDebridHintedAddSpacing(cfg.RealDebridAddSpacingSeconds), nil)
			}
			next = append(next, e)
			continue
		}
		e := newEntry(pc, s.slotsFor(providerParallel))
		s.wireLimiterEvents(e)
		if pc.Enabled && config.DebridKindAllowed(pc.Kind) {
			e.p, e.err = s.opts.NewProvider(pc, s.opts.ProviderOptions)
			switch p := e.p.(type) {
			case pacedProvider:
				e.api = p.accountPace()
			case interface{ apiAccount() *accountPacer }:
				e.api = p.apiAccount()
			}
			if e.api != nil {
				e.api.setLabel(displayName(pc))
			}
			if pc.Kind == config.DebridRealDebrid && e.api != nil {
				e.api.configureRDAddPace(s.realDebridAddSpacing(cfg.RealDebridAddSpacingSeconds), s.realDebridHintedAddSpacing(cfg.RealDebridAddSpacingSeconds), nil)
			}
		}
		next = append(next, e)
	}
	pluginIDs := make([]string, 0, len(s.plugins))
	for id := range s.plugins {
		pluginIDs = append(pluginIDs, id)
	}
	sort.Strings(pluginIDs)
	for _, id := range pluginIDs {
		next = append(next, s.plugins[id])
	}
	sort.SliceStable(next, func(i, j int) bool { return next[i].config().Priority < next[j].config().Priority })
	s.cfg = cfg
	s.entries = next
}

func (s *Service) realDebridAddSpacing(seconds int) time.Duration {
	if spacing := s.opts.ProviderOptions.RealDebridAddSpacing; spacing > 0 {
		return spacing
	}
	if seconds <= 0 {
		return defaultRDAddSpacing
	}
	return time.Duration(min(seconds, 300)) * time.Second
}

// realDebridHintedAddSpacing is the spacing of cached-hint adds: the shorter
// cached pace while the owner keeps the default spacing, else the owner's
// spacing for every add.
func (s *Service) realDebridHintedAddSpacing(seconds int) time.Duration {
	spacing := s.realDebridAddSpacing(seconds)
	if seconds > 0 || s.opts.ProviderOptions.RealDebridAddSpacing > 0 {
		return spacing
	}
	return min(spacing, rdCachedAddSpacing)
}

// Config returns the current debrid section.
func (s *Service) Config() config.Debrid {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg
}

// active returns enabled, constructible providers in priority order.
func (s *Service) active() []*entry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []*entry
	for _, e := range s.entries {
		if e.config().Enabled && e.p != nil && e.err == nil && (strings.HasPrefix(e.config().Kind, "plugin:") || config.DebridKindAllowed(e.config().Kind)) {
			out = append(out, e)
		}
	}
	return out
}

func (s *Service) entryByID(id string) *entry {
	for _, e := range s.active() {
		if e.config().ID == id {
			return e
		}
	}
	return nil
}

// Enabled reports whether any provider can serve torrents.
func (s *Service) Enabled() bool { return len(s.active()) > 0 }

// ---------------------------------------------------------------------------
// Breaker and counters.

func (e *entry) blocked(now time.Time) error {
	if e.api != nil {
		if err := e.api.cooldown(); err != nil {
			return err
		}
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if now.Before(e.until) {
		if e.state == "auth_failed" {
			// Keep the cause classifiable: playback tells the viewer the
			// key was rejected rather than that nothing was found.
			return fmt.Errorf("debrid provider %q paused until %s (%s): %w", displayName(e.config()), e.until.Format(time.Kitchen), e.lastError, ErrAuth)
		}
		return fmt.Errorf("debrid provider %q paused until %s (%s)", displayName(e.config()), e.until.Format(time.Kitchen), e.lastError)
	}
	return nil
}

func (e *entry) acquire(ctx context.Context) error {
	if e.api != nil {
		if err := e.api.cooldown(); err != nil {
			e.api.throttleImpact(ctx, err)
			return err
		}
	}
	_, paced := e.p.(pacedProvider)
	if (paced || cachedPlaybackOnly(e.config().Kind) || core.KeepAdd(ctx) || core.KeptBackground(ctx)) && yields(ctx, lane.SiteEntryAcquire, e.laneClass()) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !e.sem.tryAcquire(1) {
			// Even a one-slot share must return a visible wait to the job.
			if core.KeepWork(ctx) {
				return core.ErrWaitingForSlot
			}
			return errBackgroundUndecided
		}
		return nil
	}
	if err := e.sem.acquire(ctx); err != nil {
		return err
	}
	if e.api != nil {
		if err := e.api.cooldown(); err != nil {
			e.sem.release()
			e.api.throttleImpact(ctx, err)
			return err
		}
	}
	return nil
}

func (e *entry) withCooldown(err error) error {
	if e.api != nil && errors.Is(err, ErrRateLimited) && core.SourceRetryAt(err).IsZero() {
		if cooldown := e.api.cooldown(); cooldown != nil {
			return cooldown
		}
	}
	return err
}

func (e *entry) release() { e.sem.release() }

// observe updates the breaker after a provider call. It returns the new
// pause when the call put the provider into back-off, a clear event when a
// success ended an earlier pause, and nil otherwise (cluster.go broadcasts
// the events).
func (e *entry) observe(now time.Time, err error) *backoffEvent {
	ev, _, _ := e.observeTransition(now, err)
	return ev
}

func (e *entry) observeTransition(now time.Time, err error) (ev *backoffEvent, prevState string, outageDur time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	prevState = e.state
	e.stats.Requests++
	if err == nil || errors.Is(err, core.ErrNotCached) || errors.Is(err, core.ErrWrongContent) || errors.Is(err, ErrGone) || errors.Is(err, core.ErrReleaseRejected) || errors.Is(err, core.ErrSourceUnavailable) {
		// The provider answered; release-level outcomes and explicitly
		// transient ones (a link still being generated, a torrent's
		// server under maintenance) are not outages.
		was := e.state
		e.failures = 0
		if !now.Before(e.until) {
			// A call that was already in flight when a pause began does not
			// end it (nor blank its reported state) early.
			e.state = ""
		}
		if err == nil {
			t := now
			e.stats.LastSuccess = &t
		}
		if was != "" && !now.Before(e.until) {
			if !e.outageAt.IsZero() {
				outageDur = max(time.Duration(0), now.Sub(e.outageAt))
				e.outageAt = time.Time{}
			}
			return &backoffEvent{Provider: e.config().ID}, prevState, outageDur
		}
		return nil, prevState, 0
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, core.ErrForegroundOnly) || errors.Is(err, core.ErrBudgetExhausted) || errors.Is(err, core.ErrDebridThrottled) || errors.Is(err, core.ErrDebridAddPaced) || errors.Is(err, errListNotCounted) || errors.Is(err, core.ErrPreparing) || store.IsDatabaseWriteContention(err) {
		return nil, prevState, 0
	}
	e.stats.Failures++
	e.lastError = cleanDiagnostic(err.Error(), e.config().APIKey)
	var rl *rateLimitError
	switch {
	case errors.Is(err, errDebridgeQuota), errors.Is(err, errDebridgeNoUpstream):
		return nil, prevState, 0 // the account adapter holds the request until it can succeed
	case errors.Is(err, ErrAuth):
		e.state, e.until = "auth_failed", now.Add(authBackoff)
	case errors.As(err, &rl) || errors.Is(err, ErrRateLimited):
		if e.api != nil {
			return nil, prevState, 0 // accounted for by the shared admission state
		}
		d := 30 * time.Second
		if rl != nil && rl.retryAfter > 0 {
			d = min(rl.retryAfter, maxBackoff)
		}
		e.state, e.until = "backoff", now.Add(d)
	default:
		e.failures++
		if e.failures < 3 {
			return nil, prevState, 0
		}
		d := min(maxBackoff, 30*time.Second<<min(e.failures-3, 4))
		e.state, e.until = "backoff", now.Add(d)
	}
	if e.outageAt.IsZero() {
		e.outageAt = now
	}
	return &backoffEvent{Provider: e.config().ID, State: e.state, Until: e.until.UnixMilli(), Error: shortError(e.lastError)}, prevState, 0
}

func (e *entry) count(fn func(*ProviderStats)) {
	e.mu.Lock()
	fn(&e.stats)
	e.mu.Unlock()
}

// Stats reports every configured provider.
func (s *Service) Stats() []ProviderStats {
	s.mu.RLock()
	entries := append([]*entry(nil), s.entries...)
	s.mu.RUnlock()
	now := s.now()
	queuedCounts, queuedBehind := s.queuedStats(now)
	out := make([]ProviderStats, 0, len(entries))
	for _, e := range entries {
		e.mu.Lock()
		st := e.stats
		st.ID, st.Name, st.Kind, st.Enabled, st.Priority = e.config().ID, displayName(e.config()), e.config().Kind, e.config().Enabled, e.config().Priority
		st.LastError = e.lastError
		if st.LastError == "" || !now.Before(e.until) && e.accountWarning != "" {
			st.LastError = e.accountWarning
		}
		if e.api != nil {
			api := e.api.apiStats()
			st.API = &api
		}
		st.Slots, st.AccountSlots = e.sem.size(), providerParallel
		st.QueuedDownloads = queuedCounts[e.config().ID]
		if n := queuedBehind[e.config().ID]; n > 0 {
			st.QueuedDetail = (&core.DownloadQueuedError{
				Provider:        st.Name,
				ActiveDownloads: n,
			}).Detail()
		}
		switch {
		case !e.config().Enabled || (!strings.HasPrefix(st.Kind, "plugin:") && !config.DebridKindAllowed(st.Kind)):
			st.State = "disabled"
		case e.err != nil:
			st.State, st.LastError = "auth_failed", e.err.Error()
		case now.Before(e.until):
			st.State = e.state
			u := e.until
			st.BackoffUntil = &u
		default:
			st.State = "ok"
		}
		if e.api != nil && st.State != "disabled" && st.State != "auth_failed" {
			if until := e.api.retryAt(); e.api.now().Before(until) {
				st.State, st.RateLimitedUntil = "backoff", &until
				if st.BackoffUntil == nil || until.After(*st.BackoffUntil) {
					st.BackoffUntil = &until
				}
			}
		}
		e.mu.Unlock()
		if st.Enabled {
			_, retry := ProviderMediaRefusal(s.checkMediaPaused(st.ID, ""))
			if !retry.IsZero() {
				st.MediaRefusedUntil = &retry
			}
		}
		out = append(out, st)
	}
	return out
}

// Latencies returns each enabled provider's latency EWMAs by provider id,
// for source routing.
func (s *Service) Latencies() map[string]Latency {
	out := map[string]Latency{}
	for _, e := range s.active() {
		e.mu.Lock()
		out[e.config().ID] = e.stats.Latency
		e.mu.Unlock()
	}
	return out
}

// Status is the admin status document (engine stats are filled in by the
// caller when an Engine is wired).
func (s *Service) Status() Status {
	cfg := s.Config()
	return Status{Enabled: s.Enabled(), CachedOnly: cfg.CachedOnly, Kinds: KindInfos(), Providers: s.Stats()}
}

func (s *Service) noteLatency(providerID string, fn func(*Latency)) {
	s.mu.RLock()
	var e *entry
	for _, x := range s.entries {
		if x.config().ID == providerID {
			e = x
		}
	}
	s.mu.RUnlock()
	if e != nil {
		e.count(func(st *ProviderStats) { fn(&st.Latency) })
	}
}

// recordStream tracks CDN timings. bodyElapsed is set only for complete
// sustained playback runs and excludes startup and block publication.
func (s *Service) recordStream(providerID string, connect, ttfb time.Duration, bytes int64, bodyElapsed time.Duration) {
	s.noteLatency(providerID, func(l *Latency) {
		first := l.Samples == 0
		if connect > 0 {
			l.ConnectMs = ewma(l.ConnectMs, ms(connect), first)
		}
		if ttfb > 0 {
			l.TTFBMs = ewma(l.TTFBMs, ms(ttfb), first)
		}
		if bytes >= minAccountSampleBytes && bodyElapsed > 0 {
			now := s.now()
			rate := float64(bytes-1) / bodyElapsed.Seconds()
			if rate >= l.recentThroughput(now) {
				l.ThroughputBps = rate
				l.ThroughputAt = now
			}
		}
		l.Samples++
	})
}

func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

// ---------------------------------------------------------------------------
// Known cached / uncached hashes.

// setKnown remembers a provider's answer for a hash and tells the other
// cluster nodes to re-read it.
func (s *Service) setKnown(ctx context.Context, providerID, hash, torrentID string, cached bool) {
	if g := clusterGuard(ctx); g != nil && g.token != "" {
		// Never enqueue a tokenless verdict after a takeover.
		res, err := g.db.ExecContext(ctx, `UPDATE debrid_torrents SET torrent_id=CASE WHEN ?='' THEN torrent_id ELSE ? END,cached=?,checked_at=?
WHERE provider_id=? AND info_hash=? AND claimed_by IN (?,?)`, torrentID, torrentID, boolInt(cached), s.now().Unix(), providerID, hash, g.token, "sent/"+g.token)
		if err != nil {
			return
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return
		}
		v := s.rememberVerdict(providerID, hash, cached, false, -1)
		s.notifyKnown(v.key())
		return
	}
	v := s.rememberVerdict(providerID, hash, cached, false, -1)
	if _, deferred := ctx.Value(verdictWritesKey{}).(*verdictWrites); deferred && torrentID == "" && !cached {
		s.persistTorrentVerdicts(ctx, []torrentVerdict{v})
		return
	}
	if db := s.db; db != nil {
		sqlitePlayback := store.DialectOf(db) == store.SQLite &&
			(core.IsPlaybackDelivery(ctx) || core.ExplicitPlay(ctx) || core.IndexerPurpose(ctx) == core.IndexerPurposePlayback)
		if sqlitePlayback {
			ctx = store.WithoutSQLiteWriterWait(ctx)
		}
		_, err := db.ExecContext(ctx, torrentVerdictInsert+`(?, ?, ?, ?, ?)`+torrentVerdictUpdate,
			v.providerID, v.hash, torrentID, v.cached, v.at.Unix())
		if sqlitePlayback && store.IsDatabaseWriteContention(err) {
			v.torrentID = torrentID
			s.verdictWriter.enqueue(s, map[string]torrentVerdict{v.key(): v})
			return
		}
		if err != nil {
			s.log.Debug("debrid: record torrent", "err", err)
		}
	}
	s.notifyKnown(v.key())
}

// rememberVerdict updates in-memory availability before any durable write.
func (s *Service) rememberVerdict(providerID, hash string, cached, checkUncertain bool, verdictTTL time.Duration) torrentVerdict {
	hash = strings.ToLower(hash)
	if cached {
		checkUncertain = false
	}
	ttl := s.opts.UncachedTTL
	if cached {
		ttl = s.opts.CachedTTL
	}
	if verdictTTL >= 0 && verdictTTL < ttl {
		ttl = verdictTTL
	}
	s.knownMu.Lock()
	now := s.now()
	key := knownKey(providerID, hash)
	s.known[key] = knownState{cached: cached, checkUncertain: checkUncertain, until: now.Add(ttl), observed: now}
	s.knownMu.Unlock()
	cachedInt := 0
	if cached {
		cachedInt = 1
	} else if checkUncertain {
		cachedInt = 2
	}
	return torrentVerdict{providerID: providerID, hash: hash, cached: cachedInt, at: now}
}

// knownFor reports a remembered answer for provider+hash.
func (s *Service) knownFor(ctx context.Context, providerID, hash string) (cached, ok bool, torrentID string) {
	cached, ok, _, torrentID = s.knownForDetail(ctx, providerID, hash)
	return cached, ok, torrentID
}

func (s *Service) knownForDetail(ctx context.Context, providerID, hash string) (cached, ok, checkUncertain bool, torrentID string) {
	hash = strings.ToLower(hash)
	now := s.now()
	s.knownMu.Lock()
	k, hit := s.known[knownKey(providerID, hash)]
	s.knownMu.Unlock()
	if hit && (now.Before(k.until) || (k.refused && k.until.IsZero())) {
		cached, ok, checkUncertain = k.cached, true, k.checkUncertain
	}
	if s.db != nil {
		var tid string
		var c int
		var at int64
		if err := s.db.QueryRowContext(ctx, `SELECT torrent_id, cached, checked_at FROM debrid_torrents WHERE provider_id = ? AND info_hash = ?`,
			providerID, hash).Scan(&tid, &c, &at); err == nil {
			torrentID = tid
			if !ok {
				ttl := s.opts.UncachedTTL
				if c == 1 {
					ttl = s.opts.CachedTTL
				}
				if now.Sub(time.Unix(at, 0)) < ttl {
					cached, ok, checkUncertain = c == 1, true, c == 2
				}
			}
		}
	}
	return cached, ok, checkUncertain, torrentID
}

// knownAvailability reads the verdicts used during bulk candidate discovery.
// Torrent IDs are only needed for the acquisition path, which reads the
// current row when it makes an add or reuse decision.
func (s *Service) knownAvailability(ctx context.Context, e *entry, hashes []string) map[string]bool {
	providerID := e.serviceRef().ID
	out := make(map[string]bool, len(hashes))
	now := s.now()
	var missing []string
	s.knownMu.Lock()
	for _, hash := range hashes {
		hash = strings.ToLower(hash)
		if e.refusesHash(hash) {
			out[hash] = false
			continue
		}
		if k, hit := s.known[knownKey(providerID, hash)]; hit && (now.Before(k.until) || k.refused && k.until.IsZero()) {
			out[hash] = k.cached
		} else {
			missing = append(missing, hash)
		}
	}
	s.knownMu.Unlock()
	if s.db == nil {
		return out
	}
	slices.Sort(missing)
	missing = slices.Compact(missing)
	for chunk := range store.Chunks(missing, 500) {
		args := make([]any, 1, len(chunk)+1)
		args[0] = providerID
		for _, hash := range chunk {
			args = append(args, hash)
		}
		rows, err := s.db.QueryContext(ctx, `SELECT info_hash, cached, checked_at FROM debrid_torrents WHERE provider_id = ? AND info_hash IN (`+store.Placeholders(len(chunk))+`)`, args...)
		if err != nil {
			break
		}
		for rows.Next() {
			var hash string
			var cached int
			var at int64
			if rows.Scan(&hash, &cached, &at) != nil {
				continue
			}
			ttl := s.opts.UncachedTTL
			if cached == 1 {
				ttl = s.opts.CachedTTL
			}
			if now.Sub(time.Unix(at, 0)) < ttl {
				out[hash] = cached == 1
			}
		}
		rows.Close()
	}
	return out
}

func zipOnlyCheckThreshold(p Provider) int {
	if z, ok := p.(zipOnlyCheckBlindProvider); ok {
		return z.zipOnlyCheckThreshold()
	}
	return 0
}

// likelyZipOnly reports whether rel is a public torrent at or above e's
// zip-only cache-check blindness threshold (e.g. TorBox's 100-file auto-zip),
// using metadata on rel or previously recorded torrent files in the vault.
func (s *Service) likelyZipOnly(ctx context.Context, e *entry, rel core.Release) bool {
	if rel.Private || e == nil {
		return false
	}
	thresh := zipOnlyCheckThreshold(e.p)
	if thresh <= 0 {
		return false
	}
	if rel.KnownFileCount() >= thresh {
		return true
	}
	if s.vault != nil {
		if hash := strings.ToLower(strings.TrimSpace(rel.InfoHash)); hash != "" {
			if rec, err := s.vault.Get(ctx, vault.TorrentKey(hash)); err == nil && rec != nil && rec.Torrent != nil && len(rec.Torrent.Files) >= thresh {
				return true
			}
		}
	}
	return false
}

// knownUncachedForRelease reports whether e is definitively known not to hold
// rel cached. A negative CheckCached verdict from a zip-blind provider is
// ignored for likely zip-only public torrents so Acquire/ListReleaseFiles
// tries the cached-only add.
func (s *Service) knownUncachedForRelease(ctx context.Context, e *entry, rel core.Release) bool {
	hash := strings.ToLower(strings.TrimSpace(rel.InfoHash))
	if hash == "" {
		return false
	}
	if e.api != nil {
		a := e.api.answer(ctx, answerKey{hash: hash}, e.api.now())
		if a.verdict != "" {
			refused := a.refusal() != nil
			if refused {
				e.api.noteRemembered()
			}
			return refused
		}
	}
	if _, paced := e.p.(pacedProvider); paced {
		return false
	}
	cached, ok, checkUncertain, _ := s.knownForDetail(ctx, e.config().ID, hash)
	if !ok || cached {
		return false
	}
	if checkUncertain && s.likelyZipOnly(ctx, e, rel) {
		return false
	}
	return true
}

// mayBeZipOnlyCached reports whether a public torrent that CheckCached marked
// uncached may still be held as a server-side zip by an active zip-blind
// provider whose cached-only add has not yet rejected it.
func (s *Service) mayBeZipOnlyCached(ctx context.Context, rel core.Release) bool {
	if rel.Private || rel.Protocol != core.ProtocolTorrent {
		return false
	}
	hash := strings.ToLower(strings.TrimSpace(rel.InfoHash))
	if hash == "" {
		return false
	}
	for _, e := range s.active() {
		if e.blocked(s.now()) != nil {
			continue
		}
		if !s.likelyZipOnly(ctx, e, rel) {
			continue
		}
		cached, ok, checkUncertain, _ := s.knownForDetail(ctx, e.config().ID, hash)
		if !ok || cached || checkUncertain {
			return true
		}
	}
	return false
}

// hintTTL bounds how long a source's cached marker stands in for a
// provider's own answer.
const hintTTL = 30 * time.Minute

// ApplyHints records the cached markers sources put on torrent releases
// (core.Release.DebridCached and DebridUncached) for providers that have
// no answer of their own about the hash. A provider the source reported as
// holding the torrent is tried ahead of unknown ones; with CachedOnly, one
// it reported as not holding it is skipped without adding the torrent.
// Hints live in memory only and never replace a provider's answer. Of the
// per-account answers acquisition remembers (read in one query per
// account), a "not cached" or refusal blocks any hint and any other answer
// blocks a negative one; a positive the account remembers as cached stands.
// Nothing is written once ctx has ended: reads it cut short may have missed
// an answer.
func (s *Service) ApplyHints(ctx context.Context, rels []core.Release) {
	cachedOnly := s.Config().CachedOnly
	for _, e := range s.active() {
		var hashes []string
		hints := map[string]bool{}
		for _, r := range rels {
			if r.Protocol != core.ProtocolTorrent || r.InfoHash == "" {
				continue
			}
			cached := slices.Contains(r.DebridCached, e.config().Kind)
			if !cached && (!cachedOnly || !slices.Contains(r.DebridUncached, e.config().Kind)) {
				continue
			}
			hash := strings.ToLower(r.InfoHash)
			if _, seen := hints[hash]; !seen {
				hashes = append(hashes, hash)
				hints[hash] = cached
			}
		}
		known := s.knownAvailability(ctx, e, hashes)
		var unknown []string
		for _, hash := range hashes {
			if _, ok := known[hash]; !ok {
				unknown = append(unknown, hash)
			}
		}
		for hash, a := range e.rememberedAnswers(ctx, unknown) {
			if a.refusal() != nil || !hints[hash] {
				known[hash] = false
			}
		}
		now := s.now()
		s.knownMu.Lock()
		if ctx.Err() != nil {
			s.knownMu.Unlock()
			return
		}
		for _, hash := range hashes {
			key := knownKey(e.config().ID, hash)
			k, hit := s.known[key]
			if _, ok := known[hash]; ok || hit && (now.Before(k.until) || k.refused && k.until.IsZero()) {
				continue
			}
			s.known[key] = knownState{cached: hints[hash], hint: true, until: now.Add(hintTTL)}
		}
		s.knownMu.Unlock()
	}
}

// accountTorrents uses the providers' read-only, cached account lookups.
// Limit concurrent reads and how long selection can wait for them. Real-Debrid
// also bounds its shared paginated refresh. A single account needs no preflight.
func (s *Service) accountTorrents(ctx context.Context, entries []*entry, hash string) map[*entry]string {
	if len(entries) < 2 {
		return nil
	}
	return s.lookupAccountTorrents(ctx, entries, hash)
}

func (s *Service) lookupAccountTorrents(ctx context.Context, entries []*entry, hash string) map[*entry]string {
	if len(entries) == 0 || hash == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	ids := make([]string, len(entries))
	workers := min(providerParallel, len(entries))
	var wg sync.WaitGroup
	for worker := range workers {
		wg.Go(func() {
			for i := worker; i < len(entries); i += workers {
				e := entries[i]
				if cachedPlaybackOnly(e.config().Kind) {
					continue
				}
				if ctx.Err() == nil && e.blocked(s.now()) == nil && e.acquire(ctx) == nil {
					id, err := e.find(ctx, hash)
					e.release()
					if err == nil {
						ids[i] = id
					}
				}
			}
		})
	}
	wg.Wait()
	torrents := make(map[*entry]string)
	for i, id := range ids {
		if id != "" {
			torrents[entries[i]] = id
		}
	}
	return torrents
}

// markedFirst puts holding accounts first in priority order. For the rest,
// positive release markers and live hints move accounts ahead of plain
// priority unless the provider reported a cache miss. marked holds those
// accounts so Acquire can pass the same hint to the add pacer.
func (s *Service) markedFirst(ctx context.Context, entries []*entry, rel core.Release) (ordered []*entry, held map[*entry]string, marked map[*entry]bool) {
	torrents := s.accountTorrents(ctx, entries, rel.InfoHash)
	ordered, marked = s.orderMarkedAccounts(ctx, entries, rel, torrents)
	return ordered, torrents, marked
}

func (s *Service) orderMarkedAccounts(ctx context.Context, entries []*entry, rel core.Release, torrents map[*entry]string) ([]*entry, map[*entry]bool) {
	var marked map[*entry]bool
	hash := strings.ToLower(rel.InfoHash)
	now := s.now()
	hinted := func(e *entry) bool {
		e.mu.Lock() // UpdateConfig replaces cfg under it
		id, kind := e.config().ID, e.config().Kind
		e.mu.Unlock()
		if slices.Contains(rel.DebridCached, kind) {
			return true
		}
		if hash == "" {
			return false
		}
		s.knownMu.Lock()
		k, ok := s.known[knownKey(id, hash)]
		s.knownMu.Unlock()
		return ok && k.hint && k.cached && now.Before(k.until)
	}
	var holding, hintedFirst, rest []*entry
	for _, e := range entries {
		if torrents[e] != "" {
			holding = append(holding, e)
		} else if hinted(e) && !s.knownUncachedForRelease(ctx, e, rel) {
			hintedFirst = append(hintedFirst, e)
			if marked == nil {
				marked = map[*entry]bool{}
			}
			marked[e] = true
		} else {
			rest = append(rest, e)
		}
	}
	return append(append(holding, hintedFirst...), rest...), marked
}

// holdingFirst preserves plain priority within both groups.
func holdingFirst(entries []*entry, held map[*entry]string) []*entry {
	if len(held) == 0 {
		return entries
	}
	ordered := slices.Clone(entries)
	slices.SortStableFunc(ordered, func(a, b *entry) int {
		switch {
		case held[a] != "" && held[b] == "":
			return -1
		case held[a] == "" && held[b] != "":
			return 1
		default:
			return 0
		}
	})
	return ordered
}

func canCheckAccount(ctx context.Context, e *entry, held map[*entry]string) bool {
	if !core.IsReleaseHealthCheck(ctx) || len(held) == 0 || held[e] != "" {
		return true
	}
	p, ok := e.p.(backgroundCacheOnlyProvider)
	return ok && p.supportsBackgroundCacheOnly()
}

func (e *entry) serviceRef() core.DebridServiceRef {
	cfg := e.config()
	return core.DebridServiceRef{
		ID:   cfg.ID,
		Name: displayName(cfg),
	}
}

// ServiceRef returns the configured debrid service's id and display name for
// a provider id (e.g. from a decoded debrid Payload). Falls back to kind when
// the provider is no longer present in the active list.
func (s *Service) ServiceRef(id, kind string) (core.DebridServiceRef, bool) {
	id = strings.TrimSpace(id)
	kind = strings.TrimSpace(kind)
	if id == "" {
		return core.DebridServiceRef{}, false
	}
	s.mu.RLock()
	entries := slices.Clone(s.entries)
	s.mu.RUnlock()
	for _, e := range entries {
		ref := e.serviceRef()
		if ref.ID == id {
			return ref, true
		}
	}
	return core.DebridServiceRef{
		ID:   id,
		Name: displayName(config.DebridProvider{ID: id, Kind: kind}),
	}, true
}

// KnownCached reports, without any API call, whether an enabled provider
// recently reported the hash as cached.
func (s *Service) KnownCached(hash string) bool {
	hash = strings.ToLower(hash)
	now := s.now()
	entries := s.active()
	s.knownMu.Lock()
	defer s.knownMu.Unlock()
	for _, e := range entries {
		if e.refusesHash(hash) {
			continue
		}
		if k, ok := s.known[knownKey(e.config().ID, hash)]; ok && k.cached && now.Before(k.until) {
			return true
		}
	}
	return false
}

// KnownUncached reports a fresh provider-confirmed miss on every enabled
// provider. Hints and zip-blind checks cannot establish that a copy is absent.
func (s *Service) KnownUncached(hash string) bool {
	hash = strings.ToLower(strings.TrimSpace(hash))
	entries := s.active()
	if hash == "" || len(entries) == 0 {
		return false
	}
	now := s.now()
	s.knownMu.Lock()
	defer s.knownMu.Unlock()
	for _, e := range entries {
		k := s.known[knownKey(e.config().ID, hash)]
		if !now.Before(k.until) || k.cached || k.refused || k.hint || k.checkUncertain {
			return false
		}
	}
	return true
}

// KnownCachedBy returns, without any API call, the enabled debrid services
// that recently reported hash as cached, in acquisition priority order.
// When hintKinds is non-empty and an enabled provider has no fresh verdict in
// Ether's cache, a provider whose kind matches hintKinds is also included.
func (s *Service) KnownCachedBy(hash string, hintKinds []string) []core.DebridServiceRef {
	hash = strings.ToLower(strings.TrimSpace(hash))
	entries := s.active()
	if len(entries) == 0 {
		return nil
	}
	cfgs := make([]config.DebridProvider, len(entries))
	for i, e := range entries {
		e.mu.Lock()
		cfgs[i] = e.config()
		e.mu.Unlock()
	}
	now := s.now()
	var out []core.DebridServiceRef
	s.knownMu.Lock()
	defer s.knownMu.Unlock()
	for i, cfg := range cfgs {
		if entries[i].refusesHash(hash) {
			continue
		}
		if hash != "" {
			if k, ok := s.known[knownKey(cfg.ID, hash)]; ok && now.Before(k.until) {
				if k.cached {
					out = append(out, core.DebridServiceRef{ID: cfg.ID, Name: displayName(cfg)})
				}
				continue
			}
		}
		if len(hintKinds) > 0 && slices.Contains(hintKinds, cfg.Kind) {
			out = append(out, core.DebridServiceRef{ID: cfg.ID, Name: displayName(cfg)})
		}
	}
	return out
}

// CheckCached asks providers with bulk availability checks about hashes,
// remembering the answers. It returns hash -> cached on some provider, and
// definitive=true when every enabled provider could answer (so a false
// entry means no provider has the torrent).
func (s *Service) CheckCached(ctx context.Context, hashes []string) (map[string]bool, bool) {
	hits, _, def := s.checkCachedDetail(ctx, hashes, false)
	return hits, def
}

// CheckCachedBy asks providers with bulk availability checks about hashes,
// remembering the answers. It returns hash -> the enabled debrid services
// holding that hash in acquisition priority order (omitting uncached hashes),
// and definitive=true when every enabled provider could answer.
func (s *Service) CheckCachedBy(ctx context.Context, hashes []string) (map[string][]core.DebridServiceRef, bool) {
	_, by, def := s.checkCachedDetail(ctx, hashes, false)
	return by, def
}

// VerifyCached asks configured providers directly for an owner-requested check.
func (s *Service) VerifyCached(ctx context.Context, hash string) (bool, bool) {
	hits, _, def := s.checkCachedDetail(ctx, []string{hash}, true)
	cached, seen := hits[hash]
	return cached, seen && (cached || def)
}

func (s *Service) checkCachedDetail(ctx context.Context, hashes []string, refresh bool) (map[string]bool, map[string][]core.DebridServiceRef, bool) {
	return s.checkCachedProviders(ctx, hashes, refresh, s.active())
}

func (s *Service) checkCachedProviders(ctx context.Context, hashes []string, refresh bool, entries []*entry) (map[string]bool, map[string][]core.DebridServiceRef, bool) {
	return s.checkCachedProvidersWithFiles(ctx, hashes, refresh, entries, nil)
}

// CheckCachedFiles uses the same bulk check and provider budgets as CheckCached.
// Providers that can return files are queried for their lists in that batch.
func (s *Service) CheckCachedFiles(ctx context.Context, hashes []string) (map[string]bool, map[string][][]File, bool) {
	files := map[string][][]File{}
	hits, _, definitive := s.checkCachedProvidersWithFiles(ctx, hashes, false, s.active(), files)
	return hits, files, definitive
}

func (s *Service) checkCachedProvidersWithFiles(ctx context.Context, hashes []string, refresh bool, entries []*entry, files map[string][][]File) (map[string]bool, map[string][]core.DebridServiceRef, bool) {
	out := map[string]bool{}
	by := map[string][]core.DebridServiceRef{}
	if len(hashes) == 0 || len(entries) == 0 || ctx.Err() != nil {
		return out, by, false
	}
	addService := func(h string, ref core.DebridServiceRef) {
		for _, existing := range by[h] {
			if existing.ID == ref.ID {
				return
			}
		}
		by[h] = append(by[h], ref)
	}
	definitive := true
	for _, e := range entries {
		if e.blocked(s.now()) != nil {
			definitive = false
			continue
		}
		ref := e.serviceRef()
		var ask []string
		var known map[string]bool
		if !refresh {
			known = s.knownAvailability(ctx, e, hashes)
		}
		fc, hasFileCheck := e.p.(fileCacheChecker)
		vc, hasVerdicts := e.p.(verdictCacheChecker)
		wantFiles := files != nil && (hasFileCheck || hasVerdicts)
		for _, h := range hashes {
			if c, ok := known[strings.ToLower(h)]; ok && (!c || !wantFiles) {
				out[h] = out[h] || c
				if c {
					addService(h, ref)
				}
				continue
			}
			ask = append(ask, h)
		}
		if len(ask) == 0 {
			continue
		}
		accountCtx, finish := e.cachedPlaybackContext(ctx)
		if err := e.acquire(accountCtx); err != nil {
			finish()
			if ctx.Err() == nil && (cachedPlaybackOnly(e.config().Kind) || errors.Is(err, core.ErrDebridThrottled)) {
				definitive = false
				continue
			}
			return out, by, false
		}
		cctx, cancel := context.WithTimeout(accountCtx, 10*time.Second)
		var verdicts map[string]CacheVerdict
		var err error
		if wantFiles && hasFileCheck {
			verdicts, err = fc.checkCachedFiles(cctx, ask)
		} else if hasVerdicts {
			verdicts, err = vc.checkCachedVerdicts(cctx, ask)
		} else {
			var res map[string]bool
			res, err = e.p.CheckCached(cctx, ask)
			if err == nil {
				verdicts = make(map[string]CacheVerdict, len(res))
				for h, c := range res {
					state := CacheNotCached
					if c {
						state = CacheCached
					}
					verdicts[h] = CacheVerdict{State: state, TTL: -1}
				}
			}
		}
		cancel()
		e.release()
		finish()
		if errors.Is(err, ErrUnsupported) {
			definitive = false
			continue
		}
		if err != nil && ctx.Err() != nil {
			// A caller's short discovery budget says nothing about the
			// provider's availability. Do not open its circuit for that.
			return out, by, false
		}
		s.observe(e, err)
		if err != nil {
			definitive = false
			continue
		}
		var rows []torrentVerdict
		zipBlind := zipOnlyCheckThreshold(e.p) > 0
		for _, h := range ask {
			v, answered := verdicts[strings.ToLower(h)]
			if !answered || v.State == CacheUnknown {
				// A non-answer (degraded/transient upstream): the hash
				// stays undecided on this provider and is never
				// remembered as not cached.
				definitive = false
				continue
			}
			c := v.State == CacheCached
			if guardProviderFiles(e.config().APIKey, v.Files) != nil {
				definitive = false
				continue
			}
			out[h] = out[h] || c
			if c {
				addService(h, ref)
				if files != nil && v.Files != nil {
					key := strings.ToLower(h)
					files[key] = append(files[key], v.Files)
				}
			}
			if v.TTL == 0 {
				// No caching guarantee: usable now, never remembered.
				continue
			}
			row := s.rememberVerdict(ref.ID, h, c, !c && zipBlind, v.TTL)
			// A capped TTL is memory-only. The durable row has no TTL
			// column, so a later reader would extend the provider's guarantee.
			if v.TTL < 0 {
				rows = append(rows, row)
			}
		}
		s.persistTorrentVerdicts(ctx, rows)
	}
	return out, by, definitive
}

// ---------------------------------------------------------------------------
// Payload persistence.

func payloadKey(rel core.Release) string {
	k := rel.ID
	if rel.Target != nil {
		k += fmt.Sprintf("|s%de%d", rel.Target.Season, rel.Target.Episode)
		if len(rel.Target.MovieTitles) > 0 {
			k += fmt.Sprintf("|movie:%q:%d", rel.Target.MovieTitles, rel.Target.MovieYear)
		}
		if len(rel.Target.WantedLanguages) > 0 || rel.Target.OriginalLanguage != "" {
			k += fmt.Sprintf("|lang:%q:%s", rel.Target.WantedLanguages, rel.Target.OriginalLanguage)
		}
		if rel.Target.FileIndex != nil {
			k += fmt.Sprintf("|fileIndex:%d", *rel.Target.FileIndex)
		}
		if rel.Target.ExactFile != "" {
			k += fmt.Sprintf("|exactFile:%q", rel.Target.ExactFile)
		}
		if rel.Target.FileSelector != nil {
			k = rel.ScopedContentID(k)
		}
		if rel.Target.AllowNonVideo {
			k += "|allowNonVideo"
		}
		if rel.Target.Member != "" {
			k += fmt.Sprintf("|member:%q", rel.Target.Member)
		}
		if rel.Target.MemberIndex != nil {
			k += fmt.Sprintf("|memberIndex:%d", *rel.Target.MemberIndex)
		}
		if rel.Target.MIME != "" {
			k += fmt.Sprintf("|mime:%s", nzb.NormalizeMIME(rel.Target.MIME))
		}
	}
	return k
}

func (s *Service) storedPayload(ctx context.Context, key string) (Payload, bool) {
	if s.db == nil || key == "" {
		return Payload{}, false
	}
	var raw string
	var at int64
	if pending, ok := s.verdictWriter.payload(key); ok && pending.raw != "" {
		raw, at = pending.raw, pending.at
	} else {
		if err := s.db.QueryRowContext(ctx, `SELECT payload, updated_at FROM debrid_payloads WHERE release_key = ?`, key).Scan(&raw, &at); err != nil {
			return Payload{}, false
		}
	}
	if s.now().Sub(time.Unix(at, 0)) > s.opts.PayloadTTL {
		return Payload{}, false
	}
	p, err := DecodePayload([]byte(raw))
	if pending, ok := s.verdictWriter.payload(key); ok && pending.removes(p) {
		return Payload{}, false
	}
	if err == nil && !s.safeProviderPayloadLinks(p) {
		return Payload{}, false
	}
	if err == nil && p.Private && p.InfoHash != "" {
		// A stored private descriptor counts after a restart.
		core.NotePrivateHashes(ctx, []string{p.InfoHash})
	}
	return p, err == nil
}

func (s *Service) savePayload(ctx context.Context, p Payload) {
	if !s.safeProviderPayloadLinks(p) {
		return
	}
	s.rememberCDNEdge(ctx, p)
	now := s.now()
	s.rememberPayloadMeta(p, now)
	if s.db == nil || p.Key == "" {
		return
	}
	raw := p.Encode()
	if len(raw) <= maxStoredPayloadBytes {
		s.verdictWriter.enqueuePayload(s, p.Key, payloadWrite{raw: string(raw), at: now.Unix()})
	}
}

func (s *Service) safeProviderPayloadLinks(p Payload) bool {
	if torBoxTokenPayload(p) {
		if !s.hasProviderLinkProof(p) {
			return false
		}
	}
	if p.Provider == "" || p.IsDirect() {
		return true
	}
	for _, account := range s.Config().Providers {
		if account.ID == p.Provider {
			return guardProviderURL(account.APIKey, p.URL, true) == nil && guardProviderURL(account.APIKey, p.Link, false) == nil
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// Acquire and refresh.

// cacheCheckErrors keeps a provider's refusal from masking an incomplete
// check. Refusals retain their cache-miss classification if all checks answered.
type cacheCheckErrors struct {
	unanswered []error
	refused    []error
}

func (c *cacheCheckErrors) add(err error) {
	if errors.Is(err, core.ErrNotCached) && !errors.Is(err, core.ErrDownloadLimit) {
		if refusal(err) || errors.Is(err, errSelectionMismatch) {
			c.refused = append(c.refused, err)
		}
		return
	}
	c.unanswered = append(c.unanswered, err)
}

func (c *cacheCheckErrors) err() error {
	unknown, refused := errors.Join(c.unanswered...), errors.Join(c.refused...)
	switch {
	case unknown == nil:
		return refused
	case refused == nil:
		return unknown
	default:
		return fmt.Errorf("%w (%v)", unknown, refused)
	}
}

// Acquire makes a torrent release available on the first provider (by
// priority) that has it cached, and returns its payload. A payload stored
// for the same release within PayloadTTL is reused without API calls. The
// error wraps core.ErrNotCached only when every applicable provider gave a
// cache miss or refused the release,
// errNoVideo (core.ErrReleaseRejected) when the torrent has no playable
// file, and is a plain (transient) error otherwise.
//
// Acquire is a check: it never leaves a torrent downloading. The title's
// download queued by QueueDownload (cached-only off) is the exception it
// follows, by torrent id, until it plays: core.ErrDownloadQueued meanwhile.
func (s *Service) Acquire(ctx context.Context, rel core.Release) ([]byte, error) {
	if releaseparse.HasExecutableName(rel) {
		return nil, core.ErrNotMediaFile
	}
	start := time.Now()
	var lookup, queued, accountWait, acquire, publish, save time.Duration
	defer func() {
		total := time.Since(start)
		s.log.DebugContext(ctx, "debrid payload timings", "release", rel.ID, "lookup", lookup,
			"queued", queued, "accounts_wait", accountWait, "account_acquire", acquire,
			"save", save, "publish", publish, "other", max(0, total-lookup-queued-accountWait-acquire-save-publish),
			"cache_race", PlayCacheOnly(ctx), "took", total)
	}()
	entries := s.active()
	if len(entries) == 0 {
		return nil, ErrNoProvider
	}
	entries, err := s.mediaAvailableEntries(entries)
	if err != nil {
		return nil, err
	}
	hash := strings.ToLower(strings.TrimSpace(rel.InfoHash))
	if hash == "" {
		return nil, fmt.Errorf("debrid: torrent %q has no info hash: %w", rel.Name, core.ErrReleaseRejected)
	}
	key := payloadKey(rel)
	phase := time.Now()
	reused, ok := s.reusablePayload(ctx, rel)
	lookup = time.Since(phase)
	if ok {
		return reused.Encode(), nil
	}
	magnet := rel.TorrentMagnet()
	if magnet == "" {
		magnet = bareMagnet(hash)
	}
	base := Payload{Key: key, ReleaseID: rel.ID, InfoHash: hash, Magnet: magnet, torrentData: rel.TorrentData(), Private: rel.Private, Target: rel.Target, Release: rel.Name}
	choose := func(files []File) (File, error) {
		s.recordTorrentFiles(ctx, rel, files)
		return chooseReleaseFile(files, rel)
	}
	phase = time.Now()
	queuedPayload, queuedErr, foundQueued := s.followQueued(withTrackerRedaction(ctx, magnet), rel, entries, base, choose)
	queued = time.Since(phase)
	if foundQueued {
		return queuedPayload, queuedErr
	}
	var checks cacheCheckErrors
	var failedAccounts []acquisitionFailure
	addDeferred := false
	for account := range s.playAccountOrder(ctx, entries, rel, &accountWait) {
		e := account.entry
		base.TorrentID = account.torrentID
		if err := e.blocked(s.now()); err != nil {
			if e.api != nil {
				e.api.throttleImpact(ctx, err)
			}
			checks.add(err)
			continue
		}
		if _, paced := e.p.(pacedProvider); !paced && base.TorrentID == "" && s.knownUncachedForRelease(ctx, e, rel) {
			continue
		}
		started := s.now()
		play := &apiPlayCalls{account: e.api}
		playCtx := context.WithValue(ctx, apiPlayKey{}, play)
		phase = time.Now()
		p, err := s.acquireReleaseOn(hintedAdd(playCtx, account.marked), e, rel, base, choose, account.skipReadd)
		err = e.withCooldown(err)
		acquire += time.Since(phase)
		if err == nil {
			if e.api != nil && !yieldsToPlay(ctx) {
				e.api.mu.Lock()
				e.api.api.FirstPlays++
				e.api.api.FirstPlayCalls += play.calls.Load()
				e.api.mu.Unlock()
			}
			phase = time.Now()
			s.savePayload(ctx, p)
			save = time.Since(phase)
			phase = time.Now()
			s.log.Info("debrid release ready", "release", rel.Name, "provider", displayName(e.config()), "file", p.Name())
			s.emitDebridCached(e, rel, hash, p.Size, s.now().Sub(started))
			data := p.Encode()
			publish = time.Since(phase)
			return data, nil
		}
		if ctx.Err() != nil {
			if errors.Is(err, core.ErrDebridThrottled) {
				return nil, err
			}
			return nil, ctx.Err()
		}
		switch {
		case PlayCacheOnly(ctx) && (errors.Is(err, ErrPlayCacheDeferred) || errors.Is(err, errBackgroundUndecided) || errors.Is(err, ErrGone)):
			checks.add(ErrPlayCacheDeferred)
		case errors.Is(err, core.ErrDebridAddPaced):
			addDeferred = true
		case errors.Is(err, errAddNameSkipped):
			checks.add(err) // acquireOn already named the account
		case errors.Is(err, core.ErrDownloadLimit):
			s.emitDownloadLimit(e.config(), err)
			checks.add(fmt.Errorf("%s: %w", displayName(e.config()), err))
		case errors.Is(err, core.ErrWrongContent), errors.Is(err, core.ErrReleaseRejected):
			s.emitDebridFailed(e, rel, hash, err, false)
			return nil, err // release-level outcome; another account cannot fix it
		default:
			checks.add(fmt.Errorf("%s: %w", displayName(e.config()), err))
			failedAccounts = append(failedAccounts, acquisitionFailure{e, err})
		}
	}
	if addDeferred && len(checks.unanswered) == 0 {
		checks.add(core.ErrDebridAddPaced)
	}
	joined := checks.err()
	if joined == nil {
		if rel.Private && !core.HasTorrentTrackers(rel.TorrentMagnet()) {
			return nil, core.ErrPrivateUncached
		}
		return nil, fmt.Errorf("%q: %w", rel.Name, core.ErrNotCached)
	}
	for _, err := range checks.unanswered {
		if errors.Is(err, core.ErrDebridThrottled) {
			return nil, joined
		}
	}
	s.emitAcquisitionFailures(ctx, rel, hash, failedAccounts)
	return nil, joined
}

func (s *Service) acquireReleaseOn(ctx context.Context, e *entry, rel core.Release, base Payload, choose func([]File) (File, error), skipReadd bool) (Payload, error) {
	provider, ok := e.p.(*debridge)
	if !ok || rel.Target == nil || rel.Target.FileIndex == nil {
		return s.acquireOn(ctx, e, base, choose, false, skipReadd)
	}
	target := *rel.Target
	if target.ExactFile != "" || target.Episode > 0 {
		target.FileIndex = nil
		return s.acquireOn(ctx, e, base, func(files []File) (File, error) {
			s.recordTorrentFiles(ctx, rel, files)
			return ChooseFile(files, &target)
		}, false, skipReadd)
	}
	listed, err := s.listCachedFiles(ctx, e, provider, base.InfoHash)
	if err != nil {
		return Payload{}, err
	}
	if len(listed) == 0 {
		// Listing falls back to the stream list when no cache files are returned.
		return s.acquireOn(ctx, e, base, choose, false, skipReadd)
	}
	wanted, err := ChooseFile(listed, &target)
	if err != nil {
		return Payload{}, err
	}
	s.recordTorrentFiles(ctx, rel, listed)
	return s.acquireOn(ctx, e, base, func(files []File) (File, error) {
		for _, file := range files {
			if file.Path == wanted.Path && (file.Size == wanted.Size || file.Size <= 0) {
				file.Size = wanted.Size
				return file, nil
			}
		}
		return File{}, fmt.Errorf("debridge: no stream link for %q: %w", wanted.Path, errSelectionMismatch)
	}, false, skipReadd)
}

// ListReleaseFiles lists the files of a torrent cached on a debrid provider,
// in the provider's file-list order (the order ReleaseTarget FileIndex counts).
// Providers that support bulk cache checks are queried first so uncached
// torrents are skipped without adding; providers without bulk checks check
// cache via acquireOn (removing uncached torrents when RemoveUncached is on
// and requiring cache evidence for private torrents). Returns
// core.ErrNotCached when no provider holds the torrent cached.
func (s *Service) ListReleaseFiles(ctx context.Context, rel core.Release) ([]core.ReleaseFile, error) {
	if s == nil {
		return nil, ErrNoProvider
	}
	entries := s.active()
	if len(entries) == 0 {
		return nil, ErrNoProvider
	}
	hash := strings.ToLower(strings.TrimSpace(rel.InfoHash))
	if hash == "" {
		if mh := reMagnetHash.FindStringSubmatch(rel.MagnetURL); mh != nil {
			hash = strings.ToLower(mh[1])
		}
	}
	if hash == "" {
		return nil, fmt.Errorf("debrid: torrent %q has no info hash: %w", rel.Name, core.ErrReleaseRejected)
	}
	magnet := rel.TorrentMagnet()
	if magnet == "" {
		magnet = bareMagnet(hash)
	}
	// Populate knownFor via bulk cache checks on providers that support them
	// (no-op for hashes already known and for providers without bulk checks).
	s.CheckCached(ctx, []string{hash})

	base := Payload{ReleaseID: rel.ID, InfoHash: hash, Magnet: magnet, torrentData: rel.TorrentData(), Private: rel.Private, Release: rel.Name, Target: &core.ReleaseTarget{AllowNonVideo: true}}
	var checks cacheCheckErrors
	rel.InfoHash = hash
	ctx = context.WithValue(ctx, rdInspectionKey{}, true)
	ordered, held, _ := s.markedFirst(ctx, entries, rel)
	for _, e := range ordered {
		if !canCheckAccount(ctx, e, held) {
			continue
		}
		base.TorrentID = held[e]
		if err := e.blocked(s.now()); err != nil {
			checks.add(err)
			continue
		}
		if base.TorrentID == "" && s.knownUncachedForRelease(ctx, e, rel) {
			continue
		}
		if p, ok := e.p.(cachedFileLister); ok {
			files, err := s.listCachedFiles(ctx, e, p, hash)
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if err != nil {
				checks.add(err)
				continue
			}
			if len(files) > 0 {
				s.recordTorrentFiles(ctx, rel, files)
				return releaseFiles(files), nil
			}
		}
		var captured []File
		choose := func(files []File) (File, error) {
			s.recordTorrentFiles(ctx, rel, files)
			captured = slices.Clone(files)
			for _, f := range files {
				if f.selected {
					return f, nil
				}
			}
			if f, err := ChooseFile(files, nil); err == nil {
				return f, nil
			}
			if f, ok := primaryNonVideoFile(files); ok {
				return f, nil
			}
			for _, f := range files {
				if f.Size > 0 {
					return f, nil
				}
			}
			if len(files) > 0 {
				return files[0], nil
			}
			return File{}, core.ErrWrongContent
		}
		_, err := s.acquireOn(ctx, e, base, choose, false, len(held) > 1)
		if (err == nil || errors.Is(err, errProviderZipped)) && len(captured) > 0 {
			return releaseFiles(captured), nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			checks.add(err)
		}
	}
	if err := checks.err(); err != nil {
		return nil, fmt.Errorf("%q: %w", rel.Name, err)
	}
	return nil, fmt.Errorf("%q: %w", rel.Name, core.ErrNotCached)
}

// Read the same list used to advertise indices before requesting signed
// stream links. The stream list can omit files without links.
func (s *Service) listCachedFiles(ctx context.Context, e *entry, p cachedFileLister, hash string) ([]File, error) {
	accountCtx, finish := e.cachedPlaybackContext(ctx)
	defer finish()
	if err := e.acquire(accountCtx); err != nil {
		return nil, err
	}
	defer e.release()
	cctx, cancel := context.WithTimeout(accountCtx, 10*time.Second)
	defer cancel()
	files, err := p.cachedFiles(cctx, hash)
	if err == nil {
		err = guardProviderFiles(e.config().APIKey, files)
	}
	if err != nil {
		files = nil
		scrubProviderError(cctx, &err, e.config().APIKey)
	}
	if ctx.Err() == nil {
		s.observe(e, err)
	}
	return files, err
}

func releaseFiles(files []File) []core.ReleaseFile {
	out := make([]core.ReleaseFile, len(files))
	for i, f := range files {
		out[i] = core.ReleaseFile{Index: i, Path: f.Path, Size: f.Size}
	}
	return out
}

// primaryNonVideoFile picks a file from the dominant non-video pack media
// class (audio, book, or comic) by total byte size so listing a cached album,
// ebook, or comic torrent selects its media set rather than a leading sidecar
// like cover.jpg or album.cue.
func primaryNonVideoFile(files []File) (File, bool) {
	var totals [3]int64
	var best [3]File
	for _, f := range files {
		if f.Size <= 0 {
			continue
		}
		var i int
		switch rdMediaClass(f.Path) {
		case "audio":
			i = 0
		case "book":
			i = 1
		case "comic":
			i = 2
		default:
			continue
		}
		totals[i] += f.Size
		if best[i].Size < f.Size {
			best[i] = f
		}
	}
	winner := -1
	for i, tot := range totals {
		if tot > 0 && (winner < 0 || tot > totals[winner]) {
			winner = i
		}
	}
	if winner < 0 {
		return File{}, false
	}
	return best[winner], true
}

// CachedPackMatcher inspects a cached season-pack torrent once and returns a
// matcher reporting which episode targets exist in its file list, plus
// definitive=true when the configured providers gave a conclusive answer.
func (s *Service) CachedPackMatcher(ctx context.Context, rel core.Release) (func(*core.ReleaseTarget) bool, bool) {
	if s == nil {
		return nil, false
	}
	entries := s.active()
	if len(entries) == 0 {
		return nil, false
	}
	hash := strings.ToLower(rel.InfoHash)
	if hash == "" {
		return nil, true
	}
	magnet := rel.TorrentMagnet()
	if magnet == "" {
		magnet = bareMagnet(hash)
	}
	base := Payload{ReleaseID: rel.ID, InfoHash: hash, Magnet: magnet, torrentData: rel.TorrentData(), Private: rel.Private, Release: rel.Name}
	definitive := true
	ctx = context.WithValue(ctx, rdInspectionKey{}, true)
	ordered, held, _ := s.markedFirst(ctx, entries, rel)
	for _, e := range ordered {
		if !canCheckAccount(ctx, e, held) {
			continue
		}
		base.TorrentID = held[e]
		if e.blocked(s.now()) != nil {
			definitive = false
			continue
		}
		if e.config().Kind == config.DebridRealDebrid && e.api != nil {
			if files := e.api.selectedPack(ctx, hash); len(files) > 0 {
				e.api.noteRemembered()
				return func(target *core.ReleaseTarget) bool {
					if target == nil {
						return false
					}
					_, err := ChooseFile(files, target)
					return err == nil
				}, true
			}
		}
		if base.TorrentID == "" && s.knownUncachedForRelease(ctx, e, rel) {
			continue
		}
		var captured []File
		choose := func(files []File) (File, error) {
			s.recordTorrentFiles(ctx, rel, files)
			captured = slices.Clone(files)
			return ChooseFile(files, nil)
		}
		_, err := s.acquireOn(ctx, e, base, choose, false, len(held) > 1)
		if err == nil && len(captured) > 0 {
			files := captured
			return func(target *core.ReleaseTarget) bool {
				if target == nil {
					return false
				}
				_, err := ChooseFile(files, target)
				return err == nil
			}, true
		}
		if ctx.Err() != nil {
			return nil, false
		}
		switch {
		case errors.Is(err, core.ErrNotCached) && !errors.Is(err, core.ErrDownloadLimit):
		case errors.Is(err, ErrBlocked), errors.Is(err, core.ErrReleaseRejected):
		default:
			definitive = false
		}
	}
	return nil, definitive
}

// queuedTTL is how long a title's queued download stands for the title: other
// releases of it are not sent as well.
const queuedTTL = 6 * time.Hour

// maxQueued bounds the queued-download memory (one entry per title).
const maxQueued = 10_000

const scopedQueuePrefix = "client-launch|"

type queuedDownload struct {
	hash, provider     string
	providerName       string // display name, for messages
	torrent            string // the provider's torrent id once added
	queuedID           string // provider queue id when queued behind active slots (TorBox)
	queuedHash         string // hash reported by the provider's queued reply, if any
	activeDownloads    *int   // nil when the provider did not report an active count
	activeCountVersion uint64
	release            string // release name, for messages and logs
	at                 time.Time
}

// queueKey identifies what a release is for (a movie, or one episode), so
// one download is queued per title rather than one per candidate release.
func queueKey(rel core.Release) string {
	if rel.ScopedQueueKey != "" {
		return scopedQueuePrefix + rel.ScopedQueueKey
	}
	if rel.QueueTitleKey != 0 {
		return fmt.Sprintf("title|%d", rel.QueueTitleKey)
	}

	ids := rel.TitleIDs
	info := rel.Info
	title, year := info.Title, info.Year
	kind, coordinates := "movie", ""
	switch {
	case info.FullSeason || len(info.Seasons) > 0 || len(info.Episodes) > 0 ||
		len(info.AbsoluteEpisodes) > 0 || info.AirDate != "":
		kind = "series"
		coordinates = fmt.Sprintf("|s%ve%va%v", queueNumbers(info.Seasons), queueNumbers(info.Episodes), queueNumbers(info.AbsoluteEpisodes))
		if info.FullSeason {
			coordinates += "|pack"
		}
		if info.CourRelative {
			coordinates += fmt.Sprintf("|cour%d", info.Cour)
		}
		if len(info.Episodes) == 0 && len(info.AbsoluteEpisodes) == 0 && info.AirDate != "" {
			coordinates += "|date|" + info.AirDate
		}
	}
	if t := rel.Target; t != nil {
		if t.ExpectedIDs != (core.IDs{}) {
			ids = t.ExpectedIDs
		}
		switch {
		case t.CanonicalEpisode > 0:
			kind, coordinates = "series", fmt.Sprintf("|s[%d]e[%d]a[]", t.CanonicalSeason, t.CanonicalEpisode)
		case t.Episode > 0:
			kind, coordinates = "series", fmt.Sprintf("|s[%d]e[%d]a[]", t.Season, t.Episode)
		case t.AbsoluteEpisode > 0:
			kind, coordinates = "series", fmt.Sprintf("|s[]e[]a[%d]", t.AbsoluteEpisode)
		case t.MovieYear > 0 || len(t.MovieTitles) > 0:
			kind, coordinates = "movie", ""
			if t.MovieYear > 0 {
				year = t.MovieYear
			}
			for _, name := range t.MovieTitles {
				if strings.TrimSpace(name) != "" {
					title = name
					break
				}
			}
		}
		if kind == "series" && t.ShowYear > 0 {
			year = t.ShowYear
		}
	}
	switch imdb := strings.ToLower(strings.TrimSpace(ids.IMDB)); {
	case ids.TMDB > 0:
		return fmt.Sprintf("%s|tmdb|%d%s", kind, ids.TMDB, coordinates)
	case imdb != "":
		return kind + "|imdb|" + imdb + coordinates
	case ids.TVDB > 0:
		return fmt.Sprintf("%s|tvdb|%d%s", kind, ids.TVDB, coordinates)
	}
	if name := strings.ToLower(strings.Join(strings.Fields(title), " ")); name != "" {
		return fmt.Sprintf("%s|name|%q|%d%s", kind, name, year, coordinates)
	}
	return "hash|" + strings.ToLower(strings.TrimSpace(rel.InfoHash))
}

func queueNumbers(numbers []int) []int {
	sorted := slices.Clone(numbers)
	slices.Sort(sorted)
	return slices.Compact(sorted)
}

func queuedDownloadError(relName, provider string, activeDownloads *int) error {
	if provider != "" && activeDownloads != nil && *activeDownloads > 0 {
		return fmt.Errorf("%q on %s: %w", relName, provider, &core.DownloadQueuedError{
			Provider:        provider,
			ActiveDownloads: *activeDownloads,
			Err:             core.ErrDownloadQueued,
		})
	}
	if provider != "" {
		return fmt.Errorf("%q on %s: %w", relName, provider, core.ErrDownloadQueued)
	}
	return fmt.Errorf("%q: %w", relName, core.ErrDownloadQueued)
}

func (s *Service) setQueuedLocked(key string, q queuedDownload) bool {
	if s.queued == nil {
		s.queued = map[string]queuedDownload{}
		s.queuedByHash = map[string]string{}
	}
	if _, exists := s.queued[key]; !exists && len(s.queued) >= maxQueued {
		// At capacity, reclaim expired entries before dropping any live ones.
		// An add in flight or a scoped launch still needs its reservation.
		now := s.now()
		var oldestKey string
		var oldest time.Time
		for k, cur := range s.queued {
			if now.Sub(cur.at) >= queuedTTL {
				s.deleteQueuedLocked(k, cur.hash)
			} else if cur.provider != "" && !strings.HasPrefix(k, scopedQueuePrefix) &&
				(oldestKey == "" || cur.at.Before(oldest) || cur.at.Equal(oldest) && k < oldestKey) {
				oldestKey, oldest = k, cur.at
			}
		}
		if len(s.queued) >= maxQueued {
			if oldestKey == "" {
				return false
			}
			s.deleteQueuedLocked(oldestKey, s.queued[oldestKey].hash)
		}
	}
	if old, ok := s.queued[key]; ok && old.hash != q.hash {
		s.deleteQueuedLocked(key, old.hash)
	}
	s.queued[key] = q
	if q.hash != "" {
		s.queuedByHash[q.hash] = key
	}
	return true
}

func (s *Service) deleteQueuedLocked(key, hash string) {
	delete(s.queued, key)
	if s.queuedByHash[hash] == key {
		delete(s.queuedByHash, hash)
	}
}

func (s *Service) updateQueued(key string, q queuedDownload) {
	s.queuedMu.Lock()
	if cur, ok := s.queued[key]; ok && cur.hash == q.hash && cur.at == q.at {
		if q.activeDownloads != nil && q.activeDownloads != cur.activeDownloads {
			s.queueCountVersion++
			q.activeCountVersion = s.queueCountVersion
		}
		s.queued[key] = q
	}
	s.queuedMu.Unlock()
}

// queuedFor returns the matching info hash's live download, or the title's
// download if none matches the hash.
func (s *Service) queuedFor(rel core.Release) (string, queuedDownload, bool) {
	s.queuedMu.Lock()
	defer s.queuedMu.Unlock()
	return s.queuedForLocked(queueKey(rel), strings.ToLower(strings.TrimSpace(rel.InfoHash)), s.now())
}

func (s *Service) queuedForLocked(key, hash string, now time.Time) (string, queuedDownload, bool) {
	if hash != "" {
		if hkey, ok := s.queuedByHash[hash]; ok {
			if q, ok := s.queued[hkey]; ok && q.hash == hash && now.Sub(q.at) < queuedTTL {
				return hkey, q, true
			}
		}
	}
	if q, ok := s.queued[key]; ok && now.Sub(q.at) < queuedTTL {
		return key, q, true
	}
	return "", queuedDownload{}, false
}

func (s *Service) forgetQueuedKey(key string, q queuedDownload) {
	s.queuedMu.Lock()
	if cur, ok := s.queued[key]; ok && cur.hash == q.hash && cur.at == q.at {
		s.deleteQueuedLocked(key, q.hash)
	}
	s.queuedMu.Unlock()
}

func (s *Service) queuedStats(now time.Time) (counts map[string]int, behind map[string]int) {
	s.queuedMu.Lock()
	defer s.queuedMu.Unlock()
	var versions map[string]uint64
	for _, q := range s.queued {
		if q.provider == "" || now.Sub(q.at) >= queuedTTL {
			continue
		}
		if counts == nil {
			counts = map[string]int{}
		}
		counts[q.provider]++
		if q.queuedID != "" && q.activeDownloads != nil && q.activeCountVersion > versions[q.provider] {
			if behind == nil {
				behind = map[string]int{}
				versions = map[string]uint64{}
			}
			versions[q.provider] = q.activeCountVersion
			behind[q.provider] = *q.activeDownloads
		}
	}
	return counts, behind
}

func (s *Service) followQueuedOn(ctx context.Context, e *entry, q queuedDownload) (queuedTorrentStatus, error) {
	follower, ok := e.p.(queuedTorrentFollower)
	if !ok {
		return queuedTorrentStatus{}, nil
	}
	if err := e.acquire(ctx); err != nil {
		return queuedTorrentStatus{}, err
	}
	defer e.release()
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, providerOpTimeout)
	defer cancel()
	ctx = context.WithValue(ctx, diagnosticKey{}, providerDiagnostic{s.log, displayName(e.config()), q.release, q.hash})
	st, err := follower.followQueuedTorrent(ctx, q.hash, q.queuedHash, q.queuedID)
	key := e.config().APIKey
	scrubProviderError(ctx, &err, key)
	if providerCredentialEcho(key, st.TorrentID) || providerCredentialEcho(key, st.QueuedID) {
		return queuedTorrentStatus{}, errProviderCredentialEcho
	}
	if err == nil || parent.Err() == nil {
		s.observe(e, err)
	}
	return st, err
}

// followQueued answers for the release that is its title's queued download:
// the payload once the provider has it, core.ErrDownloadQueued while it is
// still queued or downloading. The torrent is followed by id (or, when
// provider-queued without a torrent id yet, via the provider's torrent list
// and queued list), never added again, and whatever cached-only now says (it
// is already on the account). ok is false for any other release, or when the
// download is gone from the account.
func (s *Service) followQueued(ctx context.Context, rel core.Release, entries []*entry, base Payload, choose func([]File) (File, error)) ([]byte, error, bool) {
	key, q, ok := s.queuedFor(rel)
	if !ok || q.hash != base.InfoHash {
		return nil, nil, false
	}
	var e *entry
	for _, x := range entries {
		if x.config().ID == q.provider {
			e = x
		}
	}
	if e == nil || e.blocked(s.now()) != nil || s.checkMediaPaused(q.provider, "") != nil {
		return nil, nil, false
	}
	if core.IsReleaseHealthCheck(ctx) && !canCheckAccount(ctx, e, s.accountTorrents(ctx, entries, base.InfoHash)) {
		return nil, nil, false
	}
	if q.torrent == "" && q.queuedID != "" {
		if _, canFollow := e.p.(queuedTorrentFollower); canFollow {
			st, err := s.followQueuedOn(ctx, e, q)
			switch {
			case err != nil:
				if ctx.Err() != nil {
					return nil, ctx.Err(), true
				}
				if errors.Is(err, core.ErrBudgetExhausted) {
					return nil, err, true
				}
				if errors.Is(err, ErrAuth) {
					s.forgetQueuedKey(key, q)
					return nil, nil, false
				}
				// Transient lookup failure: keep remembering the queued item
				// instead of forgetting and re-adding it.
				return nil, queuedDownloadError(rel.Name, displayName(e.config()), q.activeDownloads), true
			case st.TorrentID != "":
				q.torrent = st.TorrentID
				q.queuedID = ""
				q.activeDownloads = nil
				s.updateQueued(key, q)
				s.setKnown(ctx, e.config().ID, q.hash, st.TorrentID, false)
			case st.StillQueued:
				changed := false
				if st.ActiveDownloads != nil {
					q.activeDownloads = st.ActiveDownloads
					changed = true
				}
				if st.QueuedID != "" && st.QueuedID != q.queuedID {
					q.queuedID = st.QueuedID
					changed = true
				}
				if changed {
					s.updateQueued(key, q)
				}
				return nil, queuedDownloadError(rel.Name, displayName(e.config()), q.activeDownloads), true
			default:
				// Gone from both the torrent list and the queued list.
				s.forgetQueuedKey(key, q)
				return nil, nil, false
			}
		}
	}
	if q.torrent != "" {
		base.TorrentID = q.torrent
	}
	started := s.now()
	p, err := s.acquireOn(ctx, e, base, choose, q.torrent != "", true)
	switch {
	case err == nil:
		s.savePayload(ctx, p)
		s.forgetQueuedKey(key, q)
		s.log.Info("queued debrid download is ready", "release", rel.Name, "provider", displayName(e.config()), "file", p.Name())
		wait := s.now().Sub(q.at)
		if wait <= 0 {
			wait = s.now().Sub(started)
		}
		s.emitDebridCached(e, rel, base.InfoHash, p.Size, wait)
		return p.Encode(), nil, true
	case errors.Is(err, core.ErrDebridThrottled):
		return nil, err, true
	case ctx.Err() != nil:
		return nil, ctx.Err(), true
	case errors.Is(err, core.ErrWrongContent), errors.Is(err, core.ErrReleaseRejected):
		return nil, err, true
	case pendingTorrent(err) != "" || q.torrent == "" && q.queuedID == "" && errors.Is(err, core.ErrNotCached) && !refusal(err) && !errors.Is(err, core.ErrDownloadLimit):
		if tid := pendingTorrent(err); tid != "" && q.torrent == "" {
			q.torrent = tid
			q.queuedID = ""
			q.activeDownloads = nil
			s.updateQueued(key, q)
		}
		return nil, queuedDownloadError(rel.Name, displayName(e.config()), q.activeDownloads), true
	}
	// Removed from the account, refused, or the provider failed: the
	// download no longer stands; the release is checked like any other.
	s.forgetQueuedKey(key, q)
	return nil, nil, false
}

// QueueDownload sends an uncached torrent release to the owner's first
// debrid service (by priority) that will take it, when the owner turned
// cached-only off. The resolver calls it with the best release of a title
// whose releases are all uncached. One download is queued per title: a
// title with a download already queued answers core.ErrDownloadQueued
// without adding anything. It returns the payload when the provider turns
// out to hold the torrent after all, core.ErrDownloadQueued when the
// download started, and core.ErrDownloadRefused (or core.ErrDownloadLimit)
// when no provider would take it. Background checks never start downloads.
func (s *Service) QueueDownload(ctx context.Context, rel core.Release) ([]byte, error) {
	if releaseparse.HasExecutableName(rel) {
		return nil, core.ErrNotMediaFile
	}
	if rel.Private && !core.HasTorrentTrackers(rel.TorrentMagnet()) {
		return nil, core.ErrPrivateUncached
	}
	if s.Config().CachedOnly || !shadowed(ctx, lane.SiteQueue, lane.Download, lane.CacheChecked, !core.IsBackgroundCheck(ctx)) {
		return nil, fmt.Errorf("%q: %w", rel.Name, core.ErrNotCached)
	}
	hash := strings.ToLower(strings.TrimSpace(rel.InfoHash))
	if hash == "" || rel.Protocol != core.ProtocolTorrent {
		return nil, fmt.Errorf("debrid: %q is not a torrent with an info hash: %w", rel.Name, core.ErrReleaseRejected)
	}
	entries := s.active()
	if len(entries) == 0 {
		return nil, ErrNoProvider
	}
	entries = slices.DeleteFunc(entries, func(e *entry) bool { return cachedPlaybackOnly(e.config().Kind) })
	if len(entries) == 0 {
		return nil, fmt.Errorf("%q: %w", rel.Name, core.ErrDownloadRefused)
	}
	if rel.ScopedQueueKey != "" {
		if rel.Size <= 0 || rel.Size > rel.ScopedQueueLimit || rel.FileCount > 8 || len(rel.TorrentFiles) > 8 {
			return nil, core.ErrReleaseRejected
		}
		s.refreshScopedQueue(ctx, rel, entries)
	}
	key := queueKey(rel)
	now := s.now()
	s.queuedMu.Lock()
	if _, q, ok := s.queuedForLocked(key, hash, now); ok {
		s.queuedMu.Unlock()
		if q.provider == "" {
			return nil, &core.PreparingError{RetryAfter: time.Second, Err: core.ErrDownloadWaiting}
		}
		if q.hash == hash {
			return s.Acquire(ctx, rel) // follow it
		}
		return nil, queuedDownloadError(q.release, q.providerName, q.activeDownloads)
	}
	if rel.ScopedQueueKey != "" {
		// The scoped launch budget is shared across providers and viewers.
		// Check under the same lock that claims the acquisition.
		for key, q := range s.queued {
			if strings.HasPrefix(key, scopedQueuePrefix) && now.Sub(q.at) < queuedTTL {
				s.queuedMu.Unlock()
				return nil, core.ErrScopedQueueBusy
			}
		}
	}
	// Claimed before the provider call, so concurrent plays of the title
	// do not add it twice.
	claim := queuedDownload{hash: hash, release: rel.Name, at: now}
	admitted := s.setQueuedLocked(key, claim)
	s.queuedMu.Unlock()
	if !admitted {
		return nil, &core.PreparingError{RetryAfter: time.Second, Err: core.ErrDownloadWaiting}
	}

	magnet := rel.TorrentMagnet()
	if magnet == "" {
		magnet = bareMagnet(hash)
	}
	base := Payload{Key: payloadKey(rel), ReleaseID: rel.ID, InfoHash: hash, Magnet: magnet, torrentData: rel.TorrentData(), Private: rel.Private, Target: rel.Target, Release: rel.Name}
	choose := func(files []File) (File, error) {
		s.recordTorrentFiles(ctx, rel, files)
		return chooseReleaseFile(files, rel)
	}
	var errs []error
	addDeferred := false
	var lookupDeferred error
	var failedAccounts []acquisitionFailure
	held := s.accountTorrents(ctx, entries, hash)
	for _, e := range holdingFirst(entries, held) {
		if !canCheckAccount(ctx, e, held) {
			continue
		}
		base.TorrentID = held[e]
		if err := e.blocked(s.now()); err != nil {
			errs = append(errs, err)
			continue
		}
		if s.refusedFor(e.config().ID, hash) || e.refusesHash(hash) {
			errs = append(errs, fmt.Errorf("%s refused this torrent: %w", displayName(e.config()), ErrAddRefused))
			continue
		}
		started := s.now()
		p, err := s.acquireOn(ctx, e, base, choose, true, len(held) > 1)
		err = e.withCooldown(err)
		if err == nil {
			s.forgetQueuedKey(key, claim)
			s.savePayload(ctx, p)
			s.log.Info("debrid release ready", "release", rel.Name, "provider", displayName(e.config()), "file", p.Name())
			s.emitDebridCached(e, rel, hash, p.Size, s.now().Sub(started))
			return p.Encode(), nil
		}
		if ctx.Err() != nil {
			s.forgetQueuedKey(key, claim)
			if errors.Is(err, core.ErrDebridThrottled) {
				return nil, err
			}
			return nil, ctx.Err()
		}
		if errors.Is(err, core.ErrDebridAddPaced) {
			addDeferred = true
			continue
		}
		if IsListLookupDeferred(err) {
			lookupDeferred = err
			continue
		}
		if errors.Is(err, core.ErrDownloadLimit) {
			s.emitDownloadLimit(e.config(), err)
		}
		var untracked *untrackedPending
		qp, isQueued := pendingQueue(err)
		tid := pendingTorrent(err)
		confirmed := tid != "" || isQueued || errors.As(err, &untracked)
		if confirmed && errors.Is(err, core.ErrNotCached) && !refusal(err) && !errors.Is(err, core.ErrDownloadLimit) {
			qd := queuedDownload{
				hash:         hash,
				provider:     e.config().ID,
				providerName: displayName(e.config()),
				torrent:      tid,
				release:      rel.Name,
				at:           now,
			}
			if isQueued {
				qd.queuedID = qp.queuedID
				qd.queuedHash = qp.hash
				qd.activeDownloads = qp.activeDownloads
			}
			s.updateQueued(key, qd)
			activeDownloads := 0
			if qd.activeDownloads != nil {
				activeDownloads = *qd.activeDownloads
			}
			s.log.Info("sent uncached torrent to download", "release", rel.Name, "provider", displayName(e.config()), "queued_id", qd.queuedID, "active_downloads", activeDownloads)
			return nil, queuedDownloadError(rel.Name, displayName(e.config()), qd.activeDownloads)
		}
		if errors.Is(err, core.ErrReleaseRejected) {
			s.forgetQueuedKey(key, claim)
			s.emitDebridFailed(e, rel, hash, err, false)
			return nil, err
		}
		if errors.Is(err, errAddNameSkipped) {
			errs = append(errs, err) // acquireOn already named the account
			continue
		}
		errs = append(errs, fmt.Errorf("%s: %w", displayName(e.config()), err))
		failedAccounts = append(failedAccounts, acquisitionFailure{e, err})
	}
	s.forgetQueuedKey(key, claim)
	if len(errs) == 0 && lookupDeferred != nil {
		return nil, lookupDeferred
	}
	if len(errs) == 0 && addDeferred {
		return nil, core.ErrDebridAddPaced
	}
	joined := errors.Join(errs...)
	s.log.Info("uncached torrent not sent to download", "release", rel.Name, "err", joined)
	s.emitAcquisitionFailures(ctx, rel, hash, failedAccounts)
	for _, err := range errs {
		if errors.Is(err, core.ErrDebridThrottled) {
			return nil, err
		}
		if errors.Is(err, core.ErrStoredLimit) {
			return nil, fmt.Errorf("%q: %w (%v)", rel.Name, core.ErrStoredLimit, joined)
		}
		if errors.Is(err, core.ErrDownloadLimit) {
			return nil, fmt.Errorf("%q: %w (%v)", rel.Name, core.ErrDownloadLimit, joined)
		}
	}
	return nil, fmt.Errorf("%q: %w (%w)", rel.Name, core.ErrDownloadRefused, joined)
}

// errBackgroundUndecided is a background check that could not look at a
// torrent without adding it: availability stays unknown, and a foreground
// attempt may still add and play it.
var errBackgroundUndecided = fmt.Errorf("%w: %w", ErrUnsupported, core.ErrForegroundOnly)

// acquireOn resolves a torrent on one provider: reuse an existing torrent
// (base.TorrentID, else one remembered by hash), else add it; then generate
// a direct link. Unless download is set, a torrent that is not ready is
// removed again (RemoveUncached): only QueueDownload leaves one downloading.
func (s *Service) acquireOn(ctx context.Context, e *entry, base Payload, choose func([]File) (File, error), download, skipReadd bool) (_ Payload, retErr error) {
	defer func() { scrubProviderError(ctx, &retErr, e.config().APIKey) }()
	endTrial, allowed := beginPlayTrialAcquire(ctx)
	if !allowed {
		return Payload{}, core.ErrNotAvailable
	}
	defer endTrial()
	wallStarted := time.Now()
	var queueDuration, findDuration, claimDuration, readyDuration, selectDuration, linkDuration, recordDuration time.Duration
	defer func() {
		s.log.DebugContext(ctx, "debrid acquisition timings", "provider", e.config().ID, "release", base.ReleaseID,
			"queue", queueDuration, "lookup", findDuration, "claim", claimDuration,
			"acquire", readyDuration, "select", selectDuration, "link", linkDuration,
			"record", recordDuration, "took", time.Since(wallStarted))
	}()
	if PlayCacheOnly(ctx) {
		if strings.HasPrefix(e.config().Kind, "plugin:") || e.config().Kind == config.DebridDebridge {
			return Payload{}, ErrPlayCacheDeferred
		}
		// TorBox enforces add_only_if_cached on the create itself. A
		// separate cache hint cannot give that guarantee for other providers.
		if _, ok := e.p.(*torBox); ok && !download {
			ctx = context.WithValue(ctx, atomicPlayCacheKey{}, true)
		}
	}
	if err := s.checkMediaPaused(e.config().ID, ""); err != nil {
		return Payload{}, err
	}
	parent := ctx
	ctx, finish := e.cachedPlaybackContext(ctx)
	defer finish()
	if err := e.acquire(ctx); err != nil {
		return Payload{}, err
	}
	queueDuration = time.Since(wallStarted)
	defer e.release()
	// A caller's own budget (a resolver candidate check, say) ending says
	// nothing about the provider; only the provider's outcomes, including
	// its own providerOpTimeout, move the breaker.
	observe := func(err error) {
		if keepSent(parent) && !keepCountsForPlay(err) {
			return // a Keep add's failure never counts against the provider for Play
		}
		if err == nil || parent.Err() == nil {
			s.observe(e, err)
		}
	}
	timeout := providerOpTimeout
	isDebridge := e.config().Kind == config.DebridDebridge
	if isDebridge {
		timeout = debridgeStreamTimeout + 10*time.Second // leave room for cache and account bookkeeping
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ctx = context.WithValue(ctx, diagnosticKey{}, providerDiagnostic{s.log, displayName(e.config()), base.Release, base.InfoHash})
	ctx = withTrackerRedaction(ctx, base.Magnet)
	cfg := s.Config()
	hash := base.InfoHash
	account := e.config()
	ctx = context.WithValue(ctx, providerResponseCredentialKey{}, account.APIKey)
	linkOnly := cachedPlaybackOnly(e.config().Kind)
	_, trialAdd := e.p.(pacedProvider)
	var remembered learnedAnswer
	if e.api != nil && !isDebridge {
		remembered = e.api.answer(ctx, answerKey{hash: hash}, e.api.now())
		if err := remembered.refusal(); err != nil && (remembered.verdict != answerCold || !download && base.TorrentID == "") {
			e.api.noteRemembered()
			keepNoteAnswer(ctx, err) // a remembered refusal met by a Keep add is Keep's too
			return Payload{}, err
		}
	}

	started := s.now()
	findStarted := time.Now()
	torrentID := base.TorrentID
	knownCached := false
	if trialAdd || remembered.verdict != "" {
		knownCached = remembered.verdict == answerCached
		if torrentID == "" {
			torrentID = remembered.torrentID
			if torrentID != "" {
				e.api.noteRemembered()
			}
		}
	} else if kc, ok, uncertain, kid := s.knownForDetail(ctx, e.config().ID, hash); ok {
		knownCached = kc
		if torrentID == "" {
			torrentID = kid
		}
		if e.api != nil && !download && !kc && !uncertain && torrentID == "" {
			return Payload{}, core.ErrNotCached
		}
	}
	if torrentID == "" && !remembered.needsReconciliation() {
		if fast, ok := e.p.(knownTorrentFinder); ok {
			// Atomic cached-only providers need no account listing before
			// foreground creation. Background discovery reads only local
			// hints or a fresh snapshot, warming a cold list alongside A.
			torrentID = fast.findKnown(hash)
			if torrentID == "" && shadowed(ctx, lane.SiteFindBackground, lane.SharedListRead, e.laneClass(), core.IsBackgroundCheck(ctx)) {
				if finder, ok := e.p.(backgroundTorrentFinder); ok {
					torrentID = finder.findBackground(ctx, hash)
				}
			}
		} else if id, err := e.find(ctx, hash); err == nil {
			torrentID = id
		} else if errors.Is(err, core.ErrBudgetExhausted) {
			return Payload{}, err
		} else if !errors.Is(err, ErrUnsupported) {
			observe(err)
			// Real-Debrid has no atomic cached-only API. If the account
			// list did not answer, an add could duplicate a pending item.
			if e.config().Kind == config.DebridRealDebrid || errors.Is(err, ErrAuth) || errors.Is(err, core.ErrDebridThrottled) {
				return Payload{}, err
			}
		}
		if torrentID != "" && e.api != nil {
			e.api.mu.Lock()
			e.api.api.ListHits++
			e.api.mu.Unlock()
		}
	}
	// Background validation never creates torrents or starts downloads. An
	// existing account item can be inspected; unknown remains unknown. The
	// exception is a provider that serves cached content without
	// adding anything (Premiumize): a positive bulk CheckCached — a
	// read-only GET — stands in for the account lookup it does not have,
	// and its cached-only Acquire can then only read, never add.
	cacheOnlyBackground := false
	if !linkOnly && torrentID == "" && !addAllowed(ctx, lane.SiteAcquireAdd, e.laneClass()) {
		if keepSent(ctx) {
			// An admitted Keep add the gate refused stops here: no cache
			// read, add or link follows.
			return Payload{}, keepGateRefusal(ctx)
		}
		fast, ok := e.p.(backgroundCacheOnlyProvider)
		if !ok || !fast.supportsBackgroundCacheOnly() {
			if PlayCacheOnly(ctx) {
				return Payload{}, ErrPlayCacheDeferred
			}
			return Payload{}, errBackgroundUndecided
		}
		cached, err := e.p.CheckCached(ctx, []string{hash})
		if err != nil {
			if errors.Is(err, ErrUnsupported) {
				return Payload{}, errBackgroundUndecided
			}
			observe(err)
			if errors.Is(err, ErrAuth) {
				return Payload{}, err
			}
			return Payload{}, errBackgroundUndecided // availability stays unknown
		}
		if !cached[strings.ToLower(hash)] {
			return Payload{}, ErrUnsupported
		}
		cacheOnlyBackground = true
		lane.Shadow(lane.SiteAcquireCached, laneOf(ctx), lane.CachedAcquire, e.laneClass(), lane.Yes)
	}
	timedChoose := func(files []File) (File, error) {
		start := time.Now()
		defer func() { selectDuration += time.Since(start) }()
		if err := guardProviderFiles(account.APIKey, files); err != nil {
			return File{}, err
		}
		return choose(files)
	}
	cachedOnly := !download
	if download {
		cachedOnly = core.IsBackgroundCheck(ctx)
		lane.Shadow(lane.SiteAcquireCachedOnly, laneOf(ctx), lane.Download, e.laneClass(), lane.Bool(!cachedOnly))
	}
	s.mediaPausedMu.RLock()
	mediaEngine := s.mediaEngine
	s.mediaPausedMu.RUnlock()
	req := AcquireRequest{mediaEngine: mediaEngine, mediaAccount: e.config().ID, provider: e.p, InfoHash: hash, Magnet: base.Magnet, torrentData: base.torrentData, TorrentID: torrentID, Choose: timedChoose, CachedOnly: cachedOnly,
		RemoveUncached: cfg.RemoveUncached, Private: base.Private, AllowCompressedZip: base.Target != nil && base.Target.AllowNonVideo, MayRemove: s.mayRemove(e.config().ID)}
	track := !download && !core.KeepWork(ctx) && (!yieldsToPlay(ctx) || forPlaybackTrial(ctx))
	if trial, _ := ctx.Value(playTrialsKey{}).(*PlayTrials); track && trial != nil && trial.protect != nil {
		mayRemove := req.MayRemove
		req.MayRemove = func(ctx context.Context, id string) bool {
			p := base
			p.Provider, p.Kind, p.TorrentID = account.ID, account.Kind, id
			return !trial.protect(p) && (mayRemove == nil || mayRemove(ctx, id))
		}
	}
	if base.Private && !linkOnly {
		var perr error
		req, perr = prepareAcquire(ctx, e.p, req, knownCached)
		if perr != nil {
			findDuration = time.Since(findStarted)
			observe(perr)
			if errors.Is(perr, core.ErrNotCached) && !errors.Is(perr, core.ErrDownloadLimit) {
				e.count(func(st *ProviderStats) { st.NotCached++ })
				s.setKnown(ctx, e.config().ID, hash, "", false)
			}
			return Payload{}, perr
		}
		torrentID = req.TorrentID
	}
	if providerCredentialEcho(account.APIKey, torrentID) {
		return Payload{}, errProviderCredentialEcho
	}
	// The claim record of this acquisition's adds (claims.go): it records
	// only, and never delays or refuses an add.
	// A private release is a download only when its prepared request is
	// not cached-only (it carries its trackers).
	claimDownload := download && !req.CachedOnly
	if !base.Private {
		claimDownload = download
	}
	if !linkOnly {
		req.claims = s.claimScope(e, hash, claimDownload, !claimDownload || req.CachedOnly)
	}
	if !linkOnly && s.db != nil && s.clusterNode() != nil {
		ctx = context.WithValue(ctx, keepGuardKey{}, &keepGuard{db: s.db, provider: e.config().ID, hash: hash, provision: core.KeepWork(ctx) && (isDebridge || e.config().Kind == config.DebridPremiumize), log: s.log})
	}
	findDuration = time.Since(findStarted)
	claimStarted := time.Now()
	// The owner's Real-Debrid name list stops only the add request itself
	// (the provider checks it right before sending one): a torrent already
	// on the account, found by any route, is still used.
	skipEntry := ""
	if e.config().Kind == config.DebridRealDebrid {
		skipEntry = cfg.RealDebridSkippedAddName(base.Release)
		req.skipAdd = skipEntry != ""
	}
	if !linkOnly && torrentID == "" && !cacheOnlyBackground {
		if err := e.addsPaused(s.now()); err != nil {
			return Payload{}, err
		}
		// Adding to the account: in a cluster one node adds, the others
		// wait for its torrent id (no-op standalone).
		id, release, err := s.claimAdd(ctx, e, hash)
		if err != nil {
			return Payload{}, err
		}
		defer release()
		torrentID = id
		req.TorrentID = id
	} else if !linkOnly && !cacheOnlyBackground {
		release, err := s.claimReuse(ctx, e, hash)
		if err != nil {
			return Payload{}, err
		}
		defer release()
	}
	claimDuration = time.Since(claimStarted)
	// An existing item this acquisition adopts (found, remembered, held or
	// named by another node's add) is taken up: a delete of it still
	// pending here is not sent.
	s.takeUp(e.accountFP(), torrentID)
	readyStarted := time.Now()
	acquire := func() (*Acquired, error) {
		if req.Private && !linkOnly && !req.privateChecked {
			var perr error
			req, perr = prepareAcquire(ctx, e.p, req, false)
			if perr != nil {
				return nil, perr
			}
		}
		if !linkOnly && req.TorrentID == "" && !cacheOnlyBackground {
			if err := e.addsPaused(s.now()); err != nil {
				return nil, err
			}
		}
		acquireProvider := e.p.Acquire
		if strings.HasPrefix(e.config().Kind, "plugin:") {
			// Plugins dispatch outside call. Check ownership inside the
			// hash lock, after adopting any existing account item. A
			// plugin may still add when given an item id, so a Keep-marked
			// acquisition needs an admitted add (its ticket) and passes the
			// add gate and the guard either way.
			acquireProvider = func(ctx context.Context, r AcquireRequest) (*Acquired, error) {
				t := keepTicketOf(ctx)
				if t == nil && core.KeepWork(ctx) {
					// Explicit Play carrying a Keep mark stays Play's.
					return nil, errKeepUnadmitted
				}
				if t != nil {
					if err := t.admittedHere(ctx); err != nil {
						return nil, t.deny(err)
					}
					if e.config().ID != t.providerID || !strings.EqualFold(r.InfoHash, t.hash) {
						return nil, t.deny(errKeepOtherOp)
					}
					// The add gate's Keep answer for the plugin's add (its
					// re-check and switch), as at call()'s add site; plugins
					// have no lane site of their own, so it is not reported.
					if r := laneOf(ctx); keepAddGate(ctx, &r, lane.PluginProvider) != lane.Yes {
						return nil, keepGateRefusal(ctx)
					}
				}
				guarded := r.TorrentID == "" || t != nil
				if guarded {
					if err := guardDispatch(ctx); err != nil {
						return nil, err
					}
				}
				acq, err := e.p.Acquire(ctx, r)
				if guarded {
					keepPluginAnswered(ctx, err)
				}
				return acq, err
			}
		}
		if keepSent(ctx) {
			// A Keep refusal is classified as the provider answered it,
			// before any conversion below.
			provider := acquireProvider
			acquireProvider = func(ctx context.Context, r AcquireRequest) (*Acquired, error) {
				acq, err := provider(ctx, r)
				keepNoteAnswer(ctx, err)
				return acq, err
			}
		}
		var acq *Acquired
		var err error
		_, isTorrin := e.p.(*torrin)
		switch {
		case e.api != nil && isTorrin:
			acq, err = e.api.acquireUnderHash(ctx, req, acquireProvider)
		case e.api != nil && !trialAdd && !isDebridge:
			acq, err = e.api.acquireRemembered(ctx, req, e.api.now, acquireProvider)
		default:
			acq, err = acquireProvider(ctx, req)
		}
		if err == nil {
			err = guardProviderFiles(account.APIKey, []File{acq.File})
			switch {
			case providerCredentialEcho(account.APIKey, acq.TorrentID):
				err = errProviderCredentialEcho
			case err == nil && acq.direct != nil:
				err = guardProviderURL(account.APIKey, acq.direct.URL, true)
			}
		} else if providerCredentialEcho(account.APIKey, pendingTorrent(err)) {
			err = errProviderCredentialEcho
		} else if q, ok := pendingQueue(err); ok && providerCredentialEcho(account.APIKey, q.queuedID) {
			err = errProviderCredentialEcho
		}
		scrubProviderError(ctx, &err, account.APIKey)
		req.claims.settle(acq, err)
		if err != nil && track {
			for _, id := range req.claims.failedPlayItems() {
				p := base
				p.torrentData = nil
				p.Provider, p.Kind, p.TorrentID = account.ID, account.Kind, id
				s.trackPlayTrial(ctx, e, p)
			}
		}
		if core.KeepWork(ctx) && !clusterGuard(ctx).current(ctx) {
			return nil, core.ErrBudgetExhausted
		}
		var slate *debridgeSlateError
		if !errors.As(err, &slate) && !keepRefusedHere(ctx, err) {
			// A pending item the provider named is taken up before a
			// private miss hides its id.
			s.takeUp(e.accountFP(), pendingTorrent(err))
			err = wrapPrivateNotCached(req.Private && !core.HasTorrentTrackers(req.Magnet), err)
		}
		switch {
		case keepSent(ctx):
			// Keep's refusals and successes are Keep's alone (keep_refusals.go).
		case errors.Is(err, ErrAddRefused):
			if duration := e.addRefused(s.now()); duration > 0 {
				s.log.Warn("debrid provider adds paused", "provider", cleanDiagnostic(displayName(e.config()), e.config().APIKey), "reason", "repeated add refusals", "duration", duration, "release", cleanDiagnostic(base.Release, e.config().APIKey), "infohash", cleanDiagnostic(base.InfoHash, e.config().APIKey))
				s.notifyChange()
			}
		case err == nil && acq.Added:
			e.addAccepted()
		}
		return acq, err
	}
	acq, err := acquire()
	_, isQueuedPending := pendingQueue(err)
	readd := !linkOnly && err != nil && !skipReadd && torrentID != "" && pendingTorrent(err) == "" && !isQueuedPending &&
		(errors.Is(err, ErrGone) || e.api == nil && errors.Is(err, core.ErrNotCached)) && !refusal(err)
	if readd && !addAllowed(ctx, lane.SiteAcquireReadd, e.laneClass()) {
		readd = false
		if keepSent(ctx) {
			// The re-add's gate refused an admitted Keep add: as at the first gate.
			err = keepGateRefusal(ctx)
		}
	}
	if readd {
		// The remembered torrent is gone or lacks the wanted file: add anew.
		// One still downloading (pending) stays as it is.
		req.TorrentID = ""
		req.privateChecked = false
		req.claims.setSite("readd")
		id, release, cerr := s.reclaimOrFind(ctx, e, hash, torrentID, err)
		if cerr == nil {
			defer release()
			req.TorrentID = id
			s.takeUp(e.accountFP(), id)
			acq, err = acquire()
		} else {
			err = cerr
		}
	}
	readyDuration = time.Since(readyStarted)
	// A pending item the provider named (found, reconciled or answered for
	// an add of a hash it already held) is taken up as well; a trial whose
	// own item's delete is pending names none.
	s.takeUp(e.accountFP(), pendingTorrent(err))
	if errors.Is(err, errAddsPaused) {
		// Skipped without a provider call: says nothing about the torrent.
		return Payload{}, err
	}
	if errors.Is(err, errAddNameSkipped) {
		// No add was sent: says nothing about the torrent.
		s.log.Debug("debrid add skipped by release name", "provider", cleanDiagnostic(displayName(e.config()), e.config().APIKey), "release", cleanDiagnostic(base.Release, e.config().APIKey), "entry", skipEntry)
		return Payload{}, fmt.Errorf("%s: %w", displayName(e.config()), err)
	}
	observe(err)
	if keepRefusedHere(ctx, err) {
		// Remembered by Keep alone: Play's marks stay as they were.
		return Payload{}, err
	}
	if errors.Is(err, ErrAddRefused) {
		// Not evidence about the torrent (it may be the account's add
		// throttle): skip it briefly, in memory only, and do not queue it
		// on this provider as a download meanwhile.
		e.count(func(st *ProviderStats) { st.Blocked++ })
		s.markRefused(e.config().ID, hash, addRefusedTTL)
		return Payload{}, err
	}
	if err != nil {
		if !errors.Is(err, ErrBlocked) && errors.Is(err, core.ErrNotCached) && !errors.Is(err, core.ErrDownloadLimit) && !errors.Is(err, errProviderZipped) && !errors.Is(err, errSelectionMismatch) {
			// A download left on the account keeps its id, so a later
			// check follows it instead of adding the torrent again. Do not
			// remember errProviderZipped as uncached for 30 minutes: the
			// torrent is cached as a zip and another target may be streamable.
			e.count(func(st *ProviderStats) { st.NotCached++ })
			var slate *debridgeSlateError
			if !errors.As(err, &slate) {
				s.setKnown(ctx, e.config().ID, hash, pendingTorrent(err), false)
			}
		}
		if errors.Is(err, ErrBlocked) && !errors.Is(err, ErrBlockedFile) {
			s.rememberBlocked(e, hash)
		}
		return Payload{}, err
	}
	resolved := s.now().Sub(started)
	if !acq.Added && acq.TorrentID != "" {
		e.count(func(st *ProviderStats) { st.Reused++ })
		if e.api != nil {
			e.api.mu.Lock()
			e.api.api.ReuseHits++
			e.api.mu.Unlock()
		}
	}
	p := base
	p.torrentData = nil
	providerConfig := e.config()
	p.Provider, p.Kind = providerConfig.ID, providerConfig.Kind
	if p.IsPluginProvider() {
		p.DisplayOrigin = providerConfig.Name
	}
	p.TorrentID, p.FileID, p.Path, p.Size, p.Link, p.Zip = acq.TorrentID, acq.File.ID, acq.File.Path, acq.File.Size, acq.File.Link, acq.File.Zip
	tracked := acq.Added && !acq.maybeHeld && track && s.trackPlayTrial(ctx, e, p)
	if !s.reusePlayTrial(ctx, p, acq.Added) {
		return Payload{}, ErrGone
	}
	linkStart := s.now()
	linkWallStarted := time.Now()
	var dl DirectLink
	if acq.direct != nil {
		dl = *acq.direct
	} else {
		dl, err = e.link(ctx, p.handle())
	}
	linkDuration = time.Since(linkWallStarted)
	keepNoteAnswer(ctx, err)
	observe(err)
	if keepRefusedHere(ctx, err) {
		return Payload{}, err // the file's refusal is Keep's alone
	}
	if err != nil {
		if errors.Is(err, ErrBlockedFile) {
			e.count(func(st *ProviderStats) { st.Blocked++ })
		} else if errors.Is(err, ErrBlocked) {
			s.blockedFile(ctx, e, hash, acq.TorrentID, acq.Added && !acq.maybeHeld && !tracked && cfg.RemoveUncached, req.MayRemove)
		}
		return Payload{}, err
	}
	recordStarted := time.Now()
	defer func() { recordDuration = time.Since(recordStarted) }()
	linked := s.now().Sub(linkStart)
	s.noteLatency(e.config().ID, func(l *Latency) {
		first := l.Samples == 0
		l.ResolveMs = ewma(l.ResolveMs, ms(resolved), first)
		l.LinkMs = ewma(l.LinkMs, ms(linked), first)
		l.Samples++
	})
	p.URL, p.Expires, p.RefreshAt, p.noCache, p.Redirectable = dl.URL, dl.Expires, dl.refreshAt, dl.noCache, dl.redirectable
	p.TorBoxTokenHost = dl.torBoxTokenHost
	s.attestProviderLink(e.p, &p)
	if dl.Size > 0 && p.Size <= 0 {
		p.Size = dl.Size
	}
	if p.Size <= 0 {
		return Payload{}, fmt.Errorf("debrid: %s reported no size for %s: %w", displayName(e.config()), p.Name(), errNoVideo)
	}
	if core.KeepWork(ctx) && !clusterGuard(ctx).current(ctx) {
		return Payload{}, core.ErrBudgetExhausted
	}
	e.count(func(st *ProviderStats) { st.Cached++ })
	if !dl.noCache {
		s.setKnown(ctx, e.config().ID, hash, acq.TorrentID, true)
	}
	return p, nil
}

func (s *Service) setMediaPauseHooks(e *Engine) {
	s.mediaPausedMu.Lock()
	s.mediaEngine = e
	s.mediaPaused = e.checkMediaPause
	s.mediaPause = e.pauseMedia
	s.mediaPausedMu.Unlock()
}

func (s *Service) checkMediaPaused(provider, rawURL string) error {
	s.mediaPausedMu.RLock()
	fn := s.mediaPaused
	s.mediaPausedMu.RUnlock()
	if fn == nil {
		return nil
	}
	return fn(provider, rawURL)
}

func (s *Service) pauseDirectMedia(raw string, resp *http.Response) error {
	after, hasDelay := retryafter.Parse(resp.Header.Get("Retry-After"), s.now(), mediaPauseLimit)
	if resp.StatusCode != http.StatusTooManyRequests && !(resp.StatusCode >= 500 && hasDelay && after > 0) {
		return nil
	}
	s.mediaPausedMu.RLock()
	pause := s.mediaPause
	s.mediaPausedMu.RUnlock()
	if pause == nil {
		return nil
	}
	if resp.Request != nil {
		raw = resp.Request.URL.String()
	}
	return pause("", raw, resp.StatusCode, after)
}

// fresh reports whether a payload's direct link is usable now.
func (s *Service) fresh(p Payload) bool {
	if p.URL == "" {
		return false
	}
	if p.Expires.IsZero() {
		return true
	}
	due := p.Expires.Add(-linkMargin)
	if p.RefreshAt.After(due) && p.RefreshAt.Before(p.Expires) {
		due = p.RefreshAt // a short link's own refresh point
	}
	return s.now().Before(due)
}

// expired reports a link past its expiry: it must not be sent. A link past
// only its refresh point may still be.
func (s *Service) expired(p Payload) bool {
	return !p.Expires.IsZero() && !s.now().Before(p.Expires)
}

// shortLinkRefresh is the refresh point of a link issued for ttl and expiring
// at expires. A link living at least twice linkMargin returns zero and keeps
// that margin. A shorter one is reused for half its lifetime, but keeps at
// least linkUseBudget, so a request admitted while it is fresh still reaches
// the server before it expires. A link too short for that budget is still
// reused for its first quarter, so its refresh point never falls at issuance.
func shortLinkRefresh(expires time.Time, ttl time.Duration) time.Time {
	if margin := max(ttl/2, min(linkUseBudget, ttl-ttl/4)); margin < linkMargin {
		return expires.Add(-margin)
	}
	return time.Time{}
}

// Refresh returns p with a usable direct link. Unless force is set, a
// fresher link stored by another process path is reused without an API
// call. The same provider regenerates the link (re-adding the torrent by
// magnet when it was removed); otherwise another provider holding the same
// file takes over. ErrOriginalLost means every eligible account confirmed
// the loss. A missing torrent member also carries ErrArticleMissing.
func (s *Service) Refresh(ctx context.Context, p Payload, force bool) (Payload, error) {
	if p.IsDirect() {
		// An addon's link resolves itself on every request: a failed
		// redirect target is replaced by asking the link again.
		if force {
			if p.OnDemand {
				if p.hasAddonLink() {
					return s.refreshAddonStream(ctx, p, true)
				}
				return Payload{}, core.ErrSourceUnavailable
			}
			p.URL = p.Link
			p.directUnresolved = true
		}
		return p, nil
	}
	if !force && (p.IsPluginProvider() || config.DebridKindAllowed(p.Kind)) {
		if stored, ok := s.storedPayload(ctx, p.Key); ok && (stored.IsPluginProvider() || config.DebridKindAllowed(stored.Kind)) && s.fresh(stored) && s.checkMediaPaused(stored.Provider, stored.URL) == nil && stored.Path == p.Path && stored.sameStreamEncoding(p) {
			return stored, nil
		}
		if s.fresh(p) && s.safeProviderPayloadLinks(p) && s.checkMediaPaused(p.Provider, p.URL) == nil {
			return p, nil
		}
	}
	// Relinking a stale payload can provision a stream or re-add a torrent.
	// The fresh-link fast path above is still safe during the cache race.
	if PlayCacheOnly(ctx) {
		return p, ErrPlayCacheDeferred
	}
	var errs []error
	gone, missing := 0, 0
	note := func(err error) {
		switch {
		case errors.Is(err, errFileMissing):
			missing++
		case !refusal(err) && !errors.Is(err, core.ErrDownloadLimit) &&
			(errors.Is(err, ErrGone) || errors.Is(err, core.ErrNotCached)):
			gone++
		}
		errs = append(errs, err)
	}
	var retry *entry
	if e := s.entryByID(p.Provider); e != nil {
		if err := e.blocked(s.now()); err != nil {
			errs = append(errs, err)
		} else if pauseErr := s.checkMediaPaused(p.Provider, p.URL); pauseErr != nil {
			errs = append(errs, pauseErr)
		} else {
			out, err := s.relink(ctx, e, p)
			if err == nil {
				return out, nil
			}
			if ctx.Err() != nil {
				if errors.Is(err, core.ErrDebridThrottled) {
					return p, err
				}
				return p, ctx.Err()
			}
			if errors.Is(err, ErrGone) {
				retry = e
				s.forgetTorrent(ctx, e.config().ID, p.InfoHash)
			} else {
				note(err)
			}
		}
	}
	// Another provider may hold the same torrent.
	entries := s.active()
	held := s.accountTorrents(ctx, entries, p.InfoHash)
	if retry != nil && held[retry] == p.TorrentID {
		delete(held, retry)
	}
	if retry != nil && len(held) == 0 {
		entries = append([]*entry{retry}, slices.DeleteFunc(entries, func(e *entry) bool { return e == retry })...)
	}
	for _, e := range holdingFirst(entries, held) {
		if !canCheckAccount(ctx, e, held) {
			continue
		}
		if e.config().ID == p.Provider && e != retry {
			continue
		}
		if err := e.blocked(s.now()); err != nil {
			errs = append(errs, err)
			continue
		}
		base := Payload{TorrentID: held[e], Key: p.Key, ReleaseID: p.ReleaseID, InfoHash: p.InfoHash, Magnet: p.Magnet, Private: p.Private, Target: p.Target, Release: p.Release}
		out, err := s.acquireOn(ctx, e, base, renewalFile(p, e.config().Kind), false, len(held) > 1)
		if err == nil {
			e.count(func(st *ProviderStats) { st.LinksRefreshed++ })
			s.savePayload(ctx, out)
			if e != retry {
				s.log.Info("debrid release moved to another provider", "release", p.Release, "provider", displayName(e.config()))
			}
			return out, nil
		}
		if ctx.Err() != nil {
			if errors.Is(err, core.ErrDebridThrottled) {
				return p, err
			}
			return p, ctx.Err()
		}
		note(err)
	}
	joined := errors.Join(errs...)
	if errors.Is(joined, core.ErrDebridThrottled) || errors.Is(joined, ErrProviderMediaRefused) {
		return p, joined
	}
	if errors.Is(joined, core.ErrForegroundOnly) {
		return p, fmt.Errorf("debrid: refresh link for %s: %w (%v)", p.Name(), core.ErrForegroundOnly, joined)
	}
	if joined == nil {
		joined = ErrNoProvider
	}
	switch {
	case missing > 0 && missing+gone == len(errs):
		return p, fmt.Errorf("debrid: %s is gone: %w (%v)", p.Name(), errors.Join(core.ErrArticleMissing, core.ErrOriginalLost), joined)
	case gone > 0 && gone+missing == len(errs):
		return p, fmt.Errorf("debrid: %s: %w: %w", p.Name(), core.ErrOriginalLost, core.ErrNotCached)
	}
	return p, fmt.Errorf("debrid: refresh link for %s: %w (%v)", p.Name(), core.ErrSourceUnavailable, joined)
}

// alternateProvider obtains the same torrent file on another provider after
// a media host refuses connections. It never treats a different signed URL
// on the same host as a change of route.
func (s *Service) alternateProvider(ctx context.Context, p Payload) (Payload, error) {
	entries, err := s.mediaAvailableEntries(s.active())
	if err != nil {
		return p, err
	}
	if !core.IsReleaseHealthCheck(ctx) {
		// Playback may move to another account when the current CDN fails.
		entries = slices.DeleteFunc(entries, func(e *entry) bool { return e.config().ID == p.Provider })
	}
	held := s.accountTorrents(ctx, entries, p.InfoHash)
	for _, e := range holdingFirst(entries, held) {
		if !canCheckAccount(ctx, e, held) {
			continue
		}
		if e.config().ID == p.Provider || p.Kind == config.DebridDebrider && e.config().Kind == p.Kind || e.blocked(s.now()) != nil {
			continue
		}
		base := Payload{TorrentID: held[e], Key: p.Key, ReleaseID: p.ReleaseID, InfoHash: p.InfoHash, Magnet: p.Magnet, Private: p.Private, Target: p.Target, Release: p.Release}
		out, err := s.acquireOn(ctx, e, base, renewalFile(p, e.config().Kind), false, len(held) > 1)
		if err == nil && dialAddr(out.URL) != "" && dialAddr(out.URL) != dialAddr(p.URL) {
			s.savePayload(ctx, out)
			return out, nil
		}
		if ctx.Err() != nil {
			return p, ctx.Err()
		}
	}
	return p, core.ErrSourceUnavailable
}

func (e *entry) find(ctx context.Context, hash string) (string, error) {
	id, err := e.p.Find(ctx, hash)
	key := e.config().APIKey
	scrubProviderError(ctx, &err, key)
	if providerCredentialEcho(key, id) {
		return "", errProviderCredentialEcho
	}
	return id, err
}

func (e *entry) link(ctx context.Context, h Handle) (dl DirectLink, err error) {
	key := e.config().APIKey
	if err := guardProviderURL(key, h.Link, false); err != nil {
		return DirectLink{}, err
	}
	defer func() {
		scrubProviderError(ctx, &err, key)
		if err == nil {
			if err = guardProviderURL(key, dl.URL, true); err != nil {
				dl = DirectLink{}
			}
		}
	}()
	if _, paced := e.p.(pacedProvider); e.api != nil && !paced {
		return e.api.linkRemembered(ctx, h, e.api.now, e.p.Link)
	}
	return e.p.Link(ctx, h)
}

// relink regenerates a link on the payload's own provider.
func (s *Service) relink(ctx context.Context, e *entry, p Payload) (Payload, error) {
	return s.relinkWithValidation(ctx, e, p, nil)
}

func (s *Service) relinkWithValidation(ctx context.Context, e *entry, p Payload, validate func(Payload) error) (Payload, error) {
	parent := ctx
	ctx, finish := e.cachedPlaybackContext(ctx)
	defer finish()
	if err := e.acquire(ctx); err != nil {
		return p, err
	}
	timeout := providerOpTimeout
	if e.config().Kind == config.DebridDebridge {
		timeout = debridgeStreamTimeout
		if s.db != nil && s.clusterNode() != nil {
			hash := p.InfoHash
			if hash == "" {
				hash = p.TorrentID
			}
			ctx = context.WithValue(ctx, keepGuardKey{}, &keepGuard{db: s.db, provider: e.config().ID, hash: hash, provision: core.KeepWork(ctx), log: s.log})
			release, err := s.claimReuse(ctx, e, hash)
			if err != nil {
				e.release()
				return p, err
			}
			defer release()
		}
	}
	lctx, cancel := context.WithTimeout(ctx, timeout)
	lctx = context.WithValue(lctx, diagnosticKey{}, providerDiagnostic{s.log, displayName(e.config()), p.Release, p.InfoHash})
	lctx = withTrackerRedaction(lctx, p.Magnet)
	start := s.now()
	dl, err := e.link(lctx, p.handle())
	scrubProviderError(lctx, &err, e.config().APIKey)
	if err == nil || parent.Err() == nil { // the caller's budget is not a provider failure
		s.observe(e, err)
	}
	cancel()
	e.release()
	if err == nil {
		s.noteLatency(e.config().ID, func(l *Latency) { l.LinkMs = ewma(l.LinkMs, ms(s.now().Sub(start)), l.Samples == 0) })
		// The provider re-signed the link: it stands on the host the
		// provider names, so any replay provenance the payload carried ends
		// right here — and ends before the save, because a stored link is
		// reused verbatim and must not come back wearing the old marker.
		p.URL, p.Expires, p.RefreshAt, p.noCache, p.OnReplayEdge, p.Redirectable = dl.URL, dl.Expires, dl.refreshAt, dl.noCache, false, dl.redirectable
		p.TorBoxTokenHost = dl.torBoxTokenHost
		s.attestProviderLink(e.p, &p)
		e.count(func(st *ProviderStats) { st.LinksRefreshed++ })
		if validate != nil {
			if err := validate(p); err != nil {
				return p, err
			}
		}
		s.savePayload(ctx, p)
		return p, nil
	}
	if errors.Is(err, ErrBlockedFile) {
		e.count(func(st *ProviderStats) { st.Blocked++ })
		return p, err
	}
	if errors.Is(err, ErrBlocked) {
		s.blockedFile(ctx, e, p.InfoHash, p.TorrentID, false, nil)
		return p, err
	}
	return p, err
}

// blockedFile records a file the provider refuses to serve as not cached
// there, so ranking stops promoting it and the next Play skips it without
// API calls. A torrent Ether added for this attempt is removed again when
// remove is set and no node streams from it.
func (s *Service) blockedFile(ctx context.Context, e *entry, hash, torrentID string, remove bool, mayRemove func(context.Context, string) bool) {
	s.rememberBlocked(e, hash)
	if remove && torrentID != "" {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		snap, err := removeProviderItem(rctx, nil, reasonBlockedLink, torrentID, true, mayRemove, e.p.Remove)
		removed := snap.key.Veto == "" && err == nil
		if removed {
			s.forgetTorrent(rctx, e.config().ID, hash)
		}
		cancel()
		s.claimRemoval(e, torrentID, snap, removed)
	}
	s.log.Info("debrid provider blocks file", "provider", displayName(e.config()), "hash", hash)
}

// rememberedAnswers returns e's own remembered answers for hashes, the
// per-account answers acquisition consults (debrid_answers), which outlive
// the discovery memory and a restart: one read for the whole list.
func (e *entry) rememberedAnswers(ctx context.Context, hashes []string) map[string]learnedAnswer {
	if e.api == nil || len(hashes) == 0 {
		return nil
	}
	return e.api.hashAnswers(ctx, hashes, e.api.now())
}

func (e *entry) refusesHash(hash string) bool {
	pace := e.api
	if pace == nil {
		return false
	}
	pace.mu.Lock()
	defer pace.mu.Unlock()
	if pace.learned == nil {
		return false
	}
	a, _ := pace.learned.Peek(answerKey{hash: strings.ToLower(hash)})
	return a.verdict == answerBlockedHash && pace.now().Before(a.expires)
}

func (s *Service) rememberBlocked(e *entry, hash string) {
	e.count(func(st *ProviderStats) { st.Blocked++ })
	if e.api == nil {
		s.markRefused(e.config().ID, hash, blockedHashTTL)
	}
}

// refusal reports an outcome that left nothing downloading on the
// provider: it refused the torrent or its file, or its adds are paused.
func refusal(err error) bool {
	return errors.Is(err, ErrAddRefused) || errors.Is(err, ErrBlocked) || errors.Is(err, ErrTooLarge) || errors.Is(err, errProviderZipped) || errors.Is(err, errAddsPaused)
}

// markRefused remembers, in memory, that the provider refused this hash.
func (s *Service) markRefused(providerID, hash string, ttl time.Duration) {
	s.knownMu.Lock()
	until := time.Time{} // zero: permanent for this service lifetime
	if ttl > 0 {
		until = s.now().Add(ttl)
	}
	s.known[knownKey(providerID, strings.ToLower(hash))] = knownState{refused: true, until: until}
	s.knownMu.Unlock()
}

// refusedFor reports a remembered refusal of the hash by the provider.
func (s *Service) refusedFor(providerID, hash string) bool {
	s.knownMu.Lock()
	k, ok := s.known[knownKey(providerID, strings.ToLower(hash))]
	s.knownMu.Unlock()
	return ok && k.refused && (k.until.IsZero() || s.now().Before(k.until))
}

func (s *Service) forgetTorrent(ctx context.Context, providerID, hash string) {
	if s.db != nil {
		if _, err := s.db.ExecContext(ctx, `UPDATE debrid_torrents SET torrent_id = '' WHERE provider_id = ? AND info_hash = ?`, providerID, strings.ToLower(hash)); err != nil {
			s.log.Debug("debrid: forget torrent", "err", err)
		}
	}
}

// Test checks one provider config for the admin "test" button: the key
// works and the account can use the API.
func (s *Service) Test(ctx context.Context, cfg config.DebridProvider) error {
	cfg = cfg.WithEffectiveBaseURL()
	if !config.DebridKindAllowed(cfg.Kind) {
		return fmt.Errorf("debrid: provider kind %q is not allowed by operator policy", cfg.Kind)
	}
	var p Provider
	var saved *entry
	if cfg.Kind == config.DebridDebridge {
		if e := s.entryByID(cfg.ID); e != nil {
			current := e.config()
			if current.Kind == cfg.Kind && current.APIKey == cfg.APIKey && current.BaseURL == cfg.BaseURL {
				p, saved = e.p, e
			}
		}
	}
	if p == nil {
		var err error
		p, err = s.opts.NewProvider(cfg, s.opts.ProviderOptions)
		if err != nil {
			return err
		}
	}
	a, err := readProviderAccount(ctx, p, cfg.APIKey)
	if saved != nil {
		s.observe(saved, err)
		saved.mu.Lock()
		saved.accountWarning = a.Warning
		saved.mu.Unlock()
		s.notifyChange()
	}
	if err != nil {
		if cfg.Kind != config.DebridDebridge && errors.Is(err, ErrAuth) {
			return fmt.Errorf("%s rejected the API key", displayName(cfg))
		}
		return err
	}
	if a.Warning != "" {
		s.log.Warn("debrid upstreams in cooldown", "provider", displayName(cfg), "detail", a.Warning)
	}
	s.emitAccountQuotaEvents(cfg, a)
	if !a.Premium {
		return fmt.Errorf("%s account has no active premium subscription", cleanDiagnostic(displayName(cfg), cfg.APIKey))
	}
	return nil
}

// SetVault is called during service construction.
func (s *Service) SetVault(v vault.Store) { s.vault = v }
func (s *Service) recordTorrentFiles(ctx context.Context, r core.Release, files []File) {
	if s.vault == nil || len(files) == 0 {
		return
	}
	list := make([]vault.TorrentFile, len(files))
	for i, f := range files {
		list[i] = vault.TorrentFile{Path: f.Path, Size: f.Size}
	}
	write := func(ctx context.Context) {
		_, _ = s.vault.Put(ctx, vault.TorrentRecord(r, list, nil))
	}
	if StagePlayVault(ctx, r.InfoHash, "files", write) {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		write(ctx)
	}()
}
