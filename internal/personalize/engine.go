// Package personalize is Ether's Netflix-style personalization engine.
//
// Viewers only ever use Plex. The engine makes each viewer's Plex Home and
// library sections feel hand-curated for them, invisibly, by choosing
// which rows they get, in which order, with which titles, for the day and time they are watching:
//
//   - a taste model per viewer (taste.go): affinities for genres,
//     keywords, people, decades and languages, with time decay, learned
//     from completions, rewatches, abandons, ratings and impressions that
//     never led to a play, plus habits (session length, peak hours,
//     binge and rewatch tendencies) and owner overrides;
//   - candidate rows from generators (generators.go): Continue Watching,
//     Up Next, Top 10, Because you watched, More from <person>, Trending in
//     your taste, Fans of what you watch also loved and Trending with fans
//     of what you watch (crowd.go, buzz.go), Hidden gems, New this week,
//     Comfort rewatches, Something different, Short on time, Finish the
//     franchise, owner collections, LLM themes, Trakt, and popularity rows
//     for new viewers;
//   - assembly per request context (assemble.go): context-aware item
//     scoring, MMR diversity, cross-row dedupe, bandit row ranking with
//     daily-seeded Thompson exploration (bandit.go), the owner's Home
//     layout document (homelayout.go) and daily rotation;
//   - a feedback loop: every served row is recorded as an impression
//     (impressions.go) and every play is attributed to the row it came
//     from (plays.go), which feeds both the taste model and the bandit.
//
// Models are built in the background (on a schedule, after watch-state
// changes and on demand) and cached per viewer; a /hubs request only runs
// assembly over the cache and never waits on TMDB or the LLM.
//
// The Engine implements core.Recommender, core.ContextualRecommender,
// core.ImpressionSink and core.PersonalScorer, plus the owner-facing
// methods the admin API needs (owner.go).
package personalize

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/homefilter"
	"github.com/braedonsaunders/ether/internal/lifecycle"
	"github.com/braedonsaunders/ether/internal/recommend"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/state"
)

// UserSource lists the server's users (core.Auth satisfies it).
type UserSource interface {
	Users(ctx context.Context) ([]core.User, error)
}

// Options build an Engine. DB and Catalog are required; every other
// dependency is optional and its rows simply drop out when absent.
// FavoriteSignal is a viewer-owned title or person and its last favorite time.
type FavoriteSignal struct {
	Key      core.RatingKey
	PersonID int64
	AddedAt  time.Time
}

type Options struct {
	CatalogRegion       func() string
	PersonalCollections func(context.Context, *core.User, core.RatingKey) ([]core.Title, error)
	PersonalWatchlist   func(context.Context, *core.User) ([]core.Title, error)
	// WatchlistHubs builds watchlist rows directly for ether-row:watchlist collections
	// without invoking a full Home preview.
	WatchlistHubs func(context.Context, *core.User, []core.Row, int) ([]core.Hub, error)
	// Favorites is optional; nil or empty leaves existing ranking unchanged.
	Favorites func(context.Context, *core.User) ([]FavoriteSignal, error)
	// FavoriteShowsFor checks only the bounded set of Up Next candidates.
	FavoriteShowsFor func(context.Context, *core.User, []core.RatingKey) (map[core.RatingKey]bool, error)
	// NotInterested supplies explicit recommendation exclusions for this viewer.
	NotInterested func(context.Context, *core.User) ([]NotInterestedSignal, error)
	// NotInterestedSnapshot returns signals and their atomically-read shared revision.
	CatalogRulesRevision  func(*core.User) int64
	NotInterestedSnapshot func(context.Context, *core.User) ([]NotInterestedSignal, uint64, error)
	// LibraryMembers reports which of keys belong to the library behind a
	// section (HubContext.SectionID), using the same membership as that
	// library's All browse, plus a revision that changes when the library's
	// sources/rules/membership definition change. scoped is false for the
	// canonical built-in libraries, whose sections keep type-only behaviour.
	// An empty key list asks for scope and revision without checking titles.
	// A nil callback leaves every section unscoped (type-only).
	LibraryMembers func(ctx context.Context, id core.LibraryID, keys []core.RatingKey) (members map[core.RatingKey]bool, revision int64, scoped bool, err error)
	// PersonalRecent returns recent personal local-file titles (with AddedAt
	// set to file mtime) for a local-folders library's own Recently Added row.
	PersonalRecent func(ctx context.Context, viewer *core.User, id core.LibraryID, limit int) ([]core.Title, error)
	// LibraryRowsTab returns the key of a library's first rows tab (a
	// TabRecommended tab): the page Plex, Jellyfin and Emby show as the
	// library's Recommended page. "" means "recommended".
	LibraryRowsTab    func(ctx context.Context, id core.LibraryID) string
	LibraryGeneration func() uint64
	// LibraryCandidateGeneration tracks catalogue and published availability
	// changes that can make a section's installed candidates incomplete.
	LibraryCandidateGeneration func() (catalogue, availability uint64)
	// SharedSectionGateRevisions snapshots the shared database section-hub
	// availability gate stamps ([movie, show]) when a model build starts.
	SharedSectionGateRevisions func(context.Context) ([2]string, error)
	// Surfaces lists the plugin Home-row surfaces that can be placed as rows
	// (published for at least one app); the apps gate each viewer and app.
	Surfaces func(ctx context.Context) []core.SurfaceInfo
	// TVDiscoveryRows reads configured availability and Watchlist rows for a TV library.
	TVDiscoveryRows func(context.Context, *core.User, core.HubContext, int, []core.Row) []core.Hub
	// AppPageRows reads the same assembled page used by native app visits.
	AppPageRows func(context.Context, *core.User, core.PageKey, core.HubContext, int) ([]core.HomeRow, bool, error)
	// PageCandidates returns a plugin library's candidate shelves (before
	// arrangement) for previews of its pages.
	PageCandidates func(ctx context.Context, viewer *core.User, id core.LibraryID, tab string) []core.HomeRow
	// PageLibraries describes every library for Recommendations pages:
	// experience, media type, capabilities and rows tabs.
	PageLibraries   func(ctx context.Context) []core.PageLibrary
	FilterAvailable func(context.Context, []core.Title) []core.Title
	// Owner previews use the same effective viewer and title policy as Plex.
	UserPolicy func(*core.User) *core.User
	// Allowed applies the viewer's title policy on the caller's context.
	// PreparePolicy reads the evidence Allowed checks for a batch of titles
	// at once; a row prepares its candidates before checking them, so a
	// check reads nothing of its own (policyFor).
	Allowed           func(context.Context, *core.User, *core.Title) bool
	PreparePolicy     func(context.Context, *core.User, []core.Title) context.Context
	DB                *sql.DB
	BrowsePageLibrary func(context.Context, core.LibraryID, core.BrowseQuery) (core.Page, error)
	Catalog           core.Catalog
	State             core.State
	// Events delivers watch-state changes (internal/state.State).
	Events recommend.EventSource
	// Users lists viewers for background precompute (core.Auth).
	Users UserSource
	// Collections supplies owner-designed collection rows.
	Collections core.CollectionLayoutSource
	// CollectionTitlesWatched selects the viewer's unwatched window in collection Home rows.
	CollectionTitlesWatched core.TitleWatchLookup
	LLM                     recommend.LLMSource
	Trakt                   recommend.TraktSource
	Playlists               core.Playlists
	// Base answers detail-page Related rows (internal/recommend).
	Base core.Recommender
	// Dependencies constructs consumers of this engine's scorer before any
	// background work starts. This resolves the scorer/row-source construction
	// cycle without publishing a partially wired engine through setters.
	Dependencies func(core.PersonalScorer) (core.Recommender, core.CollectionLayoutSource, error)
	// ExtraHomeRows supplies optional integration rows to owner previews.
	ExtraHomeRows func(context.Context, *core.User, core.HubContext, string, int) []core.Hub
	// Sections maps library section ids to their type, for per-user
	// allowed sections (default 1 = movies, 2 = shows).
	Sections map[int]core.MediaType
	// LibrarySections returns dynamic library section ids -> media types
	// (custom movie/show/mixed libraries created at runtime). Optional.
	LibrarySections func(context.Context) map[int]core.MediaType
	// ServerName is the friendly name shown in "Popular on <name>".
	ServerName func() string
	// ImageURL builds browser-loadable artwork URLs for the owner UI
	// (default /ether/api/image?path=…&w=…).
	ImageURL func(path string, width int) string
	Logger   *slog.Logger
	Now      func() time.Time
	Location *time.Location // server local time (default time.Local)
	// Busy reports whether anyone is streaming right now (nil = never).
	// Background work that can wait, like retraining the ranker, waits.
	Busy func() bool
	// ScheduleMaintenanceExternally leaves retention and training to the host.
	ScheduleMaintenanceExternally bool
	// IntentEnabled reports whether live session intent (#32) is on
	// (nil = on); consulted per signal so owner edits apply live.
	IntentEnabled func() bool
	// ClockFormat reports the micro-reason finish-time style (#31):
	// "12h", "24h", a locale like "en-GB", or "" for 12h.
	ClockFormat func() string
	// Language is the server's language, for clients that name none.
	Language func() string
	// ViewerZone is where a viewer is, or nil when nobody said. The decision
	// header names a finish time only for a known zone.
	ViewerZone func(*core.User) *time.Location

	ModelTTL        time.Duration // rebuild an active viewer's model after this (default 3h)
	RefreshEvery    time.Duration // background scheduler period (default 15m; <0 disables)
	RebuildDebounce time.Duration // after a watch-state change (default 20s)
	Retention       time.Duration // item impressions (default 60 days)
	Workers         int           // concurrent model builds (default 2)
	// Ready, when set, holds model builds until it is closed: the host closes
	// it once every dependency the build callbacks read has been constructed.
	Ready <-chan struct{}
	// Settled, when set, holds back what can wait after a start until it is
	// closed: rebuilding a model that is there, and the ranker's statistics.
	Settled  <-chan struct{}
	ColdWait time.Duration // how long a request may wait for the first-ever model (default 1.5s)
	// FirstModelWait is how long pages may wait, all together, for the quick
	// rows of a shared model when there is none at all: the first Home after
	// an update from a release that stored none. 0 does not wait.
	FirstModelWait time.Duration
	SourceTimeout  time.Duration // Trakt and owner collection calls (default 16s)
	LLMTimeout     time.Duration // LLM themed rows during a build (default 60s)
	BuildTimeout   time.Duration // per model build stage (default 3m)
	// MinRowItems is the fewest titles an engine row may show (default 12;
	// negative disables the floor). Continue Watching, Up Next and owner
	// collections are exempt; Top 10 and smaller requested pages use their cap.
	MinRowItems int
	// Exploration scales Thompson sampling (0 = pure exploitation, 1 =
	// full sampling; default 0.5; negative = 0).
	Exploration      float64
	HalfLife         time.Duration // taste decay half-life (default 120 days)
	ImpressionBuffer int           // queued impressions before dropping (default 4096)
	FlushEvery       time.Duration // impression write interval (default 2s)
	Ranker           RankerOptions // learned ranker (ranker.go)
	// OnBuilt runs after a viewer model is stored. It must return quickly
	// and must not build another model.
	OnBuilt func(userID int64)
}

