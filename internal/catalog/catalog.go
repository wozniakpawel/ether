// Package catalog implements core.Catalog: a SQLite mirror of a filtered
// TMDB slice plus on-demand fetches for anything else.
package catalog

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/flight"
	"github.com/braedonsaunders/ether/internal/itemtotal"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/lifecycle"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/sharefilter"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

func init() {
	store.Register("catalog", 1, `
CREATE TABLE catalog_titles (
  key INTEGER PRIMARY KEY,
  type TEXT NOT NULL,
  tmdb_id INTEGER NOT NULL DEFAULT 0,
  imdb TEXT NOT NULL DEFAULT '',
  tvdb INTEGER NOT NULL DEFAULT 0,
  show_key INTEGER NOT NULL DEFAULT 0,
  show_tmdb INTEGER NOT NULL DEFAULT 0,
  show_title TEXT NOT NULL DEFAULT '',
  season_title TEXT NOT NULL DEFAULT '',
  season INTEGER NOT NULL DEFAULT 0,
  episode INTEGER NOT NULL DEFAULT 0,
  title TEXT NOT NULL DEFAULT '',
  original_title TEXT NOT NULL DEFAULT '',
  sort_title TEXT NOT NULL DEFAULT '',
  tagline TEXT NOT NULL DEFAULT '',
  summary TEXT NOT NULL DEFAULT '',
  year INTEGER NOT NULL DEFAULT 0,
  released_ts INTEGER NOT NULL DEFAULT 0,
  runtime_sec INTEGER NOT NULL DEFAULT 0,
  status TEXT NOT NULL DEFAULT '',
  language TEXT NOT NULL DEFAULT '',
  content_rating TEXT NOT NULL DEFAULT '',
  content_rating_rank INTEGER NOT NULL DEFAULT 0,
  rating REAL NOT NULL DEFAULT 0,
  vote_count INTEGER NOT NULL DEFAULT 0,
  popularity REAL NOT NULL DEFAULT 0,
  poster TEXT NOT NULL DEFAULT '',
  backdrop TEXT NOT NULL DEFAULT '',
  still TEXT NOT NULL DEFAULT '',
  logo TEXT NOT NULL DEFAULT '',
  collection_id INTEGER NOT NULL DEFAULT 0,
  collection_name TEXT NOT NULL DEFAULT '',
  child_count INTEGER NOT NULL DEFAULT 0,
  leaf_count INTEGER NOT NULL DEFAULT 0,
  browsable INTEGER NOT NULL DEFAULT 0,
  added_at INTEGER NOT NULL DEFAULT 0,
  fetched_at INTEGER NOT NULL DEFAULT 0,
  detail INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX catalog_titles_type_browse_pop ON catalog_titles(type, browsable, popularity DESC);
CREATE INDEX catalog_titles_type_browse_rating ON catalog_titles(type, browsable, rating DESC);
CREATE INDEX catalog_titles_type_browse_released ON catalog_titles(type, browsable, released_ts DESC);
CREATE INDEX catalog_titles_type_browse_added ON catalog_titles(type, browsable, added_at DESC);
CREATE INDEX catalog_titles_sort ON catalog_titles(sort_title);
CREATE INDEX catalog_titles_tmdb ON catalog_titles(tmdb_id, type);
CREATE INDEX catalog_titles_imdb ON catalog_titles(imdb);
CREATE INDEX catalog_titles_tvdb ON catalog_titles(tvdb);
CREATE INDEX catalog_titles_show ON catalog_titles(show_key, season, episode);
CREATE INDEX catalog_titles_collection ON catalog_titles(collection_id);
CREATE INDEX catalog_titles_year ON catalog_titles(year);
CREATE TABLE catalog_genres (key INTEGER NOT NULL, genre TEXT NOT NULL, PRIMARY KEY(key, genre));
CREATE INDEX catalog_genres_genre ON catalog_genres(genre, key);
CREATE TABLE catalog_studios (key INTEGER NOT NULL, studio TEXT NOT NULL, PRIMARY KEY(key, studio));
CREATE INDEX catalog_studios_studio ON catalog_studios(studio, key);
CREATE TABLE catalog_countries (key INTEGER NOT NULL, country TEXT NOT NULL, PRIMARY KEY(key, country));
CREATE INDEX catalog_countries_country ON catalog_countries(country, key);
CREATE TABLE catalog_credits (
  key INTEGER NOT NULL, person_tmdb INTEGER NOT NULL, name TEXT NOT NULL DEFAULT '',
  role TEXT NOT NULL DEFAULT '', kind TEXT NOT NULL DEFAULT 'cast', ord INTEGER NOT NULL DEFAULT 0,
  thumb TEXT NOT NULL DEFAULT '', PRIMARY KEY(key, person_tmdb, kind, role));
CREATE INDEX catalog_credits_person ON catalog_credits(person_tmdb, key);
CREATE TABLE catalog_collections (
  tmdb_id INTEGER PRIMARY KEY, name TEXT NOT NULL DEFAULT '', summary TEXT NOT NULL DEFAULT '',
  poster TEXT NOT NULL DEFAULT '', backdrop TEXT NOT NULL DEFAULT '', fetched_at INTEGER NOT NULL DEFAULT 0);
CREATE TABLE catalog_meta (k TEXT PRIMARY KEY, v TEXT NOT NULL DEFAULT '');
`)
	store.Register("catalog", 2, `
CREATE TABLE catalog_keywords (key INTEGER NOT NULL, keyword TEXT NOT NULL, PRIMARY KEY(key, keyword));
CREATE INDEX catalog_keywords_keyword ON catalog_keywords(keyword, key);
`)
	store.Register("catalog", 3, `ALTER TABLE catalog_titles ADD COLUMN adult INTEGER NOT NULL DEFAULT 0;`)
	// detail_at is when the full detail payload was last fetched. fetched_at
	// also moves on every summary upsert (sync, lists and search), so it cannot
	// decide when details are stale.
	store.Register("catalog", 5, `ALTER TABLE catalog_titles ADD COLUMN detail_at INTEGER NOT NULL DEFAULT 0;`)
	store.Register("catalog", 6, dropUnkeyableEpisodes)
	store.Register("catalog", 9, `
CREATE TABLE catalog_home_release (key INTEGER PRIMARY KEY, checked INTEGER NOT NULL DEFAULT 0, earliest_ts INTEGER NOT NULL DEFAULT 0, fallback_admitted INTEGER NOT NULL DEFAULT 0, attempted_at INTEGER NOT NULL DEFAULT 0);
CREATE INDEX catalog_home_release_pending ON catalog_home_release(checked,earliest_ts,fallback_admitted);
CREATE TABLE catalog_home_release_dates (key INTEGER NOT NULL, country TEXT NOT NULL, kind INTEGER NOT NULL, released_ts INTEGER NOT NULL, PRIMARY KEY(key,country,kind,released_ts));
`)
	store.Register("catalog", 10, `CREATE INDEX catalog_titles_episode_aired ON catalog_titles(show_key, released_ts DESC) WHERE type='episode' AND released_ts>0;
CREATE INDEX catalog_titles_season_episode_aired ON catalog_titles(show_key, season, released_ts DESC) WHERE type='episode' AND released_ts>0;
CREATE INDEX catalog_titles_episode_global_aired ON catalog_titles(released_ts DESC, key ASC) WHERE type='episode' AND released_ts>0 AND adult=0;`)
	store.Register("catalog", 11, `ALTER TABLE catalog_titles ADD COLUMN last_air_ts INTEGER NOT NULL DEFAULT 0;`)
	store.Register("catalog", 12, `CREATE TABLE catalog_people (person_tmdb INTEGER PRIMARY KEY, imdb TEXT NOT NULL DEFAULT '');`)
	store.Register("catalog", 13, `ALTER TABLE catalog_credits ADD COLUMN provider_id TEXT NOT NULL DEFAULT '';`)
	store.Register("catalog", 14, `CREATE TABLE catalog_remote_trailers (key INTEGER PRIMARY KEY, name TEXT NOT NULL DEFAULT '', url TEXT NOT NULL);`)
	// Alternative titles (altTitles) for release-name matching, from the
	// detail fetch; at most maxAltTitles per title, keyed for hydration.
	store.Register("catalog", 15, `CREATE TABLE catalog_alt_titles (key INTEGER NOT NULL, title TEXT NOT NULL, PRIMARY KEY(key, title));`)
	// content_rating_source records where content_rating came from; see
	// rating.go. content_rating_rank now holds contentrating.Level, re-ranked
	// once by the child rating projection migration.
	store.Register("catalog", 19, `ALTER TABLE catalog_titles ADD COLUMN content_rating_source TEXT NOT NULL DEFAULT '';`)
	// release_known is 1 when released_ts is a real Unix instant and 0 when
	// the date is unknown. Zero stays the unknown sentinel: a date before
	// 1970 is negative, so "released_ts>0" is not "has a date". The column
	// is generated so every writer of released_ts keeps the flag, including
	// rows already stored. SQLite cannot ALTER in a STORED generated column,
	// so the flag is VIRTUAL there. PostgreSQL stores it. The aired indexes
	// use the flag and therefore include those historical instants.
	const releaseKnownSQLite = `
ALTER TABLE catalog_titles ADD COLUMN release_known INTEGER GENERATED ALWAYS AS (CASE WHEN released_ts<>0 THEN 1 ELSE 0 END) VIRTUAL;
DROP INDEX IF EXISTS catalog_titles_episode_aired;
DROP INDEX IF EXISTS catalog_titles_season_episode_aired;
DROP INDEX IF EXISTS catalog_titles_episode_global_aired;
CREATE INDEX catalog_titles_episode_aired ON catalog_titles(show_key, released_ts DESC) WHERE type='episode' AND release_known=1;
CREATE INDEX catalog_titles_season_episode_aired ON catalog_titles(show_key, season, released_ts DESC) WHERE type='episode' AND release_known=1;
CREATE INDEX catalog_titles_episode_global_aired ON catalog_titles(released_ts DESC, key ASC) WHERE type='episode' AND release_known=1 AND adult=0;
`
	store.Register("catalog", 20, releaseKnownSQLite)
	// Catalog migration 21 is the recent-episodes index, owned elsewhere.
	// primary_released_ts is TMDB's primary release_date. year_source says
	// which date produced year (empty until this correction has seen the
	// row). year_checked_at cools down a failed refresh. The pending index
	// is the background queue: detailed movies whose primary date was never
	// stored, browsable and most popular first.
	store.Register("catalog", 22, `
ALTER TABLE catalog_titles ADD COLUMN primary_released_ts INTEGER NOT NULL DEFAULT 0;
ALTER TABLE catalog_titles ADD COLUMN year_source TEXT NOT NULL DEFAULT '';
ALTER TABLE catalog_titles ADD COLUMN year_checked_at INTEGER NOT NULL DEFAULT 0;
CREATE INDEX catalog_titles_movie_year_pending ON catalog_titles(browsable DESC, popularity DESC, key) WHERE type='movie' AND year_source='';
`)
	store.RegisterDialect("catalog", 20, store.Postgres, `
ALTER TABLE catalog_titles ADD COLUMN release_known BIGINT GENERATED ALWAYS AS (CASE WHEN released_ts<>0 THEN 1 ELSE 0 END) STORED;
DROP INDEX IF EXISTS catalog_titles_episode_aired;
DROP INDEX IF EXISTS catalog_titles_season_episode_aired;
DROP INDEX IF EXISTS catalog_titles_episode_global_aired;
CREATE INDEX catalog_titles_episode_aired ON catalog_titles(show_key, released_ts DESC) WHERE type='episode' AND release_known=1;
CREATE INDEX catalog_titles_season_episode_aired ON catalog_titles(show_key, season, released_ts DESC) WHERE type='episode' AND release_known=1;
CREATE INDEX catalog_titles_episode_global_aired ON catalog_titles(released_ts DESC, key ASC) WHERE type='episode' AND release_known=1 AND adult=0;
`)
	store.Register("catalog", 26, `
CREATE INDEX IF NOT EXISTS catalog_titles_type_browse_updated ON catalog_titles(type, browsable, adult, fetched_at DESC, key ASC);
CREATE INDEX IF NOT EXISTS catalog_titles_episode_updated ON catalog_titles(fetched_at DESC, key ASC) WHERE type='episode' AND release_known=1 AND adult=0;
CREATE INDEX IF NOT EXISTS catalog_titles_season_key ON catalog_titles(key ASC) WHERE type='season' AND adult=0;
CREATE INDEX IF NOT EXISTS catalog_titles_season_updated ON catalog_titles(fetched_at DESC, key ASC) WHERE type='season' AND adult=0;
CREATE INDEX IF NOT EXISTS catalog_titles_season_released ON catalog_titles(released_ts DESC, key ASC) WHERE type='season' AND release_known=1 AND adult=0;
`)
	// Seasons by show. Hydrating episodes, aired counts and grandchildren
	// read a show's seasons; through catalog_titles_show that walked every
	// episode of the show to find its few season rows.
	store.Register("catalog", 31, `CREATE INDEX IF NOT EXISTS catalog_titles_show_seasons ON catalog_titles(show_key, season) WHERE type='season';`)
	// Browse and jump-bar ranges use the same byte ordering as SQLite.
	store.Register("catalog", 30, `SELECT 1;`)
	store.RegisterDialect("catalog", 30, store.Postgres, `ALTER TABLE catalog_titles ALTER COLUMN sort_title TYPE TEXT COLLATE "C";`)
	store.Register("catalog", 27, `CREATE INDEX catalog_countries_lower_country ON catalog_countries(LOWER(country), key);`)
	store.Register("catalog", 7, `
CREATE INDEX catalog_titles_type_browse_sort ON catalog_titles(type, browsable, adult, sort_title ASC, key ASC);
CREATE INDEX catalog_titles_browse_warm ON catalog_titles(browsable, detail, adult, popularity DESC, vote_count DESC);
CREATE INDEX catalog_titles_type_browse_year ON catalog_titles(type, browsable, adult, year DESC, popularity DESC);
CREATE INDEX catalog_titles_type_browse_lang ON catalog_titles(type, browsable, adult, language, popularity DESC);
CREATE INDEX catalog_titles_type_browse_runtime ON catalog_titles(type, browsable, adult, runtime_sec, popularity DESC);
CREATE INDEX catalog_credits_person_kind ON catalog_credits(person_tmdb, kind, key);
`)
	// english_title holds TMDB's primary en-US title when the catalogue
	// language is non-English, so release matching keeps accepting English
	// releases of foreign titles across catalogue refreshes (#609).
	store.Register("catalog", 63, `ALTER TABLE catalog_titles ADD COLUMN english_title TEXT NOT NULL DEFAULT '';`)
	// enforcement_rating holds the canonical US-scale enforcement rating
	// ("G", "PG", "PG-13", "R", "NC-17") or UncertifiedAdult ("XXX"),
	// backfilled lazily on refresh while leaving displayed content_rating
	// untouched.
	store.Register("catalog", 64, `ALTER TABLE catalog_titles ADD COLUMN enforcement_rating TEXT NOT NULL DEFAULT '';`)
	// certifications holds the JSON map of uppercase ISO 3166-1 country codes
	// to bare certificates (for example {"GB":"12A","US":"PG-13"}) so
	// viewer-localized surfaces can pick the viewer's preferred region.
	store.Register("catalog", 65, `ALTER TABLE catalog_titles ADD COLUMN certifications TEXT NOT NULL DEFAULT '';`)
	store.Register("catalog", 94, `
ALTER TABLE catalog_titles ADD COLUMN summary_language TEXT NOT NULL DEFAULT '';
ALTER TABLE catalog_titles ADD COLUMN tagline_language TEXT NOT NULL DEFAULT '';
`)
	store.Register("catalog", 107, `ALTER TABLE catalog_titles ADD COLUMN runtime_before_consensus_sec INTEGER NOT NULL DEFAULT 0;`)
	store.Register("catalog", 100, `ALTER TABLE catalog_titles ADD COLUMN poster_brand TEXT NOT NULL DEFAULT '';`)
	store.Register("catalog", 95, `CREATE INDEX catalog_people_imdb ON catalog_people(imdb) WHERE imdb<>'';`)
}

