package personalize

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash/fnv"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/homepublish"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/recommend"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/schedule"
	"github.com/braedonsaunders/ether/internal/store"
)

// ---- model cache and background builds ------------------------------------------

const modelRetryDelay = time.Minute

var completedModelFlight = func() *flight {
	done := make(chan struct{})
	close(done)
	return &flight{done: done}
}()

// request invalidates a viewer's model after its inputs change.
func (e *Engine) request(userID int64) *flight {
	return e.requestModel(userID, false)
}

func (e *Engine) requestModel(userID int64, fresh bool) *flight {
	return e.queueModel(userID, fresh, true, false, time.Now())
}

// ensureModel joins an existing build without asking it to run again.
func (e *Engine) ensureModel(userID int64) *flight {
	return e.queueModel(userID, false, false, false, time.Time{})
}

func (e *Engine) queueModel(userID int64, fresh, dirty, force bool, requestedAt time.Time) *flight {
	return e.scheduleModel(userID, fresh, dirty, force, requestedAt, false)
}

func (e *Engine) scheduleModel(userID int64, fresh, dirty, force bool, requestedAt time.Time, beforeReady bool) *flight {
	e.mu.Lock()
	if fresh && (e.flights[userID] == nil || !e.flights[userID].fresh) {
		delete(e.pageModels, userID)
	}
	if f, ok := e.flights[userID]; ok {
		f.fresh = f.fresh || fresh
		if f.requestedAt.Before(requestedAt) {
			f.requestedAt = requestedAt
		}
		if dirty && f.started {
			// The running build may predate what triggered this request
			// (a watch-state change): build again when it finishes.
			f.again = true
		}
		if beforeReady && !f.started && !e.closed {
			e.startModelBeforeReady(userID)
		}
		held := fresh && !f.started && !e.settled()
		e.mu.Unlock()
		if held {
			// A correction does not wait for the start to settle.
			e.enqueueModel(userID)
		}
		return f
	}
	if e.closed || (!fresh && !force && time.Now().Before(e.modelRetries[userID])) {
		e.mu.Unlock()
		return completedModelFlight
	}
	f := &flight{done: make(chan struct{}), fresh: fresh, requestedAt: requestedAt}
	e.work.Add()
	e.flights[userID] = f
	if beforeReady {
		e.startModelBeforeReady(userID)
	}
	e.mu.Unlock()
	if !beforeReady {
		e.enqueueModel(userID)
	}
	return f
}

// settled reports whether the work a start left may run.
func (e *Engine) settled() bool {
	if e.opts.Settled == nil {
		return true
	}
	select {
	case <-e.opts.Settled:
		return true
	default:
		return false
	}
}

// waitForModel marks a flight a caller is about to wait for. One that is held
// back until the start settles begins now.
func (e *Engine) waitForModel(id int64, f *flight) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if f.waited || e.closed || e.flights[id] != f {
		return
	}
	f.waited = true
	if !f.started && !e.settled() {
		e.startModelBeforeReady(id)
	}
}

// Called with e.mu held. Explicit viewer refreshes can run before the host
// releases background work, using the same flight as queued invalidations.
func (e *Engine) startModelBeforeReady(userID int64) {
	e.wg.Go(func() {
		for e.runModelFlight(e.ctx, userID) {
		}
	})
}

func (e *Engine) enqueueModel(userID int64) {
	select {
	case e.queue <- userID:
	default:
		// Queue full: hand off without blocking the caller.
		go func() {
			select {
			case e.queue <- userID:
			case <-e.ctx.Done():
				e.finish(userID)
			}
		}()
	}
}

func (e *Engine) finish(userID int64) {
	e.mu.Lock()
	f := e.flights[userID]
	if f == nil || f.started {
		e.mu.Unlock()
		return
	}
	delete(e.flights, userID)
	e.mu.Unlock()
	f.err = context.Canceled
	close(f.done)
	e.work.Done()
}

func (e *Engine) worker(ctx context.Context) {
	defer e.wg.Done()
	if e.opts.Ready != nil {
		select {
		case <-e.opts.Ready:
		case <-ctx.Done():
			return
		}
	}
	for {
		select {
		case <-ctx.Done():
			// Release anyone waiting on queued builds.
			for {
				select {
				case id := <-e.queue:
					e.finish(id)
				default:
					return
				}
			}
		case id := <-e.queue:
			if e.runModelFlight(perftrace.WithOrigin(ctx, "personalize model build"), id) {
				// A busy viewer's follow-up takes its turn behind other viewers.
				e.enqueueModel(id)
			}
		}
	}
}

func (e *Engine) runModelFlight(ctx context.Context, id int64) (again bool) {
	e.mu.Lock()
	queued := e.flights[id]
	e.mu.Unlock()
	if queued == nil {
		return false
	}
	if !e.settled() {
		// A stored model counts as one that is there. Right after a start
		// it is not in memory yet.
		if _, err := e.loadModelForRequest(ctx, id); err != nil {
			e.log.Debug("personalize: read published recommendations", "viewer", id, "err", err)
		}
	}
	e.mu.Lock()
	f := e.flights[id]
	if f != queued || f.started {
		// A flight that came after the read above has an entry of its own.
		e.mu.Unlock()
		return false
	}
	if e.models[id] != nil && !f.waited && !f.fresh && !e.settled() {
		e.wg.Go(func() {
			select {
			case <-e.opts.Settled:
				e.enqueueModel(id)
			case <-ctx.Done():
				e.finish(id)
			}
		})
		e.mu.Unlock()
		return false
	}
	f.started, f.again = true, false
	requestedAt := f.requestedAt
	e.mu.Unlock()

	ctx = store.WithClientWaiting(ctx, func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		return f.waited
	})
	m, err := e.buildAndPublish(ctx, id, requestedAt)
	// Retire or requeue under the same lock used by invalidation.
	e.mu.Lock()
	again = f.again && ctx.Err() == nil
	if err != nil || m != nil && m.degraded {
		if e.modelRetries == nil {
			e.modelRetries = make(map[int64]time.Time)
		}
		e.modelRetries[id] = time.Now().Add(modelRetryDelay)
	} else {
		delete(e.modelRetries, id)
	}
	if again {
		f.started = false
	} else {
		delete(e.flights, id)
	}
	e.mu.Unlock()
	if !again {
		f.err = err
		close(f.done)
		e.work.Done()
	}
	return again
}

// buildAndPublish serializes builds of one viewer across nodes. A waiting
// node checks the artifact again under the lock before it reads build inputs.
func (e *Engine) buildAndStore(ctx context.Context, userID int64) (*userModel, error) {
	return e.buildAndPublish(ctx, userID, time.Now())
}

// homeBuildDB picks the connections of a Home build. Refreshing what Home
// already shows waits its turn among the background jobs. A first build
// doesn't: until it is done, somebody's Home lacks those rows. It keeps its
// place in the writer's queue however long the writer before it takes.
func homeBuildDB(ctx context.Context, first bool) context.Context {
	if first {
		return store.WithSQLiteWriterTurn(ctx)
	}
	return store.WithBackgroundDB(ctx)
}

func (e *Engine) buildAndPublish(ctx context.Context, userID int64, requestedAt time.Time) (*userModel, error) {
	start := time.Now()
	ctx = homeBuildDB(ctx, true)
	lockCtx, cancelLock := context.WithTimeout(ctx, e.opts.BuildTimeout)
	unlock, err := store.SessionLock(lockCtx, e.opts.DB, "home-model:"+modelOutputScope(userID))
	cancelLock()
	if err != nil {
		return nil, err
	}
	if unlock != nil {
		defer unlock()
	}
	bctx, cancel := context.WithTimeout(ctx, e.opts.BuildTimeout)
	defer cancel()
	// A page that gave up on this read queued the build: join the read.
	previous, err := e.loadModelForRequest(bctx, userID)
	if err != nil {
		return nil, err
	}
	if previous != nil {
		ctx, bctx = homeBuildDB(ctx, false), homeBuildDB(bctx, false)
	}
	buildStart := time.Now()
	input, err := homepublish.LibraryRevision(bctx, e.opts.DB)
	if err != nil {
		return nil, err
	}
	var watchRevision, watchMembership uint64
	var playUpdatedAt, lastPlayID int64
	if userID > 0 {
		err := store.WorkDB(bctx, e.opts.DB).QueryRowContext(bctx, `
SELECT COALESCE((SELECT committed FROM state_watch_listing WHERE user_id = ?), 0),
COALESCE((SELECT membership FROM state_watch_listing WHERE user_id = ?), 0),
COALESCE(MAX(updated_at), 0), COALESCE(MAX(id), 0)
FROM personalize_plays WHERE user_id = ?`, userID, userID, userID).Scan(&watchRevision, &watchMembership, &playUpdatedAt, &lastPlayID)
		if err != nil {
			return nil, err
		}
	}
	e.mu.Lock()
	u, ok := e.users[userID]
	e.mu.Unlock()
	if !ok {
		u = core.User{ID: userID}
	}
	if userID == genericID {
		u = core.User{ID: genericID}
	} else if users, supported := e.opts.Users.(interface {
		PolicyUser(context.Context, int64) (*core.User, error)
	}); supported {
		current, err := users.PolicyUser(bctx, userID)
		if err != nil {
			return nil, err
		}
		u = *current
	} else if !ok && e.opts.Users != nil {
		// A write can arrive before this node has served the viewer.
		users, err := e.opts.Users.Users(bctx)
		if err != nil {
			return nil, err
		}
		for _, viewer := range users {
			if viewer.ID == userID {
				u, ok = viewer, true
				break
			}
		}
		if !ok {
			return nil, core.ErrNotFound
		}
	}
	if previous != nil && previous.libraryRevision == input && previous.watchRevision == watchRevision &&
		previous.playUpdatedAt == playUpdatedAt && previous.lastPlayID == lastPlayID && !e.modelStale(previous, e.now()) && !previous.publishedInputAt.Before(requestedAt) &&
		(e.opts.CatalogRulesRevision == nil || previous.catalogRulesRevision == e.opts.CatalogRulesRevision(&u)) {
		if userID == genericID || e.opts.NotInterestedSnapshot == nil {
			return previous, nil
		}
		_, signature, err := e.exclusions(bctx, &u)
		if err != nil {
			return nil, err
		}
		if previous.preferenceSignature == signature {
			return previous, nil
		}
	}
	cancel()
	m, err := e.buildModel(ctx, u, userID == genericID)
	if err != nil {
		if ctx.Err() == nil {
			e.log.Warn("personalize: model build failed", "user", userID, "err", err,
				"elapsed", time.Since(start), "stage_timeout", errors.Is(err, context.DeadlineExceeded))
		}
		return nil, err
	}
	if previous == nil && userID != genericID {
		if m, err = e.fillFirstModel(ctx, u, m); err != nil {
			return nil, err
		}
	}
	pctx, cancelPublish := context.WithTimeout(ctx, e.opts.BuildTimeout)
	defer cancelPublish()
	if !m.generic && e.opts.CatalogRulesRevision != nil && m.catalogRulesRevision != e.opts.CatalogRulesRevision(&u) {
		return nil, fmt.Errorf("personalize: catalogue rules changed during build")
	}
	if !m.generic && e.opts.NotInterestedSnapshot != nil {
		signals, revision, err := e.opts.NotInterestedSnapshot(pctx, &u)
		if err != nil {
			return nil, err
		}
		_, signature := snapshotSet(signals, revision)
		if signature != m.preferenceSignature {
			e.request(userID)
			return nil, fmt.Errorf("personalize: preference changed during model build")
		}
	}
	m.publishedInputAt, m.libraryRevision, m.watchRevision = buildStart, input, watchRevision
	m.watchMembership, m.playUpdatedAt, m.lastPlayID = watchMembership, playUpdatedAt, lastPlayID
	m.tasteComplete = true
	m.version, err = e.publishRecommendationModel(pctx, userID, m, previous)
	if err != nil {
		if ctx.Err() == nil {
			e.log.Warn("personalize: publish model failed", "user", userID, "err", err)
		}
		return nil, err
	}
	e.mu.Lock()
	installed := false
	if old := e.models[userID]; old == nil || old.version < m.version {
		e.models[userID] = m
		delete(e.ownRows, userID)
		installed = true
	}
	e.mu.Unlock()
	if installed {
		// Home built without this model reported it as pending.
		core.HomeWorkSettled()
	}
	if previous == nil && userID == genericID {
		e.refillFirstModels(pctx, m)
	}
	e.log.Debug("personalize: model built", "user", userID, "rows", len(m.rows), "took", m.took,
		"confidence", fmt.Sprintf("%.2f", m.taste.Confidence))
	// Warm the shared ranking statistics before the build finishes. Publish
	// the model first so startup reads can already use its rows while the
	// statistics load.
	if pctx.Err() == nil {
		e.refreshPublishedStats(pctx)
	}
	if e.opts.OnBuilt != nil && userID != genericID {
		e.mu.Lock()
		if !e.closed {
			e.work.Add()
			e.wg.Go(func() {
				defer e.work.Done()
				e.opts.OnBuilt(userID)
			})
		}
		e.mu.Unlock()
	}
	return m, nil
}