func (o *Options) defaults() {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Location == nil {
		o.Location = time.Local
	}
	if o.ImageURL == nil {
		o.ImageURL = func(path string, width int) string {
			return "/ether/api/image?path=" + url.QueryEscape(path) + "&w=" + strconv.Itoa(width)
		}
	}
	if o.ServerName == nil {
		o.ServerName = func() string { return "This Server" }
	}
	if len(o.Sections) == 0 {
		o.Sections = map[int]core.MediaType{1: core.TypeMovie, 2: core.TypeShow}
	}
	def := func(d *time.Duration, v time.Duration) {
		if *d == 0 {
			*d = v
		}
	}
	def(&o.ModelTTL, 3*time.Hour)
	def(&o.RefreshEvery, 15*time.Minute)
	def(&o.RebuildDebounce, 20*time.Second)
	def(&o.Retention, 60*24*time.Hour)
	def(&o.ColdWait, 1500*time.Millisecond)
	def(&o.SourceTimeout, 10*time.Second)
	def(&o.LLMTimeout, 60*time.Second)
	def(&o.BuildTimeout, 3*time.Minute)
	def(&o.HalfLife, defaultHalfLife)
	def(&o.FlushEvery, 2*time.Second)
	if o.Workers <= 0 {
		o.Workers = 2
	}
	if o.MinRowItems == 0 {
		o.MinRowItems = minRowItems
	}
	switch {
	case o.Exploration == 0:
		o.Exploration = 0.5
	case o.Exploration < 0:
		o.Exploration = 0
	case o.Exploration > 1:
		o.Exploration = 1
	}
	if o.ImpressionBuffer <= 0 {
		o.ImpressionBuffer = 4096
	}
}

// genericID keys the model served to viewers whose own model is not built
// yet: popularity rows, no personal history.
const genericID int64 = -1

// Engine is the personalization engine.
type Engine struct {
	opts    Options
	log     *slog.Logger
	catalog core.Catalog
	state   core.State
	llm     recommend.LLMSource
	trakt   recommend.TraktSource
	store   *sqlStore
	rec     *recorder
	loc     *time.Location

	mu           sync.Mutex
	closed       bool
	coldDeadline time.Time          // non-zero after the first cold-model wait starts
	ownRows      map[int64]*ownRows // by viewer, until their model is there
	ownRowsLine  []ownRowsWaiter    // in line for ownRowsAtOnce
	ownRowsMade  int                // how many are being made
	// firstModelBy ends the wait for a first model, zero before it begins.
	// firstModel closes when there is one; firstRows is what a build has of it.
	firstModelBy    time.Time
	firstModel      chan struct{}
	firstRows       *userModel
	firstModelReady sync.Once
	// firstViewer asked for Home while there was no whole shared model.
	firstViewer int64
	// thinModels counts a viewer's first models that had fewer rows than the
	// shared Home (fillFirstModel).
	thinModels    map[int64]int
	models        map[int64]*userModel
	modelUsed     map[int64]time.Time // last request that read a viewer's model
	coldLoads     map[int64]*coldLoad
	ahead         map[int64]*aheadModel
	coldSlots     chan struct{}
	pageModels    map[int64]pageModel
	users         map[int64]core.User
	lastCtx       map[int64]core.HubContext
	flights       map[int64]*flight
	work          lifecycle.Activity
	modelRetries  map[int64]time.Time
	debounce      map[int64]*time.Timer
	debounceForce map[int64]bool
	// pages are the saved Recommendations pages (pages.go); saveMu
	// serializes page writes.
	pages         map[core.PageKey]core.RowPage
	saveMu        sync.Mutex
	extraHomeRows func(context.Context, *core.User, core.HubContext, string, int) []core.Hub
	rowKinds      *RowKindRegistry
	layoutVer     uint64
	ownerVer      uint64
	// ownerServed records that a page read owner rows since ownerVer last
	// moved (see ownerChangedLocked).
	ownerServed   bool
	ownerAttempt  uint64
	ownerProgress uint64
	owner         map[string]*ownerEntry
	ownerGood     map[string]ownerGoodEntry

	memoMu sync.Mutex
	memo   map[memoKey]*memoEntry

	libraryPools libraryPools

	shared sharedBrowses // catalogue browses shared by unrestricted viewers

	presentationMu sync.Mutex
	presentations  map[memoKey]presentation

	// Netflix-style hooks state (hooks.go), created on first use.
	hookOnce sync.Once
	hook     *hookState

	hubMu    sync.RWMutex
	hubKinds map[string]string

	playMu      sync.Mutex
	active      map[playKey]*activePlay
	closedPlays map[playKey]closedPlay

	statsMu          sync.Mutex
	statsBuildMu     sync.Mutex
	statsInvalidated time.Time

	invalMu sync.Mutex
	inval   *clusterbus.Invalidator // nil on a standalone server

	actMu  sync.Mutex
	actAt  time.Time
	actRes *activityResult
	// Buffered so the first statistics read can wake its background refresh.
	viewerStatsWake   chan struct{}
	viewerStatsRepair atomic.Bool

	rk *rankerState // learned ranker (ranker.go); nil when disabled

	queue      chan int64
	events     chan state.Event
	deliveries chan deliveredPlay
	evSync     chan chan struct{}
	unsub      func()
	ctx        context.Context
	cancel     context.CancelFunc
	wg         sync.WaitGroup
}

