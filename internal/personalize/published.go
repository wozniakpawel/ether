package personalize

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"runtime/debug"
	"slices"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/homepublish"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

func (e *Engine) publishRecommendationModel(ctx context.Context, id int64, m, previous *userModel) (uint64, error) {
	if m.degraded && !slices.ContainsFunc(m.rows, func(row *candRow) bool { return !candRowEmpty(row) }) {
		return 0, core.ErrNotAvailable
	}
	if previous != nil && m.degraded &&
		previous.catalogRulesRevision == m.catalogRulesRevision &&
		previous.preferenceSignature == m.preferenceSignature {
		m.rows = mergeDegradedModelRows(m.rows, previous.rows)
	}
	ts := m.taste
	encodeEvidence := func(v *Evidence) *outputEvidence { return mapOutputPointer(v, encodeOutputEvidence) }
	detail := outputTasteDetail{
		People:        mapOutputValues(ts.People, encodeOutputPerson),
		Evidence:      mapOutput(ts.Evidence, encodeOutputEvidence),
		Overrides:     mapOutput(ts.Overrides, encodeOutputTasteOverride),
		PlaybackByKey: mapOutputValues(ts.playbackByKey, encodeEvidence),
		EvidenceByKey: mapOutputValues(ts.evidenceByKey, encodeEvidence),
	}
	scope := modelOutputScope(id)
	artifacts := []homepublish.Artifact{
		{Kind: modelOutputKind, Scope: scope, Value: encodeOutputModel(m), ViewerID: max(0, id)},
		{Kind: tasteDetailOutputKind, Scope: scope, Value: detail, ViewerID: max(0, id)},
	}
	var version uint64
	err := store.RetryWrite(ctx, e.opts.BuildTimeout, func(attempt context.Context) error {
		var err error
		version, err = homepublish.PublishAll(attempt, e.opts.DB, m.publishedInputAt, artifacts...)
		return err
	})
	return version, err
}

const modelOutputKind = "recommendations-v1"

func modelOutputScope(id int64) string { return strconv.FormatInt(id, 10) }

func (e *Engine) loadPublishedModel(ctx context.Context, id int64) (*userModel, error) {
	if e.opts.DB == nil {
		return nil, nil
	}
	e.mu.Lock()
	previous := e.models[id]
	e.mu.Unlock()
	var known, detailKnown uint64
	if previous != nil {
		known = previous.version
		if previous.tasteComplete {
			detailKnown = previous.version
		}
	}
	wantDetail := id > 0 && wantsTasteDetail(ctx)
	var output outputModel
	var detail outputTasteDetail
	read := known
	if previous == nil {
		ahead, err := e.takeAhead(ctx, id)
		if err != nil {
			return nil, err
		}
		if ahead != nil {
			// The statement brings a newer document instead, if there is one.
			output, read = ahead.output, ahead.stamp.Revision
		}
	}
	stamp, detailStamp, detailRead, err := homepublish.ReadWithDetail(ctx, e.opts.DB, modelOutputKind, tasteDetailOutputKind,
		modelOutputScope(id), read, detailKnown, wantDetail, &output, &detail)
	if err != nil {
		return previous, err
	}
	model := e.installPublishedModel(id, previous, known, stamp, &output)
	if wantDetail && model != nil && model.taste != nil && !model.tasteComplete && !model.publishedInputAt.IsZero() &&
		(detailRead || detailStamp.Revision != model.version) {
		taste := e.completeTaste(id, model, detailStamp, &detail)
		_, _ = reqmemo.Do(ctx, tasteDetailMemoKey(e, id, model.version), func() (*Taste, error) { return taste, nil })
		e.mu.Lock()
		if current := e.models[id]; current != nil && current.version == model.version {
			model = current
		}
		e.mu.Unlock()
	}
	return model, nil
}

// installPublishedModel keeps the newest of the published and the
// installed model.
func (e *Engine) installPublishedModel(id int64, previous *userModel, known uint64, stamp homepublish.Stamp, output *outputModel) *userModel {
	invalid := stamp.Invalid || stamp.Revision != known && stamp.Revision != 0 && output.Taste.Affinities == nil
	if (stamp.Revision == 0 || invalid) && previous != nil && !previous.publishedInputAt.IsZero() {
		e.mu.Lock()
		if e.models[id] == previous {
			delete(e.models, id)
			delete(e.pageModels, id)
		}
		replacement := e.models[id]
		e.mu.Unlock()
		return replacement
	}
	if stamp.Revision == known || stamp.Revision == 0 || invalid {
		return previous
	}
	model := decodeOutputModel(output)
	model.version, model.publishedInputAt = stamp.Revision, stamp.At
	model.user.ID = id
	model.librarySource = e.libraryCandidateSource()
	e.mu.Lock()
	installed := false
	if current := e.models[id]; current == nil || current.version < model.version {
		e.models[id] = model
		installed = true
	} else {
		model = current
	}
	e.mu.Unlock()
	if installed {
		// Another node published it; Home built without it reported it as pending.
		core.HomeWorkSettled()
	}
	return model
}

