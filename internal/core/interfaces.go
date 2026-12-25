package core

import (
	"context"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
)

// ---------------------------------------------------------------------------
// Catalogue (internal/catalog)

type SortOrder string

const (
	SortPopularity      SortOrder = "popularity"
	SortKey             SortOrder = "key"
	SortTitle           SortOrder = "title"
	SortReleased        SortOrder = "released"
	SortYear            SortOrder = "year"
	SortRating          SortOrder = "rating"
	SortDuration        SortOrder = "duration"
	SortRandom          SortOrder = "random"
	SortPlayCount       SortOrder = "playCount"
	SortAlbumCount      SortOrder = "albumCount"
	SortIndex           SortOrder = "index"            // plugin item ordinal index
	SortEpisodeSequence SortOrder = "episode_sequence" // presented season, episode and key
	SortAdded           SortOrder = "added"            // movie/episode release or air date; series and seasons use the latest aired episode, then the premiere
	SortUpdated         SortOrder = "updated"          // actual catalogue metadata update time
	// SortContentRating orders by the stored content-rating rank (youngest
	// audience first ascending): Jellyfin/Emby "OfficialRating".
	SortContentRating SortOrder = "contentRating"
	// SortPlayed orders a viewer's played titles by when they last played
	// them (Jellyfin/Emby "DatePlayed"). It is served from the viewer's watch
	// rows, never the catalogue's sort columns.
	SortPlayed SortOrder = "played"
	// SortLastViewed is the canonical Vela/tab sort ID for ordering titles by
	// when the requesting viewer last viewed them.
	SortLastViewed         SortOrder = "lastViewed"
	SortPlaylistMediaCount SortOrder = "playlistMediaCount"
	SortPlaylistViewCount  SortOrder = "playlistViewCount"
)

// IsLastViewed reports whether s requests viewer watch-recency ordering.
func (s SortOrder) IsLastViewed() bool {
	return IsLastViewedSort(string(s))
}

// IsLastViewedSort reports whether raw names the lastViewed sort or one of its
// accepted aliases ("lastViewed", "played", "last_viewed").
func IsLastViewedSort(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "lastviewed", "last_viewed", "played":
		return true
	default:
		return false
	}
}

// SortSpec pairs a catalogue sort column with its direction.
type SortSpec struct {
	Sort SortOrder `json:"sort,omitempty"`
	Desc bool      `json:"desc,omitempty"`
}

// BrowseSortTerm describes an ordering within the result or one of its parents.
type BrowseSortTerm struct {
	Sort        SortOrder
	Scope       MediaType
	Desc        bool
	MissingLast bool // zero timestamps and missing parents follow dated rows
	Seed        int64
	Seeded      bool
}

// StringFilter narrows a string column with a Plex string operator
// ("=", "!=", "==", "!==", "<=", ">=").
type StringFilter struct {
	Op    string `json:"op,omitempty"`
	Value string `json:"value,omitempty"`
}

// DateFilter narrows a release timestamp with a comparison operator
// ("=", "!=", "<<", "<=", ">>", ">="). SpanDay is true when the value was
// parsed from a calendar day (YYYY-MM-DD), so "=" and "!=" cover the 24-hour
// UTC day.
type DateFilter struct {
	Op      string `json:"op,omitempty"`
	Unix    int64  `json:"unix,omitempty"`
	SpanDay bool   `json:"spanDay,omitempty"`
}

// CreditFilter narrows by credited person TMDB IDs or exact names and optional credit kind
// ("cast", "director", "writer", "crew", or "" for any).
type CreditFilter struct {
	People  []int64  `json:"people,omitempty"`
	Names   []string `json:"names,omitempty"` // alternatives to IDs; ASCII-case-insensitive exact names
	Kind    string   `json:"kind,omitempty"`
	Exclude bool     `json:"exclude,omitempty"`
}

// FilterGroup represents a nested boolean expression of browse filters.
type FilterGroup struct {
	// Scope selects the hierarchy row on which this subtree is evaluated.
	Scope         MediaType `json:"scope,omitempty"`
	MatchNone     bool      `json:"matchNone,omitempty"`
	StateField    string    `json:"stateField,omitempty"`
	StateOperator string    `json:"stateOperator,omitempty"`
	StateValue    int64     `json:"stateValue,omitempty"`
	// ParentOnly applies this subtree to the series when browsing episodes.
	ParentOnly       bool          `json:"-"`
	LastViewedAfter  int64         `json:"lastViewedAfter,omitempty"`
	LastViewedBefore int64         `json:"lastViewedBefore,omitempty"`
	OnWatchlist      *bool         `json:"onWatchlist,omitempty"`
	Watchlist        *bool         `json:"watchlist,omitempty"`
	RatingAtLeast    *float64      `json:"ratingAtLeast,omitempty"`
	Favorite         *bool         `json:"favorite,omitempty"`
	Watched          *bool         `json:"watched,omitempty"`
	Unwatched        *bool         `json:"unwatched,omitempty"`
	InProgress       *bool         `json:"inProgress,omitempty"`
	History          *bool         `json:"history,omitempty"`
	UserID           int64         `json:"userId,omitempty"`
	Operator         string        `json:"operator"`
	Filter           *Filter       `json:"filter,omitempty"`
	Children         []FilterGroup `json:"children,omitempty"`
}

// LibraryPersonCredit identifies an indexed credit within a library page's scope.
type LibraryPersonCredit struct {
	PersonID int64
	Key      RatingKey
}

// IndexedSeasonFilter carries the library policy used to count and page
// stored seasons and episodes. A nil Membership denotes TV Shows.
type IndexedSeasonFilter struct {
	ShowSpecials bool
	Libraries    []IndexedSeasonLibrary
	OrderChoices []IndexedEpisodeOrderChoice
	SearchNumber *int
	RegularOnly  bool
}

// IndexedEpisodeOrderChoice matches the ordered library defaults used
// when a show has no explicit episode-order override.
type IndexedEpisodeOrderChoice struct {
	Membership Filter
	Order      EpisodeOrder
	LibraryID  LibraryID
}

type IndexedSeasonLibrary struct {
	Membership   *Filter
	Rules        []LibraryExclusion
	ShowSpecials *bool // explicit choice in a custom library
}