func (e *Engine) modelStale(m *userModel, now time.Time) bool {
	// Keep serving the saved rows during the database upgrade. The next
	// read can request a refresh once the upgrade finishes. Never replace
	// a newer node's model just because its rules differ from ours.
	if !m.publishedInputAt.IsZero() && m.rules < modelRules {
		return !store.UpgradeProgress(e.ctx, e.opts.DB).Pending()
	}
	ttl := e.opts.ModelTTL
	if m.degraded {
		ttl = min(ttl, modelRetryDelay)
	}
	return now.Sub(m.builtAt) > ttl
}

// RecommendationRevision identifies the shared Home publication, including
// recommendation candidates, placed rows, statistics and library windows.
func (e *Engine) RecommendationRevision(viewerID int64) uint64 {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return e.RecommendationRevisionContext(ctx, viewerID)
}

func (e *Engine) RecommendationRevisionContext(ctx context.Context, viewerID int64) uint64 {
	if e.opts.DB != nil {
		if revision, err := homepublish.Revision(ctx, e.opts.DB); err == nil && revision != 0 {
			return revision
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	var version uint64
	if m := e.models[viewerID]; m != nil && viewerID > 0 {
		version = m.version
	}
	if m := e.models[genericID]; m != nil {
		version = max(version, m.version)
	}
	return version
}

type pageModel struct {
	minute           int64
	rules            int64
	exclusions       string
	libraryCatalogue uint64
	model            *userModel
	shared           *userModel
}

func (e *Engine) clearPageModel(viewer int64) {
	e.mu.Lock()
	delete(e.pageModels, viewer)
	e.mu.Unlock()
}

type pageFallbackObserverKey struct{}

func (e *Engine) modelForPage(ctx context.Context, user *core.User, hc core.HubContext, exclusions string, needShared bool) (*userModel, *userModel) {
	if page, ok := ctx.Value(countedPageKey{}).(countedPage); ok {
		return page.model, page.shared
	}
	if user.ID <= 0 {
		e.loadPageModels(ctx, genericID)
		generic := e.readyGenericModel()
		return generic, generic
	}
	libraryRevision := e.loadPageModels(ctx, user.ID)
	e.awaitOwnRows(ctx, *user)
	model, shared := e.selectPageModel(user, hc.Now, exclusions, needShared, libraryRevision)
	if pending, ok := ctx.Value(pageFallbackObserverKey{}).(*atomic.Bool); ok && pending != nil && (model == nil || model.generic) {
		pending.Store(true)
	}
	return model, shared
}

// readyViewerModel selects an installed model and triggers a single refresh
// for cold or stale viewers. A pending correction makes the old model unusable.
func (e *Engine) readyViewerModel(ctx context.Context, user *core.User) *userModel {
	if user == nil || user.ID <= 0 {
		return nil
	}
	e.readPublishedModel(ctx, user.ID)
	var rules int64
	if e.opts.CatalogRulesRevision != nil {
		rules = e.opts.CatalogRulesRevision(user)
	}
	e.mu.Lock()
	e.users[user.ID] = *user
	m, pending := e.models[user.ID], e.flights[user.ID]
	correction := pending != nil && pending.fresh
	e.mu.Unlock()
	if m != nil && (m.catalogRulesRevision != rules || correction) {
		m = nil
	}
	if pending == nil && (m == nil || e.modelStale(m, e.now())) {
		e.ensureModel(user.ID)
	}
	return m
}

func (e *Engine) readyGenericModel() *userModel {
	e.mu.Lock()
	m := e.models[genericID]
	e.mu.Unlock()
	if m == nil || e.modelStale(m, e.now()) {
		e.ensureModel(genericID)
	}
	return m
}

func (e *Engine) pageTasteModel(ctx context.Context, user *core.User, hc core.HubContext) (*userModel, *userModel) {
	_, exclusions, err := e.exclusions(ctx, user)
	if err != nil {
		return nil, nil
	}
	return e.modelForPage(ctx, user, hc, exclusions, false)
}

// Share the selected model and chart across clients for the minute. A new viewer can
// use their first personal model as soon as it is ready. During a policy
// rebuild, keep the generic selection until the next minute.
func (e *Engine) pageModelFor(user *core.User, at time.Time, exclusions string) (*userModel, *userModel) {
	return e.selectPageModel(user, at, exclusions, true, 0)
}

func (e *Engine) selectPageModel(user *core.User, at time.Time, exclusions string, needShared bool, libraryRevision uint64) (*userModel, *userModel) {
	var rules int64
	if e.opts.CatalogRulesRevision != nil {
		rules = e.opts.CatalogRulesRevision(user)
	}
	minute := at.Unix() / 60
	now := e.now()
	sharedStale := func(shared *userModel) bool {
		return shared == nil || shared.libraryRevision < libraryRevision || e.modelStale(shared, now)
	}
	libraryCatalogue := e.libraryCandidateSource().catalogue
	e.mu.Lock()
	e.users[user.ID] = *user
	if selected, ok := e.pageModels[user.ID]; ok &&
		selected.minute == minute && selected.rules == rules && selected.exclusions == exclusions {
		shared := e.models[genericID]
		e.mu.Unlock()
		if (needShared || selected.model == nil || selected.model.generic) && sharedStale(shared) {
			e.ensureModel(genericID)
		}
		return selected.model, selected.shared
	}
	pending := e.flights[user.ID]
	m := e.models[user.ID]
	shared := e.models[genericID]
	if pending != nil && pending.fresh || m == nil || m.catalogRulesRevision != rules ||
		(e.opts.NotInterestedSnapshot != nil && m.preferenceSignature != exclusions) {
		m = shared
		if own := e.ownRows[user.ID]; own != nil && own.model != nil && own.limits == viewerLimits(*user) && !(pending != nil && pending.fresh) && own.model.catalogRulesRevision == rules &&
			(e.opts.NotInterestedSnapshot == nil || own.model.preferenceSignature == exclusions) {
			m = own.with(shared)
		}
	}
	// A first model is not kept for the minute: the whole one is near.
	if m != nil && !m.first && (!m.generic || pending != nil && pending.fresh) && !(shared != nil && shared.first) && minute == now.Unix()/60 {
		if e.pageModels == nil {
			e.pageModels = make(map[int64]pageModel)
		}
		e.pageModels[user.ID] = pageModel{minute: minute, rules: rules, exclusions: exclusions, libraryCatalogue: libraryCatalogue, model: m, shared: shared}
	}
	e.mu.Unlock()
	if pending == nil && (m == nil || m.generic || m.first || e.modelStale(m, now)) {
		e.ensureModel(user.ID)
	}
	if (needShared || m == nil || m.generic) && sharedStale(shared) {
		e.ensureModel(genericID)
	}
	return m, shared
}

// PreparePageListing selects the model before a cached listing can bypass
// row assembly. The manifest is keyed by the model this visit will use.
func (e *Engine) PreparePageListing(ctx context.Context, viewer *core.User, at time.Time) (string, error) {
	_, exclusions, err := e.exclusions(core.WithCatalogViewer(ctx, viewer), viewer)
	if err != nil {
		return "", err
	}
	libraryRevision := e.loadPageModels(ctx, viewer.ID)
	needShared := e.planFor(ctx, viewer.ID, surfHome).usesSharedChart(viewer.ID, core.HubContext{Now: at}, "")
	model, shared := e.selectPageModel(viewer, at, exclusions, needShared, libraryRevision)
	_, intent := e.intentFor(viewer.ID, at)
	revision := e.pageListingRevision(at, model, shared)
	return revision + "." + strconv.FormatUint(intent, 36), nil
}

// PageListingRevision identifies the selected model and the hourly ranking
// window for new visits. Existing row cursors keep their original snapshots.
func (e *Engine) PageListingRevision(viewer int64, at time.Time) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	m := e.models[viewer]
	shared := e.models[genericID]
	if selected, ok := e.pageModels[viewer]; ok && selected.minute == at.Unix()/60 {
		m, shared = selected.model, selected.shared
	} else if pending := e.flights[viewer]; m == nil || pending != nil && pending.fresh {
		m = shared
	}
	return e.pageListingRevision(at, m, shared)
}

func (e *Engine) pageListingRevision(at time.Time, m, shared *userModel) string {
	var version uint64
	if m != nil {
		version = m.version
	}
	var chart uint64
	if shared != nil {
		chart = shared.version
	}
	if shared != nil && shared.first {
		return at.In(e.loc).Format("2006010215-0700") + ".first" + strconv.Itoa(shared.step)
	}
	return at.In(e.loc).Format("2006010215-0700") + "." + strconv.FormatUint(version, 36) + "." + strconv.FormatUint(chart, 36)
}

// ModelReady reports whether a request has a fresh viewer or generic model.
func (e *Engine) ModelReady(userID int64) bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now()
	fresh := func(m *userModel) bool {
		return m != nil && now.Sub(m.builtAt) <= e.opts.ModelTTL
	}
	return fresh(e.models[userID]) || fresh(e.models[genericID])
}

