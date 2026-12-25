package experience

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"log/slog"
	"math"
	"math/rand/v2"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/paging"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reading"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/state"
)

// Library is a host-configured, protocol-neutral library.
type Library struct {
	ID   int
	Name string
	Type core.MediaType
	// Virtual is true only when the host asserts this library has no physical
	// locations. False means the host did not assert virtual origin.
	Virtual bool
}

// LibraryPageExclusions is what an indexed library page can push into SQL.
type LibraryPageExclusions struct {
	Keys                           []core.RatingKey
	ExcludeGenres, ExcludeKeywords []string
	Movie, Television              core.Filter
	Availability                   core.Filter
	AvailabilityInSQL              bool
	RecordingCopiesInSQL           bool
	Err                            error
}

// ServiceDeps contains trusted host dependencies, never provided by a frontend.
type ServiceDeps struct {
	StoredRootSearchPage func(context.Context, string, []core.MediaType, []core.Filter, core.SearchPageOrder, int, int, []core.StoredPluginSearchRank, []core.Title, core.SearchLeadingResults, func(context.Context, []core.Title) ([]core.Title, error)) (core.CanonicalSearchPage, bool, error)
	StoredSearchReady    func(context.Context) (bool, error) // false while an upgrade fills the stored index
	ResolveTitleAliases  func(context.Context, []core.RatingKey) (map[core.RatingKey]core.RatingKey, error)
	ResolveTitleAlias    func(context.Context, core.RatingKey) (core.RatingKey, error)
	CollectionLayout     CollectionLayoutDesigner
	WatchOrderEdge       func(context.Context, core.RatingKey) (core.RatingKey, bool, error)
	WatchOrderAvailable  func(context.Context, core.RatingKey) (bool, bool)
	// ActivityScopeTitles reads bounded history candidates before library admission.
	ActivityScopeTitles func(context.Context, []core.RatingKey) (map[core.RatingKey]core.Title, error)
	// ContinueCandidates returns the bounded TV continuation selection for the viewer.
	ContinueCandidates func(context.Context, *core.User) ([]ContinueCandidate, error)
	// LibraryPresentation and BuiltinNative are supplied by the surface wiring.
	LibraryPresentation func(core.Presentations, core.MediaType) (core.MediaType, string, bool)
	BuiltinNative       func(core.MediaType) string

	// BeginPeopleRead supplies fresh, fenced policy facts for the optional People API.
	BeginPeopleRead  func(context.Context, *core.User) (PeopleRead, error)
	FavoriteKeysPage func(context.Context, *core.User, int, int) ([]core.RatingKey, bool, error)
	WatchlistPage    func(context.Context, *core.User, int, int, string) (frontend.PersonalListPage, error)
	// WatchlistCount counts WatchlistPage's titles by kind, or the unwatched
	// ones. The titles it returns are allowed but not counted, and may be watched.
	WatchlistCount        func(context.Context, *core.User, bool) (map[core.MediaType]int, []core.Title, error)
	NotInterestedKeysPage func(context.Context, *core.User, int, int) ([]core.RatingKey, bool, error)
	NotInterestedEntry    func(context.Context, *core.User, core.RatingKey) (frontend.NotInterestedEntry, error)
	NotInterestedSource   func(context.Context, *core.User) ([]frontend.NotInterestedEntry, error)
	ByExternalID          func(context.Context, string, string) (*core.Title, error)
	ResolveEpisode        func(context.Context, core.RatingKey, int, int) (core.RatingKey, error)
	// KeysByProviderID resolves one external provider id ("tmdb", "imdb",
	// "tvdb", case-insensitive) to candidate rating keys via indexed lookup,
	// never scanning the catalogue.
	KeysByProviderID func(context.Context, string, string, []core.MediaType) ([]core.RatingKey, error)
	Active           func(context.Context, int64) (*core.User, error)
	Libraries        []Library
	// LiveLibraries, when set, is read on each surface call so configured
	// names stay current. IDs and media types stay stable. Nil uses Libraries.
	LiveLibraries     func() []Library
	PluginLibraries   PluginLibraries
	PluginProbedMedia func(ctx context.Context, v *core.User, title core.Title) (core.MediaInfo, bool)
	Visibility        Visibility
	ArrChildren       func(context.Context, core.Title, bool, []string) ([]core.Title, error)
	OwnedEpisodesPage func(context.Context, map[string][]core.RatingKey) (map[core.RatingKey][]core.Title, error)
	StepAside         *StepAside
	Get               func(context.Context, *core.User, core.RatingKey) (*core.Title, error)
	// CachedGet applies catalogue visibility without a network refresh.
	CachedGet func(context.Context, core.RatingKey) (*core.Title, error)
	// CachedGetMany reads current cached rows in bounded batches without refresh.
	CachedGetMany func(context.Context, []core.RatingKey) (map[core.RatingKey]core.Title, error)
	// LocalMovieTitles reads stored movies admitted by a Local folders library.
	// LocalMovieLibraryList lets playback supply a fresh or retained declaration set.
	LocalMovieLibraryList       func(context.Context) ([]core.Library, error)
	LocalMovieTitles            func(context.Context, *core.User, core.Filter, []core.RatingKey) (map[core.RatingKey]core.Title, error)
	LocalMovieSearchMemberships func(context.Context, string, []string, int) (map[string]map[core.RatingKey]float64, error)
	// ArtworkGet and ArtworkGetMany are CachedGet and CachedGetMany for
	// image grants: they also admit search and list hits held in memory
	// without a row, so those hits keep their poster. Nil uses the cached
	// readers.
	ArtworkGet     func(context.Context, core.RatingKey) (*core.Title, error)
	ArtworkGetMany func(context.Context, []core.RatingKey) (map[core.RatingKey]core.Title, error)
	// ArtworkRows is ArtworkGetMany for a request that lists no credited
	// people's portraits (frontend.WithArtworkRows): movies and shows as
	// their rows with the facts given, not read in full. Optional.
	ArtworkRows func(context.Context, []core.RatingKey, core.TitleFacts) (map[core.RatingKey]core.Title, error)
	// VisibilityRows reads current policy facts plus requested facets without credits.
	VisibilityRows         func(context.Context, []core.RatingKey, core.TitleFacts) (map[core.RatingKey]core.Title, error)
	PlaylistVisibilityRows func(context.Context, []core.RatingKey, core.TitleFacts) (map[core.RatingKey]core.Title, error)
	// ParentTitles reads distinct parents for browse authorization from stored facts.
	ParentTitles func(context.Context, []core.RatingKey) (map[core.RatingKey]core.Title, error)
	// CachedVirtualSeason resolves a viewer's already-computed episode layout.
	CachedVirtualSeason func(context.Context, *core.User, core.RatingKey) (*core.Title, error)
	Children            func(context.Context, *core.User, core.RatingKey) ([]core.Title, error)
	Grandchildren       func(context.Context, *core.User, core.RatingKey) ([]core.Title, error)
	// SeasonEpisodes pages one catalogue season. ok is false when this viewer
	// uses a custom episode group and the caller must use Grandchildren.
	SeasonEpisodes   func(context.Context, *core.User, core.RatingKey, int, int, int) (core.Page, bool, error)
	Browse           func(context.Context, core.BrowseQuery) (core.Page, error)
	BrowseGeneration func() uint64
	BrowseTitleUnion func(context.Context, core.BrowseQuery, []core.Filter, ...core.TitleBrowseRank) (core.Page, error)
	HasBrowsable     func(context.Context, core.Filter) (bool, error)
	// PageExclusions are viewer-specific SQL exclusions for an indexed library
	// page: hidden titles, blocked genres, blocked keywords, the policy
	// content-rating cap, and parsed plex.tv share filters. Nil keeps the
	// catalogue scan, which still applies filters the SQL page cannot see.
	PageExclusions func(context.Context, *core.User, core.MediaType) LibraryPageExclusions
	// ViewerRules is the revision of a viewer's own catalogue rules and
	// whether the rules that apply to them (their own or the household's)
	// judge titles on their facts. Optional.
	ViewerRules             func(*core.User) (revision int64, judged bool)
	FlatPluginBrowseRules   func(*core.User) (*libraryfilter.Filter, time.Time, time.Time, bool)
	PluginBrowsePolicyEpoch func(context.Context, *core.User, core.LibraryID) (string, error)
	PluginBrowseExpiry      func(context.Context, core.Library) (time.Time, error)
	// MatchTitleKeys intersects a materialized row with indexed filters.
	MatchTitleKeys func(context.Context, core.Filter) (map[core.RatingKey]bool, error)
	// FacetFilter counts a facet's values over the browsable titles matching
	// a filter in SQL. With PageExclusions, library facet lists use it
	// instead of walking the library. Optional.
	FacetFilter func(context.Context, core.Filter, string) ([]core.FacetValue, error)
	// FacetPage is one page of a facet's values, in byte order, over the
	// browsable titles matching a filter, and how many values there are; ok
	// is false when the catalogue cannot page that facet or filter, and
	// FacetFilter counts it whole. Optional.
	FacetPage func(ctx context.Context, f core.Filter, facet string, offset, limit int) (vals []core.FacetValue, total int, ok bool, err error)
	// StudioByFacetID and PersonByFacetID invert core.FacetID by index: the
	// stored studio, or the credited person's TMDB id, a facet identifier
	// names. ok is false when no title carries it. Optional.
	StudioByFacetID func(context.Context, string) (string, bool, error)
	HasNamedFacet   func(context.Context, string, string) (bool, error)
	PersonByFacetID func(context.Context, string) (int64, bool, error)
	// CountBrowsable is the indexed library size. The view list uses it instead
	CountLibraryBrowse func(context.Context, core.Filter) (int, error)
	// of browsing titles.
	CountBrowsable func(context.Context, core.MediaType) (int, error)
	// CreditItems enumerates cached credit-title keys without browsing or hydration.
	CreditItems        func(context.Context, core.RatingKey, int) ([]core.RatingKey, error)
	LibraryPeopleIndex func(context.Context, core.Filter, []string, int) ([]core.LibraryPersonCredit, error)
	// PeopleIndex lists credited people with a name word starting with every
	// term, most credited first. PersonCredits lists a person's most popular
	// credited titles of the given types. With both, people searches use the
	// name index instead of walking every credited title. Optional.
	PeopleIndex   func(context.Context, []string, int) ([]PersonCandidate, error)
	PersonCredits func(context.Context, int64, []core.MediaType, int) ([]core.RatingKey, error)
	// PersonCreditsMany is PersonCredits for a page of people, with each
	// person's credit rows (name, role, portrait) on those titles. With it
	// (and PeopleRead.VisibleTitles) a people search reads a page of people
	// in a few statements. Optional.
	PersonCreditsMany func(context.Context, []int64, []core.MediaType, int) (map[int64][]core.PersonCredit, error)
	// PersonCreditForms lists the forms (name, portrait) a person's credits
	// take, and PersonFormKeys pages, by key, the titles crediting them in
	// some of those forms. With both (and PeopleRead.PortraitTitles) a person
	// page reads its credited titles in the order its choice prefers them
	// and stops at the first the viewer may see. Optional.
	// RankingDetails reads in full the titles a ranking window
	// (core.WithRankingCandidates) returned partial. With it, Similar ranks
	// its related shelves on the facts their ranking reads and reads only
	// its page in full. Optional.
	RankingDetails    func(context.Context, []core.Title) ([]core.Title, error)
	PersonMetadata    func(context.Context, int64, bool) core.PersonMetadata
	LibraryMembers    func(context.Context, core.LibraryID, []core.RatingKey) (map[core.RatingKey]bool, int64, bool, error)
	PersonCreditForms func(context.Context, int64, []core.MediaType) ([]core.PersonCreditForm, error)
	PersonFormKeys    func(context.Context, int64, []core.MediaType, []core.PersonCreditForm, core.RatingKey, int) ([]core.RatingKey, error)
	// These readers belong to the current people policy proof.
	peopleParentTitles          parentTitleReader
	peopleVisibleTitles         func(context.Context, []core.RatingKey) (map[core.RatingKey]core.Title, error)
	peoplePortraitTitles        func(context.Context, []PersonCreditRef) (map[core.RatingKey]core.Title, error)
	peopleRecheckPortraitTitles func(context.Context, []PersonCreditRef) (map[core.RatingKey]core.Title, error)
	AiredEpisodes               func(context.Context, core.RatingKey, int, int) (core.Page, error)
	// AiredEpisodesMany is AiredEpisodes(show, 0, limit) for several shows in
	// a few statements. Optional; without it each show is read alone.
	AiredEpisodesMany func(context.Context, []core.RatingKey, int) (map[core.RatingKey]core.Page, error)
	// AiredEpisodeTallies counts each show's aired episodes and the viewer's
	// plays of them by season (catalog.AiredEpisodeTallies). With it and
	// EpisodesSettledBefore, unplayed badges are counted, not listed.
	// Optional.
	AiredEpisodeTallies func(ctx context.Context, userID int64, shows []core.RatingKey, settled time.Time, judge []core.RatingKey) (map[core.RatingKey]core.AiredEpisodeTally, error)
	// EpisodesSettledBefore is the release time at or before which
	// Visibility.FilterAvailable keeps every episode; zero when it keeps
	// them all. Required with a FilterAvailable for counted badges.
	EpisodesSettledBefore func(context.Context) time.Time
	// StoredEpisodes answers a recursive episode listing from the stored
	// episodes in key order. Optional; without it the listing walks the
	// library.
	StoredEpisodes StoredEpisodeDeps
	// PlayedEpisodes answers a recursive, episodes-only played listing
	// (Filters=IsPlayed, SortBy=DatePlayed) from the viewer's watch rows.
	// Optional; without it the listing walks the library.
	PlayedEpisodes PlayedEpisodeDeps
	// FavoriteEpisodes answers a recursive, episodes-only favorite listing
	// (Filters=IsFavorite, IncludeItemTypes=Episode) from the viewer's favorite
	// rows, in episode key order. Optional; without it the listing reads the
	// favorite keys in process.
	FavoriteEpisodes FavoriteEpisodeDeps
	AddedTimes       func(context.Context, []core.RatingKey) (map[core.RatingKey]time.Time, error)
	// RecentAir is the indexed date-added window. Nil keeps the catalogue scan.
	RecentAir           func(context.Context, core.MediaType, int, int) ([]core.Title, bool, error)
	LatestGroupedBrowse func(context.Context, core.Filter, int) ([]core.Title, error)
	// CountUnplayedAired counts aired episodes with no play. Nil keeps the episode list.
	CountUnplayedAired func(context.Context, int64, []core.RatingKey, string) (map[core.RatingKey]int, error)
	SimilarSource      func(context.Context, core.RatingKey, int) ([]core.Title, error)
	// Related is the same detail recommender Plex uses. Jellyfin and Emby
	// Similar flatten its policy-filtered rows.
	Related               core.Recommender
	FilterRecommendations func(context.Context, *core.User, []core.Title) ([]core.Title, error)
	Collections           core.Collections
	// Franchises answers page-first TMDB franchise listing, set-based
	// visibility counts, metadata and fallback artwork from the indexed
	// catalog_franchises summary table. Optional; tests with fake
	// core.Collections leave it nil.
	Franchises               FranchiseStore
	CollectionMemberCounts   func(context.Context, core.Filter, []int64) (map[int64]int, error)
	CollectionMemberPresence func(context.Context, core.Filter, []int64) (map[int64]int, error)
	Playlists                core.Playlists
	StoredPlaylistPage       func(context.Context, int64, core.RatingKey, []core.Filter, int, int) (core.Page, bool, error)
	GatedEpisodes            func(context.Context, []core.Title) []core.Title
	// Scheduled lists metadata-only future episodes for one season. Nil means
	// the host has not opted in. Callers must not resolve a release from it.
	Scheduled               func(context.Context, core.RatingKey) ([]core.Title, error)
	ScheduledSeasonBatch    func(context.Context, core.RatingKey, []core.RatingKey) (map[core.RatingKey][]core.Title, bool, error)
	UpcomingEpisodesEnabled func() bool
	// Grouped reports shows whose episode order is not the canonical season
	// tree. Future episodes stay off those shows.
	Grouped func(context.Context, *core.User, []core.RatingKey) (map[core.RatingKey]bool, error)
	State   core.State
	// HistoryPlays lists a viewer's completed plugin plays in [from, to),
	// oldest first (listening recaps). Optional.
	HistoryPlays func(ctx context.Context, userID int64, from, to time.Time, limit int) ([]core.HistoryPlay, error)
	// Per-viewer duplicate preferences (optional): a preferred release per
	// recording and the releases the viewer hid in its favour.
	RecordingPreferences   func(ctx context.Context, userID int64, library core.LibraryID, recordings []string) (map[string]core.RatingKey, error)
	SetRecordingPreference func(ctx context.Context, userID int64, library core.LibraryID, recording string, preferred core.RatingKey, hide []core.RatingKey) error
	HiddenRecordingCopies  func(ctx context.Context, userID int64) ([]core.RatingKey, error)
	Search                 Search
	Rows                   *RowsService
	DeliveredRows          func(*core.User, []core.NeutralImpression)
	Layout                 core.NeutralHomeLayoutSource
	RowOffered             func(frontend.Row) bool
	Protocol               core.Protocol
	// Favorites manages the stable, per-viewer Favorites playlist mapping.
	Favorites  func(context.Context, *core.User, core.RatingKey, bool) (bool, error)
	IsFavorite func(context.Context, *core.User, core.RatingKey) (bool, error)
	// AdmittedTitleFlags reads membership after Item has authorized the title.
	AdmittedTitleFlags func(context.Context, int64, core.RatingKey) (favorite, notInterested bool, err error)
	IsFavoriteMany     func(context.Context, *core.User, []core.RatingKey) (map[core.RatingKey]bool, error)
	// FavoriteTitleKeys lists up to n of a viewer's favorite titles and
	// whether that is all of them, so a favorites filter seeks those titles
	// instead of walking the library. Optional.
	FavoriteTitleKeys func(context.Context, *core.User, int) ([]core.RatingKey, bool, error)
	// FavoritesElsewhere reports that a viewer's favourites are not the
	// stored set (Jellyfin and Emby "My heart is my watchlist"), so user data
	// reads them through IsFavoriteMany instead of the batched stored read.
	// Optional.
	FavoritesElsewhere func(context.Context, *core.User) bool
	// FavoritePage reads one page of a viewer's liked titles of one role:
	// keys in order, when each was liked, the next cursor and the total.
	// Optional; without it FavoriteTitles is unavailable.
	FavoritePage func(ctx context.Context, viewer *core.User, role, cursor string, limit int) (keys []core.RatingKey, likedAt []time.Time, next string, total int, err error)
	// CountWatched counts the titles matching a filter that a viewer has
	// played, from their watch rows. Optional; without it a played filter's
	// total is counted over the whole type.
	CountWatched func(context.Context, core.Filter, int64) (int, error)
	// WatchedTitles reports which keys a viewer has fully watched, matching
	// Browse's watched predicate for shows and seasons. Optional.
	WatchedTitles           func(context.Context, int64, []core.RatingKey) (map[core.RatingKey]bool, error)
	IsNotInterestedMany     func(context.Context, *core.User, []core.RatingKey) (map[core.RatingKey]bool, error)
	IsWatchlistedMany       func(context.Context, int64, []core.RatingKey) (map[core.RatingKey]bool, error)
	FavoriteMembership      func(context.Context, *core.User, core.RatingKey) (frontend.Membership, error)
	IsNotInterested         func(context.Context, *core.User, core.RatingKey) (bool, error)
	SetNotInterestedSource  func(context.Context, *core.User, core.RatingKey, bool) error
	IsWatchlisted           func(context.Context, *core.User, core.RatingKey) (bool, error)
	WatchlistMembership     func(context.Context, *core.User, core.RatingKey) (frontend.Membership, error)
	SetWatchlistSource      func(context.Context, *core.User, core.RatingKey, bool) error
	RemoveContinue          func(context.Context, *core.User, core.RatingKey) error
	CanFavoriteEntity       func(context.Context, *core.User, frontend.FavoriteRef) bool
	SetEntityFavoriteSource func(context.Context, *core.User, frontend.FavoriteRef, bool) error
	EntityFavoritesSource   func(context.Context, *core.User, []frontend.FavoriteRef) (map[frontend.FavoriteRef]bool, error)

	// Enrich must use cached or estimated data; it must never resolve releases.
	Enrich func(context.Context, *core.User, frontend.ItemRequest, *core.Title) (frontend.ItemDetail, error)

	Catalog             core.Catalog
	Recommender         core.Recommender
	VibeSearch          frontend.VibeSearcher
	SearchSources       frontend.SearchSources
	FavoriteShowsFor    func(context.Context, *core.User, []core.RatingKey) (map[core.RatingKey]bool, error)
	FilterAvailable     func(context.Context, []core.Title) []core.Title
	JudgedOnFacts       func(context.Context) func(core.Title) bool
	PrioritizeAvailable func(context.Context, []core.Title) []core.Title
	EpisodeOrder        frontend.EpisodeOrder
	Discovery           *frontend.DiscoveryFeatures
	Dashboard           frontend.Dashboard
	Resources           frontend.ResourceStatistics
	LibraryGUIDs        frontend.LibraryGUIDs
	LibraryGUIDsFunc    func() frontend.LibraryGUIDs
	LibraryMetadata     frontend.LibraryMetadata
	LibraryMetadataFunc func() frontend.LibraryMetadata
	Markers             frontend.MarkerRanges
	LibraryTitles       func() (movies, shows string)
	HomeRevision        func(context.Context, *core.User) (frontend.HomeRevision, error)
	LocalPersonal       LocalPersonal
	NoProviderWait      func(context.Context) context.Context
	Now                 func() time.Time
	Log                 *slog.Logger
}

type Service struct {
	peopleSnapshot bool
	searchTurns    *core.SearchTurnTable
	d              ServiceDeps
	cursors        *episodeCursors
	pluginCursors  *pluginCursorCache
	pluginCounts   *pluginCountCache
	searchGate     *descriptiveGate
	imports        *importJobs
}

func (s *Service) ensureSearchGate() *descriptiveGate {
	if s.searchGate != nil {
		return s.searchGate
	}
	if s.d.Search.gate != nil {
		return s.d.Search.gate
	}
	return fallbackDescriptiveGate
}

// pageUserData reads watch progress, favorites, not-interested and watchlist
// membership for one page in a single query.
type pageUserData interface {
	PageUserData(context.Context, int64, []core.RatingKey) (map[core.RatingKey]core.WatchStatus, error)
}