// Filter narrows a browse or a smart collection. Zero values mean "any".
type Filter struct {
	// PlayableResolutions matches known versions in the requested nominal tiers.
	PlayableResolutions        []int `json:"-"`
	ExcludePlayableResolutions []int `json:"-"`
	// Topic matches a bounded local keyword/overview candidate set.
	Topic                 string               `json:"topic,omitempty"`
	LocalOnly             bool                 `json:"-"` // console filtering never hydrates remote credits on the request path
	SearchRestricted      bool                 `json:"-"` // search viewer requires decidable stored rules
	SearchVisibility      bool                 `json:"-"` // search admission retains rows outside the browse mirror
	SearchRegularEpisodes bool                 `json:"-"` // excludes season-zero episode matches
	CatalogCandidates     bool                 `json:"-"`
	ManualLibraryID       LibraryID            `json:"-"`
	LibraryScopeID        LibraryID            `json:"-"` // requested library for console continuations
	LocalFileAdded        bool                 `json:"-"` // order local roots by the first file added to the library
	EpisodeShowKey        RatingKey            `json:"-"` // Indexed episode listing scoped to a series
	EpisodeSeasonKey      RatingKey            `json:"-"` // Canonical season within EpisodeShowKey
	IndexedSeasons        *IndexedSeasonFilter `json:"-"`
	HideSpecialsInIndex   bool                 `json:"-"` // uniform season policy for indexed child pages
	CatalogViewerID       int64                `json:"-"`
	CatalogRuleRevision   int64                `json:"-"`
	Group                 *FilterGroup         `json:"group,omitempty"`
	// DigitalDiscovery applies the availability service's digital-date gate
	// before counting and paging a discovery result.
	DigitalDiscovery      bool `json:"-"`
	DigitalDateEvidence   bool `json:"-"`
	HomeReleaseOffsetDays int  `json:"-"`
	// AvailabilityKeepKeys are the viewer's active playback sessions.
	AvailabilityKeepKeys []RatingKey `json:"-"`
	// GatePolicy and Gate* bounds evaluate the sticky availability_gate
	// table directly in SQL without materializing hidden sets.
	GatePolicy         string `json:"-"`
	MovieGateCutoff    int64  `json:"-"`
	ShowGateCutoff     int64  `json:"-"`
	GateShowAired      bool   `json:"-"` // In the date fallback, a series still needs evidence that it aired.
	EpisodeGateCutoff  int64  `json:"-"`
	GateNow            int64  `json:"-"`
	GateUpcomingMovies bool   `json:"-"`
	GateRev            uint64 `json:"-"`
	SharedGateRevision string `json:"-"` // Committed gate revision for browse cache keys.
	GateSeedCutoff     int64  `json:"-"` // Retained evidence admitted provisionally while the policy seeds.
	// Availability hidden-set seqs pin one evaluated hidden set (an
	// interval snapshot) across SQL reads on legacy read-only databases.
	HiddenMovieSeq   int64 `json:"-"`
	HiddenShowSeq    int64 `json:"-"`
	HiddenEpisodeSeq int64 `json:"-"`
	// ChildVisibility is the viewer policy evaluated on hydrated episodes.
	ChildVisibility *Filter `json:"-"`
	// MovieFilter and EpisodeFilter carry per-kind share predicates across
	// mixed movie+episode shelf queries (RecentPage, OnDeckPageSince).
	MovieFilter             *Filter            `json:"-"`
	EpisodeFilter           *Filter            `json:"-"`
	RuleVisibility          string             `json:"-"` // owner-only rules browser: hidden, shown or all
	ApplyCanonicalInPreview bool               `json:"-"` // filter-library rules preview keeps canonical rules
	PreviewRules            []LibraryExclusion `json:"-"`
	PreviewFallback         string             `json:"-"`
	ExtraRules              []LibraryExclusion `json:"-"` // saved rules on a filter library
	ExtraFallback           string             `json:"-"`
	TabRules                []LibraryExclusion `json:"-"` // saved filters on a library or view tab
	TabFallback             string             `json:"-"`
	KnownAddedDate          bool               `json:"-"` // only released/aired titles, before pagination
	// ExcludeKeys applies local visibility policy before counting and pagination.
	ExcludeKeys          []RatingKey `json:"-"`
	StepAsideProtocol    Protocol    `json:"-"`
	StepAsideRevision    uint64      `json:"-"`
	StepAsideSessionKeys []RatingKey `json:"-"`
	// IncludeKeys, when set, restricts the page to these keys before
	// counting and pagination. An empty list matches nothing.
	IncludeKeys []RatingKey `json:"-"`
	// CollectionMembers, when non-zero, restricts the page to the
	// materialised members of the owner collection with this id before
	// counting and pagination. It is a SQL semi-join on collections_members,
	// so a collection library pages in one statement whatever its size. A
	// deleted collection (no members) matches nothing.
	CollectionMembers int64    `json:"-"`
	CatalogueSources  []string `json:"catalogueSources,omitempty"`
	// ExcludeGenres and ExcludeKeywords remove viewer-blocked facts before
	// counting and pagination. Matching is case-insensitive.
	ExcludeGenres          []string        `json:"-"`
	ExcludeKeywords        []string        `json:"-"`
	RequireViewerTags      []string        `json:"-"`
	ExcludeTags            []string        `json:"-"`
	RequireAnyTags         []string        `json:"-"`
	AnyOwnerTag            bool            `json:"-"`
	AddedAfter             int64           `json:"-"`              // inclusive Unix timestamp bound on added/release time
	AddedBefore            int64           `json:"-"`              // inclusive Unix timestamp bound on added/release time
	UpdatedAfter           int64           `json:"-"`              // inclusive Unix timestamp bound on metadata update time
	UpdatedBefore          int64           `json:"-"`              // inclusive Unix timestamp bound on metadata update time
	Type                   MediaType       `json:"type,omitempty"` // movie or show
	Genres                 []string        `json:"genres,omitempty"`
	ReleaseGate            string          `json:"releaseGate,omitempty"`            // admitted, held, unknown in current policy snapshot
	Playable               string          `json:"playable,omitempty"`               // yes or unknown from fresh local evidence
	DebridCached           string          `json:"debridCached,omitempty"`           //
	Qualities              []string        `json:"qualities,omitempty"`              // known 4k, hdr, dv, atmos release facts
	EvidenceResolutions    []string        `json:"evidenceResolutions,omitempty"`    // 4k, 1080p, 720p, sd from fresh release evidence
	EvidenceHDR            []string        `json:"evidenceHdr,omitempty"`            // dv, hdr10, sdr from fresh release evidence
	EvidenceAudioLanguages []string        `json:"evidenceAudioLanguages,omitempty"` // normalized audio language codes from fresh release evidence
	Anime                  bool            `json:"anime,omitempty"`                  // positive canonical anime keyword
	Kids                   bool            `json:"kids,omitempty"`                   // positive canonical Kids genre
	Tags                   []string        `json:"tags,omitempty"`                   // owner annotations, distinct from provider keywords
	Keywords               []string        `json:"keywords,omitempty"`               // every keyword must match (case-insensitive)
	TagNames               []string        `json:"tagNames,omitempty"`               // any name matches an owner tag or a provider keyword (MediaBrowser Tags)
	YearFrom               int             `json:"yearFrom,omitempty"`
	YearTo                 int             `json:"yearTo,omitempty"`
	Years                  []int           `json:"years,omitempty"`
	ExcludeYears           []int           `json:"excludeYears,omitempty"`
	MinVotes               int             `json:"minVotes,omitempty"`
	MaxVotes               int             `json:"maxVotes,omitempty"`
	MinPopularity          float64         `json:"minPopularity,omitempty"`
	MaxPopularity          float64         `json:"maxPopularity,omitempty"`
	DateAddedFrom          int64           `json:"dateAddedFrom,omitempty"` // release/air date, never insertion
	DateAddedTo            int64           `json:"dateAddedTo,omitempty"`
	EtherAddedFrom         int64           `json:"etherAddedFrom,omitempty"`
	EtherAddedTo           int64           `json:"etherAddedTo,omitempty"`
	Statuses               []string        `json:"statuses,omitempty"`
	MinSeasons             int             `json:"minSeasons,omitempty"`
	MaxSeasons             int             `json:"maxSeasons,omitempty"`
	MinEpisodes            int             `json:"minEpisodes,omitempty"`
	MaxEpisodes            int             `json:"maxEpisodes,omitempty"`
	MinRating              float64         `json:"minRating,omitempty"`
	MaxRating              float64         `json:"maxRating,omitempty"`
	MaxRatingExclusive     bool            `json:"maxRatingExclusive,omitempty"`
	ExcludeRatings         []float64       `json:"excludeRatings,omitempty"`
	MaxRuntime             time.Duration   `json:"maxRuntime,omitempty"`
	MinRuntime             time.Duration   `json:"minRuntime,omitempty"`
	ExcludeRuntimes        []time.Duration `json:"excludeRuntimes,omitempty"`
	Languages              []string        `json:"languages,omitempty"`
	Countries              []string        `json:"countries,omitempty"`
	ExcludeCountries       []string        `json:"excludeCountries,omitempty"`
	ContentRatings         []string        `json:"contentRatings,omitempty"`
	ExcludeContentRatings  []string        `json:"excludeContentRatings,omitempty"`
	MaxContentRating       string          `json:"maxContentRating,omitempty"` // per-user limit
	// SaferPlexRating applies cached Plex content-rating levels in SQL
	// together with MaxContentRating so paging and counts stay correct.
	SaferPlexRating bool `json:"-"`

	Collection         int64          `json:"collection,omitempty"`
	Collections        []int64        `json:"collections,omitempty"`
	ExcludeCollections []int64        `json:"excludeCollections,omitempty"`
	Person             int64          `json:"person,omitempty"` // cast or crew TMDB id
	Credits            []CreditFilter `json:"credits,omitempty"`
	Studio             string         `json:"studio,omitempty"`
	Studios            []string       `json:"studios,omitempty"` // Match any of these studio names.
	StudioFilters      []StringFilter `json:"studioFilters,omitempty"`
	FirstCharacter     string         `json:"firstCharacter,omitempty"`
	// NameStartsWith, NameStartsWithOrGreater and NameLessThan are
	// Jellyfin and Emby's alphabet jump: bounds on the sort title in the
	// same order as FirstCharacter's buckets (catalog sort_name.go).
	NameStartsWith          string              `json:"nameStartsWith,omitempty"`
	NameStartsWithOrGreater string              `json:"nameStartsWithOrGreater,omitempty"`
	NameLessThan            string              `json:"nameLessThan,omitempty"`
	Query                   string              `json:"query,omitempty"`  // title / in-library search query
	Facets                  map[string][]string `json:"facets,omitempty"` // plugin library facet bucket filters (OR within field, AND across fields)
	TitleFilters            []StringFilter      `json:"titleFilters,omitempty"`
	ReleasedFilters         []DateFilter        `json:"releasedFilters,omitempty"`
	// MinContentRating is an additive share-policy predicate (plex.tv share
	// filters). It does not replace MaxContentRating or ContentRatings.
	MinContentRating string `json:"-"`
	// IncludeCollectionNames / ExcludeCollectionNames match
	// Title.CollectionName (plex.tv share label filters). A title
	// without a collection name passes an exclusion, but not an inclusion:
	// nothing shows that it carries the label.
	IncludeCollectionNames []string `json:"-"`
	ExcludeCollectionNames []string `json:"-"`
}

// BrowseSeekable reports whether Browse continues a page after AfterKey in
// q's sort order: one media type and one sort over a stored column (or the
// key order). Other queries ignore AfterKey.
func BrowseSeekable(q BrowseQuery) bool {
	if q.CursorPage || q.SortLastViewed || q.Filter.LocalFileAdded || len(q.SecondarySorts) > 0 || (q.Filter.Type != TypeMovie && q.Filter.Type != TypeShow) {
		return false
	}
	switch q.Sort {
	case SortTitle, SortPopularity, SortRating, SortYear, SortReleased, SortDuration, SortAdded, SortUpdated:
		return true
	}
	return false
}

type BrowseQuery struct {
	// TalliedTotalOnly limits cheap totals to cached counts and maintained tallies.
	TalliedTotalOnly bool

	// DirectTitleUnion retries a root page without a cached rank or count.
	DirectTitleUnion bool

	// CursorPage selects the console keyset path. AfterKey is also the exclusive
	// keyset cursor for SortKey exports, and for a single-type page with one
	// scalar sort (title, popularity, rating, year, released, duration, or
	// added for movies and series) it continues after that title in the
	// sort order, with Offset counted from it. A seek whose title no longer
	// matches fails with ErrSeekUnavailable; the caller pages by offset.
	CursorPage bool
	AfterKey   RatingKey

	// PlaylistSource evaluates a saved smart membership before applying this
	// query's filters and optional episode-to-parent projection.
	PlaylistSource      *BrowseQuery
	PlaylistSourceLimit int
	// PlaylistLimit caps filtered results after applying the request sort.
	PlaylistLimit int
	// PlaylistSummaryOnly skips fetching detail rows for a smart playlist.
	PlaylistSummaryOnly bool

	SortLastViewed bool
	SortViewerID   int64
	Filter         Filter
	Sort           SortOrder
	Desc           bool
	SecondarySorts []SortSpec
	// SortTerms orders Plex browse results, with the rating key as the final tie.
	SortTerms []BrowseSortTerm
	Offset    int
	Limit     int
	// NoTotal skips counting the filter's matches, which reads every title
	// the filter admits. Page.Total is then offset plus the items returned.
	NoTotal bool
	// CheapTotal, when set alongside NoTotal, returns an exact Page.Total
	// (with Page.TotalExact = true) only when an exact count is available
	// cheaply (tallies, cached counts, or bounded index counts). Otherwise
	// it skips counting and leaves Page.TotalExact false.
	CheapTotal bool
	// SuppressExpand skips starting background plugin facet or person
	// expansion when sampling rows or fanning out search queries.
	SuppressExpand bool
	// ListRows reads a key-ordered (SortKey) page as list rows instead of
	// full titles (an export). Other page shapes ignore it.
	ListRows *ListRows
	// ListDisplayFacts reads a browse page with presentation and
	// visibility facts, without credits, trailers or alternate titles.
	ListDisplayFacts bool
	// ListPolicyFacts reads title rows and only the extra facts the active
	// catalogue and viewer policies need. Use it for cards with no fact filters.
	ListPolicyFacts bool
	// VoteCountSample reads the ordered popularity window for a rating
	// threshold. Its rows are for sampling vote counts, not for display.
	VoteCountSample bool
}

