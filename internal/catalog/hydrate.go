package catalog

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Reads never wait on TMDB for long. A title whose details are stored but
// stale is served at once and refreshed behind the read; a title with no
// details yet waits at most hydrateWait while the fetch carries on detached,
// so its result still lands in the mirror for the next read. Refreshes are
// deduplicated per key and bounded in number.
const (
	hydrateWait  = 2 * time.Second
	hydrateLimit = 16
	// seasonLoadLimit bounds the series whose seasons load at once. One load
	// fetches up to seasonLoads seasons at a time, each in a slot of
	// hydrateLimit, so two leave some free for other titles.
	seasonLoadLimit = 2
	// seasonLoadQueue bounds the opened series that load or wait for a place.
	seasonLoadQueue = 64
	hydrateBudget   = 45 * time.Second
)

// errHydrating covers both a running refresh and an unavailable refresh slot.
var errHydrating = fmt.Errorf("%w: metadata refresh incomplete", core.ErrNotAvailable)

type hydration struct {
	done        chan struct{}
	published   chan struct{}
	publishOnce sync.Once
	val         any
	err         error
}

// hydrate runs fetch for refreshKey detached from ctx's cancellation (it keeps
// ctx's values) and waits for it at most wait. wait <= 0 starts the refresh
// if a slot is free and returns errHydrating at once. A caller that must wait
// also waits, within the same bound, for one of the hydrateLimit slots. A
// failed fetch is remembered with noteRefreshMiss, as a synchronous fetch was.
func (c *Catalog) hydrate(ctx context.Context, refreshKey string, wait time.Duration, fetch func(context.Context) error) error {
	_, err := c.hydrateValue(ctx, refreshKey, wait, func(ctx context.Context) (any, error) { return nil, fetch(ctx) })
	return err
}