type flight struct {
	done chan struct{}
	err  error // read after done closes
	// started: a worker is building; again: a request arrived after the
	// build read its inputs, so it must run once more (guarded by e.mu).
	started, again bool
	// waited: a caller waits for it, so it does not wait for the start to
	// settle or give way to clients (guarded by e.mu).
	waited bool
	// fresh marks a cold viewer whose owner just saved a taste correction.
	// Their first Home must see the rebuilt model instead of the generic one.
	fresh       bool
	requestedAt time.Time
}

var (
	_ core.Recommender           = (*Engine)(nil)
	_ core.ContextualRecommender = (*Engine)(nil)
	_ core.ImpressionSink        = (*Engine)(nil)
	_ core.PersonalScorer        = (*Engine)(nil)
)

// New builds the engine and starts its background work (impression
// writer, event handling, model builders, scheduler). Call Close on
// shutdown.
func New(opts Options) (*Engine, error) {
	if opts.DB == nil {
		return nil, errors.New("personalize: DB is required")
	}
	if opts.Catalog == nil {
		return nil, errors.New("personalize: Catalog is required")
	}
	opts.defaults()
	st := &sqlStore{db: opts.DB, loc: opts.Location}
	e := &Engine{
		opts: opts, log: opts.Logger, catalog: opts.Catalog, state: opts.State, llm: opts.LLM, trakt: opts.Trakt,
		store: st, loc: opts.Location, rowKinds: NewRowKindRegistry(),
		models: map[int64]*userModel{}, modelUsed: map[int64]time.Time{},
		coldLoads: map[int64]*coldLoad{}, coldSlots: make(chan struct{}, max(2, runtime.GOMAXPROCS(0)/4)), users: map[int64]core.User{}, lastCtx: map[int64]core.HubContext{},
		flights: map[int64]*flight{}, debounce: map[int64]*time.Timer{}, debounceForce: map[int64]bool{}, owner: map[string]*ownerEntry{}, ownerGood: map[string]ownerGoodEntry{},
		hubKinds: map[string]string{}, active: map[playKey]*activePlay{}, closedPlays: map[playKey]closedPlay{}, memo: map[memoKey]*memoEntry{},
		firstModel: make(chan struct{}), queue: make(chan int64, 1024), events: make(chan state.Event, 4096), deliveries: make(chan deliveredPlay, 256), evSync: make(chan chan struct{}),
	}
	if opts.RefreshEvery > 0 {
		e.viewerStatsWake = make(chan struct{}, 1)
	}
	e.rec = newRecorder(st, e.log, opts.ImpressionBuffer, opts.FlushEvery)
	var err error
	if e.pages, err = st.loadPages(context.Background()); err != nil {
		return nil, err
	}
	if opts.Dependencies != nil {
		e.opts.Base, e.opts.Collections, err = opts.Dependencies(e)
		if err != nil {
			return nil, err
		}
	}
	e.extraHomeRows = opts.ExtraHomeRows
	e.ctx, e.cancel = context.WithCancel(context.Background())
	e.startRanker()
	e.wg.Add(1)
	go func() { defer e.wg.Done(); e.rec.run(e.ctx) }()
	e.wg.Add(1)
	go e.eventLoop(e.ctx)
	e.wg.Add(1)
	go e.expireMemos(e.ctx)
	for i := 0; i < opts.Workers; i++ {
		e.wg.Add(1)
		go e.worker(e.ctx)
	}
	if opts.Events != nil {
		e.unsub = opts.Events.Subscribe(e.onEvent)
	}
	if opts.RefreshEvery > 0 {
		e.wg.Add(1)
		go e.scheduler(e.ctx)
	}
	return e, nil
}

// Close stops background work, writing any queued impressions.
func (e *Engine) Close() {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return
	}
	e.closed = true
	for user, t := range e.debounce {
		if t.Stop() {
			delete(e.debounce, user)
			e.work.Done()
		}
	}
	e.mu.Unlock()
	e.SetBus(nil)
	if e.unsub != nil {
		e.unsub()
	}
	e.cancel()
	e.wg.Wait()
}

func (e *Engine) now() time.Time { return e.opts.Now() }

func (e *Engine) serverName() string {
	if n := e.opts.ServerName(); n != "" {
		return n
	}
	return "This Server"
}

func (e *Engine) allSections(ctx context.Context) map[int]core.MediaType {
	if ctx == nil {
		ctx = e.ctx
	}
	out := make(map[int]core.MediaType, len(e.opts.Sections))
	for id, mt := range e.opts.Sections {
		out[id] = mt
	}
	if e.opts.LibrarySections != nil {
		for id, mt := range e.opts.LibrarySections(ctx) {
			if id > 0 && (mt == core.TypeMovie || mt == core.TypeShow || mt == "") {
				out[id] = mt
			}
		}
	}
	return out
}