// ListRows asks a key-ordered Browse page for a whole-library export's rows:
// each title with Facts, what the catalogue's own policy reads for the
// viewer (browsing rules, the release gate), and its directors and first
// three cast members, but no other credits, alternative titles or aired
// season and episode counts (a series keeps its stored ones). A title
// Detail reports (one the caller judges on its full facts) comes back in
// full. Partial titles never enter a shared cache.
type ListRows struct {
	Facts       TitleFacts
	Detail      func(Title) bool
	OmitCredits bool
	// OmitAddedTime skips computing the latest aired date and aired counts
	// for projections that display neither.
	OmitAddedTime bool
}

type Page struct {
	Items []Title
	Total int
	// PlaylistItemIDs parallels Items for pages over a stored playlist.
	PlaylistItemIDs []int64
	// PlaylistDurationSec is the sum of stored runtimes before paging a smart playlist.
	PlaylistDurationSec int64
	// PlaylistOccurrences parallels Items for pages over a stored playlist.
	PlaylistOccurrences []int
	// TotalExact reports whether Total is an exact count of all items matching
	// the query (never a page-window estimate).
	TotalExact bool
	// ScanTruncated reports that a bounded plugin candidate scan stopped
	// before it could fill the requested page or exhaust the candidates.
	ScanTruncated bool
	// Expanding reports whether a background plugin facet or person expansion
	// is currently running for this slice.
	Expanding bool
}

// AiredEpisodeTally counts one show's stored, aired episodes for a viewer
// without reading them.
type AiredEpisodeTally struct {
	// Total is every aired episode of the show, the total the aired
	// episode listing reports.
	Total int
	// Seasons counts, by season number, the aired episodes not in Judge and
	// how many of those the viewer has played.
	Seasons map[int]EpisodeTally
	// Judge are the aired episodes the counts leave out: released after the
	// settled time, or named by the caller.
	Judge []RatingKey
}

// EpisodeTally is a count of aired episodes and how many were played.
type EpisodeTally struct {
	Aired, Played int
}

// IndexedOwnedCollectionPager can skip and count deterministic collections
// in SQL while passing rule-dependent collections through the caller's policy.
type IndexedOwnedCollectionPager interface {
	IndexedOwnedCollections(context.Context, *User, MediaType, *Filter, int, int,
		func([]Collection) ([]Collection, error),
	) ([]Collection, int, bool, error)
}

// Catalog is Ether's library: a local mirror of a TMDB slice plus on-demand
// fetches for anything else.
type Catalog interface {
	Get(ctx context.Context, key RatingKey) (*Title, error)
	// Children: seasons of a show, episodes of a season.
	Children(ctx context.Context, key RatingKey) ([]Title, error)
	// Grandchildren: all episodes of a show.
	Grandchildren(ctx context.Context, key RatingKey) ([]Title, error)
	Browse(ctx context.Context, q BrowseQuery) (Page, error)
	// Search reaches all of TMDB; matched titles join the browsable set.
	Search(ctx context.Context, query string, types []MediaType, limit int) ([]Title, error)
	// Lists from TMDB: "trending_day", "trending_week", "top_rated", "now_playing", "popular", "airing_today", "upcoming".
	List(ctx context.Context, list string, t MediaType, limit int) ([]Title, error)
	Similar(ctx context.Context, key RatingKey, limit int) ([]Title, error)
	Collection(ctx context.Context, tmdbCollection int64) (name string, items []Title, err error)
	// Facets for filter UIs: "genre", "year", "decade", "contentRating", "studio", "country".
	Facet(ctx context.Context, t MediaType, facet string) ([]FacetValue, error)
	// NextEpisode returns the episode after the given one, or ErrNotFound.
	NextEpisode(ctx context.Context, episode RatingKey) (*Title, error)
	// ByExternalID looks up a title by imdb ("tt123") or tvdb id.
	ByExternalID(ctx context.Context, source, id string) (*Title, error)
}

// CatalogSchedule exposes metadata-only placeholders when the owner opts in.
// Only dated, unaired episodes of an already airing regular season are returned.
// Callers must authorize the parent season and each episode for the viewer,
// render no media/playback links, and use the same scope for artwork. Ordinary
// Catalog methods remain released-only; this interface never authorizes playback.
type CatalogSchedule interface {
	ScheduledEpisodes(context.Context, RatingKey) ([]Title, error)
}

// StoredTitleLookup reads local metadata without remote discovery. Callers
// must apply their own authorization before exposing the returned title.
type StoredTitleLookup interface {
	StoredTitle(context.Context, RatingKey) (*Title, error)
}

type FacetValue struct {
	ID    string `json:"id,omitempty"` // Stable namespace-aware neutral identifier.
	Key   string `json:"key"`
	Title string `json:"title"`
	Count int    `json:"count"`
	// Labels are the equivalent values Key stands for, where a facet groups
	// them (content-rating levels list every board's label).
	Labels []string `json:"labels,omitempty"`
}

// ImageURL returns a full TMDB image URL for a path and size ("w500", "original").
type ImageURLFunc func(path, size string) string

// ---------------------------------------------------------------------------
// Collections and hubs (internal/collections, internal/recommend)

// Hub is a Home row or a section row.
type Hub struct {
	TitleMessage   *rowtext.Message `json:"-"`
	RankedTop10    bool             `json:"rankedTop10,omitempty"`
	ID             string           `json:"id"` // stable identifier, e.g. "trending.week.movie"
	Title          string           `json:"title"`
	Type           MediaType        `json:"type"`            // item type in the row ("mixed" allowed via "")
	Context        string           `json:"context"`         // Plex hub context, e.g. "hub.movie.recentlyreleased"
	Style          string           `json:"style,omitempty"` // "shelf", "hero", "clip"
	PreviewOnFocus bool             `json:"previewOnFocus,omitempty"`
	Promoted       bool             `json:"promoted"` // show on Home
	Items          []Title          `json:"items"`
	Collections    []Collection     `json:"collections,omitempty"`
	More           bool             `json:"more"`
	Key            RatingKey        `json:"key,omitempty"` // backing collection, if any
	// ItemCount carries rendered availability when a front end retains the
	// actual metadata and asks only for row placement.
	ItemCount int `json:"itemCount,omitempty"`

	// Backfill contains eligible alternatives for cross-row dedupe.
	Backfill []Title `json:"-"`
	// PublishedItems is the selected row before a smaller preview is cut.
	PublishedItems []Title `json:"-"`

	// ItemBadges are localized labels specific to the title’s membership in this row.
	ItemBadges map[RatingKey]string `json:"-"`
	// CollectionEdited avoids applying the same row rules again in an adapter.
	CollectionEdited bool `json:"-"`
}

type NetworkCardArtwork struct {
	LogoPath       string `json:"logoPath,omitempty"`
	LogoURL        string `json:"logoUrl,omitempty"`
	BrandColor     string `json:"brandColor,omitempty"`
	LogoIsWordmark bool   `json:"logoIsWordmark,omitempty"`
}

type Collection struct {
	Folder         string    `json:"-"` // Existing collection folder used for client grouping.
	RankedTop10    bool      `json:"rankedTop10,omitempty"`
	PreviewOnFocus bool      `json:"previewOnFocus,omitempty"`
	Key            RatingKey `json:"key"`
	Title          string    `json:"title"`
	SortTitle      string    `json:"sortTitle,omitempty"`
	Summary        string    `json:"summary,omitempty"`
	Kind           string    `json:"kind"` // "franchise", "trending", "smart", "user"
	Type           MediaType `json:"type"`
	Filter         *Filter   `json:"filter,omitempty"` // smart
	Sort           SortOrder `json:"sort,omitempty"`
	OwnerUserID    int64     `json:"ownerUserId,omitempty"` // 0 = server-wide
	PosterPath     string    `json:"posterPath,omitempty"`
	BackdropPath   string    `json:"backdropPath,omitempty"`
	ChildCount     int       `json:"childCount"`
	LogoPath       string    `json:"logoPath,omitempty"`
	BrandColor     string    `json:"brandColor,omitempty"`
	LogoIsWordmark bool      `json:"logoIsWordmark,omitempty"`
	Upcoming       bool      `json:"upcoming,omitempty"` // admits scoped future placeholders
	// UpdatedAt changes when the collection's members or artwork change, so
	// Plex clients refetch artwork (additive).
	UpdatedAt time.Time `json:"updatedAt,omitempty"`
	// MemberLimit is the authored cap, applied after selecting eligible members.
	MemberLimit int `json:"-"`
	// MembershipRevision identifies ordered source membership, including changes
	// within one timestamp tick. Internal only; wire protocols choose their token.
	MembershipRevision  string    `json:"-"`
	CreatedAt           time.Time `json:"-"`
	GeneratedPoster     bool      `json:"-"`
	NetworkFallbackLogo string    `json:"-"`
	// SharedCatalogueMembers means serving can only narrow the published
	// shared catalogue membership.
	SharedCatalogueMembers bool `json:"-"`
}

// OwnedCollectionLister lists the collections the owner made or can browse,
// without the movie franchises the catalogue derives. Listing franchises
// groups the whole movie library, so a search never does it.
type OwnedCollectionLister interface {
	ListOwned(ctx context.Context, user *User, t MediaType) ([]Collection, error)
}