// dropUnkeyableEpisodes removes mirrored seasons and episodes whose numbers
// do not fit a rating key (episodeKeyFits). Before that check, a season
// numbered by year (2023) was stored under another show's episode key,
// overwriting that show's row; both are mirror data and are fetched again
// on demand.
const dropUnkeyableEpisodes = `DELETE FROM catalog_titles WHERE
 (type='episode' AND (season < 0 OR season >= 1000 OR episode < 0 OR episode >= 10000))
 OR (type='season' AND (season < 0 OR season >= 1000));`

// TMDB is the subset of the TMDB client the catalogue needs.
// *tmdb.Client satisfies it.
type TMDB interface {
	MovieDetails(ctx context.Context, id int64) (*tmdb.MovieDetails, error)
	TVDetails(ctx context.Context, id int64) (*tmdb.TVDetails, error)
	SeasonDetails(ctx context.Context, tvID int64, season int) (*tmdb.SeasonDetails, error)
	EpisodeExternalIDs(ctx context.Context, tvID int64, season, episode int) (*tmdb.ExternalIDs, error)
	CollectionDetails(ctx context.Context, id int64) (*tmdb.CollectionDetails, error)
	DiscoverMovies(ctx context.Context, p tmdb.DiscoverParams) (*tmdb.Paged[tmdb.Movie], error)
	DiscoverTV(ctx context.Context, p tmdb.DiscoverParams) (*tmdb.Paged[tmdb.TVShow], error)
	SearchMovies(ctx context.Context, q string, page int) (*tmdb.Paged[tmdb.Movie], error)
	SearchTV(ctx context.Context, q string, page int) (*tmdb.Paged[tmdb.TVShow], error)
	SearchMulti(ctx context.Context, q string, page int) (*tmdb.Paged[tmdb.MultiResult], error)
	TrendingMovies(ctx context.Context, window string, page int) (*tmdb.Paged[tmdb.Movie], error)
	TrendingTV(ctx context.Context, window string, page int) (*tmdb.Paged[tmdb.TVShow], error)
	TrendingAll(ctx context.Context, window string, page int) (*tmdb.Paged[tmdb.MultiResult], error)
	MovieList(ctx context.Context, list string, page int) (*tmdb.Paged[tmdb.Movie], error)
	TVList(ctx context.Context, list string, page int) (*tmdb.Paged[tmdb.TVShow], error)
	MovieSimilar(ctx context.Context, id int64, page int) (*tmdb.Paged[tmdb.Movie], error)
	MovieRecommendations(ctx context.Context, id int64, page int) (*tmdb.Paged[tmdb.Movie], error)
	TVSimilar(ctx context.Context, id int64, page int) (*tmdb.Paged[tmdb.TVShow], error)
	TVRecommendations(ctx context.Context, id int64, page int) (*tmdb.Paged[tmdb.TVShow], error)
	FindByExternalID(ctx context.Context, source, id string) (*tmdb.FindResult, error)
	Genres(ctx context.Context, mediaType string) ([]tmdb.Genre, error)
}