func (e *Engine) firstSectionID(ctx context.Context, want core.MediaType) int {
	secs := e.allSections(ctx)
	ids := make([]int, 0, len(secs))
	for id, mt := range secs {
		if mt == want && id > 0 {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		if want == core.TypeShow {
			return 2
		}
		return 1
	}
	sort.Ints(ids)
	return ids[0]
}

func (e *Engine) sectionMediaType(ctx context.Context, id int) (core.MediaType, bool) {
	if id <= 0 {
		return "", false
	}
	if ctx == nil {
		ctx = e.ctx
	}
	if e.opts.LibrarySections != nil {
		if mt, ok := e.opts.LibrarySections(ctx)[id]; ok && (mt == core.TypeMovie || mt == core.TypeShow || mt == "") {
			return mt, true
		}
	}
	mt, ok := e.opts.Sections[id]
	return mt, ok
}

// ---- core.Recommender / core.ContextualRecommender ----------------------------

// HomeHubs implements core.Recommender with a context derived from the
// clock only (device unknown).
func (e *Engine) HomeHubs(ctx context.Context, user *core.User, limit int) ([]core.Hub, error) {
	ctx = core.WithCatalogViewer(ctx, user)
	return e.HomeHubsFor(ctx, user, core.NewHubContext(e.now().In(e.loc), "", "", ""), limit)
}

// SectionHubs implements core.Recommender.
func (e *Engine) SectionHubs(ctx context.Context, user *core.User, t core.MediaType, limit int) ([]core.Hub, error) {
	ctx = core.WithCatalogViewer(ctx, user)
	return e.SectionHubsFor(ctx, user, t, core.NewHubContext(e.now().In(e.loc), "", "", ""), limit)
}

// Related implements core.Recommender by combining the base recommender's
// detail-page rows with personalized context-aware shelves (Closer to Your
// Taste, Same Vibe Under 105 Minutes, and high-affinity craft/auteur matches)
// when the viewer's model is warm.
func (e *Engine) Related(ctx context.Context, user *core.User, key core.RatingKey, limit int) ([]core.Hub, error) {
	ctx, cancel := core.WithDetailRowRead(core.WithCatalogViewer(ctx, user))
	defer cancel()
	m := e.readyViewerModel(ctx, user)
	excluded, signature, err := e.exclusions(ctx, user)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil
		}
		return nil, err
	}
	fetch := limit
	if len(excluded) > 0 {
		fetch = min(max(limit, 12)*4, 1000)
	}
	var hubs []core.Hub
	if e.opts.Base != nil {
		hubs, err = e.opts.Base.Related(ctx, user, key, fetch)
		if err != nil {
			if ctx.Err() != nil {
				return nil, nil
			}
			return nil, err
		}
	} else {
		items, serr := e.catalog.Similar(ctx, key, fetch)
		if serr != nil {
			if ctx.Err() != nil {
				return nil, nil
			}
			return nil, serr
		}
		items = recommend.FilterTitles(items, user)
		if len(items) > 0 {
			hubs = []core.Hub{{ID: "movie.similar", Title: "More Like This", Context: "hub.movie.similar", Style: "shelf", Items: items}}
		}
	}
	if len(excluded) > 0 {
		for i := range hubs {
			items := make([]core.Title, 0, len(hubs[i].Items))
			for _, item := range hubs[i].Items {
				if !excluded.contains(&item) || core.IsDetailCollectionRow(hubs[i].ID) && item.Key == key {
					items = append(items, item)
				}
			}
			hubs[i].Items = items
		}
	}
	if ctx.Err() == nil && m != nil && (e.opts.NotInterestedSnapshot == nil || m.preferenceSignature == signature) {
		hubs = e.enrichRelated(ctx, user, m, key, fetch, hubs, excluded)
	}
	if len(excluded) == 0 {
		return hubs, nil
	}
	out := make([]core.Hub, 0, len(hubs))
	for _, h := range hubs {
		if core.IsDetailCollectionRow(h.ID) {
			h.Items = core.LimitDetailCollection(h.Items, key, limit)
		} else if limit > 0 && len(h.Items) > limit {
			h.Items = h.Items[:limit]
		}
		if len(h.Items) > 0 {
			out = append(out, h)
		}
	}
	return out, nil
}

// enrichRelated appends personalized detail shelves from the viewer's warm
// model without blocking on a rebuild.
func (e *Engine) enrichRelated(ctx context.Context, user *core.User, m *userModel, key core.RatingKey, limit int, base []core.Hub, excluded excludedTitles) []core.Hub {
	if limit <= 0 {
		limit = 12
	}
	if m.taste == nil || m.taste.Confidence < minPersonalConfidence {
		return base
	}
	tk := tasteKey(key)
	src, err := recommend.RelatedTitle(ctx, e.catalog, tk)
	if err != nil || src == nil {
		return base
	}
	prefix := "movie"
	relType := core.TypeMovie
	if src.Type == core.TypeShow || src.Type == core.TypeSeason || src.Type == core.TypeEpisode {
		prefix, relType = "tv", core.TypeShow
	}
	seen := map[core.RatingKey]bool{key: true, tk: true}
	for _, h := range base {
		for _, it := range h.Items {
			seen[it.Key] = true
		}
	}
	var cands []core.Title
	seenCand := map[core.RatingKey]bool{key: true, tk: true}
	for _, r := range m.rows {
		for _, it := range r.items {
			if it.t.Type == relType && !excluded.contains(&it.t) && !seenCand[it.t.Key] && contentrating.Allowed(it.t.ContentRating, user.MaxContentRating) {
				seenCand[it.t.Key] = true
				cands = append(cands, it.t)
			}
		}
	}
	type scored struct {
		t   core.Title
		val float64
	}
	// 1. "Closer to Your Taste": candidates from the viewer's personal rows
	// that share thematic/feature DNA with the opened title.
	var closer []scored
	for _, t := range cands {
		if seen[t.Key] {
			continue
		}
		sim := titleSimilarity(src, &t)
		fit, _ := m.taste.Fit(&t)
		if sim >= 0.18 && fit >= 0.15 {
			closer = append(closer, scored{t: t, val: 0.55*fit + 0.45*sim})
		}
	}
	if len(closer) >= 3 {
		sort.SliceStable(closer, func(i, j int) bool { return closer[i].val > closer[j].val })
		var items []core.Title
		for i := 0; i < len(closer) && i < limit; i++ {
			seen[closer[i].t.Key] = true
			items = append(items, closer[i].t)
		}
		base = append(base, core.Hub{
			ID: prefix + ".personal", Title: "Closer to Your Taste",
			Type: relType, Context: "hub." + prefix + ".personal", Style: "shelf", Items: items,
		})
	}
	// 2. "Same Vibe, Shorter Runtime": when the opened movie is 125+ minutes,
	// offer sub-105-minute matches in the same genre.
	if relType == core.TypeMovie && minutes(src) >= 125 {
		srcGenres := normGenres(src.Genres)
		var shorter []scored
		for _, t := range cands {
			if seen[t.Key] || minutes(&t) <= 0 || minutes(&t) > 105 {
				continue
			}
			if !anyShared(normGenres(t.Genres), srcGenres) {
				continue
			}
			fit, _ := m.taste.Fit(&t)
			if fit >= 0 {
				shorter = append(shorter, scored{t: t, val: 0.5*fit + 0.3*titleSimilarity(src, &t) + 0.2*quality(&t)})
			}
		}
		if len(shorter) >= 3 {
			sort.SliceStable(shorter, func(i, j int) bool { return shorter[i].val > shorter[j].val })
			var items []core.Title
			for i := 0; i < len(shorter) && i < limit; i++ {
				seen[shorter[i].t.Key] = true
				items = append(items, shorter[i].t)
			}
			base = append(base, core.Hub{
				ID: prefix + ".shorter", Title: "Same Vibe, Under 105 Minutes",
				Type: relType, Context: "hub." + prefix + ".shorter", Style: "shelf", Items: items,
			})
		}
	}
	return base
}

// HomeHubsFor implements core.ContextualRecommender: the viewer's Home rows
// for this context, served from the precomputed model. The Continue
// Watching row is returned as a placeholder ("home.continue", no items)
// marking where the Plex front end should put its own.
func (e *Engine) HomeHubsFor(ctx context.Context, user *core.User, hc core.HubContext, limit int) ([]core.Hub, error) {
	ctx = core.WithCatalogViewer(ctx, user)
	p := e.home(ctx, user, hc, "", limit, false)
	pl := e.planFor(ctx, userID(user), surfHome)
	p.Rows = arrangePage(e.applyEtherCollections(ctx, pl, user, hc, slices.Clone(p.Rows)), pl, userID(user), hc, legacyHomePicks)
	return toHubs(p.Rows), nil
}