type Collections interface {
	List(ctx context.Context, user *User, t MediaType) ([]Collection, error)
	Get(ctx context.Context, user *User, key RatingKey) (*Collection, error)
	Items(ctx context.Context, user *User, key RatingKey, offset, limit int) (Page, error)
	CreateSmart(ctx context.Context, c Collection) (*Collection, error)
	DeleteSmart(ctx context.Context, key RatingKey) error
}

type CollectionCardHeaders interface {
	CollectionCardHeaders(context.Context, *User, []RatingKey) (map[RatingKey]*Collection, error)
}

type CollectionCardMember struct {
	Position       int64
	Key            RatingKey
	CatalogAddedAt time.Time
}

type CollectionCardMembers interface {
	CollectionCardPage(ctx context.Context, viewer *User, key RatingKey, after int64, offset, limit int) ([]CollectionCardMember, string, error)
}

// CollectionLayoutMembers reads the bounded members of an owner collection card.
type CollectionLayoutMembers interface {
	CollectionLayoutMembers(context.Context, *User, RatingKey) (Collection, []CollectionCardMember, error)
}

// CollectionPlaceholder resolves a future title only through a visible,
// saved collection in which it is currently a member for this viewer.
type CollectionPlaceholder interface {
	AllowsPlaceholders(context.Context, *User, RatingKey, string) bool
	Placeholder(context.Context, *User, RatingKey, RatingKey, string) (*Title, error)
	FindPlaceholder(context.Context, *User, RatingKey, string) (*Title, RatingKey, error)
}

// Recommender produces per-user Home and section rows.
type Recommender interface {
	// HomeHubs are the rows on the Home screen across both sections.
	HomeHubs(ctx context.Context, user *User, limit int) ([]Hub, error)
	// SectionHubs are the rows at the top of a library section.
	SectionHubs(ctx context.Context, user *User, t MediaType, limit int) ([]Hub, error)
	// Related are rows on a detail page ("More like this", franchise).
	Related(ctx context.Context, user *User, key RatingKey, limit int) ([]Hub, error)
}

// ---------------------------------------------------------------------------
// Watch state (internal/state)

// ReadingProgress records a viewer's reading position inside a book item.
type ReadingProgress struct {
	Locator    string    `json:"locator"`
	Fraction   float64   `json:"fraction"`
	Label      string    `json:"label,omitempty"`
	ObservedAt time.Time `json:"observedAt,omitempty"`
	UpdatedAt  time.Time `json:"updatedAt"`
}

// ReadingState is an optional interface implemented by State stores that
// persist book reading progress alongside video/audio watch state.
type ReadingState interface {
	SetReadingProgress(ctx context.Context, userID int64, key RatingKey, progress ReadingProgress) error
}

type WatchStatus struct {
	Key             RatingKey        `json:"key"`
	ViewOffset      time.Duration    `json:"viewOffset"`
	ViewCount       int              `json:"viewCount"`
	LastViewedAt    time.Time        `json:"lastViewedAt,omitempty"`
	LastRatedAt     time.Time        `json:"lastRatedAt,omitempty"`
	UserRating      float64          `json:"userRating,omitempty"` // 0-10
	InWatchlist     bool             `json:"inWatchlist,omitempty"`
	IsFavorite      bool             `json:"isFavorite,omitempty"`      // Derived from the viewer’s favorites set.
	IsNotInterested bool             `json:"isNotInterested,omitempty"` // Derived from the viewer’s recommendation exclusions.
	Duration        time.Duration    `json:"duration,omitempty"`
	Reading         *ReadingProgress `json:"reading,omitempty"`
	UpdatedAt       time.Time        `json:"updatedAt"`
}

type HistoryEntry struct {
	Snapshot  *Title    `json:"snapshot,omitempty"`
	ID        int64     `json:"id"`
	DeviceID  int64     `json:"deviceId"`
	ViewType  int       `json:"viewType"`
	UserID    int64     `json:"userId"`
	Key       RatingKey `json:"key"`
	ViewedAt  time.Time `json:"viewedAt"`
	Completed bool      `json:"completed"`
}

// HistoryCursor identifies a raw row in second and ID order.
type HistoryCursor struct {
	Second, ID int64
}

// HistoryQuery selects persisted viewing events before applying a bounded page.
type HistoryQuery struct {
	Kind             KeyKind
	UserID           int64 // zero selects all accounts (owner only at the protocol boundary)
	Key              RatingKey
	DeviceID         *int64
	ViewType         int
	Since, Until, At *int64 // Unix seconds, inclusive
	Asc              bool
	Offset, Limit    int
}
type HistoryCount struct {
	Key    RatingKey
	Count  int
	LastAt int64
	Users  []int64
}
type HistoryTopStore interface {
	HistoryTop(context.Context, HistoryQuery, KeyKind) ([]HistoryCount, error)
	LifetimeUsers(context.Context, RatingKey, HistoryQuery) ([]HistoryCount, error)
}

// CompletedHistoryStore lists the distinct keys a viewer completed in
// [from, to), latest completion first, one entry per key, only of kinds when
// any are given, a page at a time (limit <= 0 is every entry), and counts the distinct films and shows among
// them (Year in Review).
type CompletedHistoryStore interface {
	CompletedBetween(ctx context.Context, userID int64, from, to time.Time, kinds []KeyKind, offset, limit int) ([]HistoryEntry, error)
	CompletedCounts(ctx context.Context, userID int64, from, to time.Time) (movies, shows int, err error)
}
type HistoryStore interface {
	QueryHistory(context.Context, HistoryQuery) ([]HistoryEntry, error)
	HistoryByID(context.Context, int64, int64) (HistoryEntry, error)
	DeleteHistory(context.Context, int64, int64) error
}

type State interface {
	Get(ctx context.Context, userID int64, key RatingKey) (WatchStatus, error)
	GetMany(ctx context.Context, userID int64, keys []RatingKey) (map[RatingKey]WatchStatus, error)
	// Progress records a timeline update. Crossing 90% marks it watched.
	Progress(ctx context.Context, userID int64, key RatingKey, offset, duration time.Duration, state string) error
	Scrobble(ctx context.Context, userID int64, key RatingKey) error   // mark watched
	Unscrobble(ctx context.Context, userID int64, key RatingKey) error // mark unwatched
	Rate(ctx context.Context, userID int64, key RatingKey, rating float64) error
	// OnDeck: in-progress items and next episodes, most recent first.
	InProgress(ctx context.Context, userID int64, limit int) ([]WatchStatus, error)
	History(ctx context.Context, userID int64, since time.Time, limit int) ([]HistoryEntry, error)
	// InProgressAny lists keys in progress for any user (cache protection, prefetch).
	InProgressAny(ctx context.Context) ([]RatingKey, error)
}

// Playlists are user-created lists.
type Playlist struct {
	Key       RatingKey `json:"key"`
	UserID    int64     `json:"userId"`
	Title     string    `json:"title"`
	TitleSort string    `json:"-"`
	PosterTag string    `json:"-"`
	Smart     bool      `json:"smart"`
	SmartURI  string    `json:"-"`
	Audio     bool      `json:"-"` // derived from viewer-visible members
	GUID      string    `json:"-"`
	Summary   string    `json:"summary,omitempty"`
	AddedAt   time.Time `json:"addedAt"`
	ItemIDs   []int64   `json:"-"`
	// ItemAddedAt is when each item was added (zero for entries older than the record).
	ItemAddedAt []time.Time `json:"-"`
	Items       []RatingKey `json:"items"`
	UpdatedAt   time.Time   `json:"updatedAt"`
}

// PlaylistEdit updates only explicitly supplied fields.
type PlaylistEdit struct {
	Title     *string
	TitleSort *string
	Summary   *string
	SmartURI  *string
}
type PlaylistEditor interface {
	EditPlaylist(context.Context, int64, RatingKey, PlaylistEdit) (*Playlist, error)
}

// ErrPlaylistTooLarge indicates that an append would exceed the playlist capacity.
var ErrPlaylistTooLarge = errors.New("playlist exceeds maximum entry count")

// PlaylistMutation addresses members by stable item identity.
type PlaylistMutation struct {
	Operation    string
	Items        []RatingKey
	ItemID       int64
	AfterID      int64
	BeforeID     int64
	ItemIDs      []int64 // batch removal
	VisibleFront []int64 // move before the first of these still-visible entries
	KeepOrder    bool    // validate the target and anchor for an already-satisfied move
	MaxItems     int     // optional append capacity
	SkipSnapshot bool    // caller only needs the change count or error
}
type PlaylistMutator interface {
	MutatePlaylist(context.Context, int64, RatingKey, PlaylistMutation) (*Playlist, int, error)
}

// SmartPlaylists persists a section query for evaluation at read time.
type SmartPlaylists interface {
	CreateSmartPlaylist(ctx context.Context, userID int64, title, uri string) (*Playlist, error)
}

type HomePlaylistCard struct {
	Playlist Playlist
	Count    int
	Duration int64
	Audio    bool
}

type Playlists interface {
	List(ctx context.Context, userID int64) ([]Playlist, error)
	Get(ctx context.Context, userID int64, key RatingKey) (*Playlist, error)
	Create(ctx context.Context, userID int64, title string, items []RatingKey) (*Playlist, error)
	Add(ctx context.Context, userID int64, key RatingKey, items []RatingKey) error
	Remove(ctx context.Context, userID int64, key RatingKey, itemIndex int) error
	Move(ctx context.Context, userID int64, key RatingKey, from, to int) error
	Delete(ctx context.Context, userID int64, key RatingKey) error
}

// ---------------------------------------------------------------------------
// Users and auth (internal/plextv, internal/auth)

type Auth interface {
	// Authenticate maps an X-Plex-Token to a user with access to this server.
	Authenticate(ctx context.Context, token string) (*User, error)
	Users(ctx context.Context) ([]User, error)
	UpdateUser(ctx context.Context, u User) error
	Owner(ctx context.Context) (*User, error)
}