func NewService(d ServiceDeps) (*Service, error) {
	if d.Active == nil || d.Get == nil || d.Children == nil || d.State == nil || d.Rows == nil || d.Protocol == "" || d.Visibility.GetTitle == nil || d.Visibility.SectionFor == nil || d.Search.Catalog == nil {
		return nil, errors.New("experience: incomplete service dependencies")
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	d.Dashboard, d.Resources = Statistics(d.Dashboard, d.Resources, d.Now)
	d.Libraries = append([]Library(nil), d.Libraries...)
	d.Search.Visibility = d.Visibility
	gate := d.Search.gate
	if gate == nil {
		gate = newDescriptiveGate()
		d.Search.gate = gate
	}
	return &Service{searchTurns: &core.SearchTurnTable{}, d: d, cursors: &episodeCursors{}, pluginCursors: newPluginCursorCache(), pluginCounts: &pluginCountCache{}, searchGate: gate}, nil
}

func (s *Service) libraries() []Library {
	if s.d.LiveLibraries != nil {
		return s.d.LiveLibraries()
	}
	return s.d.Libraries
}
func (s *Service) viewer(ctx context.Context, v *core.User) (*core.User, error) {
	if v == nil || v.ID <= 0 {
		return nil, core.ErrNotFound
	}
	if s.peopleSnapshot {
		return s.d.Active(ctx, v.ID)
	}
	if memo := frontend.RequestMemoFrom(ctx); memo != nil {
		memo.Mu.Lock()
		if memo.Viewer != nil && memo.Viewer.ID == v.ID {
			active := memo.Viewer
			memo.Mu.Unlock()
			return active, nil
		}
		memo.Mu.Unlock()
	}
	// A surface without a request memo still resolves the viewer once per
	// read request, not once per listed item.
	if s.d.Active == nil {
		return nil, core.ErrNotFound
	}
	active, err := reqmemo.Do(ctx, "experience:active:"+strconv.FormatInt(v.ID, 10), func() (*core.User, error) {
		return s.d.Active(ctx, v.ID)
	})
	if err != nil && !errors.Is(err, core.ErrUnauthorized) && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if err != nil || active == nil || active.ID != v.ID {
		return nil, core.ErrNotFound
	}
	if memo := frontend.RequestMemoFrom(ctx); memo != nil {
		memo.Mu.Lock()
		if memo.Viewer == nil || memo.Viewer.ID != active.ID {
			memo.Visible = nil
			memo.Aired = nil
		}
		memo.Viewer = active
		memo.Mu.Unlock()
	}
	return active, nil
}
func (s *Service) visible(ctx context.Context, v *core.User, title *core.Title) bool {
	ok, _ := s.visibleResult(ctx, v, title)
	return ok
}

func (s *Service) visibleResult(ctx context.Context, v *core.User, title *core.Title) (bool, error) {
	if title == nil || s.d.Visibility.SectionFor == nil {
		return false, nil
	}
	_, scoped := core.LibraryVisibilityScope(ctx)
	if memo := frontend.RequestMemoFrom(ctx); memo != nil && !scoped {
		memo.Mu.Lock()
		if seen, ok := memo.Visible[title.Key]; ok {
			memo.Mu.Unlock()
			return seen, nil
		}
		memo.Mu.Unlock()
	}
	seen, err := s.readSectionOrFilterAllowed(ctx, v, title, s.d.Visibility.SectionFor)
	if err == nil && seen {
		seen, err = withoutSectionCheck(s.d.Visibility).VisibleResult(ctx, v, title)
	}
	if err != nil {
		return false, err
	}
	if memo := frontend.RequestMemoFrom(ctx); memo != nil && !scoped {
		memo.Mu.Lock()
		if memo.Visible == nil {
			memo.Visible = map[core.RatingKey]bool{}
		}
		memo.Visible[title.Key] = seen
		memo.Mu.Unlock()
	}
	return seen, nil
}

// visibleCandidates keeps search and related-page authorization in one batch.
func (s *Service) visibleCandidates(ctx context.Context, v *core.User, titles []core.Title) ([]core.Title, error) {
	if len(titles) == 0 {
		return titles, nil
	}
	memo := frontend.RequestMemoFrom(ctx)
	readParents := s.d.CachedGetMany
	if core.SearchCandidatesFrom(ctx) != nil && s.d.VisibilityRows != nil {
		readParents = func(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
			return s.d.VisibilityRows(ctx, keys, s.d.Visibility.TitleFacts(v))
		}
	}
	if _, scoped := core.LibraryVisibilityScope(ctx); memo == nil || scoped {
		return s.allowTitlesWithParents(s.preparePageVisibility(ctx, v, titles), v, titles, readParents)
	}
	decisions := make(map[core.RatingKey]bool, len(titles))
	var unknown []core.Title
	memo.Mu.Lock()
	for _, title := range titles {
		if allowed, known := memo.Visible[title.Key]; known {
			decisions[title.Key] = allowed
		} else {
			unknown = append(unknown, title)
			decisions[title.Key] = false
		}
	}
	memo.Mu.Unlock()
	if len(unknown) > 0 {
		allowed, err := s.allowTitlesWithParents(s.preparePageVisibility(ctx, v, unknown), v, unknown, readParents)
		if err != nil {
			return nil, err
		}
		for _, title := range allowed {
			decisions[title.Key] = true
		}
		memo.Mu.Lock()
		if memo.Visible == nil {
			memo.Visible = make(map[core.RatingKey]bool, len(unknown))
		}
		for _, title := range unknown {
			memo.Visible[title.Key] = decisions[title.Key]
		}
		memo.Mu.Unlock()
	}
	out := make([]core.Title, 0, len(titles))
	for _, title := range titles {
		if decisions[title.Key] {
			out = append(out, title)
		}
	}
	return out, nil
}

func (s *Service) playable(ctx context.Context, v *core.User, key core.RatingKey) (*core.Title, error) {
	if key.IsPluginKey() {
		piv, err := s.pluginItem(core.WithNoContainerExpand(ctx), v, key)
		if err != nil {
			return nil, err
		}
		return &piv.Title, nil
	}
	if s.IsLocalPersonalKey(key) {
		item, err := s.localPersonalItem(ctx, v, key)
		if err != nil {
			return nil, err
		}
		if !item.Playable {
			return nil, core.ErrNotFound
		}
		return &item.Title, nil
	}
	if title, err := s.localMovieTitle(ctx, v, key); title != nil || err != nil {
		return title, err
	}
	t, err := s.d.Get(ctx, v, key)
	if err != nil {
		return nil, err
	}
	if t == nil || t.Key != key || s.d.Visibility.SectionFor == nil {
		return nil, core.ErrNotFound
	}
	allowed, err := s.readSectionOrFilterAllowed(ctx, v, t, s.d.Visibility.SectionFor)
	if err != nil {
		return nil, err
	}
	if !allowed {
		return nil, core.ErrNotFound
	}
	allowed, err = withoutSectionCheck(s.d.Visibility).PlayableResult(ctx, v, t)
	if err != nil {
		return nil, err
	}
	if !allowed {
		return nil, core.ErrNotFound
	}
	return t, nil
}
func (s *Service) item(ctx context.Context, v *core.User, key core.RatingKey) (*core.Title, error) {
	if key.IsPluginKey() {
		piv, err := s.pluginItem(core.WithNoContainerExpand(ctx), v, key)
		if err != nil {
			return nil, err
		}
		return &piv.Title, nil
	}
	if s.IsLocalPersonalKey(key) {
		item, err := s.localPersonalItem(ctx, v, key)
		if err != nil {
			return nil, err
		}
		return &item.Title, nil
	}
	if title, err := s.localMovieTitle(ctx, v, key); title != nil || err != nil {
		return title, err
	}
	t, err := s.d.Get(ctx, v, key)
	if err != nil {
		return nil, err
	}
	if t == nil || t.Key != key {
		return nil, core.ErrNotFound
	}
	visibility := withoutSectionCheck(s.d.Visibility)
	allowed, err := s.visibleResult(ctx, v, t)
	if err != nil {
		return nil, err
	}
	if allowed {
		return t, nil
	}
	// Direct detail requests often carry only the title key. A downloaded
	// title remains openable from an allowed Arr library when the general
	// discovery gate would have hidden it.
	if s.d.StepAside != nil && len(s.d.StepAside.FilterAvailable(core.WithCatalogViewer(ctx, v), []core.Title{*t})) == 0 {
		return nil, core.ErrNotFound
	}
	if s.d.PluginLibraries != nil {
		allowed, err := visibility.PlayableResult(ctx, v, t)
		if err != nil {
			return nil, err
		}
		if allowed {
			libs, err := s.readFilterLibraries(ctx, v)
			if err != nil {
				return nil, err
			}
			var readErr error
			for _, lib := range libs {
				if lib.ArrBacked() || lib.FolderOnly() {
					member, err := s.d.PluginLibraries.MemberOf(ctx, lib, key)
					if err != nil && !errors.Is(err, core.ErrNotFound) {
						readErr = err
					}
					if err == nil && member {
						return t, nil
					}
				}
			}
			if readErr != nil {
				return nil, readErr
			}
		}
	}
	return nil, core.ErrNotFound
}
func (s *Service) Views(ctx context.Context, viewer *core.Viewer) ([]frontend.View, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return nil, err
	}
	if s.d.PluginLibraries != nil {
		return s.storedViews(ctx, v)
	}
	libs := s.libraries()
	out := make([]frontend.View, 0, len(libs))
	for _, lib := range libs {
		if SectionAllowed(v, lib.ID) {
			out = append(out, frontend.View{ID: strconv.Itoa(lib.ID), LibraryID: core.LibraryID(lib.ID), Name: lib.Name, Type: lib.Type, Virtual: lib.Virtual})
		}
	}
	return out, nil
}

// LibraryCount is the indexed size of one library. It does not browse or
// hydrate titles. A viewer who cannot open the library gets zero.
func (s *Service) LibraryCount(ctx context.Context, viewer *core.Viewer, viewID string) (int, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	if s == nil {
		return 0, errors.New("experience: library count unavailable")
	}
	if s.d.PluginLibraries != nil {
		v, err := s.viewer(ctx, viewer)
		if err != nil {
			return 0, err
		}
		id, err := strconv.Atoi(viewID)
		if err != nil {
			return 0, core.ErrNotFound
		}
		lib, err := s.d.PluginLibraries.Library(ctx, core.LibraryID(id))
		if err != nil {
			return 0, core.ErrNotFound
		}
		mt, _, ok := s.publishedLibrary(ctx, lib)
		if !ok {
			return 0, core.ErrNotFound
		}
		if !v.AllowsLibrary(lib.ID) {
			return 0, nil
		}
		switch lib.Source {
		case core.LibraryPlugin:
			return s.d.PluginLibraries.Count(ctx, lib)
		case core.LibraryBuiltin, core.LibraryCatalog, core.LibraryCollection:
			page, err := s.LibraryItems(ctx, v, core.Device{}, viewID, frontend.ItemQuery{Limit: 1})
			if err != nil {
				return 0, err
			}
			return page.Total, nil
		default:
			if s.d.CountBrowsable == nil {
				return 0, errors.New("experience: library count unavailable")
			}
			return s.d.CountBrowsable(ctx, mt)
		}
	}
	if s.d.CountBrowsable == nil {
		return 0, errors.New("experience: library count unavailable")
	}
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return 0, err
	}
	var library Library
	var found bool
	for _, lib := range s.libraries() {
		if strconv.Itoa(lib.ID) == viewID {
			library, found = lib, true
			break
		}
	}
	if !found {
		return 0, core.ErrNotFound
	}
	if !SectionAllowed(v, library.ID) {
		return 0, nil
	}
	return s.d.CountBrowsable(ctx, library.Type)
}

// LibraryItems scans catalogue pages and filters before applying the requested page.
func (s *Service) LibraryItems(ctx context.Context, viewer *core.Viewer, device core.Device, viewID string, q frontend.ItemQuery) (core.Page, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	if q.StartAt != 0 && q.AdjacentTo != 0 {
		return core.Page{}, errors.New("experience: incompatible item anchors")
	}
	// Judged on the request alone: a library's own scope (an anime genre
	// rule) must not narrow its plain recursive listings.
	facetListing := facetListingRequest(q)
	if indexedStudioReleaseQuery(q) {
		ctx = core.WithNoContainerExpand(core.WithPublishedAvailability(s.NoProviderWait(ctx)))
		q.SuppressExpand = true
	}
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return core.Page{}, err
	}
	// A request whose IncludeItemTypes names only kinds no accessible library
	// can present can never match: answer empty without listing #405's
	// Person/Music* favorites asks used to scan the whole TV library.
	if !s.requestedTypesServable(ctx, v, q) {
		return core.Page{Items: []core.Title{}, Total: 0, TotalExact: true}, nil
	}
	if term := strings.TrimSpace(q.Filter.Query); term != "" &&
		(viewID != "" && (s.d.Protocol == "plex" || s.d.Protocol == "stremio" || s.d.Protocol == "dlna")) {
		indexed, err := s.storedSearch(ctx)
		if err != nil {
			return core.Page{}, err
		}
		if indexed {
			q.Filter.Query, q.SearchView = "", viewID
			page, err := s.Search(ctx, v, device, term, q)
			if err == nil && s.d.Protocol == "dlna" && page.Pending {
				return core.Page{}, core.ErrLibraryPageUnavailable
			}
			return page.Page, err
		}
	}
	if q.FilterByProviderIDs {
		if q.SeekOnly {
			return core.Page{}, core.ErrLibraryPageUnavailable
		}
		return s.providerIDLibraryItems(ctx, v, viewID, q)
	}
	if viewID == "" {
		ctx = withCrossLibraryBrowse(ctx)
		if q.MediaBrowserTypes && s.d.StoredEpisodes.HiddenSpecials != nil && indexedEpisodeQuery(q) {
			// Explicit episode requests at the server root address the
			// episode catalogue. A parent still controls tree traversal.
			q.Recursive = true
		}
		if q.Sort == "" {
			q.Sort = core.SortPopularity
			q.Desc = true
		}
		if q.AdjacentTo == 0 && q.StartAt == 0 && q.Limit > 0 {
			if page, handled, err := s.rootTitlePage(ctx, v, q); handled || err != nil {
				return page, err
			}
			if !q.SeekOnly || q.MediaBrowserTypes && indexedEpisodeQuery(q) {
				return s.rootWindow(ctx, v, device, q)
			}
		}
		if q.SeekOnly {
			return core.Page{}, core.ErrLibraryPageUnavailable
		}
		all := make([]core.Title, 0)
		inner := q
		inner.Offset = 0
		inner.Limit = 0
		inner.AdjacentTo = 0
		inner.StartAt = 0
		inner.Sort = ""
		inner.Desc = false
		if s.d.PluginLibraries != nil {
			views, e := s.storedViews(ctx, v)
			if e != nil {
				return core.Page{}, e
			}
			for _, view := range s.globalSearchViews(ctx, views, q.Filter.Query) {
				page, e := s.LibraryItems(ctx, v, device, view.ID, inner)
				if e != nil {
					return core.Page{}, e
				}
				all = append(all, page.Items...)
			}
		} else {
			for _, lib := range s.libraries() {
				if !SectionAllowed(v, lib.ID) {
					continue
				}
				page, e := s.LibraryItems(ctx, v, device, strconv.Itoa(lib.ID), inner)
				if e != nil {
					return core.Page{}, e
				}
				all = append(all, page.Items...)
			}
		}
		all = uniqueBrowseTitles(all)
		if err = s.sortTitles(ctx, all, q); err != nil {
			return core.Page{}, err
		}
		if q.AdjacentTo != 0 {
			return adjacentTitles(all, q)
		}
		if q.StartAt != 0 {
			return startingTitles(all, q)
		}
		total := len(all)
		start := min(max(q.Offset, 0), total)
		end := total
		if q.Limit > 0 {
			end = start + min(q.Limit, total-start)
		}
		return core.Page{Items: all[start:end], Total: total}, nil
	}
	id, err := strconv.Atoi(viewID)
	if err != nil {
		return core.Page{}, core.ErrNotFound
	}
	collectionQuery := q
	var library *Library
	var stored *core.Library
	if s.d.PluginLibraries != nil {
		lib, mt, err := s.browseLibraryScope(ctx, v, viewID)
		if err != nil {
			return core.Page{}, err
		}
		stored = &lib
		if lib.IsPluginBacked() {
			if q.MediaBrowserTypes && s.d.PluginBrowseExpiry != nil && !isCrossLibraryBrowse(ctx) {
				responseexpiry.ReportScope(ctx)
			}
			if q.CatalogueOnly && (q.IndexedOnly || q.CandidateScanLimit > 0) {
				return core.Page{Items: []core.Title{}, TotalExact: true}, nil
			}
			if q.IndexedOnly && q.Filter.Group != nil {
				return core.Page{}, core.ErrNotAvailable
			}
			// A catalogue (TMDB) person is credited on no plugin item: plugin
			// people carry their own ids. Answer empty instead of the whole
			// library, which put every audiobook on an actor's page and merged
			// a plugin movie library into their filmography.
			if wantsCataloguePerson(q.Filter) {
				return core.Page{Items: []core.Title{}, Total: 0, TotalExact: true}, nil
			}
			if !isCrossLibraryBrowse(ctx) && strings.TrimSpace(q.Filter.Query) == "" && q.Filter.Person == 0 &&
				q.Offset == 0 && q.After == 0 && q.StartAt == 0 && q.AdjacentTo == 0 &&
				!q.CountOnly && !q.SeekOnly && !q.SuppressExpand && (q.Favorite == nil || !*q.Favorite) {
				s.queueOwnerLibraryOpen(ctx, v, lib)
			}
			pq := s.sanitizePluginLibraryQuery(ctx, lib, q)
			if q.MediaBrowserTypes && (lib.Source == core.LibraryCollection || indexedStudioReleaseQuery(q) || titleFilterDropped(q.Filter, pq.Filter)) {
				pq = s.rootPluginLibraryQuery(ctx, lib, q)
			}
			// Plugin titles keep no resume list of their own (see Resume) and
			// carry no owner tags: nothing matches, not everything.
			if strings.TrimSpace(q.Filter.Query) == "" && (q.Resumable || len(q.Filter.Tags)+len(q.Filter.TagNames) > 0) {
				return core.Page{Items: []core.Title{}, Total: 0, TotalExact: true}, nil
			}
			// A studio or genre page asks every library for its facet. A
			// plugin that cannot apply it answers empty, not its whole
			// catalogue: every music artist was listed under Netflix.
			if facetListing && pq.PluginTitleFilter == nil && facetFilterDropped(q.Filter, pq.Filter) {
				return core.Page{Items: []core.Title{}, Total: 0, TotalExact: true}, nil
			}
			return s.pluginLibraryItems(ctx, v, lib, pq)
		}
		if lib.Source == core.LibraryCollection && lib.CollectionID <= 0 {
			return core.Page{Items: []core.Title{}, Total: 0, TotalExact: true}, nil
		}
		if s.d.Browse == nil {
			return core.Page{}, core.ErrNotFound
		}
		q.Filter = s.libraryBrowseFilter(ctx, v, lib, q.Filter)
		if lib.ArrBacked() || lib.FolderOnly() {
			ctx = core.WithLibraryVisibilityScope(ctx, q.Filter)
		}
		library = &Library{ID: int(lib.ID), Name: lib.Name, Type: mt, Virtual: true}
	} else {
		libs := s.libraries()
		for i := range libs {
			if libs[i].ID == id {
				library = &libs[i]
				break
			}
		}
		if library == nil || !SectionAllowed(v, id) || s.d.Browse == nil {
			return core.Page{}, core.ErrNotFound
		}
	}
	if q.CollectionKey != 0 {
		ctx = core.WithPublishedCollectionReads(core.WithPublishedAvailability(ctx))
		if q.SeekOnly {
			return core.Page{}, core.ErrLibraryPageUnavailable
		}
		if len(collectionQuery.Types) == 0 && library.Type != "" {
			collectionQuery.Types = []core.MediaType{library.Type}
		}
		var scope core.Filter
		if stored != nil {
			scope = s.libraryBrowseFilter(ctx, v, *stored, core.Filter{})
		}
		if _, page, handled, err := s.indexedCollectionSort(ctx, v, q.CollectionKey, collectionQuery, scope); handled {
			return page, err
		}
		return s.libraryCollectionItems(ctx, v, library, stored, q)
	}
	if stored != nil {
		if page, handled, err := s.localPersonalLibraryItems(ctx, v, device, viewID, *stored, q); handled || err != nil {
			return page, err
		}
	}
	// A plugin person (core.PluginPersonID) is credited only on plugin
	// items; no catalogue title carries the id. Answer empty instead of
	// expanding every series to test each episode's cast, which ran a
	// root Episode (or untyped) PersonIds query into the catalogue deadline.
	// Plugin-backed libraries, collections included, returned above.
	if wantsPluginPerson(q.Filter) {
		if q.StartAt != 0 || q.AdjacentTo != 0 {
			return core.Page{}, core.ErrNotFound
		}
		return core.Page{Items: []core.Title{}, Total: 0, TotalExact: true}, nil
	}
	if typ, ok := facetListingTypes(library.Type, facetListing); ok {
		q.Types = typ
	}
	// The viewer may have a plugin that serves this kind, but the
	// catalogue libraries cannot match a plugin-only IncludeItemTypes.
	if len(q.Types) == 0 && len(q.UnservedTypes) > 0 &&
		!slices.ContainsFunc(q.UnservedTypes, func(kind string) bool {
			switch strings.ToLower(kind) {
			case string(core.TypeMovie), string(core.TypeShow), string(core.TypeSeason), string(core.TypeEpisode):
				return true
			}
			return false
		}) {
		if q.StartAt != 0 || q.AdjacentTo != 0 {
			return core.Page{}, core.ErrNotFound
		}
		return core.Page{Items: []core.Title{}, Total: 0, TotalExact: true}, nil
	}
	// A nonrecursive catalogue library lists its root type. Explicit
	// child-only queries can only match inside a series or a recursive view.
	if !q.Recursive && library.Type != "" && len(q.Types) > 0 && !containsMediaType(q.Types, library.Type) {
		if q.StartAt != 0 || q.AdjacentTo != 0 {
			return core.Page{}, core.ErrNotFound
		}
		return core.Page{Items: []core.Title{}, TotalExact: true}, nil
	}
	// Recursive show browsing can produce the show, its seasons, and its episodes.
	// Skip the library when the requested types cannot appear in that tree.
	if q.Recursive && library.Type == core.TypeShow && len(q.Types) > 0 {
		possible := false
		for _, typ := range q.Types {
			if typ == core.TypeShow || typ == core.TypeSeason || typ == core.TypeEpisode {
				possible = true
				break
			}
		}
		if !possible {
			if q.StartAt != 0 || q.AdjacentTo != 0 {
				return core.Page{}, core.ErrNotFound
			}
			return core.Page{Items: []core.Title{}, Total: 0, TotalExact: true}, nil
		}
	}
	if q.SeekOnly {
		if indexedEpisodeQuery(q) && (library.Type == core.TypeShow || library.Type == "") {
			// The stored episode query already owns its order, page boundary
			// and exact total. It can also open a cold ordinal directly.
			ctx := core.WithPublishedAvailability(s.NoProviderWait(ctx))
			if page, ok, err := s.indexedRecursivePage(ctx, v, library, q); ok || err != nil {
				return page, err
			}
		}
		page, ok, err := s.indexedLibraryPage(ctx, v, library, q)
		if ok || err != nil {
			return page, err
		}
		return core.Page{}, core.ErrLibraryPageUnavailable
	}
	wantShowChildren := q.Recursive && (len(q.Types) == 0 || containsMediaType(q.Types, core.TypeSeason))
	wantShowEpisodes := q.Recursive && (len(q.Types) == 0 || containsMediaType(q.Types, core.TypeEpisode))
	var permitted []core.Title
	totalMatched := 0
	bounded := !q.Recursive && q.AdjacentTo == 0 && q.StartAt == 0 && q.Limit > 0
	expand := q.Recursive && (library.Type == core.TypeShow || library.Type == "")
	// A plain library probe (the view list asks for one title) can use the
	// catalogue total when this viewer has no extra visibility filter. The
	// browse total already excludes adult and hidden titles.
	plainTotal := bounded && !expand && q.Watched == nil && q.Favorite == nil && len(q.Types) == 0 && q.Season == nil && plainItemFilter(q.Filter) && v.MaxContentRating == "" && (v.IsOwner || len(v.AllowedLibraries) == 0) && s.d.Visibility.FilterAvailable == nil && s.d.Visibility.Policy == nil
	// Recursive episode queries keep at most one bounded batch of visible,
	// statically matching candidates in addition to the existing results.
	var recursiveBatch []core.Title
	flushRecursive := func() error {
		if len(recursiveBatch) == 0 {
			return nil
		}
		chunk := recursiveBatch
		var watched map[core.RatingKey]bool
		if q.Watched != nil {
			var e error
			watched, e = s.titlesWatched(ctx, v, chunk)
			if e != nil {
				return e
			}
		}
		var resumed map[core.RatingKey]core.WatchStatus
		if q.Resumable {
			var e error
			resumed, e = s.browseWatchStates(ctx, v, chunk)
			if e != nil {
				return e
			}
		}
		// Compact the owned batch in place. Writes only target earlier slots,
		// and no title pointers escape the batch.
		eligible := chunk[:0]
		for _, title := range chunk {
			if q.Watched != nil && watched[title.Key] != *q.Watched {
				continue
			}
			if q.Resumable && resumed[title.Key].ViewOffset <= 0 {
				continue
			}
			eligible = append(eligible, title)
		}
		var favorites map[core.RatingKey]bool
		if q.Favorite != nil && s.d.IsFavoriteMany != nil && len(eligible) > 0 {
			keys := make([]core.RatingKey, len(eligible))
			for i := range eligible {
				keys[i] = eligible[i].Key
			}
			var e error
			favorites, e = s.d.IsFavoriteMany(ctx, v, keys)
			if e != nil {
				return e
			}
		}
		for _, title := range eligible {
			if q.Favorite != nil {
				var yes bool
				if s.d.IsFavoriteMany != nil {
					yes = favorites[title.Key]
				} else {
					if s.d.IsFavorite == nil {
						return errors.New("experience: favorites unavailable")
					}
					var e error
					yes, e = s.d.IsFavorite(ctx, v, title.Key)
					if e != nil {
						return e
					}
				}
				if yes != *q.Favorite {
					continue
				}
			}
			permitted = append(permitted, title)
		}
		clear(recursiveBatch)
		recursiveBatch = recursiveBatch[:0]
		return nil
	}
	if indexedEpisodeQuery(q) && s.d.StoredEpisodes.HiddenSpecials != nil {
		ctx = core.WithPublishedAvailability(s.NoProviderWait(ctx))
		if page, ok, err := s.indexedRecursivePage(ctx, v, library, q); ok || err != nil {
			return page, err
		}
	}
	if page, ok, err := s.favoriteEpisodePage(ctx, v, library, 0, q); err != nil {
		return core.Page{}, err
	} else if ok {
		return page, nil
	}
	if page, ok, err := s.favoriteRecursivePage(ctx, v, library, nil, q); err != nil {
		return core.Page{}, err
	} else if ok {
		return page, nil
	}
	if page, ok, err := s.storedEpisodePage(ctx, v, library, q); err != nil {
		return core.Page{}, err
	} else if ok {
		return page, nil
	}
	if page, ok, err := s.playedEpisodePage(ctx, v, library, 0, q); err != nil {
		return core.Page{}, err
	} else if ok {
		return page, nil
	}
	if page, ok, err := s.indexedRecursivePage(ctx, v, library, q); err != nil {
		return core.Page{}, err
	} else if ok {
		return page, nil
	}
	if page, ok, err := s.indexedLibraryPage(ctx, v, library, q); err != nil {
		return core.Page{}, err
	} else if ok {
		return page, nil
	} else if q.IndexedOnly {
		if !q.Recursive && len(q.Types) != 0 && library.Type != "" && !containsMediaType(q.Types, library.Type) {
			return core.Page{Items: []core.Title{}, TotalExact: true}, nil
		}
		return core.Page{}, core.ErrNotAvailable
	} else if stored != nil && stored.Source == core.LibraryCollection && !expand && !indexedBrowseQuery(library, q) {
		// A sort or request shape SQL cannot page uses the bounded
		// in-process walk; an indexed page already returned above.
		return s.collectionLibraryScan(ctx, v, library, q, stored.CollectionID)
	}
	if expand && wantShowEpisodes && s.d.Grandchildren == nil {
		return core.Page{}, errors.New("experience: recursive library unavailable")
	}
	if expand && wantShowChildren && s.d.Children == nil {
		return core.Page{}, errors.New("experience: recursive library unavailable")
	}
	scanLimit := 0
	if bounded && q.NoTotal {
		scanLimit = q.CandidateScanLimit
	}
	for offset := 0; ; {
		filter := q.Filter
		if expand {
			filter = scopedShowFilter(q.Filter, nil)
		}
		filter.Type = library.Type
		if v.MaxContentRating != "" && (filter.MaxContentRating == "" || int(contentrating.EnforceLevelOf(v.MaxContentRating)) < int(contentrating.EnforceLevelOf(filter.MaxContentRating))) {
			filter.MaxContentRating = v.MaxContentRating
		}
		bq := core.BrowseQuery{Filter: filter, Sort: q.Sort, Desc: q.Desc, Offset: offset, Limit: 500,
			NoTotal: q.NoTotal || core.BoundedItemTotals(ctx)}
		if scanLimit > 0 {
			bq.Limit = min(bq.Limit, scanLimit-offset)
			bq.NoTotal = true
		}
		if q.Sort.IsLastViewed() {
			bq.Sort = core.SortTitle
			bq.SortLastViewed = true
			bq.SortViewerID = v.ID
		}
		page, err := s.d.Browse(ctx, bq)
		if err != nil {
			return core.Page{}, err
		}
		var candidatesPage []core.Title
		vis := withoutSectionCheck(s.d.Visibility)
		visibleParents := s.visibleBrowseTitles(ctx, v, vis, page.Items)
		accept := func(title core.Title) error {
			if !expand {
				candidatesPage = append(candidatesPage, title)
				return nil
			}
			staticQuery := q
			staticQuery.Filter.Type = ""
			staticQuery.Watched, staticQuery.Favorite, staticQuery.Resumable = nil, nil, false
			ok, e := s.matchesUserQuery(ctx, v, title, staticQuery)
			if e != nil {
				return e
			}
			if ok {
				recursiveBatch = append(recursiveBatch, title)
				if len(recursiveBatch) == 400 {
					return flushRecursive()
				}
			}
			return nil
		}
		for _, parent := range visibleParents {
			var children []core.Title
			if expand && parent.Type == core.TypeShow && (wantShowEpisodes || wantShowChildren) {
				arrSources := s.arrChildSources(ctx, v, &parent, q.Filter.CatalogueSources)
				if wantShowEpisodes {
					var eps []core.Title
					var e error
					if len(arrSources) > 0 {
						eps, e = s.d.ArrChildren(ctx, parent, true, arrSources)
						if e == nil && s.d.StepAside != nil && len(eps) > 0 {
							eps = s.d.StepAside.FilterAvailable(core.WithCatalogViewer(ctx, v), eps)
						}
					} else {
						eps, e = s.d.Grandchildren(ctx, v, parent.Key)
					}
					if e != nil {
						return core.Page{}, e
					}
					children = append(children, eps...)
				}
				if wantShowChildren {
					var seasons []core.Title
					var e error
					if len(arrSources) > 0 {
						seasons, e = s.d.ArrChildren(ctx, parent, false, arrSources)
						if e == nil && s.d.StepAside != nil && len(seasons) > 0 {
							seasons = s.d.StepAside.FilterAvailable(core.WithCatalogViewer(ctx, v), seasons)
						}
					} else {
						seasons, e = s.d.Children(ctx, v, parent.Key)
					}
					if e != nil {
						return core.Page{}, e
					}
					children = append(children, seasons...)
				}
			}
			// Copy only accepted values into the bounded batch; do not duplicate
			// or retain the catalogue's full per-show children slice.
			if e := accept(parent); e != nil {
				return core.Page{}, e
			}
			for start := 0; start < len(children); start += 400 {
				chunk := children[start:min(start+400, len(children))]
				childVis := vis
				if s.d.ParentTitles != nil {
					keys := make([]core.RatingKey, 0, len(chunk))
					seen := make(map[core.RatingKey]bool)
					for _, child := range chunk {
						if child.ShowKey != 0 && !seen[child.ShowKey] {
							seen[child.ShowKey] = true
							keys = append(keys, child.ShowKey)
						}
					}
					parents, e := s.d.ParentTitles(ctx, keys)
					if e != nil {
						return core.Page{}, e
					}
					childVis.GetTitle = func(_ context.Context, key core.RatingKey) (*core.Title, error) {
						title, ok := parents[key]
						if !ok || title.Key != key {
							return nil, core.ErrNotFound
						}
						return &title, nil
					}
				}
				for _, title := range s.visibleBrowseTitles(ctx, v, childVis, chunk) {
					if e := accept(title); e != nil {
						return core.Page{}, e
					}
				}
			}
		}
		for start := 0; start < len(candidatesPage); start += 400 {
			chunk := candidatesPage[start:min(start+400, len(candidatesPage))]
			var watched map[core.RatingKey]bool
			if q.Watched != nil {
				watched, err = s.titlesWatched(ctx, v, chunk)
				if err != nil {
					return core.Page{}, err
				}
			}
			query := q
			query.Watched, query.Resumable = nil, false
			var resumed map[core.RatingKey]core.WatchStatus
			if q.Resumable {
				resumed, err = s.browseWatchStates(ctx, v, chunk)
				if err != nil {
					return core.Page{}, err
				}
			}
			var favorites map[core.RatingKey]bool
			if q.Favorite != nil && s.d.IsFavoriteMany != nil {
				keys := make([]core.RatingKey, len(chunk))
				for i := range chunk {
					keys[i] = chunk[i].Key
				}
				favorites, err = s.d.IsFavoriteMany(ctx, v, keys)
				if err != nil {
					return core.Page{}, err
				}
				query.Favorite = nil
			}
			for _, title := range chunk {
				if q.Watched != nil && watched[title.Key] != *q.Watched {
					continue
				}
				if q.Resumable && resumed[title.Key].ViewOffset <= 0 {
					continue
				}
				if q.Favorite != nil && s.d.IsFavoriteMany != nil && favorites[title.Key] != *q.Favorite {
					continue
				}
				ok, e := s.matchesUserQuery(ctx, v, title, query)
				if e != nil {
					return core.Page{}, e
				}
				if !ok {
					continue
				}
				if !bounded || (totalMatched >= max(q.Offset, 0) && len(permitted) < q.Limit) {
					permitted = append(permitted, title)
				}
				totalMatched++
			}
		}
		if plainTotal && len(candidatesPage) == len(page.Items) && totalMatched == len(candidatesPage) && len(permitted) >= q.Limit {
			return core.Page{Items: permitted[:q.Limit], Total: page.Total, TotalExact: page.TotalExact}, nil
		}
		offset += len(page.Items)
		if scanLimit > 0 {
			if offset >= scanLimit || len(page.Items) < bq.Limit || len(permitted) >= q.Limit {
				return core.Page{Items: permitted, Total: q.Offset + len(permitted)}, nil
			}
		} else if bq.NoTotal {
			if len(page.Items) < bq.Limit {
				break
			}
			if bounded && totalMatched > q.Offset+q.Limit {
				return core.Page{Items: permitted, Total: totalMatched}, nil
			}
		} else if offset >= page.Total {
			break
		}
		if len(page.Items) == 0 {
			return core.Page{}, errors.New("experience: incomplete catalogue page")
		}
		if err = ctx.Err(); err != nil {
			return core.Page{}, err
		}
	}
	if expand {
		if err := flushRecursive(); err != nil {
			return core.Page{}, err
		}
	}
	if bounded {
		return core.Page{Items: permitted, Total: totalMatched, TotalExact: true}, nil
	}
	if expand {
		if err := s.sortTitles(ctx, permitted, q); err != nil {
			return core.Page{}, err
		}
	}
	if q.AdjacentTo != 0 {
		return adjacentTitles(permitted, q)
	}
	if q.StartAt != 0 {
		return startingTitles(permitted, q)
	}
	total := len(permitted)
	start := min(max(q.Offset, 0), total)
	end := total
	if q.Limit > 0 {
		end = start + min(q.Limit, total-start)
	}
	return core.Page{Items: permitted[start:end], Total: total, TotalExact: true}, nil
}