// modelFor returns the viewer's model for a request. A stale model is
// served while a rebuild runs. A viewer without a model gets the generic
// model (and their own is queued); with wait set (owner preview) the call
// waits for the viewer's own build instead.
func (e *Engine) modelFor(ctx context.Context, user *core.User, wait bool) *userModel {
	ctx = core.WithCatalogViewer(ctx, user)
	libraryRevision := e.loadPageModels(ctx, userID(user))
	e.mu.Lock()
	shared := e.models[genericID]
	e.mu.Unlock()
	if shared != nil && shared.libraryRevision < libraryRevision {
		e.ensureModel(genericID)
	}
	if user == nil || user.ID <= 0 {
		// Unidentified callers and the Home Designer's "Typical viewer"
		// preview (user.ID == 0) have no personal history: serve the
		// pre-warmed generic model instead of queuing a separate user 0 build.
		e.mu.Lock()
		g := e.models[genericID]
		e.mu.Unlock()
		if g != nil && !e.modelStale(g, e.now()) {
			return g
		}
		gf := e.ensureModel(genericID)
		if g != nil {
			return g
		}
		if wait {
			e.waitForModel(genericID, gf)
			select {
			case <-gf.done:
			case <-ctx.Done():
			}
			e.mu.Lock()
			defer e.mu.Unlock()
			return e.models[genericID]
		}
		e.mu.Lock()
		first := e.coldDeadline.IsZero()
		if first {
			e.coldDeadline = time.Unix(1, 0)
		}
		e.mu.Unlock()
		if !first {
			e.mu.Lock()
			defer e.mu.Unlock()
			return e.models[genericID]
		}
		waitFor := e.opts.ColdWait
		if waitFor > 50*time.Millisecond {
			waitFor = 50 * time.Millisecond
		}
		t := time.NewTimer(waitFor)
		defer t.Stop()
		select {
		case <-gf.done:
		case <-t.C:
		case <-ctx.Done():
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.models[genericID]
	}
	e.mu.Lock()
	pending := e.flights[user.ID]
	waitForCorrection := pending != nil && pending.fresh
	e.mu.Unlock()
	if waitForCorrection {
		e.waitForModel(user.ID, pending)
		select {
		case <-pending.done:
		case <-ctx.Done():
			return nil
		case <-e.ctx.Done():
			return nil
		}
	}
	var signature string
	revisionOK := true
	if e.opts.NotInterestedSnapshot != nil && user != nil && user.ID > 0 {
		var err error
		_, signature, err = e.exclusions(ctx, user)
		revisionOK = err == nil
	}
	e.mu.Lock()
	if user.ID != 0 || user.Username != "" {
		e.users[user.ID] = *user
	}
	m := e.models[user.ID]
	if m != nil && e.opts.CatalogRulesRevision != nil && m.catalogRulesRevision != e.opts.CatalogRulesRevision(user) {
		// Invalidate immediately, but keep client reads non-blocking. The
		// generic model still passes the current viewer policy below; only
		// explicit owner previews may wait for a replacement model.
		m = nil
	}
	if !revisionOK || (m != nil && e.opts.NotInterestedSnapshot != nil && m.preferenceSignature != signature) {
		m = nil
	}
	e.mu.Unlock()
	if m != nil && !e.modelStale(m, e.now()) {
		return m
	}
	f := e.ensureModel(user.ID)
	if m != nil {
		return m
	}
	if wait {
		e.waitForModel(user.ID, f)
		select {
		case <-f.done:
		case <-ctx.Done():
		}
		e.mu.Lock()
		m = e.models[user.ID]
		e.mu.Unlock()
		if m != nil && (e.opts.CatalogRulesRevision == nil || m.catalogRulesRevision == e.opts.CatalogRulesRevision(user)) && revisionOK && (e.opts.NotInterestedSnapshot == nil || m.preferenceSignature == signature) {
			return m
		}
	}
	e.mu.Lock()
	g := e.models[genericID]
	e.mu.Unlock()
	if g != nil {
		return g
	}
	// One page calls this several times. Only the first caller waits for
	// the generic model; a later call returns whatever is already stored
	// so a slow build cannot hold Home for a multiple of ColdWait. A fast
	// build still unblocks that first caller through gf.done.
	gf := e.ensureModel(genericID)
	e.mu.Lock()
	first := e.coldDeadline.IsZero()
	if first {
		e.coldDeadline = time.Unix(1, 0)
	}
	e.mu.Unlock()
	if !wait && !first {
		e.mu.Lock()
		defer e.mu.Unlock()
		if m := e.models[user.ID]; m != nil && (e.opts.CatalogRulesRevision == nil || m.catalogRulesRevision == e.opts.CatalogRulesRevision(user)) && revisionOK && (e.opts.NotInterestedSnapshot == nil || m.preferenceSignature == signature) {
			return m
		}
		return e.models[genericID]
	}
	waitFor := e.opts.ColdWait
	// Home (wait == false) must not sit out a full ColdWait while the
	// generic build is blocked on a provider. A model that is actually
	// ready still arrives through gf.done before this cap.
	if !wait && waitFor > 50*time.Millisecond {
		waitFor = 50 * time.Millisecond
	}
	t := time.NewTimer(waitFor)
	defer t.Stop()
	select {
	case <-gf.done:
	case <-f.done:
	case <-t.C:
	case <-ctx.Done():
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if m := e.models[user.ID]; m != nil && (e.opts.CatalogRulesRevision == nil || m.catalogRulesRevision == e.opts.CatalogRulesRevision(user)) && revisionOK && (e.opts.NotInterestedSnapshot == nil || m.preferenceSignature == signature) {
		return m
	}
	return e.models[genericID]
}

// Rebuild builds a viewer's model now and waits for it (owner refresh,
// tests).
func (e *Engine) Rebuild(ctx context.Context, user *core.User) error {
	if user == nil {
		return fmt.Errorf("personalize: no user")
	}
	e.mu.Lock()
	e.users[user.ID] = *user
	e.mu.Unlock()
	beforeReady := false
	if e.opts.Ready != nil && user.ID > 0 && ctx.Err() == nil {
		select {
		case <-e.opts.Ready:
		default:
			beforeReady = true
		}
	}
	f := e.scheduleModel(user.ID, false, true, true, time.Now(), beforeReady)
	e.waitForModel(user.ID, f)
	select {
	case <-f.done:
		if f == completedModelFlight {
			return context.Canceled
		}
		return f.err
	case <-ctx.Done():
		return ctx.Err()
	case <-e.ctx.Done():
		return e.ctx.Err()
	}
}

// scheduler applies retention and handles viewer statistics requested by the owner.
func (e *Engine) scheduler(ctx context.Context) {
	defer e.wg.Done()
	if e.opts.Ready != nil {
		select {
		case <-e.opts.Ready:
		case <-ctx.Done():
			return
		}
	}
	deadline := schedule.New(e.now(), e.opts.RefreshEvery)

	lastPurge := time.Time{}
	tick := func() {
		if !e.opts.ScheduleMaintenanceExternally && e.now().Round(0).Sub(lastPurge.Round(0)) > 24*time.Hour {
			lastPurge = e.now()
			if n, err := e.store.purge(ctx, e.now(), e.opts.Retention); err != nil {
				e.log.Warn("personalize: retention failed", "err", err)
			} else if n > 0 {
				e.log.Info("personalize: retention removed old rows", "rows", n)
			}
		}
	}

	wake := e.viewerStatsWake
	timer := time.NewTimer(min(deadline.Remaining(e.now()), schedule.MaxWait))
	defer timer.Stop()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-wake:
			e.refreshViewerStatsIfNeeded(ctx)
		case <-timer.C:
			if ctx.Err() == nil && deadline.Remaining(e.now()) == 0 {
				tick()
				deadline = schedule.New(e.now(), e.opts.RefreshEvery)
			}
			timer.Reset(min(deadline.Remaining(e.now()), schedule.MaxWait))
		}
	}
}

// ViewerStats returns the published snapshot immediately. Only the scheduler
// consumes the coalesced wake and checks whether another node refreshed it.
func (e *Engine) refreshViewerStatsIfNeeded(ctx context.Context) {
	ctx = perftrace.WithOrigin(ctx, "personalize viewer statistics")
	var present bool
	stamp, err := homepublish.Read(ctx, e.opts.DB, viewerStatsOutputKind, "", 0, &present)
	if err != nil || ctx.Err() != nil {
		return
	}
	if !e.viewerStatsRepair.Swap(false) && present && e.now().Sub(stamp.At) < e.opts.RefreshEvery {
		return
	}
	if err := e.refreshViewerStats(ctx, !present); err != nil && ctx.Err() == nil {
		e.log.Warn("refresh viewer statistics", "err", err)
	}
}

// ---- building --------------------------------------------------------------------

// buildModel gathers a viewer's evidence, builds the taste model and runs
// every generator.
func (e *Engine) buildModel(ctx context.Context, user core.User, generic bool) (*userModel, error) {
	return e.buildModelOf(ctx, user, generic, false)
}

// quickRows is a model of what the stored titles alone give. It is never stored.
func (e *Engine) quickRows(user core.User) (*userModel, error) {
	ctx, cancel := context.WithTimeout(homeBuildDB(e.ctx, true), e.opts.BuildTimeout)
	defer cancel()
	return e.buildModelOf(ctx, user, false, true)
}

func (e *Engine) buildModelOf(ctx context.Context, user core.User, generic, quick bool) (*userModel, error) {
	var librarySource libraryCandidateSource
	var sharedGate [2]string
	readSources := func(ctx context.Context) {
		librarySource, sharedGate = e.libraryCandidateSource(), [2]string{}
		if e.opts.SharedSectionGateRevisions != nil {
			ctx, cancel := context.WithTimeout(ctx, e.opts.BuildTimeout)
			defer cancel()
			if revs, err := e.opts.SharedSectionGateRevisions(ctx); err == nil {
				sharedGate = revs
			}
		}
	}
	readSources(ctx)
	ctx = core.WithCatalogViewer(ctx, &user)
	start := e.now()
	var ruleRevision int64
	if e.opts.CatalogRulesRevision != nil {
		ruleRevision = e.opts.CatalogRulesRevision(&user)
	}
	newBuilder := func() *builder {
		return &builder{e: e, ctx: ctx, user: user, generic: generic, now: start, touched: map[core.RatingKey]bool{},
			statuses: map[core.RatingKey]core.WatchStatus{}, memo: map[string][]core.Title{}, fits: map[core.RatingKey]fitMemo{},
			hydrateLeft: hydrateBudget}
	}
	b := newBuilder()
	fatigue := map[core.RatingKey]float64{}
	var preferenceRevision uint64
	var preferenceSignature string
	if generic {
		b.taste = buildTaste(tasteInput{userID: user.ID, now: start, loc: e.loc})
	} else {
		evidence, cancel := context.WithTimeout(ctx, e.opts.BuildTimeout)
		in, touched, err := e.gatherTaste(evidence, user)
		cancel()
		if err != nil {
			return nil, err
		}
		b.taste = buildTaste(in)
		preferenceRevision = in.preferenceRevision
		preferenceSignature = in.preferenceSignature
		b.touched = touched
		for k, days := range in.shownDays {
			if days >= 2 {
				fatigue[k] = clamp(float64(days-1)/5, 0, 1)
			}
		}
	}
	generate := func(ctx context.Context, b *builder, without []string, soFar func(generator int, made []*candRow)) ([]*candRow, error) {
		var rows []*candRow
		for i, g := range generators {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if slices.Contains(without, g.kind) {
				continue
			}
			stage, cancel := context.WithTimeout(ctx, e.opts.BuildTimeout)
			b.ctx = stage
			made := e.runGenerator(g, b)
			rows = append(rows, made...)
			b.sourceFailed = b.sourceFailed || stage.Err() != nil
			cancel()
			soFar(i, made)
		}
		return rows, nil
	}
	if quick {
		b.stored = true
		rows, err := generate(core.WithLocalResponse(ctx), b, slowGenerators, func(int, []*candRow) {})
		if err != nil {
			return nil, err
		}
		return &userModel{librarySource: librarySource, sharedGate: sharedGate, catalogRulesRevision: ruleRevision, user: user, taste: b.taste, rows: rows, fatigue: fatigue,
			builtAt: start, preferenceRevision: preferenceRevision, preferenceSignature: preferenceSignature, degraded: true, first: true, rules: modelRules}, nil
	}
	grow := func(int, []*candRow) {}
	if generic && e.lacksFirstModel() {
		// Charts can take minutes to arrive: the provider may be slow, and
		// after an update their writes wait for the copy of the old database.
		// Show what the stored titles alone give, and build again with them.
		first := newBuilder()
		first.taste, first.stored = b.taste, true
		model := func(rows []*candRow, partial bool) *userModel {
			return &userModel{librarySource: librarySource, sharedGate: sharedGate, catalogRulesRevision: ruleRevision, user: user, generic: true, taste: b.taste,
				rows: slices.Clone(rows), fatigue: fatigue, builtAt: start, degraded: true, first: true, partial: partial, rules: modelRules}
		}
		// What each generator has given so far. A row of the build below takes
		// the place of the same generator's first one, so none is there twice.
		made := make([][]*candRow, len(generators))
		rows, err := generate(core.WithLocalResponse(ctx), first, slowGenerators, func(i int, rows []*candRow) {
			made[i] = rows
			e.offerFirstRows(model(slices.Concat(made...), true))
		})
		if err != nil {
			return nil, err
		}
		draft := model(rows, true)
		draft.partial = e.firstModelUnfinished(ctx, draft)
		e.installFirstModel(draft)
		grow = func(i int, rows []*candRow) {
			if slices.ContainsFunc(rows, func(row *candRow) bool { return !candRowEmpty(row) }) {
				made[i] = rows
				next := model(slices.Concat(made...), draft.partial)
				next.step = draft.step + 1
				if next.partial {
					next.partial = e.firstModelUnfinished(ctx, next)
				}
				draft = next
				e.growFirstModel(next)
			}
		}
		if e.opts.Ready != nil {
			// Until the server listens the catalogue refuses to fetch charts.
			select {
			case <-e.opts.Ready:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			// The release check did not exist yet when the start began this build.
			readSources(ctx)
		}
	}
	rows, err := generate(ctx, b, nil, grow)
	if err != nil {
		return nil, err
	}
	features, cancel := context.WithTimeout(ctx, e.opts.BuildTimeout)
	defer cancel()
	b.ctx = features
	crowd, buzz := b.crowd().features(), b.buzz().scores()
	m := &userModel{librarySource: librarySource, sharedGate: sharedGate, catalogRulesRevision: ruleRevision, user: user, generic: generic, taste: b.taste, rows: rows, fatigue: fatigue, builtAt: start, preferenceRevision: preferenceRevision, preferenceSignature: preferenceSignature,
		degraded: b.sourceFailed || features.Err() != nil, crowd: crowd, buzz: buzz, rules: modelRules}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.took = e.now().Sub(start)
	return m, nil
}

// slowGenerators read the most: together they are more than half of a shared
// model's build. A first model does without their rows.
var slowGenerators = []string{KindShowcase, KindTopGenre, KindStandalone}

// lacksFirstModel reports that there is no shared model, stored or in memory.
func (e *Engine) lacksFirstModel() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.models[genericID] == nil
}