// ---------------------------------------------------------------------------
// Indexers and resolver (internal/newznab, internal/resolver)

type SearchRequest struct {
	animeNames *AnimeEntryNames
	// UsenetOnly skips torrent discovery and debrid cache enquiries during
	// a search for playback configured to use only Usenet.
	UsenetOnly bool `json:"-"`
	// Daily allows air dates to identify episodes for shows with different
	// release numbering and directs eligible sources to search by date.
	Daily bool `json:"-"`
	// BroadcastEpisodes is the local schedule around Released, by UTC calendar day.
	// A nil map means adjacent-date uniqueness could not be checked.
	BroadcastEpisodes map[string][]EpisodeNumber `json:"-"`

	// ItemKey is the catalogue item that owns the result, even for an episode
	// searched under its series identity.
	ItemKey        RatingKey `json:"-"`
	ArrTitleKey    RatingKey `json:"-"`
	ArrEpisodeTVDB int64     `json:"-"`
	AttachedKey    RatingKey `json:"-"`
	AttachedOnly   bool      `json:"-"`
	// Fresh bypasses completed indexer search results while retaining the
	// same cache key for the new answer.
	Fresh bool `json:"-"`
	// Category is an explicit Newznab category list for a generic plugin search.
	Category string
	// CategoryKey selects an owner override for the calling plugin kind.
	CategoryKey string
	// SourceLibrary is the plugin owning the library being searched. It is set by the host.
	SourceLibrary string
	// Lookup is an optional typed lookup on a category search; only plugin
	// sources that declared its type read it (additive).
	Lookup        *SourceLookup
	Type          MediaType        // movie or episode
	IDs           IDs              // movie ids, or the show's ids for episodes
	EpisodeSource MetadataSourceID // provider whose coordinates this episode search uses
	EpisodeOrder  EpisodeOrder     `json:"-"` // episode order whose coordinates this search uses
	Title         string
	// ManualQuery is the owner's literal indexer query. Title and the
	// numbering fields hold the parsed release identity.
	ManualQuery   string `json:"-"`
	OriginalTitle string // optional original-language or canonical title (additive)
	// EnglishTitle is TMDB's primary en-US title when the catalogue language
	// is non-English; matching only, never part of a query or cache key (additive).
	EnglishTitle string `json:"-"`
	Year         int
	Season       int
	Episode      int
	// AltSeason/AltEpisode are additional release numbers from independent release numbering (zero when unset).
	AltSeason             int
	AltEpisode            int
	ReleaseAliases        []EpisodeNumber
	ReleasePackTargets    []EpisodeNumber
	EpisodeCrosswalk      *EpisodeCrosswalkMatch `json:"-"`
	ReleaseNumberingKnown bool
	DisableSeasonSplits   bool     `json:"-"` // the owner selected release numbering
	ReleaseAliasesOnly    bool     // canonical discovery already ran; query additional forms only
	EpisodeTitle          string   // optional title used to distinguish same-numbered episodes
	SpecialTitles         []string `json:"SpecialTitles,omitempty"` // locally stored sibling special titles
	// AbsoluteEpisode is the episode's number counted from the series
	// start (0 = unknown), and Anime marks a series whose releases are
	// commonly numbered that way (additive).
	AbsoluteEpisode int
	// ShowEpisodeCount is the series total, or zero when unknown.
	ShowEpisodeCount int `json:",omitempty"`
	// Cour and CourEpisode are the 1-based cour (part) number within Season
	// and the 1-based episode number within that cour for multi-cour anime
	// seasons (0 when unmapped or Cour 1).
	Cour        int
	CourEpisode int
	// CourTVDBSeason and CourTVDBEpisode are the anime-lists TVDB season and
	// episode for an offset TMDB anime season entry (0 when unmapped).
	CourTVDBSeason  int
	CourTVDBEpisode int
	Anime           bool
	// AlternativeTitles are other names of the movie or series (TMDB
	// alternative titles) a release name may use; matching only, never
	// part of a query or cache key (additive).
	AlternativeTitles []string `json:"-"`
	// Released is when the movie came out or the episode aired (zero when
	// unknown). Indexer caches keep results for older titles longer; never
	// part of a query or cache key (additive).
	Released time.Time `json:"-"`
}

// CanSearchByAirDate reports whether this is a regular episode with a
// catalogue date, rather than a manual, category, pack or alias search.
func (r SearchRequest) CanSearchByAirDate() bool {
	return r.Type == TypeEpisode && !r.Anime && r.Season > 0 && r.Episode > 0 &&
		r.Category == "" && r.ManualQuery == "" && !r.ReleaseAliasesOnly && !r.Released.IsZero()
}

// AnimeEntryNames holds the request's local mapping generation and name matcher.
type AnimeEntryNames struct {
	Generation uint64
	Offset     int
	Known      func(string) bool
	Match      func(ReleaseInfo, SearchRequest) (allowed bool, sibling string)
	Span       func(string) (offset int, target bool, sibling string)
	Hash       func(context.Context, string) (target, sibling bool)
}

func (r SearchRequest) AnimeNames() *AnimeEntryNames { return r.animeNames }
func (r SearchRequest) WithAnimeNames(names *AnimeEntryNames) SearchRequest {
	r.animeNames = names
	return r
}

// AnimeEpisode limits entry matching to numbered seasons of flagged episodes.
func (r SearchRequest) AnimeEpisode() bool {
	return r.Anime && r.Type == TypeEpisode && r.Season > 0
}

// EffectiveEpisodeOrder returns the episode order whose coordinates this
// search uses, defaulting to EpisodeSource (or TMDB) aired order.
func (r SearchRequest) EffectiveEpisodeOrder() EpisodeOrder {
	order := r.EpisodeOrder
	if order.Source == "" {
		order.Source = r.EpisodeSource
	}
	return order.Normalized()
}

type Indexer interface {
	Name() string
	Search(ctx context.Context, req SearchRequest) ([]Release, error)
	FetchNZB(ctx context.Context, r Release) ([]byte, error)
}

// NativeLocalFileIndexer lists matching native local files (internal/localmedia)
// without querying remote indexers. Releases carry GUID "local-file:<id>".
type NativeLocalFileIndexer interface {
	NativeLocalFileReleases(context.Context, SearchRequest) []Release
}

type ResolveRequest struct {
	// RecoveryMaxHeight constrains fresh source discovery after repeated
	// playback stalls, including when the original quality floor was higher.
	RecoveryMaxHeight int
	// ClientDeliveryBudgetKbps is an advisory last-mile budget based on recent device stalls and measurements.
	ClientDeliveryBudgetKbps int
	// PreferVideoCodec softly preserves the representation family during background replacement.
	PreferVideoCodec string
	Title            *Title
	Client           ClientCaps
	User             *User
	// StepAside is a version-menu hint for titles held by another media server.
	StepAside bool
	// PlayedRelease is the release this viewer last played of the title
	// (the one a resume opens); Variants names Auto after it (additive).
	PlayedRelease string
	// ResumePlayback keeps an eligible played release as Auto while the viewer has a saved position.
	ResumePlayback bool
	// PlayedSelector is the version slot selector PlayedRelease fulfilled
	// (empty or Auto when played via Auto). When set to a non-Auto slot,
	// PlayedRelease stays behind that slot instead of replacing Auto.
	PlayedSelector string
	// PlayedReleaseRecord carries the persisted release record for
	// PlayedRelease when available (e.g. from playback_resume) so the slot
	// keeps its release metadata even after the search cache expires.
	PlayedReleaseRecord *Release
	// PresentedAudioLanguages are probed audio languages from a source the
	// client already shows, used only to avoid redundant version choices.
	PresentedAudioLanguages []string
	// Exclude releases already tried (failover).
	Exclude []string
	// SetAsideSlow skips prepared releases held back as a fallback because a
	// prior playback recorded a slow-delivery verdict for them.
	SetAsideSlow []string
	// ExcludeReleases excludes every copy/repost matching these releases
	// (same content/source/info/stream identity or normalized release name),
	// used for content-level rejections such as probed audio language mismatch.
	ExcludeReleases []Release
	// Prefer is a release ID to try first (the viewer picked a version in
	// Plex's "Play Version" picker). It is health-checked like any other
	// candidate; when it is unavailable, normal ranking applies (additive).
	Prefer string
	// PreferredOnly asks whether this explicit pick can open, without
	// validating an automatic fallback. Playback uses it when it already
	// holds a policy-checked remembered source to fall back to.
	PreferredOnly bool
}

type Resolver interface {
	// Resolve finds a healthy release. Returns ErrNotAvailable when nothing
	// acceptable exists.
	Resolve(ctx context.Context, req ResolveRequest) (*Resolution, error)
	// MarkBad records a release as broken so nobody gets it again.
	MarkBad(ctx context.Context, releaseID string, reason string) error
	// Available reports a cached availability answer without searching:
	// (known, available).
	Available(ctx context.Context, key RatingKey) (known bool, available bool)
}

// HealthChecker checks a sample of an NZB's articles exist (NNTP STAT).
// It also inspects archive headers: compressed or encrypted RARs and
// releases without a playable video file report healthy=false with a reason.
// Implemented by internal/stream.
type HealthChecker interface {
	Check(ctx context.Context, nzb []byte) (healthy bool, err error)
}

// ReleaseHealthChecker is a HealthChecker that is also told which release
// the NZB belongs to, so what the check reads (the PAR2 index, archive
// headers) lands in the segment cache under the ID a following Open uses.
// Optional: callers fall back to Check when it is not implemented
// (additive).
type ReleaseHealthChecker interface {
	HealthChecker
	CheckRelease(ctx context.Context, releaseID string, nzb []byte) (healthy bool, err error)
}

// CheckReleaseHealth runs hc.CheckRelease when hc implements it, else
// hc.Check.
func CheckReleaseHealth(ctx context.Context, hc HealthChecker, releaseID string, nzb []byte) (bool, error) {
	if rc, ok := hc.(ReleaseHealthChecker); ok {
		return rc.CheckRelease(ctx, releaseID, nzb)
	}
	return hc.Check(ctx, nzb)
}