func plainItemFilter(f core.Filter) bool {
	return f.Group == nil && !f.KnownAddedDate && f.IncludeKeys == nil && len(f.ExcludeKeys) == 0 && f.Type == "" && len(f.Genres) == 0 && f.YearFrom == 0 && f.YearTo == 0 && len(f.Years) == 0 && len(f.ExcludeYears) == 0 && len(f.ReleasedFilters) == 0 && f.MinRating == 0 && f.MaxRuntime == 0 && f.MinRuntime == 0 && len(f.Languages) == 0 && len(f.Countries) == 0 && len(f.ContentRatings) == 0 && f.MaxContentRating == "" && f.Collection == 0 && f.Person == 0 && len(f.Credits) == 0 && f.Studio == "" && len(f.Studios) == 0 && f.FirstCharacter == "" && f.NameStartsWith == "" && f.NameStartsWithOrGreater == "" && f.NameLessThan == "" && f.Query == ""
}

// filterHasLibraryScope reports whether f carries a library, tab, preview,
// catalogue-source or collection scope that narrows the admitted series.
func filterHasLibraryScope(f core.Filter) bool {
	return len(f.ExtraRules) > 0 || (f.ExtraFallback != "" && f.ExtraFallback != "show") ||
		len(f.TabRules) > 0 || (f.TabFallback != "" && f.TabFallback != "show") ||
		len(f.PreviewRules) > 0 || (f.PreviewFallback != "" && f.PreviewFallback != "show") ||
		(f.RuleVisibility != "" && f.RuleVisibility != "all") || f.ApplyCanonicalInPreview ||
		len(f.CatalogueSources) > 0 || f.CollectionMembers != 0 || f.ManualLibraryID != 0
}

// scopedShowFilter extracts the series-scoping fields of a library/tab filter
// onto a TypeShow browse filter (with the viewer's content-rating cap when v
// is non-nil).
func scopedShowFilter(f core.Filter, v *core.User) core.Filter {
	show := core.Filter{
		Type:                    core.TypeShow,
		RuleVisibility:          f.RuleVisibility,
		ApplyCanonicalInPreview: f.ApplyCanonicalInPreview,
		PreviewRules:            f.PreviewRules,
		PreviewFallback:         f.PreviewFallback,
		ExtraRules:              f.ExtraRules,
		ExtraFallback:           f.ExtraFallback,
		TabRules:                f.TabRules,
		TabFallback:             f.TabFallback,
		CatalogueSources:        f.CatalogueSources,
		CollectionMembers:       f.CollectionMembers,
	}
	if v != nil {
		show.MaxContentRating = v.MaxContentRating
	}
	return show
}

// plainRecursiveFilter is plainItemFilter for a recursive library listing:
// libraryBrowseFilter stamps a custom library's own type on the request
// filter, and the indexed page overwrites Type per child type it reads, so
// that stamp alone must not send the listing into the whole-library walk.
func plainRecursiveFilter(f core.Filter, libraryType core.MediaType) bool {
	if f.Type == libraryType {
		f.Type = ""
	}
	return plainItemFilter(f)
}

func (s *Service) withArrLibraryScope(ctx context.Context, viewer *core.User, viewID string) context.Context {
	if viewID == "" || s.d.PluginLibraries == nil {
		return ctx
	}
	id, err := strconv.Atoi(viewID)
	if err != nil || (viewer != nil && !SectionAllowed(viewer, id)) {
		return ctx
	}
	lib, err := s.d.PluginLibraries.Library(ctx, core.LibraryID(id))
	if err != nil || lib.Hidden || (!lib.ArrBacked() && !lib.FolderOnly()) {
		return ctx
	}
	var filter core.Filter
	if viewer != nil {
		filter.MaxContentRating = viewer.MaxContentRating
	}
	return core.WithLibraryVisibilityScope(ctx, s.libraryBrowseFilter(ctx, viewer, lib, filter))
}

func (s *Service) Rows(ctx context.Context, req frontend.RowRequest) ([]frontend.Row, error) {
	tv, err := s.viewer(ctx, req.Viewer)
	if err != nil {
		return nil, err
	}
	req.Viewer = tv
	if req.Placement == frontend.PlacementDetail && req.Item.IsPluginKey() {
		return s.pluginDetailRows(ctx, tv, req)
	}
	if req.Placement == frontend.PlacementDetail && s.IsLocalPersonalKey(req.Item) {
		return []frontend.Row{}, nil
	}
	if req.Placement == frontend.PlacementLibrary && req.ViewID != "" {
		ctx = s.withArrLibraryScope(ctx, tv, req.ViewID)
	}
	return s.d.Rows.Rows(ctx, req, s.d.Protocol)
}

// SnapshotRows is the same authorized Home as Rows without issuing impressions.
// A second surface that paints those rows, such as Silo Discover, uses it so
// the bandit is not charged twice for one visit.
func (s *Service) SnapshotRows(ctx context.Context, req frontend.RowRequest) ([]frontend.Row, error) {
	tv, err := s.viewer(ctx, req.Viewer)
	if err != nil {
		return nil, err
	}
	req.Viewer = tv
	if req.Placement == frontend.PlacementDetail && req.Item.IsPluginKey() {
		return s.pluginDetailRows(ctx, tv, req)
	}
	if req.Placement == frontend.PlacementDetail && s.IsLocalPersonalKey(req.Item) {
		return []frontend.Row{}, nil
	}
	if req.Placement == frontend.PlacementLibrary && req.ViewID != "" {
		ctx = s.withArrLibraryScope(ctx, tv, req.ViewID)
	}
	return s.d.Rows.SnapshotRows(ctx, req, s.d.Protocol)
}

// RecordDeliveredRows accepts only server-projected entries on protocols that
// cannot return interaction receipts. The service supplies the app identity.
func (s *Service) RecordDeliveredRows(viewer *core.User, rows []core.NeutralImpression) {
	if s.d.DeliveredRows == nil || len(rows) == 0 {
		return
	}
	delivered := append([]core.NeutralImpression(nil), rows...)
	for i := range delivered {
		delivered[i].Surface = s.d.Protocol
	}
	s.d.DeliveredRows(viewer, delivered)
}

func pluginPlayRead(piv PluginItemView) (canPlay *bool, canRead *bool) {
	isBook := reading.IsBookTitle(piv.Title)
	playable := piv.Playable && !isBook
	canPlay = &playable
	if isBook {
		readable := reading.IsBookLeaf(piv.Title) && piv.Playable && piv.Unavailable == nil
		canRead = &readable
	}
	return canPlay, canRead
}

func (s *Service) resolveTitleAlias(ctx context.Context, key core.RatingKey) (core.RatingKey, error) {
	if s.d.ResolveTitleAlias == nil {
		return key, nil
	}
	return s.d.ResolveTitleAlias(ctx, key)
}

// StoredItem reads a title already in the catalogue. Resume, Next Up, and
// other lists use it so one stale show cannot refresh from a provider.
func (s *Service) StoredItem(ctx context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
	ctx = core.WithDirectLookup(ctx)
	v, err := s.viewer(ctx, req.Viewer)
	if err != nil {
		return frontend.ItemDetail{}, err
	}
	key, err := s.resolveTitleAlias(ctx, req.Key)
	if err != nil {
		return frontend.ItemDetail{}, err
	}
	req.Key = key
	if s.IsLocalPersonalKey(req.Key) {
		return s.localPersonalStoredDetail(ctx, v, req.Key)
	}
	if req.Key.IsPluginKey() {
		itemCtx := ctx
		if !core.ColdDetail(ctx, req.Key) {
			itemCtx = core.WithNoContainerExpand(ctx)
		}
		piv, err := s.pluginItem(itemCtx, v, req.Key)
		if err != nil {
			return frontend.ItemDetail{}, err
		}
		canPlay, canRead := pluginPlayRead(piv)
		return frontend.ItemDetail{
			Title:               piv.Title,
			Images:              piv.Images,
			ImagesAuthoritative: len(piv.Images) > 0,
			CanPlay:             canPlay,
			CanRead:             canRead,
			Unavailable:         piv.Unavailable,
		}, nil
	}
	if title, err := s.localMovieTitle(ctx, v, req.Key); title != nil || err != nil {
		if err != nil {
			return frontend.ItemDetail{}, err
		}
		return frontend.ItemDetail{Title: *title}, nil
	}
	if s.d.CachedGet == nil {
		return frontend.ItemDetail{}, core.ErrNotAvailable
	}
	title, err := s.d.CachedGet(ctx, req.Key)
	if err != nil || title == nil || title.Key != req.Key {
		return frontend.ItemDetail{}, core.ErrNotFound
	}
	visibility := s.d.Visibility
	visibility.GetTitle = s.d.CachedGet
	if visibility.SectionFor == nil {
		return frontend.ItemDetail{}, core.ErrNotFound
	}
	if !s.sectionOrFilterAllowed(ctx, v, title, visibility.SectionFor) || !withoutSectionCheck(visibility).Visible(ctx, v, title) {
		return frontend.ItemDetail{}, core.ErrNotFound
	}
	if title.ShowKey != 0 && title.ShowTitle == "" {
		show, e := s.d.CachedGet(ctx, title.ShowKey)
		if e == nil && show != nil && show.Key == title.ShowKey {
			if s.sectionOrFilterAllowed(ctx, v, show, visibility.SectionFor) && withoutSectionCheck(visibility).Visible(ctx, v, show) {
				copy := *title
				copy.ShowTitle = show.Title
				if copy.ShowYear == 0 {
					copy.ShowYear = show.Year
				}
				title = &copy
			}
		}
	}
	return frontend.ItemDetail{Title: *title}, nil
}

func (s *Service) Item(ctx context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
	ctx = s.NoProviderWait(ctx)
	v, err := s.viewer(ctx, req.Viewer)
	if err != nil {
		return frontend.ItemDetail{}, err
	}
	key, err := s.resolveTitleAlias(ctx, req.Key)
	if err != nil {
		return frontend.ItemDetail{}, err
	}
	if key != req.Key {
		core.RebindDetailPending(ctx, req.Key, key)
		if core.ColdDetail(ctx, req.Key) {
			ctx = core.WithColdDetail(ctx, key)
		}
		if core.IsTitleTrackDetail(ctx, req.Key) {
			ctx = core.WithTitleTrackDetail(ctx, key)
		}
	}
	req.Key = key
	if s.IsLocalPersonalKey(req.Key) {
		if req.IntroOnly || req.MarkersOnly {
			return s.localPersonalStoredDetail(ctx, v, req.Key)
		}
		return s.localPersonalDetail(ctx, v, req.Key)
	}
	if req.Key.IsPluginKey() {
		piv, err := s.pluginItem(ctx, v, req.Key)
		if err != nil {
			return frontend.ItemDetail{}, err
		}
		if req.IntroOnly || req.ExtrasOnly || req.MarkersOnly {
			return frontend.ItemDetail{Title: piv.Title}, nil
		}
		canPlay, canRead := pluginPlayRead(piv)
		d := frontend.ItemDetail{
			Title:               piv.Title,
			Images:              piv.Images,
			ImagesAuthoritative: len(piv.Images) > 0,
			Chapters:            append([]core.Chapter(nil), piv.Chapters...),
			CanPlay:             canPlay,
			CanRead:             canRead,
			Unavailable:         piv.Unavailable,
		}
		if s.d.PluginProbedMedia != nil {
			if info, ok := s.d.PluginProbedMedia(ctx, v, piv.Title); ok && !info.Estimated {
				if len(info.Chapters) > 0 {
					d.Chapters = append([]core.Chapter(nil), info.Chapters...)
				}
				if len(info.Streams) > 0 {
					d.Tracks = append([]core.StreamInfo(nil), info.Streams...)
					d.TracksEstimated = false
				}
			}
		}
		d.UserData, err = s.d.State.Get(ctx, v.ID, piv.Title.Key)
		if err != nil {
			return frontend.ItemDetail{}, err
		}
		if s.d.IsFavorite != nil {
			if fav, ferr := s.d.IsFavorite(ctx, v, piv.Title.Key); ferr != nil {
				s.logPluginEnrichError("favorites", piv.Title.Key, ferr)
			} else {
				d.UserData.IsFavorite = fav
			}
		}
		if s.d.IsNotInterested != nil {
			if ni, nerr := s.d.IsNotInterested(ctx, v, piv.Title.Key); nerr != nil {
				s.logPluginEnrichError("not_interested", piv.Title.Key, nerr)
			} else {
				d.UserData.IsNotInterested = ni
			}
		}
		if s.d.IsWatchlisted != nil {
			if wl, werr := s.d.IsWatchlisted(ctx, v, piv.Title.Key); werr != nil {
				s.logPluginEnrichError("watchlist", piv.Title.Key, werr)
			} else {
				d.UserData.InWatchlist = wl
			}
		}
		return d, nil
	}
	if req.Key.Kind() == core.KindCollection || req.Key.Kind() == core.KindSmart {
		c, err := s.visibleCollection(ctx, v, req.Key)
		if err != nil {
			return frontend.ItemDetail{}, err
		}
		if req.IntroOnly || req.MarkersOnly {
			return frontend.ItemDetail{Collection: c}, nil
		}
		items, err := s.collectionItemsFor(ctx, v, c.Key, c.Upcoming)
		if err != nil {
			return frontend.ItemDetail{}, err
		}
		copy := *c
		copy.Filter = nil // Smart rules may contain titles or people hidden from this viewer.
		copy.ChildCount = len(items)
		detail := frontend.ItemDetail{Collection: &copy}
		ref := frontend.FavoriteRef{Kind: frontend.FavoriteCollection, ID: req.Key.String()}
		if s.d.EntityFavoritesSource != nil && s.entityAllowed(ctx, v, ref) {
			values, e := s.d.EntityFavoritesSource(ctx, v, []frontend.FavoriteRef{ref})
			if e != nil {
				return frontend.ItemDetail{}, e
			}
			detail.UserData.IsFavorite = values[ref]
		}
		return detail, nil
	}
	if req.Key.Kind() == core.KindPlaylist {
		p, err := s.ownedPlaylist(ctx, v, req.Key)
		if err != nil {
			return frontend.ItemDetail{}, err
		}
		if req.IntroOnly || req.MarkersOnly {
			return frontend.ItemDetail{Playlist: p}, nil
		}
		contents, err := s.playlistContents(ctx, v, p)
		if err != nil {
			return frontend.ItemDetail{}, err
		}
		return frontend.ItemDetail{Playlist: &contents.Playlist}, nil
	}
	ctx = core.WithDirectLookup(ctx)
	title, err := s.item(ctx, v, req.Key)
	if err != nil {
		ep := s.scheduledTitle(ctx, v, req.Key)
		if ep == nil && errors.Is(err, core.ErrNotFound) {
			ep = s.waitingEpisodeDetail(ctx, v, req.Key)
		}
		if ep != nil {
			playable := false
			return frontend.ItemDetail{Title: *ep, CanPlay: &playable}, nil
		}
		return frontend.ItemDetail{}, err
	}
	// Older cached child records may omit their series label even though the
	// parent show is known. Fill it only on this neutral detail path, using a
	// cache-only lookup and the same viewer policy as the requested item.
	if title.ShowKey != 0 && title.ShowTitle == "" && s.d.CachedGet != nil {
		show, e := s.d.CachedGet(ctx, title.ShowKey)
		visibility := s.d.Visibility
		visibility.GetTitle = s.d.CachedGet
		if e == nil && show != nil && show.Key == title.ShowKey && visibility.SectionFor != nil {
			if s.sectionOrFilterAllowed(ctx, v, show, visibility.SectionFor) && withoutSectionCheck(visibility).Visible(ctx, v, show) {
				copy := *title
				copy.ShowTitle = show.Title
				if copy.ShowYear == 0 {
					copy.ShowYear = show.Year
				}
				title = &copy
			}
		}
	}
	d := frontend.ItemDetail{Title: *title}
	if req.IntroOnly {
		return d, nil
	}
	if s.d.Enrich != nil {
		d, err = s.d.Enrich(ctx, v, req, title)
		if err != nil {
			return frontend.ItemDetail{}, err
		}
		d.Title = *title
		extras := d.Extras[:0:0]
		for _, extra := range d.Extras {
			if extra.ParentKey == title.Key {
				extras = append(extras, extra)
			}
		}
		d.Extras = extras
	}
	if req.ExtrasOnly || req.MarkersOnly || req.VersionsOnly {
		return d, nil
	}
	d.UserData, err = s.d.State.Get(ctx, v.ID, title.Key)
	if err != nil {
		return frontend.ItemDetail{}, err
	}
	if s.d.AdmittedTitleFlags != nil {
		d.UserData.IsFavorite, d.UserData.IsNotInterested, err = s.d.AdmittedTitleFlags(ctx, v.ID, title.Key)
	} else {
		if s.d.IsFavorite != nil {
			d.UserData.IsFavorite, err = s.d.IsFavorite(ctx, v, title.Key)
		}
		if err == nil && s.d.IsNotInterested != nil {
			d.UserData.IsNotInterested, err = s.d.IsNotInterested(ctx, v, title.Key)
		}
	}
	if err == nil && s.d.IsWatchlisted != nil {
		d.UserData.InWatchlist, err = s.d.IsWatchlisted(ctx, v, title.Key)
	}
	return d, err
}