// firstHomeRows is how many rows a first Home should have before pages stop
// waiting for more and an app that keeps its list takes it. A new server has
// hardly any titles to make rows of until the charts have arrived.
const firstHomeRows = 6

type countedPageKey struct{}

// countedPage is a Home assembled only to see how many rows it has.
type countedPage struct{ model, shared *userModel }

// shownRowTitles is how many titles make a row on the screen a real one. Home
// fills empty places with shorter rows when it has nothing better.
const shownRowTitles = 4

// shownRows is how many real rows u's Home would have with model. Only the page
// itself knows: it asks for a number of titles per row, shows each title once,
// and follows the owner's layout and u's limits. Nothing of it is kept.
func (e *Engine) shownRows(ctx context.Context, u core.User, model, shared *userModel) int {
	if u.ID < 0 {
		u = core.User{}
	}
	ctx = context.WithValue(ctx, countedPageKey{}, countedPage{model, shared})
	hubs, err := e.HomeHubsFor(ctx, &u, core.HubContext{Now: e.now().In(e.loc)}, libraryCardWindow)
	if err != nil {
		return 0
	}
	rows := 0
	for _, hub := range hubs {
		if len(hub.Items) >= shownRowTitles || len(hub.Collections) >= shownRowTitles {
			rows++
		}
	}
	return rows
}

// firstModelUnfinished reports whether the viewer who asked for Home would see
// only a few rows of the first model m.
func (e *Engine) firstModelUnfinished(ctx context.Context, m *userModel) bool {
	e.mu.Lock()
	u := e.users[e.firstViewer]
	e.mu.Unlock()
	return e.shownRows(ctx, u, m, m) < firstHomeRows
}

// unknownTaste reports a viewer nothing at all is known about. Only then are
// their own model and the shared one made of the same rows, and fewer of them
// a flaw. One film watched can rightly give a shorter page.
func (m *userModel) unknownTaste() bool {
	return m.taste == nil || len(m.taste.Evidence) == 0
}

// thinModelTries is how often a viewer's first model may be thinner than the
// shared Home before it is taken as it is.
const thinModelTries = 3

var errThinModel = errors.New("personalize: the shared Home has more rows")

// fillFirstModel keeps a viewer's first model from taking rows off the screen.
// On a new server it is built beside the shared one, while the first titles are
// being stored, and can come to a row a moment before there are enough for it.
// A model with fewer rows than the shared Home is built again, now that they
// are there, and does not replace it as long as it has fewer.
func (e *Engine) fillFirstModel(ctx context.Context, u core.User, m *userModel) (*userModel, error) {
	thin := func(m *userModel) bool {
		e.mu.Lock()
		shared := e.models[genericID]
		e.mu.Unlock()
		if shared == nil || !m.unknownTaste() {
			return false
		}
		rows, shown := e.shownRows(ctx, u, m, shared), e.shownRows(ctx, u, shared, shared)
		if rows < shown {
			e.log.Debug("personalize: first model is thinner than the shared Home", "user", u.ID, "rows", rows, "shown", shown)
		}
		return rows < shown
	}
	if !thin(m) {
		return m, nil
	}
	e.forgetSharedBrowses()
	again, err := e.buildModel(ctx, u, false)
	if err != nil {
		return nil, err
	}
	if !thin(again) {
		return again, nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.thinModels == nil {
		e.thinModels = make(map[int64]int)
	}
	if e.thinModels[u.ID]++; e.thinModels[u.ID] < thinModelTries {
		return nil, errThinModel
	}
	delete(e.thinModels, u.ID)
	return again, nil
}

// refillFirstModels builds the models again that were finished before the
// first shared one was whole and have fewer rows than it.
func (e *Engine) refillFirstModels(ctx context.Context, shared *userModel) {
	e.mu.Lock()
	early := make(map[int64]*userModel)
	users := make(map[int64]core.User)
	for id, m := range e.models {
		if id != genericID && m != nil && m.unknownTaste() {
			early[id], users[id] = m, e.users[id]
		}
	}
	e.mu.Unlock()
	for id, m := range early {
		if e.shownRows(ctx, users[id], m, shared) < e.shownRows(ctx, users[id], shared, shared) {
			e.forgetSharedBrowses()
			e.request(id)
		}
	}
}

// growFirstModel serves m, the first model with one more row of the whole
// build in it. It never takes the place of a whole model.
func (e *Engine) growFirstModel(m *userModel) {
	e.mu.Lock()
	old := e.models[genericID]
	if old != nil && !old.first {
		e.mu.Unlock()
		return
	}
	e.models[genericID] = m
	if !m.partial {
		e.firstModelReady.Do(func() { close(e.firstModel) })
	}
	e.mu.Unlock()
	core.HomeWorkSettled()
}

// installFirstModel serves m until the build it belongs to is complete, if
// there is no shared model yet. It is never stored. Pages go on waiting while
// it has only a few rows (firstHomeRows).
func (e *Engine) installFirstModel(m *userModel) {
	e.mu.Lock()
	e.firstRows = nil
	installed := e.serveFirstRows(m)
	if !m.partial {
		e.firstModelReady.Do(func() { close(e.firstModel) })
	}
	e.mu.Unlock()
	if installed {
		core.HomeWorkSettled()
	}
}

// offerFirstRows keeps the rows of a first model that is still being built, for
// pages whose wait ends before it is done.
func (e *Engine) offerFirstRows(m *userModel) {
	e.mu.Lock()
	e.firstRows = m
	e.mu.Unlock()
}

// serveFirstRows serves m unless there is something better. e.mu is held.
func (e *Engine) serveFirstRows(m *userModel) bool {
	if m == nil || m == e.models[genericID] || !slices.ContainsFunc(m.rows, func(row *candRow) bool { return !candRowEmpty(row) }) {
		return false
	}
	if old := e.models[genericID]; old != nil && !old.partial {
		return false
	}
	e.models[genericID] = m
	e.log.Debug("personalize: first rows ready", "rows", len(m.rows), "partial", m.partial, "took", e.now().Sub(m.builtAt))
	return true
}

// awaitFirstModel lets a page wait for the first shared model there has ever
// been. Without one it would show two or three rows, and the apps ask for Home
// again only when it is opened again. All pages share one wait, and none
// spends more than half of its own time on it. When it ends too early they get
// the rows that are ready.
func (e *Engine) awaitFirstModel(ctx context.Context, viewer int64) {
	if e.opts.FirstModelWait <= 0 {
		return
	}
	e.mu.Lock()
	if shared := e.models[genericID]; e.models[viewer] != nil || shared != nil && !shared.partial {
		e.serveFirstRows(e.firstRows) // more of them may be ready by now
		e.mu.Unlock()
		return
	}
	defer func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.serveFirstRows(e.firstRows)
	}()
	now := time.Now()
	e.firstViewer = viewer
	if e.firstModelBy.IsZero() {
		e.firstModelBy = now.Add(e.opts.FirstModelWait)
	}
	wait := e.firstModelBy.Sub(now)
	ready := e.firstModel
	e.mu.Unlock()
	if deadline, ok := ctx.Deadline(); ok {
		wait = min(wait, deadline.Sub(now)/2)
	}
	if wait <= 0 {
		return
	}
	f := e.ensureModel(genericID)
	e.waitForModel(genericID, f)
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ready:
	case <-f.done:
	case <-timer.C:
	case <-ctx.Done():
	}
}

// ownRows are the quick rows of a viewer with limits who has no model yet. All but done
// is guarded by Engine.mu.
type ownRows struct {
	done    chan struct{}
	limits  string    // that they were chosen with
	by      time.Time // no page waits longer. Zero while they stand in line
	used    time.Time
	waiting bool       // they are being made, or stand in line for it
	model   *userModel // nil when there are none
	// page is model with what it lacks from the shared model pageOf.
	page, pageOf *userModel
}

// with is the quick rows and, for what they lack, the shared ones: no page has fewer
// rows for the viewer's own. The quick rows leave out the generators that read the most,
// such as the best of each genre. The order is that of the shared model.
func (o *ownRows) with(shared *userModel) *userModel {
	if shared == nil {
		return o.model
	}
	if o.page != nil && o.pageOf == shared {
		return o.page
	}
	own := map[string][]*candRow{} // by kind
	ids := map[string]bool{}
	for _, row := range o.model.rows {
		if !candRowEmpty(row) {
			own[row.kind], ids[row.id] = append(own[row.kind], row), true
		}
	}
	more := map[string]int{} // how many rows of a kind only the shared model has
	for _, row := range shared.rows {
		more[row.kind]++
	}
	for kind, rows := range own {
		more[kind] -= len(rows)
	}
	page := *o.model
	page.rows = nil
	for _, row := range shared.rows {
		page.rows = append(page.rows, own[row.kind]...)
		delete(own, row.kind)
		if more[row.kind] > 0 && !ids[row.id] {
			page.rows = append(page.rows, row)
			more[row.kind]--
		}
	}
	for _, row := range o.model.rows {
		if own[row.kind] != nil {
			page.rows = append(page.rows, own[row.kind]...)
			delete(own, row.kind)
		}
	}
	o.page, o.pageOf = &page, shared
	return o.page
}