// SectionHubsFor implements core.ContextualRecommender for a library
// section's rows (below the front end's Continue Watching and Recently
// Added).
func (e *Engine) SectionHubsFor(ctx context.Context, user *core.User, t core.MediaType, hc core.HubContext, limit int) ([]core.Hub, error) {
	ctx = core.WithCatalogViewer(ctx, user)
	if hc.SectionID == 0 {
		hc.SectionID = e.firstSectionID(ctx, t)
	}
	p := e.home(ctx, user, hc, t, limit, false)
	def := legacyLibraryPicks
	if hc.HomeScoped {
		def = legacyHomePicks
	}
	pl := e.planFor(ctx, userID(user), e.sectionFor(t, hc))
	p.Rows = append(p.Rows, rowsFromHubs(e.tvDiscoveryHubs(ctx, user, t, p.Context, limit))...)
	p.Rows = arrangePage(e.applyEtherCollections(ctx, pl, user, hc, slices.Clone(p.Rows)), pl, userID(user), hc, def)
	return toHubs(p.Rows), nil
}

func toHubs(rows []core.HomeRow) []core.Hub {
	out := make([]core.Hub, 0, len(rows))
	for _, r := range rows {
		if r.Hidden {
			continue
		}
		h := r.Hub
		if r.Kind == KindContinue {
			h.Items = nil
		}
		out = append(out, h)
	}
	return out
}

// sectionFor is the page section of an engine request: Home for Home and
// scoped Home requests, else the request's library.
func (e *Engine) sectionFor(t core.MediaType, hc core.HubContext) string {
	if hc.HomeScoped {
		return surfHome
	}
	if hc.SectionID > 0 {
		if hc.Tab != "" {
			return string(core.LibraryPage(core.LibraryID(hc.SectionID), hc.Tab))
		}
		return librarySectionName(hc.SectionID)
	}
	return surfHome
}

func (e *Engine) hasSharedChart() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.models[genericID] != nil
}

// Use the selected chart even when the viewer's taste model was built at
// a different time. Keep its version in the assembled-page cache key.
func withSharedChart(model, shared *userModel) (*userModel, uint64) {
	if model == nil || shared == nil {
		return model, 0
	}
	if model == shared {
		return model, shared.version
	}
	if shared.first && slices.ContainsFunc(model.rows, func(row *candRow) bool { return row.kind == KindTop10Today && !candRowEmpty(row) }) {
		return model, 0 // their own was built with the charts the first rows lack
	}
	chart := slices.IndexFunc(shared.rows, func(row *candRow) bool { return row.kind == KindTop10Today })
	out := *model
	out.rows = slices.DeleteFunc(slices.Clone(model.rows), func(row *candRow) bool { return row.kind == KindTop10Today })
	if chart >= 0 {
		out.rows = append(out.rows, shared.rows[chart])
	}
	return &out, shared.version
}

// home is the one code path behind /hubs, /hubs/sections/{id} and the
// owner's Home preview.
func (e *Engine) home(ctx context.Context, user *core.User, hc core.HubContext, section core.MediaType, limit int, wait bool) core.HomePreview {
	ctx = core.WithCatalogViewer(ctx, user)
	return e.homeWithPolicy(ctx, user, hc, section, limit, wait, nil)
}