// BatchSeriesDisplayTitles reads the parent facts consumed by episode and
// season cards. Policies that need full titles retain the normal batch path.
func (s *Service) BatchSeriesDisplayTitles(ctx context.Context, viewer *core.Viewer, keys []core.RatingKey) ([]core.Title, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	if !core.PublishedAvailability(ctx) {
		return s.BatchTitles(ctx, viewer, keys)
	}
	for _, key := range keys {
		if key.Kind() != core.KindShow || key.Allocated() {
			return s.BatchTitles(ctx, viewer, keys)
		}
	}
	ctx = core.WithCatalogViewer(s.NoProviderWait(ctx), viewer)
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return nil, err
	}
	rows, err := s.visibilityRows(ctx, v, keys, core.FactStudios)
	if err != nil {
		return nil, err
	}
	if rows == nil {
		return s.BatchTitles(ctx, viewer, keys)
	}
	titles := make([]core.Title, 0, len(rows))
	for _, key := range keys {
		if title, ok := rows[key]; ok {
			titles = append(titles, title)
		}
	}
	return s.allowTitles(s.preparePageVisibility(ctx, v, titles), v, titles)
}

// BatchTitles authorizes and returns titles for keys in the requested order
// using batched catalogue, plugin, availability, and parent lookups rather
// than per-item detail enrichment, watch-state, or artwork queries. Keys that
// are missing, non-title entities, or hidden from viewer are omitted.
func (s *Service) BatchTitles(ctx context.Context, viewer *core.Viewer, keys []core.RatingKey) ([]core.Title, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	storedOnly := core.LocalResponse(ctx) && s.d.CachedGetMany != nil
	ctx = s.NoProviderWait(ctx)
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return nil, err
	}
	var (
		pluginKeys   []core.RatingKey
		personalKeys []core.RatingKey
		catalogKeys  []core.RatingKey
		seen         = make(map[core.RatingKey]bool, len(keys))
	)
	for _, key := range keys {
		if key == 0 || seen[key] {
			continue
		}
		if key.IsPluginKey() {
			seen[key] = true
			pluginKeys = append(pluginKeys, key)
			continue
		}
		if s.IsLocalPersonalKey(key) {
			seen[key] = true
			personalKeys = append(personalKeys, key)
			continue
		}
		switch key.Kind() {
		case core.KindCollection, core.KindSmart, core.KindPlaylist:
			continue
		}
		seen[key] = true
		catalogKeys = append(catalogKeys, key)
	}
	allowed := make(map[core.RatingKey]core.Title, len(pluginKeys)+len(personalKeys)+len(catalogKeys))
	if len(pluginKeys) > 0 && s.d.PluginLibraries != nil {
		views, err := s.d.PluginLibraries.ItemsMany(core.WithCatalogViewer(ctx, v), pluginKeys)
		if err != nil {
			return nil, err
		}
		for k := range s.allowedPluginViews(ctx, v, views, nil) {
			allowed[k] = views[k].Title
		}
	}
	if len(personalKeys) > 0 && s.d.LocalPersonal != nil {
		items, err := s.d.LocalPersonal.ItemsMany(core.WithCatalogViewer(ctx, v), v, personalKeys)
		if err != nil {
			return nil, err
		}
		pubCache := make(map[core.LibraryID]bool, 4)
		for k, item := range items {
			if s.localPersonalItemAllowed(ctx, v, item, pubCache) {
				allowed[k] = item.Title
			}
		}
	}
	if len(catalogKeys) > 0 {
		var cached map[core.RatingKey]core.Title
		if s.d.CachedGetMany != nil {
			cached, err = s.d.CachedGetMany(ctx, catalogKeys)
			if err != nil {
				return nil, err
			}
		}
		cachedList := make([]core.Title, 0, len(cached))
		var missed []core.RatingKey
		for _, k := range catalogKeys {
			if t, ok := cached[k]; ok && t.Key == k {
				cachedList = append(cachedList, t)
			} else {
				missed = append(missed, k)
			}
		}
		if len(cachedList) > 0 {
			admitted, err := s.allowTitles(ctx, v, cachedList)
			if err != nil {
				return nil, err
			}
			for _, t := range admitted {
				allowed[t.Key] = t
			}
			for _, t := range cachedList {
				if _, ok := allowed[t.Key]; !ok && t.Key.Kind() == core.KindEpisode {
					if ep := s.scheduledTitle(ctx, v, t.Key); ep != nil {
						allowed[t.Key] = *ep
					}
				}
			}
		}
		if s.d.LocalMovieTitles != nil {
			var unresolved []core.RatingKey
			for _, key := range catalogKeys {
				if _, ok := allowed[key]; !ok {
					unresolved = append(unresolved, key)
				}
			}
			local, err := s.localMovieTitles(ctx, v, unresolved)
			if err != nil {
				return nil, err
			}
			for key, title := range local {
				allowed[key] = title
			}
			missed = slices.DeleteFunc(missed, func(key core.RatingKey) bool {
				_, ok := local[key]
				return ok
			})
		}
		for _, k := range missed {
			if storedOnly && k.Kind() == core.KindSeason && s.d.CachedVirtualSeason != nil {
				t, err := s.d.CachedVirtualSeason(ctx, v, k)
				if err != nil && !errors.Is(err, core.ErrNotFound) {
					return nil, err
				}
				if err == nil && t != nil && t.Key == k {
					visible, err := s.visibleResult(ctx, v, t)
					if err != nil {
						return nil, err
					}
					if visible {
						allowed[k] = *t
					}
				}
			}
			if !storedOnly && s.d.Get != nil {
				t, err := s.item(ctx, v, k)
				if err != nil && !errors.Is(err, core.ErrNotFound) {
					return nil, err
				}
				if err == nil {
					allowed[k] = *t
					continue
				}
			}
			if ep := s.scheduledTitle(ctx, v, k); ep != nil {
				allowed[k] = *ep
			}
		}
	}
	if s.d.CachedGetMany != nil {
		var needShows []core.RatingKey
		seenShow := map[core.RatingKey]bool{}
		for _, t := range allowed {
			if !t.Key.IsPluginKey() && t.ShowKey != 0 && t.ShowTitle == "" && !seenShow[t.ShowKey] {
				seenShow[t.ShowKey] = true
				needShows = append(needShows, t.ShowKey)
			}
		}
		if len(needShows) > 0 {
			if shows, e := s.d.CachedGetMany(ctx, needShows); e == nil && len(shows) > 0 {
				showList := make([]core.Title, 0, len(shows))
				for _, sh := range shows {
					showList = append(showList, sh)
				}
				if okShows, e := s.allowTitles(ctx, v, showList); e == nil && len(okShows) > 0 {
					byKey := make(map[core.RatingKey]core.Title, len(okShows))
					for _, sh := range okShows {
						byKey[sh.Key] = sh
					}
					for k, t := range allowed {
						if t.ShowKey != 0 && t.ShowTitle == "" {
							if sh, ok := byKey[t.ShowKey]; ok {
								t.ShowTitle = sh.Title
								if t.ShowYear == 0 {
									t.ShowYear = sh.Year
								}
								allowed[k] = t
							}
						}
					}
				}
			}
		}
	}
	out := make([]core.Title, 0, len(allowed))
	for _, k := range keys {
		if t, ok := allowed[k]; ok {
			out = append(out, t)
		}
	}
	return out, nil
}

// preparePageVisibility loads stored policy facts for the candidate page.
func (s *Service) preparePageVisibility(ctx context.Context, v *core.User, titles []core.Title) context.Context {
	if policy, ok := s.d.Visibility.Policy.(frontend.VisibilityEvidencePreparer); ok && len(titles) > 0 {
		return policy.PrepareVisibilityEvidence(ctx, v, titles)
	}
	return ctx
}

// allowTitles applies library, availability and inherited policy to a page.
func (s *Service) allowTitles(ctx context.Context, v *core.User, titles []core.Title) ([]core.Title, error) {
	return s.allowTitlesWithParents(ctx, v, titles, s.d.ParentTitles)
}

type parentTitleReader func(context.Context, []core.RatingKey) (map[core.RatingKey]core.Title, error)

func (s *Service) allowTitlesWithParents(ctx context.Context, v *core.User, titles []core.Title, readParents parentTitleReader) ([]core.Title, error) {
	if s.d.Visibility.SectionFor == nil {
		return nil, nil
	}
	var pluginKeys, personalKeys []core.RatingKey
	for i := range titles {
		if titles[i].Key.IsPluginKey() {
			if s.d.PluginLibraries != nil {
				pluginKeys = append(pluginKeys, titles[i].Key)
			}
		} else if s.IsLocalPersonalKey(titles[i].Key) {
			if s.d.LocalPersonal != nil {
				personalKeys = append(personalKeys, titles[i].Key)
			}
		}
	}
	var pluginAllowed map[core.RatingKey]core.Title
	if len(pluginKeys) > 0 {
		views, err := s.d.PluginLibraries.ItemsMany(core.WithPluginDiscovery(ctx), pluginKeys)
		if err != nil {
			return nil, err
		}
		pluginAllowed = make(map[core.RatingKey]core.Title, len(views))
		for k, piv := range views {
			if s.pluginItemAllowed(ctx, v, piv) {
				pluginAllowed[k] = piv.Title
			}
		}
	}
	var personalAllowed map[core.RatingKey]core.Title
	if len(personalKeys) > 0 {
		items, err := s.d.LocalPersonal.ItemsMany(ctx, v, personalKeys)
		if err != nil {
			return nil, err
		}
		personalAllowed = make(map[core.RatingKey]core.Title, len(items))
		pubCache := make(map[core.LibraryID]bool, 4)
		for k, item := range items {
			if s.localPersonalItemAllowed(ctx, v, item, pubCache) {
				personalAllowed[k] = item.Title
			}
		}
	}
	// Library membership and inherited visibility can ask about the same
	// series. Keep one snapshot for both checks, including missing parents.
	if readParents != nil {
		read := readParents
		seen := make(map[core.RatingKey]bool)
		parents := make(map[core.RatingKey]core.Title)
		readParents = func(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
			var missing []core.RatingKey
			for _, key := range keys {
				if !seen[key] {
					missing = append(missing, key)
				}
			}
			if len(missing) > 0 {
				rows, err := read(ctx, missing)
				if err != nil {
					return nil, err
				}
				for _, key := range missing {
					seen[key] = true
					if row, ok := rows[key]; ok {
						parents[key] = row
					}
				}
			}
			out := make(map[core.RatingKey]core.Title, len(keys))
			for _, key := range keys {
				if row, ok := parents[key]; ok {
					out[key] = row
				}
			}
			return out, nil
		}
	}
	sectionAllowed, err := s.readSectionOrFilterAllowedBatch(ctx, v, titles, s.d.Visibility.SectionFor, readParents)
	if err != nil {
		return nil, err
	}
	// One read of the page's policy evidence (labels, shares) serves every
	// TitleAllowed below instead of one read per title.
	ctx = s.preparePageVisibility(ctx, v, titles)
	candidates := make([]core.Title, 0, len(titles))
	for i := range titles {
		title := titles[i]
		if title.Key.IsPluginKey() || s.IsLocalPersonalKey(title.Key) {
			continue
		}
		if !sectionAllowed[title.Key] || !frontend.TitleAllowedContext(ctx, s.d.Visibility.Policy, v, &title) {
			continue
		}
		candidates = append(candidates, title)
	}
	available := s.d.Visibility.Available(ctx, v, candidates)
	parents := make([]core.RatingKey, 0)
	seenParent := map[core.RatingKey]bool{}
	for _, title := range available {
		if title.ShowKey != 0 && !seenParent[title.ShowKey] {
			seenParent[title.ShowKey] = true
			parents = append(parents, title.ShowKey)
		}
	}
	shows := map[core.RatingKey]core.Title{}
	if len(parents) > 0 {
		var err error
		switch {
		case readParents != nil:
			shows, err = readParents(ctx, parents)
		case s.d.CachedGetMany != nil:
			shows, err = s.d.CachedGetMany(ctx, parents)
		default:
			for _, key := range parents {
				if s.d.Visibility.GetTitle == nil {
					break
				}
				show, e := s.d.Visibility.GetTitle(ctx, key)
				if e != nil && !errors.Is(e, core.ErrNotFound) {
					return nil, e
				}
				if e == nil && show != nil {
					shows[key] = *show
				}
			}
		}
		if err != nil {
			return nil, err
		}
	}
	tmdbOut := make(map[core.RatingKey]core.Title, len(available))
	for _, title := range available {
		if title.ShowKey == 0 {
			tmdbOut[title.Key] = title
			continue
		}
		show, ok := shows[title.ShowKey]
		if ok && frontend.TitleAllowedContext(ctx, s.d.Visibility.Policy, v, &show) {
			tmdbOut[title.Key] = title
		}
	}
	out := make([]core.Title, 0, len(tmdbOut)+len(pluginAllowed)+len(personalAllowed))
	for _, title := range titles {
		if title.Key.IsPluginKey() {
			if pt, ok := pluginAllowed[title.Key]; ok {
				out = append(out, pt)
			}
		} else if s.IsLocalPersonalKey(title.Key) {
			if lt, ok := personalAllowed[title.Key]; ok {
				out = append(out, lt)
			}
		} else if tt, ok := tmdbOut[title.Key]; ok {
			out = append(out, tt)
		}
	}
	return out, nil
}

// artworkRows reads keys for an artwork request that lists no credited
// people's portraits (frontend.WithArtworkRows) as rows with what v's policy
// reads; a title availability judges on its facts is read in full. Nil,
// nil when the request or the catalogue cannot (read the titles in full).
func (s *Service) artworkRows(ctx context.Context, v *core.User, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	memo := frontend.ArtworkRowsFrom(ctx)
	if s.d.ArtworkRows == nil || memo == nil {
		return nil, nil
	}
	var known map[core.RatingKey]core.Title
	missing := make([]core.RatingKey, 0, len(keys))
	for _, key := range keys {
		title, ok := memo.Get(key)
		if !ok {
			missing = append(missing, key)
			continue
		}
		if known == nil {
			known = make(map[core.RatingKey]core.Title)
		}
		known[key] = title
	}
	if len(missing) == 0 {
		return known, nil
	}
	var facts core.TitleFacts
	if core.PublishedAvailability(ctx) {
		facts = core.VisibilityFacts
	}
	rows, err := s.policyRows(ctx, v, missing, facts, s.d.ArtworkRows)
	if err != nil || rows == nil {
		return rows, err
	}
	for key, title := range known {
		rows[key] = title
	}
	return rows, nil
}

// visibilityRows keeps synthetic seasons and non-catalogue keys on their
// existing readers; the bounded row source handles mirrored movies and shows.
func (s *Service) visibilityRows(ctx context.Context, v *core.User, keys []core.RatingKey, facts core.TitleFacts) (map[core.RatingKey]core.Title, error) {
	for _, key := range keys {
		if key.Kind() != core.KindMovie && key.Kind() != core.KindShow {
			return nil, nil
		}
	}
	return s.policyRows(ctx, v, keys, facts, s.d.VisibilityRows)
}

// policyRows loads only policy and requested facts, reading full titles when
// discovery evidence needs them. These partial rows never enter the title cache.
func (s *Service) policyRows(ctx context.Context, v *core.User, keys []core.RatingKey, facts core.TitleFacts, read func(context.Context, []core.RatingKey, core.TitleFacts) (map[core.RatingKey]core.Title, error)) (map[core.RatingKey]core.Title, error) {
	if read == nil {
		return nil, nil
	}
	judge, known := s.d.Visibility.FactJudge(ctx)
	if !known {
		return nil, nil
	}
	rows, err := read(ctx, keys, facts|core.FactHomeRelease|s.d.Visibility.TitleFacts(v))
	if err != nil {
		return nil, err
	}
	if judge == nil {
		return rows, nil
	}
	var full []core.RatingKey
	for key, t := range rows {
		if judge(t) {
			full = append(full, key)
		}
	}
	if len(full) == 0 {
		return rows, nil
	}
	getMany := s.d.ArtworkGetMany
	if getMany == nil {
		getMany = s.d.CachedGetMany
	}
	if getMany == nil {
		return nil, nil
	}
	loaded, err := getMany(ctx, full)
	if err != nil {
		return nil, err
	}
	for _, key := range full {
		if t, ok := loaded[key]; ok {
			rows[key] = t
		} else {
			delete(rows, key)
		}
	}
	return rows, nil
}

// PageArtworkTitles loads one grid and drops titles this viewer cannot see.
func (s *Service) PageArtworkTitles(ctx context.Context, viewer *core.Viewer, keys []core.RatingKey) ([]core.Title, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return nil, err
	}
	var pluginKeys, personalKeys, tmdbKeys []core.RatingKey
	for _, k := range keys {
		if k.IsPluginKey() {
			pluginKeys = append(pluginKeys, k)
		} else if s.IsLocalPersonalKey(k) {
			personalKeys = append(personalKeys, k)
		} else {
			tmdbKeys = append(tmdbKeys, k)
		}
	}
	var pluginTitles map[core.RatingKey]core.Title
	if len(pluginKeys) > 0 && s.d.PluginLibraries != nil {
		views, err := s.d.PluginLibraries.ItemsMany(ctx, pluginKeys)
		if err != nil {
			return nil, err
		}
		pluginTitles = make(map[core.RatingKey]core.Title, len(views))
		for k := range s.allowedPluginViews(ctx, v, views, nil) {
			pluginTitles[k] = views[k].Title
		}
	}
	var personalTitles map[core.RatingKey]core.Title
	if len(personalKeys) > 0 && s.d.LocalPersonal != nil {
		items, err := s.d.LocalPersonal.ItemsMany(ctx, v, personalKeys)
		if err != nil {
			return nil, err
		}
		personalTitles = make(map[core.RatingKey]core.Title, len(items))
		pubCache := make(map[core.LibraryID]bool, 4)
		for k, item := range items {
			if s.localPersonalItemAllowed(ctx, v, item, pubCache) {
				personalTitles[k] = item.Title
			}
		}
	}
	var tmdbAllowed map[core.RatingKey]core.Title
	if len(tmdbKeys) > 0 {
		getMany := s.d.ArtworkGetMany
		if getMany == nil {
			getMany = s.d.CachedGetMany
		}
		if getMany == nil {
			return nil, core.ErrNotAvailable
		}
		titles, err := s.artworkRows(ctx, v, tmdbKeys)
		if err != nil {
			return nil, err
		}
		if titles == nil {
			if titles, err = getMany(ctx, tmdbKeys); err != nil {
				return nil, err
			}
		}
		loaded := make([]core.Title, 0, len(titles))
		for _, key := range tmdbKeys {
			title, ok := titles[key]
			if ok && title.Key == key {
				loaded = append(loaded, title)
			}
		}
		readParents := s.d.ParentTitles
		if frontend.ExportTitlesOnly(ctx) && s.d.CachedGetMany != nil {
			readParents = s.d.CachedGetMany
		} else if _, scoped := core.LibraryVisibilityScope(ctx); core.PublishedAvailability(ctx) && !scoped && readParents != nil && s.d.VisibilityRows != nil {
			// Inherited artwork authorization only needs stored show policy.
			// Keep alias-aware reads for allocated parent keys.
			readFull := readParents
			readParents = func(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
				parents := make(map[core.RatingKey]core.Title, len(keys))
				var missing []core.RatingKey
				for _, key := range keys {
					if key.Kind() != core.KindShow || key.Allocated() {
						return readFull(ctx, keys)
					}
					if title, ok := titles[key]; ok {
						parents[key] = title
					} else {
						missing = append(missing, key)
					}
				}
				if len(missing) > 0 {
					rows, err := s.d.VisibilityRows(ctx, missing, core.VisibilityFacts|s.d.Visibility.TitleFacts(v))
					if err != nil {
						return nil, err
					}
					for key, title := range rows {
						parents[key] = title
					}
				}
				return parents, nil
			}
		}
		var allowedList []core.Title
		if frontend.CalendarArtwork(ctx) {
			allowed, err := s.ScheduledVisibility(ctx, v, "", loaded)
			if err != nil {
				return nil, err
			}
			allowedList = slices.DeleteFunc(loaded, func(title core.Title) bool { return !allowed[title.Key] })
		} else {
			allowedList, err = s.allowTitlesWithParents(s.preparePageVisibility(ctx, v, loaded), v, loaded, readParents)
		}
		if err != nil {
			return nil, err
		}
		tmdbAllowed = make(map[core.RatingKey]core.Title, len(allowedList))
		for _, t := range allowedList {
			tmdbAllowed[t.Key] = t
		}
		if !frontend.CalendarArtwork(ctx) && s.d.LocalMovieTitles != nil {
			var unresolved []core.RatingKey
			for _, key := range tmdbKeys {
				if _, ok := tmdbAllowed[key]; !ok {
					unresolved = append(unresolved, key)
				}
			}
			local, err := s.localMovieTitles(ctx, v, unresolved)
			if err != nil {
				return nil, err
			}
			for key, title := range local {
				tmdbAllowed[key] = title
				frontend.ArtworkRowsFrom(ctx).AdmitLocalMovie(v.ID, title)
			}
		}
	}
	out := make([]core.Title, 0, len(keys))
	for _, k := range keys {
		if k.IsPluginKey() {
			if pt, ok := pluginTitles[k]; ok {
				out = append(out, pt)
			}
		} else if s.IsLocalPersonalKey(k) {
			if lt, ok := personalTitles[k]; ok {
				out = append(out, lt)
			}
		} else if tt, ok := tmdbAllowed[k]; ok {
			out = append(out, tt)
		}
	}
	return out, nil
}

// AuthorizeArtwork checks artwork access without playback or track enrichment.
func (s *Service) AuthorizeArtwork(ctx context.Context, viewer *core.Viewer, device core.Device, key core.RatingKey) (*core.Viewer, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return nil, err
	}
	if err := s.authorizeArtwork(ctx, v, device, key); err != nil {
		return nil, err
	}
	return v, nil
}

// AuthorizeArtworkAs is AuthorizeArtwork for a viewer record the caller
// has just read from the identity store (an effective active user): the
// same section, rating, owner-policy and inherited-show checks run, but
// the record is used exactly as given instead of being reloaded by ID.
// Public (unauthenticated) artwork authorization runs it once per active
// user and requires every one to pass.
func (s *Service) AuthorizeArtworkAs(ctx context.Context, viewer *core.Viewer, device core.Device, key core.RatingKey) error {
	if viewer == nil || viewer.ID <= 0 {
		return core.ErrNotFound
	}
	return s.authorizeArtwork(core.WithCatalogViewer(ctx, viewer), viewer, device, key)
}