var _ TMDB = (*tmdb.Client)(nil)
var _ core.Catalog = (*Catalog)(nil)

// tmdbRef is the swappable metadata client. The pointer is what concurrent
// readers and SetTMDB publish.
type tmdbRef struct{ client TMDB }

// Catalog implements core.Catalog.
type Catalog struct {
	markMu                sync.Mutex // one flush or reload of the marks at a time
	settlesBegun          atomic.Uint64
	settlesEnded          atomic.Uint64
	settlingMarks         atomic.Bool
	markSeq               uint64 // under unwrittenMu, as asking is
	asking                map[core.RatingKey]inquiry
	keptMu                sync.Mutex // keptDue and keptLooked
	keptDue               bool       // a look at the marks after Keep's changes is to come
	keptLooked            time.Time
	marks                 sync.Map   // core.RatingKey -> tmdbMark
	unwrittenMu           sync.Mutex // held for map access only
	unwritten             map[core.RatingKey]unwrittenMark
	markWrites            *store.Outbox[struct{}, struct{}]
	startedAt             int64            // unix time of New
	datesAsked            sync.Map         // movie key -> whether TMDB has answered for its dates since then
	dashboardTallies      dashboardTallies // guarded by cacheMu
	tallySnapshot         tallySnapshot    // guarded by cacheMu
	localMediaNodeID      string
	ownerCollectionLabels bool
	searchFile            searchFile
	viewerSets            viewerSets
	searchJudge           searchJudgeLimits
	libraryMembership     libraryMembershipCache
	networkPresenceMemo   networkPresenceCache
	playbackPins          atomic.Pointer[func(core.RatingKey) bool]
	pinVisibility         atomic.Pointer[pinVisibility]
	// pinLoad lets one reader reload pinVisibility; readers that missed
	// together take its result instead of each reading resolver_pins.
	pinLoad               sync.Mutex
	pinGen                atomic.Uint64
	catalogueSourceLoader func(context.Context, []string) error
	// animeTitleIDs maps an anime database id pasted into search to its
	// title. Nil without the anime id mapping.
	animeTitleIDs         atomic.Pointer[func(db string, id int64) (core.IDs, core.MediaType, bool)]
	consoleEvidencePolicy atomic.Pointer[func() string]
	consoleGatePolicies   atomic.Pointer[func() (string, string)]
	consoleGateFilter     atomic.Pointer[func() core.Filter]
	seasonParts           atomic.Pointer[SeasonParts]
	otherTitles           *otherTitles
	seasonPartsMu         sync.Mutex
	seasonPartsWanted     map[int64]time.Time // from when each TMDB ID is asked for; guarded by seasonPartsMu
	// consoleGateGen counts hidden-set publications. Only release-gate
	// filters read the current sets directly, so it keys their caches
	// instead of invalidating the whole catalogue.
	consoleGateGen atomic.Uint64
	ownerPolicy    atomic.Pointer[func(context.Context, *core.Title) bool]
	releaseGate    atomic.Pointer[func(context.Context, core.Title) bool]
	listSummaryMu  sync.Mutex
	listSummaries  map[core.RatingKey]listSummary
	remoteSearches remoteSearchCache // search_remote_cache.go
	posters        posterResolver    // posters.go

	episodeGroupMappingLoader atomic.Pointer[metadataGroupMappingLoader]

	startupContext           context.Context
	metadataSources          *core.MetadataSources
	episodeOrderDefault      atomic.Pointer[orderDefaultLoader]
	metadataSourceDefault    atomic.Pointer[metadataDefaultLoader]
	episodeOrderBatchDefault atomic.Pointer[orderBatchDefaultLoader]
	hasEpisodeLayouts        atomic.Bool
	sourceIdentityRekey      atomic.Pointer[sourceIdentityRekey]
	episodeGroupLoader       atomic.Pointer[metadataGroupLoader]
	orderFlights             flight.Group[orderFetchKey, struct{}]
	crosswalkFlights         flight.Group[orderFetchKey, releaseCrosswalk]
	metadataMu               sync.RWMutex
	metadataProviders        map[string]*metadataRegistration
	metadataFlights          flight.Group[string, *core.Title]
	viewerRules              viewerRuleCache
	ownerIncludes            ownerIncludeCache
	visibility               *libraryfilter.Filter // every rule: browsing and discovery
	searchVis                *libraryfilter.Filter // rules scoped everywhere: explicit search
	pgSearchReady            atomic.Bool
	// Release staging of the library tallies (tally_pending.go).
	tallyPendingLiveDone  atomic.Bool
	tallyPendingReadyDone atomic.Bool
	tallyUnairedLiveDone  atomic.Bool
	tallyUnairedReadyDone atomic.Bool
	tallyPendingHealth    atomic.Pointer[func(string)]
	tallyPendingProblem   atomic.Pointer[string]
	db                    *sql.DB
	metadataReadDB        *sql.DB
	catalogueReadDB       *sql.DB
	remote                atomic.Pointer[tmdbRef]
	configUpdateMu        sync.Mutex // serializes transitions without blocking config readers
	cfgMu                 sync.RWMutex
	cfg                   config.Catalog
	libPolicies           LibraryPolicies
	cfgVersion            *configVersion
	log                   *slog.Logger
	clock                 atomic.Value // func() time.Time

	staleAfter time.Duration
	listTTL    time.Duration
	// resumeSchedule: Run waits out the interval since the recorded last
	// sync (WithResumeSchedule).
	resumeSchedule bool
	clientBusy     func() bool   // somebody waits for a page; nil: nobody ever
	crowdTTL       time.Duration // co-engagement lists (crowd.go)

	genreMu sync.Mutex
	genres  map[string]map[int]string // mediaType -> id -> name

	// refreshMiss remembers a failed metadata read so one library list does
	// not repeat it for every row. A later read retries after refreshMissTTL.
	refreshMissMu sync.Mutex
	refreshMiss   map[string]refreshFailure

	// hydrating holds the TMDB refreshes running behind reads (hydrate.go).
	hydrationHold hydrationHold // no refresh starts before the server listens (hydration_hold.go)
	searchAwaited atomic.Bool   // a search was answered without the file

	hydrateMu          sync.Mutex
	hydrating          map[string]*hydration
	hydrationChanged   chan struct{}                // hydrateMu; wakes viewers queued for admission
	seasonRepairAfter  map[int64]time.Time          // hydrateMu; cooldown for season-summary repair
	seasonLoaded       map[int64]refreshFailure     // hydrateMu; short discovery cooldown
	emptyReload        map[int64]time.Time          // hydrateMu; opened series TMDB had no seasons for
	seasonPlaces       int                          // hydrateMu; jobs of seasonLoading that run, not wait
	seasonLoading      map[int64]*hydration         // hydrateMu; orchestration never holds a provider slot
	orderedSeasonLoads map[orderFetchKey]*hydration // hydrateMu; alternate-order discovery
	coldSeasonLoads    map[int64]*hydration         // hydrateMu; a shared explicit fill per show

	trendFlights flight.Group[string, trendSnapshot]
	trendRankMu  sync.Mutex
	trendRank    trendRankMap
	listMu       sync.Mutex
	listCache    map[string]listEntry
	similarCache map[core.RatingKey]listEntry

	syncing              atomic.Bool
	backgroundMu         sync.Mutex
	background           lifecycle.Activity
	closed               bool // backgroundMu
	publicationLifecycle context.Context
	stopPublications     context.CancelFunc
	retier               retierWorker
	syncContend          atomic.Int32 // consecutive sync attempts ended by write contention (sync.go)
	detailWrites         detailWrites // batched detail writes (detail_writer.go)
	ftsFold              bool         // bulk writes fold new rows into the title FTS (fts_fold.go)
	personFold           bool         // and new credits into person names (fts_fold.go)
	xtreamBatch          bool         // PostgreSQL trigger supports publishing reserved IDs in bulk
	progress             SyncProgress
	progressMu           sync.RWMutex

	yearMu         sync.RWMutex
	yearRunning    atomic.Bool
	demandFn       atomic.Pointer[tmdbDemandSource]
	yearState      MovieYearProgress
	yearGap        time.Duration
	yearAhead      chan core.RatingKey
	yearInflight   sync.Map
	yearInflightN  atomic.Int32
	yearPauseUntil atomic.Int64
	// kickMovieYears coalesces on-screen keys for one reader goroutine.
	yearKickMu   sync.Mutex
	yearKickKeys []any
	yearKickBusy bool
	syncYears    [2]int // 0,0 = 1800..now+2 (the /discover walk's date range)

	// exports is TMDB's daily ID export source (sync_export.go); nil syncs
	// from /discover alone.
	exports ExportSource
	fill    fillState // per-ID fill backlog (sync_fill.go)
	tail    tailState // the long-tail search index (tail_index.go)

	// High-speed in-memory read caches, invalidated atomically on writes.
	writeGen catalogueWriteGeneration
	// abortedWrites counts catalogue transactions PostgreSQL aborted and
	// retryCatalogWrite ran again (a deadlock, a serialization failure or
	// a raced insert).
	abortedWrites atomic.Int64
	slowTitle     sync.Once // noteSlowTitle
	// writeRuns are the catalogue write runs in flight; a write that was
	// aborted waits for the ones it overlapped before it runs again.
	writeRuns        catalogWriteRuns
	summaryPace      summaryPace
	showTurns        showTurns
	evidenceGen      atomic.Uint64
	plannerStatsWake chan struct{}
	// tallyFoldRuns counts the tally fold's write passes, and
	// tallyFoldPassed, when a test sets it, runs after every pass of the
	// fold loop.
	tallyFoldRuns       atomic.Int64
	tallyFoldPassed     func()
	plannerStatsRows    atomic.Uint64
	sortTitleDemand     chan struct{}
	sortTitleDemandOnce sync.Once
	// frozenMinute drops the wall-clock minute from cache keys
	// (FreezeCacheMinute).
	frozenMinute   atomic.Bool
	cacheMu        sync.RWMutex
	browseEvidence *lru.Cache[string, *browseEvidenceScope]
	titleCache     map[core.RatingKey]cachedStoredTitle
	titleSeq       uint64 // monotonic insertion counter under cacheMu
	// exportCache holds the latest export pages' titles for the viewer
	// that read them (queryListRows), so the page's image signer, which
	// reads the same titles right after, does not read them again; and the
	// rows an image grant read (ArtworkRows), for the image reads after it.
	exportCache      map[exportCacheKey]cachedExportTitle
	countCache       map[string]cachedCount
	countReads       flight.Group[browseCountRead, int]
	bulkCountReads   flight.Group[browseCountRead, int]
	facetReads       flight.Group[browseCountRead, []core.FacetValue]
	browseCache      *lru.Cache[string, cachedBrowse]
	titleUnionCounts *lru.Cache[titleUnionCountKey, int]
	titleUnionReads  flight.Group[titleUnionCountKey, int]
	itemTotals       itemtotal.Kept
	titleUnionRanks  *lru.Cache[titleUnionWindowKey, []titleUnionRow]
	titleUnionGates  *lru.Cache[titleUnionCountKey, titleUnionGate]
	browseBoundary   browseBoundaryMemo
	showEpisodes     *lru.Cache[core.RatingKey, *showEpisodes]
	sashSeasons      *sashSeasonCache
	lateCounts       lateCounts
	// showVersionsAbsent is when the database was last found without versions.
	showVersionsAbsent time.Time
	browseShuffles     map[string]browseShuffle
	episodeWalks       *lru.Cache[episodeWalkKey, episodeWalkCursor] // guarded by cacheMu
	titlePageWalks     *lru.Cache[titlePageScope, []titlePageCursor] // guarded by cacheMu
	grandCache         map[core.RatingKey]cachedBrowse
	facetCache         map[string]cachedFacet
	statsCache         cachedStats

	personMu       sync.Mutex
	personHydrated map[int64]time.Time
	// listMirrored is when each related list's summaries were last saved
	// (mirror_lists.go), guarded by personMu.
	listMirrored map[string]time.Time

	saferRating SaferRatingSQL
	// continueTables rewrites a query that reads the Continue Watching
	// projection for the database as it is now (WithContinueTables).
	continueTables ContinueTables

	// searchIx is the in-memory title search index (search_titles.go).
	searchIx searchIndexState

	// schemaWorkMu serializes background rank/index work with SQLite tier
	// copy/swap. Request reads and writes never take this mutex.
	schemaWorkMu sync.Mutex

	// tier is the one-off library-tier migration (tier_migrate.go).
	tier tierMigrationState
	// rankReady is set once the popularity rank (rank.go) has been built.
	rankReady atomic.Bool
	// titleIndexesMissing holds the indexes an upgrade has still to build,
	// nil once all are in (title_indexes.go).
	titleIndexesMissing atomic.Pointer[map[string]bool]
	// titleIndexesOld holds the retired indexes that are still there meanwhile.
	titleIndexesOld atomic.Pointer[map[string]bool]
	onStatusChange  func(progressOnly bool)
	onSyncEvent     func(SyncEvent)
	onTitlesAdded   func([]core.Title)
	onMetadataError func(MetadataErrorEvent)
	titleText       titleTextState // title_text.go
}