func (e *Engine) homeWithPolicy(ctx context.Context, user *core.User, hc core.HubContext, section core.MediaType, limit int, wait bool, allow func(context.Context, *core.User, *core.Title) bool) core.HomePreview {
	ctx = core.WithCatalogViewer(ctx, user)
	if limit <= 0 {
		limit = libraryCardWindow
	}
	if hc.Now.IsZero() {
		hc.Now = e.now().In(e.loc)
	}
	if section != "" && hc.SectionID == 0 {
		hc.SectionID = e.firstSectionID(ctx, section)
	}
	inLibrary := section != "" || hc.SectionID > 0
	u := core.User{}
	if user != nil {
		u = *user
	}
	p := core.HomePreview{GeneratedAt: e.now(), Context: hc, Rows: []core.HomeRow{}}
	excluded, exclusionSig, exclusionErr := e.exclusions(ctx, &u)
	if exclusionErr != nil {
		e.log.Warn("personalize: recommendation exclusions unavailable", "user", u.ID, "err", exclusionErr)
		responseexpiry.Note(ctx, responseexpiry.Never)
		reportRecommendationPending(ctx) // the last page with rows is better
		return p
	}
	pl := e.planFor(ctx, u.ID, e.sectionFor(section, hc))
	var m, shared *userModel
	needsModel := pl.needsRecommendationModel(u.ID, hc, e.canReadLibraryTopRated(section, hc))
	if needsModel {
		if !wait {
			leadRead, _ := ctx.Value(homeLeadReadKey{}).(bool)
			m, shared = e.modelForPage(ctx, &u, hc, exclusionSig, !leadRead && pl.usesSharedChart(u.ID, hc, section))
		} else {
			m = e.modelFor(ctx, &u, wait)
			e.mu.Lock()
			shared = e.models[genericID]
			e.mu.Unlock()
		}
		switch {
		case m == nil || m.partial:
			reportRecommendationPending(ctx)
		case (m.first || shared != nil && shared.first || e.ownRowsPending(u.ID)) && !core.KeptHome(ctx):
			// The stored titles alone fill the page. The charts from the provider
			// come half a minute later.
			core.ReportHomeWorkLater(ctx)
			responseexpiry.From(ctx).MarkPartial()
		}
	}
	m, chartVersion := withSharedChart(m, shared)
	var libraryCandidates uint64
	var libraryViewer string
	if inLibrary && needsModel {
		m, libraryCandidates, libraryViewer = e.libraryCandidates(ctx, &u, section, hc, m)
	}
	if m == nil {
		m = &userModel{user: u, generic: true, taste: &Taste{}}
	}
	rated, ratedRevision := e.readLibraryTopRated(ctx, &u, section, hc, pl)
	m = withLibraryTopRated(m, rated, section)
	libraryViewer += ratedRevision
	// Keep the saved placement even when no model is available. The Home
	// composer fills this slot with the current native continuation items.
	if !inLibrary && pl.listed[KindContinue] && !slices.ContainsFunc(m.rows, func(row *candRow) bool {
		return row.kind == KindContinue
	}) {
		model := *m
		model.rows = append(slices.Clone(m.rows), continueRow(nil))
		m = &model
	}
	stats := &statsSnapshot{}
	if needsModel {
		stats = e.statsFor(ctx, u.ID)
	}
	preview, previewing := previewKey(ctx)
	previewing = previewing && preview == pl.key
	// Previews fill their Continue Watching slot from live progress even
	// when the saved layout can be assembled without a taste model.
	var inprog []core.WatchStatus
	if !inLibrary && e.state != nil && (!m.generic || (wait || previewing) && pl.listed[KindContinue]) {
		var err error
		inprog, err = reqmemo.Do(ctx, fmt.Sprintf("personalize:in-progress:%p:%d", e, u.ID), func() ([]core.WatchStatus, error) {
			return e.state.InProgress(ctx, u.ID, 50)
		})
		if err != nil {
			e.log.Debug("personalize: in progress failed", "err", err)
		}
	}
	// Next Up follows committed watch state immediately. Plex Home already
	// supplies its continuation from the indexed native progress path.
	var nextUp strings.Builder
	if !core.PublishedCollectionReads(ctx) && !inLibrary && u.ID > 0 && e.state != nil && (needsModel || pl.listed[KindUpNext]) {
		model := *m
		model.rows = make([]*candRow, 0, len(m.rows)+1)
		for _, row := range m.rows {
			if row.kind != KindUpNext {
				model.rows = append(model.rows, row)
			}
		}
		rows, _ := reqmemo.Do(ctx, fmt.Sprintf("personalize:up-next:%p:%#v:%d", e, u, hc.Now.Unix()), func() ([]*candRow, error) {
			b := builder{e: e, ctx: core.WithLocalResponse(ctx), user: u, now: hc.Now}
			return b.genUpNext(), nil
		})
		for _, row := range rows {
			model.rows = append(model.rows, row)
			for _, item := range row.items {
				nextUp.WriteString(item.t.Key.String())
				nextUp.WriteByte(',')
			}
		}
		m = &model
	}
	layoutVer := e.layoutVersion()
	observe := core.ObserveSkippedRowTitles(ctx)
	var variants map[string]string
	if previewing {
		variants, _ = ctx.Value(previewVariantsKey{}).(map[string]string)
	} else {
		observe = nil
	}
	owner, ownerVer := e.ownerRows(ctx, &u, hc, section, pl, wait, m)
	if e.refillHomeCollections(ctx, &u, hc, section, pl, m, owner, wait) {
		// Watch changes can move the window independently of the saved collection.
		ownerVer = -1
	}
	// Rows the page builds for itself (another window, chosen libraries,
	// one row per library) join the owner rows: the same gates, dedupe and
	// ranking apply to them.
	var scopedLibrary core.LibraryID
	if hc.HomeScoped {
		scopedLibrary = core.LibraryID(hc.SectionID)
	}
	pageCtx := ctx
	pluginPending := false
	if (pl.listed[SourceShelf] || pl.listed[KindPluginFacet]) && core.HomeWorkObserved(ctx) {
		pageCtx = core.WithHomeWorkPending(ctx, func() {
			pluginPending = true
			core.ReportHomeWorkPending(ctx)
		})
	}
	derived := e.pageRows(pageCtx, pl, m, owner, &u, section, scopedLibrary)
	owner = append(owner, derived...)
	useUnwatchedHomeCollections(pl, owner)
	day := dayOf(hc.Now, e.loc)
	intent, intentVer := e.intentFor(u.ID, hc.Now)
	tune := resolveTuning(pl)
	// Library pages keep what the Home leads with off the page (the page's
	// "Skip titles Home already shows"). Scoped Home requests ARE the
	// viewer's Home, so they never dedupe against Home.
	var lead *homeLead
	if inLibrary && !hc.HomeScoped && pl.skipHome() {
		lead = e.homeLeadFor(ctx, &u, hc, libraryCardWindow, wait, allow)
	}
	key := memoKey{user: u.ID, page: pl.key, section: section, homeScoped: hc.HomeScoped, bucket: hc.Bucket(), day: day, hour: hc.Now.Hour(), limit: limit, model: m.version, chart: chartVersion,
		libraryCandidates: libraryCandidates, layout: layoutVer, stats: int64(stats.revision), owner: ownerVer, cw: progressSig(inprog, wait), nextUp: nextUp.String(),
		limits: u.MaxContentRating + "|" + fmt.Sprint(u.AllowedLibraries, u.IsOwner) + libraryViewer, intent: intentVer, tuning: tune.key(), exclusions: exclusionSig}
	if m.first || shared != nil && shared.first {
		key.limits += "|first" + strconv.Itoa(m.step) + "." + strconv.Itoa(len(m.rows)) // it has no version of its own
	}
	if pl.listed[SourceShelf] || pl.listed[KindPluginFacet] {
		key.pluginCandidates = pluginCandidateMembership(derived)
	}
	// A section is one library: same-type libraries never share an assembly.
	if inLibrary && hc.SectionID > 0 {
		key.library = core.LibraryID(hc.SectionID)
	}
	if lead != nil {
		key.lead = lead.sig
	}
	stableCardWindow := inLibrary && !hc.HomeScoped || pl.page.ListOrder
	publishPlexWindow := core.LiveApp(ctx) == "plex"
	requestedLimit := limit
	publishedLimit := requestedLimit
	if publishPlexWindow {
		publishedLimit = max(publishedLimit, 200)
		key.limits += "|plex-published"
	}
	if stableCardWindow {
		limit = max(limit, libraryCardWindow)
		key.limit = limit
		key.rowDefinitions = rowDefinitions(section, m.rows, owner)
	}
	draftPage, hasDraft := ctx.Value(draftPagesKey{}).(core.RowPage)
	draft := hasDraft && draftPage.Key == pl.key
	if _, counted := ctx.Value(countedPageKey{}).(countedPage); counted {
		draft = true // nobody sees it: it leaves no trace, as a preview doesn't
	}
	var policyContinue []candItem
	if allow != nil && !inLibrary {
		policyContinue = e.continueFrom(ctx, inprog)
	}
	hidden := map[core.RatingKey]bool{}
	// A custom library's section rows come only from that library's titles:
	// membership is applied to the full candidate pools here, before
	// assembly ranks and truncates rows, via the same hidden gate as
	// availability and viewer policy.
	libraryScoped := inLibrary && key.library != 0 && e.opts.LibraryMembers != nil
	if e.opts.FilterAvailable != nil || allow != nil || libraryScoped {
		var pool []core.Title
		seen := map[core.RatingKey]bool{}
		for _, row := range append(append([]*candRow{}, m.rows...), owner...) {
			pool = row.candidateTitles(pool)
		}
		if e.opts.FilterAvailable != nil {
			available := homefilter.Allowed(ctx, pool, e.opts.FilterAvailable)
			for _, title := range pool {
				if !available[title.Key] {
					hidden[title.Key] = true
				}
			}
		}
		if allow != nil {
			for _, candidate := range policyContinue {
				pool = append(pool, candidate.t)
			}
			// Preload parent shows of episodes/seasons in one batch so inherited
			// visibility checks in allow never trigger per-show CachedGet calls.
			var parents []core.RatingKey
			seenParent := map[core.RatingKey]bool{}
			for i := range pool {
				t := &pool[i]
				show := t.ShowKey
				if show == 0 && (t.Type == core.TypeEpisode || t.Type == core.TypeSeason) {
					show = core.ShowKey(t.Key.TMDB())
				}
				if show != 0 && !seenParent[show] {
					seenParent[show] = true
					parents = append(parents, show)
				}
			}
			preloadTitles(ctx, e.catalog, parents)
			policyCtx := ctx
			if prepare := core.CandidateTitlePreparation(ctx); prepare != nil {
				policyCtx = prepare(ctx, &u, pool)
			}
			for i := range pool {
				t := &pool[i]
				if !seen[t.Key] {
					seen[t.Key] = true
					if ctx.Err() != nil || !allow(policyCtx, &u, t) {
						hidden[t.Key] = true
					}
				}
			}
		}
		if libraryScoped {
			poolKeys := make([]core.RatingKey, 0, len(pool))
			seenKey := map[core.RatingKey]bool{}
			for i := range pool {
				if k := pool[i].Key; !seenKey[k] {
					seenKey[k] = true
					poolKeys = append(poolKeys, k)
				}
			}
			members, revision, scoped, err := e.opts.LibraryMembers(ctx, key.library, poolKeys)
			if err != nil {
				e.log.Warn("personalize: library membership unavailable", "library", key.library, "err", err)
				responseexpiry.Note(ctx, responseexpiry.Never)
				reportRecommendationPending(ctx)
				return p
			}
			if scoped {
				key.libraryRev = revision
				for _, k := range poolKeys {
					if !members[k] {
						hidden[k] = true
					}
				}
			}
		}
		keys := make([]int64, 0, len(hidden))
		for k, blocked := range hidden {
			if blocked {
				keys = append(keys, int64(k))
			}
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
		key.limits += fmt.Sprint(keys)
	}

	metadataRows := func(kind string) bool { return e.metadataRowAvailable(kind, section) }
	for _, kind := range []string{KindTrending, KindPopular, KindAiringToday, KindUpcoming} {
		if !metadataRows(kind) {
			key.limits += "|" + kind
		}
	}
	assemblyKinds := assembly{plan: pl, section: section}
	etherSpecs := e.etherCandidateFilters(ctx, &assemblyKinds, m.rows, owner)
	cacheable := ownerVer >= 0 && !pluginPending && !draft && observe == nil && len(etherSpecs) == 0
	if ent, ok := e.memoGet(key); ok && cacheable {
		e.touchPresentation(key, m.generic)
		p.Rows, p.HomeDeduped = ent.rows, ent.deduped
		if stableCardWindow || publishPlexWindow {
			p.Rows = limitPageCards(p.Rows, requestedLimit, max(limit, publishedLimit), publishPlexWindow)
		}
		return p
	}
	a := &assembly{
		minRow: max(e.opts.MinRowItems, 0), metadataRows: metadataRows,
		hidden: hidden, excluded: excluded, observe: observe,
		plan:  pl,
		model: m, user: u, hc: hc, section: section, limit: limit, owner: owner,
		global: stats.global, arms: stats.users[u.ID], allowed: e.allowedFor(&u), explore: e.opts.Exploration, day: day,
		intent: intent, tune: &tune, lead: lead,
	}
	if len(etherSpecs) > 0 {
		a.etherSpecs = etherSpecs
		a.etherFilter = func(sp *core.CollectionSpec, items []candItem) []candItem {
			return e.filterEtherCandidates(ctx, sp, &u, hc, items)
		}
	}
	if stableCardWindow {
		a.outputLimit = limit
		a.limit = libraryCardWindow
	}
	if publishPlexWindow {
		a.outputLimit = max(a.outputLimit, publishedLimit)
	}
	a.explore = clamp(a.explore*tune.exploreScale(), 0, 1)
	if !inLibrary {
		a.pageLen = legacyHomePicks
		if allow != nil {
			a.cw = policyContinue
		} else {
			a.cw = e.continueFrom(ctx, inprog)
		}
	} else if hc.HomeScoped {
		a.pageLen = legacyHomePicks
	} else {
		a.pageLen = legacyLibraryPicks
	}
	// Every row is assembled (the preview explains the ones the page cuts),
	// but only rows that will render claim titles (fill).
	a.maxRows = 100
	a.rk = e.newRankPass(u, hc, section, draft || observe != nil) // learned ranker (ranker.go)
	p.Rows = e.assemblePage(a, key, draft || pluginPending || len(etherSpecs) > 0)
	p.HomeDeduped = a.homeDeduped
	a.rk.publishRows(p.Rows) // feature snapshots for the serve log (ranker.go)
	for _, r := range p.Rows {
		e.registerHub(r.HubID, r.Kind)
		if variants != nil && (r.Kind == KindShowcase || r.Kind == KindBecause) {
			variants[r.HubID] = r.Title
		}
	}
	if cacheable {
		e.memoPut(key, memoEntry{rows: p.Rows, deduped: p.HomeDeduped})
	}
	if stableCardWindow || publishPlexWindow {
		p.Rows = limitPageCards(p.Rows, requestedLimit, max(limit, publishedLimit), publishPlexWindow)
	}
	return p
}

// A short response uses the same draft and memo as the normal card window.
func limitPageCards(rows []core.HomeRow, requested, assembled int, publish bool) []core.HomeRow {
	if requested >= assembled && !publish {
		return rows
	}
	out := slices.Clone(rows)
	for i := range out {
		r := &out[i]
		if publish {
			// The drafted items already respect row limits and cross-row
			// assignment. Unassigned candidates never belong to this row.
			if r.Hub.More && len(r.Items) > 0 {
				r.Hub.PublishedItems = r.Items
				r.Hub.More = false
			}
		}
		if len(r.Items) > requested && requested < assembled {
			r.Hub.PublishedItems = r.Items
			r.Items = r.Items[:requested]
			r.Hub.Items = r.Items
			r.Hub.More = true
			reasons := make(map[core.RatingKey]string, len(r.Items))
			for _, item := range r.Items {
				if reason, ok := r.ItemReasons[item.Key]; ok {
					reasons[item.Key] = reason
				}
			}
			r.ItemReasons = reasons
		}
	}
	return out
}

// ---- assembled-rows memo ------------------------------------------------------

// memoKey identifies one assembly: everything its result depends on. A
// new model, layout, statistics snapshot, owner rows or Continue Watching
// change produces a new key, so entries never need invalidating.
type memoKey struct {
	page              core.PageKey
	user              int64
	section           core.MediaType
	homeScoped        bool
	library           core.LibraryID // the section's library; 0 = Home or unknown
	libraryCandidates uint64
	libraryRev        int64 // that library's membership/rules revision
	bucket            string
	day               int
	hour              int // layout schedules have hour windows
	limit             int
	rowDefinitions    uint64 // identity of the library page candidate definitions
	pluginCandidates  uint64 // ordered candidates from live plugin shelves on Home
	model             uint64
	chart             uint64
	layout            uint64
	stats             int64
	owner             int64
	cw                string
	nextUp            string
	limits            string
	intent            uint64 // live session-intent version (#32); 0 = none
	tuning            string // the page's resolved dials
	lead              uint64 // what the Home leads with (library Home-dedupe); 0 = none
	exclusions        string // current explicit recommendation exclusions
}

type memoEntry struct {
	rows    []core.HomeRow
	deduped int
	at      time.Time
	bytes   int64
}

// memoTTL bounds how long an assembled screen is reused; clients poll
// /hubs often and the rows only change when an input does.
const memoTTL = 2 * time.Minute

// memoMaxEntries is a count backstop; memoMaxBytes is the real bound. Keys
// are shared across a viewer's devices and app sessions.
const memoMaxEntries = 1024
const memoMaxBytes = 32 << 20

// modelIdle is how long a viewer's model stays in memory without a request.
// The next one reads it from the database again.
const modelIdle = 24 * time.Hour

// dropIdleModelsLocked forgets published models of absent viewers. Changes to
// the library still rebuild them. Called with e.mu held.
func (e *Engine) dropIdleModelsLocked(now time.Time) {
	if e.opts.DB == nil {
		return
	}
	for id, m := range e.models {
		if id <= 0 || e.flights[id] != nil || m.publishedInputAt.IsZero() {
			continue
		}
		if used, ok := e.modelUsed[id]; !ok {
			e.modelUsed[id] = now
		} else if now.Sub(used) >= modelIdle {
			delete(e.models, id)
		}
	}
}

func (e *Engine) pruneMemos(now time.Time) {
	e.mu.Lock()
	e.dropIdleModelsLocked(now)
	for id, own := range e.ownRows {
		if !own.waiting && time.Since(own.used) >= modelIdle {
			delete(e.ownRows, id)
		}
	}
	for viewer, selected := range e.pageModels {
		if selected.minute < now.Unix()/60-1 {
			delete(e.pageModels, viewer)
		}
	}
	e.mu.Unlock()
	e.memoMu.Lock()
	for k, ent := range e.memo {
		if now.Sub(ent.at) >= memoTTL {
			delete(e.memo, k)
		}
	}
	e.memoMu.Unlock()
	e.presentationMu.Lock()
	for k, p := range e.presentations {
		if now.Sub(p.at) >= presentationTTL {
			delete(e.presentations, k)
		}
	}
	e.presentationMu.Unlock()
	e.shared.mu.Lock()
	for k, ent := range e.shared.entries {
		if time.Since(ent.at) >= sharedBrowseTTL {
			delete(e.shared.entries, k)
		}
	}
	e.shared.mu.Unlock()
}

func (e *Engine) expireMemos(ctx context.Context) {
	defer e.wg.Done()
	ticker := time.NewTicker(memoTTL / 2)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.pruneMemos(e.now())
		}
	}
}