// ownRowsAtOnce is how many viewers' quick rows are made at the same time: each reads the
// library, and after an update everybody with limits needs some.
const ownRowsAtOnce = 2

// viewerLimits is "" for a viewer who may see everything.
func viewerLimits(user core.User) string {
	if user.MaxContentRating == "" && len(user.AllowedLibraries) == 0 {
		return ""
	}
	libraries := slices.Clone(user.AllowedLibraries)
	slices.Sort(libraries)
	return fmt.Sprintf("%q%v", user.MaxContentRating, libraries)
}

// awaitOwnRows gives a viewer with limits rows of their own before their model is
// built, which takes half a minute and longer after an update. The shared rows are made
// for somebody who may see everything: a child would find three to eight titles left on
// each. The titles that are stored give full ones within a second or two. All questions
// of a viewer share one wait. Who finds no place gets the shared rows, and full ones at
// the next opening.
func (e *Engine) awaitOwnRows(ctx context.Context, user core.User) {
	limits := viewerLimits(user)
	if e.opts.FirstModelWait <= 0 || user.ID <= 0 || limits == "" {
		return
	}
	now := time.Now()
	e.mu.Lock()
	if e.closed || e.models[user.ID] != nil {
		e.mu.Unlock()
		return
	}
	own := e.ownRows[user.ID]
	if own == nil || own.limits != limits {
		own = &ownRows{done: make(chan struct{}), limits: limits, waiting: true}
		if e.ownRows == nil {
			e.ownRows = map[int64]*ownRows{}
		}
		e.ownRows[user.ID] = own
		if e.ownRowsMade < ownRowsAtOnce {
			e.ownRowsMade++
			own.by = now.Add(e.opts.FirstModelWait)
			e.work.Add()
			e.wg.Go(func() { e.makeOwnRows(user, own) })
		} else {
			e.ownRowsLine = append(e.ownRowsLine, ownRowsWaiter{user, own})
		}
	}
	own.used = now
	wait := own.by.Sub(now)
	e.mu.Unlock()
	if deadline, ok := ctx.Deadline(); ok {
		wait = min(wait, deadline.Sub(now)/2)
	}
	if wait <= 0 {
		return
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-own.done:
	case <-timer.C:
	case <-ctx.Done():
	}
}

type ownRowsWaiter struct {
	user core.User
	rows *ownRows
}

// makeOwnRows makes the quick rows of a viewer, and then those of whoever is next.
func (e *Engine) makeOwnRows(user core.User, own *ownRows) {
	defer e.work.Done()
	for {
		m, err := e.quickRows(user)
		if err != nil && e.ctx.Err() == nil {
			e.log.Debug("personalize: first rows of a viewer failed", "user", user.ID, "err", err)
		}
		e.mu.Lock()
		own.model, own.waiting = m, false
		close(own.done)
		next := ownRowsWaiter{}
		for len(e.ownRowsLine) > 0 && next.rows == nil && !e.closed {
			next, e.ownRowsLine = e.ownRowsLine[0], e.ownRowsLine[1:]
			if e.ownRows[next.user.ID] != next.rows {
				next.rows = nil // they have a model by now, or other limits
			}
		}
		if next.rows == nil {
			e.ownRowsMade--
		} else {
			next.rows.by = time.Now().Add(e.opts.FirstModelWait)
		}
		e.mu.Unlock()
		if m != nil {
			e.log.Debug("personalize: first rows ready", "user", user.ID, "rows", len(m.rows), "took", e.now().Sub(m.builtAt))
			core.HomeWorkSettled()
		}
		if next.rows == nil {
			return
		}
		user, own = next.user, next.rows
	}
}

// ownRowsPending reports whether a page has the shared rows although the viewer's own
// are on their way.
func (e *Engine) ownRowsPending(viewer int64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	own := e.ownRows[viewer]
	return own != nil && own.waiting && e.models[viewer] == nil
}

func (e *Engine) runGenerator(g generator, b *builder) (rows []*candRow) {
	defer func() {
		if v := recover(); v != nil {
			e.log.Error("personalize: row generator panicked", "kind", g.kind, "panic", v)
			rows = nil
		}
	}()
	stats := &rowFilterStats{}
	b.tally = stats
	defer func() { b.tally = nil }()
	rows = g.run(b)
	// Counts are only unambiguous for a generator's single row.
	if len(rows) == 1 && rows[0].filtered == nil {
		rows[0].filtered = stats
	}
	return rows
}

// buildTaste builds only the taste model (owner views, PersonalScorer).
func (e *Engine) buildTaste(ctx context.Context, user core.User) (*Taste, map[core.RatingKey]int, error) {
	type result struct {
		taste *Taste
		shown map[core.RatingKey]int
	}
	// The same detail request scores several related hubs. Reuse its evidence
	// only within that request and viewer, never across requests or engines.
	r, err := reqmemo.Do(ctx, fmt.Sprintf("personalize:taste:%p:%#v", e, user), func() (result, error) {
		in, _, err := e.gatherTaste(ctx, user)
		if err != nil {
			return result{}, err
		}
		return result{taste: buildTaste(in), shown: in.shownDays}, nil
	})
	return r.taste, r.shown, err
}

// gatherTaste collects a viewer's evidence: history, statuses, plays,
// impressions without plays, Trakt history and overrides, and resolves
// the titles involved.
func (e *Engine) gatherTaste(ctx context.Context, user core.User) (tasteInput, map[core.RatingKey]bool, error) {
	now := e.now()
	in := tasteInput{userID: user.ID, now: now, loc: e.loc, halfLife: e.opts.HalfLife,
		statuses: map[core.RatingKey]core.WatchStatus{}, titles: map[core.RatingKey]core.Title{}}
	if e.opts.Favorites != nil {
		favorites, err := e.opts.Favorites(ctx, &user)
		if err != nil {
			return in, nil, fmt.Errorf("favorites: %w", err)
		}
		in.favorites = favorites
	}
	if e.opts.NotInterestedSnapshot != nil {
		signals, revision, err := e.opts.NotInterestedSnapshot(ctx, &user)
		if err != nil {
			return in, nil, fmt.Errorf("not interested: %w", err)
		}
		in.notInterested, in.preferenceRevision = signals, revision
		_, in.preferenceSignature = snapshotSet(signals, revision)
	} else if e.opts.NotInterested != nil {
		signals, err := e.opts.NotInterested(ctx, &user)
		if err != nil {
			return in, nil, fmt.Errorf("not interested: %w", err)
		}
		in.notInterested = signals
	}
	touched := map[core.RatingKey]bool{}
	var err error
	if e.state != nil {
		if in.history, err = e.state.History(ctx, user.ID, time.Time{}, 1500); err != nil {
			return in, nil, fmt.Errorf("history: %w", err)
		}
		inprog, err := e.state.InProgress(ctx, user.ID, 100)
		if err != nil {
			return in, nil, fmt.Errorf("in progress: %w", err)
		}
		keySet := map[core.RatingKey]bool{}
		for _, h := range in.history {
			keySet[h.Key], keySet[tasteKey(h.Key)] = true, true
		}
		for _, ws := range inprog {
			keySet[ws.Key], keySet[tasteKey(ws.Key)] = true, true
		}
		keys := make([]core.RatingKey, 0, len(keySet))
		for k := range keySet {
			keys = append(keys, k)
		}
		if in.statuses, err = e.state.GetMany(ctx, user.ID, keys); err != nil {
			return in, nil, fmt.Errorf("statuses: %w", err)
		}
	}
	// Plays on Trakt from other apps count as completions for titles the
	// local log has never seen.
	if th, ok := e.trakt.(recommend.TraktHistorySource); ok && e.trakt != nil {
		tctx, cancel := context.WithTimeout(ctx, e.opts.SourceTimeout)
		hist, err := th.PullHistory(tctx, user.ID, 300)
		cancel()
		if err != nil {
			e.log.Debug("personalize: trakt history failed", "user", user.ID, "err", err)
		}
		local := map[core.RatingKey]bool{}
		for _, h := range in.history {
			local[tasteKey(h.Key)] = true
		}
		for _, h := range hist {
			if !local[tasteKey(h.Key)] {
				h.Completed = true
				in.history = append(in.history, h)
			}
		}
		sort.SliceStable(in.history, func(i, j int) bool { return in.history[i].ViewedAt.After(in.history[j].ViewedAt) })
	}
	if in.plays, err = e.store.plays(ctx, user.ID, now.AddDate(-1, 0, 0)); err != nil {
		return in, nil, fmt.Errorf("plays: %w", err)
	}
	shown, err := e.store.shownDays(ctx, user.ID, now.AddDate(0, 0, -30))
	if err != nil {
		return in, nil, fmt.Errorf("impressions: %w", err)
	}
	if in.overrides, err = e.store.overrides(ctx, user.ID); err != nil {
		return in, nil, fmt.Errorf("overrides: %w", err)
	}

	for _, h := range in.history {
		touched[tasteKey(h.Key)] = true
	}
	for k, ws := range in.statuses {
		if ws.ViewCount > 0 || ws.ViewOffset > 0 || ws.UserRating > 0 {
			touched[tasteKey(k)] = true
		}
	}
	for _, p := range in.plays {
		touched[p.tasteKey] = true
	}
	in.shownDays = map[core.RatingKey]int{}
	for k, d := range shown {
		if !touched[tasteKey(k)] {
			in.shownDays[k] = d
		}
	}

	// Resolve titles: most recent activity first, then the most-ignored.
	type kt struct {
		k  core.RatingKey
		at time.Time
	}
	latest := map[core.RatingKey]time.Time{}
	for _, h := range in.history {
		if tk := tasteKey(h.Key); h.ViewedAt.After(latest[tk]) {
			latest[tk] = h.ViewedAt
		}
	}
	for k, ws := range in.statuses {
		tk := tasteKey(k)
		if _, ok := latest[tk]; !ok && (ws.ViewCount > 0 || ws.ViewOffset > 0 || ws.UserRating > 0) {
			latest[tk] = ws.LastViewedAt
		}
	}
	for _, p := range in.plays {
		if p.updated.After(latest[p.tasteKey]) {
			latest[p.tasteKey] = p.updated
		}
	}
	for _, favorite := range in.favorites {
		if favorite.Key != 0 {
			key := tasteKey(favorite.Key)
			if _, ok := latest[key]; !ok || favorite.AddedAt.After(latest[key]) {
				latest[key] = favorite.AddedAt
			}
		}
	}
	for _, signal := range in.notInterested {
		if signal.Key != 0 {
			key := tasteKey(signal.Key)
			if _, ok := latest[key]; !ok || signal.AddedAt.After(latest[key]) {
				latest[key] = signal.AddedAt
			}
		}
	}
	order := make([]kt, 0, len(latest))
	for k, at := range latest {
		order = append(order, kt{k, at})
	}
	sort.Slice(order, func(i, j int) bool {
		if !order[i].at.Equal(order[j].at) {
			return order[i].at.After(order[j].at)
		}
		return order[i].k < order[j].k
	})
	if len(order) > 250 {
		order = order[:250]
	}
	ignored := make([]kt, 0, len(in.shownDays))
	for k, d := range in.shownDays {
		if d >= 3 {
			ignored = append(ignored, kt{tasteKey(k), time.Unix(int64(d), 0)})
		}
	}
	sort.Slice(ignored, func(i, j int) bool {
		if !ignored[i].at.Equal(ignored[j].at) {
			return ignored[i].at.After(ignored[j].at)
		}
		return ignored[i].k < ignored[j].k
	})
	if len(ignored) > 60 {
		ignored = ignored[:60]
	}
	requested := append(order, ignored...)
	keys := make([]core.RatingKey, 0, len(requested))
	for _, x := range requested {
		keys = append(keys, x.k)
	}
	cached := mirroredTitles(ctx, e.catalog, keys)
	for _, x := range requested {
		if ctx.Err() != nil {
			return in, nil, ctx.Err()
		}
		if _, ok := in.titles[x.k]; ok {
			continue
		}
		if t, err := historyTitle(ctx, e.catalog, cached, x.k); err == nil && t != nil {
			in.titles[x.k] = *t
		}
	}
	return in, touched, nil
}