// coldLoad reads the stored model of a viewer who has none in memory.
type coldLoad struct {
	done  chan struct{}
	model *userModel // read after done closes, as is err
	err   error
}

// loadModelForRequest reads a viewer's published model. A model can be a
// document of many megabytes, which a slow disk reads for longer than a
// request may take. The first read of one therefore belongs to the engine: it
// goes on when the request ends, and the next request finds the model.
func (e *Engine) loadModelForRequest(ctx context.Context, id int64) (*userModel, error) {
	e.mu.Lock()
	if e.models[id] != nil || e.closed || e.opts.DB == nil {
		e.mu.Unlock()
		return e.loadPublishedModel(ctx, id)
	}
	load, joined := e.coldLoads[id]
	if !joined {
		load = &coldLoad{done: make(chan struct{})}
		e.coldLoads[id] = load
		// The request's context stays behind: its permissions and reader
		// lease end with it. The read needs only the viewer's id.
		loadCtx := e.ctx
		if wantsTasteDetail(ctx) {
			loadCtx = withTasteDetail(loadCtx)
		}
		e.wg.Go(func() { e.runColdLoad(loadCtx, id, load) })
	}
	e.mu.Unlock()
	select {
	case <-load.done:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if joined && load.err == nil {
		// That read may have begun before a publication this request must
		// see. A model at the current revision is not read again.
		return e.loadPublishedModel(ctx, id)
	}
	return load.model, load.err
}

// aheadModel is a stored model read while the server starts. It is only the
// document: what the running server adds to a model, and whether this is still
// the current one, is found when a page asks for it.
type aheadModel struct {
	done chan struct{}
	// Written before done closes. Revision 0: there is none to use.
	stamp  homepublish.Stamp
	output outputModel
}

// ReadAhead reads the stored model of a viewer who is likely to ask for a page
// first, and the shared one, without waiting for them.
func (e *Engine) ReadAhead(viewer int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed || e.opts.DB == nil {
		return
	}
	ids := []int64{viewer, genericID}
	e.ahead = map[int64]*aheadModel{}
	for _, id := range ids {
		e.ahead[id] = &aheadModel{done: make(chan struct{})}
	}
	reads := maps.Clone(e.ahead)
	e.wg.Go(func() {
		for _, id := range ids {
			e.readAhead(id, reads[id])
		}
	})
}

// BuildMissingShared starts the shared model if none was ever stored, and does
// not wait for it. The first Home joins that build.
func (e *Engine) BuildMissingShared(ctx context.Context) {
	if m, err := e.loadModelForRequest(ctx, genericID); err == nil && m == nil {
		e.ensureModel(genericID)
	}
}

func (e *Engine) readAhead(id int64, a *aheadModel) {
	defer close(a.done)
	defer func() {
		if v := recover(); v != nil {
			a.stamp = homepublish.Stamp{}
			e.log.Error("personalize: reading recommendations ahead panicked", "viewer", id, "panic", v, "stack", string(debug.Stack()))
		}
	}()
	ctx, cancel := context.WithTimeout(e.ctx, e.opts.BuildTimeout)
	defer cancel()
	stamp, err := homepublish.Read(ctx, e.opts.DB, modelOutputKind, modelOutputScope(id), 0, &a.output)
	if err != nil || stamp.Invalid {
		return
	}
	a.stamp = stamp
	if id == genericID && stamp.Revision == 0 {
		// None was ever stored: a new server, or an update from a release
		// before these models. Build it while the rest of the server starts;
		// the queue would hold it until Ether listens.
		e.scheduleModel(genericID, false, false, false, time.Time{}, true)
	}
}

// takeAhead returns what ReadAhead read of a model, once.
func (e *Engine) takeAhead(ctx context.Context, id int64) (*aheadModel, error) {
	e.mu.Lock()
	a := e.ahead[id]
	delete(e.ahead, id)
	e.mu.Unlock()
	if a == nil {
		return nil, nil
	}
	select {
	case <-a.done:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if a.stamp.Revision == 0 {
		return nil, nil
	}
	return a, nil
}

// LoadModels reads the stored models of viewers who are likely to ask for a page
// soon, one after another, so that their first page finds them in memory. A page
// that asks meanwhile joins the read. before runs before each one, and an error
// from it ends the work.
func (e *Engine) LoadModels(ctx context.Context, viewers []int64, before func(context.Context) (done func(), err error)) error {
	for i, id := range viewers {
		ids := []int64{id}
		if i == 0 {
			ids = append(ids, genericID) // every page needs the shared one too
		}
		for _, id := range ids {
			done, err := before(ctx)
			if err != nil {
				return err
			}
			_, err = e.loadModelForRequest(ctx, id)
			done()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				e.log.Debug("personalize: load recommendations ahead", "viewer", id, "err", err)
			}
		}
	}
	return nil
}

func (e *Engine) runColdLoad(ctx context.Context, id int64, load *coldLoad) {
	defer func() {
		// A request's panic would end only that request.
		if v := recover(); v != nil {
			load.model, load.err = nil, fmt.Errorf("read published recommendations: panic: %v", v)
			e.log.Error("personalize: reading published recommendations panicked", "viewer", id, "panic", v, "stack", string(debug.Stack()))
		}
		e.mu.Lock()
		delete(e.coldLoads, id)
		e.mu.Unlock()
		close(load.done)
	}()
	// Each load holds a stored document and its decoded model in memory.
	select {
	case e.coldSlots <- struct{}{}:
		defer func() { <-e.coldSlots }()
	case <-ctx.Done():
		load.err = ctx.Err()
		return
	}
	ctx, cancel := context.WithTimeout(ctx, e.opts.BuildTimeout)
	defer cancel()
	load.model, load.err = e.loadPublishedModel(ctx, id)
}

func (e *Engine) readPublishedModel(ctx context.Context, id int64) {
	if id > 0 && e.opts.DB != nil {
		e.mu.Lock()
		e.modelUsed[id] = e.now()
		e.mu.Unlock()
	}
	_, err := reqmemo.Do(ctx, fmt.Sprintf("personalize:published:%p:%d:%t", e, id, id > 0 && wantsTasteDetail(ctx)), func() (*userModel, error) {
		return e.loadModelForRequest(ctx, id)
	})
	if err != nil && ctx.Err() == nil {
		e.log.Debug("personalize: read published recommendations", "viewer", id, "err", err)
	}
}

// loadPageModels returns the committed library revision. The caller decides
// whether it needs to refresh the shared model after choosing its inputs.
func (e *Engine) loadPageModels(ctx context.Context, id int64) uint64 {
	if id > 0 {
		e.readPublishedModel(ctx, id)
	}
	e.readPublishedModel(ctx, genericID)
	e.awaitFirstModel(ctx, id)
	revision, err := e.libraryInput(ctx)
	if err != nil {
		return 0
	}
	e.mu.Lock()
	viewer := e.models[id]
	e.mu.Unlock()
	if viewer != nil && (viewer.libraryRevision < revision || e.watchMembershipChanged(ctx, id, viewer.watchMembership)) {
		e.ensureModel(id)
	}
	return revision
}

// Detect a committed watch change whose notification was missed, including
// a restart between a watch write and its debounced build. Progress samples
// that leave membership unchanged do not trigger builds on their own.
func (e *Engine) watchMembershipChanged(ctx context.Context, id int64, published uint64) bool {
	if id <= 0 || e.opts.DB == nil {
		return false
	}
	membership, err := reqmemo.Do(ctx, fmt.Sprintf("personalize:watch-input:%p:%d", e, id), func() (uint64, error) {
		var revision uint64
		err := e.opts.DB.QueryRowContext(ctx, `
SELECT COALESCE((SELECT membership FROM state_watch_listing WHERE user_id = ?), 0)`, id).Scan(&revision)
		return revision, err
	})
	return err == nil && membership != published
}

const statsOutputKind = "ranking-stats-v1"
const statsTTL = 10 * time.Minute

type outputArm struct{ Shows, Reward float64 }

func (e *Engine) statsFor(ctx context.Context, viewerID int64) *statsSnapshot {
	// Model builds publish ranking statistics. Page assembly only reads the
	// last published snapshot so a listing cannot change its own revision.
	snapshot, _ := reqmemo.Do(ctx, fmt.Sprintf("personalize:ranking-stats:%p:%d", e, viewerID), func() (*statsSnapshot, error) {
		var global, viewer map[string]outputArm
		stamp, err := homepublish.ReadWithScope(ctx, e.opts.DB, statsOutputKind, modelOutputScope(viewerID), &global, &viewer)
		if err != nil || stamp.Invalid {
			return nil, err
		}
		decode := func(v outputArm) arm { return arm{shows: v.Shows, reward: v.Reward} }
		return &statsSnapshot{revision: stamp.Revision, at: stamp.At, global: mapOutputValues(global, decode),
			users: map[int64]map[string]arm{viewerID: mapOutputValues(viewer, decode)}}, nil
	})
	if snapshot != nil {
		return snapshot
	}
	return &statsSnapshot{}
}

func (e *Engine) refreshPublishedStats(ctx context.Context) {
	if !e.statsBuildMu.TryLock() {
		return
	}
	defer e.statsBuildMu.Unlock()
	unlock, acquired, err := store.TrySessionLock(ctx, e.opts.DB, "home-ranking-stats")
	if err != nil || !acquired {
		return
	}
	if unlock != nil {
		defer unlock()
	}
	var previous map[string]outputArm
	stamp, err := homepublish.Read(ctx, e.opts.DB, statsOutputKind, "", 0, &previous)
	e.statsMu.Lock()
	forced := e.statsInvalidated
	e.statsMu.Unlock()
	if err != nil || stamp.Revision != 0 && !stamp.Invalid && e.now().Sub(stamp.At) < statsTTL && forced.IsZero() {
		return
	}
	snapshot, err := e.computeStats(ctx)
	if err != nil {
		e.log.Debug("personalize: row stats failed", "err", err)
		return
	}
	encode := func(v arm) outputArm { return outputArm{Shows: v.shows, Reward: v.reward} }
	artifacts := make([]homepublish.Artifact, 0, len(snapshot.users)+1)
	artifacts = append(artifacts, homepublish.Artifact{Kind: statsOutputKind, Value: mapOutputValues(snapshot.global, encode)})
	for id, stats := range snapshot.users {
		artifacts = append(artifacts, homepublish.Artifact{Kind: statsOutputKind, Scope: modelOutputScope(id),
			Value: mapOutputValues(stats, encode), ViewerID: id})
	}
	snapshot.revision, err = homepublish.ReplaceKind(ctx, e.opts.DB, statsOutputKind, snapshot.at, artifacts...)
	if err != nil {
		e.log.Debug("personalize: publish row stats", "err", err)
		return
	}
	e.statsMu.Lock()
	if e.statsInvalidated == forced {
		e.statsInvalidated = time.Time{}
	}
	e.statsMu.Unlock()
}

const ownerOutputKind = "owner-rows-v1"

type outputOwnerRows struct {
	Day       string
	NextRetry time.Time
	Partial   bool
	Rows      []outputCollectionRow
}

func (e *Engine) readPublishedOwner(ctx context.Context, key string, known uint64) (outputOwnerRows, homepublish.Stamp, error) {
	var output outputOwnerRows
	stamp, err := homepublish.Read(ctx, e.opts.DB, ownerOutputKind, key, known, &output)
	return output, stamp, err
}

// Caller holds e.mu. Sources are shared by every page placing them, so a
// page's publication never replaces a source read after it was published.
func (e *Engine) installPublishedOwner(ent *ownerEntry, output outputOwnerRows, stamp homepublish.Stamp, sources ownerSources, placed []string) {
	before, wasPartial := ent.rows, ent.partial
	ent.published, ent.at, ent.rows, ent.partial = stamp.Revision, stamp.At, mapOutput(output.Rows, decodeOutputCollectionRow), output.Partial
	ent.nextRetry = output.NextRetry
	install := func(key string, source ownerGoodEntry) {
		if current, ok := e.ownerGood[key]; ok && current.lastAttempt.After(stamp.At) {
			return
		}
		e.ownerGood[key] = source
	}
	published := make(map[string]bool, len(ent.rows))
	for _, row := range ent.rows {
		published[row.CollectionID] = true
		install(sources.key(row.CollectionID), ownerGoodEntry{row: row, at: stamp.At, lastAttempt: stamp.At, day: output.Day, nextRetry: ent.nextRetry, outcome: core.RowRefreshComplete})
	}
	for _, id := range placed {
		if !published[id] {
			install(sources.key(id), ownerGoodEntry{gone: true, lastAttempt: stamp.At, day: output.Day, nextRetry: ent.nextRetry})
		}
	}
	if ent.partial != wasPartial || !reflect.DeepEqual(ent.rows, before) {
		e.ownerChangedLocked()
	}
}

func (e *Engine) refreshOwnerPublication(key, durableKey string, sources ownerSources, user *core.User, hc core.HubContext, ent *ownerEntry, placed []string) {
	defer func() {
		e.mu.Lock()
		ent.loading = false
		if ent.nextRetry.IsZero() || !e.now().Before(ent.nextRetry) {
			ent.nextRetry = e.now().Add(ownerRowsRetryTTL)
		}
		close(ent.done)
		e.mu.Unlock()
	}()
	e.mu.Lock()
	first := ent.published == 0
	e.mu.Unlock()
	ctx, cancel := context.WithTimeout(homeBuildDB(e.ctx, first), e.opts.BuildTimeout)
	defer cancel()
	unlock, acquired, err := store.TrySessionLock(ctx, e.opts.DB, "home-owner:"+durableKey)
	if err != nil || !acquired {
		return
	}
	if unlock != nil {
		defer unlock()
	}
	e.mu.Lock()
	known := ent.published
	e.mu.Unlock()
	latest, stamp, err := e.readPublishedOwner(ctx, durableKey, known)
	if err != nil {
		return
	}
	e.mu.Lock()
	if e.owner[key] != ent {
		e.mu.Unlock()
		return
	}
	if stamp.Revision > ent.published && stamp.Revision != known {
		e.installPublishedOwner(ent, latest, stamp, sources, placed)
	}
	if stamp.Invalid {
		for _, id := range placed {
			sourceKey := sources.key(id)
			source := e.ownerGood[sourceKey]
			source.nextRetry = time.Time{}
			e.ownerGood[sourceKey] = source
		}
	}
	fresh := !stamp.Invalid && !ent.at.IsZero() && e.now().Before(ent.nextRetry)
	e.mu.Unlock()
	if fresh {
		return
	}

	served := func() (n int) {
		e.mu.Lock()
		defer e.mu.Unlock()
		for _, id := range placed {
			if _, _, ok := e.ownerGood[sources.key(id)].served(); ok {
				n++
			}
		}
		return n
	}
	before := served()
	e.fetchOwnerRows(key, sources, user, hc, ent, placed)
	if served() > before {
		core.HomeWorkSettled() // for the pages that did not get all rows in time
	}
	e.mu.Lock()
	at, retry, partial, usable := ent.at, ent.nextRetry, ent.partial, e.owner[key] == ent
	var rows []core.CollectionRow
	for _, id := range placed {
		source := e.ownerGood[sources.key(id)]
		if !source.gone && !source.at.IsZero() {
			rows = append(rows, source.row)
		}
	}
	e.mu.Unlock()
	if !usable || partial && len(rows) == 0 {
		return
	}
	output := outputOwnerRows{Day: hc.Now.Format("2006-01-02"), NextRetry: retry, Partial: partial,
		Rows: mapOutput(rows, encodeOutputCollectionRow)}
	revision, err := homepublish.PublishAll(ctx, e.opts.DB, at, homepublish.Artifact{Kind: ownerOutputKind, Scope: durableKey, Value: output, ViewerID: user.ID})
	if err == nil {
		e.mu.Lock()
		ent.published = max(ent.published, revision)
		e.mu.Unlock()
	}
	if err != nil && ctx.Err() == nil {
		e.log.Debug("personalize: publish owner rows", "err", err)
	}
}

func (e *Engine) libraryInput(ctx context.Context) (uint64, error) {
	if e.opts.DB == nil {
		return 0, nil
	}
	return reqmemo.Do(ctx, fmt.Sprintf("personalize:library-input:%p", e), func() (uint64, error) {
		return homepublish.LibraryRevision(ctx, e.opts.DB)
	})
}

// LibraryChanged is called after library writes. It schedules only locally
// used viewers; other viewers keep their last output until their next use.
func (e *Engine) LibraryChanged() {
	ctx, cancel := context.WithTimeout(store.WithBackgroundDB(e.ctx), e.opts.BuildTimeout)
	defer cancel()
	if err := homepublish.LibraryChanged(ctx, e.opts.DB); err != nil {
		if ctx.Err() == nil {
			e.log.Warn("personalize: record library change", "err", err)
		}
		return
	}
	e.mu.Lock()
	ids := make([]int64, 0, len(e.users))
	for id := range e.users {
		if id > 0 {
			ids = append(ids, id)
		}
	}
	sharedUsed := e.models[genericID] != nil || e.flights[genericID] != nil
	e.mu.Unlock()
	for _, id := range ids {
		// The worker checks the committed library revision before building.
		e.queueModel(id, false, true, false, time.Time{})
	}
	if sharedUsed {
		e.queueModel(genericID, false, true, false, time.Time{})
	}
}