// SyncEvent describes a catalogue sync lifecycle transition.
type SyncEvent struct {
	AttemptID  string
	Phase      string // "started", "completed", "failed"
	Trigger    string // "scheduled", "manual", "startup"
	Added      int
	Updated    int
	Removed    int
	DurationMS int64
	Error      string
}

// MetadataErrorEvent describes a failed upstream metadata fetch for a title.
type MetadataErrorEvent struct {
	Provider  string
	TitleKey  core.RatingKey
	MediaType core.MediaType
	Error     string
}

// WithOnSyncEvent registers an optional non-blocking observer for sync lifecycle events.
func WithOnSyncEvent(fn func(SyncEvent)) Option {
	return func(c *Catalog) { c.onSyncEvent = fn }
}

// WithOnTitlesAdded registers an optional non-blocking observer invoked when
// newly added browsable titles are stored.
func WithOnTitlesAdded(fn func([]core.Title)) Option {
	return func(c *Catalog) { c.onTitlesAdded = fn }
}

// WithOnMetadataError registers an optional non-blocking observer invoked when
// a metadata fetch fails with an upstream error.
func WithOnMetadataError(fn func(MetadataErrorEvent)) Option {
	return func(c *Catalog) { c.onMetadataError = fn }
}

// SaferRatingSQL is the optional Plex overlay predicate for viewer limits.
type SaferRatingSQL interface {
	HideExceeding(keyColumn string, maxRank int) (string, []any)
	// ExceedingKeys selects the keys from first on that HideExceeding can hide.
	ExceedingKeys(first string, maxRank int) (string, []any)
}