// ---- server-wide row statistics ---------------------------------------------------

type statsSnapshot struct {
	revision uint64
	at       time.Time
	global   map[string]arm           // by prior kind
	users    map[int64]map[string]arm // by user, kind
}

// statsWindow is how far back row engagement counts for the bandit.
const statsWindow = 90 * 24 * time.Hour

func (e *Engine) invalidateStats() {
	e.statsMu.Lock()
	e.statsInvalidated = time.Now()
	e.statsMu.Unlock()
}

func (e *Engine) computeStats(ctx context.Context) (*statsSnapshot, error) {
	since := e.now().Add(-statsWindow)
	shows, err := e.store.kindShows(ctx, since)
	if err != nil {
		return nil, err
	}
	plays, err := e.store.plays(ctx, 0, since)
	if err != nil {
		return nil, err
	}
	plays = sessions(plays, e.loc)
	s := &statsSnapshot{at: e.now(), global: map[string]arm{}, users: map[int64]map[string]arm{}}
	user := func(id int64) map[string]arm {
		if s.users[id] == nil {
			s.users[id] = map[string]arm{}
		}
		return s.users[id]
	}
	for uid, kinds := range shows {
		for kind, n := range kinds {
			u := user(uid)
			a := u[kind]
			a.shows += n
			u[kind] = a
			g := s.global[priorKind(kind)]
			g.shows += n
			s.global[priorKind(kind)] = g
		}
	}
	// (surface, kind) arms (surfaces.go): the same evidence split by the
	// screen it was served on.
	surf, err := e.store.surfaceShows(ctx, since)
	if err != nil {
		return nil, err
	}
	for uid, keys := range surf {
		for key, n := range keys {
			surface, kind, _ := strings.Cut(key, "|")
			u := user(uid)
			a := u[key]
			a.shows += n
			u[key] = a
			gk := surfaceKey(surface, priorKind(kind))
			g := s.global[gk]
			g.shows += n
			s.global[gk] = g
		}
	}
	for _, p := range plays {
		if p.kind == "" {
			continue
		}
		u := user(p.userID)
		a := u[p.kind]
		a.reward += p.reward()
		u[p.kind] = a
		g := s.global[priorKind(p.kind)]
		g.reward += p.reward()
		s.global[priorKind(p.kind)] = g
		surface := surfaceOfHub(p.hubID)
		sk := surfaceKey(surface, p.kind)
		a = u[sk]
		a.reward += p.reward()
		u[sk] = a
		gk := surfaceKey(surface, priorKind(p.kind))
		g = s.global[gk]
		g.reward += p.reward()
		s.global[gk] = g
	}
	// A kind cannot earn more reward than it had row-days (several plays
	// from one row on one day are one success for the Beta posterior).
	clampArm := func(a arm) arm {
		if a.reward > a.shows {
			a.shows = a.reward
		}
		return a
	}
	for k, a := range s.global {
		s.global[k] = clampArm(a)
	}
	for _, kinds := range s.users {
		for k, a := range kinds {
			kinds[k] = clampArm(a)
		}
	}
	return s, nil
}

// ---- owner collection rows ---------------------------------------------------------

type ownerEntry struct {
	published uint64
	rows      []core.CollectionRow
	at        time.Time
	nextRetry time.Time
	partial   bool
	loading   bool
	done      chan struct{}
}

type ownerGoodEntry struct {
	row         core.CollectionRow // last complete data
	at          time.Time
	partial     *core.CollectionRow // served only before a complete result exists
	outcome     core.RowRefreshOutcome
	lastAttempt time.Time
	nextRetry   time.Time
	attempt     uint64
	day         string
	gone        bool
}

func candRowEmpty(r *candRow) bool {
	if r == nil {
		return true
	}
	if r.hub != nil && (len(r.hub.Items) > 0 || len(r.hub.Collections) > 0) ||
		r.scoped != nil && len(r.scoped.Titles) > 0 ||
		len(r.items) > 0 || len(r.relaxed) > 0 {
		return false
	}
	for _, groups := range []map[core.MediaType][]candItem{r.typed, r.relaxedTyped} {
		for _, list := range groups {
			if len(list) > 0 {
				return false
			}
		}
	}
	return true
}

func mergeDegradedModelRows(dst, prev []*candRow) []*candRow {
	if len(prev) == 0 {
		return dst
	}
	type rowKey struct{ kind, id string }
	idx := make(map[rowKey]int, len(dst))
	out := slices.Clone(dst)
	for i, r := range out {
		idx[rowKey{r.kind, r.id}] = i
	}
	for _, old := range prev {
		if candRowEmpty(old) {
			continue
		}
		switch old.kind {
		case KindContinue, KindUpNext, KindFavorites:
			continue
		}
		k := rowKey{old.kind, old.id}
		if i, ok := idx[k]; ok {
			if candRowEmpty(out[i]) {
				out[i] = old
			}
		} else {
			idx[k] = len(out)
			out = append(out, old)
		}
	}
	return out
}

// ownerRowsTTL is how long owner collection rows are reused per context.
const ownerRowsTTL = 5 * time.Minute
const ownerRowsRetryTTL = 15 * time.Second

// InvalidateOwnerRows drops cached owner collection rows and assembled-page
// memos so collection creates, edits, deletes and rebuilds take effect on the
// next Home or section request.
func (e *Engine) InvalidateOwnerRows() {
	e.clearOwnerRows()
	e.notify("owner_rows")
}

func (e *Engine) clearOwnerRows() {
	e.mu.Lock()
	for _, ent := range e.owner {
		ent.rows, ent.at = nil, time.Time{}
	}
	clear(e.owner)
	for key, source := range e.ownerGood {
		source.nextRetry = time.Time{}
		e.ownerGood[key] = source
	}
	e.layoutVer++
	e.ownerVer++
	e.ownerServed = false
	e.mu.Unlock()
	e.memoMu.Lock()
	e.memo = map[memoKey]*memoEntry{}
	e.memoMu.Unlock()
}

// InvalidateViewerOwnerRows refreshes placed rows affected by a viewer's watchlist.
func (e *Engine) InvalidateViewerOwnerRows(viewerID int64) {
	if viewerID <= 0 {
		return
	}
	e.clearViewerOwnerRows(viewerID)
	e.notify("owner_rows:" + strconv.FormatInt(viewerID, 10))
}

func (e *Engine) clearViewerOwnerRows(viewerID int64) {
	prefix := strconv.FormatInt(viewerID, 10) + "|"
	e.mu.Lock()
	defer e.mu.Unlock()
	for key, ent := range e.owner {
		if strings.HasPrefix(key, prefix) {
			ent.rows, ent.at = nil, time.Time{}
			delete(e.owner, key)
		}
	}
	for key := range e.ownerGood {
		if strings.HasPrefix(key, prefix) {
			delete(e.ownerGood, key)
		}
	}
	e.layoutVer++
	e.ownerVer++
	e.ownerServed = false
}

func (e *Engine) ownerViewerScope(user *core.User, pl *pagePlan) (prefix, viewerScope string) {
	var ruleRevision int64
	if e.opts.CatalogRulesRevision != nil {
		ruleRevision = e.opts.CatalogRulesRevision(user)
	}
	viewerScope = fmt.Sprint("|rules:", ruleRevision) + "|" + string(pl.key) + "|" + fmt.Sprint(user.MaxContentRating, user.AllowedLibraries, user.IsOwner) + "|"
	prefix = strconv.FormatInt(user.ID, 10) + "|"
	return prefix, viewerScope
}

func (e *Engine) ownerScopeKey(user *core.User, pl *pagePlan) (prefix, scope string) {
	placed := slices.Clone(pl.placedCollections(user.ID, nil))
	slices.Sort(placed)
	hash := fnv.New64a()
	for _, id := range placed {
		_, _ = hash.Write([]byte(id + "\x00"))
	}
	prefix, viewerScope := e.ownerViewerScope(user, pl)
	return prefix, viewerScope + strconv.FormatUint(hash.Sum64(), 10)
}

// ownerSources names the last-good entry of every source a page places.
// A placed row depends on the viewer's limits, the catalogue rules, the
// source's own saved definition and the libraries it is scoped to. It never
// depends on the page that places it, so every page placing the same source
// shares one entry: the first read of a page serves a row another page has
// already read instead of omitting it while its own read runs.
type ownerSources struct {
	prefix    string
	revisions map[string]string
	scopes    map[string]core.CollectionRowScopes
}

func (e *Engine) ownerSourcesFor(user *core.User, revisions map[string]string, scopes map[string]core.CollectionRowScopes) ownerSources {
	var ruleRevision int64
	if e.opts.CatalogRulesRevision != nil {
		ruleRevision = e.opts.CatalogRulesRevision(user)
	}
	// Keep the viewer id first: clearViewerOwnerRows drops a viewer's
	// entries by that prefix.
	prefix := strconv.FormatInt(user.ID, 10) + "|source|rules:" + strconv.FormatInt(ruleRevision, 10) + "|" +
		fmt.Sprint(user.MaxContentRating, user.AllowedLibraries, user.IsOwner) + "|"
	return ownerSources{prefix: prefix, revisions: revisions, scopes: scopes}
}

// base is the source's entry before any library scope. A changed saved
// definition or access policy names a new entry, so a last-good row is never
// reused across it.
func (s ownerSources) base(id string) string {
	if revision := s.revisions[id]; revision != "" {
		return s.prefix + id + "\x01" + revision
	}
	return s.prefix + id
}

func (s ownerSources) key(id string) string {
	return ownerRowSourceKey(s.base(id), s.scopes[id].CacheKey)
}

// standInOwnerRowsLocked serves the rows already read for these sources by
// any page, then rows the same page published for an earlier placed set,
// while this placed set is loading.
func (e *Engine) standInOwnerRowsLocked(prefix, day, prevDay, viewerScope string, placed []string, sources ownerSources) ([]core.CollectionRow, time.Time) {
	e.ownerServed = true
	byID := make(map[string]core.CollectionRow, len(placed))
	atByID := make(map[string]time.Time, len(placed))
	missing := make(map[string]bool, len(placed))
	for _, id := range placed {
		baseKey := sources.base(id)
		key := sources.key(id)
		g, ok := e.ownerGood[key]
		if !ok && key != baseKey {
			g, ok = e.ownerGood[baseKey]
		}
		if row, at, found := g.served(); found {
			byID[id], atByID[id] = row, at
		} else if !ok {
			missing[id] = true
		}
	}
	collect := func(keyPrefix string) {
		for k, ent := range e.owner {
			if ent == nil || ent.at.IsZero() || !strings.HasPrefix(k, keyPrefix) {
				continue
			}
			for _, cr := range ent.rows {
				if !missing[cr.CollectionID] {
					continue
				}
				if prevAt := atByID[cr.CollectionID]; prevAt.IsZero() || ent.at.After(prevAt) {
					byID[cr.CollectionID] = cr
					atByID[cr.CollectionID] = ent.at
				}
			}
		}
		for id := range byID {
			delete(missing, id)
		}
	}
	if len(missing) > 0 {
		collect(prefix + day + viewerScope)
	}
	if len(missing) > 0 {
		collect(prefix + prevDay + viewerScope)
	}
	if len(byID) == 0 {
		return nil, time.Time{}
	}
	out := make([]core.CollectionRow, 0, len(placed))
	var latest time.Time
	for _, id := range placed {
		if cr, ok := byID[id]; ok {
			out = append(out, cr)
			if crAt := atByID[id]; crAt.After(latest) {
				latest = crAt
			}
		}
	}
	return out, latest
}