func (e *Engine) memoGet(k memoKey) (memoEntry, bool) {
	e.memoMu.Lock()
	defer e.memoMu.Unlock()
	ent, ok := e.memo[k]
	if !ok {
		return memoEntry{}, false
	}
	if e.now().Sub(ent.at) >= memoTTL {
		delete(e.memo, k)
		return memoEntry{}, false
	}
	// Callers may append to or reorder the slice; the rows themselves are
	// read-only.
	return memoEntry{rows: append([]core.HomeRow(nil), ent.rows...), deduped: ent.deduped, at: ent.at}, true
}

func (e *Engine) memoPut(k memoKey, ent memoEntry) {
	rows := append([]core.HomeRow(nil), ent.rows...)
	size := int64(512) + memoSize(reflect.ValueOf(k)) + memoSize(reflect.ValueOf(rows))
	e.memoMu.Lock()
	defer e.memoMu.Unlock()
	now := e.now()
	delete(e.memo, k)
	if size > memoMaxBytes {
		return
	}
	var used int64
	for mk, ent := range e.memo {
		if now.Sub(ent.at) >= memoTTL {
			delete(e.memo, mk)
		} else {
			used += ent.bytes
		}
	}
	for len(e.memo) >= memoMaxEntries || used+size > memoMaxBytes {
		var oldest memoKey
		var oldestAt time.Time
		for mk, ent := range e.memo {
			if oldestAt.IsZero() || ent.at.Before(oldestAt) {
				oldest, oldestAt = mk, ent.at
			}
		}
		used -= e.memo[oldest].bytes
		delete(e.memo, oldest)
	}
	e.memo[k] = &memoEntry{rows: rows, deduped: ent.deduped, at: now, bytes: size}
}