func WithSaferRatingSQL(f SaferRatingSQL) Option {
	return func(c *Catalog) { c.saferRating = f }
}

type cachedStoredTitle struct {
	st     storedTitle
	gen    uint64
	minute int64
	seq    uint64
}

type cachedCount struct {
	total   int
	gen     uint64
	minute  int64
	counted time.Time // when the count ran; zero for a synchronous count
}

type cachedBrowse struct {
	completeEpisodes bool // grandCache only: all eligible seasons have been loaded
	page             core.Page
	gen              uint64
	minute           int64
	// at is when a key-order page cursor was stored; zero for pages.
	at time.Time
	// partial lists a ranking page's partial titles (rankProjection).
	partial []core.RatingKey
}

type cachedFacet struct {
	vals          []core.FacetValue
	gen           uint64
	minute        int64
	counted       time.Time
	labelRevision labelledFacetRevision
}

// cachedStats is the last Stats read, served only when the database cannot
// answer.
type cachedStats struct {
	stats       Stats
	yearPending int
	ready       bool
}

type listEntry struct {
	items   []core.Title
	expires time.Time
}

// Option customises a Catalog.
type Option func(*Catalog)

// ContinueTables returns query, which reads the Continue Watching
// projection, as it should run on db now. The projection belongs to the
// state package (state.ContinueTables), which the catalogue does not import.
type ContinueTables func(ctx context.Context, db *sql.DB, query string) (string, error)