func (e *Engine) cachedOwnerCollection(user *core.User, hc core.HubContext, pl *pagePlan, collID string) (core.CollectionRow, bool) {
	if user == nil || collID == "" || e.opts.Collections == nil {
		return core.CollectionRow{}, false
	}
	prefix, viewerScope := e.ownerViewerScope(user, pl)
	requests, _ := e.ownerRowScopes(pl, user)
	day := hc.Now.Format("2006-01-02")
	prevDay := hc.Now.AddDate(0, 0, -1).Format("2006-01-02")
	e.mu.Lock()
	rows, _ := e.standInOwnerRowsLocked(prefix, day, prevDay, viewerScope, []string{collID}, e.ownerSourcesFor(user, nil, requests))
	e.mu.Unlock()
	if len(rows) > 0 {
		return rows[0], true
	}
	return core.CollectionRow{}, false
}

type publishedLayoutRows interface {
	LayoutPublishedRow(context.Context, *core.User, core.HubContext, string) (*core.CollectionRow, error)
}

type publishedHomeRows interface {
	HomeRowsFor(context.Context, *core.User, core.HubContext) ([]core.CollectionRow, error)
}

// Fill cold Designer rows from the collection's own stored membership.
// Keep the asynchronously published layout snapshot for expensive sources.
func (e *Engine) fillPublishedOwnerRows(ctx context.Context, user *core.User, hc core.HubContext, placed []string, rows []core.CollectionRow, sources ownerSources, limited bool) (filled []core.CollectionRow, loaded, unread bool) {
	if len(rows) == len(placed) {
		return rows, false, false
	}
	reader, indexed := e.opts.Collections.(publishedLayoutRows)
	bulk, bulkRead := e.opts.Collections.(publishedHomeRows)
	if !indexed && !bulkRead {
		return rows, false, false
	}
	existing := make(map[string]core.CollectionRow, len(rows))
	for _, row := range rows {
		existing[row.CollectionID] = row
	}
	if !indexed {
		// Bulk readers expose saved Home membership through published read mode.
		published, err := bulk.HomeRowsFor(core.WithPublishedCollectionReads(ctx), user, hc)
		if err != nil {
			return rows, false, true
		}
		for _, row := range published {
			if _, have := existing[row.CollectionID]; !have {
				existing[row.CollectionID] = row
			}
		}
	}
	var missing []string
	for _, id := range placed {
		if _, have := existing[id]; !have && indexed && !strings.HasPrefix(id, seasonalTemplateRef) && !strings.HasPrefix(id, "plugin:") {
			missing = append(missing, id)
		}
	}
	read, unread := readPageRows(ctx, limited, missing, func(ctx context.Context, id string) (*core.CollectionRow, error) {
		// The build behind this page reads the same rows. Take what it has.
		e.mu.Lock()
		good := e.ownerGood[sources.key(id)]
		e.mu.Unlock()
		if row, _, ok := good.served(); ok {
			return &row, nil
		}
		if scope := sources.scopes[id]; scope.Select != nil {
			ctx = core.WithCollectionRowScopes(ctx, scope)
		}
		return reader.LayoutPublishedRow(ctx, user, hc, id)
	})
	var result []core.CollectionRow
	for _, id := range placed {
		if row, have := existing[id]; have {
			result = append(result, row)
		} else if row := read[id]; row != nil {
			result = append(result, *row)
		}
	}
	return result, len(read) > 0 || len(result) > len(rows), unread
}

const (
	// pageRowReaders is how many of its rows a page reads at once. It is less
	// than PostgreSQL's catalogue pool, so one Home never takes all of it.
	pageRowReaders = 3
	// pageRowsWait is how long the rows of one page may take together. The
	// others are on the next page.
	pageRowsWait = 2500 * time.Millisecond
)

// readPageRows reads the rows of a page, the first ones first. unread reports
// that some could not be read, or not in time. A row that is gone or empty is
// neither read nor unread.
func readPageRows(ctx context.Context, limited bool, ids []string, load func(context.Context, string) (*core.CollectionRow, error)) (read map[string]*core.CollectionRow, unread bool) {
	if len(ids) == 0 {
		return nil, false
	}
	if limited {
		until, _ := reqmemo.Do(ctx, "personalize:page-rows-until", func() (time.Time, error) { return time.Now().Add(pageRowsWait), nil })
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, until)
		defer cancel()
	}
	jobs := make(chan string, len(ids))
	for _, id := range ids {
		jobs <- id
	}
	close(jobs)
	read = make(map[string]*core.CollectionRow, len(ids))
	var mu sync.Mutex
	var readers sync.WaitGroup
	for range min(pageRowReaders, len(ids)) {
		readers.Go(func() {
			for id := range jobs {
				var row *core.CollectionRow
				err := ctx.Err()
				if err == nil {
					row, err = load(ctx, id)
				}
				mu.Lock()
				if err == nil && row != nil {
					read[id] = row
				}
				unread = unread || err != nil && !errors.Is(err, core.ErrNotFound)
				mu.Unlock()
			}
		})
	}
	readers.Wait()
	return read, unread
}

// ownerRows serves the last published placed rows for this viewer and page.
// A new context can use the previous publication while it refreshes in the
// background. A page read for the first time serves the rows any other page
// already read for the same sources, so it never shows fewer rows than a
// warm read while its own read runs. A Designer preview can join the first
// read of a source that has no published membership reader.
func (e *Engine) ownerRows(ctx context.Context, user *core.User, hc core.HubContext, section core.MediaType, pl *pagePlan, wait bool, model *userModel) ([]*candRow, int64) {
	ctx = core.WithCatalogViewer(ctx, user)
	placed := pl.placedCollections(user.ID, nil)
	for _, r := range pl.derived {
		if r.Source == core.RowSourceSeasonal && (!pl.onlyFixed() || r.Status == "always") {
			r.seasonalCollection = r.seasonalCollectionAt(user.ID, hc)
			if id := r.seasonalCollection; id != "" && !slices.Contains(placed, id) {
				pl.seasonalOnly = id
				placed = append(placed, id)
			}
		}
	}
	if e.opts.Collections == nil || len(placed) == 0 {
		return nil, 0
	}
	requests, scopeKey := e.ownerRowScopes(pl, user)
	leadRead, _ := ctx.Value(homeLeadReadKey{}).(bool)
	movieOverlap := plexMoviesSectionScope(ctx) && (AppPageKeysOnly(ctx) || leadRead)
	if !wait && (core.LiveApp(ctx) == "vela" && core.LocalResponse(ctx) ||
		movieOverlap && core.PublishedCollectionReads(ctx)) {
		if rows, complete := e.materializedOwnerRows(ctx, user, section, placed, requests, model); complete {
			// A materialized collection already has a shared publication and
			// its own refresh schedule. Publishing a viewer's copy would move
			// Home's revision while assembling the same saved members.
			return rows, -1
		}
	}
	var taste *Taste
	if model != nil {
		taste = model.taste
	}
	// The libraries of a Home show parts of the same rows. Read them once.
	preview, _ := previewKey(ctx)
	prefix, scope := e.ownerScopeKey(user, pl)
	key := fmt.Sprintf("personalize:owner-rows:%p:%s%s%s:%q:%q:%s:%t:%t:%q", e, prefix, scope, scopeKey, placed, pl.seasonalOnly, hc.Now.Format("2006-01-02"), leadRead, wait, preview)
	page, _ := reqmemo.Do(ctx, key, func() (ownerPage, error) {
		return e.readOwnerRows(core.WithoutLibraryVisibilityScope(ctx), user, hc, pl, placed, requests, scopeKey, leadRead, wait), nil
	})
	if page.unread {
		reportRecommendationPending(ctx)
	}
	out := make([]*candRow, 0, len(page.rows))
	for _, cr := range page.rows {
		if c := e.ownerCandidate(cr, section, taste); c != nil {
			out = append(out, c)
		}
	}
	return out, page.version
}

// ownerPage is the placed rows of one page, before a library takes its part.
type ownerPage struct {
	rows    []core.CollectionRow
	version int64
	unread  bool // some could not be read, or not in time
}

func (e *Engine) readOwnerRows(ctx context.Context, user *core.User, hc core.HubContext, pl *pagePlan, placed []string, requests map[string]core.CollectionRowScopes, scopeKey string, leadRead, wait bool) (page ownerPage) {
	prefix, scope := e.ownerScopeKey(user, pl)
	_, viewerScope := e.ownerViewerScope(user, pl)
	scope += scopeKey
	var revisions map[string]string
	if source, ok := e.opts.Collections.(interface {
		LayoutRowInputRevision(context.Context, *core.User, string) (string, error)
	}); ok {
		hash := sha256.New()
		revisions = make(map[string]string, len(placed))
		placed = slices.DeleteFunc(placed, func(id string) bool {
			version, err := source.LayoutRowInputRevision(ctx, user, id)
			if err != nil {
				page.unread = page.unread || !errors.Is(err, core.ErrNotFound)
				return true
			}
			fmt.Fprintf(hash, "%q:%q\n", id, version)
			revisions[id] = version
			return false
		})
		scope += fmt.Sprintf("|%x", hash.Sum(nil))
		if len(placed) == 0 {
			return page
		}
		// Do not reuse a page's earlier rows across collection access or
		// rule changes. Each source's own entry is named by its revision.
		viewerScope = scope + "|"
	}
	sources := e.ownerSourcesFor(user, revisions, requests)
	day := hc.Now.Format("2006-01-02")
	prevDay := hc.Now.AddDate(0, 0, -1).Format("2006-01-02")
	cachedOnly := false
	e.mu.Lock()
	if pl.seasonalOnly != "" {
		seasonalScope := scope + "|seasonal:" + pl.seasonalOnly
		ent := e.owner[prefix+day+seasonalScope]
		switch {
		case !leadRead:
			scope = seasonalScope
		case ent != nil && !ent.at.IsZero():
			scope, cachedOnly = seasonalScope, true
		default:
			// A library's dedupe pass can reuse a Home result, but cannot
			// start fetching a holiday collection on Home's behalf.
			placed = placed[:len(placed)-1]
			if len(placed) == 0 {
				e.mu.Unlock()
				return page
			}
		}
	}
	key := prefix + day + scope
	durableKey := prefix + fmt.Sprintf("%x", sha256.Sum256([]byte(scope)))
	ent := e.owner[key]
	now := e.now()
	if ent == nil {
		ent = &ownerEntry{}
		e.owner[key] = ent
	}
	known := ent.published
	e.mu.Unlock()
	output, stamp, err := e.readPublishedOwner(ctx, durableKey, known)
	e.mu.Lock()
	if e.owner[key] != ent {
		e.mu.Unlock()
		return page
	}
	if err == nil && stamp.Revision > ent.published {
		e.installPublishedOwner(ent, output, stamp, sources, placed)
	}
	fresh := !stamp.Invalid && now.Before(ent.nextRetry)
	if !e.closed && !cachedOnly && !fresh && !ent.loading {
		ent.loading = true
		ent.done = make(chan struct{})
		u, loading := *user, ent
		e.work.Add()
		e.wg.Go(func() {
			defer e.work.Done()
			e.refreshOwnerPublication(key, durableKey, sources, &u, hc, loading, placed)
		})
	}
	done, have := ent.done, !ent.at.IsZero()
	if !have {
		// The previous day's rows stand in while today's first fetch runs.
		if prev := e.owner[prefix+prevDay+scope]; prev != nil && !prev.at.IsZero() {
			have = true
		}
	}
	e.mu.Unlock()
	preview, isPreview := previewKey(ctx)
	_, indexed := e.opts.Collections.(publishedLayoutRows)
	if !core.PublishedCollectionReads(ctx) && !have && done != nil && (wait || isPreview && preview == pl.key && !indexed) {
		select {
		case <-done:
		case <-ctx.Done():
		}
	}
	e.mu.Lock()
	rows, _ := e.standInOwnerRowsLocked(prefix, day, prevDay, viewerScope, placed, sources)
	page.version = int64(e.ownerVer + e.ownerProgress)
	e.mu.Unlock()
	filled, loaded, unread := e.fillPublishedOwnerRows(ctx, user, hc, placed, rows, sources, !wait && !isPreview)
	page.unread = page.unread || unread
	if loaded {
		rows, page.version = filled, -1
	}
	page.rows = rows
	return page
}