// Continue Watching is ordered by recency. Only the Designer preview uses
// the exact position in its explanation for the row.
func progressSig(sts []core.WatchStatus, preview bool) string {
	var b strings.Builder
	for _, ws := range sts {
		b.WriteString(ws.Key.String())
		if core.ReachedWatchedThreshold(ws.ViewOffset, ws.Duration) {
			b.WriteByte('!')
		}
		if preview {
			b.WriteByte(':')
			b.WriteString(strconv.FormatInt(int64(ws.ViewOffset), 36))
			b.WriteByte(':')
			b.WriteString(strconv.FormatInt(int64(ws.Duration), 36))
		}
		b.WriteByte(',')
	}
	return b.String()
}

// allowedFor returns the media types a viewer's allowed sections cover
// (nil = everything).
func (e *Engine) allowedFor(u *core.User) func(core.MediaType) bool {
	if u == nil || u.IsOwner || len(u.AllowedLibraries) == 0 {
		return nil
	}
	secs := e.allSections(e.ctx)
	ok := map[core.MediaType]bool{}
	for _, id := range u.AllowedLibraries {
		if t, found := secs[int(id)]; found {
			if t == "" {
				ok[core.TypeMovie] = true
				ok[core.TypeShow] = true
			} else {
				ok[t] = true
			}
		}
	}
	return func(t core.MediaType) bool { return ok[t] }
}

// LayoutVersion stamps cached client screens. A saved Seasonal row also
// makes the local calendar day part of the stamp, so a cache hit cannot
// serve yesterday's holiday across midnight.
func (e *Engine) LayoutVersion() uint64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	rev := e.layoutVer + e.ownerVer
	for _, row := range e.pages[core.PageHome].Rows {
		if row.Source.Kind == core.RowSourceSeasonal {
			return rev ^ uint64(dayOf(e.now(), e.loc))<<32
		}
	}
	return rev
}

// HomeLayoutSettingsVersion stamps saved Home layout changes. Zero is
// reserved for hosts that provide only the combined LayoutVersion.
func (e *Engine) HomeLayoutSettingsVersion() uint64 {
	return e.layoutVersion() + 1
}

// layoutVersion counts saved layout changes; it keys the row memo.
func (e *Engine) layoutVersion() uint64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.layoutVer
}

func (e *Engine) ownerVersion() uint64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.ownerVer
}

// ---- core.PersonalScorer ---------------------------------------------------------

// ScoreTitles implements core.PersonalScorer: taste fit blended with
// quality, roughly -0.7..1 (higher = better fit for this viewer).
func (e *Engine) ScoreTitles(ctx context.Context, user *core.User, titles []core.Title) (map[core.RatingKey]float64, error) {
	m := e.readyViewerModel(ctx, user)
	if m == nil || m.taste == nil {
		return nil, nil
	}
	ts := m.taste
	out := make(map[core.RatingKey]float64, len(titles))
	for i := range titles {
		fit, _ := ts.Fit(&titles[i])
		out[titles[i].Key] = round3(0.7*fit + 0.3*quality(&titles[i]))
	}
	return out, nil
}

func userID(u *core.User) int64 {
	if u == nil {
		return 0
	}
	return u.ID
}

// BackgroundBusy counts queued and running model and row work.
func (e *Engine) BackgroundBusy() int { return e.work.Busy() }

// BackgroundIdle signals when viewer models, placed rows and their
// post-build callbacks have drained.
func (e *Engine) BackgroundIdle() <-chan struct{} { return e.work.Idle() }

// ClearPageModels drops every viewer's page model selection, as the next
// minute does, so a performance replay serves the models it has just
// published instead of the ones an earlier page chose this minute.
func (e *Engine) ClearPageModels() {
	e.mu.Lock()
	clear(e.pageModels)
	e.mu.Unlock()
}

// FlushDebounced starts every debounced rebuild now instead of after its
// delay, so the performance gate can wait for it rather than for the timer.
func (e *Engine) FlushDebounced() {
	e.mu.Lock()
	var users []int64
	for user, t := range e.debounce {
		if t.Stop() {
			delete(e.debounce, user)
			users = append(users, user)
		}
	}
	e.mu.Unlock()
	for _, user := range users {
		e.request(user)
		e.work.Done()
	}
}

// policyFor returns user's title policy check for titles, with the evidence
// for all of them read once first, or nil when no policy is installed.
func (e *Engine) policyFor(ctx context.Context, user *core.User, titles []core.Title) func(*core.Title) bool {
	if e.opts.Allowed == nil {
		return nil
	}
	if e.opts.PreparePolicy != nil && user != nil && !user.IsOwner && len(titles) != 0 {
		ctx = e.opts.PreparePolicy(ctx, user, titles)
	}
	return func(t *core.Title) bool { return e.opts.Allowed(ctx, user, t) }
}