// WithContinueTables gives the catalogue the projection's reader rewrite.
// Without it a query reads the projection tables as they are.
func WithContinueTables(f ContinueTables) Option {
	return func(c *Catalog) { c.continueTables = f }
}

// WithMetadataReader gives stored metadata reads their own connection pool.
func WithMetadataReader(db *sql.DB) Option {
	return func(c *Catalog) { c.metadataReadDB = db }
}

// WithCatalogueReader reserves connections for live browse while background
// model and catalogue workers read through the ordinary pools.
func WithCatalogueReader(db *sql.DB) Option {
	return func(c *Catalog) { c.catalogueReadDB = db }
}

func (c *Catalog) metadataReader(ctx context.Context) *sql.DB {
	if reader := c.sqliteCatalogueReader(ctx); reader != c.db {
		return reader
	}
	if _, bounded := ctx.Deadline(); c.metadataReadDB != nil && bounded && noReadWait(ctx) {
		return c.metadataReadDB
	}
	return store.CatalogueReader(ctx, c.db)
}

// sqliteCatalogueReader keeps reads that normally use the primary pool in
// the same SQLite pool as title hydration during interactive requests.
func (c *Catalog) sqliteCatalogueReader(ctx context.Context) *sql.DB {
	if c.catalogueReadDB != nil && store.CatalogueRead(ctx) {
		return c.catalogueReadDB
	}
	return c.db
}