func (e *Engine) materializedOwnerRows(ctx context.Context, user *core.User, section core.MediaType, placed []string, scopes map[string]core.CollectionRowScopes, model *userModel) ([]*candRow, bool) {
	reader, ok := e.opts.Collections.(interface {
		LayoutMaterializedRow(context.Context, *core.User, string) (*core.CollectionRow, bool)
	})
	if !ok {
		return nil, false
	}
	var taste *Taste
	if model != nil {
		taste = model.taste
	}
	var rows []*candRow
	for _, id := range placed {
		if strings.HasPrefix(id, seasonalTemplateRef) {
			return nil, false
		}
		read := ctx
		if scope := scopes[id]; scope.Select != nil {
			read = core.WithCollectionRowScopes(read, scope)
		}
		row, complete := reader.LayoutMaterializedRow(read, user, id)
		if !complete {
			return nil, false
		}
		if row != nil {
			if candidate := e.ownerCandidate(*row, section, taste); candidate != nil {
				rows = append(rows, candidate)
			}
		}
	}
	return rows, true
}

func (g ownerGoodEntry) served() (core.CollectionRow, time.Time, bool) {
	if g.gone {
		return core.CollectionRow{}, time.Time{}, false
	}
	if !g.at.IsZero() {
		return g.row, g.at, true
	}
	if g.partial != nil {
		return *g.partial, g.lastAttempt, true
	}
	return core.CollectionRow{}, time.Time{}, false
}

type fetchedOwnerRow struct {
	id    string
	scope string
	row   *core.CollectionRow
	err   error
}

func (e *Engine) readOwnerRow(user *core.User, hc core.HubContext, id string, scopes core.CollectionRowScopes) (res fetchedOwnerRow) {
	res.id, res.scope = id, scopes.CacheKey
	defer func() {
		if v := recover(); v != nil {
			res.err = fmt.Errorf("owner row panicked: %v", v)
		}
	}()
	ctx, cancel := context.WithTimeout(core.WithCatalogViewer(e.ctx, user), e.opts.SourceTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		res.err = err
		return res
	}
	if scopes.Select != nil {
		ctx = core.WithCollectionRowScopes(ctx, scopes)
	}
	res.row, res.err = e.layoutCollectionRow(ctx, user, hc, id)
	if res.row == nil && res.err == nil {
		res.err = ctx.Err()
	}
	return res
}

func (e *Engine) fetchOwnerRows(key string, sources ownerSources, user *core.User, hc core.HubContext, ent *ownerEntry, placed []string) {
	e.mu.Lock()
	e.ownerAttempt++
	attempt := e.ownerAttempt
	day := hc.Now.Format("2006-01-02")
	now := e.now()
	jobs := make(chan string, len(placed))
	scopes := sources.scopes
	// A source another page read today is not read again until it is due.
	for _, id := range placed {
		src := e.ownerGood[sources.key(id)]
		if !now.Before(src.nextRetry) || src.day != day {
			jobs <- id
		}
	}
	close(jobs)
	e.mu.Unlock()

	// Give each source its own deadline, and publish completed reads even
	// while another worker is still waiting on a slow source.
	pending := len(jobs)
	results := make(chan fetchedOwnerRow, pending)
	var workers sync.WaitGroup
	for range min(4, pending) {
		workers.Go(func() {
			for id := range jobs {
				results <- e.readOwnerRow(user, hc, id, scopes[id])
			}
		})
	}
	for range pending {
		res := <-results
		if res.err != nil && !errors.Is(res.err, core.ErrNotFound) {
			e.log.Debug("personalize: placed collection unavailable", "id", res.id, "err", res.err)
		}
		e.mu.Lock()
		e.publishOwnerRowLocked(key, sources, day, attempt, ent, res)
		e.mu.Unlock()
	}
	workers.Wait()

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.owner[key] != ent {
		return
	}
	before, wasPartial := ent.rows, ent.partial
	ent.rows, ent.at, ent.partial = nil, e.now(), false
	ent.nextRetry = ent.at.Add(ownerRowsTTL)
	for _, id := range placed {
		src := e.ownerGood[sources.key(id)]
		if row, _, ok := src.served(); ok {
			ent.rows = append(ent.rows, row)
		}
		ent.partial = ent.partial || src.outcome == core.RowRefreshPartial || src.outcome == core.RowRefreshError || src.day != day
		if src.day != day {
			if retry := ent.at.Add(ownerRowsRetryTTL); retry.Before(ent.nextRetry) {
				ent.nextRetry = retry
			}
		} else if src.nextRetry.Before(ent.nextRetry) {
			ent.nextRetry = src.nextRetry
		}
	}
	e.trimOwnerRowsLocked(key, sources, placed)
	if ent.partial != wasPartial || !reflect.DeepEqual(ent.rows, before) {
		e.ownerChangedLocked()
	}
}

// ownerChangedLocked moves the owner-row version after other rows land in
// memory, so screens and memo entries built from the old rows are rebuilt.
// Rows no page has read since the version last moved cannot be in any of
// them: a cold start loading the durable publication would otherwise
// invalidate the very Home visit that loaded it. Caller holds e.mu.
func (e *Engine) ownerChangedLocked() {
	if e.ownerServed {
		e.ownerVer++
		e.ownerServed = false
	}
}

func (e *Engine) publishOwnerRowLocked(key string, sources ownerSources, day string, attempt uint64, ent *ownerEntry, res fetchedOwnerRow) {
	if e.owner[key] != ent {
		return
	}
	baseKey := sources.base(res.id)
	gk := ownerRowSourceKey(baseKey, res.scope)
	src := e.ownerGood[gk]
	base := e.ownerGood[baseKey]
	if src.attempt > attempt || base.gone && base.attempt > attempt {
		return
	}
	now := e.now()
	src.attempt, src.lastAttempt, src.day = attempt, now, day
	src.nextRetry = now.Add(ownerRowsRetryTTL)
	src.partial = nil
	switch {
	case errors.Is(res.err, core.ErrNotFound):
		src.row, src.at, src.gone = core.CollectionRow{}, time.Time{}, true
		src.outcome = core.RowRefreshEmpty
		src.nextRetry = now.Add(ownerRowsTTL)
		if base.attempt <= attempt {
			e.ownerGood[baseKey] = src
		}
		for key, other := range e.ownerGood {
			if strings.HasPrefix(key, baseKey+"\x00") && other.attempt <= attempt {
				delete(e.ownerGood, key)
			}
		}
	case res.err != nil:
		src.outcome = core.RowRefreshError
	case res.row == nil || len(res.row.Hub.Items) == 0 && (res.row.Scoped == nil || len(res.row.Scoped.Titles) == 0):
		src.outcome = core.RowRefreshEmpty
		if strings.HasPrefix(res.id, "plugin:") {
			src.outcome = core.RowRefreshPartial
		}
	default:
		row := *res.row
		row.CollectionID = res.id
		src.gone = false
		switch row.Refresh {
		case core.RowRefreshPartial:
			src.partial = &row
			src.outcome = core.RowRefreshPartial
		case core.RowRefreshError, core.RowRefreshEmpty:
			src.outcome = row.Refresh
		default:
			src.row, src.at = row, now
			src.outcome = core.RowRefreshComplete
			src.nextRetry = now.Add(ownerRowsTTL)
		}
	}
	if !src.gone && src.outcome == core.RowRefreshComplete && base.gone && base.attempt <= attempt {
		delete(e.ownerGood, baseKey)
	}
	e.ownerGood[gk] = src
	e.ownerProgress++
}

func ownerRowSourceKey(base, scope string) string {
	if scope == "" {
		return base
	}
	return base + "\x00" + scope
}

func (e *Engine) trimOwnerRowsLocked(key string, sources ownerSources, placed []string) {
	if len(e.owner) > 5000 {
		for k, v := range e.owner {
			if k != key && !v.loading {
				delete(e.owner, k)
			}
		}
	}
	if len(e.ownerGood) > 5000 {
		kept := make(map[string]ownerGoodEntry, len(placed))
		for _, id := range placed {
			gk := sources.key(id)
			if src, ok := e.ownerGood[gk]; ok {
				kept[gk] = src
			}
		}
		e.ownerGood = kept
	}
}

const collectionMinItems = 3

func (e *Engine) ownerCandidate(cr core.CollectionRow, section core.MediaType, taste *Taste) *candRow {
	hasScopedItems := cr.Scoped != nil && len(cr.Scoped.Titles) > 0
	if len(cr.Hub.Items) == 0 && !hasScopedItems {
		return nil
	}
	hub := cr.Hub
	if section != "" {
		if hub.Type == "" {
			hub.Key = core.SectionCollectionKey(hub.Key, section)
		}
		hub.Items = make([]core.Title, 0, len(cr.Hub.Items))
		for _, item := range cr.Hub.Items {
			if item.Type == section {
				hub.Items = append(hub.Items, item)
			}
		}
		if len(hub.Items) == 0 && !hasScopedItems {
			return nil
		}
	}
	kind := KindCollectionPrefix + cr.CollectionID
	if strings.HasPrefix(cr.CollectionID, "plugin:") {
		kind = cr.CollectionID
		hub.Title = e.pluginListTitle(cr.CollectionID, hub.Title)
		if hub.ID == "" {
			hub.ID = cr.CollectionID
		}
	} else if hub.ID == "" {
		hub.ID = "collection." + cr.CollectionID
	}
	items := make([]candItem, 0, len(hub.Items))
	for i, t := range hub.Items {
		fit, why := taste.Fit(&t)
		if why == "" {
			why = "In " + hub.Title
		}
		items = append(items, candItem{t: t, base: rankScore(i, len(hub.Items)), fit: fit, qual: quality(&t), reason: why})
	}
	desc := hub.Title
	c := &candRow{kind: kind, id: hub.ID, title: hub.Title,
		reason: "Owner collection “" + desc + "”, targeted at this viewer.", context: "collection",
		source: core.RowSourceOwner, items: items, minItems: collectionMinItems, keepOrder: true, scale: 1, hub: &hub, scoped: cr.Scoped}
	return c
}