func (s *Service) authorizeArtwork(ctx context.Context, v *core.Viewer, device core.Device, key core.RatingKey) error {
	if key.IsPluginKey() {
		piv, err := s.pluginItem(core.WithNoContainerExpand(ctx), v, key)
		if err != nil {
			return err
		}
		frontend.ArtworkRowsFrom(ctx).Put(piv.Title)
		return nil
	}
	if s.IsLocalPersonalKey(key) {
		item, err := s.localPersonalItem(ctx, v, key)
		if err != nil {
			return err
		}
		frontend.ArtworkRowsFrom(ctx).Put(item.Title)
		return nil
	}
	if !frontend.CalendarArtwork(ctx) {
		title, err := s.localMovieTitle(ctx, v, key)
		if err != nil {
			return err
		}
		if title != nil {
			frontend.ArtworkRowsFrom(ctx).AdmitLocalMovie(v.ID, *title)
			return nil
		}
	}

	if key.Kind() == core.KindPlaylist {
		if reader, ok := s.d.Playlists.(interface {
			Exists(context.Context, int64, core.RatingKey) (bool, error)
		}); ok {
			exists, err := reader.Exists(ctx, v.ID, key)
			if err != nil || !exists {
				return core.ErrNotFound
			}
			return nil
		}
		if _, err := s.ownedPlaylist(ctx, v, key); err != nil {
			return err
		}
		return nil
	}
	if key.IsHomeNetwork() || key.Kind() == core.KindSmart && frontend.CollectionCardArtwork(ctx) {
		checker, ok := s.d.Collections.(collectionCardHeaders)
		if !ok {
			return core.ErrNotFound
		}
		card := readCollectionCard(ctx, checker, v, key)
		if card == nil || !s.d.Visibility.CollectionAllowed(v, card) {
			return core.ErrNotFound
		}
		return nil
	}
	if key.Kind() == core.KindSmart && s.d.Collections != nil {
		// Artwork needs only a visible collection with one visible member;
		// loading every member (a genre collection holds thousands) per
		// poster made a Collections page take most of a minute.
		u, err := s.viewer(ctx, v)
		if err != nil {
			return err
		}
		c, err := s.d.Collections.Get(ctx, u, key)
		if err != nil {
			return err
		}
		if !s.d.Visibility.CollectionAllowed(u, c) || (c.OwnerUserID != 0 && c.OwnerUserID != u.ID) {
			return core.ErrNotFound
		}
		ok, err := s.smartCollectionHasVisibleMember(ctx, u, *c)
		if err != nil {
			return err
		}
		if !ok {
			return core.ErrNotFound
		}
	} else if key.Kind() == core.KindCollection || key.Kind() == core.KindSmart {
		if _, err := s.Item(ctx, frontend.ItemRequest{Viewer: v, Device: device, Key: key}); err != nil {
			return err
		}
	} else if s.d.CachedGet != nil {
		get := s.d.ArtworkGet
		if get == nil {
			get = s.d.CachedGet
		}
		var title *core.Title
		rows, err := s.artworkRows(ctx, v, []core.RatingKey{key})
		if err != nil {
			return err
		}
		if t, ok := rows[key]; ok {
			title = &t
		} else {
			title, err = get(ctx, key)
		}
		if errors.Is(err, core.ErrNotFound) && s.d.CachedVirtualSeason != nil {
			title, err = s.d.CachedVirtualSeason(ctx, v, key)
		}
		visibility := s.d.Visibility
		visibility.GetTitle = s.d.CachedGet
		if err != nil {
			return err
		}
		if title == nil || title.Key != key || visibility.SectionFor == nil {
			return core.ErrNotFound
		}
		if frontend.CalendarArtwork(ctx) {
			allowed, err := s.ScheduledVisibility(ctx, v, "", []core.Title{*title})
			if err != nil {
				return err
			}
			if !allowed[key] {
				return core.ErrNotFound
			}
		} else if !s.sectionOrFilterAllowed(ctx, v, title, visibility.SectionFor) || !withoutSectionCheck(visibility).Visible(ctx, v, title) {
			return core.ErrNotFound
		}
		// The image read that follows lists the same title (ArtworkTitle).
		frontend.ArtworkRowsFrom(ctx).Put(*title)
	} else if _, err := s.item(ctx, v, key); err != nil {
		return err
	}
	return nil
}

// LocalEpisodes lists aired episodes already stored for a show or season.
// The bool is false when the catalogue page was capped, so a caller that
// needs every episode can omit a count instead of inventing one. It does
// not refresh the show or its seasons.
func (s *Service) LocalEpisodes(ctx context.Context, viewer *core.Viewer, key core.RatingKey) ([]core.Title, bool, error) {
	if key.Kind() != core.KindShow && key.Kind() != core.KindSeason {
		return nil, false, core.ErrNotFound
	}
	lists, err := s.localEpisodesMany(ctx, viewer, []core.RatingKey{key})
	if err != nil {
		return nil, false, err
	}
	list := lists[key]
	return list.Items, list.Complete, nil
}

func (s *Service) Children(ctx context.Context, viewer *core.Viewer, device core.Device, key core.RatingKey, q frontend.ItemQuery) (core.Page, error) {
	ctx = s.NoProviderWait(ctx)
	ctx = core.WithCatalogViewer(ctx, viewer)
	if q.StartAt != 0 && q.AdjacentTo != 0 {
		return core.Page{}, errors.New("experience: incompatible item anchors")
	}
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return core.Page{}, err
	}
	if key.IsPluginKey() {
		if q.FilterByProviderIDs {
			return emptyProviderIDPage(q)
		}
		return s.pluginChildren(ctx, v, key, q)
	}
	if s.IsLocalPersonalKey(key) {
		return s.localPersonalChildren(ctx, v, key, q)
	}
	if key.Kind() == core.KindCollection || key.Kind() == core.KindSmart || key.Kind() == core.KindPlaylist {
		storedFranchises, hasStoredFranchises := s.d.Franchises.(interface {
			DetailCollection(context.Context, *core.User, int64) (string, []core.Title, error)
		})
		detailFranchise := hasStoredFranchises && q.MediaBrowserTypes && key.Kind() == core.KindCollection && q.Sort == "" && !q.Desc
		if key.Kind() != core.KindPlaylist {
			ctx = core.WithPublishedCollectionReads(core.WithPublishedAvailability(ctx))
		}
		if key.Kind() != core.KindPlaylist && !detailFranchise {
			if _, page, handled, err := s.indexedCollectionSort(ctx, v, key, q, core.Filter{}); handled {
				return page, err
			}
		}
		var items []core.Title
		var entries []frontend.PlaylistEntry
		if key.Kind() == core.KindPlaylist {
			if page, ok, err := s.indexedStoredPlaylist(ctx, v, key, q); ok || err != nil {
				return page, err
			}
			p, err := s.ownedPlaylist(ctx, v, key)
			if err != nil {
				return core.Page{}, err
			}
			contents, err := s.playlistContents(ctx, v, p)
			if err != nil {
				return core.Page{}, err
			}
			items = make([]core.Title, 0, len(contents.Entries))
			entries = contents.Entries
			for _, entry := range contents.Entries {
				items = append(items, entry.Title)
			}
		} else if detailFranchise {
			ctx = core.WithDetailCollectionPolicy(ctx)
			if _, err = s.visibleCollection(ctx, v, key); err == nil {
				_, items, err = storedFranchises.DetailCollection(ctx, v, key.TMDB())
				items = s.d.Visibility.TitlesAllowedContext(ctx, v, items)
			}
		} else {
			var collection *core.Collection
			collection, err = s.visibleCollection(ctx, v, key)
			if err == nil {
				items, err = s.collectionItemsFor(ctx, v, key, collection.Upcoming)
			}
		}
		if err != nil {
			return core.Page{}, err
		}
		var providerKeySet map[core.RatingKey]bool
		if q.FilterByProviderIDs {
			allowedTypes := intersectRequestedTypes([]core.MediaType{core.TypeMovie, core.TypeShow, core.TypeSeason, core.TypeEpisode}, q)
			matchedKeys, kerr := s.resolveProviderIDKeys(ctx, q.ProviderIDs, allowedTypes)
			if kerr != nil {
				return core.Page{}, kerr
			}
			providerKeySet = make(map[core.RatingKey]bool, len(matchedKeys))
			for _, mk := range matchedKeys {
				providerKeySet[mk] = true
			}
		}
		check := q
		check.FilterByProviderIDs = false
		check.ProviderIDs = nil
		candidates := make([]core.Title, 0, len(items))
		entryIndexes := make(map[core.RatingKey][]int)
		for idx, title := range items {
			if q.FilterByProviderIDs && !providerKeySet[title.Key] && !titleMatchesProviderIDs(title, q.ProviderIDs) {
				continue
			}
			candidates = append(candidates, title)
			if entries != nil {
				entryIndexes[title.Key] = append(entryIndexes[title.Key], idx)
			}
		}
		items, err = s.filterTitleCandidates(ctx, v, candidates, check)
		if err != nil {
			return core.Page{}, err
		}
		if entries != nil {
			err = s.sortTitles(ctx, items, q)
		} else if detailFranchise {
			core.SortDetailCollection(items)
		} else {
			err = s.sortCollectionTitles(ctx, v, items, q)
		}
		if err != nil {
			return core.Page{}, err
		}
		start, end, total, err := titlePageBounds(items, q)
		if err != nil {
			return core.Page{}, err
		}
		page := core.Page{Items: items[start:end], Total: total}
		if entries != nil {
			page.PlaylistOccurrences = make([]int, 0, end-start)
			page.PlaylistItemIDs = make([]int64, 0, end-start)
			// Sorting is stable, and all occurrences of a title share the
			// same sort and filter values. Consume them before paging.
			for index, title := range items[:end] {
				indexes := entryIndexes[title.Key]
				if index >= start {
					entry := entries[indexes[0]]
					page.PlaylistOccurrences = append(page.PlaylistOccurrences, entry.Occurrence)
					page.PlaylistItemIDs = append(page.PlaylistItemIDs, entry.StorageID)
				}
				entryIndexes[title.Key] = indexes[1:]
			}
		}
		return page, nil
	}
	if key.Kind() == core.KindShow || key.Kind() == core.KindSeason {
		ctx = core.WithDirectLookup(ctx)
	}
	if key.Kind() == core.KindShow {
		ctx = core.WithColdDetail(ctx, key)
	}

	if key.Kind() == core.KindShow && q.Recursive && q.Season == nil && !q.FilterByProviderIDs && !q.Resumable && q.Watched == nil && q.Favorite == nil {
		ctx = core.WithCompleteEpisodeList(ctx, key)
	}

	parent, err := s.item(ctx, v, key)
	if err != nil {
		return core.Page{}, err
	}
	if q.FilterByProviderIDs {
		return s.providerIDChildren(ctx, v, key, q)
	}
	arrSources := s.arrChildSources(ctx, v, parent, q.Filter.CatalogueSources)
	var items []core.Title
	if len(arrSources) > 0 {
		// Give the ordinary metadata reader a chance to populate the mirror.
		// Its release-gated result is replaced by the Arr membership query.
		if q.Recursive && parent.Type == core.TypeShow && s.d.Grandchildren != nil {
			_, _ = s.d.Grandchildren(ctx, v, key)
		} else if s.d.Children != nil {
			_, _ = s.d.Children(ctx, v, key)
		}
		items, err = s.d.ArrChildren(ctx, *parent, q.Recursive, arrSources)
	} else if page, handled, pageErr := s.pagedSeason(ctx, v, key, q); handled || pageErr != nil {
		// pageErr, not err: the branches below assign the outer err.
		return page, pageErr
	} else if page, ok, pageErr := s.indexedParentEpisodes(ctx, v, parent, q); pageErr != nil ||
		(ok && (!core.CompleteEpisodeList(ctx, key) || page.Total > 0 || len(page.Items) > 0)) {
		return page, pageErr
	} else if q.Recursive && key.Kind() == core.KindShow {
		if page, ok, err := s.favoriteEpisodePage(ctx, v, &Library{Type: core.TypeShow}, key, q); err != nil {
			return core.Page{}, err
		} else if ok {
			return page, nil
		}
		if page, ok, err := s.favoriteRecursivePage(ctx, v, &Library{Type: core.TypeShow}, parent, q); err != nil {
			return core.Page{}, err
		} else if ok {
			return page, nil
		}
		if page, ok, err := s.playedEpisodePage(ctx, v, &Library{Type: core.TypeShow}, key, q); err != nil {
			return core.Page{}, err
		} else if ok {
			return page, nil
		}
		seasonHandled := false
		if q.Season != nil && s.d.SeasonEpisodes != nil {
			// Read the requested season before applying filters and anchors.
			// Other seasons may still be publishing.
			var seasonPage core.Page
			seasonPage, seasonHandled, err = s.d.SeasonEpisodes(ctx, v, key, *q.Season, 0, 0)
			if errors.Is(err, core.ErrNotFound) {
				seasonHandled, err = true, nil
			}
			items = seasonPage.Items
		}
		if !seasonHandled && err == nil {
			if s.d.Grandchildren == nil {
				return core.Page{}, errors.New("experience: recursive children unavailable")
			}
			items, err = s.d.Grandchildren(ctx, v, key)
		}
	} else {
		items, err = s.d.Children(ctx, v, key)
	}
	if err != nil {
		return core.Page{}, err
	}
	var admitted map[core.RatingKey]bool
	visible := s.visible
	if len(arrSources) > 0 {
		items = s.d.Visibility.Listed(core.WithCatalogViewer(ctx, v), items)
		visible = withoutSectionCheck(s.d.Visibility).Playable
		if s.d.StepAside != nil {
			items = s.d.StepAside.FilterAvailable(core.WithCatalogViewer(ctx, v), items)
		}
	} else if s.d.Protocol == "jellyfin" || s.d.Protocol == "emby" {
		// Use the same batched visibility proof as the indexed season page.
		// Keep the original ordering so waiting episodes can fill their slots.
		shown, err := s.visibleCandidates(s.preparePageVisibility(ctx, v, items), v, items)
		if err != nil {
			return core.Page{}, err
		}
		admitted = make(map[core.RatingKey]bool, len(shown))
		for _, title := range shown {
			admitted[title.Key] = true
		}
		visible = func(_ context.Context, _ *core.User, item *core.Title) bool {
			return admitted[item.Key]
		}
	}
	var waiting map[core.RatingKey]core.Title
	if len(arrSources) == 0 && episodePlaceholderQuery(parent, q) && (admitted == nil || len(admitted) < len(items)) {
		waiting = s.waitingEpisodes(ctx, v, items)
	}
	out := make([]core.Title, 0, len(items))
	for i := range items {
		item := items[i]
		if !visible(ctx, v, &item) {
			var ok bool
			item, ok = waiting[item.Key]
			if !ok {
				continue
			}
		}
		out = append(out, item)
	}
	out, err = s.filterTitleCandidates(ctx, v, out, q)
	if err != nil {
		return core.Page{}, err
	}
	if len(arrSources) == 0 {
		out, err = s.appendScheduled(ctx, v, parent, out, q)
		if err != nil {
			return core.Page{}, err
		}
	}
	if err := s.sortTitles(ctx, out, q); err != nil {
		return core.Page{}, err
	}
	if q.AdjacentTo != 0 {
		return adjacentTitles(out, q)
	}
	if q.StartAt != 0 {
		return startingTitles(out, q)
	}
	total := len(out)
	start := min(max(q.Offset, 0), total)
	end := total
	if q.Limit > 0 {
		end = start + min(q.Limit, total-start)
	}
	return core.Page{Items: out[start:end], Total: total, TotalExact: q.Sort == core.SortEpisodeSequence}, nil
}

// maxRootWindow bounds the prefix read from each library before merging.
const maxRootWindow = 4000

// rootWindow answers a bounded page across every library (Swiftfin's and
// Infuse's cross-library "Recently Added"): each library returns only its
// own requested prefix up to maxRootWindow, from its indexed page. Merging
// those prefixes gives the first maxRootWindow results in the requested order.
func (s *Service) rootWindow(ctx context.Context, v *core.User, device core.Device, q frontend.ItemQuery) (core.Page, error) {
	// Some plugins and custom policies do not have a shared SQL predicate.
	// For the same Movie/Series request shape, count unique keys in batches
	// and retain just the requested prefix for sorting.
	scanUnique := s.d.BrowseTitleUnion != nil && recursiveRootTitleQuery(q)
	if !scanUnique && q.IndexedOnly && q.Offset >= maxRootWindow {
		return core.Page{}, core.ErrNotAvailable
	}
	inner := q
	inner.Offset = 0
	byTime := q.Sort.IsLastViewed() || q.Sort == core.SortUpdated
	if byTime {
		inner.After = 0
	}
	if scanUnique || (indexedEpisodeQuery(q) && s.d.StoredEpisodes.HiddenSpecials != nil) {
		_, inner.Limit = paging.Bounds(int(^uint(0)>>1), q.Offset, q.Limit)
	} else {
		_, inner.Limit = paging.Bounds(maxRootWindow, q.Offset, q.Limit)
	}
	all := []core.Title{}
	var prefixes []browseTimePrefix
	total, exact := 0, true
	types := map[core.MediaType]bool{}
	add := func(source string, page core.Page, typ core.MediaType) {
		if byTime {
			if len(page.Items) > 0 {
				prefixes = append(prefixes, browseTimePrefix{source: source, items: page.Items})
			}
		} else {
			all = append(all, page.Items...)
		}
		total += page.Total
		// The same title can belong to several libraries of the same
		// media type. Their sum is an estimate unless those sets are disjoint.
		exact = exact && page.TotalExact && (!types[typ] || page.Total == 0)
		types[typ] = types[typ] || page.Total > 0
	}
	read := func(view string, query frontend.ItemQuery) (core.Page, error) {
		page, err := s.LibraryItems(ctx, v, device, view, query)
		movieEpisodeMerge := indexedEpisodeQuery(q) && len(query.Types) == 1 && query.Types[0] == core.TypeMovie
		if err != nil || (!byTime && !movieEpisodeMerge) {
			return page, err
		}
		for n := len(page.Items); n >= 500 && len(page.Items) < query.Limit &&
			(!page.TotalExact || len(page.Items) < page.Total); {
			next := query
			next.Offset, next.Limit, next.NoTotal, next.CheapTotal = len(page.Items), query.Limit-len(page.Items), true, false
			chunk, err := s.LibraryItems(ctx, v, device, view, next)
			if err != nil {
				return core.Page{}, err
			}
			page.Items = append(page.Items, chunk.Items...)
			n = len(chunk.Items)
		}
		if !page.TotalExact {
			page.Total = max(page.Total, len(page.Items))
		}
		return page, nil
	}
	var seen map[core.RatingKey]bool
	if scanUnique {
		seen = make(map[core.RatingKey]bool)
	}
	collect := func(view string, typ core.MediaType, query frontend.ItemQuery, plugin bool) error {
		if !scanUnique {
			page, err := read(view, query)
			if err == nil {
				add(view, page, typ)
			}
			return err
		}
		addBatch := func(items []core.Title) error {
			var err error
			all, err = s.extendRootTitleWindow(ctx, q, all, items, seen, inner.Limit)
			return err
		}
		if plugin {
			lib, _, err := s.browseLibraryScope(ctx, v, view)
			if err != nil {
				return err
			}
			return s.scanRootPluginTitlePages(ctx, v, lib, s.rootPluginLibraryQuery(ctx, lib, query), addBatch)
		}
		// These catalogue requests name only library roots. Disable
		// recursion so the policy fallback keeps just its requested batch.
		query.Recursive = false
		return scanRootTitlePages(query, func(probe frontend.ItemQuery) (core.Page, error) {
			return s.LibraryItems(ctx, v, device, view, probe)
		}, addBatch)
	}
	type rootSource struct {
		id        string
		typ       core.MediaType
		query     frontend.ItemQuery
		catalogue bool
		plugin    bool
	}
	var sources []rootSource
	if s.d.PluginLibraries != nil {
		views, err := s.storedViews(ctx, v)
		if err != nil {
			return core.Page{}, err
		}
		for _, view := range s.globalSearchViews(ctx, views, q.Filter.Query) {
			if q.IndexedOnly && ((q.CatalogueOnly && view.PluginID != "") || (len(q.UnservedTypes) != 0 && view.PluginID == "") ||
				(view.PluginID != "" && q.Filter.Group != nil)) {
				continue
			}
			libQuery := inner
			if view.KindKey == "" && len(q.Types) > 0 {
				libQuery.Types = nil
				for _, typ := range q.Types {
					if view.Type == "" && (typ == core.TypeMovie || typ == core.TypeShow || typ == core.TypeSeason || typ == core.TypeEpisode) {
						libQuery.Types = append(libQuery.Types, typ)
					} else if typ == view.Type || (view.Type == core.TypeShow && (typ == core.TypeSeason || typ == core.TypeEpisode)) {
						libQuery.Types = append(libQuery.Types, typ)
					}
				}
				if len(libQuery.Types) == 0 {
					continue
				}
			}
			sources = append(sources, rootSource{view.ID, view.Type, libQuery, view.PluginID == "" && view.KindKey == "", view.KindKey != ""})
		}
	} else {
		for _, lib := range s.libraries() {
			if !SectionAllowed(v, lib.ID) {
				continue
			}
			// Ask each library only for the requested types it can hold, so its
			// page is one indexed catalogue page.
			libQuery := inner
			if len(q.Types) > 0 {
				libQuery.Types = nil
				for _, typ := range q.Types {
					if lib.Type == "" && (typ == core.TypeMovie || typ == core.TypeShow || typ == core.TypeSeason || typ == core.TypeEpisode) {
						libQuery.Types = append(libQuery.Types, typ)
					} else if typ == lib.Type || (lib.Type == core.TypeShow && (typ == core.TypeSeason || typ == core.TypeEpisode)) {
						libQuery.Types = append(libQuery.Types, typ)
					}
				}
				if len(libQuery.Types) == 0 {
					continue
				}
			}
			sources = append(sources, rootSource{strconv.Itoa(lib.ID), lib.Type, libQuery, true, false})
		}
	}
	// With one catalogue source and a matching sort, the source's window
	// is the root window. Send the absolute offset so the stored episode
	// reader can seek instead of returning the whole prefix to Go.
	directOrder := byTime || q.Sort == core.SortKey || q.Sort == core.SortTitle ||
		q.Sort == core.SortEpisodeSequence || q.Sort == core.SortReleased || q.Sort == core.SortPopularity && q.Desc
	if !scanUnique && len(sources) == 1 && sources[0].catalogue && directOrder && q.MediaBrowserTypes &&
		q.Recursive && len(q.Types) == 1 && q.Types[0] == core.TypeEpisode &&
		indexedEpisodeQuery(q) && s.d.StoredEpisodes.HiddenSpecials != nil {
		source := sources[0]
		source.query.Offset, source.query.Limit = q.Offset, q.Limit
		page, err := s.LibraryItems(ctx, v, device, source.id, source.query)
		page.TotalExact = q.IndexedOnly && page.TotalExact
		return page, err
	}
	if q.SeekOnly {
		return core.Page{}, core.ErrLibraryPageUnavailable
	}
	for _, source := range sources {
		if err := collect(source.id, source.typ, source.query, source.plugin); err != nil {
			return core.Page{}, err
		}
	}
	if scanUnique {
		start, end := paging.Bounds(len(all), q.Offset, q.Limit)
		return core.Page{Items: all[start:end], Total: len(seen), TotalExact: true}, nil
	}
	if byTime {
		all = mergeBrowseTimePrefixes(prefixes, q, inner.Limit)
	} else {
		all = uniqueBrowseTitles(all)
	}
	if !byTime {
		if err := s.sortTitles(ctx, all, q); err != nil {
			return core.Page{}, err
		}
	}
	start, end := paging.Bounds(min(len(all), inner.Limit), q.Offset, q.Limit)
	return core.Page{Items: all[start:end], Total: total, TotalExact: q.IndexedOnly && exact}, nil
}

func uniqueBrowseTitles(items []core.Title) []core.Title {
	seen := make(map[core.RatingKey]bool, len(items))
	return slices.DeleteFunc(items, func(title core.Title) bool {
		duplicate := seen[title.Key]
		seen[title.Key] = true
		return duplicate
	})
}

func (s *Service) Search(ctx context.Context, viewer *core.Viewer, device core.Device, query string, q frontend.ItemQuery) (frontend.SearchPage, error) {
	// Client search reads the published gate. Matching and publishing new
	// release evidence belongs to the availability workers.
	ctx = core.WithPublishedAvailability(core.WithLocalResponse(ctx))
	page, _, err := s.search(ctx, viewer, device, query, q, false)
	return page, err
}

// search is Search; unified leaves descriptive (AI) results to the caller
// (UnifiedSearch) and reports whether the results hold a confident match:
// a title, franchise or person the query names, in the catalogue or a
// plugin library.
func (s *Service) search(ctx context.Context, viewer *core.Viewer, device core.Device, query string, q frontend.ItemQuery, unified bool) (outPage frontend.SearchPage, outConfident bool, outErr error) {
	ctx = globalSearchMemo(core.WithCatalogViewer(core.WithExplicitSearch(s.NoProviderWait(ctx)), viewer))
	if core.SearchClientFrom(ctx) == "" && device.ID != "" {
		ctx = core.WithSearchClient(ctx, device.ID)
	}
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return frontend.SearchPage{}, false, err
	}
	// A newer query from this viewer's client (the next keystroke) cancels
	// this search and drops the remote lookups only it still wanted.
	ctx, leave := s.searchTurns.EnterSearch(ctx, v.ID, core.SearchClientFrom(ctx), query)
	defer leave()
	defer func() {
		if outErr != nil && core.SearchWasSuperseded(ctx) {
			// The viewer typed on: answer empty, never an error a client
			// might retry (the retry would supersede the newer search).
			outPage, outConfident, outErr = frontend.SearchPage{Page: core.Page{Items: []core.Title{}}, Continuation: frontend.ContinuationExhausted}, false, nil
		}
	}()
	return s.searchJoiningLive(ctx, func(ctx context.Context) (frontend.SearchPage, bool, error) {
		return s.searchOnce(ctx, v, query, q, unified)
	})
}

