package newznab

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lane"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("newznab", 17, `ALTER TABLE newznab_budget ADD COLUMN keep_hits INTEGER NOT NULL DEFAULT 0;
ALTER TABLE newznab_budget_leases ADD COLUMN keep_hit INTEGER NOT NULL DEFAULT 0;`)
	store.Register("newznab", 13, `ALTER TABLE newznab_budget ADD COLUMN pending_feed_hits INTEGER NOT NULL DEFAULT 0;`)
	store.Register("newznab", 12, `
CREATE TABLE newznab_budget_leases (
  id TEXT PRIMARY KEY,
  indexer_id TEXT NOT NULL,
  day TEXT NOT NULL,
  kind TEXT NOT NULL,
  feed INTEGER NOT NULL,
  expires_at BIGINT NOT NULL
);
CREATE INDEX newznab_budget_leases_account ON newznab_budget_leases(indexer_id, day, expires_at);
CREATE INDEX newznab_budget_leases_expiry ON newznab_budget_leases(expires_at);
`)
	store.Register("newznab", 11, `
ALTER TABLE newznab_budget ADD COLUMN pending_hits INTEGER NOT NULL DEFAULT 0;
ALTER TABLE newznab_budget ADD COLUMN pending_grabs INTEGER NOT NULL DEFAULT 0;
`)
	store.Register("newznab", 9, `CREATE INDEX newznab_cache_by_indexer_expiry ON newznab_cache(indexer_id,expires_at);`)
	store.Register("newznab", 8, `ALTER TABLE newznab_budget ADD COLUMN feed_hits INTEGER NOT NULL DEFAULT 0;`)
	store.Register("newznab", 7, `
CREATE TABLE newznab_plugin_refs (ref TEXT PRIMARY KEY, descriptor TEXT NOT NULL);
`)
	store.Register("newznab", 6, `
CREATE TABLE newznab_nzb_refusals (
  indexer_id TEXT NOT NULL,
  release_id TEXT NOT NULL,
  retry_at BIGINT NOT NULL,
  PRIMARY KEY (indexer_id, release_id)
);
CREATE INDEX newznab_nzb_refusals_expiry ON newznab_nzb_refusals(retry_at);
`)
	store.Register("newznab", 5, `CREATE TABLE newznab_search_modes (indexer_id TEXT PRIMARY KEY, identity TEXT NOT NULL, mode INTEGER NOT NULL DEFAULT 0, verified INTEGER NOT NULL DEFAULT 0, checked_at INTEGER NOT NULL);`)
	// Version 4 formerly created newznab_feed_modes.
	store.Register("newznab", 4, "SELECT 1;")
	store.Register("newznab", 10, `DROP TABLE IF EXISTS newznab_feed_modes;`)
	// endpoint fingerprints the URL and API key the caps were fetched
	// from: an indexer edited to point elsewhere must not reuse them.
	store.Register("newznab", 3, `ALTER TABLE newznab_caps ADD COLUMN endpoint TEXT NOT NULL DEFAULT '';`)
	store.Register("newznab", 1, `