// LibraryPolicies holds the canonical Movies (id=1) and TV Shows (id=2)
// visibility rules and defaults.
type LibraryPolicies struct {
	MovieRules   []core.LibraryExclusion
	MovieDefault string
	ShowRules    []core.LibraryExclusion
	ShowDefault  string
}

// WithLibraryPolicies installs initial canonical library visibility policies.
func WithLibraryPolicies(p LibraryPolicies) Option {
	return func(c *Catalog) { c.libPolicies = cloneLibraryPolicies(p) }
}

// LibraryPolicies returns a deep copy of the active canonical library policies.
func (c *Catalog) LibraryPolicies() LibraryPolicies {
	if c == nil {
		return LibraryPolicies{}
	}
	c.cfgMu.RLock()
	defer c.cfgMu.RUnlock()
	return cloneLibraryPolicies(c.libPolicies)
}

// SetLibraryPolicies compiles and installs new canonical library policies.
func (c *Catalog) SetLibraryPolicies(ctx context.Context, p LibraryPolicies) error {
	p = cloneLibraryPolicies(p)
	f, err := c.compileLibraryPolicies(ctx, p)
	if err != nil {
		return err
	}
	search := f.ForSearch()
	c.configUpdateMu.Lock()
	defer c.configUpdateMu.Unlock()
	c.cfgMu.Lock()
	c.libPolicies = p
	c.visibility = f
	c.searchVis = search
	c.cfgVersion = &configVersion{}
	c.writeGen.Add(1)
	c.cfgMu.Unlock()
	if err := c.recompileViewerRules(ctx, p); err != nil {
		c.log.Error("catalog: recompile viewer rules", "err", err)
	}
	c.listMu.Lock()
	c.listCache = map[string]listEntry{}
	c.similarCache = nil
	c.listMu.Unlock()
	return nil
}

// WithStartupContext carries cancellation and upgrade progress into constructor backfills.
func WithStartupContext(ctx context.Context) Option {
	return func(c *Catalog) { c.startupContext = ctx }
}

// WithLocalMediaNode scopes playable local resolutions to this cluster node.
func WithLocalMediaNode(nodeID string) Option {
	return func(c *Catalog) { c.localMediaNodeID = nodeID }
}

func WithNow(fn func() time.Time) Option {
	return func(c *Catalog) { c.setNow(fn) }
}

// SetNow replaces the clock used for release checks and the minute snapshot.
// The swap is atomic so a background browse can keep reading it.
func (c *Catalog) SetNow(now func() time.Time) {
	if c == nil {
		return
	}
	c.setNow(now)
}

func (c *Catalog) setNow(fn func() time.Time) {
	if fn == nil {
		fn = time.Now
	}
	c.clock.Store(fn)
}

func (c *Catalog) now() time.Time {
	fn, _ := c.clock.Load().(func() time.Time)
	if fn == nil {
		return time.Now()
	}
	return fn()
}

// WithResumeSchedule makes Run continue the refresh schedule recorded in
// the database instead of syncing as soon as it starts: the first sync
// waits until RefreshInterval has passed since the recorded last sync
// (by any node). A cluster uses it because Run restarts on every leader
// handoff; with no recorded sync Run still syncs at once.
func WithResumeSchedule() Option { return func(c *Catalog) { c.resumeSchedule = true } }

// WithOnStatusChange registers a callback invoked when catalogue sync,
// migration, year-correction or title-tally status changes. progressOnly is
// true for incremental batch progress while a job is already running.
func WithOnStatusChange(fn func(progressOnly bool)) Option {
	return func(c *Catalog) { c.onStatusChange = fn }
}

func (c *Catalog) notifyStatus(progressOnly bool) {
	if c != nil && c.onStatusChange != nil {
		c.onStatusChange(progressOnly)
	}
}