// ---------------------------------------------------------------------------
// Usenet (internal/usenet)

type Priority int

const (
	PriorityLive      Priority = 0 // a viewer is waiting
	PriorityReadahead Priority = 1
	PriorityPrefetch  Priority = 2 // background; yields to live streams
)

// ArticleFetcher fetches and yEnc-decodes articles across the configured
// providers, primary first, backfilling from block accounts.
type ArticleFetcher interface {
	// Body returns the decoded payload of one article (one NZB segment).
	// Returns ErrArticleMissing when no provider has it.
	Body(ctx context.Context, messageID string, groups []string, prio Priority) ([]byte, error)
	// BodyPart is Body plus the article's yEnc =ybegin/=ypart header, which
	// gives the segment's exact byte range inside the posted file.
	BodyPart(ctx context.Context, messageID string, groups []string, prio Priority) ([]byte, ArticlePart, error)
	// Stat reports whether any provider has the article.
	Stat(ctx context.Context, messageID string) (bool, error)
}

// ErrArticleSuperseded is the cancel cause of a fetch whose article another
// fetch of the same slot already delivered. A fetcher may let a reply already
// on the wire finish and discard it, rather than break the connection.
var ErrArticleSuperseded = errors.New("article delivered by another fetch")

type readAheadRaisedKey struct{}

// WithReadAheadRaised marks a read-ahead fetch that a stream queued past its
// share of connections, on the fetcher's ReadAheadSlots report. A fetcher
// may send it second on a socket where pipelining pays.
func WithReadAheadRaised(ctx context.Context) context.Context {
	return context.WithValue(ctx, readAheadRaisedKey{}, true)
}

// ReadAheadRaised reports whether ctx carries WithReadAheadRaised.
func ReadAheadRaised(ctx context.Context) bool {
	raised, _ := ctx.Value(readAheadRaisedKey{}).(bool)
	return raised
}

// BurstArticleFetcher optionally borrows idle live-reserved capacity for a
// short, explicitly bounded bulk-read burst. Live waiters retain precedence.
// The deadline limits new burst admission, not already transmitted bytes.
type BurstArticleFetcher interface {
	BodyPartBurst(ctx context.Context, messageID string, groups []string, prio Priority, until time.Time) ([]byte, ArticlePart, error)
}

// ArticlePart is the yEnc header of one article. Begin and End are 1-based
// inclusive offsets in the posted file, as in =ypart; for single-part posts
// Begin is 1 and End is FileSize.
type ArticlePart struct {
	Name     string `json:"name"`
	FileSize int64  `json:"fileSize"`
	Part     int    `json:"part"`
	Total    int    `json:"total"`
	Begin    int64  `json:"begin"`
	End      int64  `json:"end"`
	// CRCChecked is set by a progressive fetch when the trailer carried a CRC
	// that applies to the part (pcrc32, or crc32 of a whole-file part) and
	// matched. It belongs to this copy alone and is never serialized.
	CRCChecked bool `json:"-"`
}

// ArticlePartValidator checks whether a decoded article belongs to the requested
// slot. It must be side-effect free: provider attempts (including hedges) can
// call it concurrently, and only the winning result may update the index.
type ArticlePartValidator func([]byte, ArticlePart) error

type articlePartValidatorKey struct{}

func WithArticlePartValidator(ctx context.Context, validate ArticlePartValidator) context.Context {
	return context.WithValue(ctx, articlePartValidatorKey{}, validate)
}

func ArticleValidator(ctx context.Context) ArticlePartValidator {
	validate, _ := ctx.Value(articlePartValidatorKey{}).(ArticlePartValidator)
	return validate
}

// ArticleProgress hears a live article while its body arrives. Only a live
// fetch that starts its own unpipelined BODY reports; a copy from another
// provider or a retry reports into a new buffer. Whether the copy that is
// finally returned passed a CRC is on its ArticlePart (CRCChecked).
type ArticleProgress struct {
	// Prefix gets the yEnc header and the bytes decoded so far, which are
	// never rewritten. Nothing in them is checked yet.
	Prefix func(ArticlePart, []byte)
}

// ProgressiveArticleFetcher is the opt-in path for a read that can consume an
// article prefix. A nil progress value or callback requests CRC provenance
// without any reports.
type ProgressiveArticleFetcher interface {
	BodyPartProgress(context.Context, string, []string, Priority, *ArticleProgress) ([]byte, ArticlePart, error)
}

// ---------------------------------------------------------------------------
// Stream engine (internal/stream)

// MediaSource is a seekable byte stream of one playable file (the video file
// inside a release, after NZB/RAR/7z unwrapping).
type MediaSource interface {
	io.ReaderAt
	Size() int64
	Name() string // file name inside the release, e.g. "Movie.2024.1080p.mkv"
	ReleaseID() string
	Close() error
}

// OriginSource is implemented by a MediaSource that can name the service its
// bytes come from, such as "Real-Debrid" (additive). Sources without it are
// Usenet.
type OriginSource interface {
	Origin() string
}

// SessionSourceReporter is implemented by a MediaSource that can tell, for one
// playback session (PlaybackRead.PlayID), how many article bytes its reads
// obtained, each article once however often it was re-read: fetched from
// providers for the session, or from a cache (stored on disk earlier, another
// listing's copy, or fetched for another viewer of the same file).
type SessionSourceReporter interface {
	SessionSourceBytes(playID string) (fetched, cached int64)
}

// MIMESource is implemented by a MediaSource that knows its declared media
// MIME type (for example a plugin kind stream declaring audio/flac or
// application/epub+zip).
type MIMESource interface {
	MIME() string
}

// DirectSourceLink is one provider-issued URL for a source's file: the same
// bytes Ether reads, at an address a client may fetch by itself. Edge names
// the host in the URL so a redirect is auditable without logging a signed
// link; it is display metadata, never part of the address.
type DirectSourceLink struct {
	Addon      bool
	CachedHead bool
	URL        string
	Provider   string
	Edge       string
	Expires    time.Time
}

// DirectURLSource is implemented by a MediaSource whose bytes also exist at a
// provider URL that authorises its own read (additive). A frontend may then
// redirect a client to that URL instead of relaying the bytes itself, which
// lets the client re-decide its connection on every request rather than
// inheriting the one route Ether's session pinned. ok is false when no live
// URL is held, or when fetching it needs something a client cannot provide
// (an addon's request headers, a private route, an expired signature).
type DirectURLSource interface {
	DirectURL() (link DirectSourceLink, ok bool)
}

// ArchiveVolumeSource is implemented by a MediaSource backed by one or more
// raw archive volume streams (such as a compressed or solid RAR/7z/ZIP set on
// Usenet) that a caller can extract through an archive reader. Calling
// ArchiveVolumes hands volume inspection to the caller; closing the parent
// MediaSource closes all returned volume MediaSources.
type ArchiveVolumeSource interface {
	ArchiveVolumes() (volumes []MediaSource, format string, member string)
}

// ResolvedMemberSource is implemented by a MediaSource that has already
// extracted or planned the target archive member, so callers should not unwrap
// an outer archive a second time using release.fileHint.
type ResolvedMemberSource interface {
	ResolvedArchiveMember() bool
}

// CompressedZipMemberSource is implemented by a MediaSource backed by the raw
// compressed byte stream of a single member inside a provider's server-side
// ZIP archive (such as a deflate-compressed entry inside a TorBox auto-zip).
// Callers capable of archive extraction decode the stream using method,
// uncompressedSize and expectedCRC32 and continue container and digest checks
// on the decoded member.
type CompressedZipMemberSource interface {
	CompressedZipMember() (name string, method uint16, uncompressedSize int64, expectedCRC32 uint32)
}

// NZBProbeOpener opens an NZB at background priority for bounded metadata
// reads, or ahead of background work when a viewer waits (WithAwaitedProbe).
type NZBProbeOpener interface {
	OpenForProbe(ctx context.Context, releaseID string, nzbData []byte) (MediaSource, error)
}

type Engine interface {
	// Open builds the byte-offset index for the main video file of an NZB.
	Open(ctx context.Context, releaseID string, nzb []byte) (MediaSource, error)
	// Prefetch warms [offset, offset+length) at background priority.
	Prefetch(ctx context.Context, releaseID string, nzb []byte, offset, length int64) error
}

// SegmentCache stores decoded segments on disk under an LRU budget.
type SegmentCache interface {
	Get(releaseID string, segment int) ([]byte, bool)
	Put(releaseID string, segment int, data []byte) error
	// Pin protects every segment of a release from eviction.
	Pin(releaseID string, reason string) error
	Unpin(releaseID string, reason string) error
	Usage() (used, budget int64)
}

// ---------------------------------------------------------------------------
// Transcoder (internal/transcode)

// ImageSubtitleWindowFormat returns the canonical wire codec for a Vela
// bitmap subtitle declaration.
func ImageSubtitleWindowFormat(codec string) string {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "pgs", "pgssub", "hdmv_pgs_subtitle":
		return "pgs"
	case "vobsub", "dvdsub", "dvd_subtitle":
		return "vobsub"
	default:
		return ""
	}
}