CREATE TABLE newznab_budget (
  indexer_id TEXT NOT NULL,
  day TEXT NOT NULL,
  hits INTEGER NOT NULL DEFAULT 0,
  grabs INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (indexer_id, day)
);
CREATE TABLE newznab_cache (
  cache_key TEXT PRIMARY KEY,
  indexer_id TEXT NOT NULL,
  results TEXT NOT NULL,
  expires_at INTEGER NOT NULL
);
CREATE INDEX newznab_cache_expires ON newznab_cache(expires_at);
CREATE TABLE newznab_caps (
  indexer_id TEXT PRIMARY KEY,
  caps TEXT NOT NULL,
  fetched_at INTEGER NOT NULL
);`)
}

// ErrMissingDefinition reports a built-in site indexer whose definition is not
// installed on the server.
var ErrMissingDefinition = fmt.Errorf("indexer definition is not installed: %w", core.ErrSourceUnavailable)

// Remaining is the shared indexer status returned by the budget store.
type Remaining = core.IndexerStatus

// indexerHealth is the current availability shown in source diagnostics.
func indexerHealth(enabled, missingDefinition bool, pausedUntil, retryAt, now int64) string {
	switch {
	case !enabled:
		return "disabled"
	case missingDefinition:
		return "missing_definition"
	case pausedUntil > now:
		return "paused"
	case retryAt > now:
		return "rate_limited"
	default:
		return "ok"
	}
}

// Health reports the same availability as the Usage report, without querying usage history.
func (c *Client) Health(ctx context.Context) string {
	now := c.now()
	retryAt, _ := c.rateLimitUntil(ctx)
	return indexerHealth(c.Config().Enabled, c.missingDefinition(), c.br.pausedUntil(now), deadlineSeconds(retryAt), now.Unix())
}

func (c *Client) missingDefinition() bool {
	cfg := c.Config()
	if !cfg.IsBuiltin() {
		return false
	}
	if c.backends == nil {
		return true
	}
	_, err := c.backends(cfg)
	return errors.Is(err, ErrMissingDefinition)
}

func (c *Client) indexerID() string {
	return indexerIDFor(c.Config())
}

func indexerIDFor(cfg config.Indexer) string {
	if cfg.ID != "" {
		return cfg.ID
	}
	return indexerName(cfg)
}

func (c *Client) today() string {
	return c.now().UTC().Format("2006-01-02")
}

type memBudget struct {
	day                                                         string
	hits, grabs, feedHits, keepHits                             int
	pendingHits, pendingGrabs, pendingFeedHits, pendingKeepHits int
}

type budgetSnapshot struct {
	local                     memBudget
	serviceHits, serviceGrabs int
	apiMax, grabMax           int
}

func (b budgetSnapshot) serviceBudget(kind string) (int, int) {
	if kind == "grab" {
		return b.serviceGrabs, b.grabMax
	}
	return b.serviceHits, b.apiMax
}

// counts returns the reservations made today, including those in flight.
func (c *Client) counts(ctx context.Context) (int, int, error) {
	snap, err := c.budgetSnapshot(ctx, c.quotaEndpoint(), c.now())
	return snap.local.hits + snap.local.pendingHits, snap.local.grabs + snap.local.pendingGrabs, err
}

func (b budgetSnapshot) withPending() budgetSnapshot {
	b.local.hits += b.local.pendingHits
	b.local.grabs += b.local.pendingGrabs
	b.local.feedHits += b.local.pendingFeedHits
	b.local.keepHits += b.local.pendingKeepHits
	b.serviceHits += b.local.pendingHits
	b.serviceGrabs += b.local.pendingGrabs
	return b
}

func (c *Client) budgetSnapshot(ctx context.Context, ep quotaEndpoint, now time.Time) (budgetSnapshot, error) {
	if c.db != nil {
		if store.DialectOf(c.db) == store.SQLite {
			return c.cacheWriter.budget.snapshot(ctx, c.db, ep, now.UTC().Format("2006-01-02"), now)
		}
		return readBudgetSnapshot(ctx, c.db, ep, now)
	}
	apiMax, grabMax := c.reportedLimit("hit"), c.reportedLimit("grab")
	c.budgetMu.Lock()
	defer c.budgetMu.Unlock()
	return c.memoryBudgetSnapshot(ep, now.UTC().Format("2006-01-02"), apiMax, grabMax), nil
}

// memoryBudgetSnapshot requires budgetMu.
func (c *Client) memoryBudgetSnapshot(ep quotaEndpoint, day string, apiMax, grabMax int) budgetSnapshot {
	var local memBudget
	if c.mem.day == day {
		local = c.mem
		local.hits -= local.pendingHits
		local.grabs -= local.pendingGrabs
		local.feedHits -= local.pendingFeedHits
	}
	return budgetSnapshot{
		local: local, apiMax: apiMax, grabMax: grabMax,
		serviceHits:  c.memAPIUsage.estimate(ep.fingerprint, day, local.hits),
		serviceGrabs: c.memGrabUsage.estimate(ep.fingerprint, day, local.grabs),
	}
}

type budgetQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readBudgetSnapshot(ctx context.Context, db budgetQueryer, ep quotaEndpoint, now time.Time) (budgetSnapshot, error) {
	return readBudgetSnapshotForDay(ctx, db, ep, now.UTC().Format("2006-01-02"), now)
}

func readBudgetSnapshotForDay(ctx context.Context, db budgetQueryer, ep quotaEndpoint, day string, now time.Time) (budgetSnapshot, error) {
	var snap budgetSnapshot
	// The pending offsets include abandoned charges. Only active lease rows
	// can consume capacity on top of the completed usage below.
	err := db.QueryRowContext(ctx, `
		WITH account(id, endpoint, day) AS (VALUES (CAST(? AS TEXT), CAST(? AS TEXT), CAST(? AS TEXT))),
		active AS (
			SELECT COALESCE(SUM(CASE WHEN p.kind='hit' THEN 1 ELSE 0 END), 0) AS hits,
			       COALESCE(SUM(CASE WHEN p.kind='grab' THEN 1 ELSE 0 END), 0) AS grabs,
			       COALESCE(SUM(p.feed), 0) AS feed_hits, COALESCE(SUM(p.keep_hit),0) AS keep_hits
			FROM newznab_budget_leases p JOIN account q ON p.indexer_id=q.id AND p.day=q.day
			WHERE p.expires_at>?
		)
		SELECT COALESCE(b.hits-b.pending_hits, 0), COALESCE(b.grabs-b.pending_grabs, 0),
		       COALESCE(b.feed_hits-b.pending_feed_hits, 0), p.hits, p.grabs, p.feed_hits, COALESCE(b.keep_hits,0),p.keep_hits,
		       COALESCE(b.hits-b.pending_hits, 0)+COALESCE(a.used-a.local_used, 0),
		       COALESCE(b.grabs-b.pending_grabs, 0)+COALESCE(g.used-g.local_used, 0),
		       COALESCE(l.api_max, 0), COALESCE(l.grab_max, 0)
		FROM account q CROSS JOIN active p
		LEFT JOIN newznab_budget b ON b.indexer_id=q.id AND b.day=q.day
		LEFT JOIN newznab_quota_usage a ON a.indexer_id=q.id AND a.endpoint=q.endpoint AND a.day=q.day AND a.kind='hit'
		LEFT JOIN newznab_quota_usage g ON g.indexer_id=q.id AND g.endpoint=q.endpoint AND g.day=q.day AND g.kind='grab'
		LEFT JOIN newznab_api_limits l ON l.indexer_id=q.id AND l.endpoint=q.endpoint`, ep.id, ep.fingerprint, day, now.UnixNano()).
		Scan(&snap.local.hits, &snap.local.grabs, &snap.local.feedHits, &snap.local.pendingHits, &snap.local.pendingGrabs, &snap.local.pendingFeedHits, &snap.local.keepHits, &snap.local.pendingKeepHits,
			&snap.serviceHits, &snap.serviceGrabs, &snap.apiMax, &snap.grabMax)
	return snap, err
}

type budgetCeiling struct {
	metric string
	limit  int
}

type budgetCeilings [3]budgetCeiling

func requestCeilings(kind string, limit, totalLimit, feedLimit int) budgetCeilings {
	column := "hits"
	if kind == "grab" {
		column = "grabs"
	}
	return budgetCeilings{
		{column, limit},
		{"combined", totalLimit},
		{"feed", feedLimit},
	}
}

func (b budgetCeiling) used(counts memBudget) int {
	switch b.metric {
	case "hits":
		return counts.hits
	case "grabs":
		return counts.grabs
	case "feed":
		return counts.feedHits
	default:
		return counts.hits + counts.grabs
	}
}

func (bs budgetCeilings) exhausted(counts memBudget) (budgetCeiling, bool) {
	for _, b := range bs {
		if b.limit > 0 && b.used(counts) >= b.limit {
			return b, true
		}
	}
	return budgetCeiling{}, false
}

func (bs budgetCeilings) remaining(counts memBudget) int {
	left := -1
	for _, b := range bs {
		if b.limit > 0 {
			next := max(0, b.limit-b.used(counts))
			if left < 0 || next < left {
				left = next
			}
		}
	}
	return left
}

// budgetLimits returns the owner's per-kind and combined caps. The
// service's separate allowances are checked against its own usage below.
func (c *Client) budgetLimits(ctx context.Context, kind string) (limit, totalLimit int, background bool, err error) {
	cfg := c.Config()
	if kind == "grab" {
		limit = cfg.DailyGrabs
	}
	totalLimit = cfg.DailyLimit
	if cfg.UnlimitedDailyLimit {
		totalLimit = 0
	}
	background = backgroundSearch(ctx)
	if _, wasBackground, caps := capsRequest(ctx); caps {
		background = wasBackground
	}
	if err := c.speculativeRoom(ctx, kind); err != nil {
		return 0, 0, background, err
	}
	if background && !cfg.UnlimitedDailyLimit {
		// Leave room for foreground work in the owner's combined cap.
		// A service's search limit cannot ration its download allowance.
		if totalLimit == 0 && c.reportedLimit(kind) == 0 {
			totalLimit = config.AssumedDailyLimit
		}
		pct := 100 - max(20, core.ForegroundReserve(ctx))
		scaled := backgroundCap(totalLimit, pct, true)
		kindCap := backgroundCap(limit, pct, false)
		if (totalLimit > 0 && scaled <= 0) || (limit > 0 && kindCap <= 0) {
			err := fmt.Errorf("%w: %w: %w", errLocalBudget, errSpeculativeShare, core.ErrBudgetExhausted)
			if keepFlight(ctx) {
				// The limit leaves background work nothing on any day.
				err = &core.KeepPolicyError{Kind: core.KeepCoverageSourceLimit, Err: err}
			}
			return 0, 0, background, err
		}
		totalLimit, limit = scaled, kindCap
	}
	return limit, totalLimit, background, nil
}

func backgroundCap(limit, percent int, keepTwo bool) int {
	if keepTwo && limit > 0 {
		return min(limit-2, int(int64(limit)*int64(percent)/100))
	}
	return int(int64(limit) * int64(percent) / 100)
}

// backgroundBudgetRefusal reports whether a background request would be
// refused before it can claim a departure from the pacer.
func (c *Client) backgroundBudgetRefusal(ctx context.Context, kind string) error {
	if !backgroundSearch(ctx) {
		return nil
	}
	if err := c.accountCooldown(ctx); err != nil {
		return err
	}
	limit, totalLimit, _, err := c.budgetLimits(ctx, kind)
	if err != nil {
		return err
	}
	cfg := c.Config()
	if cfg.UnlimitedDailyLimit && limit == 0 {
		return nil
	}
	snap, err := c.budgetSnapshot(ctx, c.quotaEndpoint(), c.now())
	if err != nil {
		return nil // reserve decides
	}
	used, serviceLimit := snap.serviceBudget(kind)
	serviceSpent := !cfg.UnlimitedDailyLimit && serviceLimit > 0 &&
		used >= backgroundCap(serviceLimit, 100-max(20, core.ForegroundReserve(ctx)), kind == "hit")
	_, personalSpent := requestCeilings(kind, limit, totalLimit, 0).exhausted(snap.local)
	if serviceSpent || personalSpent {
		return c.keepShareRefusal(ctx, kind, snap, fmt.Errorf("indexer %q %s budget: %w: %w: %w", c.Name(), kind, errLocalBudget, errSpeculativeShare, core.ErrBudgetExhausted))
	}
	return nil
}

// keepShareRefusal marks a budget refusal of a Keep request that playback
// would not meet (only Keep's half, or the background allowance it is
// counted in, is spent) as a spent Keep share, free again on the next
// budget day. Other refusals are returned unchanged.
func (c *Client) keepShareRefusal(ctx context.Context, kind string, snap budgetSnapshot, err error) error {
	if !keepFlight(ctx) {
		return err
	}
	cfg := c.Config()
	limit, total := 0, cfg.DailyLimit
	if kind == "grab" {
		limit = cfg.DailyGrabs
	}
	if cfg.UnlimitedDailyLimit {
		total = 0
	}
	if _, whole := requestCeilings(kind, limit, total, 0).exhausted(snap.local); whole {
		return err
	}
	if used, cap := snap.serviceBudget(kind); !cfg.UnlimitedDailyLimit && cap > 0 && used >= cap {
		return err
	}
	return &core.KeepShareError{Kind: core.KeepCoverageIndexerShare, Until: nextBudgetDay(c.now()), Err: err}
}

// PendingHit lets a backend with its own site delay release a provisional
// charge if playback overtakes it and it never hands off the request.
type PendingHit struct {
	Sent   bool
	finish func(bool) error
}
type pendingHitKey struct{}

func (h *PendingHit) Context(ctx context.Context) context.Context {
	return context.WithValue(ctx, pendingHitKey{}, h)
}
func (h *PendingHit) Settle() error {
	if h.finish == nil {
		return nil
	}
	finish := h.finish
	h.finish = nil
	return finish(h.Sent)
}

// reserve spends a request for a backend that owns its transport.
func (c *Client) reserve(ctx context.Context, kind string) error {
	if keepFlight(ctx) && kind == "hit" {
		if h, _ := ctx.Value(pendingHitKey{}).(*PendingHit); h != nil {
			finish, err := c.reserveRequest(ctx, kind, defaultBudgetLeaseTimeout)
			h.finish = finish
			return err
		}
	}
	finish, err := reserveBudget(c, ctx, kind, 0)
	if err != nil {
		return err
	}
	return finish(true)
}

func (c *Client) reserveRequest(ctx context.Context, kind string, timeout time.Duration) (func(sent bool) error, error) {
	return reserveBudget(c, ctx, kind, timeout)
}

// Give lease contention its own identity while preserving the host-busy error.
var errBudgetLeaseHeld = fmt.Errorf("%w", core.ErrIndexerHostBusy)

// backgroundCategoryHitKey authorizes a search hit for the client whose
// category backend opted in. The normal background budgets still apply.
type backgroundCategoryHitKey struct{}

// reserveBudget is the shared ceiling gate for backend and guarded HTTP
// requests. It claims a slot atomically across nodes. Guarded HTTP returns
// the slot if the request never went out.
func reserveBudget(c *Client, ctx context.Context, kind string, timeout time.Duration) (func(sent bool) error, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	caller := ctx
	if capsCaller, _, caps := capsRequest(ctx); caps {
		caller = capsCaller
	}
	backgroundCategoryHit := kind == "hit" && caller.Value(backgroundCategoryHitKey{}) == c &&
		!core.ExplicitCachedIndexerSearch(caller)
	nextEpisodeGrab := kind == "grab" && core.NextEpisodeDownload(caller)
	if core.WarmingUsesKnownSources(caller) && !backgroundCategoryHit && !nextEpisodeGrab {
		return nil, core.ErrForegroundOnly
	}
	manual := core.IndexerPurpose(ctx) == core.IndexerPurposeTest
	if !manual {
		if until, err := c.rateLimitUntil(ctx); err != nil {
			return nil, err
		} else if blocked := c.cooldownError(until); blocked != nil {
			c.reportThrottleImpact(ctx, until)
			return nil, blocked
		}
	}
	cfg := c.Config()
	var limit, totalLimit int
	var background bool
	var err error
	if !manual {
		limit, totalLimit, background, err = c.budgetLimits(ctx, kind)
	}
	lane.Shadow(lane.SiteCeiling, indexerLane(ctx), lane.Ceiling, lane.Indexer, lane.Bool(background))
	if err != nil {
		return nil, err
	}
	feed := kind == "hit" && core.IndexerPurpose(ctx) == core.IndexerPurposeFeed
	settle := func(int64) {}
	if !manual {
		settle, err = core.ReserveBackground(ctx, kind, c.indexerID(), 1)
	}
	if err != nil {
		if errors.Is(err, core.ErrBudgetExhausted) {
			return nil, fmt.Errorf("%w: %w: %w", errLocalBudget, errSpeculativeShare, err)
		}
		return nil, err
	}
	reserved := false
	defer func() {
		if !reserved {
			settle(0)
		}
	}()
	name := indexerName(cfg)
	budgetError := func() error {
		if background {
			return fmt.Errorf("indexer %q %s budget: %w: %w: %w", name, kind, errLocalBudget, errSpeculativeShare, core.ErrBudgetExhausted)
		}
		return fmt.Errorf("indexer %q %s budget: %w: %w", name, kind, errLocalBudget, core.ErrBudgetExhausted)
	}
	feedLimit := 0
	if feed && !cfg.UnlimitedDailyLimit {
		feedLimit = maxDailyFeedHits
	}
	ceilings := requestCeilings(kind, limit, totalLimit, feedLimit)
	at := c.now()
	day := at.UTC().Format("2006-01-02")
	ep := quotaEndpoint{id: indexerIDFor(cfg), fingerprint: capsEndpointFor(cfg)}
	pct := 100 - max(20, core.ForegroundReserve(ctx))
	var refusedBound budgetCeiling
	var refusedUsed int
	check := func(snap budgetSnapshot) error {
		refused := func(b budgetSnapshot) (budgetCeiling, int, bool) {
			if keepFlight(ctx) && kind == "hit" && !cfg.UnlimitedDailyLimit {
				daily := lowerLimit(cfg.DailyLimit, b.apiMax)
				if daily == 0 {
					daily = config.AssumedDailyLimit
				}
				if b.local.keepHits >= daily/2 {
					return budgetCeiling{metric: "hits", limit: daily / 2}, b.local.keepHits, true
				}
			}
			if bound, exhausted := ceilings.exhausted(b.local); exhausted {
				return bound, bound.used(b.local), true
			}
			used, cap := b.serviceBudget(kind)
			if !manual && !cfg.UnlimitedDailyLimit && cap > 0 {
				if background {
					cap = backgroundCap(cap, pct, kind == "hit")
				}
				if used >= cap {
					return budgetCeiling{metric: ceilings[0].metric, limit: cap}, used, true
				}
			}
			return budgetCeiling{}, 0, false
		}
		if bound, used, exhausted := refused(snap); exhausted {
			refusedBound, refusedUsed = bound, used
			return c.keepShareRefusal(ctx, kind, snap, budgetError())
		}
		if _, _, held := refused(snap.withPending()); held {
			// Another request holds the last slot. A cancellation or expired
			// lease can free it before midnight.
			return fmt.Errorf("indexer %q: %w", name, errBudgetLeaseHeld)
		}
		return nil
	}
	var finish func(bool) (bool, error)
	claimCtx := ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		claimCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	for delay := 10 * time.Millisecond; ; delay = min(2*delay, 250*time.Millisecond) {
		if c.db == nil {
			finish, err = c.reserveMemoryBudget(ep, day, kind, feed, timeout > 0, keepFlight(ctx) && kind == "hit", check)
		} else {
			sqlitePlayback := c.playbackAccounting(ctx) && store.DialectOf(c.db) == store.SQLite
			dbCtx, cancel := claimCtx, func() {}
			if sqlitePlayback {
				dbCtx, cancel = context.WithTimeout(store.WithoutSQLiteWriterWait(claimCtx), 250*time.Millisecond)
			}
			finish, err = c.reserveDBBudget(dbCtx, ep, day, kind, feed, timeout, check)
			cancel()
			if sqlitePlayback && claimCtx.Err() == nil && store.IsWriteContention(err) {
				finish, err = c.cacheWriter.budget.reserve(claimCtx, c.db, ep, day, kind, feed, at, check)
			}
		}
		if timeout <= 0 || !errors.Is(err, errBudgetLeaseHeld) {
			break
		}
		// Keep the original availability receipt while waiting. The holder
		// may return the slot, or spend it and make the refusal definitive.
		timer := time.NewTimer(delay)
		select {
		case <-claimCtx.Done():
			timer.Stop()
		case <-timer.C:
		}
		if claimCtx.Err() != nil {
			if ctx.Err() != nil {
				err = ctx.Err()
			}
			break
		}
		at = c.now()
		day = at.UTC().Format("2006-01-02")
	}
	if err != nil {
		if !background && refusedBound.limit > 0 && errors.Is(err, core.ErrBudgetExhausted) {
			c.emitBudgetExhausted(day, refusedBound.metric, refusedUsed, refusedBound.limit)
		}
		return nil, err
	}
	reserved = true
	return func(sent bool) error {
		billed, err := finish(sent)
		if !sent {
			settle(0)
			return err
		}
		core.RecordBackgroundSpend(ctx, kind, c.Name(), 1)
		if err != nil && c.playbackAccounting(ctx) && store.IsWriteContention(err) {
			// The queued settlement keeps the charge; count the request now.
			c.recordUsage(ctx, kind, ep.id, day, at)
		}
		if err != nil || !billed {
			return err
		}
		c.recordUsage(ctx, kind, ep.id, day, at)
		if !background && !manual && c.events != nil {
			warn := func(ctx context.Context) error {
				wctx, cancel := context.WithTimeout(ctx, learnedLimitsTimeout)
				defer cancel()
				if snap, err := c.budgetSnapshot(wctx, ep, at); err == nil {
					for _, bound := range ceilings {
						c.emitBudgetWarning(day, bound.metric, bound.used(snap.local), bound.limit)
					}
					if !cfg.UnlimitedDailyLimit {
						used, cap := snap.serviceBudget(kind)
						c.emitBudgetWarning(day, ceilings[0].metric, used, cap)
					}
				}
				return nil
			}
			if c.playbackAccounting(ctx) {
				c.queueUsageJob(warn)
			} else {
				_ = warn(context.Background())
			}
		}
		return nil
	}, nil
}

func (c *Client) reserveMemoryBudget(ep quotaEndpoint, day, kind string, feed, pending, keep bool, check func(budgetSnapshot) error) (func(bool) (bool, error), error) {
	apiMax, grabMax := c.reportedLimit("hit"), c.reportedLimit("grab")
	c.budgetMu.Lock()
	defer c.budgetMu.Unlock()
	if c.mem.day != day {
		c.mem = memBudget{day: day}
	}
	if err := check(c.memoryBudgetSnapshot(ep, day, apiMax, grabMax)); err != nil {
		return nil, err
	}
	used, held := &c.mem.hits, &c.mem.pendingHits
	if kind == "grab" {
		used, held = &c.mem.grabs, &c.mem.pendingGrabs
	}
	*used++
	if keep {
		if pending {
			c.mem.pendingKeepHits++
		} else {
			c.mem.keepHits++
		}
	}
	if feed {
		c.mem.feedHits++
	}
	if !pending {
		return func(sent bool) (bool, error) { return sent, nil }, nil
	}
	*held++
	if feed {
		c.mem.pendingFeedHits++
	}
	return func(sent bool) (bool, error) {
		c.budgetMu.Lock()
		defer c.budgetMu.Unlock()
		if c.mem.day != day {
			return false, nil
		}
		*held--
		if keep {
			c.mem.pendingKeepHits--
			if sent {
				c.mem.keepHits++
			}
		}
		if !sent {
			*used--
		}
		if feed {
			c.mem.pendingFeedHits--
			if !sent {
				c.mem.feedHits--
			}
		}
		return sent, nil
	}, nil
}

// Remaining returns today's budget state.
func (c *Client) Remaining(ctx context.Context) (Remaining, error) {
	r, _, err := c.remaining(ctx, true)
	return r, err
}

func (c *Client) remaining(ctx context.Context, includePending bool) (Remaining, time.Time, error) {
	cfg := c.Config()
	now := c.now()
	day := now.UTC().Format("2006-01-02")
	snap, err := c.budgetSnapshot(ctx, c.quotaEndpoint(), now)
	hits, grabs := snap.local.hits, snap.local.grabs
	if includePending {
		snap = snap.withPending()
	}
	r := Remaining{
		ID: cfg.ID, Indexer: indexerName(cfg), Day: day,
		HitsUsed: hits, HitsRemaining: -1,
		UnlimitedDailyLimit: cfg.UnlimitedDailyLimit,
		GrabsUsed:           grabs, GrabsRemaining: -1,
		PausedUntil:       c.br.pausedUntil(now),
		MissingDefinition: c.missingDefinition(),
		Enabled:           cfg.Enabled, Torrent: cfg.IsTorrent(),
	}
	combinedLimit := cfg.DailyLimit
	if cfg.UnlimitedDailyLimit {
		combinedLimit, snap.apiMax, snap.grabMax = 0, 0, 0
	}
	r.HitsLimit = lowerLimit(combinedLimit, snap.apiMax)
	r.GrabsLimit = lowerLimit(cfg.DailyGrabs, snap.grabMax)
	r.HitsRemaining = requestCeilings("hit", 0, combinedLimit, 0).remaining(snap.local)
	r.GrabsRemaining = requestCeilings("grab", cfg.DailyGrabs, combinedLimit, 0).remaining(snap.local)
	if snap.apiMax > 0 {
		r.HitsRemaining = lowerRemaining(r.HitsRemaining, snap.apiMax-snap.serviceHits)
	}
	if snap.grabMax > 0 {
		r.GrabsRemaining = lowerRemaining(r.GrabsRemaining, snap.grabMax-snap.serviceGrabs)
	}
	until, rateErr := c.rateLimitUntil(ctx)
	if err == nil {
		err = rateErr
	}
	if now.Before(until) {
		r.RetryAt = deadlineSeconds(until)
	}
	return r, until, err
}

func lowerRemaining(current, other int) int {
	if current < 0 {
		return max(0, other)
	}
	return min(current, max(0, other))
}

// Exhausted reports whether either daily budget is spent.
func (c *Client) Exhausted(ctx context.Context) bool {
	r, deadline, err := c.remaining(ctx, true)
	return err == nil && (r.HitsRemaining == 0 || r.GrabsRemaining == 0 || c.now().Before(deadline))
}

// searchExhausted reports whether the daily search quota is spent or a
// service pause holds the indexer, and when both have cleared: the next
// UTC day for a spent quota, the pause's end for a pause.
func (c *Client) searchExhausted(ctx context.Context) (time.Time, bool) {
	r, deadline, err := c.remaining(ctx, false)
	if err != nil {
		return time.Time{}, false
	}
	now := c.now()
	var until time.Time
	if r.HitsRemaining == 0 {
		until = nextBudgetDay(now)
	}
	if now.Before(deadline) {
		until = later(until, deadline)
	}
	return until, !until.IsZero()
}

// --- result cache ---

type memCacheEntry struct {
	results []core.Release
	private []string
	expires time.Time
}

func (c *Client) ttl() time.Duration {
	c.cfgMu.RLock()
	defer c.cfgMu.RUnlock()
	return c.cacheTTL
}

// cacheGet answers from the result cache and notes the private hashes
// stored with the results in ctx (core.NotePrivateHashes).
func (c *Client) cacheGet(ctx context.Context, key string) ([]core.Release, bool) {
	if c.ttl() <= 0 {
		return nil, false
	}
	now := c.now()
	if c.db == nil {
		c.cacheMu.RLock()
		defer c.cacheMu.RUnlock()
		e, ok := c.memCache[key]
		if !ok || now.After(e.expires) || len(e.results) == 0 && (core.KeepWork(ctx) || c.emptyTooOldForPlay(ctx, e.expires)) {
			return nil, false
		}
		core.NotePrivateHashes(ctx, e.private)
		return c.bindReleases(e.results), true
	}
	if job := c.cacheWriter.lookup(key, now); job != nil {
		// A pending empty playback answer also supersedes older rows on disk.
		if len(job.results) == 0 && (core.KeepWork(ctx) || c.emptyTooOldForPlay(ctx, job.expires)) {
			return nil, false
		}
		if rels, ok := c.readSearchWrite(ctx, job); ok {
			return rels, true
		}
	}
	var raw string
	var expires int64
	err := c.db.QueryRowContext(ctx, `SELECT `+searchCacheResultsSQL+`,expires_at FROM newznab_cache WHERE cache_key=? AND indexer_id=? AND expires_at>=?`,
		key, c.indexerID(), now.Unix()).Scan(&raw, &expires)
	if err != nil {
		return nil, false
	}
	rels, private, ok := c.decodeCachedPrivate(raw)
	if len(rels) == 0 && (core.KeepWork(ctx) || c.emptyTooOldForPlay(ctx, time.Unix(expires, 0))) {
		return nil, false
	}
	if ok {
		core.NotePrivateHashes(ctx, private)
	}
	return rels, ok
}

func (c *Client) readSearchWrite(ctx context.Context, job *searchCacheWrite) ([]core.Release, bool) {
	cfg := c.Config()
	if job.indexer != indexerIDFor(cfg) || job.identity != searchIdentity(cfg) {
		return nil, false
	}
	core.NotePrivateHashes(ctx, job.private)
	return c.bindReleases(searchCacheSnapshot(job.results)), true
}

// emptySearchCacheTTL bounds how long a 0-result indexer search is cached, so
// an episode checked at 8 PM before its upload is re-searched once it drops.
const emptySearchCacheTTL = 3 * time.Minute

// emptyPlayAge is how old an empty answer may be to answer a Play somebody
// is waiting on, when the search names no release date (a plugin's search).
// Dated searches have the resolver's own rule for asking again.
const emptyPlayAge = time.Minute

func (c *Client) emptyTooOldForPlay(ctx context.Context, expires time.Time) bool {
	if !core.AttendedPlay(ctx) || !cacheAge(ctx).IsZero() {
		return false
	}
	return c.now().After(expires.Add(emptyPlayAge - min(c.ttl(), emptySearchCacheTTL)))
}

// cachePut stores results with the private hashes ctx's record holds
// (core.PrivateHashes), which a de-duplication may have dropped from them.
func (c *Client) cachePut(ctx context.Context, key string, results []core.Release) {
	// A plugin can return a different answer for playback. Even an
	// empty Keep result must not suppress a later foreground request.
	if core.KeepWork(ctx) && (len(results) == 0 || ctx.Err() != nil || core.SearchCoverageFrom(ctx).Incomplete() ||
		c.Config().UsesBackend() && c.backendDependsOnPurpose(ctx)) {
		return
	}
	results = c.bindReleases(results)
	private := core.PrivateHashesFrom(ctx).Hashes()
	// The owner's "Remember searches for" is a hard cap: age may only shorten it.
	ttl := min(searchCacheTTL(c.ttl(), cacheAge(ctx), c.now(), len(results) == 0), c.ttl())
	if ttl <= 0 {
		return
	}
	exp := c.now().Add(ttl)
	if c.db == nil {
		c.cacheMu.Lock()
		defer c.cacheMu.Unlock()
		if c.memCache == nil {
			c.memCache = map[string]memCacheEntry{}
		}
		c.memCache[key] = memCacheEntry{results: append([]core.Release(nil), results...), private: private, expires: exp}
		return
	}
	if !cacheableSearch(results) {
		return
	}
	cfg := c.Config()
	c.cacheWriter.put(&searchCacheWrite{client: c, cfg: cfg, indexer: indexerIDFor(cfg), identity: searchIdentity(cfg),
		key: key, results: searchCacheSnapshot(results), private: private, keys: c.identityKeys(), expires: exp, elapsedExpiry: time.Now().Add(ttl)})
}

// --- caps cache ---

func (c *Client) capsFromDB(ctx context.Context, endpoint string) (*Caps, bool) {
	if c.db == nil {
		return nil, false
	}
	var raw string
	var at int64
	if err := c.db.QueryRowContext(ctx, `SELECT caps, fetched_at FROM newznab_caps WHERE indexer_id=? AND endpoint=?`, c.indexerID(), endpoint).Scan(&raw, &at); err != nil {
		return nil, false
	}
	if c.now().Sub(time.Unix(at, 0)) > 24*time.Hour {
		return nil, false
	}
	var caps Caps
	if json.Unmarshal([]byte(raw), &caps) != nil {
		return nil, false
	}
	return &caps, true
}

func (c *Client) capsToDB(ctx context.Context, caps *Caps, endpoint string) {
	if c.db == nil || caps == nil {
		return
	}
	raw, err := json.Marshal(caps)
	if err != nil {
		return
	}
	id, at := c.indexerID(), c.now().Unix()
	c.saveOptional(ctx, func(ctx context.Context) error {
		_, err := c.db.ExecContext(ctx,
			`INSERT INTO newznab_caps(indexer_id, caps, fetched_at, endpoint) VALUES (?,?,?,?)
			 ON CONFLICT(indexer_id) DO UPDATE SET caps=excluded.caps, fetched_at=excluded.fetched_at, endpoint=excluded.endpoint
			 WHERE newznab_caps.fetched_at <= excluded.fetched_at`, id, string(raw), at, endpoint)
		return err
	})
}