// searchOnce reads one pass within the caller's search turn.
func (s *Service) searchOnce(ctx context.Context, v *core.User, query string, q frontend.ItemQuery, unified bool) (frontend.SearchPage, bool, error) {
	var err error
	if !s.requestedTypesServable(ctx, v, q) {
		return searchWindowPage(query, nil, q, false, true), false, nil
	}

	if q.Limit <= 0 {
		q.Limit = 50
	}
	indexed, err := s.storedSearch(ctx)
	if err != nil {
		return frontend.SearchPage{}, false, err
	}
	var scope core.Library
	var scopeType core.MediaType
	if q.SearchView != "" {
		scope, scopeType, err = s.browseLibraryScope(ctx, v, q.SearchView)
		if err != nil {
			return frontend.SearchPage{}, false, err
		}
		if scope.IsPluginBacked() {
			sub := s.sanitizePluginLibraryQuery(ctx, scope, q)
			if indexed {
				return s.searchStoredPage(ctx, v, query, sub.Types, scope, sub, unified)
			}
			return s.searchPluginLibraryPage(ctx, v, scope, query, sub)
		}
		filter := s.libraryBrowseFilter(ctx, v, scope, core.Filter{})
		if scope.Source == core.LibraryCollection && scope.CollectionID <= 0 {
			filter.IncludeKeys = []core.RatingKey{}
		}
		if scope.ArrBacked() || scope.FolderOnly() {
			filter.MaxContentRating = v.MaxContentRating
			ctx = core.WithLibraryVisibilityScope(ctx, filter)
		}
		ctx = core.WithSearchLibraryFilter(core.WithScopedSearch(ctx), filter)
	}
	var types []core.MediaType
	show := false
	seenType := make(map[core.MediaType]bool)
	if s.d.PluginLibraries != nil {
		libs, err := s.d.PluginLibraries.Libraries(ctx)
		if err != nil {
			return frontend.SearchPage{}, false, err
		}
		addViewType := func(vt core.MediaType) {
			if vt == "" {
				for _, mt := range []core.MediaType{core.TypeMovie, core.TypeShow} {
					if !seenType[mt] {
						seenType[mt] = true
						types = append(types, mt)
					}
				}
				show = true
				return
			}
			if !seenType[vt] {
				seenType[vt] = true
				types = append(types, vt)
			}
			if vt == core.TypeShow {
				show = true
			}
		}
		for _, lib := range libs {
			if lib.IsPluginBacked() || !v.AllowsLibrary(lib.ID) {
				continue
			}
			typ, _, published := s.publishedLibrary(ctx, lib)
			if !published {
				continue
			}
			addViewType(typ)
		}
	} else {
		for _, lib := range s.libraries() {
			if SectionAllowed(v, lib.ID) {
				if lib.Type == "" {
					types = append(types, core.TypeMovie, core.TypeShow)
					show = true
				} else {
					types = append(types, lib.Type)
					if lib.Type == core.TypeShow {
						show = true
					}
				}
			}
		}
	}
	// Season and episode titles are keyword hits inside a show library.
	if show {
		types = append(types, core.TypeSeason, core.TypeEpisode)
	}
	if q.SearchView != "" && scopeType != "" {
		types = slices.DeleteFunc(types, func(typ core.MediaType) bool { return !searchScopeType(scopeType, typ) })
	}
	// Apply the requested media types before the catalogue chooses and
	// hydrates its candidate window. Filtering only afterwards wastes that
	// window on other libraries and can crowd out valid results.
	if len(q.Types) > 0 || len(q.UnservedTypes) > 0 || len(q.ExcludedTypes) > 0 {
		filtered := types[:0]
		for _, typ := range types {
			if (len(q.Types) == 0 && len(q.UnservedTypes) == 0 || containsMediaType(q.Types, typ)) && !containsMediaType(q.ExcludedTypes, typ) {
				filtered = append(filtered, typ)
			}
		}
		types = filtered
	}
	if indexed {
		return s.searchStoredPage(ctx, v, query, types, scope, q, unified)
	}
	// Until the stored search is ready, every page ranks its candidates again,
	// and more candidates can put other titles first. All pages cut the same
	// 1,000, or the next page repeats some titles and leaves others out.
	window, widen := 1000, false
	if core.SearchLocalOnly(ctx) && core.SearchSummaryFacts(ctx) {
		window, widen = 100, true // The local typeahead generation reserves a few extra candidates.
		if core.IsShortSearch(query) && q.Sort == "" && v.IsOwner {
			// Reserve one card page beyond the retained generation for filtering.
			window = q.Limit + frontend.TypeAheadMaxCards
		}
	}
	// The window is ranked and filtered here, so the catalogue returns it
	// as rows with the facts the filters read; only the page is read in full.
	ctx, pending := core.WithSearchPending(ctx)

	externalID := catalog.IsExternalTitleSearch(query)
	personID := catalog.IsPersonIDSearch(query)
	if personID {
		window, widen = catalog.PersonSearchCandidateLimit, true
		ctx = catalog.WithPersonSearchCandidates(ctx)
	}
	readCtx := ctx
	findCtx, cand := readCtx, s.searchCandidates(ctx, v, q)
	if cand != nil {
		findCtx = core.WithSearchCandidates(findCtx, cand)
	}
	// Silo's catalogue requests carry no submitted-search signal. Give a
	// longer query a small provider allowance on a cold miss.
	if s.d.Protocol == "silo" && !core.IsShortSearch(query) {
		findCtx = core.WithColdSearch(findCtx)
	}
	// Plugin libraries are searched alongside the catalogue, never after
	// it, and never wait on a plugin's remote catalogue: what a plugin is
	// still fetching arrives on the next ask (SearchPage.Pending).
	type pluginRead struct {
		items []core.Title
		best  float64
		err   error
	}
	var plugins <-chan pluginRead
	if !externalID && q.SearchView == "" {
		pluginQuery, pluginWindow := q, window
		plugins = frontend.StartSearchRead(readCtx, func(ctx context.Context) pluginRead {
			items, best, err := s.pluginSearchItems(ctx, v, query, pluginQuery, pluginWindow)
			return pluginRead{items, best, err}
		})
	}
	var localMovies <-chan pluginRead
	if q.SearchView == "" && containsMediaType(types, core.TypeMovie) && s.d.LocalMovieSearchMemberships != nil {
		localWindow := window
		localMovies = frontend.StartSearchRead(readCtx, func(ctx context.Context) pluginRead {
			items, err := s.searchLocalMovies(ctx, v, query, q, localWindow)
			return pluginRead{items: items, err: err}
		})
	}
	var items []core.Title
	if len(types) > 0 && s.d.Search.Catalog != nil {
		search := s.d.Search
		if s.d.PluginLibraries != nil {
			// The first shelf of this media type is not an access verdict.
			// Authorize the candidates against all allowed libraries below.
			search.Visibility = withoutSectionCheck(search.Visibility)
		}
		_, prefix := paging.Bounds(math.MaxInt-1, q.Offset, q.Limit)
		target := min(prefix+1, window)
		for fetch := window; ; fetch += min(fetch, math.MaxInt-fetch) {
			candidates, err := search.Find(findCtx, v, query, types, fetch)
			if err != nil {
				return frontend.SearchPage{}, false, err
			}
			exhausted := len(candidates) < fetch
			if q.Filter.MinRating > 0 || q.Filter.MaxRating > 0 {
				// These indexed facts already travelled with the ranked rows.
				// They do not depend on the release or library authorization read.
				candidates = slices.DeleteFunc(candidates, func(title core.Title) bool {
					if title.Key.IsPluginKey() || s.IsLocalPersonalKey(title.Key) {
						return false
					}
					return q.Filter.MinRating > 0 && title.Rating < q.Filter.MinRating ||
						q.Filter.MaxRating > 0 && title.Rating > q.Filter.MaxRating
				})
			}
			candidates, err = s.visibleCandidates(findCtx, v, candidates)
			if err != nil {
				return frontend.SearchPage{}, false, err
			}
			if s.d.Protocol == "vela" && show && q.CatalogueOnly && slices.Equal(q.Types, []core.MediaType{core.TypeShow}) &&
				containsMediaType(types, core.TypeShow) && !externalID {
				parents, err := s.exactEpisodeShows(findCtx, v, query)
				if err != nil {
					return frontend.SearchPage{}, false, err
				}
				candidates = mergeRankedSearchTitles(ctx, parents, candidates)
			}
			items, err = s.filterTitleCandidates(findCtx, v, candidates, q)
			if err != nil {
				return frontend.SearchPage{}, false, err
			}
			if q.SearchView != "" {
				items, err = s.searchScopeItems(findCtx, v, scope, items)
				if err != nil {
					return frontend.SearchPage{}, false, err
				}
			}
			if err := findCtx.Err(); err != nil {
				return frontend.SearchPage{}, false, err
			}
			// Request-level filters are applied after Find's own admission.
			// A full prefix can still leave this page or its witness short.
			if !widen || len(items) >= target || exhausted || externalID || fetch == math.MaxInt {
				window = fetch
				break
			}
		}
	}
	if localMovies != nil {
		local := frontend.ReadSearchResult(readCtx, localMovies)
		if local.err != nil && len(items) == 0 && readCtx.Err() == nil {
			return frontend.SearchPage{}, false, local.err
		}
		seen := make(map[core.RatingKey]bool, len(items))
		for _, item := range items {
			seen[item.Key] = true
		}
		for _, title := range local.items {
			if !seen[title.Key] {
				items = append(items, title)
			}
		}
	}
	var plugin pluginRead
	if plugins != nil {
		plugin = frontend.ReadSearchResult(readCtx, plugins)
	}
	if plugin.err != nil && len(items) == 0 && ctx.Err() == nil {
		return frontend.SearchPage{}, false, plugin.err
	}
	items = mergeKeywordSearch(ctx, query, items, plugin.items)
	confident := plugin.best >= pluginNamedScore || namesTitle(query, items)
	var aiItems []core.Title
	if externalID {
		if !core.SearchOfferWork(ctx) {
			s.ensureSearchGate().supersede(ctx, v, query)
		}
	} else if ds, ok := s.d.Search.Vibe.Source.(core.DescriptiveSearcher); ok && s.d.Protocol != "vela" && !unified {
		if confident || !IsDescriptiveQuery(query, items, ds.DescriptiveSearchAvailable()) || len(types) == 0 {
			s.ensureSearchGate().supersede(ctx, v, query)
		} else {
			search := s.d.Search
			search.gate = s.ensureSearchGate()
			_, aiRaw, handled, err := search.resolveDescriptive(readCtx, v, query, types, false, false)
			if err != nil && readCtx.Err() == nil {
				return frontend.SearchPage{}, false, err
			}
			if handled && len(aiRaw) > 0 {
				allowed, e := s.visibleCandidates(ctx, v, aiRaw)
				if e != nil {
					return frontend.SearchPage{}, false, e
				}
				aiItems, e = s.filterTitleCandidates(ctx, v, allowed, q)
				if e != nil {
					return frontend.SearchPage{}, false, e
				}
			}
		}
	} else if !unified && s.d.Protocol != "vela" && len(items) == 0 && len(types) > 0 && !core.IsShortSearch(query) {
		// Vela asks for description matches itself (mode "descriptive", or
		// one list with mode "auto"): its title search never returns them.
		items, err = s.vibeMembers(ctx, v, query, q)
		if err != nil {
			return frontend.SearchPage{}, false, err
		}
		if q.SearchView != "" {
			items = slices.DeleteFunc(items, func(t core.Title) bool { return !searchScopeType(scopeType, t.Type) })
			items, err = s.searchScopeItems(ctx, v, scope, items)
			if err != nil {
				return frontend.SearchPage{}, false, err
			}
		}
	}
	if q.SearchView != "" {
		aiItems = slices.DeleteFunc(aiItems, func(t core.Title) bool { return !searchScopeType(scopeType, t.Type) })
		aiItems, err = s.searchScopeItems(ctx, v, scope, aiItems)
		if err != nil {
			return frontend.SearchPage{}, false, err
		}
	}
	if err = s.sortTitles(ctx, items, q); err != nil {
		return frontend.SearchPage{}, false, err
	}
	if !externalID {
		catalog.RankTitleNames(query, items)
	}
	aiItems = s.GlobalSearchTitles(ctx, aiItems)
	if len(aiItems) > 0 {
		if err = s.sortTitles(ctx, aiItems, q); err != nil {
			return frontend.SearchPage{}, false, err
		}
	}
	if personID {
		window = min(window, catalog.PersonSearchLimit)
	}
	items = mergeAIAndKeyword(aiItems, items)
	if len(items) > window {
		items = items[:window]
	}
	result := searchWindowPage(query, items, q, pending.Pending(), false)
	page := result.Page.Items
	findCtx = core.WithSearchCandidates(ctx, cand)
	// A summary search (Stremio) shows the rows as they are.
	if cand != nil && !core.SearchSummaryFacts(ctx) && len(page) > 0 {
		hasPlugin := false
		var tmdbSub []core.Title
		for _, item := range page {
			if item.Key.IsPluginKey() {
				hasPlugin = true
			} else {
				tmdbSub = append(tmdbSub, item)
			}
		}
		if !hasPlugin {
			full, err := s.d.Search.Details(findCtx, page)
			if err != nil {
				return frontend.SearchPage{}, false, err
			}
			page = full
		} else if len(tmdbSub) > 0 {
			fullSub, err := s.d.Search.Details(findCtx, tmdbSub)
			if err != nil {
				return frontend.SearchPage{}, false, err
			}
			byKey := make(map[core.RatingKey]core.Title, len(fullSub))
			for _, t := range fullSub {
				byKey[t.Key] = t
			}
			merged := make([]core.Title, len(page))
			for i, item := range page {
				if full, ok := byKey[item.Key]; ok {
					merged[i] = full
				} else {
					merged[i] = item
				}
			}
			page = merged
		}
	}
	result.Page.Items = page
	return result, confident, nil
}

// searchCandidates is the candidate window a search asks the catalogue for
// (core.SearchCandidates): every fact the viewer's policy and q's filters
// read beyond a title's row, and the titles availability judges in full.
// Nil, for full results, when a filter reads credits, the sort is by the
// date added (a full title derives it from its release dates), or the
// catalogue or availability cannot say.
func (s *Service) searchCandidates(ctx context.Context, v *core.User, q frontend.ItemQuery) *core.SearchCandidates {
	if s.d.Search.Details == nil || q.Filter.Person != 0 || len(q.Filter.Credits) > 0 || q.Sort == core.SortAdded {
		return nil
	}
	detail, ok := s.d.Visibility.FactJudge(ctx)
	if !ok {
		return nil
	}
	facts := s.d.Visibility.TitleFacts(v)
	if len(q.Filter.Genres) > 0 || len(q.Filter.ExcludeGenres) > 0 {
		facts |= core.FactGenres
	}
	if len(q.Filter.Countries) > 0 || len(q.Filter.ExcludeCountries) > 0 {
		facts |= core.FactCountries
	}
	if q.Filter.Studio != "" || len(q.Filter.Studios) > 0 || len(q.Filter.StudioFilters) > 0 {
		facts |= core.FactStudios
	}
	return &core.SearchCandidates{Facts: facts, Detail: detail}
}
func (s *Service) UserData(ctx context.Context, viewer *core.Viewer, keys []core.RatingKey) (map[core.RatingKey]core.WatchStatus, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return nil, err
	}
	facts, batched := s.d.State.(pageUserData)
	// The batched read takes favourites from the stored set; a viewer whose
	// favourites are answered elsewhere reads them through IsFavoriteMany.
	if batched && s.d.FavoritesElsewhere != nil && s.d.FavoritesElsewhere(ctx, v) {
		batched = false
	}
	if batched && frontend.RankedLibraryCards(ctx, v.ID, keys) {
		return s.rankedLibraryCardUserData(ctx, v, facts, keys)
	}
	if s.d.ResolveTitleAliases != nil {
		redirects, err := s.d.ResolveTitleAliases(ctx, keys)
		if err != nil {
			return nil, err
		}
		if len(redirects) != 0 {
			resolved := slices.Clone(keys)
			for i, key := range resolved {
				if canonical := redirects[key]; canonical != 0 {
					resolved[i] = canonical
				}
			}
			data, err := s.userDataForKeys(ctx, v, resolved, facts, batched)
			if err != nil {
				return nil, err
			}
			result := make(map[core.RatingKey]core.WatchStatus, len(keys))
			for i, key := range keys {
				if status, ok := data[resolved[i]]; ok {
					status.Key = key
					result[key] = status
				}
			}
			return result, nil
		}
	}
	return s.userDataForKeys(ctx, v, keys, facts, batched)
}

func (s *Service) userDataForKeys(ctx context.Context, v *core.User, keys []core.RatingKey, facts pageUserData, batched bool) (map[core.RatingKey]core.WatchStatus, error) {
	allowed, err := s.userDataAllowedKeys(ctx, v, keys)
	if err != nil {
		return nil, err
	}
	if batched {
		data, err := facts.PageUserData(ctx, v.ID, allowed)
		if err != nil {
			return nil, err
		}
		for _, key := range allowed {
			status := data[key]
			status.Key = key
			data[key] = status
		}
		return data, nil
	}
	data, err := s.d.State.GetMany(ctx, v.ID, allowed)
	if err != nil {
		return nil, err
	}
	filtered := make(map[core.RatingKey]core.WatchStatus, len(allowed))
	for _, key := range allowed {
		status := data[key]
		status.Key = key
		filtered[key] = status
	}
	data = filtered
	if err := s.fillFavorites(ctx, v, allowed, data); err != nil {
		return nil, err
	}
	if err := s.fillNotInterested(ctx, v, allowed, data); err != nil {
		return nil, err
	}
	if err := s.fillWatchlist(ctx, v, allowed, data); err != nil {
		return nil, err
	}
	return data, nil
}

func (s *Service) userDataAllowedKeys(ctx context.Context, v *core.User, keys []core.RatingKey) ([]core.RatingKey, error) {
	allowed := make([]core.RatingKey, 0, len(keys))
	var pluginKeys, personalKeys, tmdbKeys []core.RatingKey
	// A list may already have authorized these same keys in this request.
	// Reuse only verdicts belonging to this active viewer.
	tmdbAllowed := map[core.RatingKey]bool{}
	known := map[core.RatingKey]bool{}
	if memo := frontend.RequestMemoFrom(ctx); memo != nil {
		memo.Mu.Lock()
		if memo.Viewer != nil && memo.Viewer.ID == v.ID {
			for _, key := range keys {
				if !key.IsPluginKey() && !s.IsLocalPersonalKey(key) {
					if yes, ok := memo.Visible[key]; ok {
						known[key] = true
						tmdbAllowed[key] = yes
					}
				}
			}
		}
		memo.Mu.Unlock()
	}
	for _, k := range keys {
		if k.IsPluginKey() {
			pluginKeys = append(pluginKeys, k)
		} else if s.IsLocalPersonalKey(k) {
			personalKeys = append(personalKeys, k)
		} else if !known[k] {
			tmdbKeys = append(tmdbKeys, k)
		}
	}
	var pluginAllowed map[core.RatingKey]bool
	if len(pluginKeys) > 0 && s.d.PluginLibraries != nil {
		views, err := s.d.PluginLibraries.ItemsMany(ctx, pluginKeys)
		if err != nil {
			return nil, err
		}
		pluginAllowed = s.allowedPluginViews(ctx, v, views, nil)
	}
	var personalAllowed map[core.RatingKey]bool
	if len(personalKeys) > 0 && s.d.LocalPersonal != nil {
		items, err := s.d.LocalPersonal.ItemsMany(ctx, v, personalKeys)
		if err != nil {
			return nil, err
		}
		personalAllowed = make(map[core.RatingKey]bool, len(items))
		pubCache := make(map[core.LibraryID]bool, 4)
		for k, item := range items {
			if s.localPersonalItemAllowed(ctx, v, item, pubCache) {
				personalAllowed[k] = true
			}
		}
	}
	if len(tmdbKeys) > 0 {
		if s.d.CachedGetMany != nil {
			// Watch status needs current authorization, not cast, crew or trailers.
			// Keep the full read fallback for sources without visibility rows.
			titles, err := s.visibilityRows(ctx, v, tmdbKeys, 0)
			if err == nil && titles == nil {
				titles, err = s.d.CachedGetMany(ctx, tmdbKeys)
			}
			if err != nil {
				return nil, err
			}
			loaded := make([]core.Title, 0, len(tmdbKeys))
			for _, key := range tmdbKeys {
				title, ok := titles[key]
				if ok && title.Key == key {
					loaded = append(loaded, title)
				}
			}
			// Watch-state authorization runs while rendering browse pages.
			// Read the series policy without triggering a season fill.
			readParents := s.d.ParentTitles
			if _, scoped := core.LibraryVisibilityScope(ctx); !scoped || readParents == nil {
				readParents = s.d.CachedGetMany
				if s.d.VisibilityRows != nil {
					readParents = func(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
						return s.d.VisibilityRows(ctx, keys, core.VisibilityFacts|s.d.Visibility.TitleFacts(v))
					}
				}
			}
			permitted, err := s.allowTitlesWithParents(s.preparePageVisibility(ctx, v, loaded), v, loaded, readParents)
			if err != nil {
				return nil, err
			}
			for _, title := range permitted {
				tmdbAllowed[title.Key] = true
			}
			var unresolved []core.RatingKey
			for _, key := range tmdbKeys {
				if key.Kind() == core.KindMovie && !tmdbAllowed[key] {
					unresolved = append(unresolved, key)
				}
			}
			local, err := s.localMovieTitles(ctx, v, unresolved)
			if err != nil {
				return nil, err
			}
			for key := range local {
				tmdbAllowed[key] = true
			}
		} else {
			for _, key := range tmdbKeys {
				if _, err := s.item(ctx, v, key); err == nil {
					tmdbAllowed[key] = true
				} else if !errors.Is(err, core.ErrNotFound) {
					return nil, err
				}
			}
		}
	}
	for _, key := range keys {
		if key.IsPluginKey() {
			if pluginAllowed[key] {
				allowed = append(allowed, key)
			}
		} else if s.IsLocalPersonalKey(key) {
			if personalAllowed[key] {
				allowed = append(allowed, key)
			}
		} else if tmdbAllowed[key] {
			allowed = append(allowed, key)
		}
	}
	return allowed, nil
}

// The rank already admitted the page to this local library. For card watch
// fields, only nonempty state needs the usual unscoped decision: an empty
// state renders identically whether it was absent or filtered out.
func (s *Service) rankedLibraryCardUserData(ctx context.Context, v *core.User, facts pageUserData, keys []core.RatingKey) (map[core.RatingKey]core.WatchStatus, error) {
	data, err := facts.PageUserData(ctx, v.ID, keys)
	if err != nil {
		return nil, err
	}
	var nonempty []core.RatingKey
	for _, key := range keys {
		status := data[key]
		status.Key = 0
		if status != (core.WatchStatus{}) {
			nonempty = append(nonempty, key)
		}
	}
	if len(nonempty) == 0 {
		return nil, nil
	}
	allowed, err := s.userDataAllowedKeys(ctx, v, nonempty)
	if err != nil {
		return nil, err
	}
	filtered := make(map[core.RatingKey]core.WatchStatus, len(allowed))
	for _, key := range allowed {
		filtered[key] = data[key]
	}
	return filtered, nil
}

func (s *Service) logPluginEnrichError(field string, key core.RatingKey, err error) {
	log := s.d.Log
	if log == nil {
		log = slog.Default()
	}
	log.Warn("plugin item enrichment omitted", "field", field, "key", key, "err", err)
}

func (s *Service) splitPluginKeys(keys []core.RatingKey) (catalog, plugin []core.RatingKey) {
	for _, key := range keys {
		if key.IsPluginKey() || s.IsLocalPersonalKey(key) {
			plugin = append(plugin, key)
		} else {
			catalog = append(catalog, key)
		}
	}
	return catalog, plugin
}

func (s *Service) fillFavorites(ctx context.Context, v *core.User, keys []core.RatingKey, data map[core.RatingKey]core.WatchStatus) error {
	catalogKeys, pluginKeys := s.splitPluginKeys(keys)
	if s.d.IsFavoriteMany != nil {
		if len(catalogKeys) > 0 {
			flags, err := s.d.IsFavoriteMany(ctx, v, catalogKeys)
			if err != nil {
				return err
			}
			for _, key := range catalogKeys {
				status := data[key]
				status.Key = key
				status.IsFavorite = flags[key]
				data[key] = status
			}
		}
		if len(pluginKeys) > 0 {
			flags, err := s.d.IsFavoriteMany(ctx, v, pluginKeys)
			if err != nil {
				s.logPluginEnrichError("favorites", pluginKeys[0], err)
			}
			for _, key := range pluginKeys {
				status := data[key]
				status.Key = key
				if err == nil {
					status.IsFavorite = flags[key]
				}
				data[key] = status
			}
		}
		return nil
	}
	if s.d.IsFavorite == nil {
		return nil
	}
	for _, key := range catalogKeys {
		favorite, err := s.d.IsFavorite(ctx, v, key)
		if err != nil {
			return err
		}
		status := data[key]
		status.Key = key
		status.IsFavorite = favorite
		data[key] = status
	}
	for _, key := range pluginKeys {
		status := data[key]
		status.Key = key
		if favorite, err := s.d.IsFavorite(ctx, v, key); err != nil {
			s.logPluginEnrichError("favorites", key, err)
		} else {
			status.IsFavorite = favorite
		}
		data[key] = status
	}
	return nil
}