type StreamInfo struct {
	Stereo3D string `json:"stereo3d,omitempty"` // explicit probe layout, including "2D"; empty when unknown
	// MalformedHEVC marks an invalid SPS header found in the probe data.
	MalformedHEVC bool `json:"malformedHEVC,omitempty"`
	// A53Captions marks in-band broadcast closed captions seen in the probe.
	A53Captions bool `json:"a53Captions,omitempty"`
	// Probe hints for enhancement backends that require progressive, steady-rate input.
	Interlaced        bool `json:"interlaced,omitempty"`
	VariableFrameRate bool `json:"variableFrameRate,omitempty"`

	Index int `json:"index"`
	// ContainerTrackID is the Matroska TrackNumber when the probe read it:
	// the id a player's own demuxer gives the track. Zero is unknown.
	ContainerTrackID int    `json:"containerTrackId,omitempty"`
	Type             string `json:"type"` // video, audio, subtitle
	Codec            string `json:"codec"`
	Profile          string `json:"profile,omitempty"`
	Level            int    `json:"level,omitempty"`
	Language         string `json:"language,omitempty"`
	// ImplicitLanguage is a container default available for display. It
	// does not identify the spoken language of an untagged track.
	ImplicitLanguage string `json:"implicitLanguage,omitempty"`
	Title            string `json:"title,omitempty"`
	CodecLongName    string `json:"codecLongName,omitempty"`
	Default          bool   `json:"default,omitempty"`
	Forced           bool   `json:"forced,omitempty"`
	// Nil means the source did not report this ffprobe disposition.
	DefaultDisposition *bool   `json:"defaultDisposition,omitempty"`
	ForcedDisposition  *bool   `json:"forcedDisposition,omitempty"`
	HearingImpaired    *bool   `json:"hearingImpaired,omitempty"`
	Original           *bool   `json:"original,omitempty"`
	VisualImpaired     *bool   `json:"visualImpaired,omitempty"`
	Commentary         *bool   `json:"commentary,omitempty"`
	Dub                *bool   `json:"dub,omitempty"`
	Width              int     `json:"width,omitempty"`
	Height             int     `json:"height,omitempty"`
	FrameRate          float64 `json:"frameRate,omitempty"`
	// MachineTranslated marks a subtitle its provider reports as AI or
	// machine translated. Frontends name it in the track label.
	MachineTranslated bool `json:"machineTranslated,omitempty"`
	// Optional probe facts are nil/empty when the source did not report them.
	AverageFrameRate   *float64 `json:"averageFrameRate,omitempty"`
	ReferenceFrameRate *float64 `json:"referenceFrameRate,omitempty"`
	DisplayAspectRatio string   `json:"displayAspectRatio,omitempty"`
	PixelFormat        string   `json:"pixelFormat,omitempty"`
	SampleFormat       string   `json:"sampleFormat,omitempty"`
	StreamIdentifier   string   `json:"streamIdentifier,omitempty"`
	CodedWidth         int      `json:"codedWidth,omitempty"`
	ChromaLocation     string   `json:"chromaLocation,omitempty"`
	CodedHeight        int      `json:"codedHeight,omitempty"`
	CodecTag           string   `json:"codecTag,omitempty"`
	// PreviewDecoderConfig is the native MP4 avcC or hvcC record, kept
	// in memory for decoding exact sync samples without reopening the moov.
	PreviewDecoderConfig string `json:"-"`
	TimeBase             string `json:"timeBase,omitempty"`
	NALLengthSize        *int   `json:"nalLengthSize,omitempty"`
	ReferenceFrames      *int   `json:"referenceFrames,omitempty"`
	// VideoDelay is ffprobe's has_b_frames: the decoder's frame reorder
	// delay. Nil when the probe did not report it.
	VideoDelay       *int   `json:"videoDelay,omitempty"`
	BitsPerRawSample *int   `json:"bitsPerRawSample,omitempty"`
	ProbedLevel      *int   `json:"probedLevel,omitempty"`
	FieldOrder       string `json:"fieldOrder,omitempty"`
	ProbedInterlaced *bool  `json:"probedInterlaced,omitempty"`
	// Rotation is ffprobe display-matrix rotation in degrees (counterclockwise).
	// Nil means no rotation evidence, distinct from an explicit zero.
	Rotation      *float64 `json:"rotation,omitempty"`
	BitDepth      int      `json:"bitDepth,omitempty"`
	ColorTransfer string   `json:"colorTransfer,omitempty"` // smpte2084 = HDR10, arib-std-b67 = HLG
	// HEVCParameterSets reports a complete VPS/SPS/PPS hvcC record, safe for mp4toannexb.
	HEVCParameterSets bool `json:"hevcParameterSets,omitempty"`
	// InBandParameterSets reports an ISO decoder configuration record (avcC
	// or hvcC) that lacks its parameter sets: they travel only in-band, as in
	// remuxes of DASH avc3/hev1 streams. An MP4 copy of such a stream needs
	// the record rebuilt, or the avc1/hvc1 sample entry promises parameter
	// sets it does not carry. Annex B records (MPEG-TS) never set it.
	InBandParameterSets bool `json:"inBandParameterSets,omitempty"`
	// Signalled picture format, in ffprobe's names; empty when the stream
	// and container leave it unspecified (decoders then assume square
	// pixels and limited range).
	SampleAspectRatio string `json:"sampleAspectRatio,omitempty"` // "N:D"
	ColorRange        string `json:"colorRange,omitempty"`        // tv, pc
	ColorPrimaries    string `json:"colorPrimaries,omitempty"`    // bt709, bt2020, smpte170m...
	ColorSpace        string `json:"colorSpace,omitempty"`        // matrix: bt709, bt2020nc, smpte170m...
	DolbyVision       bool   `json:"dolbyVision,omitempty"`
	// HDR10Plus is nil unless the probe provides affirmative or explicit negative evidence.
	HDR10Plus     *bool  `json:"hdr10Plus,omitempty"`
	Channels      int    `json:"channels,omitempty"`
	ChannelLayout string `json:"channelLayout,omitempty"`
	// AACProgramConfig records a verified AAC channel_configuration=0 with
	// an in-band program configuration element. Segmented TS needs a safe
	// audio plan because later packets may omit that element.
	AACProgramConfig bool `json:"aacProgramConfig,omitempty"`
	// Times (microseconds on the source clock) let a bounded seek prime the
	// decoder with the source's initial PCE before seeking to a later packet.
	AACConfigPTS   *int64 `json:"aacConfigPts,omitempty"`
	AACSourceStart *int64 `json:"aacSourceStart,omitempty"`
	// DecodedPadding is source priming removed by the demuxer from its frame clock.
	DecodedPadding int    `json:"decodedPadding,omitempty"`
	SampleRate     int    `json:"sampleRate,omitempty"`
	BitrateKbps    int    `json:"bitrateKbps,omitempty"`
	ProviderTitle  string `json:"providerTitle,omitempty"`
	External       bool   `json:"external,omitempty"` // sidecar subtitle (OpenSubtitles)
	ExternalURL    string `json:"externalUrl,omitempty"`
	// PreparedSubtitleCacheURL lets a selection follow a provider track
	// between its prepared and materialized representation.
	PreparedSubtitleCacheURL string `json:"-"`

	// DolbyVisionProfile is the DV profile (5, 7, 8...) from the DOVI
	// configuration record; 0 when unknown or not Dolby Vision.
	DolbyVisionProfile         int    `json:"dolbyVisionProfile,omitempty"`
	DolbyVisionLevel           int    `json:"dolbyVisionLevel,omitempty"`
	DolbyVisionCompatibilityID int    `json:"dolbyVisionCompatibilityId,omitempty"`
	CodecString                string `json:"codecString,omitempty"` // RFC 6381, derived from the codec configuration

	// Configuration presence is known from a completed MP4/Matroska container
	// probe; nil means unprobed, unsupported or ambiguous. Codec tags alone do
	// not establish whether enhancement/base layers or RPU are present.
	DolbyVisionConfigurationPresent     *bool  `json:"dolbyVisionConfigurationPresent,omitempty"`
	DolbyVisionBLCompatibilityIDPresent *bool  `json:"dolbyVisionBLCompatibilityIdPresent,omitempty"`
	ProbedDolbyVisionProfile            *int   `json:"probedDolbyVisionProfile,omitempty"`
	ProbedDolbyVisionLevel              *int   `json:"probedDolbyVisionLevel,omitempty"`
	DolbyVisionVersion                  string `json:"dolbyVisionVersion,omitempty"`
	DolbyVisionBLPresent                *bool  `json:"dolbyVisionBLPresent,omitempty"`
	DolbyVisionELPresent                *bool  `json:"dolbyVisionELPresent,omitempty"`
	DolbyVisionRPUPresent               *bool  `json:"dolbyVisionRPUPresent,omitempty"`
}

type Chapter struct {
	ID    int64         `json:"id"`
	Title string        `json:"title,omitempty"`
	Start time.Duration `json:"start"`
	End   time.Duration `json:"end"`
}

// OnTimeline validates a probed chapter and clamps small overruns, since
// container duration and chapter timestamps are measured separately.
func (c Chapter) OnTimeline(duration time.Duration) (Chapter, bool) {
	const endSlack = 2 * time.Second
	if duration > 0 && c.End > duration && c.End-duration <= endSlack {
		c.End = duration
	}
	return c, c.Start >= 0 && c.End > c.Start && c.End <= duration
}

// ProbeFactsVersion is the generation of facts a probe is expected to carry,
// including reference frames, descriptive audio handler titles, HEVC decoder-
// configuration completeness, in-band-only parameter sets, AAC channels,
// scan and rotation facts, duration provenance, and format start_time.
// Persisted probes from an older generation are cache misses. Version 14
// excludes best-effort probes whose stream list may be incomplete.
const ProbeFactsVersion = 14

// MediaByteSpan identifies the portion of the original containing startup media.
type MediaByteSpan struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"` // exclusive
}

func (s MediaByteSpan) Overlaps(start, end int64) bool {
	return s.End > s.Start && start < s.End && end > s.Start
}