// New creates a catalogue. client may be nil (mirror-only / offline mode).
func New(db *sql.DB, client TMDB, cfg config.Catalog, log *slog.Logger, opts ...Option) (*Catalog, error) {
	if db == nil {
		return nil, errNilDB
	}
	if log == nil {
		log = slog.Default()
	}
	cfg = cloneCatalogConfig(cfg)
	stale := cfg.RefreshInterval.D()
	if stale <= 0 {
		stale = 24 * time.Hour
	}
	c := &Catalog{db: db, cfg: cfg, cfgVersion: &configVersion{}, log: log, plannerStatsWake: make(chan struct{}, 1), sortTitleDemand: make(chan struct{}),
		writeGen:   catalogueWriteGeneration{folds: make(chan struct{}, 1)},
		staleAfter: stale, listTTL: 15 * time.Minute, yearGap: 100 * time.Millisecond, yearAhead: make(chan core.RatingKey, 256),
		genres: map[string]map[int]string{}, listCache: map[string]listEntry{},
		titleCache: map[core.RatingKey]cachedStoredTitle{}, countCache: map[string]cachedCount{},
		browseCache: newBrowseCache(), showEpisodes: newShowEpisodesCache(), otherTitles: newOtherTitles(), grandCache: map[core.RatingKey]cachedBrowse{}, facetCache: map[string]cachedFacet{},
		sashSeasons:    newSashSeasonCache(),
		episodeWalks:   lru.New(lru.Options[episodeWalkKey, episodeWalkCursor]{MaxEntries: 512}),
		titlePageWalks: lru.New(lru.Options[titlePageScope, []titlePageCursor]{MaxEntries: 64}),
		personHydrated: map[int64]time.Time{}, listMirrored: map[string]time.Time{}}
	c.setNow(time.Now)
	c.SetTMDB(client)
	c.metadataSources = core.NewMetadataSources(NewTMDBSource(c))
	var hasLayouts bool
	if err := db.QueryRowContext(context.Background(), `SELECT EXISTS(SELECT 1 FROM catalog_episode_order) OR EXISTS(SELECT 1 FROM catalog_order_manifest)`).Scan(&hasLayouts); err != nil {
		return nil, err
	}
	c.hasEpisodeLayouts.Store(hasLayouts)
	for _, fn := range opts {
		fn(c)
	}
	ctx := c.startupContext
	if ctx == nil {
		ctx = context.Background()
	}
	visibility := c.compileStoredLibraryPolicies(ctx, c.libPolicies)
	c.visibility = visibility
	c.searchVis = visibility.ForSearch()
	if err := c.reloadViewerRules(ctx); err != nil {
		return nil, err
	}
	if err := errors.Join(c.reloadOwnerIncludes(ctx), c.reloadMarks(ctx)); err != nil {
		return nil, err
	}
	if err := c.rankRatings(ctx); err != nil {
		return nil, err
	}
	ownerCollectionLabels, err := sharefilter.OwnerCollectionsAvailable(ctx, db)
	if err != nil {
		return nil, err
	}
	c.ownerCollectionLabels = ownerCollectionLabels
	c.titleIndexesMissing.Store(&map[string]bool{})
	if err := c.LoadTitleIndexes(ctx); err != nil {
		return nil, err
	}
	c.loadRankReady(ctx)
	c.ftsFold = ftsFoldAvailable(ctx, db)
	c.personFold = personFoldAvailable(ctx, db)
	if store.DialectOf(db) == store.Postgres {
		_ = db.QueryRowContext(ctx, `SELECT to_regprocedure('catalog_allocate_xtream_items(bigint[])') IS NOT NULL`).Scan(&c.xtreamBatch)
	}
	if store.DialectOf(db) == store.Postgres {
		ready := true
		for _, index := range postgresSearchIndexes {
			valid, err := store.PostgresIndexValid(ctx, db, index.name)
			ready = ready && err == nil && valid
		}
		c.pgSearchReady.Store(ready)
	}
	c.startupContext = nil
	c.startedAt = c.now().Unix()
	return c, nil
}

var errNilDB = &simpleError{"catalog: nil *sql.DB"}

type simpleError struct{ s string }

func (e *simpleError) Error() string { return e.s }

// UpdateConfig swaps the catalogue config (wire to config.Store.Subscribe).
func (c *Catalog) UpdateConfig(cfg config.Catalog) {
	cfg = cloneCatalogConfig(cfg)
	c.configUpdateMu.Lock()
	defer c.configUpdateMu.Unlock()
	c.cfgMu.Lock()
	switchChanged := c.cfg.IncludeAdult != cfg.IncludeAdult
	unchanged := reflect.DeepEqual(c.cfg, cfg)
	c.cfg = cfg
	if !unchanged {
		c.cfgVersion = &configVersion{}
		c.writeGen.Add(1)
	}
	c.cfgMu.Unlock()
	if unchanged {
		return
	}
	if switchChanged {
		c.refreshMarks()
	}
	c.clearTitleLists()
}
func (c *Catalog) clearTitleLists() {
	c.remoteSearches.reset()
	c.listSummaryMu.Lock()
	c.listSummaries = nil
	c.listSummaryMu.Unlock()
	c.listMu.Lock()
	c.listCache = map[string]listEntry{}
	c.similarCache = nil
	c.listMu.Unlock()
}

func (c *Catalog) config() config.Catalog {
	c.cfgMu.RLock()
	defer c.cfgMu.RUnlock()
	return c.cfg
}

// MeetsThreshold reports whether a title qualifies for the browsable set under
// cfg: popularity >= MinPopularity OR votes >= MinVotes, and released. A
// saved 0/0 (Off) means the Off floor (config.Catalog.Bars).
func MeetsThreshold(cfg config.Catalog, t core.Title, now time.Time) bool {
	if t.Type != core.TypeMovie && t.Type != core.TypeShow {
		return false
	}
	if !t.IsReleased(now) && !(cfg.ShowUpcomingMovies && t.Type == core.TypeMovie && !t.Released.IsZero()) {
		// A title with no date is treated as unreleased.
		return false
	}
	return meetsBars(cfg, t)
}

// omitsVideo reports a video release: findable by search, but a film of the
// library only once the owner adds it.
func (c *Catalog) omitsVideo(t core.Title) bool {
	return t.VideoRelease && !includeVideoReleases && !c.isOwnerIncluded(t.Key)
}

func (c *Catalog) meetsThreshold(t core.Title) bool {
	if c.omitsVideo(t) {
		return false
	}
	if MeetsThreshold(c.config(), t, c.now()) {
		return true
	}
	return (t.Type == core.TypeMovie || t.Type == core.TypeShow) && !t.Adult && t.IsReleased(c.now()) && c.isOwnerIncluded(t.Key)
}

// SetTMDB replaces the remote metadata client. Nil answers from the local catalogue only.
func (c *Catalog) SetTMDB(client TMDB) {
	if c != nil {
		c.remote.Store(&tmdbRef{client: client})
		c.remoteSearches.reset()
	}
}

// TMDBConfigured reports whether the registered source can make live requests.
func (c *Catalog) TMDBConfigured() bool {
	if c == nil || c.metadataSources == nil {
		return false
	}
	source := c.metadataSources.Get(core.MetadataTMDB)
	return source != nil && source.Configured()
}

func (c *Catalog) tmdb() TMDB {
	if c == nil {
		return nil
	}
	ref := c.remote.Load()
	if ref == nil {
		return nil
	}
	return ref.client
}

// WriteGeneration changes when local or shared catalogue writes invalidate reads.
func (c *Catalog) WriteGeneration() uint64 {
	if c == nil {
		return 0
	}
	return c.ContentGeneration() + c.evidenceGen.Load()
}

// ContentGeneration tracks catalogue writes independently of release checks.
func (c *Catalog) ContentGeneration() uint64 {
	if c == nil {
		return 0
	}
	return c.writeGen.Load()
}

// FinishStartup completes the sort title repair when explicitly requested.
func (c *Catalog) FinishStartup(ctx context.Context) { c.ensureSortTitlesFolded(ctx) }