func (s *Service) fillNotInterested(ctx context.Context, v *core.User, keys []core.RatingKey, data map[core.RatingKey]core.WatchStatus) error {
	catalogKeys, pluginKeys := s.splitPluginKeys(keys)
	if s.d.IsNotInterestedMany != nil {
		if len(catalogKeys) > 0 {
			flags, err := s.d.IsNotInterestedMany(ctx, v, catalogKeys)
			if err != nil {
				return err
			}
			for _, key := range catalogKeys {
				status := data[key]
				status.IsNotInterested = flags[key]
				data[key] = status
			}
		}
		if len(pluginKeys) > 0 {
			flags, err := s.d.IsNotInterestedMany(ctx, v, pluginKeys)
			if err != nil {
				s.logPluginEnrichError("not_interested", pluginKeys[0], err)
			} else {
				for _, key := range pluginKeys {
					status := data[key]
					status.IsNotInterested = flags[key]
					data[key] = status
				}
			}
		}
		return nil
	}
	if s.d.IsNotInterested == nil {
		return nil
	}
	for _, key := range catalogKeys {
		value, err := s.d.IsNotInterested(ctx, v, key)
		if err != nil {
			return err
		}
		status := data[key]
		status.IsNotInterested = value
		data[key] = status
	}
	for _, key := range pluginKeys {
		if value, err := s.d.IsNotInterested(ctx, v, key); err != nil {
			s.logPluginEnrichError("not_interested", key, err)
		} else {
			status := data[key]
			status.IsNotInterested = value
			data[key] = status
		}
	}
	return nil
}

func (s *Service) fillWatchlist(ctx context.Context, v *core.User, keys []core.RatingKey, data map[core.RatingKey]core.WatchStatus) error {
	catalogKeys, pluginKeys := s.splitPluginKeys(keys)
	if s.d.IsWatchlistedMany != nil {
		if len(catalogKeys) > 0 {
			flags, err := s.d.IsWatchlistedMany(ctx, v.ID, catalogKeys)
			if err != nil {
				return err
			}
			for _, key := range catalogKeys {
				status := data[key]
				status.InWatchlist = flags[key]
				data[key] = status
			}
		}
		if len(pluginKeys) > 0 {
			flags, err := s.d.IsWatchlistedMany(ctx, v.ID, pluginKeys)
			if err != nil {
				s.logPluginEnrichError("watchlist", pluginKeys[0], err)
			} else {
				for _, key := range pluginKeys {
					status := data[key]
					status.InWatchlist = flags[key]
					data[key] = status
				}
			}
		}
		return nil
	}
	if s.d.IsWatchlisted == nil {
		return nil
	}
	for _, key := range catalogKeys {
		value, err := s.d.IsWatchlisted(ctx, v, key)
		if err != nil {
			return err
		}
		status := data[key]
		status.InWatchlist = value
		data[key] = status
	}
	for _, key := range pluginKeys {
		if value, err := s.d.IsWatchlisted(ctx, v, key); err != nil {
			s.logPluginEnrichError("watchlist", key, err)
		} else {
			status := data[key]
			status.InWatchlist = value
			data[key] = status
		}
	}
	return nil
}

var _ frontend.Experience = (*Service)(nil)

func (s *Service) mutate(ctx context.Context, viewer *core.User, key core.RatingKey, fn func(*core.User, core.RatingKey) error) error {
	ctx = core.WithCatalogViewer(ctx, viewer)
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return err
	}
	key, err = s.resolveTitleAlias(ctx, key)
	if err != nil {
		return err
	}
	if _, err = s.playable(ctx, v, key); err != nil {
		return err
	}
	return fn(v, key)
}
func (s *Service) setPlayed(ctx context.Context, v *core.Viewer, k core.RatingKey, played bool) error {
	origin := state.Origin{Surface: s.d.Protocol}
	if requestOrigin := frontend.WatchOriginFrom(ctx); requestOrigin.Surface == s.d.Protocol {
		origin.ClientID = requestOrigin.ClientID
	}
	ctx = state.WithOrigin(ctx, origin)
	viewer, err := s.viewer(ctx, v)
	if err != nil {
		return err
	}
	k, err = s.resolveTitleAlias(ctx, k)
	if err != nil {
		return err
	}
	if s.IsLocalPersonalKey(k) {
		item, err := s.localPersonalItem(ctx, viewer, k)
		if err != nil {
			return err
		}
		keys := []core.RatingKey{k}
		if !item.Playable {
			if s.d.LocalPersonal == nil {
				return core.ErrNotFound
			}
			keys, err = s.d.LocalPersonal.PlayableChildKeys(ctx, viewer, k)
			if err != nil {
				return err
			}
		}
		if len(keys) == 0 {
			return nil
		}
		if len(keys) == 1 {
			if played {
				return s.d.State.Scrobble(ctx, viewer.ID, keys[0])
			}
			return s.d.State.Unscrobble(ctx, viewer.ID, keys[0])
		}
		batch, ok := s.d.State.(core.BatchWatchState)
		if !ok {
			return errors.New("experience: atomic batch watch updates unavailable")
		}
		if played {
			return batch.ScrobbleMany(ctx, viewer.ID, keys)
		}
		return batch.UnscrobbleMany(ctx, viewer.ID, keys)
	}
	if k.IsPluginKey() {
		noExpandCtx := core.WithNoContainerExpand(ctx)
		piv, err := s.pluginItem(noExpandCtx, viewer, k)
		if err != nil {
			return err
		}
		keys := []core.RatingKey{k}
		if !piv.Playable {
			keys = nil
			cursor := ""
			for {
				page, err := s.d.PluginLibraries.Children(noExpandCtx, k, true, cursor, 500)
				if err != nil {
					return err
				}
				if len(page.Items) > 0 {
					childKeys := make([]core.RatingKey, len(page.Items))
					for i := range page.Items {
						childKeys[i] = page.Items[i].Key
					}
					views, err := s.d.PluginLibraries.ItemsMany(ctx, childKeys)
					if err != nil {
						return err
					}
					for _, ck := range childKeys {
						cv, ok := views[ck]
						if !ok || !s.pluginItemAllowed(ctx, viewer, cv) {
							return core.ErrNotFound
						}
						if cv.Playable {
							keys = append(keys, ck)
						}
					}
				}
				if page.NextCursor == "" || len(page.Items) == 0 || page.NextCursor == cursor {
					break
				}
				cursor = page.NextCursor
			}
		}
		if len(keys) == 0 {
			return nil
		}
		if len(keys) == 1 {
			if played {
				return s.d.State.Scrobble(ctx, viewer.ID, keys[0])
			}
			return s.d.State.Unscrobble(ctx, viewer.ID, keys[0])
		}
		batch, ok := s.d.State.(core.BatchWatchState)
		if !ok {
			return errors.New("experience: atomic batch watch updates unavailable")
		}
		if played {
			return batch.ScrobbleMany(ctx, viewer.ID, keys)
		}
		return batch.UnscrobbleMany(ctx, viewer.ID, keys)
	}
	if _, err = s.playable(ctx, viewer, k); err != nil {
		return err
	}
	keys := []core.RatingKey{k}
	if k.Kind() == core.KindShow || k.Kind() == core.KindSeason {
		var children []core.Title
		if k.Kind() == core.KindShow {
			if s.d.Grandchildren == nil {
				return errors.New("experience: episode expansion unavailable")
			}
			// Use the same complete episode read as recursive listing and
			// playlist expansion before applying any watch state changes.
			expansionCtx := core.WithCompleteEpisodeList(core.WithColdDetail(ctx, k), k)
			children, err = s.d.Grandchildren(expansionCtx, viewer, k)
		} else {
			children, err = s.d.Children(ctx, viewer, k)
		}
		if err != nil {
			return err
		}
		keys = nil
		for _, child := range children {
			if child.Type != core.TypeEpisode {
				continue
			}
			if _, err = s.playable(ctx, viewer, child.Key); err != nil {
				return err
			}
			keys = append(keys, child.Key)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	if len(keys) == 1 {
		if played {
			return s.d.State.Scrobble(ctx, viewer.ID, keys[0])
		}
		return s.d.State.Unscrobble(ctx, viewer.ID, keys[0])
	}
	batch, ok := s.d.State.(core.BatchWatchState)
	if !ok {
		return errors.New("experience: atomic batch watch updates unavailable")
	}
	if played {
		return batch.ScrobbleMany(ctx, viewer.ID, keys)
	}
	return batch.UnscrobbleMany(ctx, viewer.ID, keys)
}
func (s *Service) SetPlayed(ctx context.Context, v *core.Viewer, k core.RatingKey) error {
	return s.setPlayed(ctx, v, k, true)
}
func (s *Service) SetUnplayed(ctx context.Context, v *core.Viewer, k core.RatingKey) error {
	return s.setPlayed(ctx, v, k, false)
}

func (s *Service) SetOfflineProgress(ctx context.Context, viewer *core.Viewer, key core.RatingKey, sample frontend.OfflineProgress) error {
	writer, ok := s.d.State.(frontend.OfflineProgressState)
	if !ok {
		return core.ErrNotAvailable
	}
	return s.mutate(ctx, viewer, key, func(u *core.User, key core.RatingKey) error {
		_, err := writer.ApplyOfflineProgress(ctx, u.ID, key, sample)
		return err
	})
}

var _ frontend.ReadingProgressWriter = (*Service)(nil)

func (s *Service) SetReadingProgress(ctx context.Context, v *core.Viewer, k core.RatingKey, progress frontend.ReadingProgress) error {
	ctx = state.WithOrigin(ctx, state.Origin{Surface: s.d.Protocol})
	ctx = core.WithCatalogViewer(ctx, v)
	u, err := s.viewer(ctx, v)
	if err != nil {
		return err
	}
	title, err := s.playable(ctx, u, k)
	if err != nil {
		return err
	}
	if !reading.IsBookLeaf(*title) {
		return reading.ErrNotReadable
	}
	rs, ok := s.d.State.(core.ReadingState)
	if !ok || rs == nil {
		return core.ErrNotAvailable
	}
	return rs.SetReadingProgress(ctx, u.ID, k, progress)
}
func (s *Service) SetNotInterested(ctx context.Context, v *core.Viewer, k core.RatingKey, on bool) error {
	return s.mutate(ctx, v, k, func(u *core.User, k core.RatingKey) error {
		if s.d.SetNotInterestedSource == nil {
			return core.ErrNotAvailable
		}
		return s.d.SetNotInterestedSource(ctx, u, k, on)
	})
}
func (s *Service) SetFavorite(ctx context.Context, v *core.Viewer, k core.RatingKey, on bool) error {
	return s.mutate(ctx, v, k, func(u *core.User, k core.RatingKey) error {
		if s.d.Favorites == nil {
			return core.ErrNotAvailable
		}
		_, err := s.d.Favorites(ctx, u, k, on)
		return err
	})
}
func (s *Service) SetWatchlist(ctx context.Context, v *core.Viewer, k core.RatingKey, on bool) error {
	return s.mutate(ctx, v, k, func(u *core.User, k core.RatingKey) error {
		if s.d.SetWatchlistSource == nil {
			return core.ErrNotAvailable
		}
		return s.d.SetWatchlistSource(ctx, u, k, on)
	})
}
func (s *Service) SetRating(ctx context.Context, v *core.Viewer, k core.RatingKey, rating float64) error {
	ctx = state.WithOrigin(ctx, state.Origin{Surface: s.d.Protocol})
	return s.mutate(ctx, v, k, func(u *core.User, k core.RatingKey) error { return s.d.State.Rate(ctx, u.ID, k, rating) })
}
func (s *Service) RemoveFromContinue(ctx context.Context, v *core.Viewer, k core.RatingKey) error {
	ctx = state.WithOrigin(ctx, state.Origin{Surface: s.d.Protocol})
	return s.mutate(ctx, v, k, func(u *core.User, k core.RatingKey) error {
		if s.d.RemoveContinue != nil {
			return s.d.RemoveContinue(ctx, u, k)
		}
		if hider, ok := s.d.State.(interface {
			HideContinue(context.Context, int64, core.RatingKey) error
		}); ok {
			return hider.HideContinue(ctx, u.ID, k)
		}
		return core.ErrNotFound
	})
}

func (s *Service) LibraryGUIDs() frontend.LibraryGUIDs {
	if s == nil {
		return nil
	}
	if s.d.LibraryGUIDsFunc != nil {
		return s.d.LibraryGUIDsFunc()
	}
	return s.d.LibraryGUIDs
}
func (s *Service) LibraryMetadata() frontend.LibraryMetadata {
	if s == nil {
		return nil
	}
	if s.d.LibraryMetadataFunc != nil {
		return s.d.LibraryMetadataFunc()
	}
	return s.d.LibraryMetadata
}
func (s *Service) Markers(ctx context.Context, key core.RatingKey, info core.MediaInfo) ([]frontend.MarkerRange, error) {
	var src frontend.MarkerRanges
	if s != nil {
		src = s.d.Markers
	}
	return PlaybackMarkerRanges(ctx, src, key, info)
}

func (s *Service) sortTitles(ctx context.Context, items []core.Title, q frontend.ItemQuery) error {
	if q.Sort == "" {
		return nil
	}
	if q.Sort == core.SortAdded && s.d.AddedTimes != nil {
		keys := make([]core.RatingKey, len(items))
		for i := range items {
			keys[i] = items[i].Key
		}
		dates, err := s.d.AddedTimes(ctx, keys)
		if err != nil {
			return err
		}
		for i := range items {
			if date, known := dates[items[i].Key]; known {
				items[i].AddedAt = date
			}
		}
	}
	switch q.Sort {
	case core.SortKey, core.SortTitle, core.SortAdded, core.SortYear, core.SortRating, core.SortPopularity, core.SortDuration, core.SortIndex, core.SortEpisodeSequence, core.SortReleased, core.SortContentRating:
		frontend.SortBrowseTitles(items, q)
	case core.SortRandom:
		// Fallback listings already collect their candidates in memory.
		// Canonicalize them before shuffling so adjacent pages agree.
		slices.SortFunc(items, func(a, b core.Title) int { return cmp.Compare(a.Key, b.Key) })
		seed := sha256.Sum256([]byte(core.BrowseScope(ctx)))
		rng := rand.New(rand.NewChaCha8(seed))
		rng.Shuffle(len(items), func(i, j int) { items[i], items[j] = items[j], items[i] })
	case core.SortPlayed, core.SortLastViewed, core.SortUpdated:
		// Indexed readers order these listings.
	default:
		return errors.New("experience: unsupported sort")
	}
	return nil
}

// Similar applies policy before pagination and marks truncated candidate sets unknown.
func (s *Service) Similar(ctx context.Context, viewer *core.Viewer, device core.Device, key core.RatingKey, q frontend.ItemQuery) (frontend.SearchPage, error) {
	ctx = core.WithCatalogViewer(s.NoProviderWait(ctx), viewer)
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return frontend.SearchPage{}, err
	}
	if _, err = s.item(ctx, v, key); err != nil {
		return frontend.SearchPage{}, err
	}
	if key.IsPluginKey() || s.IsLocalPersonalKey(key) {
		return frontend.SearchPage{Page: core.Page{Items: []core.Title{}}, TotalExact: true, Continuation: frontend.ContinuationExhausted}, nil
	}
	if s.d.Protocol == "jellyfin" || s.d.Protocol == "emby" {
		// Similar is the requested page. It uses the route deadline and reads
		// the local snapshots without the shorter inline shelf budget.
		return s.similarPage(core.WithColdDetail(core.WithLocalResponse(ctx), 0), v, key, q)
	}
	ctx, cancel := core.WithDetailEnrichment(ctx)
	defer cancel()
	page, err := s.similarPage(ctx, v, key, q)
	if ctx.Err() != nil {
		return frontend.SearchPage{Page: core.Page{Items: []core.Title{}}, Continuation: frontend.ContinuationUnknown}, nil
	}
	return page, err
}

func (s *Service) similarPage(ctx context.Context, v *core.User, key core.RatingKey, q frontend.ItemQuery) (frontend.SearchPage, error) {
	rank := s.similarWindow(ctx, v, q)
	if rank != nil {
		ctx = core.WithRankingCandidates(ctx, rank)
	}
	candidates, err := s.similarCandidates(ctx, v, key)
	if err != nil {
		return frontend.SearchPage{}, err
	}
	if s.d.FilterRecommendations != nil {
		candidates, err = s.d.FilterRecommendations(ctx, v, candidates)
		if err != nil {
			return frontend.SearchPage{}, err
		}
	}
	candidates, err = s.visibleCandidates(ctx, v, candidates)
	if err != nil {
		return frontend.SearchPage{}, err
	}
	if q.SearchView != "" && len(candidates) > 0 {
		lib, mt, err := s.browseLibraryScope(ctx, v, q.SearchView)
		if err != nil {
			return frontend.SearchPage{}, err
		}
		if lib.IsPluginBacked() {
			return frontend.SearchPage{TotalExact: true, Continuation: frontend.ContinuationExhausted}, nil
		}
		f, err := s.indexedLibraryFilter(ctx, v, lib, mt)
		if err != nil {
			return frontend.SearchPage{}, err
		}
		var keys []core.RatingKey
		for _, title := range candidates {
			if mt == "" || title.Type == mt {
				keys = append(keys, title.Key)
			}
		}
		if f.IncludeKeys == nil {
			f.IncludeKeys = keys
		}
		if len(f.IncludeKeys) == 0 {
			return frontend.SearchPage{TotalExact: true, Continuation: frontend.ContinuationExhausted}, nil
		}
		page, err := s.d.Browse(ctx, core.BrowseQuery{Filter: f, Limit: len(f.IncludeKeys), NoTotal: true})
		if err != nil {
			return frontend.SearchPage{}, err
		}
		allowed := make(map[core.RatingKey]bool, len(page.Items))
		for _, title := range page.Items {
			allowed[title.Key] = true
		}
		candidates = slices.DeleteFunc(slices.Clone(candidates), func(t core.Title) bool { return !allowed[t.Key] })
	}
	items, err := s.filterTitleCandidates(ctx, v, candidates, q)
	if err != nil {
		return frontend.SearchPage{}, err
	}
	if err = s.sortTitles(ctx, items, q); err != nil {
		return frontend.SearchPage{}, err
	}
	offset := min(max(q.Offset, 0), len(items))
	end := len(items)
	if q.Limit > 0 {
		end = offset + min(q.Limit, end-offset)
	}
	// Existing catalogue Similar may use only one upstream page even when
	// fewer than requested are returned; exhaustion is not knowable here.
	continuation := frontend.ContinuationUnknown
	exact := false
	if end < len(items) {
		continuation = frontend.ContinuationMore
	}
	page := items[offset:end]
	if rank != nil {
		if page, err = s.d.RankingDetails(ctx, page); err != nil {
			return frontend.SearchPage{}, err
		}
	}
	return frontend.SearchPage{Page: core.Page{Items: page, Total: len(items)}, TotalExact: exact, Continuation: continuation}, nil
}

// similarWindow is the ranking window Similar reads its related shelves
// with (core.WithRankingCandidates): the facts the viewer's policy reads,
// and the genres and keywords a shelf's taste ranking reads with its
// credits. Nil, for full titles, when q filters on facts, or the catalogue
// or availability cannot say.
func (s *Service) similarWindow(ctx context.Context, v *core.User, q frontend.ItemQuery) *core.SearchCandidates {
	if s.d.RankingDetails == nil || !reflect.ValueOf(q.Filter).IsZero() {
		return nil
	}
	detail, ok := s.d.Visibility.FactJudge(ctx)
	if !ok {
		return nil
	}
	return &core.SearchCandidates{Facts: s.d.Visibility.TitleFacts(v) | core.FactGenres | core.FactKeywords, Detail: detail}
}

// similarCandidates uses the detail recommender when the host wired one, so
// Jellyfin and Emby see the same policy-filtered related titles as Plex.
func (s *Service) similarCandidates(ctx context.Context, viewer *core.User, key core.RatingKey) ([]core.Title, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	if s.d.Related != nil {
		related := DetailRelated{Source: s.d.Related, Visibility: s.d.Visibility, Get: s.d.CachedGet}
		rows := related.Rows
		if s.d.Protocol == "jellyfin" || s.d.Protocol == "emby" {
			rows = related.rows
		}
		hubs, err := rows(ctx, viewer, key, 1000)
		if err != nil {
			return nil, err
		}
		items := make([]core.Title, 0)
		seen := map[core.RatingKey]bool{key: true}
		for _, hub := range hubs {
			for _, item := range hub.Items {
				if seen[item.Key] {
					continue
				}
				seen[item.Key] = true
				items = append(items, item)
			}
		}
		return items, nil
	}
	if s.d.SimilarSource == nil {
		return nil, core.ErrNotFound
	}
	return s.d.SimilarSource(ctx, key, 1000)
}

// Ancestors returns only authorized parents, failing closed if a parent is hidden.
func (s *Service) Ancestors(ctx context.Context, viewer *core.Viewer, device core.Device, key core.RatingKey) ([]core.Title, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return nil, err
	}
	if key.IsPluginKey() {
		return s.pluginAncestors(ctx, v, key)
	}
	if s.IsLocalPersonalKey(key) {
		return s.localPersonalAncestors(ctx, v, key)
	}
	t, err := s.item(ctx, v, key)
	if err != nil {
		return nil, err
	}
	var keys []core.RatingKey
	if t.ShowKey != 0 {
		keys = append(keys, t.ShowKey)
		if t.Type == core.TypeEpisode {
			parent := t.ParentKey
			if parent == 0 {
				parent = t.Key.Parent()
			}
			if parent != 0 {
				keys = append(keys, parent)
			}
		}
	}
	out := make([]core.Title, 0, len(keys))
	for _, k := range keys {
		parent, err := s.item(ctx, v, k)
		if err != nil {
			return nil, err
		}
		out = append(out, *parent)
	}
	return out, nil
}

// Facets are computed only from titles the viewer may see.
func (s *Service) Facets(ctx context.Context, viewer *core.Viewer, device core.Device, viewID, name string) ([]core.FacetValue, error) {
	return s.FacetsAtLevel(ctx, viewer, device, viewID, "", name)
}

// FacetsAtLevel computes facet values for viewID, scoped to level (or protocol
// item type) when viewID names a plugin library.
func (s *Service) FacetsAtLevel(ctx context.Context, viewer *core.Viewer, device core.Device, viewID, level, name string) ([]core.FacetValue, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	skipIndexed := false
	if s.d.PluginLibraries != nil && viewID != "" {
		id, err := strconv.Atoi(viewID)
		if err != nil {
			return nil, core.ErrNotFound
		}
		lib, err := s.d.PluginLibraries.Library(ctx, core.LibraryID(id))
		if err != nil {
			return nil, core.ErrNotFound
		}
		switch lib.Source {
		case core.LibraryPlugin:
			return s.pluginLibraryFacetsAtLevel(ctx, viewer, lib, level, name)
		case core.LibraryCatalog, core.LibraryCollection:
			if out, ok, err := s.filterLibraryFacets(ctx, viewer, lib, name); err != nil || ok {
				return out, err
			}
			skipIndexed = true
		}
	}
	if !skipIndexed {
		if out, ok, err := s.indexedFacets(ctx, viewer, viewID, name); err != nil || ok {
			return out, err
		}
	}
	page, err := s.LibraryItems(ctx, viewer, device, viewID, frontend.ItemQuery{})
	if err != nil {
		return nil, err
	}
	counts := map[string]int{}
	labels := map[string]string{}
	for _, t := range page.Items {
		var values []string
		switch name {
		case "person":
			for _, group := range [][]core.Person{t.Cast, t.Directors, t.Writers, t.Crew} {
				for _, person := range group {
					if person.TMDB > 0 && person.Name != "" {
						key := strconv.FormatInt(person.TMDB, 10)
						values = append(values, key)
						if old := labels[key]; old == "" || person.Name < old {
							labels[key] = person.Name
						}
					}
				}
			}
		case "genre":
			values = t.Genres
		case "year":
			if t.Year > 0 {
				values = []string{strconv.Itoa(t.Year)}
			}
		case "decade":
			if t.Year > 0 {
				values = []string{strconv.Itoa(t.Year / 10 * 10)}
			}
		case "studio":
			values = t.Studios
		case "country":
			values = t.Countries
		case "contentRating":
			if t.ContentRating != "" {
				values = []string{t.ContentRating}
			}
		default:
			return nil, errors.New("experience: unsupported facet")
		}
		seen := map[string]bool{}
		for _, v := range values {
			if v != "" && !seen[v] {
				counts[v]++
				seen[v] = true
			}
		}
	}
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]core.FacetValue, 0, len(keys))
	seenIDs := make(map[string]string, len(keys))
	for _, k := range keys {
		id := facetID(name, k)
		if old, ok := seenIDs[id]; ok && old != k {
			return nil, errors.New("experience: facet identifier collision")
		}
		seenIDs[id] = k
		title := k
		if label := labels[k]; label != "" {
			title = label
		}
		out = append(out, core.FacetValue{ID: id, Key: k, Title: title, Count: counts[k]})
	}
	return out, nil
}