type MediaInfo struct {
	StartupMedia           MediaByteSpan  `json:"startupMedia,omitzero"`
	PreferredAudioLanguage string         `json:"-"` // playback profile preference, not a container fact
	Has64bitOffsets        *bool          `json:"has64bitOffsets,omitempty"`
	PoorlyInterleaved      bool           `json:"poorlyInterleaved,omitempty"` // MP4 audio and video chunks are far apart
	OptimizedForStreaming  *bool          `json:"optimizedForStreaming,omitempty"`
	Chapters               []Chapter      `json:"chapters,omitempty"`
	ChaptersProbed         bool           `json:"chaptersProbed,omitempty"`
	Container              string         `json:"container"` // mkv, mp4, avi, mpegts
	Duration               time.Duration  `json:"duration"`
	FormatStartTime        *time.Duration `json:"formatStartTime,omitempty"`   // libavformat format.start_time when proved
	DurationEstimated      bool           `json:"durationEstimated,omitempty"` // duration inferred from bitrate
	Size                   int64          `json:"size"`
	FileSize               int64          `json:"fileSize,omitempty"` // measured or known file bytes, even when stream facts are estimated
	BitrateKbps            int            `json:"bitrateKbps"`
	SyntheticBitrate       bool           `json:"syntheticBitrate,omitempty"`    // a planning rate, superseded by known bytes and runtime
	SyntheticVideoCodec    bool           `json:"syntheticVideoCodec,omitempty"` // a planning codec, without release or probe evidence
	Streams                []StreamInfo   `json:"streams"`
	ExternalProbe          bool           `json:"externalProbe,omitempty"`        // exact-file facts reported by another server
	Estimated              bool           `json:"estimated"`                      // derived from release name, not probed
	StreamListIncomplete   bool           `json:"streamListIncomplete,omitempty"` // best-effort probe, unsafe for rejecting missing tracks

	// Keyframes is the container's keyframe/cue index, sorted, when it was
	// read on open or probe; empty when unknown. Not serialized: it can hold
	// thousands of points (additive).
	Keyframes       []KeyframePoint     `json:"-"`
	KeyframesSource KeyframeIndexSource `json:"-"`
	CopyTimeline    *CopyTimeline       `json:",omitempty"`

	// UnmappedEpisodeTimeline marks whole-file timing for a combined episode
	// source with no known mapping to episode-relative marker times.
	UnmappedEpisodeTimeline bool `json:"unmappedEpisodeTimeline,omitempty"`
}

// HasPlayableMedia reports whether probed facts describe something a client
// can play: a video stream, or (for music, audiobooks and other audio-only
// items) at least one audio stream.
// AudioOnly reports a probed source that has audio streams and no video
// stream. A source with no stream facts yet is not audio-only.
func (m MediaInfo) AudioOnly() bool {
	if m.Video() != nil {
		return false
	}
	for _, st := range m.Streams {
		if st.Type == "audio" {
			return true
		}
	}
	return false
}

func (m MediaInfo) HasPlayableMedia() bool {
	if m.Video() != nil {
		return true
	}
	for i := range m.Streams {
		if m.Streams[i].Type == "audio" {
			return true
		}
	}
	return false
}

func (m MediaInfo) Video() *StreamInfo {
	for i := range m.Streams {
		if m.Streams[i].Type == "video" {
			return &m.Streams[i]
		}
	}
	return nil
}

// DefaultEmbeddedAudioIndex returns the container's default audio stream
// index, or the first embedded audio stream when none is flagged.
func (m MediaInfo) DefaultEmbeddedAudioIndex() int {
	index := -1
	for _, stream := range m.Streams {
		if stream.Type == "audio" && !stream.External && (index < 0 || stream.Default) {
			index = stream.Index
		}
	}
	return index
}

type DecisionKind string

const (
	DecisionDirectPlay DecisionKind = "directplay"
	DecisionRemux      DecisionKind = "copy" // Plex calls this "direct stream"
	DecisionTranscode  DecisionKind = "transcode"
)

// MP4InterleaveRemuxReason is a decision clause shared by delivery and history.
const MP4InterleaveRemuxReason = "Remuxed because the file's audio and video are stored far apart"

type Decision struct {
	// BitrateLimit records the original-file comparison used during negotiation.
	// A rejection applies to the original file. A mux of selected tracks may fit.
	BitrateLimit PlaybackBitrateLimit `json:"-"`

	// StartupAVC identifies the SDR H.264 retry for delivery adapters.
	StartupAVC bool `json:"startupAVC,omitempty"`

	// ColdSourceOpening identifies an encoded opening selected before a source
	// delivery rate was known. It is local to the planner and encoder.
	ColdSourceOpening bool `json:"-"`

	// ClientOpeningCapKbps limits the temporary opening on a measured link.
	// ClientOpeningCopyKbps is the peak of the separately selectable copy.
	ClientOpeningCapKbps  int `json:"-"`
	ClientOpeningCopyKbps int `json:"-"`

	// AndroidMatroskaHLS selects the measured Plex Android HLS transport.
	AndroidMatroskaHLS bool `json:"androidMatroskaHLS,omitempty"`

	Enhancement VideoEnhancement `json:"enhancement,omitempty"`

	Kind       DecisionKind `json:"kind"`
	VideoCopy  bool         `json:"videoCopy"`
	AudioCopy  bool         `json:"audioCopy"`
	VideoCodec string       `json:"videoCodec"` // target codec when transcoding
	AudioCodec string       `json:"audioCodec"`
	Container  string       `json:"container"` // "mpegts" (HLS) or original
	MaxHeight  int          `json:"maxHeight"`
	// H264Level is a verified output level_idc for a constrained H.264 encode.
	// Zero retains the encoder's existing automatic selection.
	H264Level int `json:"h264Level,omitempty"`
	// H264FrameRate bounds the selected encoder output rate for that level.
	H264FrameRate  float64  `json:"h264FrameRate,omitempty"`
	BitrateKbps    int      `json:"bitrateKbps"`
	AudioStream    int      `json:"audioStream"`
	SubtitleStream int      `json:"subtitleStream"` // -1 none
	BurnSubtitles  bool     `json:"burnSubtitles"`
	Reason         string   `json:"reason"`
	ReasonCode     string   `json:"reasonCode,omitempty"`
	AudioFilters   []string `json:"audioFilters,omitempty"`
	// AudioChannels and AudioSampleRate keep the already negotiated audio
	// decoder configuration across a source change. Zero uses the normal
	// encoder defaults.
	AudioChannels    int `json:"audioChannels,omitempty"`
	AudioBitrateKbps int `json:"audioBitrateKbps,omitempty"`
	AudioSampleRate  int `json:"audioSampleRate,omitempty"`

	// ToneMap converts HDR (HDR10, HLG, Dolby Vision) video to SDR while
	// transcoding, for clients without HDR support.
	ToneMap bool `json:"toneMap,omitempty"`

	// VAAPISDRFallback prefers a qualified GPU tone mapper when VAAPI
	// cannot encode the original HDR output.
	VAAPISDRFallback bool `json:"vaapiSDRFallback,omitempty"`

	// ToneMapCalibrationMaxHeight preserves the negotiated height ceiling
	// when an unmeasured route temporarily forces a smaller opening.
	ToneMapCalibrationMaxHeight int `json:"-"`

	// StripDolbyVision copies the compatible HDR10 base layer while
	// removing Dolby Vision RPU/configuration data; it never re-encodes.
	StripDolbyVision bool `json:"stripDolbyVision,omitempty"`
	// ConvertDolbyVision rewrites a copied profile 7 stream as profile 8.1.
	ConvertDolbyVision bool `json:"convertDolbyVision,omitempty"`
}

func (d Decision) RemuxesForMP4Interleave() bool {
	return d.Kind == DecisionRemux && strings.Contains(d.Reason, MP4InterleaveRemuxReason)
}

// EncodesVideo reports whether this decision re-encodes a video stream.
// Audio-only items (info.Video() == nil) carry VideoCopy=false because there
// is no video stream to copy, and they never count as video transcodes.
func (d *Decision) EncodesVideo(info MediaInfo) bool {
	return info.Video() != nil && !d.VideoCopy
}

type HWAccel struct {
	Name     string   `json:"name"` // "videotoolbox", "nvenc", "qsv", "vaapi", "amf", "none"
	Encoders []string `json:"encoders"`
	Device   string   `json:"device,omitempty"`
	// NoGPUScale: the encoder works but the device's video processing
	// (VAAPI scale_vaapi) does not, so frames are decoded and scaled in
	// software and uploaded to the encoder.
	NoGPUScale bool `json:"noGpuScale,omitempty"`
	// NoGPUTonemap disables hardware tone mapping.
	NoGPUTonemap     bool `json:"noGpuTonemap,omitempty"`
	VAAPIDeinterlace bool `json:"-"`
	VAAPIMain10Scale bool `json:"-"`
	// QSV modes are ordered, successfully probed rate-control choices for Device.
	QSVQualityModes map[string][]string `json:"qsvQualityModes,omitempty"`
	QSVBitrateModes map[string][]string `json:"qsvBitrateModes,omitempty"`
	QSVDeinterlace  bool                `json:"qsvDeinterlace,omitempty"`
	// BitmapOverlay is the exact hardware overlay graph admitted by an
	// execution probe for this device (overlay_vaapi/qsv/vulkan).
	BitmapOverlay string `json:"bitmapOverlay,omitempty"`
	// VAAPIQualityRC / VAAPIBitrateRC record the probed VAAPI rate-control
	// modes ("QVBR", "VBR", "CBR", "CQP") per encoder ("h264_vaapi",
	// "hevc_vaapi"); nil/empty falls back to the default QVBR/VBR modes.
	VAAPIQualityRC map[string]string `json:"vaapiQualityRc,omitempty"`
	VAAPIBitrateRC map[string]string `json:"vaapiBitrateRc,omitempty"`
	// AMF processing filters are populated only after the installed Windows
	// driver executes the corresponding D3D11 graph. Empty means that stage
	// stays in software while the confirmed AMF encoder remains usable.
	AMFScale       string `json:"amfScale,omitempty"`
	AMFDeinterlace string `json:"amfDeinterlace,omitempty"`
	AMFToneMap     string `json:"amfToneMap,omitempty"`
	AMFOverlay     string `json:"amfOverlay,omitempty"`
	AMFMain10      bool   `json:"amfMain10,omitempty"`
}

// DelegationAuth issues expiring, server-local casting credentials. Implementations
// must enforce current membership on use and must not delegate owner privileges.
type DelegationAuth interface {
	IssueDelegation(context.Context, int64) (string, error)
}

// AuthoritativeTitleRefresher fetches current movie or show details and optionally persists them.
// It never falls back to cached data on failure and does not apply release visibility.
type AuthoritativeTitleRefresher interface {
	RefreshTitle(ctx context.Context, key RatingKey, persist bool) (*Title, error)
}