// hydrateValue is hydrate for a fetch whose result every waiter shares.
func (c *Catalog) hydrateValue(ctx context.Context, refreshKey string, wait time.Duration, fetch func(context.Context) (any, error)) (any, error) {
	// A reader with something to show asks without a wait. One that asked for a
	// wait needs the result, even when its response policy allows it none.
	needed := wait > 0
	if budget, ok := ctx.Value(waitBudgetKey{}).(*waitBudget); ok && wait > 0 {
		wait = min(wait, time.Duration(budget.remaining.Load()))
		if wait > 0 {
			start := time.Now()
			defer func() { budget.remaining.Add(-int64(time.Since(start))) }()
		}
	}
	var deadline <-chan time.Time
	if wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		deadline = timer.C
	}
	h := c.startHydration(ctx, refreshKey, needed, wait > 0, deadline, fetch)
	if h == nil || wait <= 0 {
		return nil, errHydrating
	}
	strict := scheduleRefresh(ctx)
	published := h.published
	// Cold readers use waitForPublication to return at the primary commit.
	// Let ordinary show reads finish the flight within their short budget so
	// a later refresh does not join a flight that has already published.
	if strict || strings.HasPrefix(refreshKey, "show:") {
		published = nil
	}
	select {
	case <-published:
		return nil, nil
	case <-h.done:
		if !strict && h.isPublished() {
			return nil, nil
		}
		return h.val, h.err
	case <-deadline:
		if !strict && h.isPublished() {
			return nil, nil
		}
		return nil, errHydrating
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// waitForPublication joins the flight without spending a browse allowance.
func (c *Catalog) waitForPublication(ctx context.Context, refreshKey string, fetch func(context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return core.DuringPublicationWait(ctx, func() error {
		wait, cancel := context.WithTimeout(ctx, core.ColdPublicationWait(ctx))
		defer cancel()
		h := c.startHydration(wait, refreshKey, true, true, nil, func(bg context.Context) (any, error) {
			return nil, fetch(bg)
		})
		if h == nil {
			return coldPublicationError(wait.Err())
		}
		return waitForHydration(wait, h)
	})
}

// A required canonical TV read waits for the committed snapshot or caller
// cancellation. The same finite set of slots also serves background reads.
func (c *Catalog) waitForTVPublication(ctx context.Context, refreshKey string, fetch func(context.Context) error) error {
	return core.DuringPublicationWait(ctx, func() error {
		h := c.startHydration(ctx, refreshKey, true, true, nil, func(bg context.Context) (any, error) {
			return nil, fetch(bg)
		})
		if h == nil {
			if err := ctx.Err(); err != nil {
				return err
			}
			if c.hydrationHold.held.Load() {
				return errHydrating
			}
			return context.Canceled
		}
		err := waitForHydration(ctx, h)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	})
}

// awaitHydrationValue is hydrateValue for a reader that waits for the
// lookup's own answer. fetch bounds its provider request itself, but it can
// stand long before and after that, while a catalogue sync has all places or
// the database is being rebuilt. So the search waits searchProviderWait at most
// and answers with what it has. The lookup goes on for the next search.
func (c *Catalog) awaitHydrationValue(ctx context.Context, refreshKey string, fetch func(context.Context) (any, error)) (any, error) {
	patience := time.NewTimer(searchPatience(ctx))
	defer patience.Stop()
	h := c.startHydration(ctx, refreshKey, true, true, patience.C, fetch)
	if h == nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, errHydrating
	}
	select {
	case <-h.done:
		return h.val, h.err
	case <-patience.C:
		return nil, errHydrating
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// searchPatience is how much longer this search may wait for the provider. All
// its waits share one end.
func searchPatience(ctx context.Context) time.Duration {
	end := time.Now().Add(searchProviderWait)
	if memo := core.SearchMemoFrom(ctx); memo != nil {
		if first, ok := memo.LoadOrStore("provider-wait-end", end).(time.Time); ok {
			end = first
		}
	}
	return max(0, time.Until(end))
}

// A waiter deadline is pending only while the requested job still owns work.
func waitForHydration(ctx context.Context, h *hydration) error {
	select {
	case <-h.published:
		return nil
	case <-h.done:
	case <-ctx.Done():
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return ctx.Err()
		}
		if h.isPublished() {
			return nil
		}
		select {
		case <-h.done:
		default:
			return fmt.Errorf("%w: %w", core.ErrDetailPending, ctx.Err())
		}
	}
	if h.isPublished() {
		return nil
	}
	return h.err
}

func coldPublicationError(err error) error {
	switch {
	case err == nil:
		return core.ErrNotAvailable
	case errors.Is(err, core.ErrDetailPending), errors.Is(err, core.ErrNotFound), errors.Is(err, context.Canceled), errors.Is(err, core.ErrNotAvailable):
		return err
	default:
		return fmt.Errorf("%w: %w", core.ErrNotAvailable, err)
	}
}

func (h *hydration) isPublished() bool {
	if h == nil {
		return false
	}
	select {
	case <-h.published:
		return true
	default:
		return false
	}
}

type hydrationPublicationKey struct{}

// signalHydrationPublication releases explicit readers as soon as the
// requested snapshot commits, even if optional writes remain in flight.
func signalHydrationPublication(ctx context.Context) {
	if h, ok := ctx.Value(hydrationPublicationKey{}).(*hydration); ok {
		h.publishOnce.Do(func() { close(h.published) })
	}
}

// startHydration joins the running refresh of refreshKey or starts one in a
// free slot. It returns nil when no slot came free in time. needed says that
// somebody's page lacks the result; block, that the caller waits here for it.
func (c *Catalog) startHydration(ctx context.Context, refreshKey string, needed, block bool, deadline <-chan time.Time, fetch func(context.Context) (any, error)) *hydration {
	if c.hydrationRefused(refreshKey) {
		return nil
	}
	c.hydrateMu.Lock()
	for {
		if h := c.hydrating[refreshKey]; h != nil {
			c.hydrateMu.Unlock()
			return h
		}
		if len(c.hydrating) < hydrateLimit {
			break
		}
		if !block {
			c.hydrateMu.Unlock()
			return nil
		}
		if c.hydrationChanged == nil {
			c.hydrationChanged = make(chan struct{})
		}
		changed := c.hydrationChanged
		c.hydrateMu.Unlock()
		select {
		case <-changed:
			c.hydrateMu.Lock()
		case <-deadline:
			return nil
		case <-ctx.Done():
			return nil
		}
	}
	if ctx.Err() != nil || !c.beginBackground() {
		c.hydrateMu.Unlock()
		return nil
	}
	if c.hydrating == nil {
		c.hydrating = make(map[string]*hydration)
	}
	h := &hydration{done: make(chan struct{}), published: make(chan struct{})}
	c.hydrating[refreshKey] = h
	c.signalHydrationChangeLocked()
	c.hydrateMu.Unlock()
	bg := context.WithoutCancel(ctx)
	if deferred, _ := ctx.Value(deferAiredCountsKey{}).(bool); deferred {
		bg = ctx
	}
	bg = core.WithoutPublicationWaitScope(bg)
	if !block || noReadWait(ctx) {
		// Publish through the background hydration worker even when an
		// explicit cold page waits briefly for its first stored snapshot.
		bg = store.WithoutCatalogueRead(store.DetachQueryStats(bg))
	}
	var cancel context.CancelFunc
	canonicalTV := strings.HasPrefix(refreshKey, "show:") ||
		(strings.HasPrefix(refreshKey, "season:") && !strings.HasSuffix(refreshKey, ":credits"))
	if canonicalTV {
		// A required reader can join any TV flight, even one admitted by
		// a browse. Keep its publication alive until completion or shutdown.
		bg, cancel = c.publicationLifecycleContext(ctx)
		bg = context.WithValue(bg, hydrationPublicationKey{}, h)
	} else if strings.HasPrefix(refreshKey, "order-manifest:") || strings.HasPrefix(refreshKey, "order-season:") {
		bg, cancel = c.publicationContext(ctx)
		bg = context.WithValue(bg, hydrationPublicationKey{}, h)
	} else {
		// The budget bounds the provider requests; the refresh's catalogue
		// writes run to their commit (withProviderBudget), ended only by
		// shutdown.
		life, stopLife := c.shutdownContext(bg)
		var stopBudget context.CancelFunc
		bg, stopBudget = withProviderBudget(life, hydrateBudget)
		cancel = func() {
			stopBudget()
			stopLife()
		}
	}
	if needed {
		// A page stays empty without this. It queues with the requests and
		// keeps its place however long the writer before it takes.
		bg = store.WithSQLiteWriterTurn(bg)
	} else {
		// This refreshes what a page already shows, so its catalogue writes
		// take their turn behind every writer somebody is waiting for.
		bg = store.WithSQLiteBackgroundWriter(bg)
	}
	go func() {
		defer c.background.Done()
		defer cancel()
		h.val, h.err = fetch(bg)
		if h.err != nil && bg.Err() == nil && !h.isPublished() && !errors.Is(h.err, core.ErrDetailPending) {
			c.noteRefreshMiss(refreshKey, h.err)
		}
		c.hydrateMu.Lock()
		delete(c.hydrating, refreshKey)
		close(h.done)
		c.signalHydrationChangeLocked()
		c.hydrateMu.Unlock()
	}()
	return h
}

func (c *Catalog) signalHydrationChangeLocked() {
	if c.hydrationChanged != nil {
		close(c.hydrationChanged)
		c.hydrationChanged = nil
	}
}

// waitBudget is what is left of one request's time to wait on TMDB.
type waitBudget struct{ remaining atomic.Int64 }

type waitBudgetKey struct{}

// WithReadWaitBudget bounds the total time reads under ctx wait on TMDB,
// across every title they touch. A page that lists thirty titles with no
// details yet waits at most d in all, not 2 s for each; the rest are served
// as stored and refreshed in the background.
func WithReadWaitBudget(ctx context.Context, d time.Duration) context.Context {
	b := &waitBudget{}
	b.remaining.Store(int64(d))
	return context.WithValue(ctx, waitBudgetKey{}, b)
}

// withoutReadWaitBudget lifts a request's read wait budget, including an
// exhausted local-response one, for a lookup the response waits on in full.
func withoutReadWaitBudget(ctx context.Context) context.Context {
	return context.WithValue(ctx, waitBudgetKey{}, struct{}{})
}

type providerAwaitedKey struct{}

// withAwaitedProvider marks a search whose response waits for the metadata
// provider's answer instead of a share of a read wait budget.
func withAwaitedProvider(ctx context.Context) context.Context {
	return context.WithValue(withoutReadWaitBudget(ctx), providerAwaitedKey{}, true)
}

func providerAwaited(ctx context.Context) bool {
	awaited, _ := ctx.Value(providerAwaitedKey{}).(bool)
	return awaited
}

// refreshing reports whether a refresh of refreshKey is running.
func (c *Catalog) refreshing(refreshKey string) bool {
	c.hydrateMu.Lock()
	defer c.hydrateMu.Unlock()
	return c.hydrating[refreshKey] != nil
}

// A failed show refresh or discovery can leave a usable but incomplete
// season mirror. Its readers can serve that mirror during the cooldown.
func (c *Catalog) showPublicationFailed(showID int64) bool {
	if c.refreshMissed(showRefreshKey(showID)) {
		return true
	}
	c.hydrateMu.Lock()
	defer c.hydrateMu.Unlock()
	failure := c.seasonLoaded[showID]
	return failure.err != nil && c.now().Sub(failure.at) < refreshMissTTL
}

// waitColdSeasonLoad shares an explicitly requested episode fill. A viewer
// can leave while the admitted queue finishes for the next viewer.
func (c *Catalog) waitColdSeasonLoad(ctx context.Context, showID int64, joinDiscovery bool, load func(context.Context) error) (joinedDiscovery bool, err error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	places := newSeasonPlaces(ctx)
	defer places.stop()
	var job *hydration
	c.hydrateMu.Lock()
	for {
		job = c.coldSeasonLoads[showID]
		if job == nil {
			job = c.seasonLoading[showID]
			joinedDiscovery = job != nil
			if joinedDiscovery && !joinDiscovery {
				c.hydrateMu.Unlock()
				return false, core.ErrNotAvailable
			}
			if job == nil {
				if result := c.seasonLoaded[showID]; result.err != nil && c.now().Sub(result.at) < refreshMissTTL {
					c.hydrateMu.Unlock()
					return false, result.err
				}
			}
		}
		if job != nil || len(c.coldSeasonLoads) < seasonLoadLimit {
			break
		}
		// Other series load first. Wait here for a place, or the page would
		// be refused only because somebody else opened something.
		if err := places.waitLocked(ctx, c); err != nil {
			c.hydrateMu.Unlock()
			return false, err
		}
	}
	if job == nil {
		if !c.beginBackground() {
			c.hydrateMu.Unlock()
			return false, context.Canceled
		}
		if c.coldSeasonLoads == nil {
			c.coldSeasonLoads = make(map[int64]*hydration)
		}
		job = &hydration{done: make(chan struct{})}
		c.coldSeasonLoads[showID] = job
		worker, cancel := c.publicationLifecycleContext(store.WithSQLiteWriterTurn(ctx))
		worker = context.WithValue(worker, waitBudgetKey{}, struct{}{})
		go func() {
			defer c.background.Done()
			defer cancel()
			job.err = load(worker)
			c.hydrateMu.Lock()
			delete(c.coldSeasonLoads, showID)
			close(job.done)
			c.signalHydrationChangeLocked()
			c.hydrateMu.Unlock()
		}()
	}
	c.hydrateMu.Unlock()
	if core.ColdPublicationWait(ctx) <= 0 {
		select {
		case <-job.done:
			return joinedDiscovery, job.err
		default:
			return joinedDiscovery, core.ErrDetailPending
		}
	}
	err = core.DuringPublicationWait(ctx, func() error {
		select {
		case <-job.done:
			return job.err
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	return joinedDiscovery, err
}

// seasonPlaces is one reader's wait for a place to load a series in. All its
// waits together last as long as the reader may wait for a publication.
type seasonPlaces struct {
	limit <-chan time.Time
	stop  func() bool
}

func newSeasonPlaces(ctx context.Context) seasonPlaces {
	wait := core.ColdPublicationWait(ctx)
	if wait <= 0 || noReadWait(ctx) {
		return seasonPlaces{stop: func() bool { return true }}
	}
	timer := time.NewTimer(wait)
	return seasonPlaces{limit: timer.C, stop: timer.Stop}
}

// waitLocked waits until a load has ended. c.hydrateMu is held before and
// after, not in between. ErrDetailPending says that the reader's time is over
// and that the page should be asked for again.
func (p seasonPlaces) waitLocked(ctx context.Context, c *Catalog) error {
	if p.limit == nil {
		return core.ErrNotAvailable
	}
	if c.hydrationChanged == nil {
		c.hydrationChanged = make(chan struct{})
	}
	changed := c.hydrationChanged
	c.hydrateMu.Unlock()
	defer c.hydrateMu.Lock()
	return core.DuringPublicationWait(ctx, func() error {
		select {
		case <-changed:
			return nil
		case <-p.limit:
			return core.ErrDetailPending
		case <-ctx.Done():
			return ctx.Err()
		}
	})
}

func waitSeasonLoad(ctx context.Context, job *hydration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-job.done:
		return job.err
	default:
	}
	return core.DuringPublicationWait(ctx, func() error {
		wait, cancel := context.WithTimeout(ctx, core.ColdPublicationWait(ctx))
		defer cancel()
		err := waitForHydration(wait, job)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	})
}

// WaitRefreshes blocks until no metadata refresh started by a read is still
// running.
func (c *Catalog) WaitRefreshes() { c.waitHydrations() }

func (c *Catalog) waitHydrations() {
	for {
		c.hydrateMu.Lock()
		var h *hydration
		for _, x := range c.hydrating {
			h = x
			break
		}
		var seasonDone chan struct{}
		for _, job := range c.seasonLoading {
			seasonDone = job.done
			break
		}
		if seasonDone == nil {
			for _, job := range c.orderedSeasonLoads {
				seasonDone = job.done
				break
			}
		}
		if h == nil {
			for _, job := range c.coldSeasonLoads {
				h = job
				break
			}
		}
		c.hydrateMu.Unlock()
		if h != nil {
			<-h.done
		} else if seasonDone != nil {
			<-seasonDone
		} else {
			return
		}
	}
}

// BackgroundBusy is how many refreshes run behind reads now: the
// performance gate waits for none before each measured request.
func (c *Catalog) BackgroundBusy() int {
	c.hydrateMu.Lock()
	defer c.hydrateMu.Unlock()
	return len(c.hydrating) + len(c.seasonLoading) + len(c.coldSeasonLoads) + len(c.orderedSeasonLoads)
}

// noReadWait reports an explicit local-response policy. Hydrations may still
// run in the bounded detached pool, but neither remote results nor a first
// in-memory search index build should hold the response.
func noReadWait(ctx context.Context) bool {
	b, ok := ctx.Value(waitBudgetKey{}).(*waitBudget)
	return ok && b.remaining.Load() <= 0
}

// Orchestrators use their own small, on-demand allowance: holding a hydration
// slot while waiting for child hydrations can exhaust every slot and deadlock
// discovery. Only series somebody opened queue behind these two jobs; other
// reads can retry.
func (c *Catalog) loadSeasonsLater(ctx context.Context, showID int64, seasons []core.Title) (bool, error) {
	if !c.TMDBConfigured() {
		return false, core.ErrNotAvailable
	}
	c.hydrateMu.Lock()
	if c.seasonLoading[showID] != nil || c.coldSeasonLoads[showID] != nil {
		c.hydrateMu.Unlock()
		return true, nil
	}
	if result, ok := c.seasonLoaded[showID]; ok && c.now().Sub(result.at) < refreshMissTTL {
		c.hydrateMu.Unlock()
		return false, result.err
	}
	// An opened series waits in line for its place. Any other read of the
	// episodes can ask again later.
	full := c.seasonPlaces >= seasonLoadLimit
	opened := core.ColdDetail(ctx, core.ShowKey(showID))
	if full && !(opened && len(c.seasonLoading) < seasonLoadQueue) || ctx.Err() != nil || !c.beginBackground() {
		c.hydrateMu.Unlock()
		return false, core.ErrNotAvailable
	}
	if !full {
		c.seasonPlaces++
	}
	if c.seasonLoading == nil {
		c.seasonLoading = make(map[int64]*hydration)
	}
	job := &hydration{done: make(chan struct{})}
	c.seasonLoading[showID] = job
	c.hydrateMu.Unlock()
	bg, cancel := c.publicationLifecycleContext(store.WithSQLiteWriterTurn(ctx))
	go func() {
		defer c.background.Done()
		defer cancel()
		if full && !c.awaitSeasonPlace(bg) {
			c.hydrateMu.Lock()
			job.err = bg.Err()
			delete(c.seasonLoading, showID)
			close(job.done)
			c.hydrateMu.Unlock()
			return
		}
		worker := core.WithColdDetail(core.WithCompleteEpisodeList(bg, core.ShowKey(showID)), core.ShowKey(showID))
		worker = context.WithValue(worker, deferAiredCountsKey{}, true)
		worker = context.WithValue(worker, waitBudgetKey{}, struct{}{})
		if len(seasons) == 0 {
			_, job.err = c.ensureShow(worker, showID)
			if job.err == nil {
				// A mirror fallback can return while the show refresh is
				// publishing its summaries. Wait here in the discovery worker.
				c.hydrateMu.Lock()
				flight := c.hydrating[showRefreshKey(showID)]
				c.hydrateMu.Unlock()
				if flight != nil {
					if err := waitForHydration(worker, flight); errors.Is(err, core.ErrDetailPending) {
						job.err = err
					}
				}
			}
			if job.err == nil {
				// Discovery must include undated summaries: their first aired
				// episode can establish the premiere that makes them listable.
				seasons, job.err = c.scanTitleKeys(worker, `SELECT `+titleCols+c.indexedSeasonSummaries()+` AND released_ts<=? ORDER BY season`, int64(core.ShowKey(showID)), c.now().Unix())
			}
		}
		if job.err == nil {
			_, _, job.err = c.loadSeasonSet(worker, showID, seasons, false)
		}
		// Publish final tallies only once, after the chunked fills. Intermediate
		// metadata loads must not recount the show after each season/chunk.
		c.cacheMu.Lock()
		delete(c.titleCache, core.ShowKey(showID))
		for _, season := range seasons {
			delete(c.titleCache, season.Key)
		}
		c.cacheMu.Unlock()
		keys := []core.RatingKey{core.ShowKey(showID)}
		for _, season := range seasons {
			keys = append(keys, season.Key)
		}
		// Read the committed records (including detail_at), not the original
		// summary slice: caching summaries here would make a finished season
		// look undetailed and force the next viewer to fetch it again.
		c.PreloadStored(bg, keys)
		c.hydrateMu.Lock()
		if c.seasonLoaded == nil || len(c.seasonLoaded) >= 256 {
			c.seasonLoaded = map[int64]refreshFailure{}
		}
		if err := worker.Err(); err != nil {
			job.err = err
		}
		if errors.Is(job.err, core.ErrDetailPending) {
			delete(c.seasonLoaded, showID)
		} else {
			c.seasonLoaded[showID] = refreshFailure{at: c.now(), err: job.err}
		}
		delete(c.seasonLoading, showID)
		close(job.done)
		c.seasonPlaces--
		c.signalHydrationChangeLocked()
		c.hydrateMu.Unlock()
	}()
	return true, nil
}

// awaitSeasonPlace takes a place for loading a series' seasons once one is
// free. It reports false if the server stops first.
func (c *Catalog) awaitSeasonPlace(ctx context.Context) bool {
	c.hydrateMu.Lock()
	defer c.hydrateMu.Unlock()
	for c.seasonPlaces >= seasonLoadLimit {
		if c.hydrationChanged == nil {
			c.hydrationChanged = make(chan struct{})
		}
		changed := c.hydrationChanged
		c.hydrateMu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
		}
		c.hydrateMu.Lock()
		if ctx.Err() != nil {
			return false
		}
	}
	c.seasonPlaces++
	return true
}