func (s *Service) visibleCollection(ctx context.Context, viewer *core.User, key core.RatingKey) (*core.Collection, error) {
	if s.d.Collections == nil {
		return nil, core.ErrNotFound
	}
	collection, err := s.d.Collections.Get(ctx, viewer, key)
	if err != nil || collection == nil || collection.Key != key || !s.d.Visibility.CollectionAllowed(viewer, collection) {
		return nil, core.ErrNotFound
	}
	return collection, nil
}

func (s *Service) collectionItems(ctx context.Context, v *core.User, key core.RatingKey) ([]core.Title, error) {
	upcoming := false
	if s.d.Collections != nil {
		if collection, err := s.d.Collections.Get(ctx, v, key); err == nil && collection != nil && collection.Key == key && collection.Upcoming {
			upcoming = true
		}
	}
	return s.collectionItemsFor(ctx, v, key, upcoming)
}

func (s *Service) collectionItemsFor(ctx context.Context, v *core.User, key core.RatingKey, upcoming bool) ([]core.Title, error) {
	var out []core.Title
	seen := map[core.RatingKey]bool{}
	for offset := 0; ; {
		page, err := s.d.Collections.Items(ctx, v, key, offset, 500)
		if err != nil {
			return nil, err
		}
		batch := page.Items
		if upcoming {
			batch = s.d.Visibility.UpcomingItems(ctx, v, batch, time.Now)
		} else {
			batch, err = s.allowTitles(ctx, v, batch)
			if err != nil {
				return nil, err
			}
		}
		for i := range batch {
			if !seen[batch[i].Key] {
				seen[batch[i].Key] = true
				out = append(out, batch[i])
			}
		}
		offset += len(page.Items)
		if offset >= page.Total {
			return out, nil
		}
		if len(page.Items) == 0 {
			return nil, errors.New("experience: incomplete collection page")
		}
		if err = ctx.Err(); err != nil {
			return nil, err
		}
	}
}

func (s *Service) entityAllowed(ctx context.Context, v *core.User, ref frontend.FavoriteRef) bool {
	if ref.ID == "" {
		return false
	}
	switch ref.Kind {
	case frontend.FavoriteTitle:
		key, err := core.ParseRatingKey(ref.ID)
		if err != nil {
			return false
		}
		_, err = s.item(ctx, v, key)
		return err == nil
	case frontend.FavoritePerson, frontend.FavoriteCollection, frontend.FavoriteChannel:
		return s.d.CanFavoriteEntity != nil && s.d.CanFavoriteEntity(ctx, v, ref)
	default:
		return false
	}
}
func (s *Service) SetEntityFavorite(ctx context.Context, viewer *core.Viewer, ref frontend.FavoriteRef, value bool) error {
	ctx = core.WithCatalogViewer(ctx, viewer)
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return err
	}
	if !s.entityAllowed(ctx, v, ref) {
		return core.ErrNotFound
	}
	if s.d.SetEntityFavoriteSource == nil {
		return core.ErrNotFound
	}
	return s.d.SetEntityFavoriteSource(ctx, v, ref, value)
}
func (s *Service) EntityFavorites(ctx context.Context, viewer *core.Viewer, refs []frontend.FavoriteRef) (map[frontend.FavoriteRef]bool, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return nil, err
	}
	allowed := make([]frontend.FavoriteRef, 0, len(refs))
	for _, ref := range refs {
		if s.entityAllowed(ctx, v, ref) {
			allowed = append(allowed, ref)
		}
	}
	if s.d.EntityFavoritesSource == nil {
		return nil, core.ErrNotFound
	}
	values, err := s.d.EntityFavoritesSource(ctx, v, allowed)
	if err != nil {
		return nil, err
	}
	out := make(map[frontend.FavoriteRef]bool, len(allowed))
	for _, ref := range allowed {
		out[ref] = values[ref]
	}
	return out, nil
}

func containsMediaType(types []core.MediaType, want core.MediaType) bool {
	for _, typ := range types {
		if typ == want {
			return true
		}
	}
	return false
}

func matchesStaticItemQuery(t core.Title, q frontend.ItemQuery) bool {
	if !q.MatchesItemTypes(t) || (q.RegularEpisodesOnly && t.Type == core.TypeEpisode && t.Season == 0 && (!t.Key.IsPluginKey() || t.Episode > 0)) {
		return false
	}
	if !matchesFilter(t, q.Filter) {
		return false
	}
	if q.Level != "" && !strings.EqualFold(t.KindLevel, q.Level) {
		return false
	}
	if q.Role != "" && !strings.EqualFold(string(t.MediaRole), q.Role) && !strings.EqualFold(t.KindLevel, q.Role) {
		return false
	}
	if q.Season != nil && t.Season != *q.Season {
		return false
	}

	return true
}

func (s *Service) matchesUserQuery(ctx context.Context, v *core.User, t core.Title, q frontend.ItemQuery) (bool, error) {
	if !matchesStaticItemQuery(t, q) {
		return false, nil
	}
	if q.Watched != nil {
		watched, err := s.titlesWatched(ctx, v, []core.Title{t})
		if err != nil {
			return false, err
		}
		if watched[t.Key] != *q.Watched {
			return false, nil
		}
	}
	if q.Resumable {
		states, err := s.d.State.GetMany(ctx, v.ID, []core.RatingKey{t.Key})
		if err != nil {
			return false, err
		}
		if states[t.Key].ViewOffset <= 0 {
			return false, nil
		}
	}
	if q.Favorite != nil {
		if s.d.IsFavorite == nil {
			return false, errors.New("experience: favorites unavailable")
		}
		favorite, err := s.d.IsFavorite(ctx, v, t.Key)
		if err != nil {
			if t.Key.IsPluginKey() {
				s.logPluginEnrichError("favorites", t.Key, err)
				favorite = false
			} else {
				return false, err
			}
		}
		if favorite != *q.Favorite {
			return false, nil
		}
	}
	return true, nil
}

// filterTitleCandidates reads user predicates once for the statically matching
// candidates, keeping the source order and repeated entries.
func (s *Service) filterTitleCandidates(ctx context.Context, v *core.User, candidates []core.Title, q frontend.ItemQuery) ([]core.Title, error) {
	items := make([]core.Title, 0, len(candidates))
	for _, title := range candidates {
		if matchesStaticItemQuery(title, q) {
			items = append(items, title)
		}
	}
	if len(items) == 0 {
		return items, nil
	}
	var watched map[core.RatingKey]bool
	var resumed, favorites map[core.RatingKey]core.WatchStatus
	var err error
	if q.Watched != nil {
		watched, err = s.titlesWatched(ctx, v, items)
		if err != nil {
			return nil, err
		}
	}
	if q.Resumable || q.Favorite != nil {
		keys := make([]core.RatingKey, 0, len(items))
		seen := make(map[core.RatingKey]bool, len(items))
		for _, title := range items {
			if !seen[title.Key] {
				keys = append(keys, title.Key)
				seen[title.Key] = true
			}
		}
		if q.Resumable {
			resumed, err = s.d.State.GetMany(ctx, v.ID, keys)
			if err != nil {
				return nil, err
			}
		}
		if q.Favorite != nil {
			if s.d.IsFavorite == nil && s.d.IsFavoriteMany == nil {
				return nil, errors.New("experience: favorites unavailable")
			}
			favorites = make(map[core.RatingKey]core.WatchStatus, len(keys))
			if err := s.fillFavorites(ctx, v, keys, favorites); err != nil {
				return nil, err
			}
		}
	}
	return slices.DeleteFunc(items, func(title core.Title) bool {
		return (q.Watched != nil && watched[title.Key] != *q.Watched) ||
			(q.Resumable && resumed[title.Key].ViewOffset <= 0) ||
			(q.Favorite != nil && favorites[title.Key].IsFavorite != *q.Favorite)
	}), nil
}

func matchesFilter(t core.Title, f core.Filter) bool {
	enf := contentrating.EffectiveEnforcement(t.EnforcementRating, t.ContentRating, t.Adult, t.Keywords)
	if f.MaxContentRating != "" && contentrating.EnforceExceeds(enf, f.MaxContentRating) {
		return false
	}
	if enf == contentrating.UncertifiedAdult && (len(f.ContentRatings) > 0 || len(f.ExcludeContentRatings) > 0 || f.MinContentRating != "") {
		return false
	}
	if f.MinContentRating != "" {
		minLvl := contentrating.EnforceLevelOf(f.MinContentRating)
		haveLvl := contentrating.EnforceLevelOf(enf)
		if haveLvl == contentrating.Unrated {
			haveLvl = contentrating.EnforceLevelOf(t.ContentRating)
		}
		if minLvl == contentrating.Unrated || haveLvl == contentrating.Unrated || haveLvl < minLvl {
			return false
		}
	}
	for _, key := range f.ExcludeKeys {
		if t.Key == key {
			return false
		}
	}
	if f.Type != "" && t.Type != f.Type {
		return false
	}
	if len(f.TagNames) > 0 && !slices.ContainsFunc(t.Keywords, func(k string) bool {
		return slices.ContainsFunc(f.TagNames, func(name string) bool { return strings.EqualFold(strings.TrimSpace(name), k) })
	}) {
		// Owner tags are not on a title in memory: here a tag name matches
		// the title's keywords only, never every title.
		return false
	}
	if f.YearFrom > 0 && t.Year < f.YearFrom {
		return false
	}
	if f.YearTo > 0 && t.Year > f.YearTo {
		return false
	}
	if len(f.Years) > 0 && !slices.Contains(f.Years, t.Year) || slices.Contains(f.ExcludeYears, t.Year) {
		return false
	}
	if !releasedMatches(t, f.ReleasedFilters) {
		return false
	}
	if f.MinRating > 0 && t.Rating < f.MinRating {
		return false
	}
	if f.MaxRating > 0 && t.Rating > f.MaxRating {
		return false
	}
	if len(f.ExcludeRatings) > 0 && slices.Contains(f.ExcludeRatings, t.Rating) {
		return false
	}
	if f.MinRuntime > 0 && t.Runtime < f.MinRuntime {
		return false
	}
	if f.MaxRuntime > 0 && t.Runtime > f.MaxRuntime {
		return false
	}
	if len(f.ExcludeRuntimes) > 0 && slices.Contains(f.ExcludeRuntimes, t.Runtime) {
		return false
	}
	intersects := func(a, b []string) bool {
		if len(b) == 0 {
			return true
		}
		for _, x := range a {
			for _, y := range b {
				if strings.EqualFold(x, y) {
					return true
				}
			}
		}
		return false
	}
	hasExcluded := func(a, b []string) bool {
		return len(b) > 0 && intersects(a, b)
	}
	if !intersects(t.Genres, f.Genres) || !intersects([]string{t.Language}, f.Languages) || !intersects(t.Countries, f.Countries) || (len(f.ContentRatings) > 0 && !matchesFilterRatings(t.ContentRating, enf, f.ContentRatings)) {
		return false
	}
	if hasExcluded(t.Genres, f.ExcludeGenres) || hasExcluded(t.Countries, f.ExcludeCountries) || (len(f.ExcludeContentRatings) > 0 && matchesFilterRatings(t.ContentRating, enf, f.ExcludeContentRatings)) {
		return false
	}
	if f.Collection != 0 && len(f.Collections) == 0 && t.CollectionID != f.Collection {
		return false
	}
	if len(f.Collections) > 0 && !slices.Contains(f.Collections, t.CollectionID) {
		return false
	}
	if len(f.ExcludeCollections) > 0 && slices.Contains(f.ExcludeCollections, t.CollectionID) {
		return false
	}
	if !intersects(t.Studios, f.Studios) {
		return false
	}
	if len(f.Studios) == 0 && f.Studio != "" && len(f.StudioFilters) == 0 && !intersects(t.Studios, []string{f.Studio}) {
		return false
	}
	if !studioFiltersMatch(t.Studios, f.StudioFilters) {
		return false
	}
	if f.Query != "" && !titleContainsQuery(t, f.Query) {
		return false
	}
	if !titleFiltersMatch(t, f.TitleFilters) {
		return false
	}
	if f.Person != 0 && len(f.Credits) == 0 {
		found := false
		for _, group := range [][]core.Person{t.Cast, t.Directors, t.Writers, t.Crew} {
			for _, p := range group {
				if p.TMDB == f.Person {
					found = true
				}
			}
		}
		if !found {
			return false
		}
	}
	for _, cf := range f.Credits {
		if len(cf.People) == 0 && len(cf.Names) == 0 {
			continue
		}
		var groups [][]core.Person
		switch cf.Kind {
		case "cast":
			groups = [][]core.Person{t.Cast}
		case "director":
			groups = [][]core.Person{t.Directors}
		case "writer":
			groups = [][]core.Person{t.Writers}
		case "crew":
			groups = [][]core.Person{t.Crew}
		default:
			groups = [][]core.Person{t.Cast, t.Directors, t.Writers, t.Crew}
		}
		matched := false
		for _, group := range groups {
			for _, p := range group {
				if slices.Contains(cf.People, p.TMDB) {
					matched = true
					break
				}
				for _, name := range cf.Names {
					if strings.EqualFold(strings.TrimSpace(p.Name), strings.TrimSpace(name)) {
						matched = true
						break
					}
				}
				if matched {
					break
				}
			}
			if matched {
				break
			}
		}
		if matched == cf.Exclude {
			return false
		}
	}
	return true
}

func matchesFilterRatings(rating, enf string, values []string) bool {
	have := strings.TrimSpace(rating)
	haveLevel := contentrating.EnforceLevelOf(enf)
	if haveLevel == contentrating.Unrated {
		haveLevel = contentrating.EnforceLevelOf(have)
	}
	nonUSOrUnratedDisplay := have == "" || contentrating.IsNotRated(have) || contentrating.Parse(have).Country != "US"
	for _, want := range values {
		w := strings.TrimSpace(want)
		if w == "" || strings.EqualFold(w, "None") || strings.EqualFold(w, "NR") {
			if enf == "" && haveLevel == contentrating.Unrated && (have == "" || contentrating.IsNotRated(have)) {
				return true
			}
			continue
		}
		if strings.EqualFold(have, w) {
			return true
		}
		if nonUSOrUnratedDisplay && contentrating.Parse(w).Country == "US" {
			wantLevel := contentrating.EnforceLevelOf(w)
			if wantLevel == contentrating.Unrated {
				continue
			}
			if haveLevel == wantLevel {
				return true
			}
			if strings.EqualFold(w, "TV-MA") && haveLevel == contentrating.Adult {
				return true
			}
		}
	}
	return false
}

func titleContainsQuery(t core.Title, q string) bool {
	needle := strings.ToLower(q)
	if strings.Contains(strings.ToLower(t.Title), needle) || strings.Contains(strings.ToLower(t.OriginalTitle), needle) {
		return true
	}
	for _, alt := range t.AlternativeTitles {
		if strings.Contains(strings.ToLower(alt), needle) {
			return true
		}
	}
	return false
}

func studioFiltersMatch(studios []string, filters []core.StringFilter) bool {
	for _, sf := range filters {
		val := strings.ToLower(sf.Value)
		switch sf.Op {
		case "==":
			ok := false
			for _, s := range studios {
				if strings.EqualFold(s, sf.Value) {
					ok = true
					break
				}
			}
			if !ok {
				return false
			}
		case "!==":
			for _, s := range studios {
				if strings.EqualFold(s, sf.Value) {
					return false
				}
			}
		case "!=":
			for _, s := range studios {
				if strings.Contains(strings.ToLower(s), val) {
					return false
				}
			}
		case "<=":
			ok := false
			for _, s := range studios {
				if strings.HasPrefix(strings.ToLower(s), val) {
					ok = true
					break
				}
			}
			if !ok {
				return false
			}
		case ">=":
			ok := false
			for _, s := range studios {
				if strings.HasSuffix(strings.ToLower(s), val) {
					ok = true
					break
				}
			}
			if !ok {
				return false
			}
		default:
			ok := false
			for _, s := range studios {
				if strings.Contains(strings.ToLower(s), val) {
					ok = true
					break
				}
			}
			if !ok {
				return false
			}
		}
	}
	return true
}

func titleFiltersMatch(t core.Title, filters []core.StringFilter) bool {
	titleLower := strings.ToLower(t.Title)
	for _, tf := range filters {
		val := strings.ToLower(tf.Value)
		switch tf.Op {
		case "==":
			if !strings.EqualFold(t.Title, tf.Value) {
				return false
			}
		case "!==":
			if strings.EqualFold(t.Title, tf.Value) {
				return false
			}
		case "!=":
			if strings.Contains(titleLower, val) {
				return false
			}
		case "<=":
			if !strings.HasPrefix(titleLower, val) {
				return false
			}
		case ">=":
			if !strings.HasSuffix(titleLower, val) {
				return false
			}
		default:
			if !titleContainsQuery(t, tf.Value) {
				return false
			}
		}
	}
	return true
}

// releasedMatches is catalog browseWhere's release-date predicates, for
// pages the catalogue's SQL did not read. An unknown date matches none.
func releasedMatches(t core.Title, filters []core.DateFilter) bool {
	if len(filters) == 0 {
		return true
	}
	if t.Released.IsZero() {
		return false
	}
	const day = 86400
	ts := t.Released.Unix()
	for _, rf := range filters {
		var ok bool
		switch rf.Op {
		case "<<":
			ok = ts < rf.Unix
		case "<=":
			end := rf.Unix
			if rf.SpanDay {
				end += day - 1
			}
			ok = ts <= end
		case ">>":
			ok = ts > rf.Unix
		case ">=":
			ok = ts >= rf.Unix
		case "!=", "!==":
			ok = ts != rf.Unix
			if rf.SpanDay {
				ok = ts < rf.Unix || ts >= rf.Unix+day
			}
		default:
			ok = ts == rf.Unix
			if rf.SpanDay {
				ok = ts >= rf.Unix && ts < rf.Unix+day
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

// SetLikes delegates to the state's atomic shared-rating operation.
func (s *Service) SetLikes(ctx context.Context, viewer *core.Viewer, key core.RatingKey, likes *bool) error {
	ctx = core.WithCatalogViewer(ctx, viewer)
	ctx = state.WithOrigin(ctx, state.Origin{Surface: s.d.Protocol})
	return s.mutate(ctx, viewer, key, func(v *core.User, key core.RatingKey) error {
		state, ok := s.d.State.(core.LikesState)
		if !ok {
			return errors.New("experience: atomic likes unavailable")
		}
		return state.SetLikes(ctx, v.ID, key, likes)
	})
}

func facetID(kind, value string) string { return core.FacetID(kind, value) }

// ResolveFacet only resolves identifiers among the viewer's current visible facets.
func (s *Service) ResolveFacet(ctx context.Context, viewer *core.Viewer, device core.Device, viewID, kind, id string) (core.FacetValue, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	isBuiltinView := true
	if s.d.PluginLibraries != nil && viewID != "" {
		if lid, err := strconv.Atoi(viewID); err == nil {
			// Ordinary catalogue libraries share the indexed studio IDs;
			// resolving one must not enumerate the entire vocabulary.
			if lib, err := s.d.PluginLibraries.Library(ctx, core.LibraryID(lid)); err == nil && lib.Source != core.LibraryBuiltin && !(kind == "studio" && lib.Source == core.LibraryCatalog) {
				isBuiltinView = false
			}
		}
	}
	if kind == "person" {
		tmdb, ok, err := s.personFacetTMDB(ctx, id)
		if err != nil {
			return core.FacetValue{}, err
		}
		if ok {
			if found, ok, err := s.resolvePersonFacet(ctx, viewer, viewID, id, tmdb); err != nil || ok {
				return found, err
			}
		} else if s.d.PersonByFacetID != nil {
			// The person vocabulary names every credited person: an id it
			// does not know is no one's.
			return core.FacetValue{}, core.ErrNotFound
		}
	}
	if isBuiltinView {
		if kind == "studio" && s.d.StudioByFacetID != nil {
			// The studio vocabulary carries each name's identifier: one indexed
			// read, where the list of every studio of the library was hashed
			// to find it. Which titles the viewer may see under it is the
			// filtered page's business.
			return s.resolveStudio(ctx, viewer, viewID, id)
		}
		if name := sqlFacets[kind]; name != "" && s.d.FacetFilter != nil {
			// A genre, studio or country id names a value; which titles the
			// viewer may see under it is the filtered page's business. The id
			// resolves against the library-wide values, one cached count for
			// every viewer, not a count of this viewer's whole library.
			if found, ok, err := s.resolveGlobalFacet(ctx, viewer, viewID, kind, name, id); err != nil || ok {
				return found, err
			}
		}
	}
	facets, err := s.Facets(ctx, viewer, device, viewID, kind)
	if err != nil {
		return core.FacetValue{}, err
	}
	var found *core.FacetValue
	for i := range facets {
		if facets[i].ID == id {
			if found != nil {
				return core.FacetValue{}, errors.New("experience: facet identifier collision")
			}
			found = &facets[i]
		}
	}
	if found == nil {
		return core.FacetValue{}, core.ErrNotFound
	}
	return *found, nil
}

func (s *Service) IssueRowReceipts(ctx context.Context, req frontend.RowRequest, rows []frontend.Row) ([]frontend.Row, error) {
	v, err := s.viewer(ctx, req.Viewer)
	if err != nil {
		return nil, err
	}
	req.Viewer = v
	return s.d.Rows.IssueRowReceipts(ctx, req, s.d.Protocol, rows)
}

func (s *Service) IssueDeliveredRowReceipts(ctx context.Context, req frontend.RowRequest, rows []frontend.Row) ([]frontend.Row, error) {
	if s.d.Rows == nil {
		return nil, frontend.ErrNotAvailable
	}
	v, err := s.viewer(ctx, req.Viewer)
	if err != nil {
		return nil, err
	}
	req.Viewer = v
	return s.d.Rows.IssueDeliveredRowReceipts(ctx, req, s.d.Protocol, rows)
}

// wantsCataloguePerson reports a filter that asks for a catalogue (TMDB)
// person's works: Filter.Person (Jellyfin, Emby, Vela) or a required credit
// that names only catalogue people (Plex's /library/people/{id}/media). No
// plugin item carries such a credit, and a plugin library drops filters it
// has not declared, so it would otherwise list everything.
func wantsCataloguePerson(f core.Filter) bool {
	if f.Person != 0 && !core.IsPluginPersonID(f.Person) {
		return true
	}
	for _, c := range f.Credits {
		if c.Exclude || len(c.People) == 0 || len(c.Names) > 0 {
			continue
		}
		plugin := false
		for _, id := range c.People {
			if core.IsPluginPersonID(id) {
				plugin = true
				break
			}
		}
		if !plugin {
			return true
		}
	}
	return false
}

// wantsPluginPerson reports a filter that asks only for a plugin person's
// works: Filter.Person or a required credit naming only plugin people.
func wantsPluginPerson(f core.Filter) bool {
	// Browse ignores Filter.Person when credits are present.
	if len(f.Credits) == 0 && f.Person != 0 && core.IsPluginPersonID(f.Person) {
		return true
	}
	for _, c := range f.Credits {
		if c.Exclude || len(c.People) == 0 || len(c.Names) > 0 {
			continue
		}
		if !slices.ContainsFunc(c.People, func(id int64) bool { return !core.IsPluginPersonID(id) }) {
			return true
		}
	}
	return false
}

// facetListingRequest reports an untyped recursive MediaBrowser listing by
// a studio, genre or tag. Jellyfin Web's studio, genre and tag pages send no
// IncludeItemTypes, and in Jellyfin a show's seasons and episodes carry none
// of those facets.
func facetListingRequest(q frontend.ItemQuery) bool {
	if !q.MediaBrowserTypes || !q.Recursive || len(q.Types) != 0 || len(q.UnservedTypes) != 0 {
		return false
	}
	f := q.Filter
	return len(f.Genres) > 0 || f.Studio != "" || len(f.Studios) > 0 || len(f.TagNames) > 0 || len(f.Tags) > 0
}

// facetFilterDropped reports a studio or genre filter that a plugin
// library's sanitized query no longer carries.
func facetFilterDropped(asked, kept core.Filter) bool {
	if len(asked.Genres) > 0 && len(kept.Genres) == 0 {
		return true
	}
	return (asked.Studio != "" || len(asked.Studios) > 0) && kept.Studio == "" && len(kept.Studios) == 0
}

// titleFilterDropped reports a filter on a title's own facts that the plugin
// doesn't declare. The store applies it to the facts every title has.
func titleFilterDropped(asked, kept core.Filter) bool {
	asked.Genres, asked.Studio, asked.Studios = nil, "", nil
	if len(kept.Facets["year"]) > 0 {
		asked.YearFrom, asked.YearTo, asked.Years = 0, 0, nil
	}
	dropped, _ := core.SplitPluginTitleFilter(asked)
	return dropped != nil
}

// facetListingTypes narrows a facet listing to the library's titles.
// Expanding every matching series into its seasons and episodes ran the
// Netflix studio page past the catalogue deadline.
func facetListingTypes(libraryType core.MediaType, facetListing bool) ([]core.MediaType, bool) {
	if !facetListing {
		return nil, false
	}
	switch libraryType {
	case core.TypeShow:
		return []core.MediaType{core.TypeShow}, true
	case "":
		return []core.MediaType{core.TypeMovie, core.TypeShow}, true
	}
	return nil, false
}
